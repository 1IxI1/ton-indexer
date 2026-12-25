package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/delivery"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/source"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/store"
)

func position(stream domain.EventType, block int32, lt int) domain.Cursor {
	return domain.Cursor{Network: domain.Mainnet, EventType: stream, MCSeqno: block, LT: uint64(lt), BlockComplete: lt == 0}
}

func subscription(t *testing.T, index *addressIndex, stream domain.EventType, id, filters string, limit int, addresses ...string) item {
	t.Helper()
	g := store.Guard{SubscriptionID: id, ConfigVersion: 1, ExpectedCursor: position(stream, 99, 0)}
	config := store.SubscriptionConfig{Filters: json.RawMessage(filters), MaxEvents: limit, MaxBytes: 1 << 20}
	i := item{guard: g, snapshot: &store.Snapshot{Guard: g, Config: config, Addresses: addresses}}
	i.progress.Observe(g, time.Now())
	if err := index.set(i.snapshot); err != nil {
		t.Fatal(err)
	}
	return i
}

func transactionPage(index *addressIndex, start domain.Cursor, members scanMembers, accounts ...string) groupPage {
	block := start.MCSeqno + 1
	candidates := make([]source.TransactionCandidate, len(accounts))
	for n, a := range accounts {
		candidates[n] = source.TransactionCandidate{Position: position(domain.Transactions, block, n+1), Account: models.AccountAddress(a)}
	}
	indices, routes := members.transactions(index, start, candidates)
	page := source.Page{Status: source.Ready, ScannedThrough: position(domain.Transactions, block, 0)}
	for _, n := range indices {
		c := candidates[n]
		event := &source.TransactionEvent{ID: strconv.Itoa(n), Type: "transaction", MCSeqno: block, MatchedAddresses: []models.AccountAddress{c.Account}}
		page.Candidates = append(page.Candidates, source.Candidate{Position: c.Position, Disposition: source.Ready, Event: event})
	}
	return groupPage{page: page, head: 101, routes: routes}
}

func TestReadyBatchDoesNotWaitForSparseSubscription(t *testing.T) {
	index := newAddressIndex()
	group := []item{
		subscription(t, index, domain.Transactions, "fast", `{}`, 1, "a"),
		subscription(t, index, domain.Transactions, "sparse", `{}`, 10, "b"),
	}
	blocked, release := make(chan struct{}), make(chan struct{})
	read := func(ctx context.Context, start domain.Cursor, members scanMembers) groupPage {
		if start.MCSeqno == 99 {
			return transactionPage(index, start, members, "a", "a")
		}
		if len(members) != 1 || members["sparse"] == nil {
			t.Error("finished subscription still scanning")
		}
		close(blocked)
		select {
		case <-release:
			return transactionPage(index, start, members, "b")
		case <-ctx.Done():
			return groupPage{err: ctx.Err()}
		}
	}
	type result struct {
		id   string
		end  domain.Cursor
		more bool
	}
	sent := make(chan result, len(group))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		defer close(sent)
		readGroup(ctx, group, read, func(done []*readResult, more bool) {
			for _, r := range done {
				g := r.item.guard
				p, err := delivery.Build(g, r.item.snapshot.Config, &r.events, r.page.ScannedThrough, r.head, time.Now())
				if err != nil || r.err != nil || p.EventCount != 1 || r.item.progress.Cursor() != g.ExpectedCursor {
					t.Errorf("invalid batch for %s: %v, %v, count %d", g.SubscriptionID, err, r.err, p.EventCount)
				}
				sent <- result{g.SubscriptionID, p.CursorTo, more}
			}
		})
	}()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal("second page never started")
	}
	select {
	case first := <-sent:
		if first != (result{"fast", position(domain.Transactions, 100, 1), true}) {
			t.Fatal("wrong prefix or scan slot released early", first)
		}
	case <-ctx.Done():
		t.Fatal("ready batch waited for the blocked page")
	}
	close(release)
	if last := <-sent; last != (result{"sparse", position(domain.Transactions, 101, 0), false}) {
		t.Fatal("wrong final result", last)
	}
	if _, ok := <-sent; ok {
		t.Fatal("duplicate completion")
	}
}

