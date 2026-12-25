package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/valyala/fasthttp"
)

func TestRequestTimeoutIsSeparateFromQueryTimeout(t *testing.T) {
	app := fiber.New()
	cfg := Settings{Request: models.RequestSettings{Timeout: 50 * time.Millisecond}}
	for _, tc := range []struct {
		header, query string
		budget        time.Duration
	}{
		{"100", "500", 100 * time.Millisecond},
		{"", "175", 175 * time.Millisecond},
		{"5000", "", 3 * time.Second},
		{"", "", 0},
		{"-1", "", 0},
	} {
		var raw fasthttp.RequestCtx
		raw.Request.SetRequestURI("/api/v3/traces?x_timeout=" + tc.query)
		if tc.header != "" {
			raw.Request.Header.Set("X-Timeout", tc.header)
		}
		c := app.AcquireCtx(&raw)
		start := time.Now()
		req := GetRequestSettings(c, &cfg)
		end := time.Now()
		app.ReleaseCtx(c)
		if req.Timeout != cfg.Request.Timeout || !cfg.Request.Deadline.IsZero() {
			t.Fatal("request budget changed the query limit or leaked into shared settings")
		}
		if tc.budget == 0 {
			if !req.Deadline.IsZero() {
				t.Errorf("unexpected deadline for %+v", tc)
			}
		} else if req.Deadline.Before(start.Add(tc.budget)) || req.Deadline.After(end.Add(tc.budget)) {
			t.Errorf("wrong deadline %v for %+v", req.Deadline, tc)
		}
	}
}

func TestPendingAndConfirmedImageURLs(t *testing.T) {
	previous := settings.ImgProxyBaseUrl
	settings.ImgProxyBaseUrl = "https://images.example.test/previews"
	t.Cleanup(func() { settings.ImgProxyBaseUrl = previous })
	app := fiber.New()
	const absolute = "https://cdn.example.test/token.png"
	image := "ipfs://token"
	for _, path := range []string{"pendingTraces", "traces", "pendingActions", "actions", "events"} {
		var raw fasthttp.RequestCtx
		raw.Request.SetRequestURI("/api/v3/" + path)
		c := app.AcquireCtx(&raw)
		metadata := models.Metadata{"token": {TokenInfo: []models.TokenInfo{{
			Image: &image,
			Extra: map[string]any{"_image_small": "/token.png", "_image_medium": absolute},
		}}}}
		var err error
		switch path {
		case "pendingActions", "actions":
			err = sendActionsResponse(c, models.ActionsResponse{Metadata: metadata})
		default:
			err = sendTracesResponse(c, models.TracesResponse{Metadata: metadata})
		}
		if err != nil {
			t.Fatal(err)
		}
		var result struct{ Metadata models.Metadata }
		if err := json.Unmarshal(c.Response().Body(), &result); err != nil {
			t.Fatal(err)
		}
		app.ReleaseCtx(c)
		info := result.Metadata["token"].TokenInfo
		if len(info) != 1 || info[0].Extra["_image_small"] != "https://images.example.test/previews/token.png" ||
			info[0].Extra["_image_medium"] != absolute {
			t.Errorf("%s: unexpected token metadata: %+v", path, info)
		}
	}
}
