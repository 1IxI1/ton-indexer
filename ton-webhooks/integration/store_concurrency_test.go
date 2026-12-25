//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/store"
)

// Observe the actual PostgreSQL lock wait instead of guessing goroutine timing.
func waitStoreLock(t *testing.T, f *serviceFixture, queryPattern string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		storeOK(t, f.pool.QueryRow(f.ctx, `select exists(select 1 from pg_stat_activity where datname=current_database() and pid<>pg_backend_pid() and wait_event_type='Lock' and query like $1)`, queryPattern).Scan(&waiting))
		if waiting {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("operation did not reach expected lock wait", queryPattern)
}

func TestStoreSavePendingAfterWaitingForACK(t *testing.T) {
	f := newServiceFixture(t)
	c := f.create(t, "waiting-ack")
	g := f.active(t, c)
	p := pending(g, "first")
	p.CursorTo = nextCursor(g, 110)
	storeOK(t, f.s.SavePending(f.ctx, g, p))
	a, err := f.s.ReserveAttempt(f.ctx, g, p.DeliveryID)
	storeOK(t, err)
	blocker, err := f.pool.Begin(f.ctx)
	storeOK(t, err)
	defer blocker.Rollback(context.Background())
	_, err = blocker.Exec(f.ctx, "select 1 from delivery_state where subscription_id=$1::uuid for update", c.ID)
	storeOK(t, err)
	acked := make(chan error, 1)
	go func() { acked <- f.s.ApplyResult(f.ctx, g, a.ID, store.Result{StatusCode: 200}) }()
	// ACK owns subscriptions but is held at the cursor update.
	waitStoreLock(t, f, "update delivery_state set cursor=%")
	saved := make(chan error, 1)
	go func() { saved <- f.s.SavePending(f.ctx, g, pending(g, "stale-99-to-105")) }()
	waitStoreLock(t, f, "%from subscriptions%")
	storeOK(t, blocker.Commit(f.ctx))
	storeOK(t, <-acked)
	if err = <-saved; !errors.Is(err, store.ErrStale) {
		t.Fatalf("SavePending accepted stale guard after ACK 99→110: %v", err)
	}
	current := f.get(t, c)
	if current.Cursor != p.CursorTo || current.Pending != nil {
		t.Fatal("stale range persisted after ACK", current)
	}
}

func TestStoreClaimSkipsBusyPrefix(t *testing.T) {
	for _, level := range []string{"owner", "subscription", "lease"} {
		t.Run(level, func(t *testing.T) {
			f := newServiceFixture(t)
			a, err := f.s.CreatePaused(f.ctx, createCommand("z-owner", "first"))
			storeOK(t, err)
			b, err := f.s.CreatePaused(f.ctx, createCommand("a-owner", "second"))
			storeOK(t, err)
			_, err = f.s.Resume(f.ctx, ref(a))
			storeOK(t, err)
			_, err = f.s.Resume(f.ctx, ref(b))
			storeOK(t, err)
			blocker, err := f.pool.Begin(f.ctx)
			storeOK(t, err)
			defer blocker.Rollback(context.Background())
			switch level {
			case "owner":
				_, err = blocker.Exec(f.ctx, "select 1 from owners where id=$1 for update", a.Subscription.OwnerID)
			case "subscription":
				_, err = blocker.Exec(f.ctx, "select 1 from subscriptions where id=$1::uuid for update", a.ID)
			case "lease":
				_, err = blocker.Exec(f.ctx, "select 1 from leases where subscription_id=$1::uuid for update", a.ID)
			}
			storeOK(t, err)
			claims, err := f.s.ClaimNetwork(f.ctx, "worker", 1, time.Minute, domain.Mainnet, "")
			storeOK(t, err)
			if len(claims) != 1 || claims[0].Guard.SubscriptionID != b.ID {
				t.Fatalf("busy %s hid free subscription: %+v", level, claims)
			}
		})
	}
}

type storeQueryCounter struct {
	mu      sync.Mutex
	queries []string
	batches []int
}

func (c *storeQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.queries = append(c.queries, data.SQL)
	c.mu.Unlock()
	return ctx
}
func (c *storeQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (c *storeQueryCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	c.mu.Lock()
	c.batches = append(c.batches, data.Batch.Len())
	c.mu.Unlock()
	return ctx
}
func (c *storeQueryCounter) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (c *storeQueryCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

func (c *storeQueryCounter) commits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, q := range c.queries {
		if strings.EqualFold(q, "commit") {
			n++
		}
	}
	return n
}

func (c *storeQueryCounter) reset() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.queries)
	c.queries = nil
	c.batches = nil
	return n
}