func TestTransactionLimitAcrossPagesAndFailedLookahead(t *testing.T) {
	for _, fail := range []bool{false, true} {
		index := newAddressIndex()
		group := []item{subscription(t, index, domain.Transactions, "limited", `{}`, 2, "a")}
		read := func(_ context.Context, start domain.Cursor, members scanMembers) groupPage {
			if start.MCSeqno == 99 {
				return transactionPage(index, start, members, "a")
			}
			p := transactionPage(index, start, members, "a", "a", "a")
			if len(p.page.Candidates) != 1 {
				t.Fatal("materialized past remaining event budget")
			}
			if fail {
				p.err = errors.New("snapshot close failed")
			}
			return p
		}
		readGroup(t.Context(), group, read, func(done []*readResult, more bool) {
			r := done[0]
			p, err := delivery.Build(r.item.guard, r.item.snapshot.Config, &r.events, r.page.ScannedThrough, r.head, time.Now())
			count, end := 2, position(domain.Transactions, 101, 1)
			if fail {
				count, end = 1, position(domain.Transactions, 100, 0)
			}
			if more || err != nil || r.err != nil || p.EventCount != count || p.CursorTo != end {
				t.Fatalf("failed page=%t: got %d at %v, %v, %v", fail, p.EventCount, p.CursorTo, r.err, err)
			}
		})
	}
}

func TestSharedTransactionsStopAtIndividualLimits(t *testing.T) {
	index := newAddressIndex()
	group := []item{
		subscription(t, index, domain.Transactions, "one", `{}`, 1, "a"),
		subscription(t, index, domain.Transactions, "two", `{}`, 2, "a"),
		subscription(t, index, domain.Transactions, "opcode", `{"in_msg_opcodes":["0xffffffff"]}`, 2, "a"),
	}
	read := func(_ context.Context, start domain.Cursor, members scanMembers) groupPage {
		p := transactionPage(index, start, members, "a", "a", "b")
		p.head = 100
		if len(p.page.Candidates) != 2 || len(p.routes[position(domain.Transactions, 100, 1)]) != 1 {
			t.Fatal("expected one shared payload per position")
		}
		return p
	}
	readGroup(t.Context(), group, read, func(done []*readResult, more bool) {
		if more || len(done) != len(group) {
			t.Fatal("incomplete group")
		}
		for n, r := range done {
			p, err := delivery.Build(r.item.guard, r.item.snapshot.Config, &r.events, r.page.ScannedThrough, r.head, time.Now())
			counts := [...]int{1, 2, 0}
			ends := [...]domain.Cursor{position(domain.Transactions, 100, 1), position(domain.Transactions, 100, 0), {}}
			if err != nil || r.err != nil || p.EventCount != counts[n] || p.CursorTo != ends[n] {
				t.Fatalf("%s: got %d events at %v, %v, %v", r.item.guard.SubscriptionID, p.EventCount, p.CursorTo, err, r.err)
			}
		}
	})
}

func assertEvents(t *testing.T, r *readResult, through domain.Cursor, want []any) {
	t.Helper()
	p, err := delivery.Build(r.item.guard, r.item.snapshot.Config, &r.events, through, through.MCSeqno, time.Unix(1, 0))
	var body delivery.Envelope
	if err != nil || r.err != nil || p.CursorTo != through || json.Unmarshal(p.Body, &body) != nil || len(body.Data.Events) != len(want) {
		t.Fatalf("%s: got %d events at %v, want %d at %v (%v, %v)", r.item.guard.SubscriptionID, p.EventCount, p.CursorTo, len(want), through, err, r.err)
	}
	for n, event := range want {
		raw, err := json.Marshal(event)
		if err != nil || !bytes.Equal(raw, body.Data.Events[n]) {
			t.Fatalf("%s event %d: got %s, want %s, %v", r.item.guard.SubscriptionID, n, body.Data.Events[n], raw, err)
		}
	}
}

