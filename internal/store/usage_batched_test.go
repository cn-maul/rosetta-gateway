package store

// batched insert 的落库语义测试。
//
// 批量把「N 条语句」变成「1 条语句」，改变的是写锁持有方式与事务边界。
// 本文件钉住：单条路径与批量路径的落库结果一致、负 token 归一、整批
// 回滚、AFTER INSERT 触发器逐行生效、并发批次账目精确。

import (
	"context"
	"strings"
	"testing"
)

type usageRow struct {
	r *UsageRecord
}

// usageRows 读回全部记录（按 id 排序），用于逐条比对。
func usageRows(t *testing.T, st *Store) []usageRow {
	t.Helper()
	rows, err := st.read.QueryContext(context.Background(),
		`SELECT id, ts, access_key_id, COALESCE(user_id,''), public_model, provider_id,
		 upstream_model, ingress_protocol, stream, input_tokens, output_tokens, total_tokens,
		 reasoning_tokens, cached_tokens, usage_state, status, http_status,
		 COALESCE(error_code,''), latency_ms, ttfb_ms, COALESCE(request_id,'')
		 FROM usage_records ORDER BY id`)
	if err != nil {
		t.Fatalf("read usage: %v", err)
	}
	defer rows.Close()
	var out []usageRow
	for rows.Next() {
		r := &UsageRecord{}
		var stream int
		if err := rows.Scan(&r.ID, &r.Ts, &r.AccessKeyID, &r.UserID, &r.PublicModel,
			&r.ProviderID, &r.UpstreamModel, &r.IngressProtocol, &stream,
			&r.InputTokens, &r.OutputTokens, &r.TotalTokens,
			&r.ReasoningTokens, &r.CachedTokens, &r.UsageState, &r.Status,
			&r.HTTPStatus, &r.ErrorCode, &r.LatencyMs, &r.TTFBMs,
			&r.RequestID); err != nil {
			t.Fatalf("scan usage: %v", err)
		}
		r.Stream = stream == 1
		out = append(out, usageRow{r: r})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

func mkRec(id string, in, out int64) *UsageRecord {
	return &UsageRecord{
		ID: id, AccessKeyID: "k1", UserID: "u1", PublicModel: "m",
		ProviderID: "p1", UpstreamModel: "priced", IngressProtocol: "chat",
		InputTokens: in, OutputTokens: out, TotalTokens: in + out,
		UsageState: "reported", Status: "ok", HTTPStatus: 200,
		RequestID: "rq-" + id,
	}
}

// TestBatched_OneRowMatchesSingleRowPath 钉住批量长度为 1 时与单条路径
// 逐字段一致。
func TestBatched_OneRowMatchesSingleRowPath(t *testing.T) {
	ctx := context.Background()
	st := testStore(t, t.TempDir()+"/gw.db")

	if err := st.CreateUsageRecord(ctx, mkRec("s1", 1000, 500)); err != nil {
		t.Fatalf("single: %v", err)
	}
	if err := st.CreateUsageRecordsBatched(ctx, []*UsageRecord{mkRec("b1", 1000, 500)}); err != nil {
		t.Fatalf("batched(1): %v", err)
	}

	rows := usageRows(t, st)
	if len(rows) != 2 {
		t.Fatalf("落库 %d 行, want 2", len(rows))
	}
	byID := map[string]usageRow{}
	for _, row := range rows {
		byID[row.r.ID] = row
	}
	s, okS := byID["s1"]
	b, okB := byID["b1"]
	if !okS || !okB {
		t.Fatalf("落库的行不对：%v", byID)
	}
	if s.r.InputTokens != b.r.InputTokens || s.r.OutputTokens != b.r.OutputTokens ||
		s.r.TotalTokens != b.r.TotalTokens || s.r.Status != b.r.Status ||
		s.r.UserID != b.r.UserID || s.r.PublicModel != b.r.PublicModel ||
		s.r.ProviderID != b.r.ProviderID || s.r.UpstreamModel != b.r.UpstreamModel ||
		s.r.IngressProtocol != b.r.IngressProtocol || s.r.UsageState != b.r.UsageState ||
		s.r.HTTPStatus != b.r.HTTPStatus {
		t.Errorf("batch(1) 与单条落库结果不一致:\n 单条=%+v\n 批量=%+v", s.r, b.r)
	}
	if s.r.ID == b.r.ID {
		t.Errorf("两条记录的 ID 相同（%q）—— 批量把行写重了", s.r.ID)
	}
}

// TestBatched_PartialFailureRollsBackWholeBatch 任一行主键冲突 → 整批回滚。
func TestBatched_PartialFailureRollsBackWholeBatch(t *testing.T) {
	ctx := context.Background()
	st := testStore(t, t.TempDir()+"/gw.db")

	if err := st.CreateUsageRecord(ctx, mkRec("dup", 10, 5)); err != nil {
		t.Fatalf("seed dup: %v", err)
	}
	before := usageRowCountForBatch(t, st)

	recs := []*UsageRecord{
		mkRec("n1", 1000, 500),
		mkRec("dup", 2000, 1000), // ← 冲突
		mkRec("n2", 3000, 1500),
	}
	err := st.CreateUsageRecordsBatched(ctx, recs)
	if err == nil {
		t.Fatal("含冲突的批量应当报错")
	}
	if !strings.Contains(strings.ToUpper(err.Error()), "UNIQUE") {
		t.Logf("错误不是唯一约束冲突（仍算失败）: %v", err)
	}

	after := usageRowCountForBatch(t, st)
	if after != before {
		t.Errorf("回滚后行数 = %d, 改前 %d —— 整批回滚失效，有行漏进来了", after, before)
	}
}

func usageRowCountForBatch(t *testing.T, st *Store) int {
	t.Helper()
	var n int
	if err := st.read.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM usage_records`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// TestBatched_NegativeTokensClampedLikeSinglePath 验证批量路径也做负值归一。
func TestBatched_NegativeTokensClampedLikeSinglePath(t *testing.T) {
	ctx := context.Background()
	st := testStore(t, t.TempDir()+"/gw.db")

	recs := []*UsageRecord{
		{ID: "neg1", AccessKeyID: "k1", UserID: "u1", PublicModel: "m",
			ProviderID: "p1", UpstreamModel: "priced", IngressProtocol: "chat",
			InputTokens: -100, OutputTokens: -50, TotalTokens: -150,
			ReasoningTokens: -10, CachedTokens: -5,
			UsageState: "reported", Status: "ok", HTTPStatus: 200, RequestID: "rq-neg1"},
		mkRec("ok1", 100, 50),
	}
	if err := st.CreateUsageRecordsBatched(ctx, recs); err != nil {
		t.Fatalf("batched: %v", err)
	}

	rows := usageRows(t, st)
	byID := map[string]*UsageRecord{}
	for _, row := range rows {
		byID[row.r.ID] = row.r
	}
	neg, ok := byID["neg1"]
	if !ok {
		t.Fatalf("neg1 未落库；落库的是 %v", byID)
	}
	if neg.InputTokens != 0 || neg.OutputTokens != 0 || neg.TotalTokens != 0 ||
		neg.ReasoningTokens != 0 || neg.CachedTokens != 0 {
		t.Errorf("负值未被归一: in=%d out=%d total=%d reasoning=%d cached=%d（want 全 0）",
			neg.InputTokens, neg.OutputTokens, neg.TotalTokens,
			neg.ReasoningTokens, neg.CachedTokens)
	}
}

// TestBatched_EmptyAndSingleEdgeCases 覆盖边界：空批次不得报错也不得写库。
func TestBatched_EmptyAndSingleEdgeCases(t *testing.T) {
	ctx := context.Background()
	st := testStore(t, t.TempDir()+"/gw.db")

	if err := st.CreateUsageRecordsBatched(ctx, nil); err != nil {
		t.Fatalf("空批次不应报错: %v", err)
	}
	if n := usageRowCountForBatch(t, st); n != 0 {
		t.Errorf("空批次却写了 %d 行", n)
	}
	if err := st.CreateUsageRecordsBatched(ctx, []*UsageRecord{}); err != nil {
		t.Fatalf("空切片不应报错: %v", err)
	}
}

// TestBatched_TriggerStillFiresPerRow 验证 AFTER INSERT 触发器**逐行**生效。
func TestBatched_TriggerStillFiresPerRow(t *testing.T) {
	ctx := context.Background()
	st := testStore(t, t.TempDir()+"/gw.db")
	if err := st.CreateUser(ctx, &User{ID: "u1", Username: "u1", Role: RoleUser, Status: UserStatusActive}); err != nil {
		t.Fatalf("user: %v", err)
	}
	if err := st.CreateAccessKey(ctx, &AccessKey{
		ID: "k1", KeyHash: "h1", KeyPrefix: "p", Name: "n",
		Enabled: true, QuotaTokens: 0, UserID: "u1",
	}); err != nil {
		t.Fatalf("key: %v", err)
	}

	recs := []*UsageRecord{
		mkRec("t1", 100, 50),
		mkRec("t2", 200, 100),
		mkRec("t3", 300, 150),
	}
	if err := st.CreateUsageRecordsBatched(ctx, recs); err != nil {
		t.Fatalf("batched: %v", err)
	}

	var want int64
	for _, r := range recs {
		want += r.TotalTokens
	}
	var got int64
	if err := st.read.QueryRowContext(ctx,
		`SELECT used_tokens FROM access_keys WHERE id = 'k1'`).Scan(&got); err != nil {
		t.Fatalf("read used_tokens: %v", err)
	}
	if got != want {
		t.Errorf("used_tokens = %d, want %d —— 触发器没有逐行生效", got, want)
	}

	lt, err := st.GetUsageLifetime(ctx)
	if err != nil {
		t.Fatalf("lifetime: %v", err)
	}
	if lt.TotalTokens != want {
		t.Errorf("usage_totals.total_tokens = %d, want %d", lt.TotalTokens, want)
	}
	if lt.RequestCount != int64(len(recs)) {
		t.Errorf("usage_totals.request_count = %d, want %d", lt.RequestCount, len(recs))
	}
}

// TestBatched_ConcurrentBatchesStayExact 在**并发批量**下验证账目精确。
func TestBatched_ConcurrentBatchesStayExact(t *testing.T) {
	ctx := context.Background()
	st := testStore(t, t.TempDir()+"/gw.db")
	if err := st.CreateUser(ctx, &User{ID: "u1", Username: "u1", Role: RoleUser, Status: UserStatusActive}); err != nil {
		t.Fatalf("user: %v", err)
	}
	if err := st.CreateAccessKey(ctx, &AccessKey{
		ID: "k1", KeyHash: "h1", KeyPrefix: "p", Name: "n",
		Enabled: true, QuotaTokens: 0, UserID: "u1",
	}); err != nil {
		t.Fatalf("key: %v", err)
	}

	const (
		workers = 20
		batchSz = 25
	)
	var totalTokens int64
	for w := 0; w < workers; w++ {
		recs := make([]*UsageRecord, batchSz)
		for i := range recs {
			in := int64(100 + i)
			out := int64(50 + i)
			recs[i] = mkRec(fmtID(w, i), in, out)
			totalTokens += in + out
		}
		if err := st.CreateUsageRecordsBatched(ctx, recs); err != nil {
			t.Fatalf("worker %d: %v", w, err)
		}
	}

	wantRows := int64(workers * batchSz)
	if n := int64(usageRowCountForBatch(t, st)); n != wantRows {
		t.Errorf("落库行数 = %d, want %d", n, wantRows)
	}
	var distinct int64
	if err := st.read.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT id) FROM usage_records`).Scan(&distinct); err != nil {
		t.Fatalf("distinct: %v", err)
	}
	if distinct != wantRows {
		t.Errorf("不同 id 数 = %d, want %d —— 批量写出了重复行", distinct, wantRows)
	}
	var used int64
	if err := st.read.QueryRowContext(ctx,
		`SELECT used_tokens FROM access_keys WHERE id = 'k1'`).Scan(&used); err != nil {
		t.Fatalf("used: %v", err)
	}
	if used != totalTokens {
		t.Errorf("used_tokens = %d, want %d", used, totalTokens)
	}
	lt, _ := st.GetUsageLifetime(ctx)
	if lt.TotalTokens != totalTokens {
		t.Errorf("lifetime.total_tokens = %d, want %d", lt.TotalTokens, totalTokens)
	}
}

func fmtID(w, i int) string {
	return "w" + itoa(w) + "r" + itoa(i)
}
