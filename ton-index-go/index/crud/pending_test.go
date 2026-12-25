package crud

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/emulated"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
	"github.com/vmihailenco/msgpack/v5"
)

// pendingTraceHSet builds the Redis hset shape FillFromRawData reads: the root node key,
// the node map and the `actions` msgpack list.
func pendingTraceHSet(t *testing.T, actions []interface{}) (string, map[string]map[string]string) {
	t.Helper()
	rootHash := make([]byte, 32)
	for i := range rootHash {
		rootHash[i] = byte(i)
	}
	rootKey := base64.StdEncoding.EncodeToString(rootHash)
	node := map[string]interface{}{
		"transaction": map[string]interface{}{
			"hash":       rootHash,
			"account":    "0:9F9C2E1B0D4A6F8E3C5B7A1D2E4F60718293A4B5C6D7E8F90A1B2C3D4E5F6071",
			"lt":         uint64(58913247000007),
			"now":        uint32(1753800003),
			"total_fees": uint64(3040000),
			"out_msgs":   []interface{}{},
			// ToTransaction type-asserts the compute phase, so the node needs one.
			"description": map[string]interface{}{
				"compute_ph": []interface{}{0, map[string]interface{}{"reason": 0}},
			},
		},
		"emulated":       false,
		"mc_block_seqno": uint32(48210934),
		"finality":       1,
		"block_id": map[string]interface{}{
			"workchain": int32(0),
			"shard":     uint64(0x8000000000000000),
			"seqno":     uint32(51230012),
		},
	}
	marshal := func(value interface{}) []byte {
		raw, err := msgpack.Marshal(value)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return raw
	}
	traceKey := base64.StdEncoding.EncodeToString(rootHash)
	hset := map[string]string{
		"root_node": rootKey,
		rootKey:     string(marshal(node)),
		"actions":   string(marshal(actions)),
	}
	return traceKey, map[string]map[string]string{traceKey: hset}
}

// compactActionPayload is a codec-1 payload: `{amount: 7, comment: "hello"}` in registry
// ids (2 and 13), worst case the same bytes the engine writes.
func compactActionPayload() []byte {
	return []byte{1, 0x82, 2, 0x07, 13, 0xa5, 'h', 'e', 'l', 'l', 'o'}
}

// TestFillFromRawDataSkipsUndecodablePayload verifies that malformed or missing
// payloads drop only their actions; the pending trace and its decodable actions remain.
func TestFillFromRawDataSkipsUndecodablePayload(t *testing.T) {
	legacy := []byte{1, 0x81, 0xa4, 'd', 'a', 't', 'a', 0x80} // codec 1 + the old wrapped body
	traceKey, rawData := pendingTraceHSet(t, []interface{}{
		map[string]interface{}{"action_id": "good", "type": "jetton_transfer", "payload": compactActionPayload()},
		map[string]interface{}{"action_id": "legacy", "type": "jetton_transfer", "payload": legacy},
		map[string]interface{}{"action_id": "empty", "type": "jetton_transfer"},
	})

	// The undecodable action carries the marker the stored path skips on.
	bad := emulated.Action{ActionId: "legacy", Type: "jetton_transfer", Payload: legacy}
	if _, err := bad.ToRawAction(); err == nil || !errors.Is(err, parse.ErrPayloadDecode) {
		t.Fatalf("ToRawAction error = %v, want ErrPayloadDecode", err)
	}
	// A row without a payload column is undecodable too.
	empty := emulated.Action{ActionId: "empty", Type: "jetton_transfer"}
	if _, err := empty.ToRawAction(); err == nil || !errors.Is(err, parse.ErrPayloadDecode) {
		t.Fatalf("ToRawAction(no payload) error = %v, want ErrPayloadDecode", err)
	}

	context := NewEmptyContext(false)
	if err := context.FillFromRawData(rawData); err != nil {
		t.Fatalf("FillFromRawData: %v", err)
	}
	ids := map[string]bool{}
	for _, action := range context.GetAllActions() {
		ids[string(action.ActionId)] = true
	}
	if !ids["good"] {
		t.Errorf("actions = %v, want the decodable one", ids)
	}
	for _, dropped := range []string{"legacy", "empty"} {
		if ids[dropped] {
			t.Errorf("the undecodable action %q is still in the response: %v", dropped, ids)
		}
	}
	if len(context.GetTraces()) != 1 || string(*context.GetTraces()[0].TraceId) != traceKey {
		t.Errorf("traces = %+v, want the one pending trace", context.GetTraces())
	}
}

type pendingQuery func(string, []string) []string

func (q pendingQuery) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	return &pendingHashRows{hashes: q(sql, args[0].([]string))}, nil
}

type pendingHashRows struct {
	pgx.Rows
	hashes []string
}

func (r *pendingHashRows) Close()     {}
func (r *pendingHashRows) Err() error { return nil }
func (r *pendingHashRows) Next() bool { return len(r.hashes) > 0 }
func (r *pendingHashRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.hashes[0]
	r.hashes = r.hashes[1:]
	return nil
}

