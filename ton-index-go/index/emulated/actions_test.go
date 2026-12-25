package emulated

import (
	"reflect"
	"slices"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
)

func TestPendingActionExtraCurrencies(t *testing.T) {
	const amount = "18446744073709551616"
	balances := map[string]string{"0": "7", "4294967295": amount}
	latest := models.ExpandActionTypeShortcuts([]string{"latest"})
	for _, typ := range []string{"call_contract", "ton_transfer"} {
		for _, tc := range []struct {
			name string
			wire any
			want map[string]string
		}{
			{"omitted", nil, map[string]string{}},
			{"empty", map[uint32]string{}, map[string]string{}},
			{"numeric IDs", map[uint32]string{0: "7", 4294967295: amount}, balances},
			{"decimal IDs", balances, balances},
		} {
			t.Run(typ+"/"+tc.name, func(t *testing.T) {
				row := map[string]any{"type": typ, "payload": []byte{1, 0x80}}
				if tc.wire != nil {
					row["value_extra_currencies"] = tc.wire
				}
				wire := decodeAction(t, row)
				raw, err := wire.ToRawAction()
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(raw.ExtraCurrencies, tc.want) {
					t.Fatalf("extra currencies = %#v, want %#v", raw.ExtraCurrencies, tc.want)
				}
				pending, err := parse.ParseRawAction(raw)
				if err != nil {
					t.Fatal(err)
				}
				stored, err := parse.ParseRawAction(&models.RawAction{
					Type: typ, ExtraCurrencies: tc.want, Finality: models.FinalityStateFinalized,
				})
				if err != nil {
					t.Fatal(err)
				}
				if pending.Type != stored.Type || !reflect.DeepEqual(pending.Details, stored.Details) {
					t.Errorf("pending %s %+v, stored %s %+v", pending.Type, pending.Details, stored.Type, stored.Details)
				}
				if !slices.Contains(latest, pending.Type) {
					t.Errorf("latest subscriptions exclude parsed type %q", pending.Type)
				}
			})
		}
	}
}
