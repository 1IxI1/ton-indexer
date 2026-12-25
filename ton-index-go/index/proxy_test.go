package index

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

func TestV2HTTPClientHasBoundedConnectionPool(t *testing.T) {
	client := newV2HTTPClient()
	if client.MaxConnsPerHost != v2MaxConnections {
		t.Fatalf("connection limit = %d, want %d", client.MaxConnsPerHost, v2MaxConnections)
	}
	if client.MaxConnWaitTimeout != v2ConnectionWaitLimit {
		t.Fatalf("connection wait limit = %s, want %s", client.MaxConnWaitTimeout, v2ConnectionWaitLimit)
	}
}

func serveV2(t *testing.T, handler fasthttp.RequestHandler) *atomic.Int32 {
	t.Helper()
	var openedConnections atomic.Int32
	listener := fasthttputil.NewInmemoryListener()
	server := &fasthttp.Server{Handler: handler}
	serverStopped := make(chan struct{})
	go func() {
		_ = server.Serve(listener)
		close(serverStopped)
	}()

	client := newV2HTTPClient()
	client.Dial = func(string) (net.Conn, error) {
		openedConnections.Add(1)
		return listener.Dial()
	}
	previous := v2HTTPClient
	v2HTTPClient = client
	t.Cleanup(func() {
		v2HTTPClient = previous
		client.CloseIdleConnections()
		_ = listener.Close()
		<-serverStopped
	})
	return &openedConnections
}

func TestV2HTTPClientReusesConnection(t *testing.T) {
	openedConnections := serveV2(t, func(ctx *fasthttp.RequestCtx) {
		switch string(ctx.Path()) {
		case "/getAddressInformation":
			ctx.SetBodyString(`{"ok":true,"result":{"balance":9007199254740993,"code":"first","last_transaction_id":{"lt":"123","hash":"abc"},"state":"active"}}`)
		case "/getWalletInformation":
			ctx.SetBodyString(`{"ok":true,"result":{"balance":"9007199254740994","wallet":true,"wallet_type":"second","seqno":0,"account_state":"active"}}`)
		}
	})
	settings := models.RequestSettings{V2Endpoint: "http://api-v2.test", Timeout: time.Second}
	first, err := GetV2AddressInformation(models.V2AccountRequest{}, settings)
	if err != nil {
		t.Fatal(err)
	}
	second, err := GetV2WalletInformation(models.V2AccountRequest{}, settings)
	if err != nil {
		t.Fatal(err)
	}
	// Both values must survive reuse of the response and its body buffer.
	if first.Balance != "9007199254740993" || first.Code == nil || *first.Code != "first" ||
		first.LastTransactionHash == nil || *first.LastTransactionHash != "abc" || first.Data != nil {
		t.Fatalf("first response: %+v", first)
	}
	if second.Balance != "9007199254740994" || second.WalletType == nil || *second.WalletType != "second" ||
		second.Seqno == nil || *second.Seqno != 0 {
		t.Fatalf("second response: %+v", second)
	}
	if got := openedConnections.Load(); got != 1 {
		t.Fatalf("opened %d connections for two sequential requests, want 1", got)
	}
}

func TestV2RequestExpiredBeforeSend(t *testing.T) {
	err := executeV2Request(nil, fasthttp.MethodPost, "http://api-v2.test", nil, time.Now().Add(-time.Second), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired request: %v", err)
	}
}

