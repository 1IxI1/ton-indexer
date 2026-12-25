package crud

import (
	"encoding/base64"
	"fmt"
	"math/big"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func balanceMessage(body *cell.Cell, opcode models.OpcodeType, bounced bool) *ShortMessage {
	return &ShortMessage{
		Opcode: &opcode, Bounced: &bounced,
		BodyHash: new(models.HashType(base64.StdEncoding.EncodeToString(body.Hash()))),
		Body:     new(models.BytesType(base64.StdEncoding.EncodeToString(body.ToBOC()))),
	}
}

func TestBalanceChangesRepeatedJettonBody(t *testing.T) {
	amount := new(big.Int).Lsh(big.NewInt(1), 100)
	body := cell.BeginCell().MustStoreUInt(uint64(opJettonInternalTransfer), 32).
		MustStoreUInt(0, 64).MustStoreBigCoins(amount).EndCell()
	jettons := balanceJettons{current: make(map[models.AccountAddress]walletInfo)}
	txs := make(map[models.HashType]*ShortTransaction)
	var parsed *big.Int
	for i := range 12 {
		hash := models.HashType(fmt.Sprint(i))
		addr := models.AccountAddress(fmt.Sprintf("wallet%d", i))
		msg := balanceMessage(body, models.OpcodeType(opJettonInternalTransfer), false)
		if i == 0 {
			parsed = jettons.body(msg).amount
		}
		if got := jettons.body(msg).amount; got == nil || got != parsed {
			t.Fatalf("payout %d did not reuse the parsed amount", i)
		}
		txs[hash] = &ShortTransaction{Hash: hash, Account: addr, InMsg: msg}
		jettons.current[addr] = walletInfo{address: addr, owner: addr, jettonMaster: "master"}
	}
	bc, ok := computeBalanceChanges(txs, &jettons, nil)
	if !ok || len(jettons.bodies) != 1 || len(bc.Jettons) != len(txs) {
		t.Fatalf("expected one parse and %d credits", len(txs))
	}
	for addr := range jettons.current {
		if got := bc.Jettons[addr]["master"]; got == nil || got == parsed || got.Cmp(amount) != 0 {
			t.Fatalf("wallet %s: got %v, want an independent credit of %s", addr, got, amount)
		}
	}
	// A mismatched opcode and a bounced copy cannot reuse the positive result.
	for _, msg := range []*ShortMessage{
		balanceMessage(body, models.OpcodeType(opJettonBurn), false),
		balanceMessage(body, models.OpcodeType(opJettonInternalTransfer), true),
	} {
		jettons.body(msg)
	}
	if len(jettons.bodies) != 3 || parsed.Cmp(amount) != 0 {
		t.Fatal("body cache lost the opcode, bounce flag or original amount")
	}
}

func TestBalanceChangesBounceOpcodes(t *testing.T) {
	inner := func(b *cell.Builder) *cell.Cell {
		return b.MustStoreUInt(uint64(opJettonBurnNotification), 32).MustStoreUInt(0, 64).MustStoreCoins(17).EndCell()
	}
	legacy := inner(cell.BeginCell().MustStoreUInt(uint64(opBounceLegacy), 32))
	modern := cell.BeginCell().MustStoreUInt(uint64(opBounceNew), 32).MustStoreRef(inner(cell.BeginCell())).EndCell()
	jettons := balanceJettons{current: map[models.AccountAddress]walletInfo{
		"wallet": {owner: "owner", jettonMaster: "master"},
	}}
	bc := newBalanceChanges()
	for _, msg := range []*ShortMessage{balanceMessage(legacy, -1, true), balanceMessage(modern, -2, true)} {
		tx := &ShortTransaction{Account: "wallet", InMsg: msg}
		jettons.apply(bc, tx)
		msg.Bounced = nil
		if isJettonCandidateTx(tx) {
			t.Fatal("accepted a bounce opcode on a non-bounced message")
		}
	}
	if got := bc.Jettons["owner"]["master"]; got == nil || got.Cmp(big.NewInt(34)) != 0 {
		t.Fatalf("bounce credits = %v, want 34", got)
	}
}

func TestBalanceChangesReplicaFloor(t *testing.T) {
	// Block 101 created the recipient after the last sample of the primary.
	w := &stateWatermark{value: 100, epoch: "writer"}
	if w.acceptsReplica(100, "writer", 101) || !w.acceptsReplica(101, "writer", 101) {
		t.Fatal("replica must cover the last block of the trace")
	}
	if w.acceptsReplica(99, "writer", 90) || w.acceptsReplica(101, "previous", 101) {
		t.Fatal("trace height must preserve watermark and writer checks")
	}
}
