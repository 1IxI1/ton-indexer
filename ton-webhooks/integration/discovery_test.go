//go:build integration

package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
	"github.com/toncenter/ton-indexer/ton-index-go/index/strict"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/delivery"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/source"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/store"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/worker"
)

func TestDiscoveryQueryCount(t *testing.T) {
	f, c, r, _ := fullJetton(t, "standalone")
	f.exec(t, "delete from blocks where seqno=101") // Leave the transaction in place.
	trace := &benchTrace{}
	f.pool = benchPool(t, f.pool, trace)
	r.Pool = f.pool
	txs := f.session(t, 10)
	jettons := openJetton(t, f, r, 10)
	for _, tc := range []struct {
		mc           int32
		txs, jettons int
	}{{c.Receiver.MC, 2, 1}, {102, 0, 0}, {101, 0, 0}} {
		trace.count.Store(0)
		td, err := txs.Discover(f.ctx, complete(tc.mc-1))
		storeOK(t, err)
		if got := trace.count.Load(); got != 1 || len(td.Candidates()) != tc.txs {
			t.Fatalf("transactions at %d: %d queries, %d candidates", tc.mc, got, len(td.Candidates()))
		}
		tp, err := txs.Materialize(f.ctx, td.Select(nil), source.TransactionFilter{})
		storeOK(t, err)
		trace.count.Store(0)
		jd, err := jettons.Discover(f.ctx, jettonStart(tc.mc))
		storeOK(t, err)
		if got := trace.count.Load(); got != 1 || len(jd.Candidates()) != tc.jettons {
			t.Fatalf("jettons at %d: %d queries, %d candidates", tc.mc, got, len(jd.Candidates()))
		}
		jp, err := jettons.Materialize(f.ctx, jd.Select(nil))
		storeOK(t, err)
		for _, page := range []source.Page{tp, jp} {
			if tc.mc == 101 {
				if page.Status != source.NotReady || page.Reason != "missing_mc_block" || page.ScannedThrough.MCSeqno != 100 || !page.ScannedThrough.BlockComplete {
					t.Fatal("advanced past missing block", page)
				}
			} else if page.Status != source.Ready || !page.ScannedThrough.BlockComplete || page.ScannedThrough.MCSeqno != tc.mc {
				t.Fatal("failed to complete block", page)
			}
		}
	}
}

func TestJettonLookaheadAndOlderOutgoing(t *testing.T) {
	f, c, r, filter := fullJetton(t, "standalone")
	start := jettonStart(c.Receiver.MC)
	read := func(after domain.Cursor) (source.Page, error) {
		s := openJetton(t, f, r, 1)
		defer s.Close(f.ctx)
		return s.Read(f.ctx, after, filter)
	}
	hash := base64.StdEncoding.EncodeToString(make([]byte, 32))
	lt := c.Receiver.LT + 1
	receiver := jsonWith(t, c.Row["receiver"], map[string]any{"hash": hash, "lt": lt})
	f.exec(t, "insert into transactions select * from json_populate_record(null::transactions,$1::json)", string(receiver))
	if p, err := read(start); !errors.Is(err, strict.ErrSourceNotReady) || p.ScannedThrough != start {
		t.Fatal("missing input on lookahead was ignored", p, err)
	}

	// The second receiver has two possible senders in different partitions.
	// Its sender context must only affect the next page.
	f.exec(t, "create table messages_old partition of messages for values from (100) to (101)")
	in := jsonWith(t, c.Row["incoming"], map[string]any{"tx_hash": hash, "tx_lt": lt, "msg_hash": hash})
	f.exec(t, "insert into messages select * from json_populate_record(null::messages,$1::json)", string(in))
	for _, mc := range []int32{100, c.Receiver.MC} {
		out := jsonWith(t, c.Row["outgoing"], map[string]any{"msg_hash": hash, "mc_seqno": mc})
		f.exec(t, "insert into messages select * from json_populate_record(null::messages,$1::json)", string(out))
	}
	p, err := read(start)
	if err != nil || p.Status != source.Ready || p.ScannedThrough.BlockComplete || len(jettonEvents(p)) != 1 {
		t.Fatal("lookahead sender affected the first receiver", p, err)
	}
	if next, err := read(p.ScannedThrough); !errors.Is(err, strict.ErrSourceNotReady) || next.ScannedThrough != p.ScannedThrough {
		t.Fatal("missed ambiguous outgoing link across partitions", next, err)
	}
}

