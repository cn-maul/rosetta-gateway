package store

// UsageByUser 的回归测试（用户用量汇总表的数据源）。
//
// 本模块要钉住的不变量：
//   - **排序稳定**：token 降序；同额时按 user_id 兜底。
//   - **用户已删除时退化**：username 为空但 UserID 仍在，且那一行的用量
//     不能被丢掉（用量是历史事实）。
//   - **剪枝后不缩水**：明细被归档进表 A 之后，按用户的合计必须与剪枝前
//     一致。
//   - **无归属用量单独成行**：user_id 为空的迁移遗留记录不能被静默丢掉。
//   - **总量与全局 stats 一致**：两个聚合查询必须同口径。

import (
	"context"
	"fmt"
	"testing"
	"time"
)

const userStatModel = "priced"

func seedByUserUsage(t *testing.T, st *Store, id, userID, keyID string, ts, in, out int64) {
	t.Helper()
	if err := st.CreateUsageRecord(context.Background(), &UsageRecord{
		ID: id, Ts: ts, UserID: userID, AccessKeyID: keyID,
		PublicModel: userStatModel, ProviderID: "p1", UpstreamModel: userStatModel,
		IngressProtocol: "chat",
		InputTokens:     in, OutputTokens: out, TotalTokens: in + out,
		Status: "ok", HTTPStatus: 200, UsageState: "reported",
	}); err != nil {
		t.Fatalf("seed usage %s: %v", id, err)
	}
}

func seedByNameUser(t *testing.T, st *Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := st.CreateUser(context.Background(), &User{
			ID: id, Username: id, PasswordHash: "x",
			Role: RoleUser, Status: UserStatusActive,
		}); err != nil {
			t.Fatalf("create user %s: %v", id, err)
		}
	}
}

// TestUsageByUser_TokenOrdering 守住 token 总量与降序排序。
func TestUsageByUser_TokenOrdering(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()
	seedByNameUser(t, st, "user-a", "user-b", "user-c")

	now := time.Now().UnixMilli()
	seedByUserUsage(t, st, "u-small", "user-a", "kA", now, 100_000, 0)
	seedByUserUsage(t, st, "u-big", "user-c", "kC", now, 500_000, 0)
	seedByUserUsage(t, st, "u-mid", "user-b", "kB", now, 300_000, 0)

	rows, total, err := st.UsageByUser(ctx, 0, now+1, 100)
	if err != nil {
		t.Fatalf("UsageByUser: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3: %+v", len(rows), rows)
	}

	wantOrder := []struct {
		user   string
		tokens int64
	}{{"user-c", 500_000}, {"user-b", 300_000}, {"user-a", 100_000}}
	for i, want := range wantOrder {
		got := rows[i]
		if got.UserID != want.user {
			t.Errorf("row %d: user = %q, want %q (order must be tokens DESC)", i, got.UserID, want.user)
		}
		if got.Tokens != want.tokens {
			t.Errorf("row %d (%s): tokens = %d, want %d", i, got.UserID, got.Tokens, want.tokens)
		}
		if got.Requests != 1 {
			t.Errorf("row %d (%s): requests = %d, want 1", i, got.UserID, got.Requests)
		}
		if got.Username != want.user {
			t.Errorf("row %d: username = %q, want %q (JOIN users failed?)", i, got.Username, want.user)
		}
	}
}

