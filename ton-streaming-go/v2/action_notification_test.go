package v2

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/toncenter/ton-indexer/ton-index-go/index/crud"
	"github.com/toncenter/ton-indexer/ton-index-go/index/emulated"
	models "github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/vmihailenco/msgpack/v5"
)

func TestActionFinalityWithoutMessageConversion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		opcode   uint32
		outgoing bool
		want     models.FinalityState
	}{
		{"jetton", 0x7362d09c, false, models.FinalityStateFinalized},
		{"nft", 0x05138d91, false, models.FinalityStateFinalized},
		{"excesses", 0xd53276db, false, models.FinalityStateFinalized},
		{"non-leaf", 0xd53276db, true, models.FinalityStatePending},
		{"ordinary", 0xf8a7ea5, false, models.FinalityStatePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A full conversion would fail on the first body.
			msg := map[string]any{"opcode": int32(tc.opcode), "body_boc": "invalid base64"}
			var out []any
			if tc.outgoing {
				out = append(out, msg)
			}
			wire := packReplay(t, map[string]any{
				"transaction": map[string]any{
					"in_msg": msg, "out_msgs": out,
					"description": map[string]any{"compute_ph": []any{0, map[string]any{"reason": 0}}},
				},
				"finality": uint8(models.FinalityStatePending),
			})
			var node emulated.TraceNode
			if err := msgpack.Unmarshal([]byte(wire), &node); err != nil {
				t.Fatal(err)
			}
			root := node
			root.FinalityState = models.FinalityStateFinalized
			root.Transaction.InMsg = nil
			snapshot := emulated.Trace{
				Nodes:   []emulated.TraceNode{root, node},
				Actions: []emulated.Action{{Type: "ton_transfer", Payload: []byte{1, 0x80}}},
			}
			levels := snapshotFinality(&snapshot, &TraceProcessingStage{})
			if levels.trace != models.FinalityStatePending || levels.actions != tc.want || levels.allPending {
				t.Fatalf("unexpected finality: %+v", levels)
			}
			actions, err := crud.NewTraceContext("trace", &snapshot, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(actions.GetTransactions()) != 0 || len(actions.GetAllActions()) != 1 {
				t.Fatal("actions-only context built transactions or lost actions")
			}
			if _, err := crud.NewTraceContext("trace", &snapshot, true); err == nil {
				t.Fatal("full context ignored the invalid message body")
			}
		})
	}
}

func editReplayTransaction(t *testing.T, rdb *redis.Client, key models.HashType, id byte, edit func(map[string]any)) {
	t.Helper()
	field := replayHash(id).String()
	data, err := rdb.HGet(context.Background(), key.String(), field).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	var node map[string]any
	if err := msgpack.Unmarshal(data, &node); err != nil {
		t.Fatal(err)
	}
	edit(node["transaction"].(map[string]any))
	if err := rdb.HSet(context.Background(), key.String(), field, packReplay(t, node)).Err(); err != nil {
		t.Fatal(err)
	}
}

func actionEvents(t *testing.T, rdb *redis.Client, key models.HashType, sub Subscription, finality models.FinalityState, rawType string) []map[string]any {
	t.Helper()
	manager := NewClientManager(rdb)
	client, session := replayClient(manager, sub)
	replayed := runReplay(t, session, true)
	manager.broadcast = make(chan notificationDelivery, 3)
	ProcessActionHint(context.Background(), rdb, actionsHint{
		TraceKey: key, UpdateSeq: 7, UpdateFinality: models.FinalityStateFinalized, TraceFinality: finality,
		ActionsUpdated: true, ActionTypesAndAccounts: []actionRoute{{Type: rawType, Accounts: []models.AccountAddress{replayAddress(1)}}},
	}, manager, "test")
	var live []map[string]any
	for len(manager.broadcast) != 0 {
		delivery := <-manager.broadcast
		if event := delivery.notification.AdjustForClient(client); event != nil {
			data, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			live = append(live, decodeReplayEvents(t, []clientMessage{{data: data}})...)
		}
	}
	if !reflect.DeepEqual(live, replayed) {
		t.Fatalf("live and replay differ: live=%v replay=%v", live, replayed)
	}
	return live
}

func testActionRow(id byte, kind string) map[string]any {
	return map[string]any{
		"action_id": replayHash(id).String(), "type": kind, "end_lt": uint64(id),
		"accounts": []string{string(replayAddress(1))}, "value": "100", "success": true,
		"finality": uint8(models.FinalityStateFinalized), "payload": []byte{1, 0x80},
	}
}

func TestTraceIgnoresActionTypesButHonorsSupportedAncestors(t *testing.T) {
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStateFinalized)
	child := testActionRow(3, "ton_transfer")
	child["ancestor_type"] = []string{"jetton_transfer"}
	rows := []any{testActionRow(1, "ton_transfer"), testActionRow(2, "jetton_transfer"), child, testActionRow(4, "jetton_mint")}
	if err := rdb.HSet(context.Background(), key.String(), "actions", packReplay(t, rows)).Err(); err != nil {
		t.Fatal(err)
	}
	sub := completionSubscription(key, models.FinalityStateFinalized)
	sub.EventTypes = makeEventSet([]EventType{EventActions, EventTrace})
	sub.SupportedActionTypes = []string{"ton_transfer", "jetton_transfer"}
	sub.ActionTypes = []string{"jetton_transfer"}
	events := actionEvents(t, rdb, key, sub, models.FinalityStateFinalized, "jetton_transfer")
	if len(events) != 2 || events[0]["type"] != "actions" || events[1]["type"] != "trace" {
		t.Fatalf("missing events: %v", events)
	}
	for i, want := range [][]string{{"jetton_transfer"}, {"jetton_transfer", "ton_transfer"}} {
		var got []string
		for _, action := range events[i]["actions"].([]any) {
			got = append(got, action.(map[string]any)["type"].(string))
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v, want %v", events[i]["type"], got, want)
		}
	}
}