// Compare the sender lookup in isolation on a disposable history database.
// The alternative stores every outgoing position and must also pay for
// inserting and retiring those rows when history partitions rotate.
func TestJettonOutgoingLookupPlans(t *testing.T) {
	if os.Getenv("WEBHOOKS_BENCHMARK_PROFILE") != "jetton_outgoing" {
		t.Skip("set WEBHOOKS_BENCHMARK_PROFILE=jetton_outgoing for EXPLAIN ANALYZE")
	}
	f := newReaderFixture(t)
	// Thirteen ranges plus the default partition (MC 100).
	for mc := 101; mc <= 113; mc++ {
		f.exec(t, fmt.Sprintf("create table messages_%d partition of messages for values from (%d) to (%d)", mc, mc, mc+1))
	}
	f.exec(t, `insert into messages(tx_hash,tx_lt,mc_seqno,msg_hash,direction,source,destination)
		select h,n,mc,h,'out',('0:'||repeat('00',32))::tonaddr,('0:'||repeat('01',32))::tonaddr
		from (select mc,n,encode(sha256((mc*1024+n)::text::bytea),'base64')::tonhash h
			from generate_series(100,113) mc cross join generate_series(1,1024) n) t;
		create temp table probes as select msg_hash from messages
			where (mc_seqno=113 and tx_lt<=127) or (mc_seqno=110 and tx_lt=128);
		insert into messages(tx_hash,tx_lt,mc_seqno,msg_hash,direction,source,destination)
			select tx_hash,tx_lt,100,msg_hash,direction,source,destination from messages where mc_seqno=113 and tx_lt=1;
		create table outgoing_positions(msg_hash tonhash,mc_seqno integer,tx_lt bigint,tx_hash tonhash,
			primary key(msg_hash,mc_seqno,tx_lt,tx_hash));
		create index on outgoing_positions(mc_seqno);
		analyze messages; analyze probes`)
	explain := func(name, query string) {
		t.Helper()
		var plan string
		storeOK(t, f.admin.QueryRow(f.ctx, "explain (analyze, buffers, wal, timing off, format json) "+query).Scan(&plan))
		t.Logf("%s: %s", name, plan)
	}
	explain("index outgoing positions", `insert into outgoing_positions
		select msg_hash,mc_seqno,tx_lt,tx_hash from messages where direction='out'`)
	f.exec(t, "analyze outgoing_positions")
	const projection = `select I.msg_hash,O.mc_seqno,O.tx_lt,O.tx_hash,O.source,O.destination from probes I `
	const direct = projection + `left join lateral (
		select mc_seqno,tx_lt,tx_hash,source,destination from messages
		where msg_hash=I.msg_hash and direction='out' and mc_seqno<=113 limit 2) O on true`
	const mapped = projection + `left join lateral (
		select mc_seqno,tx_lt,tx_hash from outgoing_positions
		where msg_hash=I.msg_hash and mc_seqno<=113 limit 2) P on true
		left join messages O on O.mc_seqno=P.mc_seqno and O.tx_lt=P.tx_lt and O.tx_hash=P.tx_hash
			and O.msg_hash=I.msg_hash and O.direction='out'`
	explain("partitioned messages", direct)
	explain("global positions and message fetch", mapped)
	var same bool
	storeOK(t, f.admin.QueryRow(f.ctx, `with a as (`+direct+`), b as (`+mapped+`)
		select (select count(tx_hash) from a)=129 and not exists (
			(select * from a except all select * from b) union all (select * from b except all select * from a))`).Scan(&same))
	if !same {
		t.Fatal("lookup lost a delayed sender or a duplicate position")
	}
	explain("retire oldest positions", "delete from outgoing_positions where mc_seqno=100")
}

