package delivery

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/source"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/store"
)

type countedEvent struct {
	calls *int
	id    int
}

func (e countedEvent) MarshalJSON() ([]byte, error) {
	(*e.calls)++
	return json.Marshal(source.TransactionEvent{ID: strconv.Itoa(e.id), Type: "transaction"})
}

func batchPosition(block int32, lt int) domain.Cursor {
	return domain.Cursor{Network: domain.Mainnet, EventType: domain.Transactions, MCSeqno: block, BlockComplete: lt == 0, LT: uint64(lt)}
}

func TestOneEventBatchesDoNotEncodeTheTail(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, next int
	}{{"live", 128, 128}, {"catch-up", 64, 128}, {"backfill", 64, 64}} {
		t.Run(tc.name, func(t *testing.T) {
			config := store.SubscriptionConfig{MaxEvents: 1, MaxBytes: 1 << 20}
			g := store.Guard{SubscriptionID: "one", ExpectedCursor: batchPosition(99, 0)}
			calls := 0
			for n := 1; n <= 128; n++ {
				rows := tc.next
				if n == 1 {
					rows = tc.first
				}
				last := min(n+rows-1, 128)
				through := batchPosition(100, last)
				if last == 128 {
					through = batchPosition(100, 0)
				}
				var events Events
				for id := n; id <= last; id++ {
					e := Event{Position: batchPosition(100, id), Payload: countedEvent{&calls, id}}
					if err := events.Add(config, &e); err != nil {
						t.Fatal(err)
					}
				}
				p, err := Build(g, config, &events, through, 100, time.Unix(1, 0))
				want := batchPosition(100, n)
				if n == 128 {
					want = through
				}
				if err != nil || p.EventCount != 1 || p.CursorTo != want || calls != n {
					t.Fatalf("batch %d: events=%d end=%v encodings=%d err=%v", n, p.EventCount, p.CursorTo, calls, err)
				}
				var body Envelope
				var event source.TransactionEvent
				if json.Unmarshal(p.Body, &body) != nil || len(body.Data.Events) != 1 ||
					json.Unmarshal(body.Data.Events[0], &event) != nil || event.ID != strconv.Itoa(n) {
					t.Fatalf("batch %d out of order: %s", n, p.Body)
				}
				g.ExpectedCursor = p.CursorTo
			}
		})
	}
}

func TestSharedPayloadsHaveIndependentLimits(t *testing.T) {
	var batches [32]Events
	var limited Events
	config := store.SubscriptionConfig{MaxEvents: 5, MaxBytes: 1 << 20}
	small := store.SubscriptionConfig{MaxEvents: 5, MaxBytes: 1}
	calls := 0
	for n := 1; n <= 5; n++ {
		e := Event{Position: batchPosition(100, n), Payload: countedEvent{&calls, n}}
		if err := limited.Add(small, &e); err != nil {
			t.Fatal(err)
		}
		for i := range batches {
			if err := batches[i].Add(config, &e); err != nil {
				t.Fatal(err)
			}
		}
	}
	if calls != 5 {
		t.Fatalf("encoded five shared events %d times", calls)
	}
	g := store.Guard{SubscriptionID: "small", ExpectedCursor: batchPosition(99, 0)}
	through := batchPosition(100, 0)
	p, err := Build(g, small, &limited, through, 100, time.Unix(1, 0))
	if err != nil || p.EventCount != 1 || p.CursorTo != batchPosition(100, 1) {
		t.Fatal("oversized first event skipped its tail", p.CursorTo, err)
	}
	for i := range batches {
		g.SubscriptionID = strconv.Itoa(i)
		p, err := Build(g, config, &batches[i], through, 100, time.Unix(1, 0))
		var body Envelope
		if err != nil || p.EventCount != 5 || p.CursorTo != through || json.Unmarshal(p.Body, &body) != nil ||
			body.Data.SubscriptionID != g.SubscriptionID || len(body.Data.Events) != 5 {
			t.Fatalf("subscription %d: %s, %v", i, p.Body, err)
		}
	}
}

