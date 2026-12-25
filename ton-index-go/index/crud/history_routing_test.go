package crud

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func routingConns() *fedConns {
	return &fedConns{
		federated: true, hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn),
		split: hotColdSplit{Lt: 2, Seqno: 2, Utime: 100}, utimeMargin: 5,
	}
}

func routingHash(b byte) models.HashType {
	raw := [32]byte{b}
	return models.HashType(base64.StdEncoding.EncodeToString(raw[:]))
}

// Each fixture is in ascending SQL order. Truncate each source independently,
// just as PostgreSQL would, and check every page including the empty tail.
func checkTransactionPages(t *testing.T, req models.TransactionsRequest, hot, cold, want []models.Transaction, limit int) {
	t.Helper()
	fc := routingConns()
	for _, order := range []string{"asc", "desc"} {
		if order == "desc" {
			hot, cold, want = slices.Clone(hot), slices.Clone(cold), slices.Clone(want)
			slices.Reverse(hot)
			slices.Reverse(cold)
			slices.Reverse(want)
		}
		parts := transactionsQueryParts(req, order)
		for offset := 0; offset < len(want)+limit; offset += limit {
			prefix := offset + limit
			if len(req.Hash) != 0 {
				prefix = min(prefix, len(req.Hash))
			}
			var calls []*pgxpool.Conn
			fetch := func(query string, conn *pgxpool.Conn) ([]models.Transaction, error) {
				calls = append(calls, conn)
				if !strings.HasSuffix(query, fmt.Sprintf(" limit %d offset 0", prefix)) {
					t.Fatalf("unexpected prefix query: %s", query)
				}
				rows := hot
				if conn == fc.coldConn {
					rows = cold
				}
				return rows[:min(len(rows), prefix)], nil
			}
			got, sources, err := queryTransactionsRouted(fc, req, parts, order, offset, limit, fetch)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, []*pgxpool.Conn{fc.hotConn, fc.coldConn}) {
				t.Fatalf("%s offset %d: expected hot and cold once each", order, offset)
			}
			page := want[min(offset, len(want)):min(offset+limit, len(want))]
			if len(got) != len(page) {
				t.Fatalf("%s offset %d: got %d rows, want %d", order, offset, len(got), len(page))
			}
			for i := range got {
				if got[i].Hash != page[i].Hash {
					t.Fatalf("%s offset %d row %d: got %s, want %s", order, offset, i, got[i].Hash, page[i].Hash)
				}
				fromHot := slices.ContainsFunc(hot, func(tx models.Transaction) bool { return tx.Hash == got[i].Hash })
				if slices.Contains(sources[fc.hotConn], i) != fromHot || slices.Contains(sources[fc.coldConn], i) == fromHot {
					t.Fatalf("%s offset %d row %d: wrong message source", order, offset, i)
				}
			}
		}
	}
}

func TestAccountHistoryPrefixes(t *testing.T) {
	req := models.TransactionsRequest{Account: []models.AccountAddress{testAlice}}
	var txs []models.Transaction
	for i := 1; i <= 4; i++ {
		txs = append(txs, models.Transaction{Account: testAlice, Lt: int64(i), Hash: routingHash(byte(i))})
	}
	checkTransactionPages(t, req, txs[1:], txs[:3], txs, 2)
	checkTransactionPages(t, req, txs[3:], nil, txs[3:], 10)
	checkTransactionPages(t, req, txs[1:3], txs, txs, 2)
}

func TestTransactionTimeAndAccountTies(t *testing.T) {
	req := models.TransactionsRequest{
		Account:     []models.AccountAddress{testAlice, testBob},
		UtimeParams: models.UtimeParams{StartUtime: new(models.UtimeType(100))},
	}
	a := models.Transaction{Account: testBob, Now: 101, Lt: 4, Hash: routingHash(1)}
	b := models.Transaction{Account: testAlice, Now: 102, Lt: 3, Hash: routingHash(2)}
	c := models.Transaction{Account: testBob, Now: 102, Lt: 3, Hash: routingHash(3)}
	d := models.Transaction{Account: testAlice, Now: 102, Lt: 5, Hash: routingHash(4)}
	checkTransactionPages(t, req, []models.Transaction{b, d}, []models.Transaction{a, b, c}, []models.Transaction{a, b, c, d}, 2)
}

