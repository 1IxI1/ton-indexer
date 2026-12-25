package crud

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"strings"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

// These values identify the endpoint in a continuation token.
type eventKind uint8

const (
	nominatorEvents      eventKind = 1
	nominatorRewards     eventKind = 2
	poolValidatorEvents  eventKind = 3
	poolValidatorRewards eventKind = 4
	validatorEvents      eventKind = 5
)

type eventPosition struct {
	utime      *uint64
	txLt       int64
	eventIndex int32
	txHash     models.HashType
	mcSeqno    int32
}

type eventCursor struct {
	Kind       eventKind
	Desc       bool
	Utime      uint64
	TxLt       int64
	EventIndex int32
	TxHash     [32]byte
	McSeqno    int32
}

func (p eventPosition) encode(kind eventKind, desc bool) (string, error) {
	hash, err := models.ParseHashBytes(string(p.txHash))
	if err != nil {
		return "", err
	}
	c := eventCursor{kind, desc, *p.utime, p.txLt, p.eventIndex, [32]byte(hash), p.mcSeqno}
	b, err := binary.Append(nil, binary.BigEndian, c)
	return base64.RawURLEncoding.EncodeToString(b), err
}

func decodeEventCursor(token string, kind eventKind, desc bool) (eventCursor, error) {
	var c eventCursor
	invalid := models.IndexError{Code: 422, Message: "invalid cursor for this endpoint or sort order"}
	if len(token) != base64.RawURLEncoding.EncodedLen(binary.Size(c)) {
		return c, invalid
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return c, invalid
	}
	if _, err := binary.Decode(b, binary.BigEndian, &c); err != nil || c.Kind != kind || c.Desc != desc || c.Utime > math.MaxInt64 {
		return eventCursor{}, invalid
	}
	return c, nil
}

// Build the exclusive bound and ORDER BY together. tx_hash uses PostgreSQL's
// native tonhash order, and mc_seqno distinguishes rows across partitions.
func (q *eventQuery) orderPage(token *string, w *routeWindow) error {
	order, op := "asc", ">"
	if w.sortDesc {
		order, op = "desc", "<"
	}
	var c eventCursor
	if token != nil {
		var err error
		c, err = decodeEventCursor(*token, q.kind, w.sortDesc)
		if err != nil {
			return err
		}
		// An ascending continuation must still see cold's own finalized frontier.
		if w.sortDesc && (w.endUtime == nil || c.Utime < *w.endUtime) {
			w.endUtime = &c.Utime
		}
	}
	var columns, params []string
	key := func(column string, value any) {
		columns = append(columns, column)
		if token != nil {
			q.args = append(q.args, value)
			params = append(params, fmt.Sprintf("$%d", len(q.args)))
		}
	}
	key("tx_now", int64(c.Utime))
	key("tx_lt", c.TxLt)
	if q.kind == nominatorEvents || q.kind == nominatorRewards {
		key("event_index", c.EventIndex)
	}
	key("tx_hash", c.TxHash)
	key("mc_seqno", c.McSeqno)
	if token != nil {
		q.sql += fmt.Sprintf(" AND (%s) %s (%s)", strings.Join(columns, ", "), op, strings.Join(params, ", "))
	}
	q.sql += " ORDER BY " + strings.Join(columns, " "+order+", ") + " " + order
	return nil
}