// Count full transaction rows fetched, including any discarded before delivery.
type payloadTrace struct{ rows atomic.Int64 }

func (p *payloadTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, rowdata.TransactionsColumns) {
		return context.WithValue(ctx, p, true)
	}
	return ctx
}

func (p *payloadTrace) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryEndData) {
	if ctx.Value(p) == true {
		p.rows.Add(q.CommandTag.RowsAffected())
	}
}

func TestTransactionMaterializationPerAck(t *testing.T) {
	for _, tc := range []struct{ events, rows int }{{1, 64}, {17, 10}} {
		t.Run(fmt.Sprintf("events=%d/rows=%d", tc.events, tc.rows), func(t *testing.T) {
			f, rf := newServiceFixture(t), newReaderFixture(t)
			rf.exec(t, `create temp table template as select * from transactions where mc_block_seqno=100 limit 1;
				delete from transactions;
				insert into transactions select (jsonb_populate_record(null::transactions, to_jsonb(t) ||
					jsonb_build_object('hash',encode(decode(lpad(to_hex(n),64,'0'),'hex'),'base64'),'lt',1000))).*
				from template t cross join generate_series(1,64) n;
				update _ton_indexer_progress set finalized_mc_seqno=100`)
			trace := &payloadTrace{}
			cfg := rf.pool.Config()
			cfg.ConnConfig.Tracer = trace
			pool, err := pgxpool.NewWithConfig(rf.ctx, cfg)
			storeOK(t, err)
			t.Cleanup(pool.Close)
			reader := rf.reader()
			reader.Pool = pool
			cmd := createCommand("alice", "bounded")
			cmd.Config.MaxEvents = tc.events
			sub, err := f.s.CreatePaused(f.ctx, cmd)
			storeOK(t, err)
			_, err = f.s.Resume(f.ctx, ref(sub))
			storeOK(t, err)
			batches := make(chan delivery.Envelope, 64)
			sender := senderFunc(func(_ context.Context, a store.Attempt) (store.Result, error) {
				var b delivery.Envelope
				if err := json.Unmarshal(a.Body, &b); err != nil {
					return store.Result{}, err
				}
				batches <- b
				return store.Result{StatusCode: 204}, nil
			})
			b := worker.DefaultBudgets()
			b.LiveRows, b.BackfillRows = tc.rows, tc.rows
			stop := runWorker(t, &worker.Worker{Store: f.s, Reader: reader, Sender: sender, Budgets: b,
				Network: domain.Mainnet, ID: "bounded", Enabled: func() bool { return true }})
			for n := 0; n < 64; {
				select {
				case batch := <-batches:
					if len(batch.Data.Events) != min(tc.events, 64-n) {
						t.Fatalf("after %d events got batch of %d", n, len(batch.Data.Events))
					}
					for _, raw := range batch.Data.Events {
						var event struct{ ID string }
						storeOK(t, json.Unmarshal(raw, &event))
						n++
						want := [32]byte{31: byte(n)}
						if event.ID != "tx:mainnet:"+base64.StdEncoding.EncodeToString(want[:]) {
							t.Fatalf("wrong transaction at %d: %s", n, event.ID)
						}
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("stalled after %d events", n)
				}
			}
			eventually(t, func() bool { return f.get(t, sub).Cursor == complete(100) })
			stop()
			if rows := trace.rows.Load(); rows != 64 {
				t.Fatalf("materialized %d transaction rows for 64 events", rows)
			}
		})
	}
}
