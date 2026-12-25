package crud

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/detect"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/xssnick/tonutils-go/tlb"
)

type accountQuery func(string, ...any) pgx.Rows

func (q accountQuery) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	return q(sql, args...), nil
}

type accountRows struct {
	pgx.Rows
	values [][]any
	index  int
}

func (r *accountRows) Close()     {}
func (r *accountRows) Err() error { return nil }
func (r *accountRows) Next() bool {
	r.index++
	return r.index <= len(r.values)
}

func (r *accountRows) Scan(dest ...any) error {
	values := r.values[r.index-1]
	if len(dest) != len(values) {
		return fmt.Errorf("scan has %d destinations for %d columns", len(dest), len(values))
	}
	for i, v := range values {
		if v != nil {
			reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(v))
		}
	}
	return nil
}

func TestWalletStateProjection(t *testing.T) {
	const hash = models.HashType("IINLe3KxEhR+Gy+0V7hOdNGjDwT3N9T2KmaOlVLSty8=")
	const data = models.BytesType("te6ccgEBAQEAKwAAUYAAAAC///+IgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAg")
	addresses := []models.AccountAddress{testAlice, testBob, testCarol}
	req := models.AccountRequest{AccountAddress: addresses, IncludeBOC: new(false)}
	states := []models.AccountStateFull{
		{AccountAddress: &addresses[0], Balance: new("123"), AccountStatus: new("active"),
			BalanceExtraCurrencies: map[string]string{"7": "9"}, LastTransactionHash: new(hash),
			LastTransactionLt: new(int64(104)), CodeHash: new(hash), DataBoc: new(data)},
		{AccountAddress: &addresses[1], Balance: new("0"), AccountStatus: new("uninit")},
		{AccountAddress: &addresses[2], Balance: new("8"), AccountStatus: new("active"),
			CodeHash: new(models.HashType("unknown")), DataBoc: new(data),
			ContractMethods: &[]uint32{uint32(tlb.MethodNameHash("get_wallet_data"))}},
	}
	walletJSON := func(accounts []models.AccountStateFull) string {
		t.Helper()
		var wallets []models.WalletState
		for i, state := range accounts {
			wallet, err := parse.ParseWalletState(state)
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 && (wallet.Seqno == nil || *wallet.Seqno != 1) {
				t.Fatalf("unexpected V5R1 seqno: %+v", wallet)
			}
			wallets = append(wallets, *wallet)
		}
		b, err := json.Marshal(wallets)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	wantJSON := walletJSON(states)
	for _, noBook := range []bool{false, true} {
		settings := models.RequestSettings{NoAddressBook: noBook, NoMetadata: true}
		calls := 0
		conn := accountQuery(func(query string, args ...any) pgx.Rows {
			calls++
			want := "SELECT A.account, A.balance, A.balance_extra_currencies, A.account_status, A.last_trans_hash, A.last_trans_lt, A.code_hash, A.data_boc"
			if !noBook {
				want += ", C.methods"
			}
			columns, _, _ := strings.Cut(strings.Join(strings.Fields(query), " "), " FROM ")
			if columns != want || strings.Contains(query, "account_codes") || strings.Contains(query, "contract_methods") == noBook {
				t.Fatalf("unexpected wallet projection: %s", query)
			}
			rows := &accountRows{}
			for _, s := range states {
				boc := s.DataBoc
				if boc != nil {
					boc = new(models.BytesType("'" + string(*boc) + "'"))
				}
				row := []any{s.AccountAddress, s.Balance, s.BalanceExtraCurrencies, s.AccountStatus,
					s.LastTransactionHash, s.LastTransactionLt, s.CodeHash, boc}
				if !noBook {
					row = append(row, s.ContractMethods)
				}
				rows.values = append(rows.values, row)
			}
			return rows
		})
		got, err := readAccountStates(req, conn, settings, true)
		if err != nil {
			t.Fatal(err)
		}
		if gotJSON := walletJSON(got); gotJSON != wantJSON || got[1].BalanceExtraCurrencies == nil {
			t.Fatalf("wallet response changed with noAddressBook=%v: %s", noBook, gotJSON)
		}
		if noBook {
			book, metadata, err := enrichAccountStates(conn, got, settings)
			if err != nil || len(book) != 0 || len(metadata) != 0 || calls != 1 || got[2].ContractMethods != nil || got[2].Interfaces != nil {
				t.Fatalf("unexpected enrichment: %v, %v, %v, %d queries", book, metadata, err, calls)
			}
		} else if got[2].Interfaces == nil || !slices.Equal(*got[2].Interfaces, []string{"jetton_wallet"}) {
			t.Fatal("wallet address book lost method-based detection")
		}
	}
}

func TestAccountStateFiltersAndFlags(t *testing.T) {
	hash := models.HashType("5M87L0xtamHqDytUR9JmeFsmrzY32y3u5rzRqoJvNBI=")
	req := models.AccountRequest{AccountAddress: []models.AccountAddress{testBob, testAlice}, CodeHash: []models.HashType{hash}}
	settings := models.RequestSettings{NoAddressBook: true}
	for _, include := range []*bool{nil, new(true), new(false)} {
		req.IncludeBOC = include
		conn := accountQuery(func(query string, args ...any) pgx.Rows {
			wantBOC := include == nil || *include
			filter := fmt.Sprintf("WHERE A.account in ('%s','%s') AND A.code_hash = '%s' ORDER BY A.account LIMIT 1000", testBob, testAlice, hash)
			if !strings.HasSuffix(query, filter) || !strings.Contains(query, "JOIN contract_methods") ||
				strings.Contains(query, "JOIN account_codes") != wantBOC || strings.Contains(query, "A.data_boc") != wantBOC {
				t.Fatalf("unexpected account query: %s", query)
			}
			return &accountRows{values: [][]any{{&req.AccountAddress[1], hash, nil, nil, nil, nil, nil, nil, nil, &hash, nil, nil, nil}}}
		})
		got, err := readAccountStates(req, conn, settings, false)
		if err != nil || len(got) != 1 || got[0].Interfaces == nil || !slices.Equal(*got[0].Interfaces, []string{"wallet_v5_beta"}) {
			t.Fatalf("account interfaces with address book disabled: %v, %v", got, err)
		}
	}
	empty := accountQuery(func(query string, args ...any) pgx.Rows {
		if !strings.Contains(query, "AND A.code_hash = ") || strings.Contains(query, "contract_methods") {
			t.Fatalf("unexpected filtered wallet query: %s", query)
		}
		return &accountRows{}
	})
	got, err := readAccountStates(req, empty, settings, true)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no matching wallets: %#v, %v", got, err)
	}
	book, metadata, err := enrichAccountStates(nil, got, models.RequestSettings{})
	if err != nil || book == nil || metadata == nil || len(book)+len(metadata) != 0 {
		t.Fatalf("empty page: %#v, %#v, %v", book, metadata, err)
	}
}

