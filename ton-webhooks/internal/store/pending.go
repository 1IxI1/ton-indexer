package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

const maxPendingBatchBytes = 4 << 20

// PendingBatch bounds the bodies held by a scan before its next store write.
// One oversized event must still be delivered whole, in a batch of its own.
type PendingBatch struct {
	writes []pendingWrite
	bytes  int
}

type pendingWrite struct {
	guard   Guard
	pending Pending
}

// Add returns false if the caller must flush the current batch first.
func (b *PendingBatch) Add(g Guard, p Pending) bool {
	if len(b.writes) == BatchSize || len(b.writes) > 0 && len(p.Body) > maxPendingBatchBytes-b.bytes {
		return false
	}
	b.writes = append(b.writes, pendingWrite{g, p})
	b.bytes += len(p.Body)
	return true
}

func (s *Postgres) SavePending(ctx context.Context, g Guard, p Pending) error {
	var batch PendingBatch
	batch.Add(g, p)
	return s.SavePendingBatch(ctx, batch)[0]
}

// SavePendingBatch returns one result per Add, in input order. A stale scan
// cannot clear diagnostics or prevent other subscriptions from committing.
func (s *Postgres) SavePendingBatch(ctx context.Context, batch PendingBatch) []error {
	results := make([]error, len(batch.writes))
	s.savePendingChunk(ctx, batch.writes, results, false)
	return results
}

func (s *Postgres) savePendingChunk(ctx context.Context, writes []pendingWrite, results []error, skipBusy bool) {
	inputs := make([]progressInput, 0, len(writes))
	bodies := make([][]byte, 0, len(writes))
	seen := make(map[string]bool, len(writes))
	for i, w := range writes {
		if results[i] != nil {
			continue
		}
		g, p := w.guard, w.pending
		if seen[g.SubscriptionID] || p.DeliveryID == "" || len(p.Body) == 0 || p.EventCount <= 0 {
			results[i] = ErrInvalid
			continue
		}
		if err := forward(g.ExpectedCursor, p.CursorTo); err != nil {
			results[i] = err
			continue
		}
		input, err := encodeProgress(g, p.CursorTo)
		if err != nil {
			results[i] = err
			continue
		}
		seen[g.SubscriptionID] = true
		bodies = append(bodies, p.Body)
		input.WebhookID, input.EventCount, input.BodyIndex = p.DeliveryID, p.EventCount, len(bodies)
		inputs = append(inputs, input)
	}
	if len(inputs) == 0 {
		return
	}
	// Match clearBlocked: only a newly prepared delivery for a blocked
	// subscription clears its error and emits a single source_ready event.
	saved, err := s.writeProgress(ctx, inputs, skipBusy, `, inserted as (
 insert into pending_batches(subscription_id,config_version,webhook_id,from_cursor,to_cursor,body,event_count,body_bytes)
 select e.id,e.version,e.webhook_id,e.from_cursor,e.to_cursor,b.body,e.event_count,octet_length(b.body)
 from eligible e join unnest($3::bytea[]) with ordinality as b(body,idx) on b.idx=e.body_index
 returning subscription_id
 ), recovered as (
 update delivery_state d set blocked_reason=null,last_error=null,updated_at=clock_timestamp()
 from inserted i where d.subscription_id=i.subscription_id and d.blocked_reason is not null
 returning d.subscription_id
 ), events as (
 insert into outbox(owner,subscription_id,kind,payload)
 select e.owner,e.id,'source_ready','{}' from eligible e join recovered r on r.subscription_id=e.id
 ) select subscription_id::text from inserted`, bodies)
	// As in Renew, wait once for short writes, then skip busy rows. A single
	// locked owner can cover most of a batch; waiting per row would exhaust
	// the deadline before the other owners get a turn.
	var pg *pgconn.PgError
	if len(inputs) > 1 && ctx.Err() == nil && errors.As(err, &pg) {
		if pg.Code == "55P03" && !skipBusy {
			s.savePendingChunk(ctx, writes, results, true)
			return
		}
		// Isolate data, constraint and trigger errors after rollback. Never
		// replay a connection failure or ambiguous COMMIT.
		if pg.Code == "P0001" || strings.HasPrefix(pg.Code, "22") || strings.HasPrefix(pg.Code, "23") {
			mid := len(writes) / 2
			s.savePendingChunk(ctx, writes[:mid], results[:mid], skipBusy)
			s.savePendingChunk(ctx, writes[mid:], results[mid:], skipBusy)
			return
		}
	}
	for i, w := range writes {
		if results[i] != nil {
			continue
		}
		if err != nil {
			results[i] = err
		} else if !saved[w.guard.SubscriptionID] {
			results[i] = ErrStale
		}
	}
}
