package v2

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	models "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func TestReplayBatchesIndexesTracesAndAccountPairs(t *testing.T) {
	ctx := context.Background()
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStateFinalized)
	raw, err := rdb.HGetAll(ctx, string(key)).Result()
	if err != nil {
		t.Fatal(err)
	}
	sub := completionSubscription(key, models.FinalityStateConfirmed)
	sub.EventTypes[EventAccountStateChange] = struct{}{}
	var hashes []string
	pipe := rdb.Pipeline()
	for i := 1; i <= 100; i++ {
		address := replayAddress(byte(i))
		hash := string(replayHash(byte(i)))
		hashes = append(hashes, hash)
		sub.SubscribedAddresses[address] = struct{}{}
		pipe.HSet(ctx, hash, raw)
		// Each trace is present in both indexes, and one is also requested directly.
		for _, prefix := range []string{"", "_aai:"} {
			pipe.ZAdd(ctx, prefix+string(address), redis.Z{Member: hash + ":member"})
		}
		seedReplayAccount(t, rdb, address, "", 100, models.FinalityStateFinalized)
		seedReplayAccount(t, rdb, address, "", 101, models.FinalityStateConfirmed)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	hook := &replayReadBarrier{}
	rdb.AddHook(hook)
	manager := NewClientManager(rdb)
	c, s := replayClient(manager, sub)
	events := runReplay(t, s, true)
	wantBatches := []string{
		"zrange:32", "zrange:32", "zrange:32", "zrange:32", "zrange:32", "zrange:32", "zrange:8",
		"hgetall:32", "hgetall:32", "hgetall:32", "hgetall:4",
		"hgetall:32", "hgetall:32", "hgetall:32", "hgetall:32", "hgetall:32", "hgetall:32", "hgetall:8",
	}
	if !slices.Equal(hook.batches, wantBatches) || hook.accountReads.Load() != 200 {
		t.Fatalf("unexpected Redis batches: %v, account reads: %d", hook.batches, hook.accountReads.Load())
	}
	if len(events) != 401 {
		t.Fatalf("got %d events, want 100 transaction/action pairs, one trace and 100 account pairs", len(events))
	}
	slices.Sort(hashes)
	i := 0
	for _, hash := range hashes {
		if hash == string(key) {
			var live []clientMessage
			for _, n := range completionLiveNotifications(manager, key, 7) {
				data, err := json.Marshal(n.AdjustForClient(c))
				if err != nil {
					t.Fatal(err)
				}
				live = append(live, clientMessage{data: data})
			}
			if !reflect.DeepEqual(events[i:i+3], decodeReplayEvents(t, live)) {
				t.Fatal("batched replay and live transaction/action/trace JSON differ")
			}
		}
		for _, kind := range []string{"transactions", "actions", "trace"} {
			if kind == "trace" && hash != string(key) {
				continue
			}
			if events[i]["type"] != kind || events[i]["trace_external_hash_norm"] != hash {
				t.Fatalf("event %d: want %s for %s", i, kind, hash)
			}
			i++
		}
	}
	for ; i < len(events); i += 2 {
		final, confirmed := events[i], events[i+1]
		if final["account"] != confirmed["account"] || final["finality"] != "finalized" || confirmed["finality"] != "confirmed" {
			t.Fatalf("account versions out of order: %v %v", final, confirmed)
		}
	}
}

func TestReplayStopsAccountBatchesWhenSubscriptionBecomesTraceOnly(t *testing.T) {
	ctx := context.Background()
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStateFinalized)
	sub := Subscription{SubscribedAddresses: AddressSet{}, MinFinality: models.FinalityStateFinalized,
		EventTypes: makeEventSet([]EventType{EventAccountStateChange, EventJettonsChange})}
	for i := 1; i <= 100; i++ {
		address := replayAddress(byte(i))
		sub.SubscribedAddresses[address] = struct{}{}
		// The first batch is in flight when the filters change. Decoding even
		// one of the obsolete states would fail the whole replay.
		if err := rdb.HSet(ctx, "account_finalized:"+string(address), "lt", 100, "state", "\xc1").Err(); err != nil {
			t.Fatal(err)
		}
	}
	hook := &replayReadBarrier{nextKey: string(key), started: make(chan struct{}), release: make(chan struct{})}
	rdb.AddHook(hook)
	manager := NewClientManager(rdb)
	c, s := replayClient(manager, sub)
	defer s.cancel()
	done := make(chan []clientMessage, 1)
	go func() { done <- pumpReplay(s, true) }()
	select {
	case <-hook.started:
	case <-time.After(time.Second):
		t.Fatal("account replay did not start")
	}
	err := manager.updateSubscription(c, func(sub *Subscription) error {
		sub.Replace(nil, []EventType{EventTrace})
		sub.ReplaceTraces([]models.HashType{key})
		if manager.requestReplayLocked(c) != nil {
			t.Error("replacement started a second replay worker")
		}
		return c.acceptNotificationLocked(&TraceNotification{
			Type: EventTrace, TraceExternalHashNorm: key, Finality: models.FinalityStateFinalized,
			version: deliveryVersion{seq: 8}, Trace: models.TraceNode{TransactionHash: replayHash(88)},
		})
	})
	close(hook.release)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case messages := <-done:
		events := decodeReplayEvents(t, messages)
		if len(events) != 2 || events[0]["type"] != "trace" || events[1]["trace"].(map[string]any)["tx_hash"] != string(replayHash(88)) {
			t.Fatalf("replacement replay or queued live update lost: %v", events)
		}
		if hook.accountReads.Load() != 32 || hook.nextReads.Load() != 1 {
			t.Fatalf("read %d obsolete accounts and %d replacement traces", hook.accountReads.Load(), hook.nextReads.Load())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replacement replay did not finish")
	}
}
