package emulated

import (
	"encoding/base64"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestMessageConverterHashesEachBodyOncePerSnapshot(t *testing.T) {
	const count = 10
	var messages [count]trMessage
	var hashes [count]models.HashType
	for i := range messages {
		body := cell.BeginCell().MustStoreUInt(uint64(i), 32).EndCell()
		messages[i].BodyBoc = base64.StdEncoding.EncodeToString(body.ToBOC())
		hashes[i] = models.HashType(base64.StdEncoding.EncodeToString(body.Hash()))
	}

	converter := NewMessageConverter()
	calls := 0
	converter.hashBOC = func(boc string) (string, error) {
		calls++
		return calcHash(boc)
	}
	var previous *models.Message
	for i := range messages {
		var node TraceNode
		node.Transaction.Hash[0] = byte(i)
		node.Transaction.InMsg = &messages[i]
		if i+1 < count {
			node.Transaction.OutMsgs = []trMessage{messages[i+1]}
		}
		converted, err := converter.ToMessages(&node)
		if err != nil {
			t.Fatal(err)
		}
		in := converted[len(converted)-1]
		if in.Direction != "in" || *in.BodyHash != hashes[i] || *in.MessageContent.Hash != hashes[i] {
			t.Fatalf("node %d: unexpected input %+v", i, in)
		}
		if previous != nil {
			if previous.Direction != "out" || *previous.BodyHash != hashes[i] || previous.TxHash == in.TxHash {
				t.Fatalf("node %d: unexpected preceding output %+v", i, previous)
			}
			if previous == in || previous.BodyHash == in.BodyHash || previous.MessageContent == in.MessageContent {
				t.Fatal("the two directions share mutable message fields")
			}
		}
		previous = converted[0]
	}
	if calls != count {
		t.Fatalf("%d messages required %d BoC parses, want %d", 2*count-1, calls, count)
	}
}

func TestMessageConverterStateInitAndErrors(t *testing.T) {
	body := "te6cckEBAQEAAgAAAEysuc0="
	var node TraceNode
	node.Transaction.InMsg = &trMessage{BodyBoc: body, InitStateBoc: &body}
	converter := NewMessageConverter()
	msgs, err := converter.ToMessages(&node)
	if err != nil {
		t.Fatal(err)
	}
	if len(converter.hashes) != 1 || *msgs[0].BodyHash != *msgs[0].InitStateHash {
		t.Fatalf("unexpected message hashes: %+v", msgs[0])
	}
	bad := "invalid base64"
	node.Transaction.InMsg.InitStateBoc = &bad
	if _, err := converter.ToMessages(&node); err == nil || len(converter.hashes) != 1 {
		t.Fatal("an invalid state init was accepted or cached")
	}
}
