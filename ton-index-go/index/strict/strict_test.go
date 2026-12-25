package strict

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

type queryFunc func(string, []any) pgx.Rows

func (q queryFunc) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	return q(sql, args), nil
}

type testRows struct {
	pgx.Rows
	i, n int
	scan func(int, []any)
}

func (r *testRows) Close()     {}
func (r *testRows) Err() error { return nil }
func (r *testRows) Next() bool {
	r.i++
	return r.i <= r.n
}
func (r *testRows) Scan(dest ...any) error {
	r.scan(r.i-1, dest)
	return nil
}

func TestStrictJettonOwnershipDistinctAddresses(t *testing.T) {
	addresses := []models.AccountAddress{"a", "b", "b", "a"}
	original := slices.Clone(addresses)
	calls := 0
	db := queryFunc(func(_ string, args []any) pgx.Rows {
		calls++
		if len(args) != 1 || !slices.Equal(args[0].([]models.AccountAddress), original[:2]) {
			t.Fatalf("wallet arguments: %v", args)
		}
		return &testRows{}
	})
	got, err := StrictJettonOwnership(t.Context(), db, addresses)
	if err != nil || len(got) != 0 || !slices.Equal(addresses, original) {
		t.Fatal(got, addresses, err)
	}
	if _, err := StrictJettonOwnership(t.Context(), db, slices.Repeat(addresses, 501)); err == nil || calls != 1 {
		t.Fatal("wallet page limit must apply before deduplication", calls, err)
	}
}

func TestStrictTransactionsInlineStates(t *testing.T) {
	keys := []TransactionKey{{7, 1, "tx1"}, {7, 2, "tx2"}, {7, 3, "tx3"}, {7, 4, "tx4"}}
	states := [][2]models.HashType{{"a0", "a1"}, {"b0", "b1"}, {"a1", "a2"}, {"b1", "b2"}}
	calls := 0
	db := queryFunc(func(_ string, args []any) pgx.Rows {
		calls++
		if len(args) != 3*len(keys) {
			t.Fatalf("unexpected lookup arguments: %v", args)
		}
		switch calls {
		case 1:
			return &testRows{n: len(keys), scan: func(i int, dst []any) {
				*dst[1].(*models.HashType) = keys[i].Hash
				*dst[2].(*int64) = keys[i].LT
				*dst[6].(*int32) = keys[i].MCSeqno
				*dst[15].(*models.HashType) = states[i][0]
				*dst[16].(*models.HashType) = states[i][1]
				*dst[17].(*string) = "ord"
			}}
		case 2:
			return &testRows{n: len(keys), scan: func(i int, dst []any) {
				*dst[0].(*models.HashType) = keys[i].Hash
				*dst[1].(*int64) = keys[i].LT
				*dst[3].(*string) = "in"
				*dst[19].(**models.HashType) = new(parse.EmptyCellHash)
			}}
		default:
			t.Fatal("unexpected extra lookup")
			return nil
		}
	})
	txs, err := StrictTransactions(t.Context(), db, keys, true)
	if err != nil || len(txs) != len(keys) || calls != 2 {
		t.Fatal(len(txs), calls, err)
	}
	for i, tx := range txs {
		for side, state := range []*models.AccountState{tx.AccountStateBefore, tx.AccountStateAfter} {
			if !reflect.DeepEqual(state, &models.AccountState{Hash: states[i][side]}) {
				t.Fatalf("tx %d side %d: %+v", i, side, state)
			}
		}
		if *tx.InMsg.MessageContent.Body != parse.EmptyCellBOC || tx.InMsg.InitState != nil {
			t.Fatal("incorrect empty cell or absent StateInit", tx.InMsg)
		}
	}
}

