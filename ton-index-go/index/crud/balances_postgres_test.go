package crud

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestBalanceChangesPostgres(t *testing.T) {
	dsn, ok := os.LookupEnv("PGTON_TEST_DSN")
	if !ok {
		t.Skip("set PGTON_TEST_DSN to a disposable pgton 1.0 database")
	}
	ctx := context.Background()
	open := func() *pgxpool.Pool {
		p, err := makePool(dsn, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	exec := func(p *pgxpool.Pool, sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	hash := func(n byte) models.HashType {
		return models.HashType(base64.StdEncoding.EncodeToString(append(make([]byte, 31), n)))
	}
	addr := func(digit string) models.AccountAddress {
		return models.AccountAddress("0:" + strings.Repeat(digit, 64))
	}
	sender, receiver, master := addr("1"), addr("2"), addr("3")
	alice, bob := addr("A"), addr("B")
	from, err := address.ParseRawAddr(string(alice))
	if err != nil {
		t.Fatal(err)
	}
	to, err := address.ParseRawAddr(string(bob))
	if err != nil {
		t.Fatal(err)
	}
	transfer := cell.BeginCell().MustStoreUInt(uint64(opJettonTransfer), 32).MustStoreUInt(1, 64).
		MustStoreCoins(17).MustStoreAddr(to).MustStoreAddr(from).MustStoreUInt(0, 1).MustStoreCoins(0).MustStoreUInt(0, 1).EndCell()
	internal := cell.BeginCell().MustStoreUInt(uint64(opJettonInternalTransfer), 32).MustStoreUInt(1, 64).
		MustStoreCoins(17).MustStoreAddr(from).MustStoreAddr(from).MustStoreCoins(0).MustStoreUInt(0, 1).EndCell()

	hot, cold, state := open(), open(), open()
	tx1, tx2, action := hash(1), hash(2), hash(3)
	traceReq := models.BalanceChangesRequest{TraceId: &tx1}
	actionReq := models.BalanceChangesRequest{ActionId: &action}
	settings := models.RequestSettings{Timeout: 5 * time.Second}
	for _, p := range []*pgxpool.Pool{hot, cold} {
		exec(p, `
			CREATE TEMP TABLE _ton_indexer_progress AS SELECT 1 id, 101 finalized_mc_seqno;
			CREATE TEMP TABLE traces(trace_id tonhash, mc_seqno_start int, mc_seqno_end int, tx_count bigint);
			CREATE TEMP TABLE actions(trace_id tonhash, action_id tonhash, trace_mc_seqno_end int, type varchar,
				tx_hashes tonhash[], source tonaddr, source_secondary tonaddr, destination tonaddr,
				destination_secondary tonaddr, asset tonaddr, success boolean);
			CREATE TEMP TABLE jetton_transfers(tx_hash tonhash, mc_seqno int, trace_id tonhash, source tonaddr,
				jetton_wallet_address tonaddr, jetton_master_address tonaddr, tx_aborted boolean);
			CREATE TEMP TABLE transactions(hash tonhash, lt bigint, mc_block_seqno int, trace_id tonhash,
				account tonaddr, total_fees numeric, credit numeric, credit_due_fees_collected numeric, aborted boolean);
			CREATE TEMP TABLE messages(tx_hash tonhash, tx_lt bigint, mc_seqno int, msg_hash tonhash,
				source tonaddr, destination tonaddr, opcode int, direction text, value numeric, fwd_fee numeric,
				ihr_fee numeric, bounced boolean, body_hash tonhash);
			CREATE TEMP TABLE message_contents(hash tonhash, body tonbytes);
			CREATE TEMP VIEW message_contents_hot AS SELECT mc_seqno, hash, body FROM message_contents
				CROSS JOIN generate_series(100,101) AS h(mc_seqno);`)
		exec(p, "INSERT INTO pg_temp.traces VALUES ($1,100,101,2)", tx1)
		exec(p, `INSERT INTO pg_temp.transactions VALUES
			($1,11,100,$1,$3,2,35,NULL,NULL), ($2,12,101,$1,$4,1,22,NULL,false)`, tx1, tx2, sender, receiver)
		exec(p, `INSERT INTO pg_temp.messages VALUES
			($1,11,100,$3,$6,$7,$9,'in',35,0,0,NULL,$3),
			($1,11,100,$4,$7,$8,$10,'out',20,3,2,false,$4),
			($2,12,101,$4,$7,$8,$10,'in',20,3,2,false,$4),
			($2,12,101,$5,$8,$6,0,'out',1,1,0,false,$5)`,
			tx1, tx2, hash(4), hash(5), hash(6), alice, sender, receiver, int32(opJettonTransfer), int32(opJettonInternalTransfer))
		exec(p, `INSERT INTO pg_temp.message_contents VALUES ($1,$2),($3,$4),($5,$6)`,
			hash(4), transfer.ToBOC(), hash(5), internal.ToBOC(), hash(6), cell.BeginCell().MustStoreUInt(0, 32).EndCell().ToBOC())
		exec(p, `INSERT INTO pg_temp.actions VALUES ($1,$3,101,'jetton_transfer',
			ARRAY[$1::tonhash,$2::tonhash],$4,$5,$6,$7,$8,true)`, tx1, tx2, action, alice, sender, bob, receiver, master)
		exec(p, "INSERT INTO pg_temp.jetton_transfers VALUES ($1,100,$1,$2,$3,$4,false)", tx1, alice, sender, master)

		conn, err := p.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		txs, err := fetchTrace(tx1, traceBounds{mcSeqnoStart: new(int32(100)), mcSeqnoEnd: 101}, conn, p == hot, settings)
		conn.Release()
		if err != nil || len(txs) != 2 {
			t.Fatal("fetchTrace", len(txs), err)
		}
		for _, tx := range txs {
			if tx.InMsg == nil || tx.InMsg.Body == nil || len(tx.OutMsgs) != 1 || tx.OutMsgs[0].Body != nil {
				t.Fatal("expected only the two incoming bodies, with both outgoing messages retained")
			}
		}
	}
	exec(hot, "CREATE TEMP TABLE _ton_hot_cold_split AS SELECT 1 id, 100 seqno, 100 lt, 100 utime")
	exec(state, "CREATE TEMP TABLE _ton_state_watermark AS SELECT 1 id, 101 value")
	exec(state, "CREATE TEMP TABLE jetton_wallets(address tonaddr, owner tonaddr, jetton tonaddr)")
	exec(state, "INSERT INTO pg_temp.jetton_wallets VALUES ($1,$2,$3),($4,$5,$3)", sender, alice, master, receiver, bob)
	recent := &DbClient{Pool: hot, StatePool: state, singleHot: true}
	both := &DbClient{Pool: cold, HotPool: hot, StatePool: state, Split: newSplitProvider(hot, time.Minute)}
	want := map[models.AccountAddress]map[models.AccountAddress]string{alice: {master: "-17"}, bob: {master: "17"}}
	check := func(db *DbClient, req models.BalanceChangesRequest) models.BalanceChangesResult {
		t.Helper()
		r, err := db.QueryBalanceChanges(req, settings)
		if err != nil || !reflect.DeepEqual(r.Jettons, want) {
			t.Fatalf("balances = %+v, err = %v", r, err)
		}
		return r
	}
	full := check(recent, traceReq)
	if full.Ton[sender].String() != "8" || full.Ton[receiver].String() != "19" ||
		full.Fees[sender].String() != "5" || full.Fees[receiver].String() != "2" {
		t.Fatal("lost TON debits or fees", full)
	}
	// The recipient's two message rows are still only one transaction.
	exec(hot, "UPDATE pg_temp.transactions SET trace_id=NULL WHERE lt=11")
	exec(cold, "UPDATE pg_temp._ton_indexer_progress SET finalized_mc_seqno=100")
	for _, req := range []models.BalanceChangesRequest{traceReq, actionReq} {
		for _, db := range []*DbClient{recent, both} {
			_, err := db.QueryBalanceChanges(req, settings)
			var indexErr models.IndexError
			if !errors.As(err, &indexErr) || indexErr.Code != 404 || indexErr.Message != errIncompleteBalanceTrace.Error() {
				t.Fatalf("expected incomplete trace, got %v", err)
			}
		}
	}
	exec(cold, "UPDATE pg_temp._ton_indexer_progress SET finalized_mc_seqno=101")
	if got := check(both, traceReq); !reflect.DeepEqual(got, full) {
		t.Fatal("archive retry changed balances", got)
	}
	check(both, actionReq)
	exec(hot, "UPDATE pg_temp.transactions SET trace_id=hash WHERE lt=11")

	// Without a classified action, use the primary when the replica has
	// caught up to the sample but lacks the recipient created in block 101.
	exec(hot, "UPDATE pg_temp.actions SET type='unknown'")
	exec(cold, `CREATE TEMP TABLE _ton_state_watermark AS SELECT 1 id, 100 value, 'writer'::text writer_epoch;
		CREATE TEMP TABLE ton_db_version AS SELECT 1 id, 1 major, 4 minor, 'state'::text role;
		CREATE TEMP TABLE jetton_wallets(address tonaddr, owner tonaddr, jetton tonaddr);`)
	exec(cold, "INSERT INTO pg_temp.jetton_wallets VALUES ($1,$2,$3)", sender, alice, master)
	recent.stateReplica = &stateReplica{pool: cold, role: "state"}
	recent.stateReplica.primary.Store(&stateWatermark{value: 100, epoch: "writer", sampledAt: time.Now()})
	check(recent, traceReq)
	recent.stateReplica = nil
	exec(state, "UPDATE pg_temp._ton_state_watermark SET value=100")
	if _, err := recent.QueryBalanceChanges(traceReq, settings); err == nil || err.Error() != errIncompleteBalanceTrace.Error() {
		t.Fatal("expected incomplete balances while primary lags", err)
	}
	exec(state, "UPDATE pg_temp._ton_state_watermark SET value=101")
	exec(hot, "UPDATE pg_temp.actions SET type='jetton_transfer'")

	// The classified transfer must survive both closure and a new binding.
	exec(state, "DELETE FROM pg_temp.jetton_wallets")
	check(recent, traceReq)
	exec(state, "INSERT INTO pg_temp.jetton_wallets VALUES ($1,$2,$3),($4,$5,$3)", sender, bob, addr("4"), receiver, alice)
	check(recent, actionReq)
	if got := check(recent, traceReq); !reflect.DeepEqual(got, full) {
		t.Fatal("redeployment changed balances", got)
	}
}