func (f *serviceFixture) tracedStore(t *testing.T) (*store.Postgres, *storeQueryCounter) {
	t.Helper()
	counter := &storeQueryCounter{}
	config := f.pool.Config()
	config.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(f.ctx, config)
	storeOK(t, err)
	t.Cleanup(pool.Close)
	storeOK(t, pool.Ping(f.ctx))
	counter.reset() // exclude connection configuration
	traced, err := store.New(pool, f.key)
	storeOK(t, err)
	return traced, counter
}

func TestStoreBatchQueryBudget(t *testing.T) {
	f := newServiceFixture(t)
	for i := 0; i < store.BatchSize; i++ {
		c := f.create(t, fmt.Sprint(i))
		_, err := f.s.Resume(f.ctx, ref(c))
		storeOK(t, err)
	}
	traced, counter := f.tracedStore(t)
	claims, err := traced.ClaimNetwork(f.ctx, "worker", store.BatchSize, time.Minute, domain.Mainnet, "")
	storeOK(t, err)
	if len(claims) != store.BatchSize {
		t.Fatal(len(claims))
	}
	count := counter.reset()
	t.Logf("Claim(64): %d SQL calls including transaction control", count)
	if count > 10 {
		t.Errorf("Claim performs per-subscription queries: %d", count)
	}
	guards := make([]store.Guard, len(claims))
	cps := make([]store.Checkpoint, len(claims))
	for i, c := range claims {
		guards[i] = c.Guard
		cps[i] = store.Checkpoint{Guard: c.Guard, To: nextCursor(c.Guard, 100)}
	}
	renewed, err := traced.Renew(f.ctx, guards, time.Minute)
	storeOK(t, err)
	if len(renewed) != len(guards) {
		t.Fatal(len(renewed))
	}
	count = counter.reset()
	t.Logf("Renew(64): %d SQL calls including transaction control", count)
	if count > 6 {
		t.Errorf("Renew performs per-subscription queries: %d", count)
	}
	for i := 0; i < 32; i++ {
		f.exec(t, "update delivery_state set blocked_reason='source_not_ready',last_error='{}' where subscription_id=$1::uuid", guards[i].SubscriptionID)
	}
	cps[62].Guard.ConfigVersion++
	cps[63].Guard.WorkerID = "foreign"
	applied, err := traced.Checkpoint(f.ctx, cps)
	storeOK(t, err)
	count = counter.reset()
	t.Logf("Checkpoint(64): %d SQL calls including transaction control", count)
	if count > 8 {
		t.Errorf("Checkpoint performs per-subscription queries: %d", count)
	}
	if len(applied) != 62 || f.count(t, "select count(*) from outbox where kind='source_ready'") != 0 || f.count(t, "select count(*) from delivery_state where blocked_reason='source_not_ready' and last_error='{}'::jsonb") != 32 {
		t.Fatal("batch dropped guards or changed source diagnostics", len(applied))
	}
	for _, cp := range applied {
		if cp.Guard.WorkerID == "foreign" || cp.Guard.ConfigVersion != 1 {
			t.Fatal("invalid guard accepted", cp)
		}
	}

	// All subscriptions match the shared read. A new pending body clears
	// only source errors; unrelated diagnostics survive until delivery.
	f.exec(t, `update delivery_state set last_error='{"code":"timeout"}' where blocked_reason is null`)
	var batch store.PendingBatch
	for i, g := range guards {
		if i < 62 {
			g.ExpectedCursor = cps[i].To
		}
		p := pending(g, g.SubscriptionID)
		p.Body = []byte(g.SubscriptionID)
		if !batch.Add(g, p) {
			t.Fatal("small bodies did not fit one batch", i)
		}
	}
	results := traced.SavePendingBatch(f.ctx, batch)
	if len(results) != store.BatchSize {
		t.Fatal("missing save results", len(results))
	}
	for _, err := range results {
		storeOK(t, err)
	}
	if commits := counter.commits(); commits != 1 {
		t.Fatal("SavePendingBatch commits", commits)
	}
	if count := counter.reset(); count > 8 {
		t.Fatal("SavePendingBatch performs per-subscription queries", count)
	}
	if f.count(t, `select count(*) from pending_batches p join delivery_state d using(subscription_id)
 where p.from_cursor=d.cursor and p.body=convert_to(p.subscription_id::text,'UTF8')`) != store.BatchSize {
		t.Fatal("pending body or cursor associated with the wrong subscription")
	}
	if f.count(t, "select count(*) from outbox where kind='source_ready'") != 32 ||
		f.count(t, "select count(*) from delivery_state where blocked_reason is not null") != 0 ||
		f.count(t, "select count(*) from delivery_state where last_error->>'code'='timeout'") != 32 {
		t.Fatal("batch did not preserve source transitions and delivery errors")
	}
}

