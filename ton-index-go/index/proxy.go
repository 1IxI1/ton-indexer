package index

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/valyala/fasthttp"
)

const (
	v2MaxConnections      = 256
	v2ConnectionWaitLimit = 3 * time.Second
	v2IdleConnectionLimit = 30 * time.Second
)

var v2HTTPClient = newV2HTTPClient()

func newV2HTTPClient() *fasthttp.Client {
	return &fasthttp.Client{
		MaxConnsPerHost:     v2MaxConnections,
		MaxConnWaitTimeout:  v2ConnectionWaitLimit,
		MaxIdleConnDuration: v2IdleConnectionLimit,
	}
}

func executeV2Request(client *fasthttp.Client, method, requestURL string, requestBody []byte, deadline time.Time, dst any) error {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.Header.SetMethod(method)
	req.SetRequestURI(requestURL)
	if requestBody != nil {
		req.Header.SetContentType("application/json")
		req.SetBodyRaw(requestBody)
	}

	var err error
	if deadline.IsZero() {
		err = client.Do(req, resp)
	} else if time.Until(deadline) <= 0 {
		return context.DeadlineExceeded
	} else {
		err = client.DoDeadline(req, resp, deadline)
	}
	if err != nil {
		return err
	}

	// The body belongs to fasthttp. Finish decoding before returning it to the pool.
	return json.Unmarshal(resp.Body(), dst)
}

type v2Response[T any] struct {
	OK     bool `json:"ok"`
	Result *T   `json:"result"`
	Error  any  `json:"error"`
	Code   int  `json:"code"`
}

func doV2Request[T any](settings models.RequestSettings, path string, params url.Values, payload any) (*T, error) {
	if settings.V2Endpoint == "" {
		return nil, models.IndexError{Code: 500, Message: "ton-http-api endpoint is not specified"}
	}
	endpoint, err := url.Parse(settings.V2Endpoint)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	endpoint.Path += path
	if params == nil {
		params = url.Values{}
	}
	if settings.V2ApiKey != "" {
		params.Set("api_key", settings.V2ApiKey)
	}
	endpoint.RawQuery = params.Encode()

	method := fasthttp.MethodGet
	var body []byte
	if payload != nil {
		method = fasthttp.MethodPost
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, models.IndexError{Code: 500, Message: fmt.Sprintf("failed to send request: %s", err)}
		}
	}
	var response v2Response[T]
	if err := executeV2Request(v2HTTPClient, method, endpoint.String(), body, settings.OperationDeadline(), &response); err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	if !response.OK {
		// Only these methods expose the upstream error code in API v3.
		code := 500
		if (path == "/sendBocReturnHash" || path == "/estimateFee") && response.Code != 0 {
			code = response.Code
		}
		return nil, models.IndexError{Code: code, Message: fmt.Sprint(response.Error)}
	}
	if response.Result == nil {
		return nil, models.IndexError{Code: 500, Message: "missing api/v2 result"}
	}
	return response.Result, nil
}

type v2LastTransaction struct {
	Lt   string `json:"lt"`
	Hash string `json:"hash"`
}

// API v2 can return the same balance as a JSON integer or a decimal string.
type v2AddressInfo struct {
	Balance         json.Number       `json:"balance"`
	Code            string            `json:"code"`
	Data            string            `json:"data"`
	LastTransaction v2LastTransaction `json:"last_transaction_id"`
	FrozenHash      string            `json:"frozen_hash"`
	State           string            `json:"state"`
}

func optionalV2String(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func GetV2AddressInformation(req models.V2AccountRequest, settings models.RequestSettings) (*models.V2AddressInformation, error) {
	params := url.Values{"address": {string(req.AccountAddress)}}
	res, err := doV2Request[v2AddressInfo](settings, "/getAddressInformation", params, nil)
	if err != nil {
		return nil, err
	}
	if res.Balance == "" {
		return nil, models.IndexError{Code: 500, Message: "missing api/v2 balance"}
	}
	return &models.V2AddressInformation{
		Balance:             res.Balance.String(),
		Code:                optionalV2String(res.Code),
		Data:                optionalV2String(res.Data),
		LastTransactionLt:   optionalV2String(res.LastTransaction.Lt),
		LastTransactionHash: optionalV2String(res.LastTransaction.Hash),
		FrozenHash:          optionalV2String(res.FrozenHash),
		Status:              res.State,
	}, nil
}

type v2WalletInfo struct {
	Wallet          bool              `json:"wallet"`
	AccountState    string            `json:"account_state"`
	Balance         json.Number       `json:"balance"`
	WalletType      string            `json:"wallet_type"`
	WalletID        *int64            `json:"wallet_id"`
	Seqno           *int64            `json:"seqno"`
	LastTransaction v2LastTransaction `json:"last_transaction_id"`
}

func GetV2WalletInformation(req models.V2AccountRequest, settings models.RequestSettings) (*models.V2WalletInformation, error) {
	params := url.Values{"address": {string(req.AccountAddress)}}
	res, err := doV2Request[v2WalletInfo](settings, "/getWalletInformation", params, nil)
	if err != nil {
		return nil, err
	}
	if !res.Wallet && res.AccountState != "uninitialized" {
		return nil, models.IndexError{Code: 409, Message: "not a wallet"}
	}
	if res.Balance == "" {
		return nil, models.IndexError{Code: 500, Message: "missing api/v2 balance"}
	}
	return &models.V2WalletInformation{
		Balance:             res.Balance.String(),
		WalletType:          optionalV2String(res.WalletType),
		WalletId:            res.WalletID,
		Seqno:               res.Seqno,
		LastTransactionLt:   res.LastTransaction.Lt,
		LastTransactionHash: res.LastTransaction.Hash,
		Status:              res.AccountState,
	}, nil
}

func PostMessage(req models.V2SendMessageRequest, settings models.RequestSettings) (*models.V2SendMessageResult, error) {
	type hashes struct {
		Hash     *models.HashType `json:"hash"`
		HashNorm *models.HashType `json:"hash_norm"`
	}
	res, err := doV2Request[hashes](settings, "/sendBocReturnHash", nil, req)
	if err != nil {
		return nil, err
	}
	if res.Hash == nil {
		return nil, models.IndexError{Code: 500, Message: "missing api/v2 message hash"}
	}
	return &models.V2SendMessageResult{MessageHash: res.Hash, MessageHashNorm: res.HashNorm}, nil
}

func PostEstimateFee(req models.V2EstimateFeeRequest, settings models.RequestSettings) (*models.V2EstimateFeeResult, error) {
	return doV2Request[models.V2EstimateFeeResult](settings, "/estimateFee", nil, req)
}

func PostRunGetMethod(req models.V2RunGetMethodRequest, settings models.RequestSettings) (*models.V2RunGetMethodResult, error) {
	path, payload, err := runGetMethodPayload(req, settings.V2RunGetMethodStd)
	if err != nil {
		return nil, models.IndexError{Code: 500, Message: err.Error()}
	}
	res, err := doV2Request[v2RunResult](settings, path, nil, payload)
	if err != nil {
		return nil, err
	}
	return res.decode(settings.V2RunGetMethodStd)
}
