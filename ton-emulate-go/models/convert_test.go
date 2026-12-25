package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/crud"
	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/vmihailenco/msgpack/v5"
)

const account = "0:9F9C2E1B0D4A6F8E3C5B7A1D2E4F60718293A4B5C6D7E8F90A1B2C3D4E5F6071"

func pack(t *testing.T, v any) string {
	t.Helper()
	data, err := msgpack.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func node(t *testing.T, hash Hash, in any, out ...any) string {
	t.Helper()
	return pack(t, map[string]any{
		"emulated":       true,
		"mc_block_seqno": 104,
		"transaction": map[string]any{
			"hash": hash[:], "account": account, "lt": uint64(hash[0]) * 100,
			"in_msg": in, "out_msgs": out,
			"description": map[string]any{"compute_ph": []any{uint8(0), map[string]any{"reason": 0}}},
		},
	})
}

func traceHSet(t *testing.T) map[string]string {
	t.Helper()
	root := Hash{1}.Base64()
	return map[string]string{
		"root_node":      root,
		root:             node(t, Hash{10}, nil),
		"mc_block_seqno": "104",
		"account_states": pack(t, map[string]any{}),
	}
}

type testReader struct {
	calls         int
	bookAddresses []indexModels.AccountAddress
	metaAddresses []indexModels.AccountAddress
	settings      indexModels.RequestSettings
	book          indexModels.AddressBook
	metadata      indexModels.Metadata
	err           error
}

func (r *testReader) QueryEnrichment(book, metadata []indexModels.AccountAddress, settings indexModels.RequestSettings) (indexModels.AddressBook, indexModels.Metadata, error) {
	r.calls++
	r.bookAddresses, r.metaAddresses, r.settings = book, metadata, settings
	return r.book, r.metadata, r.err
}

func (*testReader) Close() {}

func TestEmulationEnrichesOnceAndAddsUnindexedWallet(t *testing.T) {
	hset := traceHSet(t)
	owner, jetton := "0:"+strings.Repeat("A", 64), "0:"+strings.Repeat("B", 64)
	wallet := map[string]any{"address": account, "owner": owner, "jetton": jetton, "balance": "123"}
	hset[account] = pack(t, map[string]any{"interfaces": []any{[]any{uint8(0), wallet}}})
	reader := &testReader{book: indexModels.AddressBook{account: {Domain: new("owner.ton")}}}
	result, err := TransformToAPIResponse(hset, reader, true, true, true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantAddresses := []indexModels.AccountAddress{account}
	if reader.calls != 1 || !slices.Equal(reader.bookAddresses, wantAddresses) || !slices.Equal(reader.metaAddresses, wantAddresses) ||
		reader.settings.NoMetadata || reader.settings.NoAddressBook || !reader.settings.DnsSelfAssignedOnly || !reader.settings.IsTestnet {
		t.Fatalf("unexpected enrichment request: %+v", reader)
	}
	if result.AddressBook == nil || !reflect.DeepEqual(*result.AddressBook, reader.book) || result.Metadata == nil {
		t.Fatalf("missing enrichment: %+v", result)
	}
	data, err := json.Marshal((*result.Metadata)[account])
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"is_indexed": false, "token_info": []any{map[string]any{
		"type": "jetton_wallets", "valid": true,
		"extra": map[string]any{"owner": owner, "jetton": jetton, "balance": "123"},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("wallet metadata = %s, want %v", data, want)
	}
}

func TestEnrichmentTakesPrecedenceOverRawInterfaces(t *testing.T) {
	hset := traceHSet(t)
	hset[account] = "\xc1" // An indexed address needs no interface decoding.
	indexed := indexModels.AddressMetadata{IsIndexed: true, TokenInfo: []indexModels.TokenInfo{
		{Type: new("jetton_wallets"), Extra: map[string]any{"balance": "7"}},
	}}
	reader := &testReader{metadata: indexModels.Metadata{account: indexed}}
	result, err := TransformToAPIResponse(hset, reader, false, false, false, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reader.settings.NoAddressBook || result.AddressBook != nil || result.Metadata == nil || !reflect.DeepEqual((*result.Metadata)[account], indexed) {
		t.Fatalf("unexpected result: %+v", result)
	}
	reader.metadata = nil
	reader.err = errors.New("state read failed")
	if _, err := TransformToAPIResponse(hset, reader, false, false, true, true, nil); !errors.Is(err, reader.err) {
		t.Fatalf("expected state error, got %v", err)
	}
}

func TestEmulatedNFTIndex(t *testing.T) {
	for _, index := range []string{"0", "12345678901234567890123456789012345678901234567890", ""} {
		item := map[string]any{"index": index, "content": map[string]string{"name": "new item"}}
		raw := pack(t, map[string]any{"interfaces": []any{[]any{uint8(2), item}}})
		meta := indexModels.Metadata{}
		if err := appendRawInterfacesDataToMetadata(account, raw, &meta); err != nil {
			t.Fatal(err)
		}
		entry := meta[account]
		if entry.IsIndexed || len(entry.TokenInfo) != 1 {
			t.Fatalf("unexpected NFT metadata: %+v", entry)
		}
		info, err := json.Marshal(entry.TokenInfo[0])
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(info, &got); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"type": "nft_items", "name": "new item"}
		if index != "" {
			want["nft_index"] = index
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("NFT token_info = %s, want %v", info, want)
		}
	}
}

func TestEmulationMatchesPendingTraceAndActionOrder(t *testing.T) {
	hset := traceHSet(t)
	message := func(hash Hash, lt int) map[string]any {
		return map[string]any{"hash": hash[:], "created_lt": lt, "body_boc": "te6cckEBAQEAAgAAAEysuc0="}
	}
	child := message(Hash{2}, 12)
	hset[hset["root_node"]] = node(t, Hash{10}, message(Hash{1}, 10), child, message(Hash{3}, 11))
	hset[Hash{2}.Base64()] = node(t, Hash{11}, child)
	action := func(id, kind string, start, end int, ancestors ...string) map[string]any {
		return map[string]any{"action_id": id, "type": kind, "start_lt": start, "end_lt": end,
			"ancestor_type": ancestors, "payload": []byte{1, 0x80}}
	}
	hset["actions"] = pack(t, []any{
		action("early", "contract_deploy", 1, 2),
		action("child", "ton_transfer", 4, 8, "future", "multisig_create_order"),
		action("grandchild", "call_contract", 6, 8, "multisig_create_order", "ton_transfer"),
		action("parent", "multisig_create_order", 3, 8),
		action("peer", "call_contract", 7, 8),
		action("latest", "gasless_request", 9, 10),
	})

	// The multi-consumer context retains all actions for different clients.
	full := crud.NewEmptyContext(true)
	if err := full.FillFromRawData(map[string]map[string]string{hset["root_node"]: hset}); err != nil {
		t.Fatal(err)
	}
	if len(full.GetAllActions()) != 6 {
		t.Fatal("incomplete action fixture")
	}
	txs, err := crud.QueryPendingTransactionsImpl(full, nil, indexModels.RequestSettings{}, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range txs {
		// The emulator's account_states map is empty in this fixture.
		txs[i].AccountStateBefore, txs[i].AccountStateAfter = nil, nil
	}
	for _, version := range []string{"v1", "v2", "latest"} {
		supported := indexModels.ExpandActionTypeShortcuts([]string{version})
		got, err := TransformToAPIResponse(hset, nil, false, false, false, false, supported)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Trace.Children) != 1 || len(got.Transactions) != 2 {
			t.Fatalf("unexpected trace: %+v", got.Trace)
		}
		for i := range txs {
			if !reflect.DeepEqual(got.Transactions[txs[i].Hash], &txs[i]) {
				t.Fatalf("transaction %s differs from pending conversion", txs[i].Hash)
			}
		}
		var want []*indexModels.Action
		for _, raw := range full.GetActions(supported) {
			parsed, err := parse.ParseRawAction(raw)
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, parsed)
		}
		if got.Actions == nil || !reflect.DeepEqual(*got.Actions, want) {
			t.Fatalf("%s: actions differ from pending conversion", version)
		}
	}
}

func TestOnlyVisiblePayloadsAreDecoded(t *testing.T) {
	hset := traceHSet(t)
	hset["actions"] = pack(t, []any{
		map[string]any{"action_id": "unsupported", "type": "future"},
		map[string]any{"action_id": "hidden", "type": "call_contract", "ancestor_type": []string{"ton_transfer"}},
		map[string]any{"action_id": "broken", "type": "ton_transfer"},
		map[string]any{"action_id": "ok", "type": "ton_transfer", "payload": []byte{1, 0x80}},
	})
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	got, err := TransformToAPIResponse(hset, nil, false, false, false, false, []string{"ton_transfer", "call_contract"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Actions == nil || len(*got.Actions) != 1 || (*got.Actions)[0].ActionId != "ok" {
		t.Fatalf("unexpected actions: %+v", got.Actions)
	}
	if !strings.Contains(logs.String(), "action_id=broken") || strings.Contains(logs.String(), "action_id=hidden") ||
		strings.Contains(logs.String(), "action_id=unsupported") {
		t.Fatalf("unexpected payload errors: %s", logs.String())
	}
}