// TestUsageByUser_TieBreakIsStable 同额时必须有稳定兜底键。
func TestUsageByUser_TieBreakIsStable(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()
	seedByNameUser(t, st, "aaa", "mmm", "zzz")

	now := time.Now().UnixMilli()
	for _, u := range []string{"zzz", "mmm", "aaa"} {
		seedByUserUsage(t, st, "rec-"+u, u, "k-"+u, now, 200_000, 0)
	}

	rows, _, err := st.UsageByUser(ctx, 0, now+1, 100)
	if err != nil {
		t.Fatalf("UsageByUser: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	for i, want := range []string{"aaa", "mmm", "zzz"} {
		if rows[i].UserID != want {
			t.Fatalf("row %d = %q, want %q (tie must fall back to user_id ASC for stable ordering); got %+v",
				i, rows[i].UserID, want, rows)
		}
	}
}

// TestUsageByUser_DeletedUserKeepsUsage 用户已删除时**照实显示**那一行。
func TestUsageByUser_DeletedUserKeepsUsage(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()

	if err := st.CreateUser(ctx, &User{ID: "ghost", Username: "ghost", PasswordHash: "x"}); err != nil {
		t.Fatalf("create user: %v", err)
	}

	now := time.Now().UnixMilli()
	seedByUserUsage(t, st, "rec-gone", "ghost", "kG", now, 400_000, 0)

	before, _, err := st.UsageByUser(ctx, 0, now+1, 100)
	if err != nil {
		t.Fatalf("UsageByUser before delete: %v", err)
	}
	if len(before) != 1 || before[0].Username != "ghost" {
		t.Fatalf("precondition failed: want username %q, got %+v", "ghost", before)
	}
	if before[0].Role != RoleUser {
		t.Fatalf("precondition failed: role = %q, want %q", before[0].Role, RoleUser)
	}

	if err := st.DeleteUser(ctx, "ghost"); err != nil {
		t.Fatalf("delete user: %v", err)
	}

	rows, total, err := st.UsageByUser(ctx, 0, now+1, 100)
	if err != nil {
		t.Fatalf("UsageByUser: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("deleted-user row must not be dropped: total=%d rows=%+v", total, rows)
	}
	got := rows[0]
	if got.UserID != "ghost" {
		t.Errorf("user_id = %q, want %q", got.UserID, "ghost")
	}
	if got.Username != "" {
		t.Errorf("username = %q, want empty (row must be identifiable as a deleted user)", got.Username)
	}
	if got.Role != "" {
		t.Errorf("role = %q, want empty for a deleted user", got.Role)
	}
	if got.Tokens != 400_000 {
		t.Errorf("tokens = %d, want 400000 — a deleted user's usage must survive", got.Tokens)
	}
}

// TestUsageByUser_UnattributedRowIsKept 无归属用量（user_id 为空）单独成行。
func TestUsageByUser_UnattributedRowIsKept(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()
	seedByNameUser(t, st, "someone")

	now := time.Now().UnixMilli()
	seedByUserUsage(t, st, "rec-orphan", "", "kOrphan", now, 100_000, 0)
	seedByUserUsage(t, st, "rec-owned", "someone", "kOwned", now, 200_000, 0)

	rows, total, err := st.UsageByUser(ctx, 0, now+1, 100)
	if err != nil {
		t.Fatalf("UsageByUser: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("unattributed usage must be its own row: total=%d rows=%+v", total, rows)
	}
	if rows[0].UserID != "someone" {
		t.Fatalf("row 0 = %q, want %q (200k > 100k)", rows[0].UserID, "someone")
	}
	if rows[1].UserID != "" {
		t.Errorf("row 1 user_id = %q, want empty for unattributed usage", rows[1].UserID)
	}
	if rows[1].Tokens != 100_000 {
		t.Errorf("unattributed tokens = %d, want 100000", rows[1].Tokens)
	}
}

// TestUsageByUser_SurvivesPrune 剪枝后合计不缩水。
func TestUsageByUser_SurvivesPrune(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()
	seedByNameUser(t, st, "alice")

	old := time.Now().AddDate(0, 0, -(DefaultRetentionDays + 5)).UnixMilli()
	recent := time.Now().Add(-time.Hour).UnixMilli()
	seedByUserUsage(t, st, "rec-old", "alice", "kA", old, 300_000, 0)
	seedByUserUsage(t, st, "rec-new", "alice", "kA", recent, 100_000, 0)

	before, _, err := st.UsageByUser(ctx, 0, time.Now().UnixMilli(), 100)
	if err != nil {
		t.Fatalf("UsageByUser before prune: %v", err)
	}
	if len(before) != 1 {
		t.Fatalf("want 1 user before prune, got %+v", before)
	}
	wantReqs, wantTokens := before[0].Requests, before[0].Tokens
	if wantReqs != 2 {
		t.Fatalf("precondition: want 2 requests before prune, got %d", wantReqs)
	}

	if _, err := st.PruneOldUsage(ctx, DefaultRetentionDays); err != nil {
		t.Fatalf("prune: %v", err)
	}

	after, _, err := st.UsageByUser(ctx, 0, time.Now().UnixMilli(), 100)
	if err != nil {
		t.Fatalf("UsageByUser after prune: %v", err)
	}
	if len(after) != 1 {
		t.Fatalf("want 1 user after prune, got %+v", after)
	}
	if after[0].Requests != wantReqs {
		t.Errorf("requests changed across prune: %d -> %d (archive branch not wired)",
			wantReqs, after[0].Requests)
	}
	if after[0].Tokens != wantTokens {
		t.Errorf("tokens changed across prune: %d -> %d", wantTokens, after[0].Tokens)
	}
}

// TestUsageByUser_LimitAndTotal total 是**全部**用户数，不受 limit 影响。
func TestUsageByUser_LimitAndTotal(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()
	seedByNameUser(t, st, "u0", "u1", "u2", "u3", "u4")

	now := time.Now().UnixMilli()
	for i := 0; i < 5; i++ {
		user := fmt.Sprintf("u%d", i)
		seedByUserUsage(t, st, "rec-"+user, user, "k-"+user, now, int64(100_000*(5-i)), 0)
	}

	rows, total, err := st.UsageByUser(ctx, 0, now+1, 3)
	if err != nil {
		t.Fatalf("UsageByUser: %v", err)
	}
	if total != 5 {
		t.Errorf("total = %d, want 5 (must not be affected by limit)", total)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3 (limit not applied): %+v", len(rows), rows)
	}
	for i, want := range []string{"u0", "u1", "u2"} {
		if rows[i].UserID != want {
			t.Errorf("row %d = %q, want %q (truncation must keep the top users)",
				i, rows[i].UserID, want)
		}
	}

	all, totalAll, err := st.UsageByUser(ctx, 0, now+1, 0)
	if err != nil {
		t.Fatalf("UsageByUser unlimited: %v", err)
	}
	if len(all) != 5 || totalAll != 5 {
		t.Errorf("limit=0 must mean no limit: got %d rows, total=%d", len(all), totalAll)
	}
}

// TestUsageByUser_SumEqualsGlobalStats 本表合计与全局 stats 必须一致。
func TestUsageByUser_SumEqualsGlobalStats(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()
	seedByNameUser(t, st, "alice", "bob", "carol")

	old := time.Now().AddDate(0, 0, -(DefaultRetentionDays + 5)).UnixMilli()
	recent := time.Now().Add(-time.Hour).UnixMilli()
	seedByUserUsage(t, st, "r1", "alice", "kA", old, 300_000, 0)
	seedByUserUsage(t, st, "r2", "alice", "kA", recent, 100_000, 0)
	seedByUserUsage(t, st, "r3", "bob", "kB", recent, 250_000, 0)
	seedByUserUsage(t, st, "r4", "carol", "kC", old, 50_000, 0)
	seedByUserUsage(t, st, "r5", "", "kOrphan", recent, 70_000, 0)

	assertEqual := func(t *testing.T, label string) {
		t.Helper()
		to := time.Now().UnixMilli()
		rows, _, err := st.UsageByUser(ctx, 0, to, 0)
		if err != nil {
			t.Fatalf("%s: UsageByUser: %v", label, err)
		}
		var sumReqs, sumTokens int64
		for _, r := range rows {
			sumReqs += r.Requests
			sumTokens += r.Tokens
		}
		global, err := st.GetUsageStats(ctx, 0, to, "")
		if err != nil {
			t.Fatalf("%s: GetUsageStats: %v", label, err)
		}
		if sumReqs != global.TotalRequests {
			t.Errorf("%s: per-user requests = %d, global = %d", label, sumReqs, global.TotalRequests)
		}
		if sumTokens != global.TotalTokens {
			t.Errorf("%s: per-user tokens = %d, global = %d", label, sumTokens, global.TotalTokens)
		}
		if len(rows) != 4 {
			t.Errorf("%s: got %d rows, want 4 (3 users + 1 unattributed)", label, len(rows))
		}
	}

	t.Run("detail-only", func(t *testing.T) { assertEqual(t, "detail-only") })

	if _, err := st.PruneOldUsage(ctx, DefaultRetentionDays); err != nil {
		t.Fatalf("prune: %v", err)
	}
	t.Run("mixed-detail-and-archive", func(t *testing.T) {
		assertEqual(t, "mixed-detail-and-archive")
	})
}

// TestUsageByUser_TimeWindow 时间窗口必须生效。
func TestUsageByUser_TimeWindow(t *testing.T) {
	st := testStore(t, t.TempDir()+"/gw.db")
	ctx := t.Context()
	seedByNameUser(t, st, "bob")

	now := time.Now().UnixMilli()
	inWindow := now - 3600_000
	outWindow := now - 48*3600_000
	seedByUserUsage(t, st, "rec-in", "bob", "kB", inWindow, 100_000, 0)
	seedByUserUsage(t, st, "rec-out", "bob", "kB", outWindow, 900_000, 0)

	rows, _, err := st.UsageByUser(ctx, now-24*3600_000, now, 100)
	if err != nil {
		t.Fatalf("UsageByUser: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0].Requests != 1 {
		t.Errorf("requests = %d, want 1 (out-of-window record leaked in)", rows[0].Requests)
	}
	if rows[0].Tokens != 100_000 {
		t.Errorf("tokens = %d, want 100000 (only the in-window record)", rows[0].Tokens)
	}

	rowsAll, _, err := st.UsageByUser(ctx, 0, now, 100)
	if err != nil {
		t.Fatalf("UsageByUser all: %v", err)
	}
	if len(rowsAll) != 1 {
		t.Fatalf("got %d rows, want 1", len(rowsAll))
	}
	if rowsAll[0].Requests != 2 {
		t.Errorf("requests = %d, want 2 for the full window", rowsAll[0].Requests)
	}
}
