package crud

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
)

func actionTestRow(n int) actionRow {
	var raw [32]byte
	binary.BigEndian.PutUint16(raw[:], uint16(n))
	id := models.HashType(base64.StdEncoding.EncodeToString(raw[:]))
	return actionRow{RawAction: &models.RawAction{
		TraceId: &id, ActionId: id, TraceEndLt: int64(n), EndLt: int64(n),
		TraceEndUtime: 100, EndUtime: 90, TraceMcSeqnoEnd: 10,
	}}
}

type actionTestSources map[*pgxpool.Conn][]actionRow

func (s actionTestSources) fetch(conn *pgxpool.Conn, offset, limit int) ([]actionRow, bool, error) {
	return slicePage(s[conn], offset, limit), len(s[conn]) > offset+limit, nil
}

func TestActionsLastPage(t *testing.T) {
	for _, count := range []int{49, 50, 51, 100} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			fc := &fedConns{coldConn: new(pgxpool.Conn)}
			page := tracePageRequest{limit: 50, window: routeWindow{sortDesc: true}}
			source := actionTestSources{}
			for i := count; i > 0; i-- {
				source[fc.coldConn] = append(source[fc.coldConn], actionTestRow(i))
			}
			for remaining := count; remaining > 0; {
				rows, more, err := readActionsPage(fc, page, models.RequestSettings{}, source.fetch)
				if err != nil || len(rows) != min(remaining, page.limit) {
					t.Fatalf("remaining %d: read %d rows: %v", remaining, len(rows), err)
				}
				remaining -= len(rows)
				token, err := (actionsQueryParts{}).nextCursor(fc, page, models.RequestSettings{}, rows, more)
				if err != nil || (token != nil) != (remaining > 0) {
					t.Fatalf("remaining %d: cursor=%v err=%v", remaining, token, err)
				}
				if token != nil {
					cur, err := decodeActionsCursor(*token)
					if err != nil || !cur.Desc || cur.TraceEnd != int64(remaining+1) {
						t.Fatalf("cursor does not point to the last returned row: %+v %v", cur, err)
					}
					source[fc.coldConn] = source[fc.coldConn][len(rows):]
				}
			}
		})
	}
}

func TestActionsCursorOverUnreadableRows(t *testing.T) {
	fc := &fedConns{coldConn: new(pgxpool.Conn)}
	page := tracePageRequest{limit: 10, window: routeWindow{sortDesc: true}}
	source := actionTestSources{}
	for i := 11; i > 0; i-- {
		source[fc.coldConn] = append(source[fc.coldConn], actionTestRow(i))
	}
	for _, all := range []bool{false, true} {
		for i := range page.limit {
			source[fc.coldConn][i].unreadable = all || i == page.limit-1
		}
		rows, more, err := readActionsPage(fc, page, models.RequestSettings{}, source.fetch)
		if err != nil {
			t.Fatal(err)
		}
		parts := actionsQueryPartsV2(models.ActionRequest{}, "desc")
		token, err := parts.nextCursor(fc, page, models.RequestSettings{}, rows, more)
		if err != nil || token == nil {
			t.Fatalf("missing continuation over unreadable payloads: %v", err)
		}
		cur, err := decodeActionsCursor(*token)
		if err != nil || cur.TraceEnd != 2 {
			t.Fatalf("cursor=%+v err=%v", cur, err)
		}
		parts.applyCursor(cur)
		query := buildActionsOffsetQueryV2(parts, 0, page.limit)
		if !strings.Contains(query, "(A.trace_end_lt, A.trace_id, A.end_lt, A.action_id) < (2,") {
			t.Fatalf("eleventh row is not reachable: %s", query)
		}
	}
}

func TestActionsMixedCursorOrder(t *testing.T) {
	fc := &fedConns{federated: true, hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn), split: hotColdSplit{Utime: 95}}
	// All trace ends tie. The high byte sorts before "A" in base64 and after it in pgton.
	a, b, c, d := actionTestRow(0), actionTestRow(65535), actionTestRow(1), actionTestRow(65535)
	b.TraceId, c.TraceId = a.TraceId, a.TraceId
	c.EndUtime++
	d.EndUtime--
	for _, desc := range []bool{false, true} {
		want := []actionRow{a, b, c, d}
		if desc {
			slices.Reverse(want)
		}
		start := uint64(80)
		page := tracePageRequest{byID: true, limit: 1, window: routeWindow{sortDesc: desc, orderByNow: true, startUtime: &start}}
		for i, expected := range want {
			source := actionTestSources{fc.coldConn: want[i:]}
			if slices.Contains(want[i:], a) {
				source[fc.hotConn] = []actionRow{a}
			}
			rows, more, err := readActionsPage(fc, page, models.RequestSettings{}, source.fetch)
			if err != nil || len(rows) != 1 || *rows[0].value != expected || (rows[0].conn == fc.hotConn) != (expected == a) {
				t.Fatalf("desc=%t row=%d: wrong action or source: %+v %v", desc, i, rows, err)
			}
			token, err := (actionsQueryParts{}).nextCursor(fc, page, models.RequestSettings{}, rows, more)
			if err != nil || token == nil {
				t.Fatalf("missing single-step cursor: %v", err)
			}
			cur, err := decodeActionsCursor(*token)
			if err != nil || cur.Desc != desc || !cur.Utime || cur.TraceEnd != 100 || cur.End != expected.EndUtime ||
				base64.StdEncoding.EncodeToString(cur.TraceId[:]) != string(*expected.TraceId) ||
				base64.StdEncoding.EncodeToString(cur.ActionId[:]) != string(expected.ActionId) {
				t.Fatalf("desc=%t row=%d cursor=%+v err=%v", desc, i, cur, err)
			}
			cur.narrowWindow(&page.window)
		}
	}
}

