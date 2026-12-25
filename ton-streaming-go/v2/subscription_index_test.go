package v2

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func TestJettonSubscriberProbeMatchesRouting(t *testing.T) {
	for _, size := range []int{1, 1000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			manager := NewClientManager()
			var last *Client
			for i := 0; i < size; i++ {
				last = &Client{ID: fmt.Sprint(i), Connected: true, Subscription: Subscription{
					SubscribedAddresses: AddressSet{replayAddress(1): {}},
					EventTypes:          eventSet{EventJettonsChange: {}},
					MinFinality:         indexModels.FinalityStateFinalized,
				}}
				addTestClient(manager, last)
			}
			check := func() {
				t.Helper()
				for _, finality := range []indexModels.FinalityState{indexModels.FinalityStateConfirmed, indexModels.FinalityStateFinalized} {
					want := len(manager.subscribersForEvent(EventJettonsChange, finality)) > 0
					hint := accountStateHint{Account: replayAddress(2), Finality: finality}
					if manager.hasEventSubscribers(EventJettonsChange, finality) != want || hasAccountStateSubscribers(manager, hint) != want {
						t.Fatalf("probe disagrees with jetton routing at %s, want %v", finality, want)
					}
				}
			}
			check()
			last.Subscription.MinFinality = indexModels.FinalityStateConfirmed
			check()
			last.Connected = false
			check()
			for _, c := range manager.clients {
				c.Connected = false
			}
			check()
			addTestClient(manager, &Client{ID: "state", Connected: true, Subscription: Subscription{
				SubscribedAddresses: AddressSet{replayAddress(2): {}}, EventTypes: eventSet{EventAccountStateChange: {}},
			}})
			if !hasAccountStateSubscribers(manager, accountStateHint{Account: replayAddress(2), Finality: indexModels.FinalityStateConfirmed}) {
				t.Fatal("account state route lost with no eligible jetton subscribers")
			}
		})
	}
}

func TestUnsubscribeOnlyTouchesRemovedRoutes(t *testing.T) {
	const count = 1000
	manager := NewClientManager()
	key := replayHash(1)
	client := &Client{ID: "client", Connected: true, Subscription: Subscription{
		SubscribedAddresses: make(AddressSet),
		SubscribedTraces:    TraceSet{key: {}},
		EventTypes:          eventSet{EventTrace: {}, EventTransactions: {}, EventActions: {}},
	}}
	addresses := make([]indexModels.AccountAddress, count)
	for i := range addresses {
		addresses[i] = indexModels.AccountAddress(fmt.Sprintf("0:%064X", i))
		client.Subscription.SubscribedAddresses[addresses[i]] = struct{}{}
	}
	addTestClient(manager, client)
	traceGroup := manager.traceSubscribers[key]
	lastGroup := manager.addressSubscribers[EventTransactions][addresses[count-1]]
	operations := 0
	for i, address := range addresses {
		if _, ok := lastGroup[client.ID]; !ok {
			t.Fatalf("untouched address was reindexed at step %d", i)
		}
		operations += manager.unsubscribe(client, []indexModels.AccountAddress{address, address}, nil)
		operations += manager.unsubscribe(client, []indexModels.AccountAddress{address}, nil)
		if operations != 2*(i+1) {
			t.Fatalf("after %d addresses, removed %d routes", i+1, operations)
		}
		if _, ok := traceGroup[client.ID]; !ok {
			t.Fatal("address removal touched the trace index")
		}
	}
	if len(manager.addressSubscribers) != 0 || len(manager.eventSubscribers) != 1 || len(manager.eventSubscribers[EventTrace]) != 1 {
		t.Fatalf("unexpected index after last address: %v", manager.eventSubscribers)
	}
	for _, want := range []int{1, 0} {
		if removed := manager.unsubscribe(client, nil, TraceSet{key: {}}); removed != want {
			t.Fatalf("removed %d trace routes, want %d", removed, want)
		}
	}
	if len(manager.traceSubscribers) != 0 || len(manager.eventSubscribers) != 0 {
		t.Fatal("empty trace groups retained")
	}
}