func TestStorePendingBatchIsolatesFailures(t *testing.T) {
	f := newServiceFixture(t)
	var guards []store.Guard
	for i := range 6 {
		c := f.create(t, fmt.Sprint(i))
		guards = append(guards, f.active(t, c))
	}
	storeOK(t, f.s.SavePending(f.ctx, guards[0], pending(guards[0], "existing")))
	for _, g := range guards[1:] {
		storeOK(t, f.s.SourceState(f.ctx, g, "source_not_ready"))
	}
	var batch store.PendingBatch
	for i, g := range guards {
		p := pending(g, fmt.Sprint(i))
		switch i {
		case 1:
			g.LeaseToken++
		case 2:
			p.EventCount = 0
		case 4:
			p.DeliveryID = "existing" // unique violation rolls back the first try
		}
		if !batch.Add(g, p) {
			t.Fatal("unexpected batch limit")
		}
	}
	result := f.s.SavePendingBatch(f.ctx, batch)
	if len(result) != len(guards) || !errors.Is(result[0], store.ErrStale) || !errors.Is(result[1], store.ErrStale) ||
		!errors.Is(result[2], store.ErrInvalid) || result[3] != nil || result[4] == nil || result[5] != nil {
		t.Fatal("wrong per-subscription results", result)
	}
	if f.count(t, `select count(*) from pending_batches where webhook_id in ('existing','3','5')`) != 3 ||
		f.count(t, `select count(*) from delivery_state where blocked_reason='source_not_ready'`) != 3 ||
		f.count(t, `select count(*) from outbox where kind='source_ready'`) != 2 {
		t.Fatal("a rejected write changed pending state or readiness")
	}
}

func TestStorePendingBatchWaitsOnceForBusyOwner(t *testing.T) {
	f := newServiceFixture(t)
	var batch store.PendingBatch
	for i, owner := range []string{"alice", "alice", "bob"} {
		c, err := f.s.CreatePaused(f.ctx, createCommand(owner, fmt.Sprint(i)))
		storeOK(t, err)
		g := f.active(t, c)
		if !batch.Add(g, pending(g, c.ID)) {
			t.Fatal("unexpected batch limit")
		}
	}
	traced, counter := f.tracedStore(t)
	blocker, err := f.pool.Begin(f.ctx)
	storeOK(t, err)
	defer blocker.Rollback(context.Background())
	_, err = blocker.Exec(f.ctx, `select id from owners where id='alice' for update`)
	storeOK(t, err)
	results := traced.SavePendingBatch(f.ctx, batch)
	if len(results) != 3 || results[0] == nil || results[1] == nil || results[2] != nil {
		t.Fatal("busy owner held back a free subscription", results)
	}
	// One lock timeout and rollback, then a single SKIP LOCKED transaction.
	if calls := counter.reset(); calls > 11 {
		t.Fatal("repeated lock waits for the same owner", calls)
	}
	if f.count(t, `select count(*) from pending_batches p join subscriptions s on p.subscription_id=s.id where s.owner='bob'`) != 1 {
		t.Fatal("missing free owner's delivery")
	}
}

