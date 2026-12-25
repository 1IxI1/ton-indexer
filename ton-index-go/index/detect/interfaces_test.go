package detect

import (
	"slices"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/xssnick/tonutils-go/tlb"
)

func TestInterfaceMatchCache(t *testing.T) {
	scans := 0
	match := cachedMethodMatcher(func(interfaces []Interface, ids []uint32) []string {
		scans++
		return matchMethods(interfaces, ids)
	})
	sale := uint32(tlb.MethodNameHash("get_sale_data"))
	wallet := uint32(tlb.MethodNameHash("get_wallet_data"))
	methods := []uint32{sale, wallet}
	for range 100 {
		got := detectInterface("IINLe3KxEhR+Gy+0V7hOdNGjDwT3N9T2KmaOlVLSty8=", methods, match)
		if !slices.Equal(got, []string{"wallet_v5r1"}) || scans != 0 {
			t.Fatalf("exact match: %v, method scans: %d", got, scans)
		}
	}

	want := []string{"jetton_wallet", "nft_auction_v1", "nft_sale"}
	for _, hash := range []string{"unknown", "unknown", "another"} {
		got := detectInterface(hash, slices.Clone(methods), match)
		if !slices.Equal(got, want) || scans != 1 {
			t.Fatalf("method match: %v, method scans: %d", got, scans)
		}
		got[0] = "changed"
	}
	if got := detectInterface("unknown", []uint32{wallet}, match); !slices.Equal(got, []string{"jetton_wallet"}) || scans != 2 {
		t.Fatalf("different methods: %v, method scans: %d", got, scans)
	}
	for range 2 {
		if got := detectInterface("", []uint32{0}, match); got != nil || scans != 3 {
			t.Fatalf("unmatched methods: %#v, method scans: %d", got, scans)
		}
	}
	if got := detectInterface("", nil, match); got == nil || len(got) != 0 || scans != 3 {
		t.Fatalf("empty methods: %#v, method scans: %d", got, scans)
	}
}

func TestMarkAccountStatesExoticMethods(t *testing.T) {
	hash := models.HashType("kUmuUcHkaJcQzr94MCl7Fqz7rbNjqSClN4k+f/7sp2g=")
	states := []models.AccountStateFull{{CodeHash: &hash}, {CodeHash: &hash}}
	if err := MarkAccountStates(states); err != nil {
		t.Fatal(err)
	}
	for _, s := range states {
		if s.Interfaces == nil || !slices.Equal(*s.Interfaces, []string{"tg_wallet"}) ||
			s.ContractMethods == nil || !slices.Equal(*s.ContractMethods, exoticContractMethods[hash.String()]) {
			t.Fatalf("missing Telegram wallet methods or interface: %+v", s)
		}
	}
	(*states[0].ContractMethods)[0] = 0
	if (*states[1].ContractMethods)[0] == 0 {
		t.Fatal("account states share a mutable method list")
	}
}
