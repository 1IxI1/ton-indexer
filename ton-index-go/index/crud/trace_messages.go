package crud

import (
	"log"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

// Group before joining the bodies. MessageFields includes the trace ID and
// both content hashes. Hot stores a copy at each height, so either owner's
// height can supply the content. Parallel unnest pads the shorter array with
// NULLs, keeping unpaired messages even if a direction occurs more than once.
func traceMessagesQuery(hot bool) string {
	return `SELECT '' AS tx_hash, 0::bigint AS tx_lt, M.msg_hash, '' AS direction, ` + rowdata.MessageFields + `,
		owners.in_tx_hash, owners.out_tx_hash, ` + rowdata.ContentColumns + `
		FROM (
			SELECT M.msg_hash, ` + rowdata.MessageFields + `, min(M.mc_seqno) AS mc_seqno,
				array_agg(M.tx_hash) FILTER (WHERE M.direction = 'in') AS receivers,
				array_agg(M.tx_hash) FILTER (WHERE M.direction = 'out') AS senders
			FROM unnest($1::tonhash[], $2::bigint[], $3::int[]) AS T(hash, lt, mc_seqno)
			JOIN messages M ON M.tx_hash = T.hash AND M.tx_lt = T.lt AND M.mc_seqno = T.mc_seqno
			WHERE M.mc_seqno = ANY($4::int[])
			GROUP BY M.msg_hash, ` + rowdata.MessageFields + `
		) M` + rowdata.ContentJoins(hot) + `
		CROSS JOIN LATERAL unnest(M.receivers, M.senders) AS owners(in_tx_hash, out_tx_hash)
		ORDER BY M.created_lt NULLS FIRST, M.msg_hash`
}

func (g *traceDetailGroup) transactions(fc *fedConns, conn *pgxpool.Conn, settings models.RequestSettings) ([]models.Transaction, error) {
	query := g.transactionQuery()
	if !g.multiTx {
		// No internal pairs on a page of single-transaction traces.
		return fc.transactions(conn, settings, query)
	}
	ctx, cancel := requestContext(settings)
	defer cancel()
	if settings.DebugRequest {
		log.Println("Debug query:", query)
	}
	txs, err := rowdata.ScanTransactions(ctx, conn, query)
	if err != nil || len(txs) == 0 {
		return txs, err
	}

	owners := make(map[models.HashType]*models.Transaction, len(txs))
	hashes := make([]string, len(txs))
	lts := make([]int64, len(txs))
	seqnos := make([]int32, len(txs))
	for i := range txs {
		tx := &txs[i]
		if owners[tx.Hash] != nil {
			// A grouped owner hash must identify a single transaction on this page.
			return fc.transactions(conn, settings, query)
		}
		owners[tx.Hash] = tx
		hashes[i], lts[i], seqnos[i] = string(tx.Hash), tx.Lt, tx.McSeqno
	}
	// Keep the owner tuples aligned and give the planner a separate, compact
	// list of partitions, including when a page spans sparse heights.
	heights := slices.Clone(seqnos)
	slices.Sort(heights)
	msgs, err := rowdata.QueryMessages(ctx, conn, traceMessagesQuery(fc.hotContents(conn)),
		hashes, lts, seqnos, slices.Compact(heights))
	if err != nil {
		return nil, err
	}
	attachTraceMessages(owners, msgs)
	return txs, nil
}

func attachTraceMessages(owners map[models.HashType]*models.Transaction, msgs []models.Message) {
	for i := range msgs {
		msg := &msgs[i]
		var in, out *models.Transaction
		if msg.InMsgTxHash != nil {
			in = owners[*msg.InMsgTxHash]
		}
		if msg.OutMsgTxHash != nil {
			out = owners[*msg.OutMsgTxHash]
		}
		// Nested messages expose neither of the /messages owner fields.
		msg.InMsgTxHash, msg.OutMsgTxHash = nil, nil
		if in != nil {
			msg.TxHash, msg.TxLt, msg.Direction = in.Hash, in.Lt, "in"
			in.InMsg = msg
		}
		if out != nil {
			if in != nil {
				msg = new(*msg)
			}
			msg.TxHash, msg.TxLt, msg.Direction = out.Hash, out.Lt, "out"
			out.OutMsgs = append(out.OutMsgs, msg)
		}
	}
}
