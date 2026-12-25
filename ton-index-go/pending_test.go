package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/toncenter/ton-indexer/ton-index-go/index/crud"
	"github.com/toncenter/ton-indexer/ton-index-go/index/emulated"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/vmihailenco/msgpack/v5"
)

type pendingSnapshot map[string]map[string]string

func (s pendingSnapshot) DialHook(next redis.DialHook) redis.DialHook { return next }
func (s pendingSnapshot) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(context.Context, redis.Cmder) error { return errors.New("expected a trace pipeline") }
}
func (s pendingSnapshot) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			cmd.(*redis.MapStringStringCmd).SetVal(s[cmd.Args()[1].(string)])
		}
		return nil
	}
}

func TestPendingTransactionsByTraceID(t *testing.T) {
	hash := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(hash(b)) }
	root, external, normalized := key(1), key(2), key(3)
	const account = "0:9F9C2E1B0D4A6F8E3C5B7A1D2E4F60718293A4B5C6D7E8F90A1B2C3D4E5F6071"
	message := func(b byte) map[string]any {
		return map[string]any{"hash": hash(b), "body_boc": string(parse.EmptyCellBOC)}
	}
	node := func(tx byte, in map[string]any, out ...map[string]any) string {
		raw, err := msgpack.Marshal(map[string]any{
			"emulated": tx != 1,
			"transaction": map[string]any{
				"hash": hash(tx), "in_msg": in, "out_msgs": out,
				"account":     account,
				"description": map[string]any{"compute_ph": []any{0, map[string]any{"reason": 0}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	in, internal := message(2), message(4)
	in["hash_norm"] = hash(3)
	internal["source"] = account
	client := redis.NewClient(&redis.Options{})
	defer client.Close()
	client.AddHook(pendingSnapshot{normalized: {
		"root_node": external,
		external:    node(1, in, internal),
		key(4):      node(5, internal),
	}})
	repo := &emulated.EmulatedTracesRepository{Rdb: client}
	c, err := ContextByTraces(repo, []string{normalized}, []models.HashType{models.HashType(root)})
	if err != nil {
		t.Fatal(err)
	}
	txs := c.GetTransactions()
	if !c.IsEmulatedOnly() || len(txs) != 1 || string(txs[0].Hash) != key(5) ||
		txs[0].TraceId == nil || string(*txs[0].TraceId) != root || string(*c.GetTraces()[0].ExternalHash) != external {
		t.Fatalf("expected only the emulated child of %s: %+v", root, txs)
	}
	stale, err := ContextByTraces(repo, []string{normalized}, []models.HashType{models.HashType(key(6))})
	if err != nil || !stale.IsEmptyContext() {
		t.Fatalf("a reused Redis key matched a different root: %v, %v", stale, err)
	}

	t.Run("indexed root without completed trace", func(t *testing.T) {
		dsn := os.Getenv("PGTON_TEST_DSN")
		if dsn == "" {
			t.Skip("set PGTON_TEST_DSN to a disposable pgton 1.0 database")
		}
		ctx := context.Background()
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AfterConnect = crud.RegisterTONTypes
		cfg.MaxConns = 1 // all queries must see the same temporary tables
		history, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer history.Close()
		_, err = history.Exec(ctx, `
			CREATE TEMP TABLE _ton_indexer_progress AS SELECT 1 AS id, 42 AS finalized_mc_seqno;
			CREATE TEMP TABLE messages (tx_hash tonhash, trace_id tonhash, msg_hash tonhash,
				msg_hash_norm tonhash, source tonaddr, direction text, mc_seqno int);
			CREATE TEMP TABLE traces (trace_id tonhash, mc_seqno_start int, mc_seqno_end int)`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := history.Exec(ctx, `INSERT INTO pg_temp.messages VALUES ($1, $1, $2, $3, NULL, 'in', 42)`,
			root, external, normalized); err != nil {
			t.Fatal(err)
		}

		prevDB, prevRepo := pool, emulatedTracesRepository
		defer func() { pool, emulatedTracesRepository = prevDB, prevRepo }()
		// Any attempt to read an address book would fail without a state pool.
		pool, emulatedTracesRepository = &crud.DbClient{Pool: history}, repo
		app := fiber.New(fiber.Config{ErrorHandler: ErrorHandlerFunc})
		app.Get("/pendingTransactions", GetPendingTransactions)
		for _, query := range []string{"", "&x_no_address_book=true"} {
			req := httptest.NewRequest("GET", "/pendingTransactions?trace_id="+url.QueryEscape(root)+query, nil)
			if query == "" {
				req.Header.Set("X-No-Address-Book", "true")
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Transactions []struct {
					Hash     string `json:"hash"`
					TraceID  string `json:"trace_id"`
					External string `json:"trace_external_hash"`
				} `json:"transactions"`
				Book models.AddressBook `json:"address_book"`
			}
			err = json.NewDecoder(resp.Body).Decode(&body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != 200 || len(body.Transactions) != 1 || body.Book == nil || len(body.Book) != 0 {
				t.Fatalf("status %d: body = %+v, err = %v", resp.StatusCode, body, err)
			}
			tx := body.Transactions[0]
			if tx.Hash != key(5) || tx.TraceID != root || tx.External != external {
				t.Fatalf("unexpected pending transaction: %+v", tx)
			}
		}
	})
}
