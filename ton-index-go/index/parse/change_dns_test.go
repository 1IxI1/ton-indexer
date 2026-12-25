package parse

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func TestParseRawActionChangeDNSValue(t *testing.T) {
	str := func(s string) *string { return &s }

	tests := []struct {
		name   string
		schema *string
		value  *string
		want   models.ActionDetailsChangeDnsValue
	}{
		{
			name:   "DNSText",
			schema: str("DNSText"),
			value:  str("example text"),
			want:   models.ActionDetailsChangeDnsValue{SumType: str("DNSText"), DnsText: str("example text")},
		},
		{
			name:   "DNSStorageAddress",
			schema: str("DNSStorageAddress"),
			value:  str("ab01"),
			want:   models.ActionDetailsChangeDnsValue{SumType: str("DNSStorageAddress"), DnsStorageAddress: str("ab01")},
		},
		{
			name:   "DNSSmcAddress",
			schema: str("DNSSmcAddress"),
			value:  str("0:1111"),
			want:   models.ActionDetailsChangeDnsValue{SumType: str("DNSSmcAddress"), DnsSmcAddress: str("0:1111")},
		},
		{
			name:   "DNSAdnlAddress",
			schema: str("DNSAdnlAddress"),
			value:  str("cd02"),
			want:   models.ActionDetailsChangeDnsValue{SumType: str("DNSAdnlAddress"), DnsAdnlAddress: str("cd02")},
		},
		{
			name:   "DNSNextResolver",
			schema: str("DNSNextResolver"),
			value:  str("0:2222"),
			want:   models.ActionDetailsChangeDnsValue{SumType: str("DNSNextResolver"), DnsNextResolverAddress: str("0:2222")},
		},
		{
			name: "nil schema",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			act, err := ParseRawAction(&models.RawAction{
				Type:                       "change_dns",
				ChangeDNSRecordValueSchema: tt.schema,
				ChangeDNSRecordValue:       tt.value,
			})
			if err != nil {
				t.Fatalf("ParseRawAction returned error: %v", err)
			}
			details, ok := act.Details.(*models.ActionDetailsChangeDns)
			if !ok {
				t.Fatalf("act.Details has type %T, want *models.ActionDetailsChangeDns", act.Details)
			}
			if !reflect.DeepEqual(details.Value, tt.want) {
				gotJSON, _ := json.Marshal(details.Value)
				wantJSON, _ := json.Marshal(tt.want)
				t.Fatalf("value = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

func TestChangeDNSValueJSON(t *testing.T) {
	for _, tc := range []struct{ schema, text, storage string }{
		{"DNSText", `"abcd"`, `null`},
		{"DNSStorageAddress", `null`, `"abcd"`},
	} {
		payload, err := EncodeCompactForTest(map[string]any{"value_schema": tc.schema, "record_value": "abcd"})
		if err != nil {
			t.Fatal(err)
		}
		compact := models.RawAction{Type: "change_dns"}
		if err := DecodeActionPayload(payload, &compact); err != nil {
			t.Fatal(err)
		}
		for name, raw := range map[string]*models.RawAction{
			"compact": &compact,
			"direct":  {Type: "change_dns", ChangeDNSRecordValueSchema: &tc.schema, ChangeDNSRecordValue: new("abcd")},
		} {
			t.Run(tc.schema+"/"+name, func(t *testing.T) {
				action, err := ParseRawAction(raw)
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(action.Details)
				if err != nil {
					t.Fatal(err)
				}
				var details struct {
					Value map[string]json.RawMessage `json:"value"`
				}
				if err := json.Unmarshal(data, &details); err != nil {
					t.Fatal(err)
				}
				if string(details.Value["dns_text"]) != tc.text || string(details.Value["dns_storage_address"]) != tc.storage {
					t.Errorf("unexpected DNS value: %s", data)
				}
			})
		}
	}
}
