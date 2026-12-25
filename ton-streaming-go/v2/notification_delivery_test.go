package v2

import (
	"bytes"
	"encoding/json"
	"testing"

	models "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func stateDeliveries() []notificationDelivery {
	wallet, owner := replayAddress(1), replayAddress(2)
	return []notificationDelivery{
		{notification: &AccountStateNotification{
			Type: EventAccountStateChange, Account: wallet, Finality: models.FinalityStateConfirmed,
			State: models.AccountState{Hash: replayHash(3)},
		}},
		{notification: &JettonsNotification{
			Type: EventJettonsChange, Finality: models.FinalityStateConfirmed,
			Jetton:      models.JettonWallet{Address: wallet, Owner: owner, Balance: "123"},
			AddressBook: &models.AddressBook{wallet: {}}, Metadata: &models.Metadata{owner: {IsIndexed: true}},
		}},
	}
}

func stateSubscriber(variant int) *Client {
	return &Client{
		Connected: true, sendChan: make(chan clientMessage, 1),
		Subscription: Subscription{
			SubscribedAddresses: AddressSet{replayAddress(1): {}},
			EventTypes:          makeEventSet([]EventType{EventAccountStateChange, EventJettonsChange}),
			IncludeAddressBook:  variant&1 != 0, IncludeMetadata: variant&2 != 0,
		},
	}
}

func TestStateDeliveryEncodesOnlyAcceptedVariants(t *testing.T) {
	for _, delivery := range stateDeliveries() {
		n := delivery.notification
		key, _ := notificationIdentity(n)
		t.Run(string(key.kind), func(t *testing.T) {
			calls := 0
			encode := delivery.encoder(func(event any) ([]byte, error) {
				calls++
				return json.Marshal(event)
			})
			rejected, replaying := stateSubscriber(0), stateSubscriber(0)
			rejected.Subscription.MinFinality = models.FinalityStateFinalized
			replaying.replay = &replaySession{active: true}
			for _, c := range []*Client{rejected, replaying} {
				if err := c.acceptEncodedNotificationLocked(n, encode); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 0 || len(replaying.replay.pending) != 1 || len(rejected.sendChan) != 0 {
				t.Fatal("serialization ran before subscription or replay checks")
			}
			for i := range 100 {
				c := stateSubscriber(i)
				want, err := json.Marshal(n.AdjustForClient(c))
				if err != nil {
					t.Fatal(err)
				}
				if err := c.acceptEncodedNotificationLocked(n, encode); err != nil {
					t.Fatal(err)
				}
				if len(c.sendChan) != 1 || !bytes.Equal((<-c.sendChan).data, want) {
					t.Fatalf("subscriber %d received the wrong JSON variant", i)
				}
			}
			wantCalls := 1
			if key.kind == EventJettonsChange {
				wantCalls = 4
			}
			if calls != wantCalls {
				t.Fatalf("got %d serializations, want %d", calls, wantCalls)
			}
		})
	}
}

func BenchmarkStateNotificationDelivery(b *testing.B) {
	for _, delivery := range stateDeliveries() {
		key, _ := notificationIdentity(delivery.notification)
		b.Run(string(key.kind), func(b *testing.B) {
			clients := make([]*Client, 100)
			for i := range clients {
				clients[i] = stateSubscriber(i)
			}
			b.ReportAllocs()
			for b.Loop() {
				encode := delivery.encoder(json.Marshal)
				for _, c := range clients {
					if err := c.acceptEncodedNotificationLocked(delivery.notification, encode); err != nil {
						b.Fatal(err)
					}
					<-c.sendChan
				}
			}
		})
	}
}
