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
	actions, _, err := queryActionRows(query, conn, settings, 0, args...)
	return actions, err
}

// A positive limit reserves the last row of a LIMIT n+1 query for lookahead.
// Neither decode its payload nor count it against the per-source merge budget.
func queryActionRows(query string, conn *pgxpool.Conn, settings models.RequestSettings, limit int, args ...any) ([]actionRow, bool, error) {
	if settings.DebugRequest {
		log.Println("Debug query:", query, "Args:", args)
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var actions []actionRow
	var more bool
	for rows.Next() {
		if limit > 0 && len(actions) == limit {
			more = true
			continue
		}
		action, err := parse.ScanRawAction(rows)
		if err != nil && !errors.Is(err, parse.ErrPayloadDecode) {
			return nil, false, err
		}
		if err != nil {
			log.Printf("failed to scan raw action: %v", err)
		}
		actions = append(actions, actionRow{RawAction: action, unreadable: err != nil})
	}
	return actions, more, rows.Err()
}

// A transaction can belong to several actions, including actions from different
// sources. Keep successful lookups across a page retry at the archive frontier.
type actionTransactions map[models.HashType]*models.Transaction

func (byHash actionTransactions) load(fc *fedConns, actions []models.Action, sources pageSources, maxLimit int,
	fetch func(*pgxpool.Conn, []models.HashType) ([]models.Transaction, error)) (retry bool, err error) {
	for _, conn := range []*pgxpool.Conn{fc.hotConn, fc.coldConn} {
		if conn == nil {
			continue
		}
		var hashes []models.HashType
		for _, i := range sources[conn] {
			for _, hash := range actions[i].TxHashes {
				if _, requested := byHash[hash]; !requested {
					byHash[hash] = nil
					hashes = append(hashes, hash)
				}
			}
		}
		for batch := range slices.Chunk(hashes, max(1, maxLimit)) {
			txs, err := fetch(conn, batch)
			if err != nil {
				if conn == fc.hotConn {
					// Discard even earlier batches if the hot read failed.
					clear(byHash)
					return true, nil
				}
				return false, err
			}
			for i := range txs {
				byHash[txs[i].Hash] = &txs[i]
			}
		}
		if conn == fc.hotConn {
			for _, hash := range hashes {
				if byHash[hash] == nil {
					delete(byHash, hash)
					retry = true
				}
			}
			if retry {
				// Rotation can remove a transaction before its action. Recheck
				// action visibility on cold before looking up the missing hashes.
				return true, nil
			}
		}
	}
	return false, nil
}

func (byHash actionTransactions) attach(actions []models.Action) messageBatch {
	var msgs messageBatch
	seen := make(map[models.HashType]bool, len(byHash))
	for i := range actions {
		a := &actions[i]
		a.Transactions = make([]*models.Transaction, 0, len(a.TxHashes))
		for _, hash := range a.TxHashes {
			tx := byHash[hash]
			if tx == nil {
				continue
			}
			a.Transactions = append(a.Transactions, tx)
			if !seen[hash] {
				msgs.addTransaction(tx)
				seen[hash] = true
			}
		}
	}
	return msgs
}

// QueryActions keeps the non-cursor interface on the same history reader.
func (db *DbClient) QueryActions(req models.ActionRequest, settings models.RequestSettings) ([]models.Action, models.AddressBook, models.Metadata, error) {
	actions, book, metadata, _, err := db.QueryActionsV2(req, settings)
	return actions, book, metadata, err
}
