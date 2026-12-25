package crud

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

type blockTestRows struct {
	pgx.Rows
	seqnos  []int32
	read    int
	err     error
	closed  bool
	queries int
}

func (r *blockTestRows) Query(context.Context, string, ...any) (pgx.Rows, error) {
	r.queries++
	return r, nil
}

func (r *blockTestRows) Close()              { r.closed = true }
func (r *blockTestRows) Err() error          { return r.err }
func (r *blockTestRows) RawValues() [][]byte { return [][]byte{{1}} }

func (r *blockTestRows) Next() bool {
	if r.read == len(r.seqnos) {
		return false
	}
	r.read++
	return true
}

func (r *blockTestRows) Scan(dest ...any) error {
	*dest[2].(*int32) = r.seqnos[r.read-1]
	return nil
}

func TestQueryBlocksIterationError(t *testing.T) {
	for _, seqnos := range [][]int32{nil, {100, 101}} {
		rows := &blockTestRows{seqnos: seqnos, err: context.DeadlineExceeded}
		blocks, err := queryBlocksImpl("query", rows, models.RequestSettings{Timeout: time.Second})
		e, ok := err.(models.IndexError)
		if !ok || e.Code != 500 || e.Message != rows.err.Error() || blocks != nil || !rows.closed || rows.read != len(seqnos) {
			t.Fatalf("after %d rows: blocks=%v err=%v read=%d closed=%v", len(seqnos), blocks, err, rows.read, rows.closed)
		}
	}
}

func TestQueryBlocksTimeoutAfterQuery(t *testing.T) {
	// Query returns rows with an already expired deadline.
	rows := &blockTestRows{seqnos: []int32{100}}
	blocks, err := queryBlocksImpl("query", rows, models.RequestSettings{Timeout: 0})
	if err == nil || blocks != nil || !rows.closed || rows.read != 0 {
		t.Fatalf("blocks=%v err=%v read=%d closed=%v", blocks, err, rows.read, rows.closed)
	}
}

func TestQueryMasterchainBounds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seqnos []int32
	}{
		{"empty", nil},
		{"missing finalized block", []int32{100}},
		{"one block", []int32{100, 100}},
		{"multiple blocks", []int32{100, 104}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := &blockTestRows{seqnos: tc.seqnos}
			info, err := queryMasterchainBounds(rows, models.RequestSettings{Timeout: time.Second})
			if rows.queries != 1 || !rows.closed {
				t.Fatalf("queries=%d closed=%v", rows.queries, rows.closed)
			}
			if len(tc.seqnos) < 2 {
				if e, ok := err.(models.IndexError); !ok || e.Code != 404 || info != nil {
					t.Fatalf("expected 404, got %v, %v", info, err)
				}
				return
			}
			if err != nil || info == nil || info.First == nil || info.Last == nil ||
				info.First.Seqno != tc.seqnos[0] || info.Last.Seqno != tc.seqnos[1] {
				t.Fatalf("unexpected endpoints: %v, %v", info, err)
			}
		})
	}
}

func TestBlocksPartitionFilter(t *testing.T) {
	master, base := int32(-1), int32(0)
	seqno, explicit := int32(100), int32(99)
	for _, tc := range []struct {
		req  models.BlocksRequest
		want string
	}{
		{models.BlocksRequest{Workchain: &master, Seqno: &seqno}, "mc_block_seqno = 100"},
		{models.BlocksRequest{Workchain: &master, Seqno: &seqno, McSeqno: &explicit}, "mc_block_seqno = 99"},
		{models.BlocksRequest{Workchain: &base, Seqno: &seqno, McSeqno: &explicit}, "mc_block_seqno = 99"},
		{models.BlocksRequest{Workchain: &base, Seqno: &seqno}, ""},
		{models.BlocksRequest{Seqno: &seqno}, ""},
		{models.BlocksRequest{Workchain: &master}, ""},
	} {
		filters := buildBlocksParts(tc.req, "").filterList
		if !slices.Contains(filters, "mc_block_seqno <= "+rowdata.FinalizedMC) {
			t.Fatalf("missing finality bound in %v", filters)
		}
		var got string
		for _, filter := range filters {
			if strings.HasPrefix(filter, "mc_block_seqno = ") {
				got = filter
			}
		}
		if got != tc.want {
			t.Fatalf("expected partition filter %q in %v", tc.want, filters)
		}
	}
}