func TestPendingExcessesOnlyDelaysFullTrace(t *testing.T) {
	rdb := replayRedis(t)
	for _, tail := range []models.FinalityState{models.FinalityStatePending, models.FinalityStateFinalized} {
		key, _, _ := seedReplayTrace(t, rdb, tail)
		editReplayTransaction(t, rdb, key, 2, func(tx map[string]any) {
			op := uint32(0xd53276db)
			tx["in_msg"].(map[string]any)["opcode"] = int32(op)
		})
		for _, minimum := range []models.FinalityState{models.FinalityStatePending, models.FinalityStateFinalized} {
			sub := completionSubscription(key, minimum)
			sub.EventTypes = makeEventSet([]EventType{EventActions, EventTrace})
			events := actionEvents(t, rdb, key, sub, tail, "ton_transfer")
			want := 2
			if minimum > tail {
				want = 1
			}
			if len(events) != want || events[0]["type"] != "actions" || events[0]["finality"] != "finalized" {
				t.Fatalf("tail=%s minimum=%s: %v", tail, minimum, events)
			}
			if want == 2 && (events[1]["type"] != "trace" || events[1]["finality"] != tail.String()) {
				t.Fatalf("trace lost the tail finality: %v", events[1])
			}
			for _, event := range events {
				if event["actions"].([]any)[0].(map[string]any)["finality"] != event["finality"] {
					t.Fatalf("action finality differs from its event: %v", event)
				}
			}
		}
	}
}

func TestActionsOnlySkipsBodiesLiveAndReplay(t *testing.T) {
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStateFinalized)
	editReplayTransaction(t, rdb, key, 2, func(tx map[string]any) {
		tx["in_msg"].(map[string]any)["body_boc"] = "invalid base64"
	})
	sub := completionSubscription(key, models.FinalityStateFinalized)
	sub.EventTypes = makeEventSet([]EventType{EventActions})
	sub.SubscribedTraces = nil
	events := actionEvents(t, rdb, key, sub, models.FinalityStateFinalized, "ton_transfer")
	if len(events) != 1 || events[0]["type"] != "actions" {
		t.Fatalf("expected actions without reading bodies: %v", events)
	}
}

func TestParsedExtraCurrencyTransferFiltersAndAmounts(t *testing.T) {
	currencies := map[string]string{"42": "18446744073709551616", "4294967295": "123"}
	for _, rawType := range []string{"ton_transfer", "call_contract"} {
		action, err := parse.ParseRawAction(&models.RawAction{
			Type: rawType, Accounts: []models.AccountAddress{replayAddress(1)},
			ExtraCurrencies: currencies, Finality: models.FinalityStateFinalized,
		})
		if err != nil {
			t.Fatal(err)
		}
		n := &ActionsNotification{
			Type: EventActions, Finality: action.Finality, Actions: []*models.Action{action},
			ActionAddresses: [][]models.AccountAddress{action.Accounts},
		}
		client := &Client{Connected: true, Subscription: Subscription{
			SubscribedAddresses: AddressSet{replayAddress(1): {}}, EventTypes: makeEventSet([]EventType{EventActions}),
			ActionTypes: []string{"extra_currency_transfer"}, SupportedActionTypes: []string{"extra_currency_transfer"},
		}}
		manager := NewClientManager()
		addTestClient(manager, client)
		if !hasActionHintSubscribers(manager, actionsHint{
			ActionsUpdated: true, ActionTypesAndAccounts: []actionRoute{{Type: rawType, Accounts: action.Accounts}},
		}) {
			t.Fatalf("%s hint was discarded before parsing", rawType)
		}
		event := n.AdjustForClient(client)
		if event == nil {
			t.Fatalf("%s converted to %s was filtered out", rawType, action.Type)
		}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Actions []struct {
				Type    string                     `json:"type"`
				Details map[string]json.RawMessage `json:"details"`
			} `json:"actions"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil || len(decoded.Actions) != 1 || decoded.Actions[0].Type != "extra_currency_transfer" {
			t.Fatalf("unexpected action JSON: %s (%v)", data, err)
		}
		field := "value_extra_currencies"
		if rawType == "call_contract" {
			field = "extra_currencies"
		}
		var amounts map[string]string
		if err := json.Unmarshal(decoded.Actions[0].Details[field], &amounts); err != nil || !reflect.DeepEqual(amounts, currencies) {
			t.Fatalf("unexpected %s amounts: %s (%v)", rawType, data, err)
		}
		client.Subscription.ActionTypes = []string{rawType}
		if n.AdjustForClient(client) != nil {
			t.Fatal("action_types matched the raw type after conversion")
		}
	}
}