func TestByteOverflowSkipsFurtherEncoding(t *testing.T) {
	var events Events
	config := store.SubscriptionConfig{MaxEvents: 500, MaxBytes: 1024}
	for i, payload := range []any{
		source.TransactionEvent{ID: "first"},
		source.TransactionEvent{ID: strings.Repeat("x", config.MaxBytes)},
		func() {}, // marshaling this would fail
	} {
		if err := events.Add(config, &Event{Position: batchPosition(100, i+1), Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	g := store.Guard{SubscriptionID: "bytes", ExpectedCursor: batchPosition(99, 0)}
	p, err := Build(g, config, &events, batchPosition(100, 0), 100, time.Unix(1, 0))
	if err != nil || !events.Full(config) || p.EventCount != 1 || p.CursorTo != batchPosition(100, 1) {
		t.Fatal("overflow lost the remainder of the page", p.CursorTo, err)
	}
}

func TestBatchBytesAcrossBlockWidthsAndCompletion(t *testing.T) {
	g := store.Guard{SubscriptionID: "utf8<&>", ConfigVersion: 10, ExpectedCursor: batchPosition(8, 0)}
	config := store.SubscriptionConfig{MaxEvents: 500, MaxBytes: 1 << 20}
	now := time.Unix(1700000000, 123456789).UTC()
	through := batchPosition(1000, 0)
	var events Events
	for i, block := range []int32{9, 10, 99, 100, 999} {
		e := Event{Position: batchPosition(block, i+1), Payload: source.TransactionEvent{ID: "событие<&>", MCSeqno: block}}
		if err := events.Add(config, &e); err != nil {
			t.Fatal(err)
		}
	}
	from, _ := g.ExpectedCursor.Encode()
	for i, to := range events.positions {
		if i == len(events.raw)-1 {
			to = through
		}
		token, _ := to.Encode()
		want, err := json.Marshal(Envelope{Type: "events.batch", Timestamp: now, Data: Batch{
			SubscriptionID: g.SubscriptionID, ConfigVersion: g.ConfigVersion, Stream: domain.Transactions,
			Network: domain.Mainnet, HeadMCSeqno: 1000, FromCursor: from, Cursor: token, Events: events.raw[:i+1],
			Range: ScanRange{FromMCSeqno: 9, ToMCSeqno: to.MCSeqno, Partial: !to.BlockComplete},
		}})
		if err != nil {
			t.Fatal(err)
		}
		config.MaxBytes = len(want)
		p, err := Build(g, config, &events, through, 1000, now)
		if err != nil || p.CursorTo != to || !bytes.Equal(p.Body, want) {
			t.Fatalf("exact limit at %v: got %s, want %s, err=%v", to, p.Body, want, err)
		}
		config.MaxBytes--
		p, err = Build(g, config, &events, through, 1000, now)
		if err != nil || p.EventCount != max(1, i) || i > 0 && p.CursorTo != events.positions[i-1] {
			t.Fatalf("one byte below %v: got %d at %v, err=%v", to, p.EventCount, p.CursorTo, err)
		}
	}
}

func TestPrefixAllocationsDoNotGrowWithEventCount(t *testing.T) {
	config := store.SubscriptionConfig{MaxEvents: 500, MaxBytes: 1 << 20}
	var events Events
	for n := 1; n <= 500; n++ {
		if err := events.Add(config, &Event{Position: batchPosition(100, n), Payload: n}); err != nil {
			t.Fatal(err)
		}
	}
	allocations := func(n int) float64 {
		e := Events{raw: events.raw[:n], positions: events.positions[:n]}
		return testing.AllocsPerRun(25, func() {
			count, _, err := e.prefix(config, batchPosition(100, 0), 250)
			if err != nil || count != n {
				t.Fatal(count, err)
			}
		})
	}
	if small, large := allocations(2), allocations(500); large > small+1 {
		t.Fatalf("prefix allocations: 2 events %.0f, 500 events %.0f", small, large)
	}
}
