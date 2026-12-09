package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cn-maul/rosetta-gateway/internal/store"
)

func callTargets(t *testing.T, h *UsageHandler, r *http.Request) usageTargetsResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	h.Targets(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out usageTargetsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}
	return out
}

// 同一 (公开模型, 上游, 实际模型) 的多条明细聚成一行：calls / ok / last_ts /
// last_ok_ts 四个数各取各的，不能被别的目标串味。
func TestUsageTargets_AggregatesByTriple(t *testing.T) {
	st := newTestStore(t)
	h := NewUsageHandler(st)

	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.Local).UnixMilli()
	// 同一目标：一次成功（较晚）+ 一次失败（更晚）。
	seedTimeseriesUsage(t, st, "r1", "alice", "k1", "flash", "p1", base, 100, 50, 900, 200, store.UsageStatusOK)
	seedTimeseriesUsage(t, st, "r2", "alice", "k1", "flash", "p1", base+2000, 10, 0, 50, 0, "error")
	// 另一个公开模型，不能并进上一行。
	seedTimeseriesUsage(t, st, "r3", "alice", "k1", "chat", "p2", base+1000, 20, 10, 300, 80, store.UsageStatusOK)

	resp := callTargets(t, h, asAdmin(httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/admin/api/usage/targets?from=%d&to=%d", base-1, base+10_000), nil)))

	if resp.Total != 2 || len(resp.Records) != 2 {
		t.Fatalf("records = %d total = %d, want 2: %+v", len(resp.Records), resp.Total, resp.Records)
	}
	var flash *usageTargetStat
	var chat *usageTargetStat
	for i := range resp.Records {
		switch resp.Records[i].PublicModel {
		case "flash":
			flash = &resp.Records[i]
		case "chat":
			chat = &resp.Records[i]
		}
	}
	if flash == nil || chat == nil {
		t.Fatalf("missing target rows: %+v", resp.Records)
	}
	if flash.Calls != 2 || flash.Ok != 1 {
		t.Errorf("flash calls/ok = %d/%d, want 2/1", flash.Calls, flash.Ok)
	}
	if flash.LastTs != base+2000 {
		t.Errorf("flash last_ts = %d, want %d", flash.LastTs, base+2000)
	}
	if flash.LastOkTs != base {
		t.Errorf("flash last_ok_ts = %d, want %d (failure must not move it)", flash.LastOkTs, base)
	}
	if chat.Calls != 1 || chat.Ok != 1 {
		t.Errorf("chat calls/ok = %d/%d, want 1/1", chat.Calls, chat.Ok)
	}
}

// 普通用户不能读全站上游维度的聚合。
func TestUsageTargets_AdminOnly(t *testing.T) {
	st := newTestStore(t)
	h := NewUsageHandler(st)
	rec := httptest.NewRecorder()
	h.Targets(rec, asUser(httptest.NewRequest(http.MethodGet, "/admin/api/usage/targets", nil), "u1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
}
