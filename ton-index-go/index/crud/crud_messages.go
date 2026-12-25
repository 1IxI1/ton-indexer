package crud

import (
	"bytes"
	"cmp"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/detect"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

const messageOrderLtExpr = "COALESCE(M.created_lt, M.tx_lt)"

const messagesClmnQuery = `'' as tx_hash, ` + messageOrderLtExpr + ` as tx_lt, M.msg_hash, '' as direction, ` + rowdata.MessageFields + `,
	(array_agg(M.tx_hash ORDER BY M.tx_lt) FILTER (WHERE M.direction='in'))[1] as in_tx_hash,
	(array_agg(M.tx_hash ORDER BY M.tx_lt) FILTER (WHERE M.direction='out'))[1] as out_tx_hash,
	min(M.mc_seqno) as mc_seqno`

const messagesGroupBy = ` group by M.msg_hash, ` + messageOrderLtExpr + `, ` + rowdata.MessageFields

// msgQueryParts holds the shared pieces of a messages listing query.
type msgQueryParts struct {
	filterList []string
	args       []any
	orderBy    string
	outerOrder string
	orderByNow bool
}

func messagesQueryParts(req models.MessageRequest, sortOrder string) msgQueryParts {
	utime_req := req.GetUtimeParams()
	lt_req := req.GetLtParams()

	filter_list := []string{"M.mc_seqno <= " + rowdata.FinalizedMC}
	args := []any{}

	if v := req.Direction; v != nil {
		args = append(args, *v)
		filter_list = append(filter_list, fmt.Sprintf("M.direction = $%d", len(args)))
	}
	if v := req.Source; v != nil {
		if v.IsAddressNone() {
			filter_list = append(filter_list, "M.source is NULL")
		} else {
			filter_list = append(filter_list, fmt.Sprintf("M.source = '%s'", v.FilterString()))
		}
	}
	if v := req.Destination; v != nil {
		if v.IsAddressNone() {
			filter_list = append(filter_list, "M.destination is NULL")
		} else {
			filter_list = append(filter_list, fmt.Sprintf("M.destination = '%s'", v.FilterString()))
		}
	}
	if v := req.Opcode; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("M.opcode = %d", *v))
	}
	if v := req.MessageHash; v != nil {
		filter_str := fmt.Sprintf("(%s or %s)", filterByArray("M.msg_hash", v), filterByArray("M.msg_hash_norm", v))
		filter_list = append(filter_list, filter_str)
	}
	if v := req.BodyHash; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("M.body_hash = '%s'", v.FilterString()))
	}

	orderByNow := utime_req.StartUtime != nil || utime_req.EndUtime != nil
	if v := utime_req.StartUtime; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("M.created_at >= %d", *v))
	}
	if v := utime_req.EndUtime; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("M.created_at <= %d", *v))
	}
	hasLtBounds := lt_req.StartLt != nil || lt_req.EndLt != nil
	if hasLtBounds {
		// Keep the public bounds semantics: external-in messages still do not
		// belong to created_lt windows. Compare K after excluding them so the
		// expression indexes can satisfy the same request efficiently.
		filter_list = append(filter_list, "M.created_lt is not NULL")
	}
	if v := lt_req.StartLt; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("%s >= %d", messageOrderLtExpr, *v))
	}
	if v := lt_req.EndLt; v != nil {
		filter_list = append(filter_list, fmt.Sprintf("%s <= %d", messageOrderLtExpr, *v))
	}
	if v := req.ExcludeExternals; v != nil && *v && !hasLtBounds {
		filter_list = append(filter_list, "M.created_lt is not NULL")
	}
	if v := req.OnlyExternals; v != nil && *v {
		filter_list = append(filter_list, "M.created_lt is NULL")
	}

	// Lead LT ordering with equality-constrained columns to match the
	// prefixes of the composite COALESCE(created_lt, tx_lt) indexes.
	orderCols := []string{}
	if !orderByNow {
		switch {
		case req.Destination != nil && req.Opcode != nil:
			orderCols = append(orderCols, "M.destination", "M.opcode")
		case req.Source != nil:
			orderCols = append(orderCols, "M.source")
		case req.Destination != nil:
			orderCols = append(orderCols, "M.destination")
		case req.Opcode != nil:
			orderCols = append(orderCols, "M.opcode")
		}
	}
	// Both SELECTs and the hot/cold merge must agree even when the same
	// message hash occurs in multiple traces.
	orderBy := func(cols []string, lt string) string {
		if orderByNow {
			cols = append(cols, "M.created_at", "M.msg_hash")
		} else {
			cols = append(cols, lt, "M.msg_hash")
		}
		if len(req.MessageHash) > 0 {
			if orderByNow {
				cols = append(cols, lt)
			}
			cols = append(cols, "M.trace_id")
		}
		for i := range cols {
			cols[i] += " " + sortOrder
		}
		return " order by " + strings.Join(cols, ", ")
	}

	return msgQueryParts{
		filterList: filter_list,
		args:       args,
		orderBy:    orderBy(orderCols, messageOrderLtExpr),
		outerOrder: orderBy(nil, "M.tx_lt"),
		orderByNow: orderByNow,
	}
}

