package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/cn-maul/rosetta-gateway/internal/lifecycle"
)

// HealthzReadinessHandler projects the lifecycle-owned readiness result.
func HealthzReadinessHandler(checker lifecycle.Checker, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// checker 为 nil 只可能来自「调用方没接线」的装配错误：生产路径
		// （gatewayapp/run.go）一定注入 lifecycle.Manager。这里仍然显式
		// 兜底，因为裸接口调用会 panic，而 panic 发生在健康探针上时，
		// 表现出来是进程被反复杀掉重启，根因却被淹在栈里。
		// 用 fail-closed 的 503 代替：不能假装健康。
		if checker == nil {
			if logger != nil {
				logger.Error("healthz: lifecycle checker not wired")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":     "unhealthy",
				"error_code": "readiness_unavailable",
			})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		ready := checker.Readiness(ctx)
		body := map[string]any{
			"status": ready.Status,
			"checks": map[string]string{
				"database":  string(ready.Database),
				"runtime":   string(ready.Runtime),
				"bootstrap": string(ready.Bootstrap),
			},
		}
		if ready.ErrorCode != "" {
			body["error_code"] = ready.ErrorCode
			if ready.Database == lifecycle.DimensionFailed {
				logger.Error("healthz: database ping failed", "error_code", ready.ErrorCode)
			}
		}
		code := http.StatusOK
		if ready.Status != "ok" {
			code = http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
}
