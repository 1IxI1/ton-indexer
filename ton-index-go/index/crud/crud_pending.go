package crud

import (
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

// Resolve roots and check completions against the same recent history.
func (db *DbClient) pendingHistory() *pgxpool.Pool {
	if db.HotPool != nil {
		return db.HotPool
	}
	return db.Pool
}

// QueryPendingTraceKeys maps root transaction hashes to Redis keys. The root
// message is visible before a completed trace has a row in traces.
func (db *DbClient) QueryPendingTraceKeys(traceIDs []models.HashType, settings models.RequestSettings) ([]string, error) {
	if len(traceIDs) == 0 {
		return nil, nil
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	// History omits msg_hash_norm when it equals the raw external hash.
	const query = `SELECT COALESCE(msg_hash_norm, msg_hash) FROM messages
		WHERE tx_hash = ANY($1::tonhash[]) AND tx_hash = trace_id
		AND direction = 'in' AND source IS NULL AND mc_seqno <= ` + rowdata.FinalizedMC
	rows, err := db.pendingHistory().Query(ctx, query, traceIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (db *DbClient) QueryPendingActions(settings models.RequestSettings, emulatedContext *EmulatedTracesContext, request models.PendingActionsRequest) ([]models.Action, models.AddressBook, models.Metadata, error) {
	conn, releaseConn, err := acquireConnForRequest(db.pendingHistory(), settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	raw_actions, err := queryPendingActionsImpl(emulatedContext, conn, settings, request)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	actions := []models.Action{}
	addr_map := map[models.AccountAddress]bool{}

	for _, raw_action := range raw_actions {
		parse.CollectAddressesFromAction(&addr_map, &raw_action)
		action, err := parse.ParseRawAction(&raw_action)
		if err != nil {
			return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		actions = append(actions, *action)
	}

	if request.IncludeTransactions != nil && *request.IncludeTransactions {
		txs, err := QueryPendingTransactionsImpl(emulatedContext, conn, settings, false)
		if err != nil {
			return nil, nil, nil, models.IndexError{Code: 500, Message: fmt.Sprintf("failed query transactions: %s", err.Error())}
		}
		txMap := make(map[models.HashType]*models.Transaction)
		for idx := range txs {
			tx := &txs[idx]
			txMap[tx.Hash] = tx
		}

		for i := range actions {
			actions[i].Transactions = make([]*models.Transaction, 0, len(actions[i].TxHashes))
			for _, txHash := range actions[i].TxHashes {
				if tx, ok := txMap[txHash]; ok {
					actions[i].Transactions = append(actions[i].Transactions, tx)
				}
			}
		}
	}

	releaseConn()
	book, metadata, err := db.enrichHistoryPage(addr_map, settings)
	return actions, book, metadata, err
}

func (db *DbClient) QueryPendingTraces(settings models.RequestSettings, emulatedContext *EmulatedTracesContext, request models.PendingTracesRequest) ([]models.Trace, models.AddressBook, models.Metadata, error) {
	conn, releaseConn, err := acquireConnForRequest(db.pendingHistory(), settings)
	if err != nil {
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	res, addr_list, err := queryPendingTracesImpl(emulatedContext, conn, settings, request)
	if err != nil {
		//log.Println(query)
		return nil, nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	releaseConn()
	book, metadata, err := db.enrichPage(addr_list, settings)
	return res, book, metadata, err
}

func (db *DbClient) QueryPendingTransactions(
	settings models.RequestSettings,
	emulatedContext *EmulatedTracesContext,
) ([]models.Transaction, models.AddressBook, error) {
	if emulatedContext.IsEmptyContext() {
		return nil, nil, models.IndexError{Code: 404, Message: "emulated traces not found"}
	}

	conn, releaseConn, err := acquireConnForRequest(db.pendingHistory(), settings)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	defer releaseConn()

	txs, err := QueryPendingTransactionsImpl(emulatedContext, conn, settings, true)
	if err != nil {
		return nil, nil, models.IndexError{Code: 500, Message: err.Error()}
	}

	releaseConn()
	book, err := db.transactionBook(txs, settings)
	return txs, book, err
}

func confirmedByMessage(conn SQLQueryer, settings models.RequestSettings, query string, keys map[string]string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, slices.Collect(maps.Keys(keys)))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var hash string
		err := row.Scan(&hash)
		return keys[hash], err
	})
}

func queryCompletedEmulatedTraces(c *EmulatedTracesContext, conn SQLQueryer, settings models.RequestSettings) ([]string, error) {
	byExternal := make(map[string]string, len(c.emulatedTraces))
	for key, trace := range c.emulatedTraces {
		if trace.ExternalHash != nil {
			byExternal[string(*trace.ExternalHash)] = key
		}
	}
	// Only complete traces are stored. Their actions share the history commit.
	const query = `SELECT DISTINCT M.msg_hash FROM messages M JOIN traces T ON T.trace_id = M.trace_id
		WHERE M.msg_hash = ANY($1::tonhash[]) AND M.mc_seqno BETWEEN T.mc_seqno_start AND T.mc_seqno_end
		AND T.mc_seqno_end <= ` + rowdata.FinalizedMC
	return confirmedByMessage(conn, settings, query, byExternal)
}

func removeConfirmedTransactions(c *EmulatedTracesContext, conn SQLQueryer, settings models.RequestSettings) error {
	// Each internal message is also an output of its sender. Only its
	// recipient can be confirmed by finding the incoming message in history.
	byIncoming := make(map[string]string)
	for _, txs := range c.emulatedTransactions {
		for _, tx := range txs {
			for _, msg := range c.emulatedMessages[string(tx.Hash)] {
				if msg.Direction == "in" {
					byIncoming[string(msg.MsgHash)] = string(tx.Hash)
				}
			}
		}
	}
	const query = `SELECT msg_hash FROM messages WHERE msg_hash = ANY($1::tonhash[])
		AND direction = 'in' AND mc_seqno <= ` + rowdata.FinalizedMC
	confirmed, err := confirmedByMessage(conn, settings, query, byIncoming)
	if err != nil {
		return err
	}
	c.RemoveTransactions(confirmed)
	return nil
}

func QueryPendingTransactionsImpl(emulatedContext *EmulatedTracesContext, conn SQLQueryer, settings models.RequestSettings, filterCompletedTransaction bool) ([]models.Transaction, error) {
	var txs []models.Transaction
	if filterCompletedTransaction {
		completed, err := queryCompletedEmulatedTraces(emulatedContext, conn, settings)
		if err != nil {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
		emulatedContext.RemoveTraces(completed)

		// Filter partially completed traces
		if err := removeConfirmedTransactions(emulatedContext, conn, settings); err != nil {
			return nil, models.IndexError{Code: 500, Message: err.Error()}
		}
	}
	txs_map := map[models.HashType]int{}
	{
		emulatedTxs := emulatedContext.GetTransactions()
		for _, tx := range emulatedTxs {
			if external_hash, ok := emulatedContext.txHashTraceExternalHash[tx.Hash.String()]; ok {
				hash := models.HashType(external_hash)
				tx.TraceExternalHash = &hash
			}
			txs = append(txs, *tx)
			txs_map[tx.Hash] = len(txs) - 1
		}
	}

	var hash_list []string
	for _, t := range txs {
		hash_list = append(hash_list, t.Hash.String())
	}
	if len(txs) == 0 {
		return txs, nil
	}
	msgs := messageBatch(emulatedContext.GetMessages(hash_list))
	for _, msg := range msgs {
		tx := &txs[txs_map[msg.TxHash]]
		if msg.Direction == "in" {
			tx.InMsg = msg
		} else {
			tx.OutMsgs = append(tx.OutMsgs, msg)
		}
	}
	msgs.mark()
	// sort messages
	for idx := range txs {
		sort.SliceStable(txs[idx].OutMsgs, func(i, j int) bool {
			if txs[idx].OutMsgs[i].CreatedLt == nil {
				return true
			}
			if txs[idx].OutMsgs[j].CreatedLt == nil {
				return false
			}
			return *txs[idx].OutMsgs[i].CreatedLt < *txs[idx].OutMsgs[j].CreatedLt
		})
	}
	return txs, nil
}

func queryPendingTracesImpl(emulatedContext *EmulatedTracesContext, conn SQLQueryer, settings models.RequestSettings, request models.PendingTracesRequest) ([]models.Trace, []models.AccountAddress, error) {
	traces := []models.Trace{}
	completed_traces, err := queryCompletedEmulatedTraces(emulatedContext, conn, settings)
	if err != nil {
		return nil, nil, err
	}
	emulatedContext.RemoveTraces(completed_traces)
	emulatedTraces := emulatedContext.GetTraces()
	for _, loc := range emulatedTraces {
		loc.Transactions = make(map[models.HashType]*models.Transaction)
		actions := make([]*models.Action, 0)
		loc.Actions = &actions
		traces = append(traces, *loc)
	}
	events_map := map[models.HashType]int{}
	var trace_id_list []models.HashType
	addr_map := map[models.AccountAddress]bool{}
	for idx := range traces {
		events_map[*traces[idx].ExternalHash] = idx
		trace_id_list = append(trace_id_list, *traces[idx].ExternalHash)
	}
	fully_emulated_traces := make(map[models.HashType]bool)

	if len(trace_id_list) > 0 {
		txs, err := QueryPendingTransactionsImpl(emulatedContext, conn, settings, false)
		if err != nil {
			return nil, nil, models.IndexError{Code: 500, Message: fmt.Sprintf("failed query transactions: %s", err.Error())}
		}
		for idx := range txs {
			tx := &txs[idx]
			collectAddressesFromTransactions(addr_map, tx)
			if v := tx.TraceExternalHash; v != nil {
				trace := &traces[events_map[*v]]
				trace.TransactionsOrder = append(trace.TransactionsOrder, tx.Hash)
				trace.Transactions[tx.Hash] = tx
				if idx == 0 && tx.Emulated {
					fully_emulated_traces[*trace.ExternalHash] = true
				}
			}
		}
	}
	for idx := range traces {
		if len(traces[idx].TransactionsOrder) > 0 {
			trace, err := parse.AssembleTraceTxsFromMap(&traces[idx].TransactionsOrder, &traces[idx].Transactions)
			if err != nil {
				if len(traces[idx].Warning) > 0 {
					traces[idx].Warning += ", " + err.Error()
				} else {
					traces[idx].Warning = err.Error()
				}
			}
			if trace != nil {
				traces[idx].Trace = trace
			}
		}
	}
	var addr_list []models.AccountAddress
	actions := make([]models.RawAction, 0)
	for _, rawAction := range emulatedContext.GetActions(request.SupportedActionTypes) {
		actions = append(actions, *rawAction)
	}
	for idx := range actions {
		raw_action := &actions[idx]
		parse.CollectAddressesFromAction(&addr_map, raw_action)

		action, err := parse.ParseRawAction(raw_action)
		if err != nil {
			return nil, nil, models.IndexError{Code: 500, Message: fmt.Sprintf("failed to parse action: %s", err.Error())}
		}
		*traces[events_map[*action.TraceExternalHash]].Actions = append(*traces[events_map[*action.TraceExternalHash]].Actions, action)
	}
	//
	for k := range addr_map {
		addr_list = append(addr_list, k)
	}
	//
	return traces, addr_list, nil
}

func queryPendingActionsImpl(emulatedContext *EmulatedTracesContext, conn *pgxpool.Conn, settings models.RequestSettings, request models.PendingActionsRequest) ([]models.RawAction, error) {
	completed_traces, err := queryCompletedEmulatedTraces(emulatedContext, conn, settings)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	emulatedContext.RemoveTraces(completed_traces)

	raw_actions := make([]models.RawAction, 0)
	for _, action := range emulatedContext.GetActions(request.SupportedActionTypes) {
		raw_actions = append(raw_actions, *action)
	}

	return raw_actions, nil
}
