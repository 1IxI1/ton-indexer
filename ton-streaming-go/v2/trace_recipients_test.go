package v2

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	models "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

type delayedEnrichment struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *delayedEnrichment) QueryEnrichment(_, _ []models.AccountAddress, _ models.RequestSettings) (models.AddressBook, models.Metadata, error) {
	r.once.Do(func() {
		close(r.started)
		<-r.release
	})
	return nil, nil, nil
}

func (*delayedEnrichment) Close() {}

func drainDeliveries(manager *ClientManager) {
	for len(manager.broadcast) != 0 {
		manager.deliver(<-manager.broadcast)
	}
}

func TestTraceInputOrdersInvalidationAcrossEnrichment(t *testing.T) {
	rdb := replayRedis(t)
	for _, first := range []string{"transactions", "actions"} {
		t.Run(first, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			key, _, _ := seedReplayTrace(t, rdb, models.FinalityStatePending)
			manager := NewClientManager(rdb)
			// Delay manager delivery too: the invalidation must resolve its
			// recipients after processing the preceding broadcast.
			manager.broadcast = make(chan notificationDelivery, 8)
			client := &Client{ID: "test", Connected: true, sendChan: make(chan clientMessage, 8), Subscription: Subscription{
				SubscribedAddresses: AddressSet{replayAddress(2): {}}, EventTypes: eventSet{EventTransactions: {}, EventActions: {}},
				SupportedActionTypes: []string{"ton_transfer"}, IncludeMetadata: true,
			}}
			addTestClient(manager, client)
			reader := &delayedEnrichment{started: make(chan struct{}), release: make(chan struct{})}
			defer InitConfig(config)
			InitConfig(Config{EnrichmentReader: reader})
			release := sync.OnceFunc(func() { close(reader.release) })
			defer release()
			input := newTraceInput(ctx, rdb, manager, "transactions", "actions", "invalidated")
			tx := transactionHint{TraceKey: key, UpdateSeq: 7, Accounts: []models.AccountAddress{replayAddress(2)}}
			action := actionsHint{TraceKey: key, UpdateSeq: 7, ActionsUpdated: true,
				ActionTypesAndAccounts: []actionRoute{{Type: "ton_transfer", Accounts: tx.Accounts}}}
			payload := packReplay(t, tx)
			if first == "actions" {
				payload = packReplay(t, action)
			}
			input.enqueue(ctx, first, payload)
			select {
			case <-reader.started:
			case <-time.After(3 * time.Second):
				t.Fatal("first notification did not reach enrichment")
			}

			// A queued hint for the old generation must not read the new
			// snapshot, even if the sequence number is reused.
			action.UpdateSeq = 1
			action.UpdateFinality = models.FinalityStateFinalized
			input.enqueue(ctx, "actions", packReplay(t, action))
			input.enqueue(ctx, "invalidated", string(key))
			if err := rdb.HSet(ctx, string(key), "update_seq", "1").Err(); err != nil {
				t.Fatal(err)
			}
			tx.UpdateSeq = 1
			input.enqueue(ctx, "transactions", packReplay(t, tx))
			done := make(chan struct{})
			input.pool.Enqueue(ctx, string(key), "done", normalPriority, func(context.Context) { close(done) })
			if len(manager.broadcast) != 0 {
				t.Fatal("invalidation overtook the in-flight notification")
			}
			release()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("trace worker did not drain")
			}
			drainDeliveries(manager)
			events := replayEvents(t, client)
			if len(events) != 3 || events[0]["type"] != first || events[1]["type"] != "trace_invalidated" || events[2]["type"] != "transactions" {
				t.Fatalf("unexpected delivery order: %v", events)
			}
			if !client.TracesForPotentialInvalidation[key] || len(manager.invalidations.inFlight) != 0 {
				t.Fatal("recreated trace was lost or in-flight reservation leaked")
			}
		})
	}
}

