package v2

import (
	"context"
	"testing"

	accountModels "github.com/toncenter/ton-indexer/ton-emulate-go/models"
	models "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func deliverReplayLive(t *testing.T, c *Client, notifications ...Notification) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range notifications {
		if err := c.acceptNotificationLocked(n); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReplayFinalizedSnapshotCoversOldInvalidation(t *testing.T) {
	c, s := replayClient(NewClientManager(), Subscription{
		SubscribedAddresses: AddressSet{replayAddress(1): {}}, EventTypes: makeEventSet([]EventType{EventTransactions}),
		MinFinality: models.FinalityStateConfirmed,
	})
	confirmed, finalized := replayTransaction(1), replayTransaction(2)
	confirmed.Finality, finalized.Finality = models.FinalityStateConfirmed, models.FinalityStateFinalized
	deliverReplayLive(t, c,
		&TraceInvalidatedNotification{Type: EventTraceInvalidated, TraceExternalHashNorm: replayHash(9)},
		confirmed, finalized)
	if err := s.send(finalized, true); err != nil {
		t.Fatal(err)
	}
	if events := runReplay(t, s, false); len(events) != 1 || events[0]["finality"] != "finalized" {
		t.Fatalf("replayed a previous generation after finalization: %v", events)
	}
	deliverReplayLive(t, c, confirmed, finalized)
	if events := replayEvents(t, c); len(events) != 0 {
		t.Fatalf("finalized watermark lost at handoff: %v", events)
	}
}

func TestReplayInvalidationIsBoundToRedisRead(t *testing.T) {
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStateConfirmed)
	c, s := replayClient(NewClientManager(rdb), Subscription{
		SubscribedAddresses: AddressSet{replayAddress(1): {}}, EventTypes: makeEventSet([]EventType{EventTransactions}),
		MinFinality: models.FinalityStateConfirmed,
	})
	invalidate := &TraceInvalidatedNotification{Type: EventTraceInvalidated, TraceExternalHashNorm: key}
	old := replayTransaction(99)
	old.Finality = models.FinalityStateConfirmed
	if err := s.send(old, true); err != nil {
		t.Fatal(err)
	}
	replayEvents(t, c)
	unrelated := replayTransaction(12)
	unrelated.Finality, unrelated.TraceExternalHashNorm = models.FinalityStateConfirmed, replayHash(10)
	// The old high sequence, its invalidation and an unrelated trace are
	// queued before Redis returns a new generation (sequence 7) for key.
	deliverReplayLive(t, c, old, unrelated, invalidate)
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	recreated := replayTransaction(1)
	recreated.Finality = models.FinalityStateConfirmed
	deliverReplayLive(t, c, invalidate, recreated, recreated)
	events := runReplay(t, s, false)
	if len(events) != 5 || events[0]["type"] != "trace_invalidated" || events[1]["type"] != "transactions" ||
		events[1]["trace_external_hash_norm"] != string(key) || events[2]["trace_external_hash_norm"] != string(replayHash(10)) ||
		events[3]["type"] != "trace_invalidated" || events[4]["trace_external_hash_norm"] != string(key) {
		t.Fatalf("wrong generation or unrelated event lost: %v", events)
	}
}

