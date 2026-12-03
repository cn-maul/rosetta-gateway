package main

// Package-local test scaffolding. Nothing here is compiled into the gateway
// binary: production startup goes straight through gatewayapp.Run.

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/api"
	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/ratelimit"
	"github.com/cn-maul/rosetta-gateway/internal/runtime"
	"github.com/cn-maul/rosetta-gateway/internal/server"
	"github.com/cn-maul/rosetta-gateway/internal/snapshot"
	"github.com/cn-maul/rosetta-gateway/internal/store"
	"github.com/cn-maul/rosetta-gateway/internal/upstream"
	"github.com/cn-maul/rosetta-gateway/internal/usage"
	"github.com/cn-maul/rosetta-gateway/internal/userauth"
)

type runtimeReloader = runtime.Reloader

type usageRecorder = usage.Recorder

const (
	usageStatusOK  = usage.StatusOK
	usageQueueSize = usage.QueueSize
)

func newUsageRecorder(db *store.Store, logger *slog.Logger) *usageRecorder {
	return usage.New(usage.Config{
		DB:     db,
		Logger: logger,
	})
}

// priceRoute is a no-op: pricing and cost accounting were removed with billing.
// Kept so routing-fixture call sites stay unchanged.
func priceRoute(_ *testing.T, _ *store.Store, _, _ string, _, _ float64) {}

// discardLogger is a silent logger for harnesses that assert on data, not logs.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeCountingGood returns an upstream that counts hits and replies with a
// normal chat completion.
func fakeCountingGood(hits *int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","object":"chat.completion","created":0,
			"model":"good-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
	}))
}

// postChatWithID sends a non-streaming chat request through the real
// middleware so the request gets a production-style request_id.
func postChatWithID(h http.HandlerFunc, model string) *httptest.ResponseRecorder {
	return postStreamWithID(h, model, false)
}

// postStreamWithID is postChatWithID with a stream switch.
func postStreamWithID(h http.HandlerFunc, model string, stream bool) *httptest.ResponseRecorder {
	streamOpt := ""
	if stream {
		streamOpt = `,"stream_options":{"include_usage":true}`
	}
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],` +
		`"stream":` + strconv.FormatBool(stream) + streamOpt + `}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testAccessKey)
	rec := httptest.NewRecorder()
	wrapped := server.Middleware(h, discardLogger())
	wrapped.ServeHTTP(rec, req)
	return rec
}

// pricedHarness builds the standard good-upstream harness, optionally with a
// role override. Pricing no longer exists, so the price arguments are ignored.
func pricedHarness(t *testing.T, role string, _, _ float64) (http.HandlerFunc, *store.Store) {
	t.Helper()
	h, db := goodHarness(t)
	if role != "" {
		users := snapshot.Get().UsersByID
		if u := users[testUserID]; u != nil {
			u.Role = role
		}
	}
	return h, db
}

// openTestStore 开一个临时库并登记关闭。日志丢弃：这些用例断言的是数据，
// 不是日志；需要看见 DB 报错的用例（如 bootstrap）自己保留 stderr logger。
func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(t.TempDir()+"/gw.db", discardLogger())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// newDiscardApp 组一个只关心路由/管理面形状的 app：临时库、丢弃日志，
// 空的 pool 与限流器。数据面语义由 handleIngress 侧用例覆盖。
func newDiscardApp(t *testing.T) (*gatewayApp, *store.Store) {
	t.Helper()
	db := openTestStore(t)
	return buildApp(routeDeps{
		db: db, cfg: config.Default(), logger: discardLogger(),
		pool: upstream.NewPool(discardLogger()), rateLimiter: ratelimit.New(),
		usage: newUsageRecorder(db, discardLogger()),
	}), db
}

// routeDeps is the package-local compatibility shape used by the existing
// end-to-end tests. The production assembler is owned by internal/api.
type routeDeps struct {
	db          *store.Store
	cfg         *config.Config
	logger      *slog.Logger
	masterKey   []byte
	pool        *upstream.Pool
	reloader    *runtime.Reloader
	sessionMgr  *userauth.Manager
	rateLimiter *ratelimit.Limiter
	usage       *usageRecorder
}

type gatewayApp = api.App
type registeredRoute = api.Route

func buildApp(d routeDeps) *gatewayApp {
	return api.BuildApp(toAPIDeps(d))
}

func toAPIDeps(d routeDeps) api.Deps {
	return api.Deps{
		DB:          d.db,
		Config:      d.cfg,
		Logger:      d.logger,
		MasterKey:   d.masterKey,
		Pool:        d.pool,
		Reloader:    d.reloader,
		SessionMgr:  d.sessionMgr,
		RateLimiter: d.rateLimiter,
		Usage:       d.usage,
	}
}
