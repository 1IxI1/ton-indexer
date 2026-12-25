package v2

import (
	"strconv"
	"testing"

	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func TestDeliveryClients(t *testing.T) {
	manager := NewClientManager()
	for _, id := range []string{"a", "b", "c"} {
		manager.clients[id] = &Client{ID: id}
	}
	for _, tc := range []struct {
		targets  clientSet
		want     clientSet
		capacity int
	}{
		{nil, clientSet{"a": {}, "b": {}, "c": {}}, 3},
		{clientSet{}, clientSet{}, 0},
		{clientSet{"b": {}}, clientSet{"b": {}}, 1},
		{clientSet{"a": {}, "b": {}, "gone": {}, "missing": {}}, clientSet{"a": {}, "b": {}}, 3},
	} {
		got := manager.deliveryClients(tc.targets)
		if len(got) != len(tc.want) || cap(got) != tc.capacity {
			t.Fatalf("targets %v: got len/cap %d/%d, want %d/%d", tc.targets, len(got), cap(got), len(tc.want), tc.capacity)
		}
		for _, client := range got {
			if _, ok := tc.want[client.ID]; !ok || client != manager.clients[client.ID] {
				t.Fatalf("targets %v: unexpected client %q", tc.targets, client.ID)
			}
			delete(tc.want, client.ID)
		}
	}
}

func BenchmarkDeliveryClients(b *testing.B) {
	manager := NewClientManager()
	for i := range 10_000 {
		id := strconv.Itoa(i)
		manager.clients[id] = &Client{ID: id}
	}
	for _, tc := range []struct {
		name    string
		targets clientSet
		want    int
	}{
		{"one", clientSet{"1": {}}, 1},
		{"all", nil, len(manager.clients)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := len(manager.deliveryClients(tc.targets)); got != tc.want {
					b.Fatalf("got %d recipients, want %d", got, tc.want)
				}
			}
		})
	}
}