func TestV2MessageAndFeeResults(t *testing.T) {
	serveV2(t, func(ctx *fasthttp.RequestCtx) {
		switch string(ctx.Path()) {
		case "/sendBocReturnHash":
			ctx.SetBodyString(`{"ok":true,"result":{"hash":"first","hash_norm":"second"}}`)
		case "/estimateFee":
			ctx.SetBodyString(`{"ok":true,"result":{"source_fees":{"gas_fee":9007199254740993},"destination_fees":[{"storage_fee":7}]}}`)
		}
	})
	settings := models.RequestSettings{V2Endpoint: "http://api-v2.test", Timeout: time.Second}
	message, err := PostMessage(models.V2SendMessageRequest{BOC: "abc"}, settings)
	if err != nil || message.MessageHash == nil || *message.MessageHash != "first" ||
		message.MessageHashNorm == nil || *message.MessageHashNorm != "second" {
		t.Fatalf("message result: %+v, %v", message, err)
	}
	fee, err := PostEstimateFee(models.V2EstimateFeeRequest{}, settings)
	if err != nil || fee.SourceFees.GasFee != 9007199254740993 ||
		len(fee.DestinationFees) != 1 || fee.DestinationFees[0].StorageFee != 7 {
		t.Fatalf("fee result: %+v, %v", fee, err)
	}
}

func TestV2ErrorCodes(t *testing.T) {
	serveV2(t, func(ctx *fasthttp.RequestCtx) {
		ctx.SetBodyString(`{"ok":false,"error":"failed","code":422}`)
	})
	settings := models.RequestSettings{V2Endpoint: "http://api-v2.test", Timeout: time.Second}
	for path, want := range map[string]int{
		"/getAddressInformation": 500, "/getWalletInformation": 500, "/runGetMethod": 500,
		"/runGetMethodStd": 500, "/estimateFee": 422, "/sendBocReturnHash": 422,
	} {
		_, err := doV2Request[struct{}](settings, path, nil, nil)
		if err != (models.IndexError{Code: want, Message: "failed"}) {
			t.Errorf("%s: unexpected error: %#v", path, err)
		}
	}
}

const nestedStack = `{"elements":[{"@type":"tvm.stackEntrySlice","slice":{"bytes":"nested"}},{"@type":"tvm.stackEntryList","list":{"elements":[{"@type":"tvm.stackEntryNumber","number":{"number":"-42"}}]}}]}`

const legacyRunResult = `{"ok":true,"result":{"gas_used":123,"exit_code":0,"stack":[
	["num","0x20000000000001"],["num","-0x1"],["cell",{"bytes":"cell","object":{"data":{"len":8,"b64":"AA=="},"refs":[]}}],
	["cell",{"bytes":"slice","object":{"data":{"len":0,"b64":""},"refs":[]}}],["tuple",` + nestedStack + `]]}}`

const stdRunResult = `{"ok":true,"result":{"gas_used":123,"exit_code":0,"stack":[
	{"@type":"tvm.stackEntryNumber","number":{"@type":"tvm.numberDecimal","number":"9007199254740993"}},
	{"@type":"tvm.stackEntryNumber","number":{"@type":"tvm.numberDecimal","number":"-1"}},
	{"@type":"tvm.stackEntryCell","cell":{"@type":"tvm.cell","bytes":"cell"}},
	{"@type":"tvm.stackEntrySlice","slice":{"@type":"tvm.slice","bytes":"slice"}},
	{"@type":"tvm.stackEntryTuple","tuple":` + nestedStack + `}]}}`

