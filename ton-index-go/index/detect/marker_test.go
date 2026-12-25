package detect

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func commentBody(i int) *models.BytesType {
	boc := cell.BeginCell().MustStoreUInt(0, 32).MustStoreStringSnake(fmt.Sprint(i)).EndCell().ToBOC()
	body := models.BytesType(base64.StdEncoding.EncodeToString(boc))
	return &body
}

func checkComment(t *testing.T, decoded *json.RawMessage, i int) {
	t.Helper()
	if decoded == nil {
		t.Fatalf("missing decoded body at index %d", i)
	}
	var comment struct{ Comment string }
	if err := json.Unmarshal(*decoded, &comment); err != nil || comment.Comment != fmt.Sprint(i) {
		t.Fatalf("unexpected body at index %d: %s", i, *decoded)
	}
}

func TestMarkMessagesAcrossBatches(t *testing.T) {
	msgs := make([]models.Message, maxMarkerBOCRequests+1)
	ptrs := make([]*models.Message, len(msgs))
	for i := range msgs {
		msgs[i].MessageContent = &models.MessageContent{Body: commentBody(i)}
		ptrs[i] = &msgs[i]
	}
	if err := MarkMessagesByPtr(ptrs); err != nil {
		t.Fatal(err)
	}
	for i, msg := range msgs {
		checkComment(t, msg.MessageContent.Decoded, i)
		msg.MessageContent.Decoded = nil
	}
	if err := MarkMessages(msgs); err != nil {
		t.Fatal(err)
	}
	for i, msg := range msgs {
		checkComment(t, msg.MessageContent.Decoded, i)
	}
}

func TestMarkMessagesPageSize(t *testing.T) {
	// Three messages per transaction, on one page of 750 or three pages of 250.
	const page = 250 * 3
	whole := make([]*models.Message, 3*page)
	paged := make([]*models.Message, len(whole))
	for i := range whole {
		op := models.OpcodeType(i)
		if i%page == 0 {
			op = 0x5253564b
		}
		body := commentBody(i)
		whole[i] = &models.Message{Opcode: &op, MessageContent: &models.MessageContent{Body: body}}
		paged[i] = &models.Message{Opcode: &op, MessageContent: &models.MessageContent{Body: body}}
	}
	if err := MarkMessagesByPtr(whole); err != nil {
		t.Fatal(err)
	}
	for part := range slices.Chunk(paged, page) {
		if err := MarkMessagesByPtr(part); err != nil {
			t.Fatal(err)
		}
	}
	for i, msg := range whole {
		checkComment(t, msg.MessageContent.Decoded, i)
		if !reflect.DeepEqual(msg, paged[i]) {
			t.Fatalf("different decoding at index %d", i)
		}
	}
}

func TestMarkMessagesIsolatesOversizedBody(t *testing.T) {
	oversized := models.BytesType(strings.Repeat("!", maxMarkerEncodedBOCSize+1))
	op := models.OpcodeType(0x5253564b)
	msgs := []models.Message{
		{MessageContent: &models.MessageContent{Body: commentBody(42)}},
		{Opcode: &op, MessageContent: &models.MessageContent{Body: &oversized}},
		{MessageContent: &models.MessageContent{Body: commentBody(42)}},
	}
	if err := MarkMessages(msgs); err != errMarkerBOCTooLarge {
		t.Fatalf("expected a BOC size error, got %v", err)
	}
	checkComment(t, msgs[0].MessageContent.Decoded, 42)
	checkComment(t, msgs[2].MessageContent.Decoded, 42)
	if name := msgs[1].DecodedOpcode; name == nil || *name != "reserve_keys" || msgs[1].MessageContent.Decoded != nil {
		t.Fatal("only the oversized body should have been skipped")
	}
}

func TestMarkTransferPayloadsAcrossBatches(t *testing.T) {
	const count = maxMarkerBOCRequests/2 + 1
	jettons := make([]models.JettonTransfer, count)
	nfts := make([]models.NFTTransfer, count)
	for i := range jettons {
		custom, forward := commentBody(2*i), commentBody(2*i+1)
		jettons[i] = models.JettonTransfer{CustomPayload: custom, ForwardPayload: forward}
		nfts[i] = models.NFTTransfer{CustomPayload: custom, ForwardPayload: forward}
	}
	if err := MarkJettonTransfers(jettons); err != nil {
		t.Fatal(err)
	}
	if err := MarkNFTTransfers(nfts); err != nil {
		t.Fatal(err)
	}
	for i := range jettons {
		checkComment(t, jettons[i].DecodedCustomPayload, 2*i)
		checkComment(t, jettons[i].DecodedForwardPayload, 2*i+1)
		checkComment(t, nfts[i].DecodedCustomPayload, 2*i)
		checkComment(t, nfts[i].DecodedForwardPayload, 2*i+1)
	}
}

func TestMarkOpcodeOnlyAcrossBatches(t *testing.T) {
	msgs := make([]models.Message, maxMarkerOpcodeRequests+1)
	for i := range msgs {
		op := models.OpcodeType(i)
		msgs[i].Opcode = &op
	}
	*msgs[0].Opcode = 0x5253564b
	if err := MarkMessages(msgs); err != nil {
		t.Fatal(err)
	}
	if name := msgs[0].DecodedOpcode; name == nil || *name != "reserve_keys" {
		t.Fatal("missing decoded opcode")
	}
}

func TestMarkBurnPayloadSizeLimits(t *testing.T) {
	// Fill one batch with distinct unrecognized payloads and add a valid comment.
	burns := make([]models.JettonBurn, maxMarkerBatchBOCSize/maxMarkerEncodedBOCSize)
	padding := strings.Repeat("!", maxMarkerEncodedBOCSize-1)
	for i := range burns {
		body := models.BytesType(fmt.Sprint(i) + padding)
		burns[i].CustomPayload = &body
	}
	burns = append(burns, models.JettonBurn{CustomPayload: commentBody(42)})
	if err := MarkJettonBurns(burns); err != nil {
		t.Fatal(err)
	}
	checkComment(t, burns[len(burns)-1].DecodedCustomPayload, 42)

	oversized := models.BytesType(padding + "!!")
	if err := MarkJettonBurns([]models.JettonBurn{{CustomPayload: &oversized}}); err == nil {
		t.Fatal("accepted an oversized BOC")
	}
}
