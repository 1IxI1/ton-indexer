package crud

import (
	"fmt"
	"slices"
	"strings"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"

	"github.com/jackc/pgx/v5/pgxpool"
)

func (db *DbClient) QueryActionsV2(
	req models.ActionRequest,
	settings models.RequestSettings,
) ([]models.Action, models.AddressBook, models.Metadata, *string, error) {
	if req.InitiatedByAccount != nil && (req.AccountAddress == nil || len(*req.AccountAddress) == 0) {
		return nil, nil, nil, nil, models.IndexError{Code: 422, Message: "account is required when initiated_by_account is set"}
	}
	if len(req.SupportedActionTypes) == 0 {
		req.SupportedActionTypes = []string{"latest"}
	}
	req.SupportedActionTypes = models.ExpandActionTypeShortcuts(req.SupportedActionTypes)

	lim_req := req.GetLimitParams()
	sortOrder := "desc"
	if v := lim_req.Sort; v != nil {
		var serr error
		sortOrder, serr = getSortOrder(*v)
		if serr != nil {
			return nil, nil, nil, nil, serr
		}
	}
	offset := 0
	if lim_req.Offset != nil {
		offset = int(max(0, *lim_req.Offset))
	}
	limit := pageLimit(lim_req, settings)
	if lim_req.Limit != nil && limit > settings.MaxLimit {
		return nil, nil, nil, nil, models.IndexError{Code: 422, Message: fmt.Sprintf("limit is not allowed: %d > %d", limit, settings.MaxLimit)}
	}

	parts := actionsQueryPartsV2(req, sortOrder)
	w := routeWindow{
		startLt:    req.StartLt,
		endLt:      req.EndLt,
		startUtime: (*uint64)(req.StartUtime),
		endUtime:   (*uint64)(req.EndUtime),
		orderByNow: parts.orderByNow,
		sortDesc:   sortOrder == "desc",
	}
	if req.Cursor != nil {
		cur, cerr := decodeActionsCursor(*req.Cursor)
		if cerr != nil {
			return nil, nil, nil, nil, cerr
		}
		if offset > 0 {
			return nil, nil, nil, nil, models.IndexError{Code: 422, Message: "cursor and offset can not be used together"}
		}
		if cur.Utime != w.orderByNow || cur.Desc != w.sortDesc {
			return nil, nil, nil, nil, models.IndexError{Code: 422, Message: "cursor does not match the sort order or the time filter of the request"}
		}
		parts.applyCursor(cur)
		cur.narrowWindow(&w)
	}

	fc, release, err := db.historySnapshot(settings)
	if err != nil {
		return nil, nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer release()

	page := tracePageRequest{window: w, seqno: req.McSeqno, offset: offset, limit: limit, byID: actionsHasIdFilter(req)}
	checkpoint := keepActionCheckpoint(page)
	fetch := func(conn *pgxpool.Conn, offset, limit int) ([]actionRow, bool, error) {
		count := limit
		if !checkpoint {
			count++
		}
		query := buildActionsOffsetQueryV2(parts, offset, count)
		return queryActionRows(query, conn, settings, limit, parts.args...)
	}
	fetchTransactions := func(conn *pgxpool.Conn, batch []models.HashType) ([]models.Transaction, error) {
		const query = visibleTransactions + " AND T.hash = ANY($1::tonhash[]) LIMIT $2"
		return fc.transactions(conn, settings, query, batch, len(batch))
	}

	var rows []tracePageRow[actionRow]
	var more bool
	var actions []models.Action
	var addresses map[models.AccountAddress]bool
	var txs actionTransactions
	if req.IncludeTransactions != nil && *req.IncludeTransactions {
		txs = make(actionTransactions)
	}
	for {
		rows, more, err = readActionsPage(fc, page, settings, fetch)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		actions = make([]models.Action, 0, len(rows))
		sources := pageSources{}
		addresses = make(map[models.AccountAddress]bool)
		for _, row := range rows {
			if row.value.unreadable {
				continue
			}
			raw := row.value.RawAction
			parse.CollectAddressesFromAction(&addresses, raw)
			action, err := parse.ParseRawAction(raw)
			if err != nil {
				return nil, nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
			}
			sources[row.conn] = append(sources[row.conn], len(actions))
			actions = append(actions, *action)
		}
		if txs != nil {
			retry, err := txs.load(fc, actions, sources, settings.MaxLimit, fetchTransactions)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if retry {
				page.archiveOnly = true
				continue
			}
		}
		if req.IncludeAccounts != nil && *req.IncludeAccounts {
			for conn, idxs := range sources {
				if err := queryActionsAccountsImpl(actions, idxs, conn, settings); err != nil {
					return nil, nil, nil, nil, err
				}
			}
		}
		break
	}
	nextCursor, err := parts.nextCursor(fc, page, settings, rows, more)
	release()
	if err != nil {
		return nil, nil, nil, nil, err
	}

	if txs != nil {
		txs.attach(actions).mark()
	}
	book, metadata, err := db.enrichHistoryPage(addresses, settings)
	return actions, book, metadata, nextCursor, err
}

func mixedActionPage(fc *fedConns, page tracePageRequest) bool {
	if !fc.federated || page.archiveOnly || page.seqno != nil || !page.byID || page.offset+page.limit > idMergeMaxRows {
		return false
	}
	_, single := idSingleLeg(page.window, fc.split, fc.utimeMargin)
	return !single
}

// Route and verify the requested page size. Asking the router for an extra row
// could discard a full hot page or push an ID lookup past idMergeMaxRows.
func readActionsPage(fc *fedConns, page tracePageRequest, settings models.RequestSettings,
	fetch func(*pgxpool.Conn, int, int) ([]actionRow, bool, error)) ([]tracePageRow[actionRow], bool, error) {
	var more bool
	if mixedActionPage(fc, page) {
		// Each source may fit by itself while the deduplicated union has
		// another key. Give only the merged result the extra slot.
		n := page.limit
		page.limit++
		rows, err := mixedTracePage(fc, page, func(conn *pgxpool.Conn, offset, limit int) ([]actionRow, error) {
			part, extra, err := fetch(conn, offset, limit-1)
			if err == nil && extra {
				more = true
			}
			return part, err
		}, actionMergeKey)
		return rows[:min(n, len(rows))], more || len(rows) > n, err
	}
	rows, err := readTracePage(fc, page, settings, func(conn *pgxpool.Conn, offset, limit int) ([]actionRow, error) {
		part, extra, err := fetch(conn, offset, limit)
		more = extra // A cold rerun replaces the hot result.
		return part, err
	}, actionMergeKey, actionOrderKey(page.window.orderByNow))
	return rows, more, err
}

func actionsHasIdFilter(req models.ActionRequest) bool {
	return len(req.ActionId) > 0 || len(req.TraceId) > 0 ||
		len(req.TransactionHash) > 0 || len(req.MessageHash) > 0
}

func actionMergeKey(a *actionRow, byTime bool) (tracePageKey, error) {
	cursor, err := actionsCursorAfter(a.RawAction, byTime, false)
	if err != nil {
		return tracePageKey{}, err
	}
	return tracePageKey{
		traceRowID: traceRowID{traceID: string(cursor.TraceId[:]), actionID: string(cursor.ActionId[:]), height: a.TraceMcSeqnoEnd},
		traceEnd:   uint64(cursor.TraceEnd), actionEnd: uint64(cursor.End), unreadable: a.unreadable,
	}, nil
}

// A damaged row cannot prove that hot has a full readable page.
func actionOrderKey(orderByNow bool) func(*actionRow) *uint64 {
	return func(a *actionRow) *uint64 {
		if a.unreadable {
			return nil
		}
		v := uint64(a.TraceEndLt)
		if orderByNow {
			v = uint64(a.TraceEndUtime)
		}
		return &v
	}
}

const actionAccountKey = `AA.trace_id = A.trace_id AND AA.action_id = A.action_id
	AND AA.trace_mc_seqno_end = A.trace_mc_seqno_end`

// ParseRawAction exposes these two stored types as extra_currency_transfer
// when the currency map is nonempty. Only explicit filters use the public name;
// version and ancestor checks still use the classifier's types.
func actionTypePredicate(alias string, types []string, arg int) string {
	stored := fmt.Sprintf("%stype = ANY($%d)", alias, arg)
	extra := "(" + alias + `type IN ('ton_transfer', 'call_contract') AND COALESCE(A.value_extra_currencies, '{}'::jsonb) <> '{}'::jsonb)`
	if slices.Contains(types, "extra_currency_transfer") {
		return "(" + stored + " OR " + extra + ")"
	}
	if slices.Contains(types, "ton_transfer") || slices.Contains(types, "call_contract") {
		return "(" + stored + " AND NOT " + extra + ")"
	}
	return stored
}

// The cursor and ORDER BY must use the same four columns on the driving table.
type actionsQueryParts struct {
	fromQuery  string
	distinct   bool
	filterList []string
	args       []any
	orderCols  []string
	orderByNow bool
	sortOrder  string
}

func actionsQueryPartsV2(req models.ActionRequest, sortOrder string) actionsQueryParts {
	p := actionsQueryParts{
		fromQuery:  "actions A",
		args:       []any{req.SupportedActionTypes},
		orderByNow: req.StartUtime != nil || req.EndUtime != nil,
		sortOrder:  sortOrder,
	}
	axis := "lt"
	if p.orderByNow {
		axis = "utime"
	}
	alias, end := "A.", "A.end_"
	var filters []string
	if v := req.AccountAddress; v != nil && *v != "" {
		account := fmt.Sprintf("AA.account = '%s'::tonaddr", v.FilterString())
		if initiated := req.InitiatedByAccount; initiated != nil {
			account += fmt.Sprintf(" AND AA.is_trace_initiator = %t", *initiated)
		}
		if len(req.ActionId) != 0 || len(req.TransactionHash) != 0 || len(req.MessageHash) != 0 {
			// Keep the full-key lookup correlated so PostgreSQL can prune partitions for each action.
			filters = append(filters, "EXISTS (SELECT 1 FROM action_accounts AA WHERE "+account+" AND "+actionAccountKey+" OFFSET 0)")
		} else {
			alias, end = "AA.", "AA.action_end_"
			// Keep the ordered account scan on the outside. The full action key is unique.
			p.fromQuery = "action_accounts AA CROSS JOIN LATERAL (SELECT * FROM actions A WHERE " + actionAccountKey + " OFFSET 0) A"
			filters = append(filters, account)
		}
	}

	p.orderCols = []string{alias + "trace_end_" + axis, alias + "trace_id", end + axis, alias + "action_id"}
	filters = append(filters, alias+"trace_mc_seqno_end <= "+rowdata.FinalizedMC)
	if v := req.McSeqno; v != nil {
		filters = append(filters, fmt.Sprintf("%strace_mc_seqno_end = %d", alias, *v))
	}
	if v := req.StartUtime; v != nil {
		filters = append(filters, fmt.Sprintf("%strace_end_utime >= %d", alias, *v))
	}
	if v := req.EndUtime; v != nil {
		filters = append(filters, fmt.Sprintf("%strace_end_utime <= %d", alias, *v))
	}
	if v := req.StartLt; v != nil {
		filters = append(filters, fmt.Sprintf("%strace_end_lt >= %d", alias, *v))
	}
	if v := req.EndLt; v != nil {
		filters = append(filters, fmt.Sprintf("%strace_end_lt <= %d", alias, *v))
	}
	if len(req.TraceId) != 0 {
		filters = append(filters, filterByArray(alias+"trace_id", req.TraceId))
	}
	if len(req.ActionId) != 0 {
		filters = append(filters, filterByArray("A.action_id", req.ActionId))
	}

	// Explicit types override version support for the action itself, never for its ancestors.
	if len(req.IncludeActionTypes) != 0 {
		p.args = append(p.args, req.IncludeActionTypes)
		filters = append(filters, actionTypePredicate(alias, req.IncludeActionTypes, len(p.args)))
	} else {
		filters = append(filters, alias+"type = ANY($1)")
	}
	if len(req.ExcludeActionTypes) != 0 {
		p.args = append(p.args, req.ExcludeActionTypes)
		filters = append(filters, "NOT ("+actionTypePredicate(alias, req.ExcludeActionTypes, len(p.args))+")")
	}
	filters = append(filters, "NOT (A.ancestor_type && $1::varchar[])")

	// Several matching transactions or both sides of one message can refer to the same action.
	if v := req.TransactionHash; len(v) != 0 {
		p.distinct = true
		p.fromQuery += ` JOIN transactions T ON T.trace_id = A.trace_id AND T.mc_block_seqno <= A.trace_mc_seqno_end
			AND T.hash = ANY(A.tx_hashes)`
		filters = append(filters, filterByArray("T.hash", v))
	}
	if v := req.MessageHash; len(v) != 0 {
		p.distinct = true
		p.fromQuery += ` JOIN messages M ON M.trace_id = A.trace_id AND M.mc_seqno <= A.trace_mc_seqno_end
			AND M.tx_hash = ANY(A.tx_hashes)`
		filters = append(filters, "("+filterByArray("M.msg_hash", v)+" OR "+filterByArray("M.msg_hash_norm", v)+")")
	}
	p.filterList = filters
	return p
}

func buildActionsOffsetQueryV2(p actionsQueryParts, offset, limit int) string {
	order := strings.Join(p.orderCols, " "+p.sortOrder+", ") + " " + p.sortOrder
	columns := actionColumns
	if p.distinct {
		columns = "DISTINCT ON (" + strings.Join(p.orderCols, ", ") + ") " + columns
	}
	return "SELECT " + columns + " FROM " + p.fromQuery +
		" WHERE " + strings.Join(p.filterList, " AND ") + " ORDER BY " + order +
		fmt.Sprintf(" LIMIT %d OFFSET %d", max(1, limit), max(0, offset))
}
