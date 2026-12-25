package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
)

type progressInput struct {
	ID      string          `json:"id"`
	Worker  string          `json:"worker"`
	Token   int64           `json:"token"`
	Version int64           `json:"version"`
	From    json.RawMessage `json:"from_cursor"`
	To      json.RawMessage `json:"to_cursor"`
	// Only pending deliveries have a body. Its bytes travel separately from JSON.
	WebhookID  string `json:"webhook_id,omitempty"`
	EventCount int    `json:"event_count,omitempty"`
	BodyIndex  int    `json:"body_index,omitempty"`
}

func encodeProgress(g Guard, cursor domain.Cursor) (progressInput, error) {
	from, err := encodeCursor(g.ExpectedCursor)
	if err != nil {
		return progressInput{}, err
	}
	to, err := encodeCursor(cursor)
	return progressInput{ID: g.SubscriptionID, Worker: g.WorkerID, Token: g.LeaseToken, Version: g.ConfigVersion, From: from, To: to}, err
}

// Checkpoint skips stale guards. A failed SQL chunk does not stop later chunks.
// Only returned positions have committed; all others must be re-read or retried.
// This may persist progress read before a source outage, so it never changes
// source diagnostics or emits readiness events.
func (s *Postgres) Checkpoint(ctx context.Context, checkpoints []Checkpoint) ([]Checkpoint, error) {
	checkpoints = slices.Clone(checkpoints)
	slices.SortFunc(checkpoints, func(a, b Checkpoint) int {
		if a.Guard.SubscriptionID < b.Guard.SubscriptionID {
			return -1
		}
		if a.Guard.SubscriptionID > b.Guard.SubscriptionID {
			return 1
		}
		return 0
	})
	for i, c := range checkpoints {
		if err := forward(c.Guard.ExpectedCursor, c.To); err != nil {
			return nil, err
		}
		if i > 0 && c.Guard.SubscriptionID == checkpoints[i-1].Guard.SubscriptionID {
			return nil, ErrInvalid
		}
	}
	var out []Checkpoint
	var failures []error
	for start := 0; start < len(checkpoints); start += BatchSize {
		applied, err := s.checkpointBatch(ctx, checkpoints[start:min(start+BatchSize, len(checkpoints))])
		if err != nil {
			failures = append(failures, err)
		} else {
			out = append(out, applied...)
		}
	}
	return out, errors.Join(failures...)
}
func (s *Postgres) checkpointBatch(ctx context.Context, checkpoints []Checkpoint) ([]Checkpoint, error) {
	inputs := make([]progressInput, len(checkpoints))
	for i, c := range checkpoints {
		input, err := encodeProgress(c.Guard, c.To)
		if err != nil {
			return nil, err
		}
		inputs[i] = input
	}
	saved, err := s.writeProgress(ctx, inputs, false, `update delivery_state d set cursor=e.to_cursor,updated_at=clock_timestamp()
 from eligible e where d.subscription_id=e.id returning d.subscription_id::text`)
	if err != nil {
		return nil, err
	}
	var out []Checkpoint
	for _, c := range checkpoints {
		if saved[c.Guard.SubscriptionID] {
			out = append(out, c)
		}
	}
	return out, nil
}

// Empty progress and pending bodies share the scan guard. Take ordered locks
// first, then read the current cursor and pending state in a fresh statement
// so an ACK or configuration change committed during a lock wait is visible.
func (s *Postgres) writeProgress(ctx context.Context, inputs []progressInput, skipBusy bool, statement string, args ...any) (map[string]bool, error) {
	ids := make([]string, len(inputs))
	for i, input := range inputs {
		ids[i] = input.ID
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return nil, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	ids, err = lockBatch(ctx, tx, ids, skipBusy)
	if err != nil {
		return nil, err
	}
	const eligible = `with eligible as materialized (
 select s.owner,g.* from
 jsonb_to_recordset($2::jsonb) as g(id uuid,worker text,token bigint,version bigint,from_cursor jsonb,to_cursor jsonb,
 webhook_id text,event_count integer,body_index integer)
 join subscriptions s on s.id=g.id join owners o on o.id=s.owner
 join delivery_state d on d.subscription_id=s.id join leases l on l.subscription_id=s.id
 where s.id=any($1::uuid[]) and s.status='active' and not o.suspended
 and s.config_version=g.version and d.cursor=g.from_cursor and g.worker<>'' and l.worker_id=g.worker and l.lease_token=g.token
 and l.lease_until>clock_timestamp() and not exists(select 1 from pending_batches p where p.subscription_id=s.id)
 ) `
	rows, err := tx.Query(ctx, eligible+statement, append([]any{ids, raw}, args...)...)
	if err != nil {
		return nil, err
	}
	applied, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	saved := make(map[string]bool, len(applied))
	for _, id := range applied {
		saved[id] = true
	}
	return saved, nil
}

// ScanProgress is worker-local empty progress, never an API cursor. It performs
// no writes per block. The worker sends Due checkpoints in bounded batches and
// calls Observe with the resulting persisted state after a successful commit.
type ScanProgress struct {
	guard        Guard
	scan         domain.Cursor
	checkpointAt time.Time
	initialized  bool
}

func (p *ScanProgress) Observe(g Guard, now time.Time) {
	if !p.initialized || p.guard != g {
		p.guard, p.scan, p.checkpointAt, p.initialized = g, g.ExpectedCursor, now, true
	}
}
func (p *ScanProgress) Advance(g Guard, to domain.Cursor) error {
	if !p.initialized || p.guard != g {
		return ErrStale
	}
	if err := forward(p.scan, to); err != nil {
		return err
	}
	p.scan = to
	return nil
}

// Postpone delays the next checkpoint by a full interval. The worker calls it
// when a due checkpoint was not applied: a pending batch or a changed guard
// rejects it until the next ACK or refresh, which would otherwise retry it on
// every scheduler tick.
func (p *ScanProgress) Postpone(now time.Time) { p.checkpointAt = now }
func (p *ScanProgress) Cursor() domain.Cursor  { return p.scan }

// Checkpoint returns only verified, unsaved progress, even before the interval
// elapses. A newly claimed subscription may not yet have been observed.
func (p *ScanProgress) Checkpoint() (Checkpoint, bool) {
	return Checkpoint{p.guard, p.scan}, p.initialized && p.scan != p.guard.ExpectedCursor
}
func (p *ScanProgress) Due(now time.Time) (Checkpoint, bool) {
	cp, advanced := p.Checkpoint()
	return cp, advanced && !now.Before(p.checkpointAt.Add(CheckpointInterval))
}
func (p *ScanProgress) Guard() Guard { return p.guard }
