package strict

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

// SQLQueryer allows the shared scanners to run inside a caller-owned snapshot.
type SQLQueryer = rowdata.SQLQueryer

var ErrSourceNotReady = errors.New("source not ready")

type TransactionKey struct {
	MCSeqno int32
	LT      int64
	Hash    models.HashType
}

// StrictTransactions loads only the selected transactions. The caller must use
// one read-only REPEATABLE READ transaction for discovery and this loader.
// It neither routes to cold storage nor enriches address books or metadata.
// Message BOCs are returned verbatim without ton-marker decoding. Transaction
// and message rows share an atomic indexer commit; phase fields are not used
// to reconstruct the expected number of messages.
func StrictTransactions(ctx context.Context, db SQLQueryer, keys []TransactionKey, hot bool) ([]models.Transaction, error) {
	if len(keys) == 0 {
		return []models.Transaction{}, nil
	}
	if len(keys) > 1000 {
		return nil, errors.New("strict payload page exceeds 1000 rows")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := make([]any, 0, len(keys)*3)
	txClauses := make([]string, 0, len(keys))
	msgClauses := make([]string, 0, len(keys))
	for _, key := range keys {
		if key.MCSeqno < 0 || key.LT < 0 {
			return nil, errors.New("invalid transaction key")
		}
		i := len(args) + 1
		txClauses = append(txClauses, fmt.Sprintf("(T.mc_block_seqno=$%d and T.lt=$%d and T.hash=$%d::tonhash)", i, i+1, i+2))
		msgClauses = append(msgClauses, fmt.Sprintf("(M.mc_seqno=$%d and M.tx_lt=$%d and M.tx_hash=$%d::tonhash)", i, i+1, i+2))
		args = append(args, key.MCSeqno, key.LT, key.Hash)
	}
	txQuery := "select " + rowdata.TransactionsColumns + " from transactions T where (" + strings.Join(txClauses, " or ") +
		") and T.mc_block_seqno <= " + rowdata.FinalizedMC + " order by T.mc_block_seqno,T.lt,T.hash"
	txs, err := rowdata.ScanTransactions(ctx, db, txQuery, args...)
	if err != nil {
		return nil, err
	}
	if len(txs) != len(keys) {
		return nil, fmt.Errorf("%w: missing transaction", ErrSourceNotReady)
	}
	query := messageQuery(strings.Join(msgClauses, " or "), hot)
	msgs, err := rowdata.QueryMessages(ctx, db, query, args...)
	if err != nil {
		return nil, err
	}
	if err := attachMessages(txs, msgs, hot); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return txs, nil
}

// Fetch each BOC on its first reference in the page, keeping the message scan
// and the content lookups in one round trip. Hot stores a copy per MC block.
// The shared scanner supplies the empty cell without a stored BOC.
func messageQuery(where string, hot bool) string {
	groupBy := "R.hash"
	joins := `LEFT JOIN message_contents B ON B.hash = RB.hash
		LEFT JOIN message_contents I ON I.hash = RI.hash`
	if hot {
		groupBy = "M.mc_seqno, R.hash"
		joins = `LEFT JOIN message_contents_hot B ON B.mc_seqno = M.mc_seqno AND B.hash = RB.hash
		LEFT JOIN message_contents_hot I ON I.mc_seqno = M.mc_seqno AND I.hash = RI.hash`
	}
	return `WITH page AS (
		SELECT ` + rowdata.MessageColumns + `, M.mc_seqno, row_number() OVER (ORDER BY M.tx_lt, M.msg_hash) AS pos
		FROM messages M WHERE ` + where + `
	), first_ref AS (
		SELECT R.hash, min(M.pos) AS pos
		FROM page M CROSS JOIN LATERAL (VALUES (M.body_hash), (M.init_state_hash)) R(hash)
		WHERE R.hash IS NOT NULL AND R.hash <> '` + string(parse.EmptyCellHash) + `'::tonhash
		GROUP BY ` + groupBy + `
	)
	SELECT ` + rowdata.MessageColumns + `, NULL, NULL, ` + rowdata.ContentColumns + `
	FROM page M
	LEFT JOIN first_ref RB ON RB.pos = M.pos AND RB.hash = M.body_hash
	LEFT JOIN first_ref RI ON RI.pos = M.pos AND RI.hash = M.init_state_hash AND M.init_state_hash <> M.body_hash
	` + joins + `
	ORDER BY M.pos`
}

type contentKey struct {
	mc   int32
	hash models.HashType
}

type messageContents map[contentKey]models.BytesType

func (contents messageContents) resolve(mc int32, hash models.HashType, content *models.MessageContent) (*models.MessageContent, error) {
	key := contentKey{mc, hash}
	if content == nil {
		if body, ok := contents[key]; ok {
			return &models.MessageContent{Hash: new(hash), Body: &body}, nil
		}
	} else if content.Hash != nil && *content.Hash == hash && content.Body != nil && *content.Body != "" {
		contents[key] = *content.Body
		return content, nil
	}
	return nil, fmt.Errorf("%w: missing message content %s", ErrSourceNotReady, hash)
}

func attachMessages(txs []models.Transaction, msgs []models.Message, hot bool) error {
	type messageOwner struct {
		hash models.HashType
		lt   int64
	}
	owners := make(map[messageOwner]*models.Transaction, len(txs))
	for i := range txs {
		t := &txs[i]
		key := messageOwner{t.Hash, t.Lt}
		if owners[key] != nil {
			return fmt.Errorf("%w: ambiguous message owner", ErrSourceNotReady)
		}
		owners[key] = t
	}
	contents := make(messageContents, len(msgs))
	for i := range msgs {
		m := &msgs[i]
		t := owners[messageOwner{m.TxHash, m.TxLt}]
		if t == nil {
			return fmt.Errorf("%w: missing message owner", ErrSourceNotReady)
		}
		if m.BodyHash == nil {
			return fmt.Errorf("%w: missing message body hash", ErrSourceNotReady)
		}
		var mc int32
		if hot {
			mc = t.McSeqno
		}
		// The body takes precedence when both fields reference the same cell.
		var err error
		m.MessageContent, err = contents.resolve(mc, *m.BodyHash, m.MessageContent)
		if err != nil {
			return err
		}
		if m.InitStateHash != nil {
			m.InitState, err = contents.resolve(mc, *m.InitStateHash, m.InitState)
			if err != nil {
				return err
			}
		}
		switch m.Direction {
		case "in":
			if t.InMsg != nil {
				return fmt.Errorf("%w: multiple incoming messages", ErrSourceNotReady)
			}
			t.InMsg = m
		case "out":
			t.OutMsgs = append(t.OutMsgs, m)
		default:
			return fmt.Errorf("%w: invalid message direction", ErrSourceNotReady)
		}
	}
	for i := range txs {
		t := &txs[i]
		// Tick/tock transactions have no incoming message. All ordinary ones do.
		if t.Descr.Type == "ord" && t.InMsg == nil {
			return fmt.Errorf("%w: missing incoming message", ErrSourceNotReady)
		}
		sort.SliceStable(t.OutMsgs, func(a, b int) bool {
			if t.OutMsgs[a].CreatedLt == nil {
				return t.OutMsgs[b].CreatedLt != nil
			}
			if t.OutMsgs[b].CreatedLt == nil {
				return false
			}
			return *t.OutMsgs[a].CreatedLt < *t.OutMsgs[b].CreatedLt
		})
	}
	return nil
}
