package worker

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/delivery"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/source"
)

type readResult struct {
	item      *item
	page      source.Page
	head      int32
	err       error
	events    delivery.Events
	txMatches int // across pages, including the first match beyond max_events
}

type scanMembers map[string]*readResult

// Each position has one transaction payload or up to three jetton variants
// (source, destination, both). Only their recipients visit the payload.
type route struct {
	matched    []models.AccountAddress
	recipients []*readResult
}
type pageRoutes map[domain.Cursor][]route

type groupPage struct {
	page   source.Page
	head   int32
	err    error
	routes pageRoutes
}

type pageReader func(context.Context, domain.Cursor, scanMembers) groupPage

// All active members start each page at the same exclusive cursor. Keep this
// speculative position separate from item.progress until applyPage has either
// saved a batch or verified empty progress. A failed page leaves the last
// successful prefix intact.
func readGroup(ctx context.Context, group []item, read pageReader, emit func([]*readResult, bool)) {
	ctx, cancel := context.WithTimeout(ctx, source.MaxSnapshotDuration)
	defer cancel()
	start := group[0].progress.Cursor()
	members := make(scanMembers, len(group))
	active := make([]*readResult, len(group))
	for n := range group {
		r := &readResult{item: &group[n]}
		members[r.item.guard.SubscriptionID] = r
		active[n] = r
	}
	for pageNo := 1; len(active) > 0; pageNo++ {
		p := groupPage{head: -1, err: ctx.Err()}
		if p.err == nil {
			p = read(ctx, start, members)
		}
		if p.err != nil {
			p.page.Status = source.NotReady
		}
		ready := p.page.Status == source.Ready
		if ready {
			p.routes.dispatch(p.page.Candidates)
		}
		p.page.Candidates = nil
		if !ready || after(start, p.page.ScannedThrough) {
			p.page.ScannedThrough = start
		}
		through := p.page.ScannedThrough
		stop := !ready || pageNo == 64 || !after(through, start) || through.BlockComplete && through.MCSeqno >= p.head
		var done []*readResult
		next := active[:0]
		for _, r := range active {
			config := r.item.snapshot.Config
			// Only a successful page can change the end of a ready prefix.
			if ready && r.txMatches > config.MaxEvents {
				r.events.OmitTail()
			}
			if ready || r.page.Status != source.Ready {
				r.page, r.head = p.page, p.head
				if !ready {
					r.err = p.err
				}
			}
			if stop || r.err != nil || r.events.Full(config) {
				delete(members, r.item.guard.SubscriptionID)
				done = append(done, r)
			} else {
				next = append(next, r)
			}
		}
		clear(active[len(next):])
		active = next
		if len(done) > 0 {
			emit(done, len(active) > 0)
		}
		start = through
	}
}

// One discovery and one materialization per common cursor. Close the snapshot
// before dispatching any events: a failed close invalidates the entire page.
func (w *Worker) readPageGroup(ctx context.Context, start domain.Cursor, members scanMembers, index *addressIndex, limits source.Limits) (p groupPage) {
	p.head = -1
	var closeSession func(context.Context) error
	defer func() {
		if closeSession != nil {
			job, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := closeSession(job); err != nil {
				p.err = err
			}
		}
	}()
	if start.EventType == domain.Transactions {
		s, err := w.Reader.Open(ctx, w.Network, start.EventType, limits)
		if err != nil {
			p.err = err
			return
		}
		p.head, closeSession = s.Bounds().HeadMCSeqno, s.Close
		d, err := s.Discover(ctx, start)
		if err != nil {
			p.err = err
			return
		}
		candidates := d.Candidates()
		indices, routes := members.transactions(index, start, candidates)
		p.routes = routes
		accounts := make([]models.AccountAddress, 0, len(indices))
		for _, n := range indices {
			accounts = append(accounts, candidates[n].Account)
		}
		p.page, p.err = s.Materialize(ctx, d.Select(indices), source.TransactionFilter{Accounts: accounts})
		return
	}
	if w.Jettons == nil {
		p.err = errors.New("jetton reader unavailable")
		return
	}
	s, err := w.Jettons.Open(ctx, w.Network, start.EventType, limits)
	if err != nil {
		p.err = err
		return
	}
	p.head, closeSession = s.Bounds().HeadMCSeqno, s.Close
	d, err := s.Discover(ctx, start)
	if err != nil {
		p.err = err
		return
	}
	indices, routes := members.jettons(index, start, d.Candidates())
	p.routes = routes
	p.page, p.err = s.Materialize(ctx, d.Select(indices))
	return
}

