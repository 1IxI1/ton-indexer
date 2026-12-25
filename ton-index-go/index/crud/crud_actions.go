package crud

import (
	"errors"
	"log"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

const actionColumns = `A.trace_id, A.action_id, A.start_lt, A.end_lt, A.start_utime, A.end_utime,
		A.trace_end_lt, A.trace_end_utime, A.trace_mc_seqno_end, A.source, A.source_secondary,
		A.destination, A.destination_secondary, A.asset, A.asset_secondary, A.asset2, A.asset2_secondary, A.opcode, A.tx_hashes,
		A.type, A.payload, A.value, A.amount, A.success, 2 as finality,
		A.trace_external_hash, A.trace_external_hash_norm, A.value_extra_currencies,
		A.ancestor_type, ARRAY[]::text[]`

func queryActionsAccountsImpl(actions []models.Action, idxs []int, conn *pgxpool.Conn, settings models.RequestSettings) error {
	traceIDs := make([]models.HashType, len(idxs))
	actionIDs := make([]models.HashType, len(idxs))
	heights := make([]int32, len(idxs))
	for j, i := range idxs {
		a := &actions[i]
		traceIDs[j], actionIDs[j], heights[j] = *a.TraceId, a.ActionId, a.TraceMcSeqnoEnd
	}

	// Keep each lookup tied to one partition and one action, even on large sparse pages.
	const query = `SELECT p.ord, ARRAY(
			SELECT aa.account FROM action_accounts aa
			WHERE aa.trace_id = p.trace_id AND aa.action_id = p.action_id
				AND aa.trace_mc_seqno_end = p.height)
		FROM unnest($1::tonhash[], $2::tonhash[], $3::integer[])
			WITH ORDINALITY AS p(trace_id, action_id, height, ord)
		WHERE p.height <= ` + rowdata.FinalizedMC
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, traceIDs, actionIDs, heights)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int
		var accounts []models.AccountAddress
		if err := rows.Scan(&ord, &accounts); err != nil {
			return err
		}
		// Match actions.accounts: pgton orders address kinds differently from canonical text.
		slices.Sort(accounts)
		actions[idxs[ord-1]].Accounts = accounts
	}
	return rows.Err()
}

type actionRow struct {
	*models.RawAction
	unreadable bool
}

func queryRawActionsImpl(query string, conn *pgxpool.Conn, settings models.RequestSettings, args ...any) ([]actionRow, error) {
	if settings.DebugRequest {
		log.Println("Debug query:", query, "Args:", args)
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var actions []actionRow
	for rows.Next() {
		action, err := parse.ScanRawAction(rows)
		if err != nil && !errors.Is(err, parse.ErrPayloadDecode) {
			return nil, err
		}
		if err != nil {
			log.Printf("failed to scan raw action: %v", err)
		}
		actions = append(actions, actionRow{RawAction: action, unreadable: err != nil})
	}
	return actions, rows.Err()
}

// Expand capped unknowns only for include_transactions. Use trace order and
// the same size limit as /traces. A rotated prefix requires an archive retry;
// never present the surviving suffix as the complete action.
func expandCappedActionHashes(conn *pgxpool.Conn, actions []models.Action, idxs []int,
	settings models.RequestSettings) (bool, error) {
	var ids []models.HashType
	var heights []int32
	var capped []int
	for _, i := range idxs {
		a := &actions[i]
		if a.Type == "unknown" && a.TraceId != nil && a.ActionId == *a.TraceId && len(a.TxHashes) == 0 {
			ids = append(ids, *a.TraceId)
			heights = append(heights, a.TraceMcSeqnoEnd)
			capped = append(capped, i)
		}
	}
	if len(capped) == 0 {
		return false, nil
	}

	const query = `SELECT p.ord, E.tx_count,
			CASE WHEN $3::bigint <= 0 OR E.tx_count <= $3 THEN ARRAY(
				SELECT T.hash FROM transactions T WHERE T.trace_id = E.trace_id
					AND T.mc_block_seqno BETWEEN E.mc_seqno_start AND E.mc_seqno_end
				ORDER BY T.lt, T.account) END
		FROM unnest($1::tonhash[], $2::integer[]) WITH ORDINALITY AS p(trace_id, height, ord)
		JOIN traces E ON E.trace_id = p.trace_id AND E.mc_seqno_end = p.height
		WHERE p.height <= ` + rowdata.FinalizedMC
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, ids, heights, settings.MaxTraceTransactions)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	missing := len(capped)
	for rows.Next() {
		var ord int
		var count int64
		var hashes []models.HashType
		if err := rows.Scan(&ord, &count, &hashes); err != nil {
			return false, err
		}
		if settings.MaxTraceTransactions > 0 && count > int64(settings.MaxTraceTransactions) {
			missing--
			continue
		}
		if int64(len(hashes)) == count {
			actions[capped[ord-1]].TxHashes = hashes
			missing--
		}
	}
	return missing != 0, rows.Err()
}

// Multiple actions may refer to the same transaction.
func attachActionTransactions(fc *fedConns, conn *pgxpool.Conn, actions []models.Action, idxs []int,
	settings models.RequestSettings, msgs *messageBatch) (bool, error) {
	missing, err := expandCappedActionHashes(conn, actions, idxs, settings)
	if err != nil || (missing && conn == fc.hotConn) {
		return missing, err
	}
	byHash := make(map[models.HashType]*models.Transaction)
	for _, i := range idxs {
		for _, hash := range actions[i].TxHashes {
			byHash[hash] = nil
		}
	}
	if len(byHash) == 0 {
		return missing, nil
	}
	hashes := make([]models.HashType, 0, len(byHash))
	for hash := range byHash {
		hashes = append(hashes, hash)
	}
	txs, err := fc.transactions(conn, settings, visibleTransactions+" AND T.hash = ANY($1::tonhash[])", hashes)
	if err != nil {
		return false, err
	}
	for i := range txs {
		byHash[txs[i].Hash] = &txs[i]
		msgs.addTransaction(&txs[i])
	}
	for _, i := range idxs {
		a := &actions[i]
		for _, hash := range a.TxHashes {
			tx := byHash[hash]
			if tx == nil {
				missing = true
				continue
			}
			a.Transactions = append(a.Transactions, tx)
		}
	}
	return missing, nil
}

// QueryActions keeps the non-cursor interface on the same history reader.
func (db *DbClient) QueryActions(req models.ActionRequest, settings models.RequestSettings) ([]models.Action, models.AddressBook, models.Metadata, error) {
	actions, book, metadata, _, err := db.QueryActionsV2(req, settings)
	return actions, book, metadata, err
}
