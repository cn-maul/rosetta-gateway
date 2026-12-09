package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 没接线（checker == nil）时必须 fail-closed，不能 panic。
//
// 生产路径一定注入 lifecycle.Manager，所以这条分支只会在装配错误时走到；
// 而健康探针上的 panic 表现为进程被反复杀掉重启，根因被淹在栈里。
func TestHealthzReadinessHandler_NilCheckerFailsClosed(t *testing.T) {
	handler := HealthzReadinessHandler(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var body struct {
		Status    string `json:"status"`
		ErrorCode string `json:"error_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v (%q)", err, rec.Body.String())
	}
	if body.Status != "unhealthy" || body.ErrorCode != "readiness_unavailable" {
		t.Fatalf("body = %+v, want status=unhealthy error_code=readiness_unavailable", body)
	}
}
