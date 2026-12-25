package crud

import (
	"encoding/base64"
	"fmt"
	"log"
	"strings"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/vmihailenco/msgpack/v5"
)

// actionsCursor is the ORDER BY tuple of the last row of a page; the next page starts strictly after it.
type actionsCursor struct {
	_msgpack struct{} `msgpack:",as_array"`
	Utime    bool
	Desc     bool
	TraceEnd int64
	TraceId  [32]byte
	End      int64
	ActionId [32]byte
}

func (c actionsCursor) encode() (string, error) {
	b, err := msgpack.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b), err
}

func decodeActionsCursor(s string) (actionsCursor, error) {
	var c actionsCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = msgpack.Unmarshal(b, &c)
	}
	if err != nil {
		return actionsCursor{}, models.IndexError{Code: 422, Message: "invalid cursor"}
	}
	return c, nil
}

func actionsCursorAfter(a *models.RawAction, utime, desc bool) (actionsCursor, error) {
	traceId, err := models.ParseHashBytes(string(*a.TraceId))
	if err != nil {
		return actionsCursor{}, err
	}
	actionId, err := models.ParseHashBytes(string(a.ActionId))
	if err != nil {
		return actionsCursor{}, err
	}
	c := actionsCursor{Utime: utime, Desc: desc, TraceEnd: a.TraceEndLt, TraceId: [32]byte(traceId), End: a.EndLt, ActionId: [32]byte(actionId)}
	if utime {
		c.TraceEnd, c.End = a.TraceEndUtime, a.EndUtime
	}
	return c, nil
}

// Single-step readers and open-ended ascending feeds use the last full
// page's cursor as a checkpoint, even when no further key exists yet.
func keepActionCheckpoint(page tracePageRequest) bool {
	w := page.window
	return page.limit == 1 || (!w.sortDesc && page.seqno == nil && w.endLt == nil && w.endUtime == nil)
}

func (p actionsQueryParts) archiveHasNext(fc *fedConns, settings models.RequestSettings, cur actionsCursor) (bool, error) {
	conn, err := fc.cold()
	if err != nil {
		return false, err
	}
	p.applyCursor(cur)
	query := "SELECT EXISTS (SELECT 1 FROM " + p.fromQuery + " WHERE " + strings.Join(p.filterList, " AND ") + ")"
	ctx, cancel := requestContext(settings)
	defer cancel()
	var exists bool
	err = conn.QueryRow(ctx, query, p.args...).Scan(&exists)
	return exists, err
}

func (p actionsQueryParts) nextCursor(fc *fedConns, page tracePageRequest, settings models.RequestSettings,
	rows []tracePageRow[actionRow], more bool) (*string, error) {
	if len(rows) == 0 || len(rows) < page.limit {
		return nil, nil
	}
	// Advance over every SQL row, including a page with no decodable payloads.
	last := rows[len(rows)-1]
	w := page.window
	cur, err := actionsCursorAfter(last.value.RawAction, w.orderByNow, w.sortDesc)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	if !more && !keepActionCheckpoint(page) {
		// A full, verified hot page can end exactly at the rotation boundary.
		// Probe the archive for an older key without replacing the hot rows.
		verifiedHot := fc.federated && last.conn == fc.hotConn && page.seqno == nil && !mixedActionPage(fc, page) &&
			classifyRoute(w, fc.split, fc.utimeMargin) == routeHotVerify
		if !verifiedHot {
			return nil, nil
		}
		if exists, err := p.archiveHasNext(fc, settings, cur); err != nil {
			// Keep the verified page and its continuation if the probe fails.
			log.Printf("failed to check for older actions in archive: %v", err)
		} else if !exists {
			return nil, nil
		}
	}
	token, err := cur.encode()
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	return &token, nil
}

// applyCursor inlines the values like the other bounds of this builder: integers and re-encoded base64.
func (p *actionsQueryParts) applyCursor(c actionsCursor) {
	op := ">"
	if c.Desc {
		op = "<"
	}
	p.filterList = append(p.filterList, fmt.Sprintf("(%s) %s (%d, '%s'::tonhash, %d, '%s'::tonhash)",
		strings.Join(p.orderCols, ", "), op, c.TraceEnd, base64.StdEncoding.EncodeToString(c.TraceId[:]),
		c.End, base64.StdEncoding.EncodeToString(c.ActionId[:])))
}

// Only the upper bound can rule out hot. An ascending cursor crossing
// the split must still see rows from cold when its frontier is ahead.
func (c actionsCursor) narrowWindow(w *routeWindow) {
	if !c.Desc {
		return
	}
	end := &w.endLt
	if c.Utime {
		end = &w.endUtime
	}
	v := uint64(c.TraceEnd)
	if *end == nil || v < **end {
		*end = &v
	}
}