func TestSharedMessageReadiness(t *testing.T) {
	body, init := models.HashType("body"), models.HashType("init")
	send := models.Message{
		TxHash: "sender", Direction: "out", BodyHash: &body, InitStateHash: &init,
		MessageContent: &models.MessageContent{Hash: &body, Body: new(models.BytesType("AQ=="))},
		InitState:      &models.MessageContent{Hash: &init, Body: new(models.BytesType("Ag=="))},
	}
	receive := models.Message{TxHash: "receiver", Direction: "in", BodyHash: &body, InitStateHash: &init}
	for _, tc := range []struct {
		name  string
		hot   bool
		mc    int32
		ready bool
	}{
		{"standalone", false, 8, true},
		{"hot same block", true, 7, true},
		{"hot missing next block", true, 8, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			txs := []models.Transaction{{Hash: "sender", McSeqno: 7}, {Hash: "receiver", McSeqno: tc.mc}}
			err := attachMessages(txs, []models.Message{send, receive}, tc.hot)
			if !tc.ready {
				if !errors.Is(err, ErrSourceNotReady) {
					t.Fatal("used a body from another block", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := txs[1].InMsg
			if !reflect.DeepEqual(got.MessageContent, send.MessageContent) || !reflect.DeepEqual(got.InitState, send.InitState) ||
				got.MessageContent == send.MessageContent || got.InitState == send.InitState {
				t.Fatal("incorrect or aliased receiver content", got)
			}
		})
	}
	for _, content := range []*models.MessageContent{nil, {Hash: &init}, {Hash: &init, Body: new(models.BytesType)}, send.MessageContent} {
		msg := send
		msg.InitState = content
		if err := attachMessages([]models.Transaction{{Hash: "sender"}}, []models.Message{msg}, false); !errors.Is(err, ErrSourceNotReady) {
			t.Fatal("accepted missing, empty or mismatched StateInit", content, err)
		}
	}
}

func TestMessageQueryPostgres(t *testing.T) {
	dsn := os.Getenv("PGTON_TEST_DSN")
	if dsn == "" {
		t.Skip("set PGTON_TEST_DSN to a disposable pgton 1.0 database")
	}
	ctx := t.Context()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	if err := rowdata.RegisterTONTypes(ctx, db); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, `
		CREATE TEMP TABLE messages (
			tx_hash tonhash, tx_lt bigint, mc_seqno int, msg_hash tonhash, direction text,
			trace_id tonhash, source tonaddr, destination tonaddr, value numeric, value_extra_currencies jsonb,
			fwd_fee numeric, ihr_fee numeric, extra_flags numeric, created_lt bigint, created_at bigint,
			opcode int, ihr_disabled bool, bounce bool, bounced bool, import_fee numeric,
			body_hash tonhash, init_state_hash tonhash, msg_hash_norm tonhash
		);
		CREATE TEMP TABLE message_contents(hash tonhash PRIMARY KEY, body tonbytes);
		CREATE TEMP TABLE message_contents_hot(mc_seqno int, hash tonhash, body tonbytes, PRIMARY KEY(mc_seqno,hash));
		INSERT INTO messages(tx_hash,tx_lt,mc_seqno,msg_hash,direction,body_hash,init_state_hash)
		SELECT repeat(tx,32)::tonhash,lt,mc,repeat('ab',32)::tonhash,dir,repeat(b,32)::tonhash,repeat(i,32)::tonhash
		FROM (VALUES ('01',1,7,'out','03','04'), ('02',2,7,'in','03','04'), ('05',3,8,'in','04','04'))
			AS v(tx,lt,mc,dir,b,i);
		INSERT INTO message_contents VALUES (repeat('03',32)::tonhash,'AQ=='),(repeat('04',32)::tonhash,'Ag==');
		INSERT INTO message_contents_hot SELECT 7,hash,body FROM message_contents;
		INSERT INTO message_contents_hot VALUES (8,repeat('04',32)::tonhash,'Aw==');`)
	if err != nil {
		t.Fatal(err)
	}
	for _, hot := range []bool{false, true} {
		msgs, err := rowdata.QueryMessages(ctx, db, messageQuery("true", hot))
		if err != nil || len(msgs) != 3 {
			t.Fatal(hot, len(msgs), err)
		}
		// The last message references one cell in both roles. Only the
		// first occurrence of each storage key should carry its BOC.
		if msgs[0].MessageContent == nil || msgs[0].InitState == nil || msgs[1].MessageContent != nil ||
			msgs[1].InitState != nil || (msgs[2].MessageContent != nil) != hot || msgs[2].InitState != nil {
			t.Fatal("unexpected content projection", hot, msgs)
		}
		txs := make([]models.Transaction, len(msgs))
		for i, m := range msgs {
			txs[i] = models.Transaction{Hash: m.TxHash, Lt: m.TxLt, McSeqno: 7}
		}
		txs[2].McSeqno = 8
		baseline := slices.Clone(txs)
		if err := attachMessages(txs, msgs, hot); err != nil {
			t.Fatal(err)
		}
		want, err := rowdata.QueryMessages(ctx, db, rowdata.TransactionMessages(hot)+" ORDER BY M.tx_lt,M.msg_hash")
		if err != nil || len(want) != 3 {
			t.Fatal(hot, len(want), err)
		}
		baseline[0].OutMsgs = []*models.Message{&want[0]}
		baseline[1].InMsg, baseline[2].InMsg = &want[1], &want[2]
		expected, err := json.Marshal(baseline)
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(txs)
		if err != nil || !bytes.Equal(got, expected) {
			t.Fatal("transaction JSON differs from full content joins", hot, err)
		}
	}
}
