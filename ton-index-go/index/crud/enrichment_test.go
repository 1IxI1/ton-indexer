package crud

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func TestNewEnrichmentReaderWithoutBackend(t *testing.T) {
	reader, err := NewEnrichmentReader(DatabaseConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reader != nil {
		t.Fatalf("expected no reader, got %T", reader)
	}
}

func TestEnrichmentReplicaRequiresPrimary(t *testing.T) {
	if _, err := NewEnrichmentReader(DatabaseConfig{StateReplica: "replica"}); err == nil {
		t.Fatal("expected error for replica without primary")
	}
}

func TestQueryEnrichmentSkipsEmptySnapshot(t *testing.T) {
	var db *DbClient // Any attempt to open a state snapshot would fail.
	addresses := []models.AccountAddress{testAlice}
	none := []models.AccountAddress{"", "addr_none", "null"}
	for _, tc := range []struct {
		book, metadata []models.AccountAddress
		settings       models.RequestSettings
	}{
		{addresses, addresses, models.RequestSettings{NoAddressBook: true, NoMetadata: true}},
		{addresses, none, models.RequestSettings{NoAddressBook: true}},
		{none, addresses, models.RequestSettings{NoMetadata: true}},
		{none, none, models.RequestSettings{}},
		{nil, []models.AccountAddress{"addr_none"}, models.RequestSettings{}},
	} {
		book, metadata, err := db.QueryEnrichment(tc.book, tc.metadata, tc.settings)
		if err != nil || book == nil || metadata == nil || len(book) != 0 || len(metadata) != 0 {
			t.Fatalf("expected empty maps without state access, got %v, %v, %v", book, metadata, err)
		}
	}
}

func TestSingleAddressCanAppendMasterWithoutOverwritingInput(t *testing.T) {
	input := []models.AccountAddress{testAlice, testBob}
	addresses := append(uniqueAccountAddresses(input[:1]), testCarol)
	if len(addresses) != 2 || addresses[0] != testAlice || input[1] != testBob {
		t.Fatalf("addresses = %v, input = %v", addresses, input)
	}
}

type enrichmentQueryCounter struct {
	calls       int
	metadataErr error
}

func (q *enrichmentQueryCounter) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	q.calls++
	if q.metadataErr != nil && strings.Contains(sql, "address_metadata") {
		return &enrichmentRows{hasRow: true, err: q.metadataErr}, nil
	}
	return &enrichmentRows{}, nil
}

type enrichmentRows struct {
	pgx.Rows
	hasRow bool
	err    error
}

func (r *enrichmentRows) Close()     {}
func (r *enrichmentRows) Err() error { return r.err }

func (r *enrichmentRows) Next() bool {
	next := r.hasRow
	r.hasRow = false
	return next
}

func (r *enrichmentRows) Scan(dest ...any) error {
	// A missing metadata record would normally queue a fetch for this NFT.
	*dest[0].(*models.AccountAddress) = testItemA
	*dest[2].(**string) = new("nft_items")
	return nil
}

func TestEnrichStateQueryCount(t *testing.T) {
	for _, tc := range []struct {
		name               string
		noBook, noMetadata bool
		queries            int
	}{
		{"both", false, false, 3},
		{"book only", false, true, 1},
		{"metadata only", true, false, 2},
		{"neither", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &enrichmentQueryCounter{}
			settings := models.RequestSettings{Timeout: time.Second, NoAddressBook: tc.noBook, NoMetadata: tc.noMetadata}
			book, metadata, err := enrichState(q, []models.AccountAddress{testAlice}, settings)
			if err != nil || book == nil || metadata == nil || q.calls != tc.queries {
				t.Fatalf("queries = %d, want %d; book = %v, metadata = %v, err = %v", q.calls, tc.queries, book, metadata, err)
			}
		})
	}
}

func TestEnrichStateRejectsTruncatedMetadata(t *testing.T) {
	q := &enrichmentQueryCounter{metadataErr: context.DeadlineExceeded}
	settings := models.RequestSettings{Timeout: time.Second}
	book, metadata, err := enrichState(q, []models.AccountAddress{testItemA}, settings)
	if !errors.Is(err, context.DeadlineExceeded) || metadata != nil || book == nil {
		t.Fatalf("expected only the completed address book and a timeout, got %v, %v, %v", book, metadata, err)
	}
}
