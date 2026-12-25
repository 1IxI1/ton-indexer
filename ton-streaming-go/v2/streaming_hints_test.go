package v2

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/redis/go-redis/v9"
	accountModels "github.com/toncenter/ton-indexer/ton-emulate-go/models"
	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/vmihailenco/msgpack/v5"
)

func TestDecodeTransactionHint(t *testing.T) {
	payload, err := msgpack.Marshal(map[string]any{
		"trace_key":       "trace",
		"update_seq":      uint64(42),
		"update_finality": uint8(indexModels.FinalityStateFinalized),
		"trace_finality":  uint8(indexModels.FinalityStateConfirmed),
		"accounts":        []string{"0:AAAA", "0:BBBB"},
	})
	if err != nil {
		t.Fatal(err)
	}

	hint, err := decodeTransactionHint(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if hint.TraceKey != "trace" || hint.UpdateSeq != 42 {
		t.Fatalf("unexpected trace version: %#v", hint)
	}
	if hint.UpdateFinality != indexModels.FinalityStateFinalized {
		t.Fatalf("unexpected update_finality: %s", hint.UpdateFinality)
	}
	if hint.TraceFinality != indexModels.FinalityStateConfirmed {
		t.Fatalf("unexpected trace_finality: %s", hint.TraceFinality)
	}
	if len(hint.Accounts) != 2 || hint.Accounts[0] != "0:AAAA" || hint.Accounts[1] != "0:BBBB" {
		t.Fatalf("unexpected accounts: %v", hint.Accounts)
	}
}

func TestDecodeAccountStateHint(t *testing.T) {
	payload, err := msgpack.Marshal(map[string]any{
		"account":  "0:AAAA",
		"lt":       uint64(123),
		"finality": uint8(indexModels.FinalityStateFinalized),
	})
	if err != nil {
		t.Fatal(err)
	}

	hint, err := decodeAccountStateHint(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if hint.Account != "0:AAAA" || hint.Lt != 123 || hint.Finality != indexModels.FinalityStateFinalized {
		t.Fatalf("unexpected account state hint: %#v", hint)
	}
}

func TestDecodeActionsHint(t *testing.T) {
	payload, err := msgpack.Marshal(map[string]any{
		"trace_key":       "trace",
		"update_seq":      uint64(42),
		"update_finality": uint8(indexModels.FinalityStateFinalized),
		"trace_finality":  uint8(indexModels.FinalityStateConfirmed),
		"actions_updated": true,
		"action_types_and_accounts": []map[string]any{{
			"type":     "ton_transfer",
			"accounts": []string{"0:AAAA", "0:BBBB"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	hint, err := decodeActionsHint(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if hint.TraceKey != "trace" || hint.UpdateSeq != 42 ||
		hint.UpdateFinality != indexModels.FinalityStateFinalized ||
		hint.TraceFinality != indexModels.FinalityStateConfirmed {
		t.Fatalf("unexpected action hint version: %#v", hint)
	}
	if !hint.ActionsUpdated || len(hint.ActionTypesAndAccounts) != 1 {
		t.Fatalf("unexpected action status or routes: %#v", hint)
	}
	if route := hint.ActionTypesAndAccounts[0]; route.Type != "ton_transfer" || len(route.Accounts) != 2 {
		t.Fatalf("unexpected action route: %#v", route)
	}
}

func TestDecodeFailedActionsHint(t *testing.T) {
	payload, err := msgpack.Marshal(map[string]any{
		"trace_key":                 "trace",
		"update_seq":                uint64(42),
		"update_finality":           uint8(indexModels.FinalityStateConfirmed),
		"trace_finality":            uint8(indexModels.FinalityStatePending),
		"actions_updated":           false,
		"action_types_and_accounts": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}

	hint, err := decodeActionsHint(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if hint.ActionsUpdated || len(hint.ActionTypesAndAccounts) != 0 {
		t.Fatalf("failed classification must decode as an empty update: %#v", hint)
	}
}

func TestFailedActionsHintCannotContainRoutes(t *testing.T) {
	payload, err := msgpack.Marshal(map[string]any{
		"trace_key":       "trace",
		"update_seq":      uint64(42),
		"update_finality": uint8(indexModels.FinalityStateConfirmed),
		"trace_finality":  uint8(indexModels.FinalityStatePending),
		"actions_updated": false,
		"action_types_and_accounts": []map[string]any{{
			"type":     "ton_transfer",
			"accounts": []string{"0:AAAA"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := decodeActionsHint(string(payload)); err == nil {
		t.Fatal("failed classification with action routes must be rejected")
	}
}

func TestTraceHintVersionMustMatchRedis(t *testing.T) {
	if err := validateTraceHintVersion(map[string]string{"update_seq": "7"}, 7); err != nil {
		t.Fatalf("matching version rejected: %v", err)
	}

	err := validateTraceHintVersion(map[string]string{"update_seq": "8"}, 7)
	if !errors.Is(err, errStaleStreamingHint) {
		t.Fatalf("newer Redis snapshot must make the hint stale, got: %v", err)
	}

	err = validateTraceHintVersion(map[string]string{"update_seq": "6"}, 7)
	if err == nil || errors.Is(err, errStaleStreamingHint) {
		t.Fatalf("older Redis snapshot must be reported as inconsistent, got: %v", err)
	}
}

func TestAccountStateJobKeyIdentifiesTheStateVersion(t *testing.T) {
	confirmed := accountStateHint{
		Account:  "0:AAAA",
		Lt:       100,
		Finality: indexModels.FinalityStateConfirmed,
	}
	finalized := confirmed
	finalized.Finality = indexModels.FinalityStateFinalized

	if confirmed.jobKey() != finalized.jobKey() {
		t.Fatal("confirmed and finalized forms of the same state must coalesce")
	}

	nextState := confirmed
	nextState.Lt = 101
	if confirmed.jobKey() == nextState.jobKey() {
		t.Fatal("different account states must remain separate")
	}
}

// Supply one Redis result per expected read without opening a connection.
type accountStateStore struct {
	results []map[string]string
	reads   []string
}

func (*accountStateStore) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*accountStateStore) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (s *accountStateStore) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		s.reads = append(s.reads, cmd.Args()[1].(string))
		if cmd.Name() != "hgetall" || len(s.reads) > len(s.results) {
			return errors.New("unexpected account state read")
		}
		cmd.(*redis.MapStringStringCmd).SetVal(s.results[len(s.reads)-1])
		return nil
	}
}

func TestQueuedAccountStatesShareOnlyMatchingSnapshotReads(t *testing.T) {
	confirmed := func(lt uint64) accountStateHint {
		return accountStateHint{Account: replayAddress(1), Finality: indexModels.FinalityStateConfirmed, Lt: lt}
	}
	first, next, later := confirmed(100), confirmed(101), confirmed(102)
	deleted, recreated := confirmed(0), confirmed(1)
	final := first
	final.Finality = indexModels.FinalityStateFinalized
	other := first
	other.Account = replayAddress(2)
	for _, tc := range []struct {
		name                   string
		queue, snapshots, want []accountStateHint
	}{
		{"latest", []accountStateHint{first, next}, []accountStateHint{next}, []accountStateHint{next}},
		{"earlier match", []accountStateHint{first, next}, []accountStateHint{first}, []accountStateHint{first}},
		{"unqueued LT", []accountStateHint{first, later}, []accountStateHint{next}, nil},
		{"all stale", []accountStateHint{first, next}, []accountStateHint{later}, nil},
		{"interleaved", []accountStateHint{first, other, next}, []accountStateHint{next, other}, []accountStateHint{next, other}},
		{"promotion", []accountStateHint{first, next, final, later}, []accountStateHint{final, later}, []accountStateHint{final, later}},
		{"deletion", []accountStateHint{first, deleted, recreated}, []accountStateHint{first, deleted, recreated}, []accountStateHint{first, deleted, recreated}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &accountStateStore{}
			var keys []string
			for _, snapshot := range tc.snapshots {
				keys = append(keys, accountStateRedisKey(snapshot))
				store.results = append(store.results, map[string]string{
					"lt":    strconv.FormatUint(snapshot.Lt, 10),
					"state": packReplay(t, accountModels.AccountState{AccountStatus: "active", LastTransLt: &snapshot.Lt}),
				})
			}
			rdb := redis.NewClient(&redis.Options{})
			defer rdb.Close()
			rdb.AddHook(store)
			manager := NewClientManager(rdb)
			manager.broadcast = make(chan notificationDelivery, len(tc.queue))
			addTestClient(manager, &Client{ID: "states", Connected: true, Subscription: Subscription{
				SubscribedAddresses: AddressSet{first.Account: {}, other.Account: {}},
				EventTypes:          makeEventSet([]EventType{EventAccountStateChange}),
			}})
			for _, hint := range drainQueuedHints(t, tc.queue, accountStateHint.collectQueued) {
				ProcessAccountStateHint(context.Background(), rdb, hint, manager)
			}
			if !reflect.DeepEqual(store.reads, keys) {
				t.Fatalf("read keys %v, want %v", store.reads, keys)
			}
			var got []accountStateHint
			for len(manager.broadcast) != 0 {
				n := (<-manager.broadcast).notification.(*AccountStateNotification)
				got = append(got, accountStateHint{Account: n.Account, Finality: n.Finality, Lt: n.version.seq})
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("delivered %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestActionsJobKeyKeepsPendingSeparateFromCommittedSnapshot(t *testing.T) {
	pending := actionsHint{TraceKey: "trace", UpdateFinality: indexModels.FinalityStatePending}
	confirmed := actionsHint{TraceKey: "trace", UpdateFinality: indexModels.FinalityStateConfirmed}
	finalized := actionsHint{TraceKey: "trace", UpdateFinality: indexModels.FinalityStateFinalized}

	if pending.jobKey() == confirmed.jobKey() {
		t.Fatal("pending actions must not replace a queued committed snapshot")
	}
	if confirmed.jobKey() != finalized.jobKey() {
		t.Fatal("finalized actions must replace a queued confirmed snapshot")
	}
	if !(pending.priority() < confirmed.priority() && confirmed.priority() < finalized.priority()) {
		t.Fatal("action job priorities must follow finality")
	}
}

func TestActionsPriorityUsesUpdateFinality(t *testing.T) {
	hint := actionsHint{
		TraceKey:       "trace",
		UpdateFinality: indexModels.FinalityStateFinalized,
		TraceFinality:  indexModels.FinalityStatePending,
	}

	if hint.priority() != finalizedPriority {
		t.Fatal("a finalized update must keep finalized priority even when the resulting trace is still pending")
	}
}