func TestAccountStateAddressBookReadsOnlyDNS(t *testing.T) {
	states := make([]models.AccountStateFull, 201)
	addresses := make([]string, len(states))
	for i := range states {
		addresses[i] = fmt.Sprintf("0:%064X", i)
		states[i].AccountAddress = new(models.AccountAddress(addresses[i]))
		switch i % 3 {
		case 0:
			states[i].CodeHash = new(models.HashType("89fKU0k97trCizgZhqhJQDy6w9LFhHea8IEGWvCsS5M="))
		case 1:
			states[i].CodeHash = new(models.HashType("unknown"))
			states[i].ContractMethods = &[]uint32{uint32(tlb.MethodNameHash("get_wallet_data"))}
		}
	}
	if err := detect.MarkAccountStates(states); err != nil {
		t.Fatal(err)
	}
	for _, settings := range []models.RequestSettings{
		{NoMetadata: true},
		{NoMetadata: true, IsTestnet: true},
		{NoMetadata: true, DnsSelfAssignedOnly: true},
	} {
		calls := 0
		domain := "a.ton"
		if settings.DnsSelfAssignedOnly {
			domain = "mine.ton"
		}
		conn := accountQuery(func(query string, args ...any) pgx.Rows {
			calls++
			if !strings.Contains(query, "FROM dns_entries d") || strings.Contains(query, "latest_account_states") ||
				strings.Contains(query, "contract_methods") || strings.Contains(query, dnsWriterIsOwner) != settings.DnsSelfAssignedOnly ||
				!strings.Contains(query, "DISTINCT ON (d.nft_item_owner)") ||
				!strings.Contains(query, "d.nft_item_owner::text = d.dns_wallet::text") ||
				!strings.Contains(query, "ORDER BY d.nft_item_owner, length(d.domain), d.domain") ||
				len(args) != 1 || !slices.Equal(args[0].([]string), addresses) {
				t.Fatalf("unexpected enrichment query: %s", query)
			}
			return &accountRows{values: [][]any{{*states[200].AccountAddress, &domain}}}
		})
		book, _, err := enrichAccountStates(conn, states, settings)
		if err != nil || calls != 1 || len(book) != len(states) {
			t.Fatalf("got %d entries after %d queries: %v", len(book), calls, err)
		}
		for i, state := range states {
			account := *state.AccountAddress
			entry := book[account]
			var interfaces []string
			switch i % 3 {
			case 0:
				interfaces = []string{"wallet_v5_beta"}
			case 1:
				interfaces = []string{"jetton_wallet"}
			}
			want := models.AddressBookRow{
				UserFriendly: new(models.GetAccountAddressFriendly(account, state.CodeHash, settings.IsTestnet)),
				Interfaces:   &interfaces,
			}
			if i == 200 {
				want.Domain = &domain
			}
			if !reflect.DeepEqual(entry, want) {
				t.Fatalf("address %d: got %+v, want %+v", i, entry, want)
			}
		}
	}
}

func TestAccountStateMetadataWithoutAddressBook(t *testing.T) {
	account := models.AccountAddress(testAlice)
	states := []models.AccountStateFull{{AccountAddress: &account}}
	conn := accountQuery(func(query string, args ...any) pgx.Rows {
		if strings.Contains(query, "dns_entries") || strings.Contains(query, "latest_account_states") {
			t.Fatalf("unexpected address book query: %s", query)
		}
		if strings.Contains(query, "FROM jetton_wallets") {
			return &accountRows{values: [][]any{{account, models.AccountAddress(testBob), new("42"), models.AccountAddress(testCarol)}}}
		}
		return &accountRows{}
	})
	book, metadata, err := enrichAccountStates(conn, states, models.RequestSettings{NoAddressBook: true})
	if err != nil || book == nil || len(book) != 0 || !metadata[account].IsIndexed {
		t.Fatalf("metadata-only enrichment: %v, %v, %v", book, metadata, err)
	}
}