func TestActionsLookaheadAtMergeLimit(t *testing.T) {
	fc := &fedConns{federated: true, hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn)}
	page := tracePageRequest{limit: 50, offset: idMergeMaxRows - 50, byID: true, window: routeWindow{sortDesc: true}}
	source := actionTestSources{}
	for i := idMergeMaxRows; i > 0; i-- {
		source[fc.coldConn] = append(source[fc.coldConn], actionTestRow(i))
	}
	for _, extra := range []int{0, 1} {
		// With the duplicate removed the union is either exactly full or one key longer.
		source[fc.hotConn] = []actionRow{actionTestRow(idMergeMaxRows + extra)}
		rows, more, err := readActionsPage(fc, page, models.RequestSettings{}, func(conn *pgxpool.Conn, offset, limit int) ([]actionRow, bool, error) {
			if offset != 0 || limit != idMergeMaxRows {
				t.Fatalf("merge budget changed: offset=%d limit=%d", offset, limit)
			}
			return source.fetch(conn, offset, limit)
		})
		if err != nil || len(rows) != page.limit || more != (extra == 1) || rows[page.limit-1].value.TraceEndLt != int64(1+extra) {
			t.Fatalf("extra=%d rows=%d more=%t err=%v", extra, len(rows), more, err)
		}
	}
}

func TestActionsLookaheadPreservesHotVerification(t *testing.T) {
	fc := &fedConns{federated: true, hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn), split: hotColdSplit{Lt: 3}}
	page := tracePageRequest{limit: 2, window: routeWindow{sortDesc: true}}
	source := actionTestSources{
		fc.hotConn:  {actionTestRow(4), actionTestRow(3)},
		fc.coldConn: {actionTestRow(2), actionTestRow(1)},
	}
	rows, more, err := readActionsPage(fc, page, models.RequestSettings{}, source.fetch)
	if err != nil || more || len(rows) != 2 || rows[0].conn != fc.hotConn {
		t.Fatalf("full hot page replaced by a lagging archive: rows=%v more=%v err=%v", rows, more, err)
	}
	// A rejected hot page must not leave its lookahead flag on the archive result.
	source[fc.hotConn] = []actionRow{actionTestRow(3), actionTestRow(2), actionTestRow(1)}
	rows, more, err = readActionsPage(fc, page, models.RequestSettings{}, source.fetch)
	if err != nil || more || len(rows) != 2 || rows[0].conn != fc.coldConn {
		t.Fatalf("archive rerun: rows=%v more=%v err=%v", rows, more, err)
	}
}

func TestActionsAscendingCheckpoint(t *testing.T) {
	page := tracePageRequest{limit: 50}
	if !keepActionCheckpoint(page) {
		t.Fatal("an open ascending feed needs its checkpoint")
	}
	end := uint64(100)
	page.window.endLt = &end
	if keepActionCheckpoint(page) {
		t.Fatal("a bounded page needs lookahead")
	}
}

func TestActionCurrencyFilters(t *testing.T) {
	account := models.AccountAddress("0:" + strings.Repeat("A", 64))
	for _, stored := range []string{"ton_transfer", "call_contract"} {
		for _, currencies := range []map[string]string{nil, {}, {"9": "10"}} {
			action, err := parse.ParseRawAction(&models.RawAction{Type: stored, ExtraCurrencies: currencies})
			if err != nil {
				t.Fatal(err)
			}
			want := stored
			if len(currencies) != 0 {
				want = "extra_currency_transfer"
			}
			if action.Type != want {
				t.Fatalf("stored %s with %v: got %s", stored, currencies, action.Type)
			}
		}
		for _, addr := range []*models.AccountAddress{nil, &account} {
			req := models.ActionRequest{AccountAddress: addr, SupportedActionTypes: []string{stored},
				IncludeActionTypes: []string{"extra_currency_transfer"}, ExcludeActionTypes: []string{stored}}
			alias := "A."
			if addr != nil {
				alias = "AA."
			}
			for _, reversed := range []bool{false, true} {
				op, exclude := " OR ", " AND NOT "
				if reversed {
					req.IncludeActionTypes, req.ExcludeActionTypes = req.ExcludeActionTypes, req.IncludeActionTypes
					op, exclude = exclude, op
				}
				parts := actionsQueryPartsV2(req, "desc")
				query := buildActionsOffsetQueryV2(parts, 0, 1)
				for _, clause := range []string{alias + "type = ANY($2)" + op, "NOT ((" + alias + "type = ANY($3)" + exclude,
					"NOT (A.ancestor_type && $1::varchar[])"} {
					if !strings.Contains(query, clause) {
						t.Fatalf("missing %q in %s", clause, query)
					}
				}
				if strings.Count(query, alias+"type IN ('ton_transfer', 'call_contract')") != 2 ||
					strings.Count(query, "COALESCE(A.value_extra_currencies, '{}'::jsonb) <> '{}'::jsonb") != 2 {
					t.Fatalf("both filters must check the currency map before LIMIT: %s", query)
				}
			}
			parts := actionsQueryPartsV2(models.ActionRequest{AccountAddress: addr, SupportedActionTypes: []string{stored}}, "desc")
			if !slices.Contains(parts.filterList, alias+"type = ANY($1)") {
				t.Fatal("version support must match the stored type")
			}
		}
	}
}
