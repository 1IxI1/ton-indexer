package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestUniqueScanKeys(t *testing.T) {
	keys := []string{"a", "b", "a", "c", "b"}
	if got := uniqueScanKeys(keys); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("unexpected SCAN keys: %v", got)
	}
}

func TestKVMetadataPayload(t *testing.T) {
	address := "0:" + strings.Repeat("A", 64)
	key := prefix + address + ":nft_items:payload"
	payload := `{"address":"` + address + `","type":"nft_items","valid":null,"extra":{"n":9223372036854775809}}`
	for _, value := range []any{payload, []byte(payload)} {
		raw, err := kvMetadata(key, []any{value, nil, nil})
		if err != nil || string(raw) != payload {
			t.Fatalf("unmodified %T payload: %s, %v", value, raw, err)
		}
		raw, err = kvMetadata(key, []any{value, "1", "false"})
		if err != nil {
			t.Fatal(err)
		}
		var row map[string]json.RawMessage
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		if string(row["valid"]) != "null" || string(row["extra"]) != `{"n":9223372036854775809}` ||
			string(row["is_nsfw"]) != "true" || string(row["is_scam"]) != "false" {
			t.Fatalf("unexpected %T payload after merging flags: %s", value, raw)
		}
	}
	if _, err := kvMetadata(key, []any{nil, nil, nil}); err == nil {
		t.Fatal("missing source payload must fail the import")
	}
}

func BenchmarkKVMetadata(b *testing.B) {
	const size = 4096
	address := "0:" + strings.Repeat("A", 64)
	key := prefix + address + ":nft_items:payload"
	head := `{"address":"` + address + `","type":"nft_items","description":"`
	payload := head + strings.Repeat("x", size-len(head)-2) + `"}`
	for name, value := range map[string]any{"string": payload, "bytes": []byte(payload)} {
		b.Run(name, func(b *testing.B) {
			fields := []any{value, nil, nil}
			b.ReportAllocs()
			b.SetBytes(100 * size)
			for b.Loop() {
				for range 100 {
					if _, err := kvMetadata(key, fields); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