func TestTransactionHashPrefixes(t *testing.T) {
	// A, z, 0 in native tonhash order. Base64 string comparison puts 0 first.
	a := models.Transaction{Hash: routingHash(0), Lt: 3}
	b := models.Transaction{Hash: routingHash(204), Lt: 2}
	c := models.Transaction{Hash: routingHash(208), Lt: 1}
	req := models.TransactionsRequest{Hash: []models.HashType{c.Hash, b.Hash, a.Hash}}
	all := []models.Transaction{a, b, c}
	checkTransactionPages(t, req, []models.Transaction{a, c}, []models.Transaction{b, c}, all, 1)
	checkTransactionPages(t, req, []models.Transaction{c}, all, all, 2)
}

func TestTransactionHashLookupNeedsDistinctKeys(t *testing.T) {
	fc := routingConns()
	a, b := models.Transaction{Hash: routingHash(0)}, models.Transaction{Hash: routingHash(204)}
	req := models.TransactionsRequest{Hash: []models.HashType{a.Hash, b.Hash}}
	for _, duplicate := range []bool{false, true} {
		calls := 0
		fetch := func(_ string, conn *pgxpool.Conn) ([]models.Transaction, error) {
			calls++
			if duplicate && conn == fc.hotConn {
				return []models.Transaction{a, a}, nil
			}
			return []models.Transaction{a, b}, nil
		}
		got, _, err := queryTransactionsRouted(fc, req, transactionsQueryParts(req, "asc"), "asc", 0, 2, fetch)
		if err != nil || len(got) != 2 || got[0].Hash != a.Hash || got[1].Hash != b.Hash {
			t.Fatalf("duplicate %t: got %v, %v", duplicate, got, err)
		}
		if (duplicate && calls != 2) || (!duplicate && calls != 1) {
			t.Fatalf("duplicate %t: unexpected read count %d", duplicate, calls)
		}
	}
}

func TestTransactionExactLtRoute(t *testing.T) {
	fc := routingConns()
	for _, lt := range []uint64{1, 2, 3} {
		req := models.TransactionsRequest{
			Account: []models.AccountAddress{testAlice}, Lt: &lt,
			LtParams: models.LtParams{StartLt: new(uint64(0)), EndLt: new(uint64(4))},
		}
		want := fc.hotConn
		if lt < fc.split.Lt {
			want = fc.coldConn
		}
		for _, order := range []string{"asc", "desc"} {
			calls := 0
			fetch := func(query string, conn *pgxpool.Conn) ([]models.Transaction, error) {
				calls++
				if conn != want || !strings.Contains(query, fmt.Sprintf("T.lt = %d", lt)) ||
					!strings.Contains(query, "T.lt >= 0") || !strings.Contains(query, "T.lt <= 4") ||
					!strings.Contains(query, "T.account = '"+testAlice+"'") {
					t.Fatalf("lt %d: unexpected route or filters: %s", lt, query)
				}
				return []models.Transaction{{Lt: int64(lt)}}, nil
			}
			got, sources, err := queryTransactionsRouted(fc, req, transactionsQueryParts(req, order), order, 0, 10, fetch)
			if _, ok := sources[want]; err != nil || len(got) != 1 || !ok || calls != 1 {
				t.Fatalf("lt %d: got %d rows, %d calls, source match %t, err %v", lt, len(got), calls, ok, err)
			}
		}
	}
}

func TestTransactionPrefixFallback(t *testing.T) {
	fc := routingConns()
	req := models.TransactionsRequest{Account: []models.AccountAddress{testAlice}}
	parts := transactionsQueryParts(req, "desc")
	failed := errors.New("read failed")
	for _, unavailable := range []*pgxpool.Conn{fc.hotConn, fc.coldConn} {
		fetch := func(_ string, conn *pgxpool.Conn) ([]models.Transaction, error) {
			if conn == unavailable {
				return nil, failed
			}
			return []models.Transaction{{Lt: 2}, {Lt: 1}}, nil
		}
		page, sources, err := queryTransactionsRouted(fc, req, parts, "desc", 1, 1, fetch)
		if unavailable == fc.coldConn {
			if !errors.Is(err, failed) {
				t.Fatalf("cold error lost: %v", err)
			}
		} else if err != nil || len(page) != 1 || page[0].Lt != 1 || !slices.Equal(sources[fc.coldConn], []int{0}) {
			t.Fatalf("wrong archive fallback: %v, %v", page, err)
		}
	}
}

