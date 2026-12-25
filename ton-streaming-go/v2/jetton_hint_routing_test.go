package v2

import (
	"context"
	"testing"

	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/vmihailenco/msgpack/v5"
)

func TestJettonHintRoutingBeforeRedis(t *testing.T) {
	m := NewClientManager()
	owner, wallet, other := replayAddress(1), replayAddress(2), replayAddress(3)
	addTestClient(m, &Client{ID: "owner", Connected: true, Subscription: Subscription{
		SubscribedAddresses: AddressSet{owner: {}},
		EventTypes:          makeEventSet([]EventType{EventJettonsChange}),
		MinFinality:         indexModels.FinalityStateFinalized,
	}})
	for _, tc := range []struct {
		name           string
		account, owner indexModels.AccountAddress
		wallet         *bool
		want           bool
	}{
		{"legacy", wallet, "", nil, true},
		{"incomplete", wallet, "", new(true), true},
		{"ordinary", owner, "", new(false), false},
		{"by owner", wallet, owner, new(true), true},
		{"by wallet", owner, other, new(true), true},
		{"unrelated", wallet, other, new(true), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{"account": string(tc.account), "lt": uint64(42), "finality": uint8(indexModels.FinalityStateFinalized)}
			if tc.wallet != nil {
				raw["is_jetton_wallet"], raw["jetton_owner"] = *tc.wallet, string(tc.owner)
			}
			wire, err := msgpack.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			h, err := decodeAccountStateHint(string(wire))
			if err != nil {
				t.Fatal(err)
			}
			if hasAccountStateSubscribers(m, h) != tc.want {
				t.Fatalf("routing mismatch: %+v", h)
			}
			if !tc.want {
				// A filtered hint must return before using the Redis client.
				ProcessAccountStateHint(context.Background(), nil, h, m)
			}
			h.Finality = indexModels.FinalityStateConfirmed
			if hasAccountStateSubscribers(m, h) {
				t.Fatal("ignored minimum finality")
			}
		})
	}
	addTestClient(m, &Client{ID: "state", Connected: true, Subscription: Subscription{
		SubscribedAddresses: AddressSet{wallet: {}},
		EventTypes:          makeEventSet([]EventType{EventAccountStateChange}),
	}})
	h := accountStateHint{Account: wallet, Finality: indexModels.FinalityStateFinalized, IsJettonWallet: new(false)}
	if !hasAccountStateSubscribers(m, h) {
		t.Fatal("ordinary account subscription was filtered")
	}
}