func TestHasActionHintSubscribers(t *testing.T) {
	const (
		traceKey     = indexModels.HashType("trace")
		anotherTrace = indexModels.HashType("another-trace")
		account      = indexModels.AccountAddress("account")
		otherAccount = indexModels.AccountAddress("other-account")
	)
	actionHint := actionsHint{
		TraceKey:       traceKey,
		UpdateSeq:      1,
		UpdateFinality: indexModels.FinalityStateConfirmed,
		TraceFinality:  indexModels.FinalityStatePending,
		ActionsUpdated: true,
		ActionTypesAndAccounts: []actionRoute{{
			Type:     "ton_transfer",
			Accounts: []indexModels.AccountAddress{account},
		}},
	}

	t.Run("no clients", func(t *testing.T) {
		manager := NewClientManager()

		if hasActionHintSubscribers(manager, actionHint) {
			t.Fatal("action hint must be skipped without clients")
		}
	})

	t.Run("matching actions subscriber", func(t *testing.T) {
		manager := NewClientManager()
		addTestClient(manager, &Client{
			ID:        "actions",
			Connected: true,
			Subscription: Subscription{
				SubscribedAddresses: AddressSet{account: {}},
				EventTypes:          makeEventSet([]EventType{EventActions}),
			},
		})

		if !hasActionHintSubscribers(manager, actionHint) {
			t.Fatal("action hint is needed for a matching actions subscriber")
		}
	})

	t.Run("unrelated actions subscriber", func(t *testing.T) {
		manager := NewClientManager()
		addTestClient(manager, &Client{
			ID:        "actions",
			Connected: true,
			Subscription: Subscription{
				SubscribedAddresses: AddressSet{otherAccount: {}},
				EventTypes:          makeEventSet([]EventType{EventActions}),
			},
		})

		if hasActionHintSubscribers(manager, actionHint) {
			t.Fatal("action hint must be skipped when no route matches the subscribed address")
		}
	})

	t.Run("type filter", func(t *testing.T) {
		manager := NewClientManager()
		addTestClient(manager, &Client{
			ID:        "actions",
			Connected: true,
			Subscription: Subscription{
				SubscribedAddresses: AddressSet{account: {}},
				EventTypes:          makeEventSet([]EventType{EventActions}),
				ActionTypes:         []string{"jetton_transfer"},
			},
		})

		if hasActionHintSubscribers(manager, actionHint) {
			t.Fatal("action hint must be skipped when the requested action type cannot match")
		}
	})

	t.Run("extra currency type conversion", func(t *testing.T) {
		manager := NewClientManager()
		addTestClient(manager, &Client{
			ID:        "actions",
			Connected: true,
			Subscription: Subscription{
				SubscribedAddresses: AddressSet{account: {}},
				EventTypes:          makeEventSet([]EventType{EventActions}),
				ActionTypes:         []string{"extra_currency_transfer"},
			},
		})

		if !hasActionHintSubscribers(manager, actionHint) {
			t.Fatal("ton_transfer hint may become extra_currency_transfer after parsing")
		}
	})

	t.Run("matching trace subscriber", func(t *testing.T) {
		manager := NewClientManager()
		addTestClient(manager, &Client{
			ID:        "trace",
			Connected: true,
			Subscription: Subscription{
				SubscribedTraces: TraceSet{traceKey: {}},
				EventTypes:       makeEventSet([]EventType{EventTrace}),
			},
		})

		failedHint := actionHint
		failedHint.ActionsUpdated = false
		failedHint.ActionTypesAndAccounts = nil
		if !hasActionHintSubscribers(manager, failedHint) {
			t.Fatal("failed classification is still needed for a matching trace subscriber")
		}
		failedHint.TraceKey = anotherTrace
		if hasActionHintSubscribers(manager, failedHint) {
			t.Fatal("unsubscribed trace must be skipped")
		}
	})

	t.Run("unrelated or inactive clients", func(t *testing.T) {
		manager := NewClientManager()
		addTestClient(manager, &Client{
			ID:        "transactions",
			Connected: true,
			Subscription: Subscription{
				SubscribedAddresses: AddressSet{account: {}},
				EventTypes:          makeEventSet([]EventType{EventTransactions}),
			},
		})
		addTestClient(manager, &Client{
			ID:        "disconnected-actions",
			Connected: false,
			Subscription: Subscription{
				SubscribedAddresses: AddressSet{account: {}},
				EventTypes:          makeEventSet([]EventType{EventActions}),
			},
		})
		addTestClient(manager, &Client{
			ID:        "actions-without-addresses",
			Connected: true,
			Subscription: Subscription{
				SubscribedAddresses: make(AddressSet),
				EventTypes:          makeEventSet([]EventType{EventActions}),
			},
		})

		if hasActionHintSubscribers(manager, actionHint) {
			t.Fatal("action hint must be skipped for unrelated or disconnected clients")
		}
	})
}

func TestTraceNotificationPreservesEmptyActions(t *testing.T) {
	emptyActions := make([]*indexModels.Action, 0)
	notification := &TraceNotification{
		Type:                  EventTrace,
		Finality:              indexModels.FinalityStateConfirmed,
		TraceExternalHashNorm: "trace",
		Actions:               &emptyActions,
	}
	client := &Client{
		Connected: true,
		Subscription: Subscription{
			MinFinality:      indexModels.FinalityStateConfirmed,
			SubscribedTraces: TraceSet{"trace": {}},
			EventTypes:       makeEventSet([]EventType{EventTrace}),
		},
		TracesForPotentialInvalidation: make(map[indexModels.HashType]bool),
	}

	adjusted, ok := notification.AdjustForClient(client).(*TraceNotification)
	if !ok {
		t.Fatal("trace notification was unexpectedly filtered out")
	}
	if adjusted.Actions == nil || len(*adjusted.Actions) != 0 {
		t.Fatalf("expected an explicit empty actions list, got %#v", adjusted.Actions)
	}
}

func addTestClient(manager *ClientManager, client *Client) {
	manager.mu.Lock()
	defer manager.mu.Unlock()

	manager.clients[client.ID] = client
	manager.addSubscriptionToIndexesLocked(client.ID, &client.Subscription)
}
