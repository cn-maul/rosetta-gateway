package admin

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// 2026-10-10 新增字段：调用历史要能区分流式/非流式。
//
// stream：首字时间在流式与非流式下含义完全不同，混在一列无法解读。

func seedHistoryRows(t *testing.T, st *store.Store) int64 {
	t.Helper()
	ctx := t.Context()
	if err := st.CreateAccessKey(ctx, &store.AccessKey{
		ID: "kA", KeyHash: "hashA", KeyPrefix: "sk-a", Name: "A", Enabled: true,
	}); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	ts := time.Now().UnixMilli()
	// 一条流式、一条非流式。
	rows := []struct {
		id     string
		stream bool
	}{
		{"s1", true},
		{"n1", false},
	}
	for _, r := range rows {
		if err := st.CreateUsageRecord(ctx, &store.UsageRecord{
			ID: r.id, Ts: ts, AccessKeyID: "kA", PublicModel: "code",
			ProviderID: "p1", UpstreamModel: "cn:glm", Stream: r.stream,
			TotalTokens: 100, Status: "ok", HTTPStatus: http.StatusOK,
			IngressProtocol: "chat", UsageState: "reported",
		}); err != nil {
			t.Fatalf("seed %s: %v", r.id, err)
		}
	}
	return ts
}

func TestUsage_History_ExposesStream(t *testing.T) {
	st := newScopeStore(t)
	ts := seedHistoryRows(t, st)
	h := NewUsageHandler(st)

	rec := httptest.NewRecorder()
	req := asAdmin(httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/admin/api/usage/history?from=0&to=%d&limit=100", ts+1), nil))
	h.History(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp usageHistoryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}
	if len(resp.Records) != 2 {
		t.Fatalf("records=%d, want 2", len(resp.Records))
	}

	byStream := map[bool]bool{}
	for _, r := range resp.Records {
		byStream[r.Stream] = true
	}
	// 流式与非流式两条都必须出现。
	if !byStream[true] {
		t.Error("流式记录缺失：stream=true")
	}
	if !byStream[false] {
		t.Error("非流式记录缺失：stream=false")
	}
}

// CSV 导出必须与页面表格同字段，否则拿出去的文件无法独立解读。
func TestUsage_ExportCSV_IncludesStream(t *testing.T) {
	st := newScopeStore(t)
	ts := seedHistoryRows(t, st)
	h := NewUsageHandler(st)

	rec := httptest.NewRecorder()
	req := asAdmin(httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/admin/api/usage/history.csv?from=0&to=%d", ts+1), nil))
	h.ExportCSV(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	header := strings.SplitN(body, "\n", 2)[0]
	if !strings.Contains(header, "stream") {
		t.Errorf("CSV 表头缺 %q 列：%s", "stream", header)
	}
	// 数据行也要有流式标记。
	if !strings.Contains(body, "true") || !strings.Contains(body, "false") {
		t.Errorf("CSV 数据行缺流式标记：%s", body)
	}
}

// TestUsage_ExportCSV_KeepsCostPlaceholder 钉住已移除的 cost 列仍占着原位置：
// 表头顺序不能变，数据行该列为空串，否则按列下标消费的旧模板会静默错位。
func TestUsage_ExportCSV_KeepsCostPlaceholder(t *testing.T) {
	st := newScopeStore(t)
	ts := seedHistoryRows(t, st)
	h := NewUsageHandler(st)

	rec := httptest.NewRecorder()
	req := asAdmin(httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/admin/api/usage/history.csv?from=0&to=%d", ts+1), nil))
	h.ExportCSV(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("解析 CSV: %v", err)
	}
	if len(rows) < 2 {
		t.Fatalf("CSV 只有 %d 行（至少要表头 + 数据）", len(rows))
	}
	header := rows[0]
	wantPrefix := []string{"ts", "public_model", "upstream_model", "key_name", "key_id",
		"total_tokens", "ttfb_ms", "latency_ms", "status", "stream", "cost",
		"output_tokens", "tps", "route_trace"}
	for i, want := range wantPrefix {
		if header[i] != want {
			t.Fatalf("CSV 第 %d 列 = %q, want %q（前 14 列下标不得变动）", i, header[i], want)
		}
	}
	for n, row := range rows[1:] {
		if len(row) != len(header) {
			t.Fatalf("数据行 %d 列数 = %d, want %d", n+1, len(row), len(header))
		}
		if row[10] != "" {
			t.Errorf("数据行 %d 的 cost 列 = %q, want 空串（该列保留占位）", n+1, row[10])
		}
	}
}
