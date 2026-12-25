package crud

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

type enrichmentQueryLog struct {
	params [][]string
}

func (q *enrichmentQueryLog) Query(_ context.Context, query string, args ...any) (pgx.Rows, error) {
	q.params = append(q.params, slices.Clone(args[0].([]string)))
	rows := &enrichmentRows{}
	if strings.Contains(query, "FROM jetton_wallets") {
		rows.wallets = []models.AccountAddress{testAlice, testBob}
	}
	return rows, nil
}

type enrichmentRows struct {
	pgx.Rows
	wallets []models.AccountAddress
}

func (r *enrichmentRows) Close()     {}
func (r *enrichmentRows) Err() error { return nil }
func (r *enrichmentRows) Next() bool { return len(r.wallets) > 0 }
func (r *enrichmentRows) Scan(dest ...any) error {
	*dest[0].(*models.AccountAddress) = r.wallets[0]
	*dest[1].(*models.AccountAddress) = testItemA
	*dest[3].(*models.AccountAddress) = testCarol
	r.wallets = r.wallets[1:]
	return nil
}

func TestEnrichmentQueryAddresses(t *testing.T) {
	settings := models.RequestSettings{Timeout: time.Second}
	alias := models.MustParseAccountAddress(strings.ToLower(testAlice))
	for _, explicit := range []bool{false, true} {
		addresses := []models.AccountAddress{testAlice, alias, testBob}
		requested := []string{testAlice, testBob}
		if explicit {
			addresses = append(addresses, testCarol)
			requested = append(requested, testCarol)
		}
		var q enrichmentQueryLog
		metadata, err := QueryMetadataImpl(addresses, &q, settings)
		if err != nil {
			t.Fatal(err)
		}
		// The wallets reference a master absent from the token tables.
		if len(metadata) != 2 || !metadata[testAlice].IsIndexed || !metadata[testBob].IsIndexed {
			t.Fatalf("unexpected metadata: %+v", metadata)
		}
		if _, err := QueryAddressBookImpl(addresses, &q, settings); err != nil {
			t.Fatal(err)
		}
		want := [][]string{requested, {testAlice, testBob, testCarol}, requested}
		if !reflect.DeepEqual(q.params, want) {
			t.Fatalf("query parameters = %v, want %v", q.params, want)
		}
	}
}

func TestEmptyEnrichmentQueries(t *testing.T) {
	var q enrichmentQueryLog
	book, err := QueryAddressBookImpl(nil, &q, models.RequestSettings{})
	if err != nil || book == nil || len(book) != 0 {
		t.Fatalf("empty address book: %v, %v", book, err)
	}
	metadata, err := QueryMetadataImpl(nil, &q, models.RequestSettings{})
	if err != nil || metadata == nil || len(metadata) != 0 || len(q.params) != 0 {
		t.Fatalf("empty metadata: %v, %v; queries: %v", metadata, err, q.params)
	}
}

func TestMetadataIndexingAcrossTypes(t *testing.T) {
	metadata := models.Metadata{}
	valid, invalid := true, false
	appendTokenInfo(metadata, models.TokenInfo{Address: testAlice, Type: strPtr("nft_items"), Valid: &invalid})
	if !metadata[testAlice].IsIndexed {
		t.Fatal("a completed negative result should be indexed")
	}
	appendTokenInfo(metadata, models.TokenInfo{Address: testAlice, Type: strPtr("nft_collections")})
	appendTokenInfo(metadata, models.TokenInfo{Address: testAlice, Type: strPtr("jetton_masters"), Valid: &valid})
	got := metadata[testAlice]
	if got.IsIndexed || len(got.TokenInfo) != 3 || got.TokenInfo[1].Indexed || !got.TokenInfo[2].Indexed {
		t.Fatalf("pending type lost: %+v", got)
	}
}
