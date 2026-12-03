package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// ---- 空密码 admin 的产生源拦截（P0-4 第二层防线）----
//
// 免鉴权 bootstrap 窗口的一次性标记是兜底（见 bootstrap_handler_test.go），
// 这里验证第一层：用户管理面根本不允许空密码 admin 被建出/升级出来。

// 创建 admin 必须带初始密码。
func TestCreateUser_RejectsEmptyPasswordAdmin(t *testing.T) {
	st := newScopeStore(t)
	h := NewUserHandler(st, newTestManager(t))

	rec := httptest.NewRecorder()
	h.CreateUser(rec, asAdmin(jsonRequest(http.MethodPost, "/admin/api/users",
		strings.NewReader(`{"username":"boss","role":"admin"}`))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400 (admin must come with an initial password)", rec.Code, rec.Body.String())
	}
	// 拒绝必须发生在任何写入之前：库里没有这个账号。
	if u, _ := st.GetUserByUsername(t.Context(), "boss"); u != nil {
		t.Error("empty-password admin was created despite the rejection")
	}
}

// 普通用户也不允许空密码创建：一次性设密链接删除后，空密码账号无法登录。
func TestCreateUser_RejectsEmptyPasswordRegularUser(t *testing.T) {
	st := newScopeStore(t)
	h := NewUserHandler(st, newTestManager(t))

	rec := httptest.NewRecorder()
	h.CreateUser(rec, asAdmin(jsonRequest(http.MethodPost, "/admin/api/users",
		strings.NewReader(`{"username":"newbie"}`))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
	u, err := st.GetUserByUsername(t.Context(), "newbie")
	if err != nil {
		t.Fatalf("lookup created user: %v", err)
	}
	if u != nil {
		t.Error("empty-password user was created despite the rejection")
	}
}

// 把空密码账号升级成 admin 必须被拒：先重置密码，再升级。
func TestUpdateUser_RejectsPromotingPasswordlessUser(t *testing.T) {
	st := newScopeStore(t)
	h := NewUserHandler(st, newTestManager(t))
	if err := st.CreateUser(t.Context(), &store.User{
		ID: "u1", Username: "bob",
		Role: store.RoleUser, Status: store.UserStatusActive, AuthVersion: 1,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	rec := httptest.NewRecorder()
	h.UpdateUser(rec, asAdmin(jsonRequest(http.MethodPatch, "/admin/api/users/u1",
		strings.NewReader(`{"role":"admin"}`))), "u1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400 (set a password before promoting)", rec.Code, rec.Body.String())
	}
	u, _ := st.GetUser(t.Context(), "u1")
	if u.Role != store.RoleUser {
		t.Errorf("role = %q, want user (promotion must be refused entirely)", u.Role)
	}
}

// 已有密码的账号正常升级：role 生效，且会话失效仍由 BumpAuthVersion 承担
// （UpdateUser 从不写 auth_version，角色变更恰好 bump 一次）。
func TestUpdateUser_PromotesUserWithPassword(t *testing.T) {
	st := newScopeStore(t)
	h := NewUserHandler(st, newTestManager(t))
	if err := st.CreateUser(t.Context(), &store.User{
		ID: "u1", Username: "bob", PasswordHash: "h1",
		Role: store.RoleUser, Status: store.UserStatusActive, AuthVersion: 1,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	rec := httptest.NewRecorder()
	h.UpdateUser(rec, asAdmin(jsonRequest(http.MethodPatch, "/admin/api/users/u1",
		strings.NewReader(`{"role":"admin"}`))), "u1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	u, _ := st.GetUser(t.Context(), "u1")
	if u.Role != store.RoleAdmin {
		t.Errorf("role = %q, want admin", u.Role)
	}
	if u.AuthVersion != 2 {
		t.Errorf("auth_version = %d, want 2 (role change must bump exactly once)", u.AuthVersion)
	}
}

// ---- 重建唯一所有者 = server.AutoReload（P1-6）----
//
// 旧实现 CreateUser/UpdateUser/DeleteUser 各自同步重建，失败即 500：
// 库里的写已提交，而 AutoReload 对 >=400 的响应直接返回，既不审计也不
// MarkDirty，后台兜底完全不触发，数据面继续按旧快照放行。现在 handler
// 在编译期根本没有 reload 依赖；本测试继续覆盖三类写操作本身可正常完成。
func TestUserHandlers_DoNotRebuildInline(t *testing.T) {
	st := newScopeStore(t)
	h := NewUserHandler(st, newTestManager(t))
	ctx := t.Context()
	// 分组必须真实存在：带分组的 CreateUser 正是旧代码触发 handler 内重建的场景。
	if err := st.CreateGroup(ctx, &store.Group{ID: "g1", Name: "dev"}); err != nil {
		t.Fatalf("create group: %v", err)
	}

	// CreateUser 带分组（旧代码在此同步重建）。
	rec := httptest.NewRecorder()
	h.CreateUser(rec, asAdmin(jsonRequest(http.MethodPost, "/admin/api/users",
		strings.NewReader(`{"username":"alice","password":"Str0ngPassw0rd!","group_id":"g1"}`))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create user = %d body=%s, want 201", rec.Code, rec.Body.String())
	}
	// 后续操作要用 handler 生成的真实 id（请求体不接受 id）。
	var created userResponse
	decodeBody(t, rec, &created)

	// UpdateUser 改角色（bumpVersion 路径，旧代码在此同步重建）。
	rec = httptest.NewRecorder()
	h.UpdateUser(rec, asAdmin(jsonRequest(http.MethodPatch, "/admin/api/users/"+created.ID,
		strings.NewReader(`{"role":"admin"}`))), created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("update user = %d body=%s, want 200", rec.Code, rec.Body.String())
	}

	// DeleteUser（旧代码直接调 h.reload）。
	rec = httptest.NewRecorder()
	h.DeleteUser(rec, asAdmin(jsonRequest(http.MethodDelete, "/admin/api/users/"+created.ID, nil)), created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete user = %d body=%s, want 200", rec.Code, rec.Body.String())
	}

}

// TestListUsers_ReportsUsedTokensAndKeyCounts 回归「用户列表的派生量」：
// 已用量来自 user_usage_totals 累加列，密钥数是每人的把数。
//
// 这两个数字原来由 1+2N 条查询逐用户算出（循环里 SumUserUsedTokens +
// ListAccessKeysByUser，后者为取计数把每把密钥的完整行读进内存）。改成
// 两条批量查询之后，逐个用户的结果必须仍然对得上 —— 一旦口径漂了，
// 界面上就是「显示已用 0 / 实际被拦」这类最难解释的差异。
func TestListUsers_ReportsUsedTokensAndKeyCounts(t *testing.T) {
	st := newScopeStore(t)
	h := NewUserHandler(st, newTestManager(t))
	ctx := t.Context()

	for _, id := range []string{"u1", "u2", "u3"} {
		if err := st.CreateUser(ctx, &store.User{
			ID: id, Username: id, PasswordHash: "x",
			Role: store.RoleUser, Status: store.UserStatusActive, AuthVersion: 1,
		}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	for _, k := range []struct{ id, user string }{
		{"k1", "u1"}, {"k2", "u1"}, {"k3", "u2"},
	} {
		if err := st.CreateAccessKey(ctx, &store.AccessKey{
			ID: k.id, UserID: k.user, Name: k.id, KeyHash: "h-" + k.id, Enabled: true,
		}); err != nil {
			t.Fatalf("create key %s: %v", k.id, err)
		}
	}
	seedUsageRow(t, st, "x1", "k1", "u1", 100)
	seedUsageRow(t, st, "x2", "k2", "u1", 50)
	seedUsageRow(t, st, "x3", "k3", "u2", 999)

	rec := httptest.NewRecorder()
	h.ListUsers(rec, asAdminID(jsonRequest(http.MethodGet, "/admin/api/users", nil), "boss"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	var got []userResponse
	decodeBody(t, rec, &got)

	byID := map[string]userResponse{}
	for _, u := range got {
		byID[u.ID] = u
	}
	want := map[string]struct {
		used int64
		keys int
	}{
		"u1": {150, 2},
		"u2": {999, 1},
		"u3": {0, 0}, // 从未产生用量、也没有密钥：必须是 0 而不是空缺
	}
	for id, w := range want {
		u, ok := byID[id]
		if !ok {
			t.Fatalf("%s 不在列表里", id)
		}
		if u.UsedTokens != w.used {
			t.Errorf("%s used_tokens = %d，want %d", id, u.UsedTokens, w.used)
		}
		if u.KeyCount != w.keys {
			t.Errorf("%s key_count = %d，want %d", id, u.KeyCount, w.keys)
		}
	}
}