func TestDisjointRoutingPreservesOrderAndMatchedAddresses(t *testing.T) {
	addresses := make([]string, 128)
	for n := range addresses {
		addresses[n] = fmt.Sprintf("0:%064X", n)
	}
	for _, stream := range []domain.EventType{domain.Transactions, domain.JettonTransfers} {
		index := newAddressIndex()
		members := scanMembers{}
		for n := range 64 {
			id := strconv.Itoa(n)
			i := subscription(t, index, stream, id, `{}`, 10, addresses[2*n:2*n+2]...)
			members[id] = &readResult{item: &i}
		}
		start, through := position(stream, 99, 0), position(stream, 100, 0)
		var p groupPage
		if stream == domain.Transactions {
			p = transactionPage(index, start, members, addresses...)
			if len(p.page.Candidates) != len(addresses) {
				t.Fatalf("selected %d of %d transactions", len(p.page.Candidates), len(addresses))
			}
		} else {
			var candidates []source.JettonCandidate
			for n, a := range addresses {
				// Alternate between transfers within a pair and across pairs.
				src, dst := models.AccountAddress(addresses[(n+1)%len(addresses)]), models.AccountAddress(a)
				pos := position(stream, 100, n+1)
				candidates = append(candidates, source.JettonCandidate{Position: pos, RoutingComplete: true, Source: src, Destination: dst})
				event := &source.JettonEvent{ID: strconv.Itoa(n), JettonTransfer: &models.JettonTransfer{Source: src, Destination: dst}}
				p.page.Candidates = append(p.page.Candidates, source.Candidate{Position: pos, Disposition: source.Ready, JettonEvent: event})
			}
			indices, routes := members.jettons(index, start, candidates)
			if len(indices) != len(candidates) {
				t.Fatalf("selected %d of %d transfers", len(indices), len(candidates))
			}
			p.routes = routes
		}
		p.routes.dispatch(p.page.Candidates)
		for _, r := range members {
			// Independent single-subscription reference over the source order.
			var want []any
			accounts := r.item.snapshot.Addresses
			for _, c := range p.page.Candidates {
				if c.Event != nil {
					if slices.Contains(accounts, string(c.Event.MatchedAddresses[0])) {
						want = append(want, c.Event)
					}
					continue
				}
				event := *c.JettonEvent
				if event.MatchedAddresses != nil {
					t.Fatal("modified shared source event")
				}
				for _, a := range accounts {
					if a == string(event.JettonTransfer.Source) || a == string(event.JettonTransfer.Destination) {
						event.MatchedAddresses = append(event.MatchedAddresses, models.AccountAddress(a))
					}
				}
				if len(event.MatchedAddresses) != 0 {
					want = append(want, event)
				}
			}
			assertEvents(t, r, through, want)
		}
	}
}

func TestJettonVariantsAndExclusions(t *testing.T) {
	index := newAddressIndex()
	members := scanMembers{}
	for _, direction := range []string{"incoming", "outgoing", "both"} {
		i := subscription(t, index, domain.JettonTransfers, direction, `{"direction":"`+direction+`"}`, 2, "z", "a")
		members[direction] = &readResult{item: &i}
	}
	pos := func(lt int) domain.Cursor { return position(domain.JettonTransfers, 100, lt) }
	indices, routes := members.jettons(index, pos(1), []source.JettonCandidate{
		{Position: pos(1), Source: "a", Destination: "z", RoutingComplete: true},
		{Position: pos(2), Source: "z", Destination: "a", RoutingComplete: true},
		{Position: pos(3), Source: "a", Destination: "a", RoutingComplete: true},
		{Position: pos(4), Source: "a", Destination: "z", RoutingComplete: true},
		{Position: pos(5)}, // unresolved until materialization
	})
	if !slices.Equal(indices, []int{1, 2, 3, 4}) || len(routes[pos(2)]) != 3 || len(routes[pos(3)]) != 1 {
		t.Fatal("incorrect union or address variants", indices, routes)
	}
	routes.dispatch([]source.Candidate{
		{Position: pos(2), JettonEvent: &source.JettonEvent{ID: "transfer"}},
		{Position: pos(3), JettonEvent: &source.JettonEvent{ID: "self"}},
		{Position: pos(4), Disposition: source.Excluded},
		{Position: pos(5), Disposition: source.Excluded},
	})
	for direction, matched := range map[string][]models.AccountAddress{"incoming": {"a"}, "outgoing": {"z"}, "both": {"a", "z"}} {
		assertEvents(t, members[direction], pos(0), []any{
			source.JettonEvent{ID: "transfer", MatchedAddresses: matched},
			source.JettonEvent{ID: "self", MatchedAddresses: []models.AccountAddress{"a"}},
		})
	}
}
