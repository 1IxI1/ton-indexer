package index

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

type v2RunPayload struct {
	Address string `json:"address"`
	Method  string `json:"method"`
	Stack   []any  `json:"stack"`
}

func runGetMethodPayload(req models.V2RunGetMethodRequest, std bool) (string, v2RunPayload, error) {
	payload := v2RunPayload{Address: string(req.Address), Method: req.Method, Stack: make([]any, len(req.Stack))}
	if std {
		for i, entry := range req.Stack {
			switch entry.Type {
			case "num":
				// The standard endpoint requires a decimal string, including for
				// arguments supplied as JSON integers or signed hex strings.
				n, ok := stackInteger(fmt.Sprint(entry.Value))
				if !ok {
					return "", payload, fmt.Errorf("invalid stack integer: %v", entry.Value)
				}
				payload.Stack[i] = map[string]any{
					"@type":  "tvm.stackEntryNumber",
					"number": map[string]string{"@type": "tvm.numberDecimal", "number": n.String()},
				}
			case "cell", "slice":
				kind := "tvm.stackEntryCell"
				if entry.Type == "slice" {
					kind = "tvm.stackEntrySlice"
				}
				payload.Stack[i] = map[string]any{
					"@type":    kind,
					entry.Type: map[string]any{"@type": "tvm." + entry.Type, "bytes": entry.Value},
				}
			default:
				return "", payload, fmt.Errorf("unsupported stack parameter type: %s", entry.Type)
			}
		}
		return "/runGetMethodStd", payload, nil
	}

	for i, entry := range req.Stack {
		var kind string
		switch entry.Type {
		case "num":
			kind = "num"
		case "cell":
			kind = "tvm.Cell"
		case "slice":
			kind = "tvm.Slice"
		default:
			return "", payload, fmt.Errorf("unsupported stack parameter type: %s", entry.Type)
		}
		payload.Stack[i] = [2]any{kind, entry.Value}
	}
	return "/runGetMethod", payload, nil
}

func stackInteger(s string) (*big.Int, bool) {
	magnitude := strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	if strings.HasPrefix(magnitude, "0x") || strings.HasPrefix(magnitude, "0X") {
		return new(big.Int).SetString(s, 0)
	}
	// A leading zero in a decimal string does not denote octal.
	return new(big.Int).SetString(s, 10)
}

type v2RunResult struct {
	GasUsed  *int64       `json:"gas_used"`
	ExitCode *int64       `json:"exit_code"`
	Stack    []v2StackRow `json:"stack"`
}

// Standard results and nested entries are TVM objects. The legacy endpoint
// also returns top-level [type, value] pairs with an optional cell tree.
type v2StackRow struct{ value any }

func (row *v2StackRow) UnmarshalJSON(data []byte) error {
	if data[0] != '[' {
		return json.Unmarshal(data, &row.value)
	}
	var pair [2]legacyStackField
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	row.value = []any{pair[0].value, pair[1].value}
	return nil
}

type legacyStackField struct{ value any }

func (field *legacyStackField) UnmarshalJSON(data []byte) error {
	switch data[0] {
	case '{':
		// Skip "object" without materializing its recursive maps or copying
		// the entire cell into a RawMessage.
		var payload struct {
			Bytes    *string `json:"bytes"`
			Elements []any   `json:"elements"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return err
		}
		if payload.Bytes != nil {
			field.value = map[string]any{"bytes": *payload.Bytes}
		} else {
			field.value = map[string]any{"elements": payload.Elements}
		}
	case '"', 'n':
		return json.Unmarshal(data, &field.value)
	default:
		var n json.Number
		if err := json.Unmarshal(data, &n); err != nil {
			return err
		}
		field.value = n
	}
	return nil
}

func (res *v2RunResult) decode(std bool) (*models.V2RunGetMethodResult, error) {
	if res.GasUsed == nil || res.ExitCode == nil || res.Stack == nil {
		return nil, models.IndexError{Code: 501, Message: "incomplete api/v2 get-method result"}
	}
	stack := make([]any, len(res.Stack))
	for i, row := range res.Stack {
		entry, err := decodeStackEntry(row.value)
		if err != nil {
			return nil, models.IndexError{Code: 501, Message: fmt.Sprintf("failed to decode api/v2 stack: %s", err)}
		}
		// Legacy runGetMethod labels top-level slices as cells. Slices
		// inside tuples and lists keep their own type.
		if std && entry.Type == "slice" {
			entry.Type = "cell"
		}
		stack[i] = entry
	}
	return &models.V2RunGetMethodResult{GasUsed: *res.GasUsed, ExitCode: *res.ExitCode, Stack: stack}, nil
}

func DecodeStackEntry(stack any) (any, error) {
	entry, err := decodeStackEntry(stack)
	if err != nil {
		return nil, err
	}
	return entry, nil
}

func decodeStackEntry(stack any) (models.V2StackEntity, error) {
	var entry models.V2StackEntity
	var payload map[string]any
	switch val := stack.(type) {
	case []any:
		if len(val) != 2 {
			return entry, fmt.Errorf("invalid stack entry length: %d", len(val))
		}
		entry.Type, _ = val[0].(string)
		if entry.Type == "num" {
			entry.Value = val[1]
			return entry, nil
		}
		payload, _ = val[1].(map[string]any)
	case map[string]any:
		switch val["@type"] {
		case "tvm.stackEntryNumber":
			number, _ := val["number"].(map[string]any)
			decimal, _ := number["number"].(string)
			n, ok := new(big.Int).SetString(decimal, 10)
			if !ok {
				return entry, fmt.Errorf("failed to parse decimal %s", decimal)
			}
			return models.V2StackEntity{Type: "num", Value: fmt.Sprintf("%#x", n)}, nil
		case "tvm.stackEntryCell":
			entry.Type = "cell"
		case "tvm.stackEntrySlice":
			entry.Type = "slice"
		case "tvm.stackEntryTuple":
			entry.Type = "tuple"
		case "tvm.stackEntryList":
			entry.Type = "list"
		default:
			return entry, fmt.Errorf("unsupported stack entry type: %v", val["@type"])
		}
		payload, _ = val[entry.Type].(map[string]any)
	default:
		return entry, fmt.Errorf("failed to parse stack entry of type: %T", stack)
	}
	switch entry.Type {
	case "cell", "slice":
		boc, ok := payload["bytes"].(string)
		if !ok {
			return entry, fmt.Errorf("missing %s bytes", entry.Type)
		}
		entry.Value = boc
	case "tuple", "list":
		elements, err := DecodeStack(payload["elements"])
		if err != nil {
			return entry, err
		}
		entry.Value = elements
	default:
		return entry, fmt.Errorf("unsupported stack entry type: %s", entry.Type)
	}
	return entry, nil
}

func DecodeStack(stack any) (any, error) {
	rows, ok := stack.([]any)
	if !ok {
		return nil, fmt.Errorf("failed to decode top level stack of type %T", stack)
	}
	result := make([]any, len(rows))
	for i, row := range rows {
		entry, err := DecodeStackEntry(row)
		if err != nil {
			return nil, err
		}
		result[i] = entry
	}
	return result, nil
}