func buildMessagesOffsetQuery(p msgQueryParts, offset, limit int, hot bool) string {
	page := `select ` + messagesClmnQuery + ` from messages M where ` + strings.Join(p.filterList, " and ") +
		messagesGroupBy + p.orderBy + fmt.Sprintf(" limit %d offset %d", max(1, limit), max(0, offset))
	return `select ` + rowdata.MessageColumns + `, M.in_tx_hash, M.out_tx_hash, ` + rowdata.ContentColumns +
		` from (` + page + `) M` + rowdata.ContentJoins(hot) + p.outerOrder
}

type messageBatch []*models.Message

func (msgs *messageBatch) addTransaction(tx *models.Transaction) {
	if tx.InMsg != nil {
		*msgs = append(*msgs, tx.InMsg)
	}
	*msgs = append(*msgs, tx.OutMsgs...)
}

func (msgs messageBatch) mark() {
	if len(msgs) == 0 {
		return
	}
	if err := detect.MarkMessagesByPtr(msgs); err != nil {
		hashes := make([]string, len(msgs))
		for i, msg := range msgs {
			hashes[i] = msg.MsgHash.String()
		}
		log.Printf("Error marking messages with hashes %v: %v", hashes, err)
	}
}

func markMessages(messages []models.Message) {
	if err := detect.MarkMessages(messages); err != nil {
		hashes := make([]string, 0, len(messages))
		for i := range messages {
			hashes = append(hashes, messages[i].MsgHash.String())
		}
		log.Printf("Error marking messages with hashes %v: %v", hashes, err)
	}
}

// messageOrderKey returns the actual page-order key selected into the hidden
// Message.TxLt slot. LT pages use COALESCE(created_lt, tx_lt), while utime
// pages continue to use created_at.
func messageOrderKey(orderByNow bool) func(*models.Message) *uint64 {
	if orderByNow {
		return func(m *models.Message) *uint64 {
			if m.CreatedAt == nil {
				return nil
			}
			v := uint64(*m.CreatedAt)
			return &v
		}
	}
	return func(m *models.Message) *uint64 {
		v := uint64(m.TxLt)
		return &v
	}
}

// PostgreSQL orders tonhash by its bytes. Decode only on a sort-key tie.
func compareMessageHashes(a, b models.HashType) (int, error) {
	if a == b {
		return 0, nil
	}
	left, err := models.ParseHashBytes(string(a))
	if err != nil {
		return 0, err
	}
	right, err := models.ParseHashBytes(string(b))
	if err != nil {
		return 0, err
	}
	return bytes.Compare(left, right), nil
}

func compareMessageGroups(a, b *models.Message, byTime bool) (int, error) {
	left, right := a.TxLt, b.TxLt
	if byTime {
		// The created_at bounds exclude NULLs on both sides.
		left, right = int64(*a.CreatedAt), int64(*b.CreatedAt)
	}
	if left != right {
		return cmp.Compare(left, right), nil
	}
	if a.MsgHash != b.MsgHash {
		return compareMessageHashes(a.MsgHash, b.MsgHash)
	}
	if a.TxLt != b.TxLt {
		return cmp.Compare(a.TxLt, b.TxLt), nil
	}
	// Indexed messages always have a non-NULL trace_id.
	return compareMessageHashes(*a.TraceId, *b.TraceId)
}

// Each database already groups and orders its prefix. Consume equal groups
// together so they count once toward the offset as well as the page size.
func mergeMessagePage(hot, cold []models.Message, w routeWindow, offset, limit int) ([]models.Message, error) {
	page := make([]models.Message, 0, min(limit, len(hot)+len(cold)))
	for len(hot) > 0 && len(cold) > 0 && len(page) < limit {
		order, err := compareMessageGroups(&hot[0], &cold[0], w.orderByNow)
		if err != nil {
			return nil, err
		}
		if w.sortDesc {
			order = -order
		}
		var m models.Message
		if order > 0 {
			m, cold = cold[0], cold[1:]
		} else {
			m, hot = hot[0], hot[1:]
		}
		if order == 0 {
			// Retention can remove the send from hot, while either
			// worker may still be catching up to the receive.
			if m.InMsgTxHash == nil {
				m.InMsgTxHash = cold[0].InMsgTxHash
			}
			if m.OutMsgTxHash == nil {
				m.OutMsgTxHash = cold[0].OutMsgTxHash
			}
			cold = cold[1:]
		}
		if offset > 0 {
			offset--
			continue
		}
		page = append(page, m)
	}
	tail := hot
	if len(tail) == 0 {
		tail = cold
	}
	return append(page, slicePage(tail, offset, limit-len(page))...), nil
}

