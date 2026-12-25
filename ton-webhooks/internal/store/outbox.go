package store

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

func (s *Postgres) ClaimOutbox(ctx context.Context, limit int) ([]OutboxEvent, error) {
	if limit < 1 || limit > BatchSize {
		return nil, ErrInvalid
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	rows, err := tx.Query(ctx, `with selected as (select id from outbox where acked_at is null and (claim_until is null or claim_until<=clock_timestamp()) order by id limit $1 for update skip locked)
 update outbox o set claim_token=uuidv7(),claim_until=clock_timestamp()+interval '60 seconds' from selected s where o.id=s.id returning o.id::text,o.owner,o.subscription_id::text,o.kind,o.payload,o.claim_token::text,o.claim_until`, limit)
	if err != nil {
		return nil, err
	}
	var out []OutboxEvent
	for rows.Next() {
		var e OutboxEvent
		if err = rows.Scan(&e.ID, &e.OwnerID, &e.SubscriptionID, &e.Kind, &e.Payload, &e.ClaimToken, &e.ClaimUntil); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, e)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	// UPDATE RETURNING does not promise the order of the candidate CTE.
	slices.SortFunc(out, func(a, b OutboxEvent) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// AckOutbox requires a live claim for the first ACK. A replay with the same
// token succeeds even after expiry, without rewriting the acknowledged row.
func (s *Postgres) AckOutbox(ctx context.Context, acks []OutboxAck) ([]string, error) {
	if len(acks) > BatchSize {
		return nil, ErrInvalid
	}
	if len(acks) == 0 {
		return nil, nil
	}
	ids, tokens := make([]string, len(acks)), make([]string, len(acks))
	for i, a := range acks {
		ids[i], tokens[i] = a.ID, a.Token
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	// Lock each matching event once, in claim order. Check expiry after the
	// lock wait, then join back to the original pairs to retain duplicates.
	rows, err := tx.Query(ctx, `with requested as (
 select * from unnest($1::uuid[],$2::uuid[]) as a(id,claim_token)
 ), locked as materialized (
 select id,claim_token,claim_until,acked_at from outbox
 where (id,claim_token) in (select id,claim_token from requested)
 order by id for update
 ), updated as (
 update outbox o set acked_at=clock_timestamp() from locked l
 where o.id=l.id and o.claim_token=l.claim_token and l.acked_at is null and l.claim_until>clock_timestamp()
 returning o.id,o.claim_token
 ), acknowledged as (
 select id,claim_token from locked where acked_at is not null
 union all select id,claim_token from updated
 ) select r.id::text from requested r join acknowledged using(id,claim_token) order by r.id`, ids, tokens)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
