package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// seedTimeseriesUsage 造一条明细用量。零值字段由 CreateUsageRecord 补。
func seedTimeseriesUsage(t *testing.T, st *store.Store, id, user, key, model, provider string,
	ts, tokens, out, latency, ttfb int64, status string) {
	t.Helper()
	if err := st.CreateUsageRecord(t.Context(), &store.UsageRecord{
		ID: id, Ts: ts, UserID: user, AccessKeyID: key,
		PublicModel: model, ProviderID: provider, UpstreamModel: model,
		IngressProtocol: "chat", InputTokens: tokens, OutputTokens: out,
		TotalTokens: tokens, Status: status, HTTPStatus: 200,
		UsageState: store.UsageStateReported, LatencyMs: latency, TTFBMs: ttfb,
	}); err != nil {
		t.Fatalf("create usage %s: %v", id, err)
	}
}

// callTimeseries 调一次时间序列端点并解出响应（要求 200）。
func callTimeseries(t *testing.T, h *UsageHandler, r *http.Request) usageTimeseriesResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	h.TimeSeries(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out usageTimeseriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}
	return out
}

func localDayOf(ts int64) string {
	return time.UnixMilli(ts).Format("2006-01-02")
}

func localHourOf(ts int64) string {
	return time.UnixMilli(ts).Format("2006-01-02 15")
}

// 日 × 模型：tokens / ok / err / 首字 / 速度口径，以及桶升序、桶内 tokens 降序。
func TestUsageTimeseries_DayByModel(t *testing.T) {
	st := newTestStore(t)
	h := NewUsageHandler(st)

	day1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	day2 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.Local)
	ts1 := day1.UnixMilli()
	ts2 := time.Date(2026, 12, 1, 11, 0, 0, 0, time.Local).UnixMilli()
	ts3 := day2.UnixMilli()

	seedTimeseriesUsage(t, st, "r1", "alice", "k1", "gpt-4o", "p1", ts1, 100, 50, 1000, 200, store.UsageStatusOK)
	seedTimeseriesUsage(t, st, "r2", "alice", "k1", "gpt-4o", "p1", ts2, 50, 0, 0, 0, "error")
	seedTimeseriesUsage(t, st, "r3", "alice", "k1", "claude", "p2", ts1, 30, 10, 500, 100, store.UsageStatusOK)
	seedTimeseriesUsage(t, st, "r4", "alice", "k1", "gpt-4o", "p1", ts3, 20, 10, 1000, 200, store.UsageStatusOK)

	resp := callTimeseries(t, h, asAdmin(httptest.NewRequest(http.MethodGet,
		"/admin/api/usage/timeseries?from=0&to=9999999999999&bucket=day&dim=model", nil)))

	if resp.Bucket != "day" || resp.Dimension != "model" {
		t.Fatalf("echo = %q/%q", resp.Bucket, resp.Dimension)
	}
	if resp.Total != 2 {
		t.Fatalf("total = %d, want 2 distinct buckets", resp.Total)
	}
	if len(resp.Records) != 3 {
		t.Fatalf("records = %d, want 3: %+v", len(resp.Records), resp.Records)
	}

	// 桶升序；同桶内 tokens 降序。
	if resp.Records[0].Bucket != localDayOf(ts1) || resp.Records[1].Bucket != localDayOf(ts1) ||
		resp.Records[2].Bucket != localDayOf(ts3) {
		t.Fatalf("bucket order wrong: %+v", resp.Records)
	}
	if resp.Records[0].ID != "gpt-4o" || resp.Records[1].ID != "claude" {
		t.Fatalf("in-bucket token order wrong: %+v", resp.Records)
	}

	gpt := resp.Records[0]
	if gpt.Count != 2 || gpt.Tokens != 150 || gpt.Ok != 1 || gpt.Err != 1 {
		t.Fatalf("gpt aggregate wrong: %+v", gpt)
	}
	if gpt.Name != "gpt-4o" {
		t.Fatalf("model name = %q", gpt.Name)
	}
	if gpt.NTtfb != 1 || gpt.AvgTtfbMs != 200 {
		t.Fatalf("ttfb wrong: %+v", gpt)
	}
	// tps 只算 ok：50 output / 1000ms → 50 token/s；错误行不参与分母。
	if gpt.Tps != 50 {
		t.Fatalf("tps = %v, want 50", gpt.Tps)
	}

	claude := resp.Records[1]
	if claude.Count != 1 || claude.Tokens != 30 || claude.Ok != 1 || claude.Err != 0 {
		t.Fatalf("claude aggregate wrong: %+v", claude)
	}
}

