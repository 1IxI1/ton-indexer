package v2

import (
	"context"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

// Hold the only worker until all hints have reached its queue.
func drainQueuedHints[T interface {
	jobKey() string
	priority() jobPriority
}](t *testing.T, hints []T, collect func(T, []string, map[string]T) (T, []string)) []T {
	t.Helper()
	var got []T
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		release := make(chan struct{})
		first := true
		pool := newBatchingKeyedWorkerPool(ctx, "test", 1, len(hints), collect, func(_ context.Context, job T) {
			if first {
				first = false
				<-release
				return
			}
			got = append(got, job)
		})
		var empty T
		pool.Enqueue(ctx, "worker", "running", normalPriority, empty)
		synctest.Wait()
		for _, hint := range hints {
			pool.Enqueue(ctx, "worker", hint.jobKey(), hint.priority(), hint)
		}
		close(release)
		synctest.Wait()
	})
	return got
}

func TestTraceQueueKeepsNewestPayloadAtFinalizedPriority(t *testing.T) {
	root := transactionHint{TraceKey: "trace", UpdateSeq: 7, UpdateFinality: indexModels.FinalityStateFinalized}
	child := transactionHint{TraceKey: "trace", UpdateSeq: 8, UpdateFinality: indexModels.FinalityStateConfirmed,
		TraceFinality: indexModels.FinalityStateConfirmed, Accounts: []indexModels.AccountAddress{replayAddress(2)}}
	pending := transactionHint{TraceKey: "trace", UpdateSeq: 8, UpdateFinality: indexModels.FinalityStatePending}
	other := transactionHint{TraceKey: "other", UpdateSeq: 1, UpdateFinality: indexModels.FinalityStateConfirmed}
	late := child
	late.UpdateSeq = 6
	for _, updates := range [][]transactionHint{{root, child}, {child, late, root}} {
		// The other confirmed job queued first. The trace must retain its
		// finalized slot even though its latest update is confirmed.
		got := drainQueuedHints(t, append([]transactionHint{other, pending}, updates...), nil)
		if !reflect.DeepEqual(got, []transactionHint{child, other, pending}) {
			t.Fatalf("unexpected transaction queue: %+v", got)
		}
		if err := validateTraceHintVersion(map[string]string{"update_seq": "8"}, got[0].UpdateSeq); err != nil {
			t.Fatal(err)
		}
	}

	old := actionsHint{TraceKey: "trace", UpdateSeq: 7, UpdateFinality: indexModels.FinalityStateFinalized}
	current := actionsHint{TraceKey: "trace", UpdateSeq: 8, UpdateFinality: indexModels.FinalityStateConfirmed,
		ActionsUpdated: true, ActionTypesAndAccounts: []actionRoute{{Type: "ton_transfer"}}}
	for _, updates := range [][]actionsHint{{old, current}, {current, old}} {
		if got := drainQueuedHints(t, updates, nil); !reflect.DeepEqual(got, []actionsHint{current}) {
			t.Fatalf("unexpected action queue: %+v", got)
		}
	}
}

func TestKeyedWorkerPoolPrioritizesCommittedWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	releaseFirst := make(chan struct{})
	processed := make(chan string, 3)

	pool := newKeyedWorkerPool(ctx, "test", 1, 4,
		func(_ context.Context, job string) {
			if job == "running" {
				close(started)
				<-releaseFirst
			}
			processed <- job
		})

	pool.Enqueue(ctx, "trace", "running", normalPriority, "running")
	<-started
	pool.Enqueue(ctx, "trace", "pending", normalPriority, "pending")
	pool.Enqueue(ctx, "trace", "snapshot", finalizedPriority, "finalized")
	close(releaseFirst)

	assertNextJob(t, processed, "running")
	assertNextJob(t, processed, "finalized")
	assertNextJob(t, processed, "pending")
}

func TestKeyedWorkerPoolKeepsLatestPendingWorkWhenQueueIsFull(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	releaseFirst := make(chan struct{})
	processed := make(chan string, 2)

	pool := newKeyedWorkerPool(ctx, "test", 1, 1,
		func(_ context.Context, job string) {
			if job == "running" {
				close(started)
				<-releaseFirst
			}
			processed <- job
		})

	pool.Enqueue(ctx, "trace", "running", normalPriority, "running")
	<-started
	pool.Enqueue(ctx, "trace", "pending", normalPriority, "old-pending")
	pool.Enqueue(ctx, "trace", "pending", normalPriority, "latest-pending")
	close(releaseFirst)

	assertNextJob(t, processed, "running")
	assertNextJob(t, processed, "latest-pending")
}

func TestKeyedWorkerPoolReplacesWaitingConfirmedWithFinalized(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	releaseFirst := make(chan struct{})
	processed := make(chan string, 4)

	pool := newKeyedWorkerPool(ctx, "test", 1, 4,
		func(_ context.Context, job string) {
			if job == "running" {
				close(started)
				<-releaseFirst
			}
			processed <- job
		})

	pool.Enqueue(ctx, "trace", "running", normalPriority, "running")
	<-started
	pool.Enqueue(ctx, "trace", "snapshot", confirmedPriority, "confirmed")
	pool.Enqueue(ctx, "trace", "snapshot", finalizedPriority, "finalized")
	pool.Enqueue(ctx, "trace", "sentinel", normalPriority, "sentinel")
	close(releaseFirst)

	assertNextJob(t, processed, "running")
	assertNextJob(t, processed, "finalized")
	assertNextJob(t, processed, "sentinel")
}

func TestKeyedWorkerPoolDoesNotOverflowFinalizedQueueWhenPromoting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	releaseRunning := make(chan struct{})
	defer close(releaseRunning)

	pool := newKeyedWorkerPool(ctx, "test", 1, 1,
		func(_ context.Context, job string) {
			if job == "running" {
				close(started)
				<-releaseRunning
			}
		})

	pool.Enqueue(ctx, "trace", "running", normalPriority, "running")
	<-started
	pool.Enqueue(ctx, "trace", "snapshot", confirmedPriority, "confirmed")
	pool.Enqueue(ctx, "trace", "other-finalized", finalizedPriority, "other-finalized")

	canceledCtx, cancelEnqueue := context.WithCancel(ctx)
	cancelEnqueue()
	if pool.Enqueue(canceledCtx, "trace", "snapshot", finalizedPriority, "finalized") {
		t.Fatal("promotion must wait when the finalized queue is full")
	}

	worker := &pool.workers[0]
	worker.mu.Lock()
	finalizedCount := len(worker.order[finalizedPriority])
	confirmedSnapshot := worker.jobs[confirmedPriority]["snapshot"]
	worker.mu.Unlock()

	if finalizedCount != 1 {
		t.Fatalf("finalized queue exceeded its capacity: got %d jobs, want 1", finalizedCount)
	}
	if confirmedSnapshot != "confirmed" {
		t.Fatalf("waiting confirmed snapshot was changed: got %q", confirmedSnapshot)
	}
}

func assertNextJob(t *testing.T, processed <-chan string, expected string) {
	t.Helper()

	select {
	case actual := <-processed:
		if actual != expected {
			t.Fatalf("expected %q, got %q", expected, actual)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %q", expected)
	}
}
