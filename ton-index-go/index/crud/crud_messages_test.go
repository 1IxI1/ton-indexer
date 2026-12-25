package crud

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func TestMessageHashPages(t *testing.T) {
	fc := &fedConns{
		federated: true, split: hotColdSplit{Lt: 100, Utime: 50},
		hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn),
	}
	// A was created first but received last, so only A remains in hot.
	// A's hash sorts last in PostgreSQL and first as Base64.
	a := models.Message{
		MsgHash: models.MustParseHashType(strings.Repeat("ff", 32)), TxLt: 90, CreatedAt: new(uint32(45)),
		TraceId: new(models.HashType("trace-a")), InMsgTxHash: new(models.HashType("tx-103")),
	}
	b := models.Message{
		MsgHash: models.MustParseHashType(strings.Repeat("00", 32)), TxLt: 95, CreatedAt: new(uint32(45)),
		TraceId: new(models.HashType("trace-b")), InMsgTxHash: new(models.HashType("tx-99")),
	}
	for _, tt := range []struct {
		sort   string
		byTime bool
		cold   []models.Message
	}{
		{"asc", false, []models.Message{a, b}},
		{"desc", false, []models.Message{b, a}},
		{"asc", true, []models.Message{b, a}},
		{"desc", true, []models.Message{a, b}},
	} {
		req := models.MessageRequest{MessageHash: []models.HashType{a.MsgHash, b.MsgHash}, Direction: new("in")}
		if tt.byTime {
			req.StartUtime = new(models.UtimeType(45))
		}
		parts := messagesQueryParts(req, tt.sort)
		for offset := 0; offset <= len(tt.cold); offset++ {
			fetch := func(conn *pgxpool.Conn, skip, count int) ([]models.Message, error) {
				if skip != 0 || count != offset+1 {
					t.Fatalf("unexpected prefix: offset=%d limit=%d", skip, count)
				}
				if conn == fc.hotConn {
					return []models.Message{a}, nil
				}
				return tt.cold[:min(count, len(tt.cold))], nil
			}
			got, err := queryMessagesRouted(fc, req, parts, tt.sort, offset, 1, fetch)
			want := slicePage(tt.cold, offset, 1)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("sort=%s byTime=%v offset=%d: got %v, %v; want %v", tt.sort, tt.byTime, offset, got, err, want)
			}
		}
	}
}

func TestMessageMergeKeepsTracesSeparate(t *testing.T) {
	low := models.MustParseHashType(strings.Repeat("00", 32))
	high := models.MustParseHashType(strings.Repeat("ff", 32))
	send := models.Message{MsgHash: "same", TxLt: 42, TraceId: &high, OutMsgTxHash: &high}
	receive := models.Message{MsgHash: "same", TxLt: 42, TraceId: &high, InMsgTxHash: &low}
	other := models.Message{MsgHash: "same", TxLt: 42, TraceId: &low, InMsgTxHash: &high}
	got, err := mergeMessagePage([]models.Message{send}, []models.Message{other, receive}, routeWindow{}, 0, 2)
	both := send
	both.InMsgTxHash = receive.InMsgTxHash
	if err != nil || !reflect.DeepEqual(got, []models.Message{other, both}) {
		t.Fatalf("merged traces: %v, %v", got, err)
	}
}

func TestMessageHashReadFailure(t *testing.T) {
	fc := &fedConns{federated: true, hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn)}
	req := models.MessageRequest{MessageHash: []models.HashType{"a", "b"}}
	parts := messagesQueryParts(req, "asc")
	rows := []models.Message{{MsgHash: "a", TxLt: 1}, {MsgHash: "b", TxLt: 2}}
	unavailable := errors.New("unavailable")
	for _, failed := range []*pgxpool.Conn{fc.hotConn, fc.coldConn} {
		fetch := func(conn *pgxpool.Conn, offset, limit int) ([]models.Message, error) {
			if conn == failed {
				return nil, unavailable
			}
			return slicePage(rows, offset, limit), nil
		}
		got, err := queryMessagesRouted(fc, req, parts, "asc", 1, 1, fetch)
		if failed == fc.hotConn {
			if err != nil || !reflect.DeepEqual(got, rows[1:]) {
				t.Fatalf("archive fallback: %v, %v", got, err)
			}
		} else if !errors.Is(err, unavailable) {
			t.Fatalf("expected archive error, got %v", err)
		}
	}
}

func TestMessageHashMixedBounds(t *testing.T) {
	fc := &fedConns{
		federated: true, split: hotColdSplit{Lt: 100, Utime: 50}, utimeMargin: 5,
		hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn),
	}
	req := models.MessageRequest{MessageHash: []models.HashType{"msg"}}
	req.StartLt, req.StartUtime = new(uint64(100)), new(models.UtimeType(40))
	parts := messagesQueryParts(req, "asc")
	if !slices.Contains(parts.filterList, "M.created_at >= 40") ||
		!slices.Contains(parts.filterList, messageOrderLtExpr+" >= 100") || !parts.orderByNow {
		t.Fatalf("mixed bounds: %+v", parts)
	}
	for _, failHot := range []bool{false, true} {
		want := []*pgxpool.Conn{fc.hotConn}
		if failHot {
			want = append(want, fc.coldConn)
		}
		var calls []*pgxpool.Conn
		fetch := func(conn *pgxpool.Conn, offset, limit int) ([]models.Message, error) {
			calls = append(calls, conn)
			if failHot && conn == fc.hotConn {
				return nil, errors.New("hot unavailable")
			}
			return []models.Message{}, nil
		}
		_, err := queryMessagesRouted(fc, req, parts, "asc", 0, 1, fetch)
		if err != nil || !slices.Equal(calls, want) {
			t.Fatalf("failHot=%v: got %v, %v; want %v", failHot, calls, err, want)
		}
	}
}

func TestExternalInBoundsSkipStorageAfterValidation(t *testing.T) {
	db := new(DbClient) // No pools: even a split lookup would be unexpected.
	settings := models.RequestSettings{DefaultLimit: 10, MaxLimit: 1000}
	for _, req := range []models.MessageRequest{
		{LtParams: models.LtParams{StartLt: new(uint64(0))}},
		{LtParams: models.LtParams{EndLt: new(uint64(100))}},
		{UtimeParams: models.UtimeParams{StartUtime: new(models.UtimeType(0))}},
		{UtimeParams: models.UtimeParams{EndUtime: new(models.UtimeType(50))}},
	} {
		req.OnlyExternals = new(true)
		msgs, book, metadata, err := db.QueryMessages(req, settings)
		if err != nil || msgs == nil || book == nil || metadata == nil || len(msgs)+len(book)+len(metadata) != 0 {
			t.Fatalf("expected an empty page for %+v, got %v, %v, %v, %v", req, msgs, book, metadata, err)
		}
	}
	req := models.MessageRequest{OnlyExternals: new(true)}
	req.StartLt = new(uint64(0))
	for _, limits := range []models.LimitParams{{Limit: new(int32(1001))}, {Sort: new(models.SortType("bad"))}} {
		req.LimitParams = limits
		_, _, _, err := db.QueryMessages(req, settings)
		if e, ok := err.(models.IndexError); !ok || e.Code != 422 {
			t.Fatalf("expected validation error, got %v", err)
		}
	}
}