// 普通用户只能看到自己的行；用户维度的 name 来自 users.username。
func TestUsageTimeseries_UserScope(t *testing.T) {
	st := newTestStore(t)
	h := NewUsageHandler(st)
	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local).UnixMilli()

	for _, u := range []struct{ id, name string }{{"alice", "alice-name"}, {"bob", "bob-name"}} {
		if err := st.CreateUser(t.Context(), &store.User{
			ID: u.id, Username: u.name, PasswordHash: "x",
			Role: store.RoleUser, Status: store.UserStatusActive,
		}); err != nil {
			t.Fatalf("create user %s: %v", u.id, err)
		}
	}
	seedTimeseriesUsage(t, st, "a1", "alice", "ka", "gpt-4o", "p1", ts, 100, 50, 1000, 200, store.UsageStatusOK)
	seedTimeseriesUsage(t, st, "a2", "alice", "ka", "gpt-4o", "p1", ts, 50, 20, 500, 100, store.UsageStatusOK)
	seedTimeseriesUsage(t, st, "b1", "bob", "kb", "gpt-4o", "p1", ts, 900, 100, 1000, 200, store.UsageStatusOK)

	resp := callTimeseries(t, h, asUser(httptest.NewRequest(http.MethodGet,
		"/admin/api/usage/timeseries?from=0&to=9999999999999&bucket=day&dim=user", nil), "alice"))

	if len(resp.Records) != 1 {
		t.Fatalf("scope leaked rows: %+v", resp.Records)
	}
	row := resp.Records[0]
	if row.ID != "alice" || row.Name != "alice-name" {
		t.Fatalf("user row = %+v", row)
	}
	if row.Count != 2 || row.Tokens != 150 {
		t.Fatalf("scoped aggregate = %+v", row)
	}

	// admin 应看到两个用户。
	adminResp := callTimeseries(t, h, asAdmin(httptest.NewRequest(http.MethodGet,
		"/admin/api/usage/timeseries?from=0&to=9999999999999&bucket=day&dim=user", nil)))
	if len(adminResp.Records) != 2 {
		t.Fatalf("admin records = %d, want 2: %+v", len(adminResp.Records), adminResp.Records)
	}
}

// 小时桶格式与排序：桶升序，同桶 tokens 降序；count=COUNT(*)。
func TestUsageTimeseries_HourBucket(t *testing.T) {
	st := newTestStore(t)
	h := NewUsageHandler(st)

	hour9 := time.Date(2026, 12, 1, 9, 15, 0, 0, time.Local).UnixMilli()
	hour10a := time.Date(2026, 12, 1, 10, 5, 0, 0, time.Local).UnixMilli()
	hour10b := time.Date(2026, 12, 1, 10, 45, 0, 0, time.Local).UnixMilli()

	seedTimeseriesUsage(t, st, "h1", "alice", "k1", "small", "p1", hour10a, 10, 5, 1000, 100, store.UsageStatusOK)
	seedTimeseriesUsage(t, st, "h2", "alice", "k1", "big", "p1", hour10b, 40, 20, 1000, 100, store.UsageStatusOK)
	seedTimeseriesUsage(t, st, "h3", "alice", "k1", "small", "p1", hour9, 5, 2, 1000, 0, "error")

	resp := callTimeseries(t, h, asAdmin(httptest.NewRequest(http.MethodGet,
		"/admin/api/usage/timeseries?from=0&to=9999999999999&bucket=hour&dim=model", nil)))

	if len(resp.Records) != 3 {
		t.Fatalf("records = %d, want 3: %+v", len(resp.Records), resp.Records)
	}
	if resp.Records[0].Bucket != localHourOf(hour9) {
		t.Fatalf("first bucket = %q, want %q", resp.Records[0].Bucket, localHourOf(hour9))
	}
	if resp.Records[1].Bucket != localHourOf(hour10a) || resp.Records[2].Bucket != localHourOf(hour10b) {
		t.Fatalf("hour order wrong: %+v", resp.Records)
	}
	// 同一个 10 点桶内：big(40) 在 small(10) 之前。
	if resp.Records[1].ID != "big" || resp.Records[2].ID != "small" {
		t.Fatalf("in-bucket token order wrong: %+v", resp.Records)
	}
	if resp.Records[1].Bucket != "2026-12-01 10" {
		t.Fatalf("hour bucket format = %q", resp.Records[1].Bucket)
	}
	if resp.Total != 2 {
		t.Fatalf("total = %d, want 2 distinct hours", resp.Total)
	}
}

// 非法 bucket / dim 必须 400，而不是静默回落到默认值。
func TestUsageTimeseries_RejectsInvalidParams(t *testing.T) {
	st := newTestStore(t)
	h := NewUsageHandler(st)

	cases := []string{
		"/admin/api/usage/timeseries?bucket=week&dim=model",
		"/admin/api/usage/timeseries?bucket=day&dim=foo",
	}
	for _, target := range cases {
		t.Run(target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.TimeSeries(rec, asAdmin(httptest.NewRequest(http.MethodGet, target, nil)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}