func TestInvalidationTargetsOnlyRecipientsAndRelevantReplay(t *testing.T) {
	manager := NewClientManager()
	manager.broadcast = make(chan notificationDelivery, 8)
	key := replayHash(9)
	sub := Subscription{SubscribedAddresses: AddressSet{replayAddress(1): {}}, EventTypes: eventSet{EventTransactions: {}}}
	add := func(id string, subscription Subscription) *Client {
		c := &Client{ID: id, Connected: true, Subscription: subscription, sendChan: make(chan clientMessage, 8)}
		addTestClient(manager, c)
		return c
	}
	for i := 0; i < 1000; i++ {
		if i%2 == 0 {
			add(fmt.Sprint(i), sub)
		} else {
			add(fmt.Sprint(i), Subscription{SubscribedTraces: TraceSet{key: {}}, EventTypes: eventSet{EventTrace: {}}})
		}
	}
	live, buffered, unrelated := add("live", sub), add("buffered", sub), add("unrelated", sub)
	active := manager.requestReplayLocked(buffered)
	other := manager.requestReplayLocked(unrelated)
	defer active.cancel()
	defer other.cancel()
	wanted := replayHash(3)
	sub.MsgBodyHash = &wanted
	filtered := add("filtered", sub)
	s := manager.requestReplayLocked(filtered)
	if err := s.send(replayTransaction(7), true); err != nil {
		t.Fatal(err)
	}
	if len(runReplay(t, s, false)) != 0 {
		t.Fatal("body filter admitted the snapshot")
	}
	manager.sendNotification(replayTransaction(7), clientSet{live.ID: {}, buffered.ID: {}})
	drainDeliveries(manager)
	if got := len(manager.invalidations.clients(key)); got != 3 {
		t.Fatalf("invalidation would visit %d clients, want 3", got)
	}
	manager.sendNotification(&TraceInvalidatedNotification{Type: EventTraceInvalidated, TraceExternalHashNorm: key}, nil)
	drainDeliveries(manager)
	if len(other.pending) != 0 || len(filtered.sendChan) != 0 {
		t.Fatal("irrelevant invalidation was buffered or exposed to a filtered client")
	}
	if events := replayEvents(t, live); len(events) != 2 || events[1]["type"] != "trace_invalidated" {
		t.Fatalf("live invalidation missing: %v", events)
	}
	if events := runReplay(t, active, false); len(events) != 2 || events[1]["type"] != "trace_invalidated" {
		t.Fatalf("buffered invalidation missing: %v", events)
	}
	recreated := replayTransaction(1)
	recreated.Transactions[0].InMsg = &models.Message{BodyHash: &wanted}
	for i := 0; i < 2; i++ {
		manager.sendNotification(recreated, clientSet{filtered.ID: {}})
	}
	drainDeliveries(manager)
	if events := replayEvents(t, filtered); len(events) != 1 || events[0]["type"] != "transactions" {
		t.Fatalf("filtered replay did not reset its version: %v", events)
	}
	disconnectClient(manager, filtered, nil)
	if manager.invalidations.interested(key) {
		t.Fatal("disconnect retained replay or live recipients")
	}
}

func TestReplayIndexesTraceBeforeSnapshotRead(t *testing.T) {
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStatePending)
	hook := &replayReadBarrier{key: string(key), started: make(chan struct{}), release: make(chan struct{})}
	rdb.AddHook(hook)
	manager := NewClientManager(rdb)
	manager.broadcast = make(chan notificationDelivery, 1)
	_, s := replayClient(manager, Subscription{SubscribedTraces: TraceSet{key: {}}, EventTypes: eventSet{EventTrace: {}}})
	defer s.cancel()
	done := make(chan []clientMessage, 1)
	go func() { done <- pumpReplay(s, true) }()
	select {
	case <-hook.started:
	case <-time.After(3 * time.Second):
		t.Fatal("replay did not start reading the snapshot")
	}
	manager.sendNotification(&TraceInvalidatedNotification{Type: EventTraceInvalidated, TraceExternalHashNorm: key}, nil)
	drainDeliveries(manager)
	close(hook.release)
	select {
	case messages := <-done:
		events := decodeReplayEvents(t, messages)
		if len(events) != 2 || events[0]["type"] != "trace" || events[1]["type"] != "trace_invalidated" {
			t.Fatalf("in-flight replay missed invalidation: %v", events)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replay did not finish")
	}
}

func TestTraceRetirementAfterUnsubscribe(t *testing.T) {
	manager := NewClientManager()
	manager.broadcast = make(chan notificationDelivery, 8)
	client := &Client{ID: "client", Connected: true, sendChan: make(chan clientMessage, 4)}
	addTestClient(manager, client)
	addresses := []models.AccountAddress{replayAddress(1)}
	for i := 0; i < 100; i++ {
		if err := manager.updateSubscription(client, func(sub *Subscription) error {
			sub.Replace(addresses, []EventType{EventTransactions})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		pending := replayTransaction(1)
		key := replayHash(byte(i))
		pending.TraceExternalHashNorm = key
		manager.sendNotification(pending, clientSet{client.ID: {}})
		drainDeliveries(manager)
		manager.unsubscribe(client, addresses, nil)
		hint := transactionHint{TraceKey: key, Accounts: addresses, UpdateFinality: models.FinalityStateFinalized}
		if !client.TracesForPotentialInvalidation[key] || hasTransactionSubscribers(manager, hint) {
			t.Fatal("unsubscribe lost the pending trace or retained its address route")
		}
		hint.TraceFinality = models.FinalityStateFinalized
		if !hasTransactionSubscribers(manager, hint) {
			t.Fatal("final snapshot was discarded after unsubscribe")
		}
		final := &TransactionsNotification{TraceExternalHashNorm: key, Finality: models.FinalityStateFinalized, traceIncomplete: true}
		manager.sendNotification(final, clientSet{})
		drainDeliveries(manager)
		if !client.TracesForPotentialInvalidation[key] {
			t.Fatal("incomplete finalized snapshot retired a pending trace")
		}
		if i%2 == 0 {
			final.traceIncomplete = false
			manager.sendNotification(final, clientSet{})
		}
		manager.sendNotification(&TraceInvalidatedNotification{Type: EventTraceInvalidated, TraceExternalHashNorm: key}, nil)
		drainDeliveries(manager)
		events := replayEvents(t, client)
		if len(events) != 1+i%2 || (i%2 != 0 && events[1]["type"] != "trace_invalidated") {
			t.Fatalf("unexpected events after unsubscribe: %v", events)
		}
		if len(client.TracesForPotentialInvalidation) != 0 || manager.invalidations.interested(key) {
			t.Fatalf("trace %d survived retirement", i)
		}
	}
}