func TestRunGetMethodFormats(t *testing.T) {
	app := fiber.New()
	c := app.AcquireCtx(&fasthttp.RequestCtx{})
	defer app.ReleaseCtx(c)
	c.Request().Header.SetContentType("application/json")
	c.Request().SetBodyString(`{"address":"address","method":"getter","stack":[
		{"type":"num","value":9007199254740993},{"type":"num","value":"09007199254740993"},
		{"type":"num","value":"0x20000000000001"},{"type":"num","value":"-0x1"},
		{"type":"cell","value":"cell"},{"type":"slice","value":"slice"}]}`)
	var req models.V2RunGetMethodRequest
	if err := c.BodyParser(&req); err != nil {
		t.Fatal(err)
	}

	const wantStack = `[["num",9007199254740993],["num","09007199254740993"],["num","0x20000000000001"],["num","-0x1"],["tvm.Cell","cell"],["tvm.Slice","slice"]]`
	const wantResult = `{"gas_used":123,"exit_code":0,"stack":[{"type":"num","value":"0x20000000000001"},{"type":"num","value":"-0x1"},{"type":"cell","value":"cell"},{"type":"cell","value":"slice"},{"type":"tuple","value":[{"type":"slice","value":"nested"},{"type":"list","value":[{"type":"num","value":"-0x2a"}]}]}]}`
	var legacyCalls, stdCalls atomic.Int32
	serveV2(t, func(ctx *fasthttp.RequestCtx) {
		var payload struct {
			Address string          `json:"address"`
			Method  string          `json:"method"`
			Stack   json.RawMessage `json:"stack"`
		}
		if err := json.Unmarshal(ctx.PostBody(), &payload); err != nil || payload.Method != "getter" || payload.Address != "address" {
			t.Errorf("bad v2 request %q: %v", ctx.PostBody(), err)
		}
		switch string(ctx.Path()) {
		case "/api/v2/runGetMethod":
			legacyCalls.Add(1)
			if string(payload.Stack) != wantStack {
				t.Errorf("legacy arguments: %s", payload.Stack)
			}
			ctx.SetBodyString(legacyRunResult)
		case "/api/v2/runGetMethodStd":
			stdCalls.Add(1)
			var stack []any
			if err := json.Unmarshal(payload.Stack, &stack); err != nil {
				t.Error(err)
			}
			want := []string{"0x20000000000001", "0x20000000000001", "0x20000000000001", "-0x1", "cell", "slice"}
			if len(stack) != len(want) {
				t.Errorf("standard arguments: %s", payload.Stack)
			} else {
				for i, item := range stack {
					entry, err := decodeStackEntry(item)
					if err != nil || entry.Type != req.Stack[i].Type || entry.Value != want[i] {
						t.Errorf("standard argument %d: %+v, %v", i, entry, err)
					}
				}
			}
			ctx.SetBodyString(stdRunResult)
		default:
			t.Errorf("unexpected path: %s", ctx.Path())
		}
	})
	for _, std := range []bool{false, true} {
		settings := models.RequestSettings{V2Endpoint: "http://api-v2.test/api/v2", V2RunGetMethodStd: std, Timeout: time.Second}
		result, err := PostRunGetMethod(req, settings)
		if err != nil {
			t.Fatal(err)
		}
		if data, err := json.Marshal(result); err != nil || string(data) != wantResult {
			t.Fatalf("std=%t result: %s, %v", std, data, err)
		}
	}
	if legacyCalls.Load() != 1 || stdCalls.Load() != 1 {
		t.Fatalf("expected one request per endpoint, got legacy=%d std=%d", legacyCalls.Load(), stdCalls.Load())
	}
}

func BenchmarkRunGetMethodResponse(b *testing.B) {
	// The same BOC with and without the legacy expansion of the cell tree.
	boc := strings.Repeat("ABCD", 2048)
	legacy := strings.Replace(legacyRunResult, `"bytes":"cell"`, `"bytes":"`+boc+`"`, 1)
	legacy = strings.Replace(legacy, `"b64":"AA=="`, `"b64":"`+boc+`"`, 1)
	std := strings.Replace(stdRunResult, `"bytes":"cell"`, `"bytes":"`+boc+`"`, 1)
	for _, tc := range []struct {
		name          string
		body          string
		copyBody, std bool
	}{
		{"legacy/copy", legacy, true, false},
		{"legacy/in-place", legacy, false, false},
		{"std/in-place", std, false, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(tc.body)
			b.ReportAllocs()
			for b.Loop() {
				input := body
				if tc.copyBody {
					input = append([]byte(nil), body...)
				}
				var response v2Response[v2RunResult]
				if err := json.Unmarshal(input, &response); err != nil {
					b.Fatal(err)
				}
				if _, err := response.Result.decode(tc.std); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(body)), "response-B")
		})
	}
}