func TestReplayAccountDeletionAndRecreation(t *testing.T) {
	rdb := replayRedis(t)
	address := replayAddress(10)
	sub := Subscription{SubscribedAddresses: AddressSet{address: {}}, EventTypes: makeEventSet([]EventType{EventAccountStateChange}),
		MinFinality: models.FinalityStateConfirmed}
	deleted := packReplay(t, accountModels.AccountState{AccountStatus: "nonexist"})
	seedDeletion := func(f models.FinalityState) {
		t.Helper()
		key := accountStateRedisKey(accountStateHint{Account: address, Finality: f})
		if err := rdb.HSet(context.Background(), key, "lt", 0, "state", deleted).Err(); err != nil {
			t.Fatal(err)
		}
	}
	state := func(f models.FinalityState, lt uint64) *AccountStateNotification {
		status := "active"
		if lt == 0 {
			status = "nonexist"
		}
		return &AccountStateNotification{Type: EventAccountStateChange, Account: address,
			Finality: f, version: deliveryVersion{seq: lt}, State: models.AccountState{AccountStatus: &status}}
	}
	confirmed, finalized := models.FinalityStateConfirmed, models.FinalityStateFinalized
	seedDeletion(confirmed)
	c, s := replayClient(NewClientManager(rdb), sub)
	deliverReplayLive(t, c, state(confirmed, 100))
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	deliverReplayLive(t, c, state(confirmed, 0), state(finalized, 0), state(finalized, 0), state(confirmed, 0),
		state(confirmed, 101), state(finalized, 101), state(confirmed, 101))
	events := runReplay(t, s, false)
	if len(events) != 4 {
		t.Fatalf("want confirmed and finalized deletion, then recreation: %v", events)
	}
	for i, status := range []string{"nonexist", "nonexist", "active", "active"} {
		if events[i]["state"].(map[string]any)["account_status"] != status ||
			events[i]["finality"] != []string{"confirmed", "finalized"}[i%2] {
			t.Fatalf("unexpected event %d: %v", i, events[i])
		}
	}

	seedReplayAccount(t, rdb, address, "", 100, finalized)
	c, s = replayClient(NewClientManager(rdb), sub)
	deliverReplayLive(t, c, state(finalized, 0))
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	deliverReplayLive(t, c, state(finalized, 0), state(finalized, 0), state(finalized, 100), state(confirmed, 100))
	events = runReplay(t, s, false)
	if len(events) != 3 || events[1]["finality"] != "confirmed" || events[2]["finality"] != "finalized" {
		t.Fatalf("lost deletion or replayed a pre-deletion LT: %v", events)
	}
	seedDeletion(finalized)
	_, s = replayClient(NewClientManager(rdb), sub)
	if events := runReplay(t, s, true); len(events) != 1 || events[0]["finality"] != "finalized" {
		t.Fatalf("equal deletion snapshots must emit only finalized: %v", events)
	}
}

func TestReplayBufferedDeletionOfKnownAccount(t *testing.T) {
	address := replayAddress(11)
	c, s := replayClient(NewClientManager(), Subscription{SubscribedAddresses: AddressSet{address: {}},
		EventTypes: makeEventSet([]EventType{EventAccountStateChange}), MinFinality: models.FinalityStateConfirmed})
	if err := s.send(&AccountStateNotification{Type: EventAccountStateChange, Account: address,
		Finality: models.FinalityStateFinalized, version: deliveryVersion{seq: 100}}, true); err != nil {
		t.Fatal(err)
	}
	status := "nonexist"
	deletion := &AccountStateNotification{Type: EventAccountStateChange, Account: address,
		Finality: models.FinalityStateConfirmed, State: models.AccountState{AccountStatus: &status}}
	deliverReplayLive(t, c, deletion, deletion)
	if events := runReplay(t, s, false); len(events) != 2 || events[1]["finality"] != "confirmed" {
		t.Fatalf("expected one buffered deletion: %v", events)
	}
}

func TestReplayReclassificationAtSameTraceSequence(t *testing.T) {
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStateFinalized)
	manager := NewClientManager(rdb)
	sub := completionSubscription(key, models.FinalityStateFinalized)
	delete(sub.EventTypes, EventTransactions)
	c, s := replayClient(manager, sub)
	// A buffered older classification cannot replace the snapshot, even
	// though both refer to the same graph.
	deliverReplayLive(t, c, completionLiveNotifications(manager, key, 7)...)
	if err := rdb.HSet(context.Background(), string(key), "streaming_actions_updated", "0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	if events := runReplay(t, s, false); len(events) != 1 || events[0]["type"] != "trace" || len(events[0]["actions"].([]any)) != 0 {
		t.Fatalf("expected only the unclassified snapshot: %v", events)
	}
	if err := rdb.HSet(context.Background(), string(key), "streaming_actions_updated", "1").Err(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		deliverReplayLive(t, c, completionLiveNotifications(manager, key, 7)...)
	}
	events := replayEvents(t, c)
	if len(events) != 2 || events[0]["type"] != "actions" || events[1]["type"] != "trace" || len(events[1]["actions"].([]any)) != 1 {
		t.Fatalf("expected one new classification for each event kind: %v", events)
	}
	// A correction can retain the same action ID and list length.
	updates := completionLiveNotifications(manager, key, 7)
	for _, update := range updates {
		switch n := update.(type) {
		case *ActionsNotification:
			n.Actions[0].Details = map[string]string{"value": "200"}
		case *TraceNotification:
			(*n.Actions)[0].Details = map[string]string{"value": "200"}
		}
	}
	deliverReplayLive(t, c, updates...)
	deliverReplayLive(t, c, updates...)
	if events := replayEvents(t, c); len(events) != 2 {
		t.Fatalf("expected exactly one payload correction for each event kind: %v", events)
	}
}