func (members scanMembers) transactions(index *addressIndex, start domain.Cursor, candidates []source.TransactionCandidate) ([]int, pageRoutes) {
	var indices []int
	routes := pageRoutes{}
	truncated := 0
	index.RLock()
	defer index.RUnlock()
	for n, c := range candidates {
		if !after(c.Position, start) {
			continue
		}
		var recipients []*readResult
		for _, entry := range index.addresses[string(c.Account)] {
			r, f := members[entry.id], entry.filter
			if r == nil || f.version != r.item.guard.ConfigVersion {
				continue
			}
			if len(f.opcodes) > 0 && (c.Opcode == nil || !f.opcodes[*c.Opcode]) {
				continue
			}
			// A matched transaction always produces one event. Keep only a
			// lookahead for the cursor; jettons can still be excluded later.
			limit := r.item.snapshot.Config.MaxEvents
			if r.txMatches > limit {
				continue
			}
			r.txMatches++
			if r.txMatches > limit {
				truncated++
				if truncated == len(members) {
					return indices, routes
				}
				continue
			}
			recipients = append(recipients, r)
		}
		if len(recipients) > 0 {
			indices = append(indices, n)
			routes[c.Position] = []route{{recipients: recipients}}
		}
	}
	return indices, routes
}

func (members scanMembers) jettons(index *addressIndex, start domain.Cursor, candidates []source.JettonCandidate) ([]int, pageRoutes) {
	checkUnknown := false
	for _, r := range members {
		if len(r.item.snapshot.Addresses) > 0 {
			checkUnknown = true
			break
		}
	}
	var indices []int
	routes := pageRoutes{}
	matches := make(map[*readResult]int)
	index.RLock()
	defer index.RUnlock()
	for n, c := range candidates {
		if !after(c.Position, start) {
			continue
		}
		if !c.RoutingComplete {
			// Materialize must resolve this position for any nonempty filter.
			// A validated exclusion has no payload to distribute.
			if checkUnknown {
				indices = append(indices, n)
			}
			continue
		}
		clear(matches)
		addresses := [...]models.AccountAddress{c.Source, c.Destination}
		for side, a := range addresses {
			if side == 1 && a == c.Source {
				continue // MatchesAddress already checks both directions
			}
			for _, entry := range index.addresses[string(a)] {
				r, f := members[entry.id], entry.filter
				if r != nil && f.version == r.item.guard.ConfigVersion && f.jettons.MatchesAddress(c, a) {
					matches[r] |= 1 << side
				}
			}
		}
		if len(matches) == 0 {
			continue
		}
		indices = append(indices, n)
		var variants [4][]*readResult
		for r, mask := range matches {
			variants[mask] = append(variants[mask], r)
		}
		for mask, recipients := range variants {
			if len(recipients) == 0 {
				continue
			}
			var matched []models.AccountAddress
			for side, a := range addresses {
				if mask&(1<<side) != 0 {
					matched = append(matched, a)
				}
			}
			slices.Sort(matched)
			routes[c.Position] = append(routes[c.Position], route{matched: matched, recipients: recipients})
		}
	}
	return indices, routes
}

func (routes pageRoutes) dispatch(candidates []source.Candidate) {
	for _, c := range candidates {
		if c.Event == nil && c.JettonEvent == nil {
			continue
		}
		for _, route := range routes[c.Position] {
			event := delivery.Event{Position: c.Position, Payload: c.Event}
			if c.JettonEvent != nil {
				jetton := *c.JettonEvent
				jetton.MatchedAddresses = route.matched
				event.Payload = &jetton
			}
			for _, r := range route.recipients {
				if r.err == nil {
					r.err = r.events.Add(r.item.snapshot.Config, &event)
				}
			}
		}
	}
}
