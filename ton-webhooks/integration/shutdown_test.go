//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/store"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/worker"
)

func TestWorkerShutdownFinishesHTTPAndACK(t *testing.T) {
	f := newServiceFixture(t)
	rf := newReaderFixture(t)
	c := f.create(t, "shutdown")
	g := f.active(t, c)
	storeOK(t, f.s.SavePending(f.ctx, g, pending(g, "drain")))
	storeOK(t, f.s.Release(f.ctx, g))
	started := make(chan context.Context, 1)
	finish := make(chan struct{})
	sender := senderFunc(func(ctx context.Context, a store.Attempt) (store.Result, error) {
		started <- ctx
		select {
		case <-finish:
			return store.Result{StatusCode: 204}, nil
		case <-ctx.Done():
			return store.Result{}, ctx.Err()
		}
	})
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	w := &worker.Worker{Store: f.s, Reader: newAvailableReader(rf), Sender: sender, Network: domain.Mainnet, ID: "drain", Enabled: func() bool { return true }}
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	var sending context.Context
	select {
	case sending = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP not started")
	}
	cancel()
	select {
	case <-sending.Done():
		t.Fatal("shutdown canceled an in-flight request")
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	select {
	case err := <-done:
		storeOK(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not drain")
	}
	state := f.get(t, c)
	if state.Pending != nil || state.Cursor != complete(105) {
		t.Fatal("graceful shutdown lost HTTP acknowledgement", state)
	}
}

func TestWorkerShutdownCheckpointsEmptyRangesBeforeRetention(t *testing.T) {
	f := newServiceFixture(t)
	rf := newReaderFixture(t)
	var guards []store.Guard
	for _, key := range []string{"empty-a", "empty-b"} {
		cmd := createCommand("alice", key)
		cmd.Addresses = nil
		c, err := f.s.CreatePaused(f.ctx, cmd)
		storeOK(t, err)
		g := f.active(t, c)
		storeOK(t, f.s.SourceState(f.ctx, g, "source_not_ready"))
		guards = append(guards, g)
	}
	for _, g := range guards {
		storeOK(t, f.s.Release(f.ctx, g))
	}
	sender := senderFunc(func(context.Context, store.Attempt) (store.Result, error) {
		t.Error("empty scan attempted delivery")
		return store.Result{}, nil
	})
	stop := runWorker(t, &worker.Worker{Store: f.s, Reader: newAvailableReader(rf), Sender: sender, Network: domain.Mainnet, ID: "empty", Enabled: func() bool { return true }})
	// Recovery is recorded after advancing local progress. Stop before the
	// first periodic checkpoint, while both persisted cursors are still 99.
	eventually(t, func() bool { return f.count(t, `select count(*) from outbox where kind='source_ready'`) == 2 })
	if f.count(t, `select count(*) from delivery_state where cursor->>'mc_seqno'='99'`) != 2 {
		t.Fatal("empty progress was checkpointed early")
	}
	stop()
	if f.count(t, `select count(*) from leases where worker_id is not null`) != 0 {
		t.Fatal("shutdown left a lease that would suppress expiry")
	}
	// The hot boundary has now moved past block 100, but both scans already
	// verified through 103. Retention must not expire either subscription.
	_, err := f.s.CheckRetention(f.ctx, domain.Mainnet, 103, 103, 0, "")
	storeOK(t, err)
	if f.count(t, `select count(*) from subscriptions where status='active'`) != 2 ||
		f.count(t, `select count(*) from delivery_state where cursor->>'mc_seqno'='103'`) != 2 ||
		f.count(t, `select count(distinct xmin::text) from delivery_state`) != 1 {
		t.Fatal("shutdown lost or split the empty progress checkpoint")
	}
}
