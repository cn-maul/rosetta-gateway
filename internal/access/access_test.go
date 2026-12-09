package access

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/identity"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

func gate(t *testing.T, method, path, pattern string, u *store.User) (int, bool) {
	t.Helper()
	reached := false
	mux := http.NewServeMux()
	mux.HandleFunc(method+" "+pattern, func(http.ResponseWriter, *http.Request) {})

	req := httptest.NewRequest(method, path, nil)
	if u != nil {
		req = req.WithContext(identity.WithUser(req.Context(), u))
	}
	rec := httptest.NewRecorder()
	AdminGateGuard(mux, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)
	return rec.Code, reached
}

func TestAdminGateGuard_AllowsWhitelistedNormalUser(t *testing.T) {
	u := &store.User{ID: "u1", Role: store.RoleUser, Status: store.UserStatusActive}
	code, reached := gate(t, http.MethodGet, "/admin/api/keys", "/admin/api/keys", u)
	if code != http.StatusOK || !reached {
		t.Fatalf("白名单端点应放行，code=%d reached=%v", code, reached)
	}
}

func TestAdminGateGuard_RejectsUnlistedNormalUser(t *testing.T) {
	u := &store.User{ID: "u1", Role: store.RoleUser, Status: store.UserStatusActive}
	code, reached := gate(t, http.MethodGet, "/admin/api/users", "/admin/api/users", u)
	if code != http.StatusForbidden || reached {
		t.Fatalf("非白名单端点应 403，code=%d reached=%v", code, reached)
	}
}

func TestAdminGateGuard_AllowsAdmin(t *testing.T) {
	u := &store.User{ID: "admin-1", Role: store.RoleAdmin, Status: store.UserStatusActive}
	code, reached := gate(t, http.MethodGet, "/admin/api/users", "/admin/api/users", u)
	if code != http.StatusOK || !reached {
		t.Fatalf("管理员应放行，code=%d reached=%v", code, reached)
	}
}

func TestAdminGateGuard_FailsClosed(t *testing.T) {
	// 未注册模式：mux.Handler 返回空 pattern，白名单必然不命中。
	u := &store.User{ID: "u1", Role: store.RoleUser, Status: store.UserStatusActive}
	code, reached := gate(t, http.MethodGet, "/admin/api/unknown", "/admin/api/unknown", u)
	if code != http.StatusForbidden || reached {
		t.Fatalf("未知路由应 fail-closed，code=%d reached=%v", code, reached)
	}

	// 空 ID 的 admin 不是有效身份，必须按普通用户处理。
	ghost := &store.User{ID: "", Role: store.RoleAdmin, Status: store.UserStatusActive}
	code, reached = gate(t, http.MethodGet, "/admin/api/users", "/admin/api/users", ghost)
	if code != http.StatusForbidden || reached {
		t.Fatalf("空 ID admin 必须 fail-closed，code=%d reached=%v", code, reached)
	}
}

// 普通用户侧栏里的「用量统计 / 调用日志」会调这些端点。
//
// 白名单是**精确路由匹配**：少一条不是「降级」，而是打开页面就看到
// 「加载用量趋势失败：需要管理员权限」。2026-12-08 实际发生过一次 ——
// /usage/timeseries 是后来新增的端点，handler 早就用 callerScope 收窄了
// 作用域，只差网关层这一行放行。
func TestUserAccessibleRoutes_UsagePageEndpoints(t *testing.T) {
	for _, pattern := range []string{
		"GET /admin/api/stats",
		"GET /admin/api/usage/by-day",
		"GET /admin/api/usage/by-key",
		"GET /admin/api/usage/by-model",
		"GET /admin/api/usage/by-provider",
		"GET /admin/api/usage/timeseries",
		"GET /admin/api/usage/history",
		"GET /admin/api/usage/history.csv",
	} {
		if !Allowed(pattern) {
			t.Errorf("%s 必须对普通用户开放：用量统计/调用日志页依赖它", pattern)
		}
	}

	// 反向：这几条必须保持 admin-only。放行它们等于把全站账单或不可逆操作
	// 交给普通用户 —— 白名单是第一道，handler 内 requireAdmin 是第二道。
	for _, pattern := range []string{
		"GET /admin/api/usage/by-user",
		"GET /admin/api/usage/targets",
		"POST /admin/api/usage/prune",
	} {
		if Allowed(pattern) {
			t.Errorf("%s 不该对普通用户开放", pattern)
		}
	}
}
