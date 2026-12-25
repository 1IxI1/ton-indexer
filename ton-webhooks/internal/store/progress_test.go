package store

import (
	"testing"
	"time"

	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
)

func TestPostponedCheckpointWaitsFullInterval(t *testing.T) {
	start := domain.Cursor{Network: domain.Mainnet, EventType: domain.Transactions, MCSeqno: 10, BlockComplete: true}
	g := Guard{SubscriptionID: "s", WorkerID: "w", LeaseToken: 1, ConfigVersion: 1, ExpectedCursor: start}
	now := time.Unix(1000, 0)
	var p ScanProgress
	if _, ok := p.Checkpoint(); ok {
		t.Fatal("unobserved progress was checkpointable")
	}
	p.Observe(g, now)
	to := start
	to.MCSeqno = 20
	if err := p.Advance(g, to); err != nil {
		t.Fatal(err)
	}
	if _, due := p.Due(now.Add(CheckpointInterval - time.Millisecond)); due {
		t.Fatal("due before the interval")
	}
	if cp, ok := p.Checkpoint(); !ok || cp.Guard != g || cp.To != to {
		t.Fatal("verified progress unavailable at shutdown", cp)
	}
	later := now.Add(CheckpointInterval)
	cp, due := p.Due(later)
	if !due || cp.To != to || cp.Guard != g {
		t.Fatal("not due after the interval", cp, due)
	}
	// Not applied (for example, a pending batch exists): no retry on the next tick.
	p.Postpone(later)
	if _, due := p.Due(later.Add(50 * time.Millisecond)); due {
		t.Fatal("rejected checkpoint retried on the next tick")
	}
	if _, due := p.Due(later.Add(CheckpointInterval)); !due {
		t.Fatal("postponed checkpoint never retried")
	}
}

func TestPendingBatchLimits(t *testing.T) {
	var b PendingBatch
	small := Pending{Body: []byte{1}}
	for range BatchSize {
		if !b.Add(Guard{}, small) {
			t.Fatal("rejected a small body before the row limit")
		}
	}
	if b.Add(Guard{}, small) {
		t.Fatal("exceeded row limit")
	}
	b = PendingBatch{}
	large := make([]byte, maxPendingBatchBytes+1)
	if !b.Add(Guard{}, small) || !b.Add(Guard{}, Pending{Body: large[2:]}) || b.Add(Guard{}, small) {
		t.Fatal("incorrect byte limit")
	}
	b = PendingBatch{}
	if !b.Add(Guard{}, Pending{Body: large}) || b.Add(Guard{}, small) {
		t.Fatal("oversized event must fit alone")
	}
}
