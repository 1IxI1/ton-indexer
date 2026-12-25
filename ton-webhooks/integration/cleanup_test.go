//go:build integration

package integration

import (
	"slices"
	"testing"
)

func TestCleanupDrainsMultipleBatches(t *testing.T) {
	f := newServiceFixture(t)
	f.exec(t, `insert into outbox(owner,kind,payload,acked_at) select 'alice','status_changed','{}',clock_timestamp()-interval '8 days' from generate_series(1,3500)`)
	// Nobody consumed these: they expire by age, as acknowledged ones do.
	f.exec(t, `insert into outbox(owner,kind,payload,created_at) select 'alice','status_changed','{}',clock_timestamp()-interval '8 days' from generate_series(1,2500)`)
	f.exec(t, `insert into outbox(owner,kind,payload,created_at) values('alice','status_changed','{}',clock_timestamp()-interval '6 days')`)
	f.exec(t, `insert into outbox(owner,kind,payload) values('alice','status_changed','{}')`)
	traced, counter := f.tracedStore(t)
	storeOK(t, traced.Cleanup(f.ctx))
	// Four passes drain 3500 ACKs and 2500 unclaimed rows, one confirms EOF.
	if !slices.Equal(counter.batches, []int{4, 4, 4, 4, 4}) || counter.commits() != 5 {
		t.Fatal("unexpected cleanup batches or commits", counter.batches, counter.commits())
	}
	if n := f.count(t, "select count(*) from outbox where acked_at is null and created_at>clock_timestamp()-interval '7 days'"); n != 2 {
		t.Fatalf("cleanup removed a recent unacknowledged event: %d", n)
	}
	if n := f.count(t, "select count(*) from outbox"); n != 2 {
		t.Fatalf("cleanup left expired rows: %d", n)
	}
}

func TestCleanupBatchRollsBackOnLaterFailure(t *testing.T) {
	f := newServiceFixture(t)
	f.exec(t, `insert into outbox(owner,kind,payload,created_at,acked_at)
 values('alice','status_changed','{}',now()-interval '9 days',now()-interval '8 days'),
       ('alice','status_changed','{}',now()-interval '8 days',null)`)
	f.exec(t, `create function reject_unacked_delete() returns trigger language plpgsql as $$begin
 if old.acked_at is null then raise exception 'injected cleanup failure'; end if; return old; end$$;
 create trigger reject_unacked_delete before delete on outbox for each row execute function reject_unacked_delete()`)
	if err := f.s.Cleanup(f.ctx); err == nil || f.count(t, `select count(*) from outbox`) != 2 {
		t.Fatal("an error in the third delete did not roll back the entire pass", err)
	}
}