func TestPendingConfirmationsUseOnlyRemainingRecipients(t *testing.T) {
	for _, order := range []string{"ABC", "CBA"} {
		t.Run(order, func(t *testing.T) {
			c := NewEmptyContext(true)
			for _, id := range order {
				tx := &models.Transaction{Hash: models.HashType(string(id)), Emulated: true}
				c.emulatedTransactions["trace"] = append(c.emulatedTransactions["trace"], tx)
			}
			c.emulatedMessages = map[string][]*models.Message{
				"A": {{TxHash: "A", MsgHash: "ext", Direction: "in"}, {TxHash: "A", MsgHash: "AB", Direction: "out"}},
				"B": {{TxHash: "B", MsgHash: "AB", Direction: "in"}, {TxHash: "B", MsgHash: "BC", Direction: "out"}},
				"C": {{TxHash: "C", MsgHash: "BC", Direction: "in"}, {TxHash: "C", MsgHash: "CD", Direction: "out"}},
				"D": {{TxHash: "D", MsgHash: "CD", Direction: "in"}}, // outside the account filter
			}
			query := pendingQuery(func(sql string, hashes []string) []string {
				slices.Sort(hashes)
				if !strings.Contains(sql, "direction = 'in'") || !strings.Contains(sql, rowdata.FinalizedMC) ||
					!slices.Equal(hashes, []string{"AB", "BC", "ext"}) {
					t.Fatalf("unexpected confirmation query: %s %v", sql, hashes)
				}
				return []string{"ext", "AB"}
			})
			txs, err := QueryPendingTransactionsImpl(c, query, models.RequestSettings{}, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(txs) != 1 || txs[0].Hash != "C" || txs[0].InMsg == nil || txs[0].InMsg.MsgHash != "BC" {
				t.Fatalf("remaining transactions = %v, want C", txs)
			}
		})
	}
}

func TestPendingTraceDepthLimit(t *testing.T) {
	key, raw := pendingTraceHSet(t, []interface{}{})
	for _, flag := range []string{"1", "0", ""} {
		if flag == "" {
			delete(raw[key], "depth_limit_exceeded")
		} else {
			raw[key]["depth_limit_exceeded"] = flag
		}
		c := NewEmptyContext(false)
		if err := c.FillFromRawData(raw); err != nil {
			t.Fatal(err)
		}
		query := pendingQuery(func(string, []string) []string { return nil })
		traces, _, err := queryPendingTracesImpl(c, query, models.RequestSettings{}, models.PendingTracesRequest{})
		if err != nil || len(traces) != 1 {
			t.Fatalf("flag %q: traces = %v, err = %v", flag, traces, err)
		}
		trace := traces[0]
		if trace.IsIncomplete != (flag == "1") || trace.Trace == nil || len(trace.Transactions) != 1 ||
			string(trace.Trace.TransactionHash) != key {
			t.Fatalf("flag %q: unexpected trace %+v", flag, trace)
		}
	}
}

func TestRemovePendingTransactionsCompactsOnce(t *testing.T) {
	c := NewEmptyContext(true)
	var remove []string
	var want []*models.Transaction
	for i := range 100 {
		hash := strconv.Itoa(i)
		tx := &models.Transaction{Hash: models.HashType(hash), Lt: int64(i)}
		key := "mixed"
		if i%2 == 0 {
			remove = append(remove, hash)
			if i < 20 {
				key = "all"
			}
		} else {
			want = append(want, tx)
		}
		c.emulatedTransactions[key] = append(c.emulatedTransactions[key], tx)
		c.emulatedMessages[hash] = []*models.Message{{TxHash: tx.Hash}}
		c.txHashTraceExternalHash[hash] = key
	}
	mixed, all := c.emulatedTransactions["mixed"], c.emulatedTransactions["all"]
	// Count visits for the same 50 matches, then exercise the public method
	// with duplicate and unknown hashes on the original slices.
	probe := NewEmptyContext(true)
	probe.emulatedTransactions["mixed"] = slices.Clone(mixed)
	probe.emulatedTransactions["all"] = slices.Clone(all)
	visits := 0
	probe.filterTransactions(func(tx *models.Transaction) bool {
		visits++
		return tx.Lt%2 != 0
	})
	if visits != 100 || !slices.Equal(probe.GetTransactions(), want) {
		t.Fatalf("filter visited %d transactions, want 100 visits and 50 survivors", visits)
	}
	c.RemoveTransactions(append(remove, remove[0], "absent"))
	got := c.emulatedTransactions["mixed"]
	if !slices.Equal(got, want) || &got[0] != &mixed[0] || len(c.emulatedTransactions) != 1 {
		t.Fatalf("expected 50 ordered survivors in the original slice, got %v", got)
	}
	for _, tail := range [][]*models.Transaction{mixed[len(got):], all} {
		for _, tx := range tail {
			if tx != nil {
				t.Fatalf("uncleared tail: %v", tx)
			}
		}
	}
	if len(c.emulatedMessages) != len(want) || len(c.txHashTraceExternalHash) != len(want) {
		t.Fatal("transaction indexes still contain removed hashes")
	}
	c.RemoveTraces([]string{"mixed"})
	if !c.IsEmptyContext() || len(c.emulatedMessages) != 0 || len(c.txHashTraceExternalHash) != 0 {
		t.Fatal("removing a trace left transaction data behind")
	}
}