func TestTransactionSingleSourcePagination(t *testing.T) {
	fc := routingConns()
	standalone := &fedConns{coldConn: fc.coldConn}
	req := models.TransactionsRequest{Account: []models.AccountAddress{testAlice}}
	timed := req
	timed.Lt = new(uint64(1))
	timed.StartUtime = new(models.UtimeType(105))
	for _, tc := range []struct {
		name   string
		conns  *fedConns
		req    models.TransactionsRequest
		offset int
		want   *pgxpool.Conn
	}{
		{"standalone", standalone, req, 7, fc.coldConn},
		{"deep offset", fc, req, idMergeMaxRows, fc.hotConn},
		{"time axis", fc, timed, 7, fc.hotConn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			fetch := func(query string, conn *pgxpool.Conn) ([]models.Transaction, error) {
				calls++
				if conn != tc.want || !strings.HasSuffix(query, fmt.Sprintf(" limit 1 offset %d", tc.offset)) {
					t.Fatalf("unexpected source or pagination: %s", query)
				}
				return []models.Transaction{{Lt: 3}}, nil
			}
			_, _, err := queryTransactionsRouted(tc.conns, tc.req, transactionsQueryParts(tc.req, "desc"), "desc", tc.offset, 1, fetch)
			if err != nil || calls != 1 {
				t.Fatalf("got %d calls, err %v", calls, err)
			}
		})
	}
}

func TestActionPrefixWithArchiveAhead(t *testing.T) {
	// A full, distinct hot prefix at the split does not prove that the
	// archive cannot contribute a newer trace to the same ID filter.
	fc := routingConns()
	action := func(height, id byte) actionRow {
		trace := routingHash(height)
		return actionRow{RawAction: &models.RawAction{
			TraceId: &trace, ActionId: routingHash(id), TraceMcSeqnoEnd: int32(height),
			TraceEndLt: int64(height), EndLt: int64(height),
		}}
	}
	var hot []actionRow
	for i := 1; i <= 20; i++ {
		hot = append(hot, action(2, byte(i)))
	}
	cold := append([]actionRow{action(1, 1)}, hot...)
	cold = append(cold, action(3, 1))
	for _, desc := range []bool{false, true} {
		if desc {
			slices.Reverse(hot)
			slices.Reverse(cold)
		}
		p := tracePageRequest{byID: true, offset: 10, limit: 10, window: routeWindow{sortDesc: desc}}
		calls := 0
		fetch := func(conn *pgxpool.Conn, offset, limit int) ([]actionRow, error) {
			calls++
			if offset != 0 || limit != 20 {
				t.Fatalf("unexpected action prefix: offset %d limit %d", offset, limit)
			}
			if conn == fc.hotConn {
				return hot, nil
			}
			return cold[:limit], nil
		}
		rows, err := readTracePage(fc, p, models.RequestSettings{}, fetch, actionMergeKey, actionOrderKey(false))
		if err != nil || len(rows) != 10 || calls != 2 {
			t.Fatalf("desc %t: got %d rows from %d calls: %v", desc, len(rows), calls, err)
		}
		for i, row := range rows {
			if row.value.ActionId != cold[10+i].ActionId || row.conn != fc.hotConn {
				t.Fatalf("desc %t: wrong action or source at %d", desc, i)
			}
		}
		cur, err := actionsCursorAfter(rows[9].value.RawAction, false, desc)
		want, wantErr := actionsCursorAfter(cold[19].RawAction, false, desc)
		if err != nil || wantErr != nil || cur != want {
			t.Fatalf("desc %t: cursor %v, want %v (%v, %v)", desc, cur, want, err, wantErr)
		}
	}
}
