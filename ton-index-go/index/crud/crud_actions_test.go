package crud

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func actionTestHashes(n int) []models.HashType {
	hashes := make([]models.HashType, n)
	for i := range hashes {
		hashes[i] = models.HashType(fmt.Sprintf("%064x", i))
	}
	return hashes
}

// The lookup has no ORDER BY. Return the rows backwards within each batch.
func actionTestTransactions(hashes []models.HashType) []models.Transaction {
	txs := make([]models.Transaction, len(hashes))
	for i, hash := range hashes {
		txs[len(txs)-1-i] = models.Transaction{Hash: hash, InMsg: &models.Message{TxHash: hash}}
	}
	return txs
}

func checkActionTransactions(t *testing.T, actions []models.Action) {
	t.Helper()
	for i, a := range actions {
		if len(a.Transactions) != len(a.TxHashes) {
			t.Fatalf("action %d: got %d transactions for %d hashes", i, len(a.Transactions), len(a.TxHashes))
		}
		for j, hash := range a.TxHashes {
			if tx := a.Transactions[j]; tx.Hash != hash || tx.InMsg.TxHash != hash {
				t.Fatalf("action %d transaction %d: got %s, want %s", i, j, tx.Hash, hash)
			}
		}
	}
}

func TestActionTransactionBatches(t *testing.T) {
	for _, n := range []int{99, 100, 120, 1001} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			fc := &fedConns{coldConn: new(pgxpool.Conn)}
			hashes := actionTestHashes(n)
			actions := []models.Action{
				{TxHashes: hashes},
				{TxHashes: []models.HashType{hashes[n-1], hashes[0], hashes[n-1]}},
			}
			cache := make(actionTransactions)
			var batches []int
			retry, err := cache.load(fc, actions, pageSources{fc.coldConn: {0, 1}}, 1000,
				func(conn *pgxpool.Conn, batch []models.HashType) ([]models.Transaction, error) {
					batches = append(batches, len(batch))
					return actionTestTransactions(batch), nil
				})
			want := []int{n}
			if n > 1000 {
				want = []int{1000, 1}
			}
			if err != nil || retry || !slices.Equal(batches, want) {
				t.Fatalf("batches %v, want %v; retry=%v err=%v", batches, want, retry, err)
			}
			if msgs := cache.attach(actions); len(msgs) != n {
				t.Fatalf("got %d messages to mark, want %d", len(msgs), n)
			}
			checkActionTransactions(t, actions)
			if actions[0].Transactions[0] != actions[1].Transactions[1] {
				t.Fatal("shared transaction was loaded twice")
			}
		})
	}
}

func TestActionTransactionsAcrossSources(t *testing.T) {
	fc := &fedConns{federated: true, hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn)}
	hashes := actionTestHashes(100)
	for _, rotated := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotated=%t", rotated), func(t *testing.T) {
			actions := []models.Action{{TxHashes: hashes[:80]}, {TxHashes: hashes[70:]}}
			if rotated {
				actions[0].TxHashes = hashes
			}
			cache := make(actionTransactions)
			var hot, cold []models.HashType
			fetch := func(conn *pgxpool.Conn, batch []models.HashType) ([]models.Transaction, error) {
				if conn == fc.hotConn {
					hot = append(hot, batch...)
					return actionTestTransactions(batch[:min(80, len(batch))]), nil
				}
				cold = append(cold, batch...)
				return actionTestTransactions(batch), nil
			}
			retry, err := cache.load(fc, actions, pageSources{fc.hotConn: {0}, fc.coldConn: {1}}, 1000, fetch)
			if err != nil || retry != rotated || !slices.Equal(hot, actions[0].TxHashes) {
				t.Fatalf("hot requested %d, retry=%v err=%v", len(hot), retry, err)
			}
			if retry {
				if len(cold) != 0 {
					t.Fatal("fetched archive transactions before rechecking the page")
				}
				retry, err = cache.load(fc, actions, pageSources{fc.coldConn: {0, 1}}, 1000, fetch)
			}
			if err != nil || retry || !slices.Equal(cold, hashes[80:]) {
				t.Fatalf("cold requested %v, retry=%v err=%v", cold, retry, err)
			}
			cache.attach(actions)
			checkActionTransactions(t, actions)
		})
	}
}

func TestActionTransactionsFailedBatch(t *testing.T) {
	fc := &fedConns{federated: true, hotConn: new(pgxpool.Conn), coldConn: new(pgxpool.Conn)}
	hashes := actionTestHashes(5)
	actions := []models.Action{{TxHashes: hashes}}
	failed := errors.New("batch failed")
	for _, conn := range []*pgxpool.Conn{fc.hotConn, fc.coldConn} {
		cache := make(actionTransactions)
		retry, err := cache.load(fc, actions, pageSources{conn: {0}}, 3,
			func(_ *pgxpool.Conn, batch []models.HashType) ([]models.Transaction, error) {
				if len(batch) == 3 {
					return actionTestTransactions(batch), nil
				}
				return nil, failed
			})
		if conn == fc.coldConn {
			if retry || !errors.Is(err, failed) {
				t.Fatalf("cold failure: retry=%v err=%v", retry, err)
			}
			continue
		}
		if !retry || err != nil || len(cache) != 0 {
			t.Fatalf("hot failure: retry=%v err=%v cached=%d", retry, err, len(cache))
		}
		var cold []models.HashType
		retry, err = cache.load(fc, actions, pageSources{fc.coldConn: {0}}, 3,
			func(_ *pgxpool.Conn, batch []models.HashType) ([]models.Transaction, error) {
				cold = append(cold, batch...)
				return actionTestTransactions(batch), nil
			})
		if retry || err != nil || !slices.Equal(cold, hashes) {
			t.Fatalf("incomplete archive retry: %v, retry=%v err=%v", cold, retry, err)
		}
	}
}