func TestSubscriptionReplacementPreservesSharedRoutesAndValidationOrder(t *testing.T) {
	a, b, d := replayAddress(10), replayAddress(11), replayAddress(12)
	key := replayHash(0xa1)
	req := SSERequest{
		Types:                  []EventType{EventTransactions, EventTrace},
		Addresses:              []string{string(b), string(d), strings.ToLower(string(b))},
		TraceExternalHashNorms: []string{string(key), strings.Repeat("a1", 32)},
	}
	addresses, traces, _, err := ValidateSSERequest(&req)
	if err != nil || !slices.Equal(addresses, []indexModels.AccountAddress{b, d}) || !slices.Equal(traces, []indexModels.HashType{key}) {
		t.Fatalf("validation order or normalization changed: %v %v %v", addresses, traces, err)
	}
	next, err := validateSSESubscription(&req, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	manager := NewClientManager()
	client := &Client{ID: "client", Connected: true, LimitingKey: "key", Subscription: Subscription{
		SubscribedAddresses: AddressSet{a: {}, b: {}}, SubscribedTraces: TraceSet{key: {}}, EventTypes: makeEventSet(req.Types),
	}}
	addTestClient(manager, client)
	group, traceGroup := manager.addressSubscribers[EventTransactions][b], manager.traceSubscribers[key]
	if err := manager.rateLimiter.RegisterConnection("key", client.ID, RateLimitConfig{MaxParallelConnections: 1, MaxSubscribedAddresses: 2}); err != nil {
		t.Fatal(err)
	}
	replace := func(sub *Subscription) error {
		if err := checkAddressLimit(client, len(next.SubscribedAddresses), manager.rateLimiter, true); err != nil {
			return err
		}
		*sub = next
		return nil
	}
	next.SubscribedAddresses[a] = struct{}{}
	if err := manager.updateSubscription(client, replace); err == nil || len(manager.addressSubscribers[EventTransactions][a]) != 1 {
		t.Fatal("failed replacement changed the existing subscription")
	}
	delete(next.SubscribedAddresses, a)
	if err := manager.updateSubscription(client, replace); err != nil {
		t.Fatal(err)
	}
	current := manager.addressSubscribers[EventTransactions]
	if len(current[a]) != 0 || len(current[d]) != 1 || len(group) != 1 || len(traceGroup) != 1 {
		t.Fatalf("overlapping routes were rebuilt: %v %v", current, traceGroup)
	}
}

func BenchmarkOverlappingSubscriptionReplacement(b *testing.B) {
	// Alternate between sets sharing 999 out of 1000 addresses.
	var inputs [2][]string
	for i := range inputs {
		for j := 0; j < 1000; j++ {
			inputs[i] = append(inputs[i], fmt.Sprintf("0:%064X", i+j))
		}
	}
	kinds := []EventType{EventTransactions, EventActions}
	for _, rebuild := range []bool{true, false} {
		b.Run(fmt.Sprintf("rebuild=%v", rebuild), func(b *testing.B) {
			manager := NewClientManager()
			client := &Client{ID: "client", Connected: true}
			addTestClient(manager, client)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var ordered *[]indexModels.AccountAddress
				if rebuild {
					values := make([]indexModels.AccountAddress, 0, len(inputs[i%2]))
					ordered = &values
				}
				addresses, err := validateAddressesAndTypes(inputs[i%2], kinds, ordered)
				if err != nil {
					b.Fatal(err)
				}
				if rebuild {
					manager.mu.Lock()
					client.mu.Lock()
					manager.removeSubscriptionFromIndexesLocked(client.ID, &client.Subscription)
					client.Subscription.Replace(*ordered, kinds)
					manager.addSubscriptionToIndexesLocked(client.ID, &client.Subscription)
					client.mu.Unlock()
					manager.mu.Unlock()
					continue
				}
				events := makeEventSet(kinds)
				if err := manager.updateSubscription(client, func(sub *Subscription) error {
					sub.SubscribedAddresses, sub.EventTypes = addresses, events
					return nil
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestSubscriptionIndexRoutesByAddressAndFinality(t *testing.T) {
	const (
		account = indexModels.AccountAddress("0:AAAA")
		trace   = indexModels.HashType("trace")
	)
	manager := NewClientManager()
	client := &Client{
		ID:        "client",
		Connected: true,
		Subscription: Subscription{
			SubscribedAddresses: AddressSet{account: {}},
			SubscribedTraces:    TraceSet{trace: {}},
			EventTypes: makeEventSet([]EventType{
				EventTransactions,
				EventTrace,
			}),
			MinFinality: indexModels.FinalityStateConfirmed,
		},
	}
	addTestClient(manager, client)

	pending := manager.subscribersForAddresses(EventTransactions, []indexModels.AccountAddress{account}, indexModels.FinalityStatePending)
	if len(pending) != 0 {
		t.Fatal("confirmed-only client must not receive pending transactions")
	}

	confirmed := manager.subscribersForAddresses(EventTransactions, []indexModels.AccountAddress{account}, indexModels.FinalityStateConfirmed)
	if _, ok := confirmed[client.ID]; !ok {
		t.Fatal("matching confirmed transaction subscriber was not found")
	}

	traceSubscribers := manager.subscribersForTrace(trace, indexModels.FinalityStateFinalized)
	if _, ok := traceSubscribers[client.ID]; !ok {
		t.Fatal("matching trace subscriber was not found")
	}
}

func TestUpdatingSubscriptionReplacesOldRoutes(t *testing.T) {
	const (
		oldAccount = indexModels.AccountAddress("0:AAAA")
		newAccount = indexModels.AccountAddress("0:BBBB")
	)
	manager := NewClientManager()
	client := &Client{
		ID:        "client",
		Connected: true,
		Subscription: Subscription{
			SubscribedAddresses: AddressSet{oldAccount: {}},
			EventTypes:          makeEventSet([]EventType{EventTransactions}),
		},
	}
	addTestClient(manager, client)

	err := manager.updateSubscription(client, func(subscription *Subscription) error {
		subscription.Replace([]indexModels.AccountAddress{newAccount}, []EventType{EventAccountStateChange})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	oldTargets := manager.subscribersForAddresses(EventTransactions, []indexModels.AccountAddress{oldAccount}, indexModels.FinalityStateFinalized)
	if len(oldTargets) != 0 {
		t.Fatal("old transaction route was not removed")
	}

	newTargets := manager.subscribersForAddresses(
		EventAccountStateChange, []indexModels.AccountAddress{newAccount}, indexModels.FinalityStateFinalized)
	if _, ok := newTargets[client.ID]; !ok {
		t.Fatal("new account-state route was not added")
	}
}

func TestUpdatingDisconnectedClientDoesNotRestoreRoutes(t *testing.T) {
	const (
		oldAccount = indexModels.AccountAddress("0:AAAA")
		newAccount = indexModels.AccountAddress("0:BBBB")
	)
	manager := NewClientManager()
	client := &Client{
		ID:        "client",
		Connected: true,
		Subscription: Subscription{
			SubscribedAddresses: AddressSet{oldAccount: {}},
			EventTypes:          makeEventSet([]EventType{EventTransactions}),
		},
	}
	addTestClient(manager, client)

	manager.mu.Lock()
	client.mu.Lock()
	client.Connected = false
	manager.removeSubscriptionFromIndexesLocked(client.ID, &client.Subscription)
	delete(manager.clients, client.ID)
	client.mu.Unlock()
	manager.mu.Unlock()

	updateCalled := false
	err := manager.updateSubscription(client, func(subscription *Subscription) error {
		updateCalled = true
		subscription.Replace([]indexModels.AccountAddress{newAccount}, []EventType{EventAccountStateChange})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if updateCalled {
		t.Fatal("subscription update was applied after the client disconnected")
	}

	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if len(manager.eventSubscribers) != 0 || len(manager.addressSubscribers) != 0 || len(manager.traceSubscribers) != 0 {
		t.Fatal("disconnected client was restored in subscription indexes")
	}
}