func messageRouteWindow(req models.MessageRequest, parts msgQueryParts, sortOrder string) routeWindow {
	return routeWindow{
		startLt:    req.StartLt,
		endLt:      req.EndLt,
		startUtime: (*uint64)(req.StartUtime),
		endUtime:   (*uint64)(req.EndUtime),
		orderByNow: parts.orderByNow,
		sortDesc:   sortOrder == "desc",
	}
}

// queryMessagesRouted fetches one grouped page via the hot/cold router.
func queryMessagesRouted(
	fc *fedConns,
	req models.MessageRequest,
	parts msgQueryParts,
	sortOrder string,
	offset, limit int,
	fetch func(conn *pgxpool.Conn, offset, limit int) ([]models.Message, error),
) ([]models.Message, error) {
	w := messageRouteWindow(req, parts, sortOrder)
	if fc.federated && len(req.MessageHash) > 0 && offset+limit <= idMergeMaxRows {
		idRoute, singleLeg := idSingleLeg(w, fc.split, fc.utimeMargin)
		// The LT predicate still applies when a time bound selects created_at ordering.
		if w.startLt != nil && *w.startLt >= fc.split.Lt {
			idRoute, singleLeg = routeHot, true
		}
		if singleLeg {
			msgs, _, err := routedPage(fc, idRoute,
				func(conn *pgxpool.Conn) ([]models.Message, error) { return fetch(conn, offset, limit) },
				messageOrderKey(parts.orderByNow), limit, 0)
			return msgs, err
		}

		// Keep receives in hot even if their creation LT precedes the split.
		read := func(cold bool) ([]models.Message, error) {
			conn, err := fc.conn(cold)
			if err != nil {
				return nil, err
			}
			return fetch(conn, 0, offset+limit)
		}
		hot, hotErr := read(false)
		cold, err := read(true)
		if err != nil {
			return nil, err
		}
		if hotErr != nil {
			return slicePage(cold, offset, limit), nil
		}
		return mergeMessagePage(hot, cold, w, offset, limit)
	}

	// Single pool: read cold directly, no classification.
	dec := routeCold
	var floor uint64
	if fc.federated {
		dec = classifyRoute(w, fc.split, fc.utimeMargin)

		// message_order_key >= split.Lt keeps the whole grouped message above the floor.
		floor = fc.split.Lt
		if parts.orderByNow {
			floor = fc.split.Utime + fc.utimeMargin
		}
	}

	msgs, _, err := routedPage(fc, dec,
		func(conn *pgxpool.Conn) ([]models.Message, error) { return fetch(conn, offset, limit) },
		messageOrderKey(parts.orderByNow), limit, floor)
	return msgs, err
}

func (db *DbClient) QueryMessages(
	req models.MessageRequest,
	settings models.RequestSettings,
) ([]models.Message, models.AddressBook, models.Metadata, error) {
	lim_req := req.GetLimitParams()
	sortOrder := "desc"
	if v := lim_req.Sort; v != nil {
		var serr error
		sortOrder, serr = getSortOrder(*v)
		if serr != nil {
			return nil, nil, nil, serr
		}
	}
	offset := 0
	if lim_req.Offset != nil {
		offset = int(max(0, *lim_req.Offset))
	}
	limit := int32(settings.DefaultLimit)
	if lim_req.Limit != nil {
		limit = max(1, *lim_req.Limit)
		if limit > int32(settings.MaxLimit) {
			return nil, nil, nil, models.IndexError{Code: 422, Message: fmt.Sprintf("limit is not allowed: %d > %d", limit, settings.MaxLimit)}
		}
	}

	// External-in messages have neither created_lt nor created_at.
	if req.OnlyExternals != nil && *req.OnlyExternals &&
		(req.StartLt != nil || req.EndLt != nil || req.StartUtime != nil || req.EndUtime != nil) {
		return []models.Message{}, models.AddressBook{}, models.Metadata{}, nil
	}

	parts := messagesQueryParts(req, sortOrder)
	fc, release, err := db.acquireFedForRequest(settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer release()

	fetch := func(conn *pgxpool.Conn, offset, limit int) ([]models.Message, error) {
		query := buildMessagesOffsetQuery(parts, offset, limit, fc.hotContents(conn))
		if settings.DebugRequest {
			log.Println("Debug query:", query)
		}
		ctx, cancel := requestContext(settings)
		defer cancel()
		return rowdata.QueryMessages(ctx, conn, query, parts.args...)
	}
	msgs, err := queryMessagesRouted(fc, req, parts, sortOrder, offset, int(limit), fetch)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	release()
	markMessages(msgs)

	addr_list := []models.AccountAddress{}
	for _, m := range msgs {
		if m.Source != nil {
			addr_list = append(addr_list, *m.Source)
		}
		if m.Destination != nil {
			addr_list = append(addr_list, *m.Destination)
		}
	}
	book, metadata, err := db.enrichPage(addr_list, settings)
	return msgs, book, metadata, err
}
