package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-redis/redis/v8"
	"github.com/gofiber/fiber/v2"
	"github.com/vmihailenco/msgpack/v5"
)

// Record subscription and queue operations on the same timeline.
type fakeStore struct {
	calls   []string
	task    []byte
	channel string
	hset    map[string]string
	status  string
	fail    string
}

func (s *fakeStore) record(op string) error {
	s.calls = append(s.calls, op)
	if s.fail == op {
		return errors.New("failed " + op)
	}
	return nil
}

func (s *fakeStore) subscribe(_ context.Context, channel string) resultSubscription {
	s.channel = channel
	s.calls = append(s.calls, "subscribe")
	return s
}

func (s *fakeStore) Receive(context.Context) (any, error) {
	return &redis.Subscription{Kind: "subscribe", Channel: s.channel}, s.record("ack")
}

func (s *fakeStore) push(_ context.Context, data []byte) error {
	s.task = data
	return s.record("push")
}

func (s *fakeStore) ReceiveMessage(context.Context) (*redis.Message, error) {
	return &redis.Message{Payload: s.status}, s.record("receive")
}

func (s *fakeStore) Close() error {
	return s.record("close")
}

func (s *fakeStore) getAll(_ context.Context, key string) (map[string]string, error) {
	return s.hset, s.record("hgetall " + key)
}

func (s *fakeStore) get(_ context.Context, key string) (string, error) {
	return "worker error", s.record("get " + key)
}

func TestEmulationActionVersions(t *testing.T) {
	pack := func(v any) string {
		t.Helper()
		data, err := msgpack.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	hset := map[string]string{
		"mc_block_seqno": "123",
		"account_states": pack(map[string]any{}),
		"root_node":      "root",
		"root": pack(map[string]any{
			"emulated": true,
			"transaction": map[string]any{
				"hash":        make([]byte, 32),
				"description": map[string]any{"compute_ph": []any{0, map[string]any{"reason": 0}}},
			},
		}),
		"actions": pack([]any{
			map[string]any{"type": "multisig_create_order", "payload": []byte{1, 0x80}},
			map[string]any{"type": "ton_transfer", "ancestor_type": []string{"multisig_create_order"}, "payload": []byte{1, 0x80}},
		}),
	}
	for _, tc := range []struct{ header, want string }{
		{"", "multisig_create_order"}, {"latest", "multisig_create_order"}, {"v1", "ton_transfer"},
	} {
		var first []byte
		for _, endpoint := range []struct{ path, kind, body string }{
			{"/emulateTrace", "trace", `{"boc":"te6ccgEBAQEAAgAAAA==","with_actions":true}`},
			{"/emulateTonConnect", "tonconnect", `{"from":"sender","messages":[{"address":"recipient","amount":"7"}],"with_actions":true}`},
		} {
			store := &fakeStore{hset: hset, status: "success"}
			api := emulatorAPI{store: store}
			app := fiber.New()
			app.Post("/emulateTrace", api.emulateTrace)
			app.Post("/emulateTonConnect", api.emulateTonConnect)
			req := httptest.NewRequest(http.MethodPost, endpoint.path, strings.NewReader(endpoint.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.header != "" {
				req.Header.Set("X-Actions-Version", tc.header)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s err=%v", endpoint.path, resp.StatusCode, body, err)
			}
			var envelope struct {
				Type string `msgpack:"type"`
				Task struct {
					ID               string `msgpack:"id"`
					WithActions      bool   `msgpack:"with_actions"`
					DetectInterfaces bool   `msgpack:"detect_interfaces"`
				} `msgpack:"task"`
			}
			if err := msgpack.Unmarshal(store.task, &envelope); err != nil {
				t.Fatal(err)
			}
			id := envelope.Task.ID
			if envelope.Type != endpoint.kind || !envelope.Task.WithActions || !envelope.Task.DetectInterfaces ||
				id == "" || store.channel != "emulator_channel_"+id {
				t.Fatalf("unexpected task %+v on %s", envelope, store.channel)
			}
			wantCalls := []string{"subscribe", "ack", "push", "receive", "close", "hgetall result_" + id}
			if !slices.Equal(store.calls, wantCalls) {
				t.Fatalf("calls = %v, want %v", store.calls, wantCalls)
			}
			var result struct{ Actions []struct{ Type string } }
			if err := json.Unmarshal(body, &result); err != nil || len(result.Actions) != 1 || result.Actions[0].Type != tc.want {
				t.Fatalf("%s version %q: want %s, got %s (%v)", endpoint.path, tc.header, tc.want, body, err)
			}
			if first != nil && !bytes.Equal(first, body) {
				t.Fatalf("responses differ for version %q: %s vs %s", tc.header, first, body)
			}
			first = body
		}
	}
}

func TestPushAndWaitClosesSubscriptionOnFailure(t *testing.T) {
	for _, tc := range []struct {
		fail string
		want []string
	}{
		{"ack", []string{"subscribe", "ack", "close"}},
		{"push", []string{"subscribe", "ack", "push", "close"}},
		{"receive", []string{"subscribe", "ack", "push", "receive", "close"}},
	} {
		store := &fakeStore{fail: tc.fail}
		api := emulatorAPI{store: store}
		if _, err := api.pushAndWait(t.Context(), "task", nil); err == nil || !slices.Equal(store.calls, tc.want) {
			t.Fatalf("%s: err=%v calls=%v, want error and %v", tc.fail, err, store.calls, tc.want)
		}
	}
}
