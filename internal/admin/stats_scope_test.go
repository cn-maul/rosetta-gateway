package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/store"
)

func getStats(t *testing.T, st *store.Store, req *http.Request) statsResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	NewStatsHandler(st).Get(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp statsResponse
	decodeBody(t, rec, &resp)
	return resp
}

// lifetime（终身累计）是**全局**单行，必须只对管理员开放。
func TestStats_LifetimeStillAdminOnly(t *testing.T) {
	st := newScopeStore(t)
	seedTwoUsers(t, st)
	seedUsageRow(t, st, "l1", "k1", "u1", 100)
	seedUsageRow(t, st, "l2", "k2", "u2", 100)

	q := "/admin/api/stats?include_lifetime=true"
	if got := getStats(t, st, asUser(httptest.NewRequest(http.MethodGet, q, nil), "u1")).Lifetime; got != nil {
		t.Errorf("普通用户拿到了终身累计（全局数据）：%+v", got)
	}
	if got := getStats(t, st, asAdmin(httptest.NewRequest(http.MethodGet, q, nil))).Lifetime; got == nil {
		t.Error("管理员请求 include_lifetime 却没拿到终身累计")
	}
}
