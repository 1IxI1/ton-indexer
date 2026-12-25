package parse

import (
	"encoding/base64"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestWalletV5BetaCodeForms(t *testing.T) {
	const library = "89fKU0k97trCizgZhqhJQDy6w9LFhHea8IEGWvCsS5M="
	const inline = "5M87L0xtamHqDytUR9JmeFsmrzY32y3u5rzRqoJvNBI="
	// A single library reference cell containing the inline code hash.
	boc, err := base64.StdEncoding.DecodeString("te6ccgEBAQEAIwAIQgLkzzsvTG1qYeoPK1RH0mZ4WyavNjfbLe7mvNGqgm80Eg==")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := cell.FromBOC(boc)
	if err != nil {
		t.Fatal(err)
	}
	if base64.StdEncoding.EncodeToString(ref.Hash()) != library || base64.StdEncoding.EncodeToString(boc[len(boc)-32:]) != inline {
		t.Fatal("V5 Beta library reference and inline code do not match")
	}

	for _, tc := range []struct {
		allowed, seqno, walletID uint64
	}{
		{0, 0, 0xffffff11},
		{1, 0x87654321, 0xfffffffd},
	} {
		data := cell.BeginCell().MustStoreUInt(tc.allowed, 1).MustStoreUInt(tc.seqno, 32).
			MustStoreUInt(tc.walletID, 32).MustStoreUInt(0, 48).
			MustStoreSlice(make([]byte, 32), 256).MustStoreUInt(0, 1).EndCell()
		for _, hash := range []models.HashType{library, inline} {
			wallet, err := ParseWalletState(models.AccountStateFull{
				AccountAddress: new(models.AccountAddress), CodeHash: &hash,
				DataBoc: new(models.BytesType(base64.StdEncoding.EncodeToString(data.ToBOC()))),
			})
			if err != nil {
				t.Fatal(err)
			}
			if !wallet.IsWallet || wallet.WalletType == nil || *wallet.WalletType != "wallet v5 beta" ||
				wallet.Seqno == nil || *wallet.Seqno != int64(tc.seqno) ||
				wallet.WalletId == nil || *wallet.WalletId != int64(tc.walletID) ||
				wallet.IsSignatureAllowed == nil || *wallet.IsSignatureAllowed != (tc.allowed == 1) {
				t.Fatalf("unexpected V5 Beta fields for %s: %+v", hash, wallet)
			}
		}
	}
}

func TestWalletV5TruncatedHeader(t *testing.T) {
	data := cell.BeginCell().MustStoreUInt(1, 1).MustStoreUInt(42, 32).EndCell()
	if err := ParseWalletV5(base64.StdEncoding.EncodeToString(data.ToBOC()), &models.WalletState{}); err == nil {
		t.Fatal("accepted a V5 wallet without the wallet ID")
	}
}
