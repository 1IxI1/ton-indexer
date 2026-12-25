package crud

import (
	"strings"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
)

func TestTraceDetailBounds(t *testing.T) {
	traces := []models.Trace{
		{TraceId: new(models.HashType("single")), McSeqnoStart: 103, McSeqnoEnd: 103},
		{TraceId: new(models.HashType("crossing")), McSeqnoStart: 101, McSeqnoEnd: 103, TraceMeta: models.TraceMeta{Transactions: 2}},
		{TraceId: new(models.HashType("capped")), McSeqnoStart: 1, McSeqnoEnd: 103, TraceMeta: models.TraceMeta{Transactions: 3}},
		{TraceId: new(models.HashType("other")), McSeqnoStart: 98, McSeqnoEnd: 99},
	}
	g := groupTraceDetails(traces, []int{0, 1, 2}, 2, true)
	if !g.multiTx || !traces[2].IsIncomplete || traces[2].Actions != nil {
		t.Fatal("capped trace should be excluded from detail loading")
	}
	txs, actions := g.transactionQuery(), g.actionQuery()
	if !strings.Contains(txs, "T.mc_block_seqno between 101 and 103") ||
		!strings.Contains(actions, "A.trace_mc_seqno_end = 103") {
		t.Fatalf("wrong partition bounds: %s\n%s", txs, actions)
	}
	for _, q := range []string{txs, actions} {
		if !strings.Contains(q, rowdata.FinalizedMC) || strings.Contains(q, "'capped'") || strings.Contains(q, "'other'") {
			t.Fatalf("lost source or visibility filter: %s", q)
		}
	}
	traces[1].McSeqnoStart = 0
	g = groupTraceDetails(traces, []int{3, 1}, 0, true)
	if strings.Contains(g.transactionQuery(), "T.mc_block_seqno between") ||
		!strings.Contains(g.actionQuery(), "A.trace_mc_seqno_end between 99 and 103") {
		t.Fatal("unknown start should disable only transaction pruning")
	}
}

func TestTraceMessagesRoundTrip(t *testing.T) {
	order := []models.HashType{"root", "sender", "recipient", "refund"}
	txs := make(map[models.HashType]*models.Transaction)
	for i, id := range order {
		txs[id] = &models.Transaction{Hash: id, Lt: int64(i + 1)}
	}
	trace := models.Trace{
		TraceId: &order[0], TransactionsOrder: order, Transactions: txs,
		TraceMeta: models.TraceMeta{Transactions: 4},
	}
	body := &models.MessageContent{Body: new(models.BytesType("body"))}
	grouped := []models.Message{
		{MsgHash: "external", InMsgTxHash: &order[0]},
		{MsgHash: "start", OutMsgTxHash: &order[0], InMsgTxHash: &order[1]},
		{MsgHash: "transfer", OutMsgTxHash: &order[1], InMsgTxHash: &order[2], MessageContent: body},
		{MsgHash: "bounce", OutMsgTxHash: &order[2], InMsgTxHash: &order[3], Bounced: new(true)},
		{MsgHash: "log", OutMsgTxHash: &order[2]},
	}
	attachTraceMessages(txs, grouped)
	assembleHistoricalTrace(&trace)
	if trace.IsIncomplete || trace.Warning != "" {
		t.Fatalf("unexpected incomplete trace: %s", trace.Warning)
	}
	node := trace.Trace
	for i, hash := range order {
		tx := txs[hash]
		if node == nil || node.TransactionHash != hash || tx.InMsg == nil || node.InMsgHash != grouped[i].MsgHash {
			t.Fatalf("wrong node at %d: %+v", i, node)
		}
		if tx.InMsg.Direction != "in" || tx.InMsg.TxHash != hash || tx.InMsg.TxLt != tx.Lt || tx.InMsg.InMsgTxHash != nil {
			t.Fatalf("wrong incoming owner: %+v", tx.InMsg)
		}
		if i == len(order)-1 {
			break
		}
		if len(node.Children) != 1 || len(tx.OutMsgs) == 0 {
			t.Fatalf("missing edge at %d", i)
		}
		out := tx.OutMsgs[0]
		if out.Direction != "out" || out.TxHash != hash || out.TxLt != tx.Lt || out.OutMsgTxHash != nil ||
			out.MsgHash != grouped[i+1].MsgHash {
			t.Fatalf("wrong outgoing owner: %+v", out)
		}
		node = node.Children[0]
	}
	if txs["recipient"].InMsg.MessageContent != body || txs["sender"].OutMsgs[0].MessageContent != body ||
		txs["refund"].InMsg.Bounced == nil || !*txs["refund"].InMsg.Bounced ||
		len(txs["recipient"].OutMsgs) != 2 || txs["recipient"].OutMsgs[1].MsgHash != "log" {
		t.Fatal("lost content, bounce or unpaired outbound message")
	}
}