func TestStoreClaimRefillsAcrossCandidateBatches(t *testing.T) {
	f := newServiceFixture(t)
	var ids []string
	for i := 0; i < store.BatchSize; i++ {
		c, err := f.s.CreatePaused(f.ctx, createCommand("z-owner", fmt.Sprint(i)))
		storeOK(t, err)
		_, err = f.s.Resume(f.ctx, ref(c))
		storeOK(t, err)
		ids = append(ids, c.ID)
	}
	next, err := f.s.CreatePaused(f.ctx, createCommand("a-owner", "beyond-prefix"))
	storeOK(t, err)
	_, err = f.s.Resume(f.ctx, ref(next))
	storeOK(t, err)
	blocker, err := f.pool.Begin(f.ctx)
	storeOK(t, err)
	defer blocker.Rollback(context.Background())
	_, err = blocker.Exec(f.ctx, "select 1 from subscriptions where id=any($1::uuid[]) order by id for update", ids)
	storeOK(t, err)
	claims, err := f.s.ClaimNetwork(f.ctx, "worker", 1, time.Minute, domain.Mainnet, "")
	storeOK(t, err)
	if len(claims) != 1 || claims[0].Guard.SubscriptionID != next.ID {
		t.Fatal("free subscription beyond a full locked batch was starved", claims)
	}
}

func TestStoreACKRejectsInconsistentPendingCursor(t *testing.T) {
	f := newServiceFixture(t)
	c := f.create(t, "cursor-cas")
	g := f.active(t, c)
	p := pending(g, "invalid-old-pending")
	storeOK(t, f.s.SavePending(f.ctx, g, p))
	a, err := f.s.ReserveAttempt(f.ctx, g, p.DeliveryID)
	storeOK(t, err)
	// Simulate an inconsistent persisted cursor: ACK must never move backwards.
	f.exec(t, `update delivery_state set cursor=jsonb_set(cursor,'{mc_seqno}','110') where subscription_id=$1::uuid`, c.ID)
	if err = f.s.ApplyResult(f.ctx, g, a.ID, store.Result{StatusCode: 200}); !errors.Is(err, store.ErrStale) {
		t.Fatal("ACK accepted inconsistent from_cursor", err)
	}
	if f.get(t, c).Cursor.MCSeqno != 110 {
		t.Fatal("ACK rolled back inconsistent pending")
	}
}

func TestStoreClaimReturnsCommittedWindowsOnLaterFailure(t *testing.T) {
	f := newServiceFixture(t)
	var blocked []string
	var firstFree store.CreatedSubscription
	for i := 0; i < store.BatchSize; i++ {
		c := f.create(t, fmt.Sprint(i))
		_, err := f.s.Resume(f.ctx, ref(c))
		storeOK(t, err)
		if i < store.BatchSize-1 {
			blocked = append(blocked, c.ID)
		} else {
			firstFree = c
		}
	}
	later := f.create(t, "fail-next-window")
	_, err := f.s.Resume(f.ctx, ref(later))
	storeOK(t, err)
	f.exec(t, `create function fail_later_claim() returns trigger language plpgsql as $$begin
 if new.subscription_id='`+later.ID+`'::uuid then raise exception 'injected claim failure'; end if; return new; end$$`)
	f.exec(t, `create trigger fail_later before update on leases for each row execute function fail_later_claim()`)
	blocker, err := f.pool.Begin(f.ctx)
	storeOK(t, err)
	defer blocker.Rollback(context.Background())
	_, err = blocker.Exec(f.ctx, "select 1 from subscriptions where id=any($1::uuid[]) order by id for update", blocked)
	storeOK(t, err)
	claims, err := f.s.ClaimNetwork(f.ctx, "worker", 2, time.Minute, domain.Mainnet, "")
	if err == nil || len(claims) != 1 || claims[0].Guard.SubscriptionID != firstFree.ID {
		t.Fatal("lost committed claim after refill failure", claims, err)
	}
	if f.get(t, firstFree).Lease.Guard.WorkerID != "worker" || f.get(t, later).Lease.Guard.WorkerID != "" {
		t.Fatal("partial result differs from committed state")
	}
}
