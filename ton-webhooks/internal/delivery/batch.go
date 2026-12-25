package delivery

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	contract "github.com/toncenter/ton-indexer/ton-webhooks/api"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/store"
)

type Envelope = contract.EventBatch
type Batch = contract.Batch
type ScanRange = contract.ScanRange

// Event is shared by the subscriptions matching one payload on one page.
// The scan visits them serially and encodes the payload on first use.
type Event struct {
	Position domain.Cursor
	Payload  any
	raw      json.RawMessage
	err      error
}

// Events holds a subscription's ordered prefix. The raw bytes are immutable.
type Events struct {
	raw       []json.RawMessage
	positions []domain.Cursor
	size      int // payloads and separating commas
	more      bool
}

// OmitTail records a matching transaction left out of materialization.
func (e *Events) OmitTail() { e.more = true }

// Add sees only actual payloads. An omitted payload prevents Build from
// advancing to the end of the page, even if every retained event fits.
func (e *Events) Add(config store.SubscriptionConfig, event *Event) error {
	if e.Full(config) {
		e.more = true
		return nil
	}
	if event.raw == nil && event.err == nil {
		event.raw, event.err = json.Marshal(event.Payload)
	}
	if event.err != nil {
		return event.err
	}
	size := e.size + len(event.raw)
	if len(e.raw) > 0 {
		size++
		if size >= config.MaxBytes {
			e.more = true
			return nil
		}
	}
	e.raw = append(e.raw, event.raw)
	e.positions = append(e.positions, event.Position)
	e.size = size
	return nil
}

// Full uses the payload size as a lower bound. Build accounts for the exact
// envelope once the scan's end, head and timestamp are known.
func (e *Events) Full(config store.SubscriptionConfig) bool {
	return e.more || len(e.raw) >= config.MaxEvents || e.size >= config.MaxBytes
}

// The URL-safe cursor needs no JSON escaping. Its length and the partial
// flag's length depend only on whether the block is complete.
type endWidths struct {
	partial, complete int
}

func (w *endWidths) size(to domain.Cursor) (int, error) {
	width := &w.partial
	if to.BlockComplete {
		width = &w.complete
	}
	if *width == 0 {
		token, err := to.Encode()
		if err != nil {
			return 0, err
		}
		*width = len(token) + len(strconv.FormatBool(!to.BlockComplete))
	} else if err := to.Validate(); err != nil {
		return 0, err
	}
	var digits [11]byte // signed int32
	return *width + len(strconv.AppendInt(digits[:0], int64(to.MCSeqno), 10)), nil
}

func (e *Events) prefix(config store.SubscriptionConfig, through domain.Cursor, size int) (int, domain.Cursor, error) {
	var widths endWidths
	var to domain.Cursor
	selected := 0
	for i, raw := range e.raw[:min(len(e.raw), config.MaxEvents)] {
		candidate := e.positions[i]
		if i == len(e.raw)-1 && !e.more {
			candidate = through
		}
		end, err := widths.size(candidate)
		if err != nil {
			return 0, domain.Cursor{}, err
		}
		size += len(raw)
		if i > 0 {
			size++ // comma
			if size+end > config.MaxBytes {
				break
			}
		}
		selected, to = i+1, candidate
		if size+end > config.MaxBytes {
			break // one oversized event stays whole
		}
	}
	return selected, to, nil
}

// Build sizes actual UTF-8 JSON including its envelope. It selects a prefix and
// leaves the remainder for another scan; one oversized event is always complete.
// through is the last scanned position; it ends a batch that takes every event.
func Build(g store.Guard, config store.SubscriptionConfig, events *Events, through domain.Cursor, head int32, now time.Time) (store.Pending, error) {
	if config.MaxEvents < 1 || config.MaxBytes < 1 {
		return store.Pending{}, errors.New("invalid batch input")
	}
	if events == nil || len(events.raw) == 0 {
		return store.Pending{}, nil
	}
	from, err := g.ExpectedCursor.Encode()
	if err != nil {
		return store.Pending{}, err
	}
	first := g.ExpectedCursor.MCSeqno
	if g.ExpectedCursor.BlockComplete {
		first++
	}
	envelope := Envelope{Type: "events.batch", Timestamp: now.UTC(), Data: Batch{SubscriptionID: g.SubscriptionID, Network: g.ExpectedCursor.Network, Stream: g.ExpectedCursor.EventType, ConfigVersion: g.ConfigVersion, FromCursor: from, Range: ScanRange{FromMCSeqno: first}, HeadMCSeqno: head, Events: []json.RawMessage{}}}
	wrapper, err := json.Marshal(envelope)
	if err != nil {
		return store.Pending{}, err
	}
	// The empty wrapper already includes the cursor quotes and array brackets.
	// Replace only the zero values of to_mc_seqno and partial when sizing.
	selected, to, err := events.prefix(config, through, len(wrapper)-len("0")-len("false"))
	if err != nil {
		return store.Pending{}, err
	}
	envelope.Data.Cursor, err = to.Encode()
	if err != nil {
		return store.Pending{}, err
	}
	envelope.Data.Range.ToMCSeqno = to.MCSeqno
	envelope.Data.Range.Partial = !to.BlockComplete
	envelope.Data.Events = events.raw[:selected]
	body, err := json.Marshal(envelope)
	if err != nil {
		return store.Pending{}, err
	}
	id := make([]byte, 16)
	if _, err = rand.Read(id); err != nil {
		return store.Pending{}, err
	}
	return store.Pending{DeliveryID: "msg_" + base64.RawURLEncoding.EncodeToString(id), Body: body, CursorTo: to, EventCount: selected}, nil
}
