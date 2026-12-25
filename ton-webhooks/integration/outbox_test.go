//go:build integration

package integration

import (
	"slices"
	"testing"

	"github.com/toncenter/ton-indexer/ton-webhooks/internal/store"
)

func TestOutboxClaimReturnsEventsInOrder(t *testing.T) {
	f := newServiceFixture(t)
	f.exec(t, `insert into outbox(owner,kind,payload) select 'alice','status_changed','{}' from generate_series(1,100)`)
	events, err := f.s.ClaimOutbox(f.ctx, 64)
	storeOK(t, err)
	if len(events) != 64 {
		t.Fatal("claim size", len(events))
	}
	for n := 1; n < len(events); n++ {
		if events[n].ID < events[n-1].ID {
			t.Fatal("unordered claim")
		}
	}
}

func TestOutboxBatchACKAndExpiredReplay(t *testing.T) {
	f := newServiceFixture(t)
	f.exec(t, `insert into outbox(owner,kind,payload) select 'alice','status_changed','{}' from generate_series(1,64)`)
	events, err := f.s.ClaimOutbox(f.ctx, store.BatchSize)
	storeOK(t, err)
	if len(events) != store.BatchSize {
		t.Fatal("claim size", len(events))
	}
	acks := make([]store.OutboxAck, len(events))
	var want []string
	for i, e := range events {
		acks[len(events)-1-i] = store.OutboxAck{ID: e.ID, Token: e.ClaimToken}
		if i != 0 {
			want = append(want, e.ID)
		}
	}
	f.exec(t, `update outbox set claim_until=clock_timestamp()-interval '1 second' where id=$1::uuid`, events[0].ID)
	traced, counter := f.tracedStore(t)
	got, err := traced.AckOutbox(f.ctx, acks)
	storeOK(t, err)
	if !slices.Equal(got, want) {
		t.Fatal("unexpected ACK order or expired claim accepted", got)
	}
	if calls := counter.reset(); calls != 4 {
		t.Fatal("expected one ACK statement plus BEGIN, SET and COMMIT, got", calls)
	}
	f.exec(t, `update outbox set claim_until=clock_timestamp()-interval '1 second'`)
	f.exec(t, `create function reject_rewrite() returns trigger language plpgsql as $$begin raise exception 'rewrote ACK'; end$$;
 create trigger reject_rewrite before update on outbox for each row execute function reject_rewrite()`)
	first, last := events[1], events[len(events)-1]
	got, err = traced.AckOutbox(f.ctx, []store.OutboxAck{
		{ID: last.ID, Token: last.ClaimToken},
		{ID: first.ID, Token: last.ClaimToken},
		{ID: first.ID, Token: first.ClaimToken},
		{ID: events[0].ID, Token: events[0].ClaimToken},
		{ID: first.ID, Token: first.ClaimToken},
	})
	storeOK(t, err)
	if !slices.Equal(got, []string{first.ID, first.ID, last.ID}) {
		t.Fatal("replay lost duplicates or accepted an invalid token", got)
	}
}
