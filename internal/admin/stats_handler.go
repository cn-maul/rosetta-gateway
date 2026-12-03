package admin

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/cn-maul/rosetta-gateway/internal/identity"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

type StatsHandler struct {
	store *store.Store
}

func NewStatsHandler(st *store.Store) *StatsHandler {
	return &StatsHandler{store: st}
}

// @ts-type Stats
type statsResponse struct {
	TotalRequests        int64   `json:"total_requests"`
	SuccessCount         int64   `json:"success_count"`
	ErrorCount           int64   `json:"error_count"`
	CanceledCount        int64   `json:"canceled_count"`
	TotalTokens          int64   `json:"total_tokens"`
	InputTokens          int64   `json:"input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	CachedTokens         int64   `json:"cached_tokens"`
	CachedCreationTokens int64   `json:"cached_creation_tokens"`
	CacheHitRate         float64 `json:"cache_hit_rate"`
	// AvgTokensPerSec / AvgTtfbMs 是所选区间内的成功请求加权值。
	// 样本数为 0 时必须显示“暂无样本”，不能把 0 当成真实速度/首字。
	AvgTokensPerSec   float64 `json:"avg_tokens_per_sec"`
	ThroughputSamples int64   `json:"throughput_samples"`
	AvgTtfbMs         float64 `json:"avg_ttfb_ms"`
	TtfbSamples       int64   `json:"ttfb_samples"`
	// AvgGenMs / GenSamples 是**首字之后**的平均生成耗时与样本数：
	// AvgTtfbMs + AvgGenMs ≈ 平均总耗时。
	//
	// 拆成两段而不是只给「平均总耗时」：TTFB 回答「等多久开始吐字」，
	// 生成耗时回答「开始吐字之后还要等多久」。上游变慢时这两种原因的处理
	// 完全不同（换路由 vs 调小 max_tokens / 换更快的模型），合成一个数字
	// 就分不出来了。样本口径与 ttfb_samples 一致（成功 + 测到首字 +
	// latency>ttfb），为 0 时前端显示「—」而不是「0 秒」。
	AvgGenMs   float64 `json:"avg_gen_ms"`
	GenSamples int64   `json:"gen_samples"`
	// LastSuccessAt 是所选区间内最近一次成功请求的毫秒时间戳；0 = 无成功请求。
	LastSuccessAt int64 `json:"last_success_at"`
	// RequestedFrom 是本次统计实际采用的左边界（毫秒）；0 = 未限制。
	RequestedFrom int64 `json:"requested_from"`
	RequestedTo   int64 `json:"requested_to"`

	// QuotaTokens / UsedTokens 是当前登录者的用户级 Token 配额与已用量，
	// 2026-10-11 新增（前端审计 H1 的收尾）。
	//
	// 为什么也放进 stats：此前前端只有 /me 有这两个字段，于是「已用量」是
	// **登录那一刻**的快照 —— 用户开着页面不放，余额与用量早就变了，界面
	// 却纹丝不动。余额那三个字段当时正是为此并入 stats 的，配额这两个
	// 当时被漏下了。
	//
	// QuotaTokens = 0 表示**不限**（与 users.quota_tokens 的既有口径一致），
	// 前端据此决定是否显示「额度已用尽」徽章。
	QuotaTokens int64 `json:"quota_tokens"`
	UsedTokens  int64 `json:"used_tokens"`

	// Lifetime 是终身累计（表 B usage_totals），**仅管理员**、且仅当请求
	// 显式带上 include_lifetime=true 时返回。
	//
	// 它的存在意义：剪掉明细之后，「全部」档的起点与合计仍然可算。
	// `first_record_at` 就是为此存的（否则总览「全部」档会凭空丢掉
	// 30 天以前的历史）。此前这张表连同它的触发器、回填与启动 reconcile
	// 全部在维护，却**零非测试读取点** —— 属于「没有执行点的列」。
	// 现在它有了执行点：管理员显式要终身视角时才查，正常区间查询不受影响。
	//
	// 指针 + omitempty：字段不出现 = 没要终身数据，两种形态前端都能区分。
	Lifetime *lifetimeResponse `json:"lifetime,omitempty"`
}

// lifetimeResponse 是终身累计视图（值全为 0 表示无数据）。
type lifetimeResponse struct {
	RequestCount  int64   `json:"request_count"`
	SuccessCount  int64   `json:"success_count"`
	ErrorCount    int64  `json:"error_count"`
	TotalTokens   int64  `json:"total_tokens"`
	FirstRecordAt int64  `json:"first_record_at"` // 毫秒；0 = 从未有过记录
	PrunedThrough string  `json:"pruned_through_day"`
}

func (h *StatsHandler) Get(w http.ResponseWriter, r *http.Request) { // from/to 为毫秒时间戳；两者都不传（from=0）表示统计全部历史（总览「全部」档）。
	//
	// 解析失败必须显式拒绝，不能像旧实现那样把错误丢进 _ 后置 0 ——
	// 那等于让 `?from=abc`、`?from=xyz` 静默退化成「查全表」。而全表聚合
	// 带 LEFT JOIN、无 WHERE 无 LIMIT，是本项目最重的一条查询；
	// usage_records 又没有保留策略，行数无上界。一个手滑的参数就能打出
	// 一记全表扫描。
	from, err := parseOptionalUnixMilli(r.URL.Query().Get("from"), "from")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	to, err := parseOptionalUnixMilli(r.URL.Query().Get("to"), "to")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateRange(from, to); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 作用域收窄：普通用户只统计自己的数据。
	//
	// 不涉及泄露：scope 非空时 GetUsageStats 只统计该用户自己的行。
	//
	// 终身累计（lifetime）仍只对管理员 —— 那是**全局**单行，性质不同。
	scope := callerScope(r)
	stats, err := h.store.GetUsageStats(r.Context(), from, to, scope)
	if err != nil {
		writeServerError(w, "usage stats", err)
		return
	}
	resp := statsResponse{
		TotalRequests:        stats.TotalRequests,
		SuccessCount:         stats.SuccessCount,
		ErrorCount:           stats.ErrorCount,
		CanceledCount:        stats.CanceledCount,
		TotalTokens:          stats.TotalTokens,
		InputTokens:          stats.InputTokens,
		OutputTokens:         stats.OutputTokens,
		CachedTokens:         stats.CachedTokens,
		CachedCreationTokens: stats.CachedCreationTokens,
		CacheHitRate:         stats.CacheHitRate,
		AvgTokensPerSec:      stats.TokensPerSec,
		ThroughputSamples:    stats.ThroughputSamples,
		AvgTtfbMs:            stats.TtfbMs,
		TtfbSamples:          stats.TtfbSamples,
		AvgGenMs:             stats.GenMs,
		GenSamples:           stats.GenSamples,
		LastSuccessAt:        stats.LastSuccessAt,
		RequestedFrom:        from,
		RequestedTo:          to,
	}

	// 配额与已用量回库读，不信 context 里的 user 快照：
	// 快照不带会随调用变化的字段。
	//
	// 已用量走 store.SumUserUsedTokens：那是用户级配额**判定的同一个数据源**
	// （累加列 user_usage_totals），所以界面上显示的「已用」与后端判「超额」
	// 用的数字必然一致。改用其他口径就会分叉，用户会看到「明明还有额度却被拒」。
	//
	// 读失败只记 WARN，字段留 0。quota_tokens=0 在前端
	// 恰好是「不限」的既有语义，所以失败时表现为「不限」而不是一个错的配额数。
	if me := identity.UserFromContext(r.Context()); me != nil && me.ID != "" {
		quota, used, qerr := h.store.UserQuotaAndUsed(r.Context(), me.ID)
		if qerr == nil {
			resp.QuotaTokens = quota
			resp.UsedTokens = used
		} else {
			slog.Warn("admin stats: user quota lookup failed; showing zero quota",
				"error", qerr, "user_id", me.ID)
		}
	}

	// 终身累计（表 B）**只对管理员**开放，且必须显式要。
	//
	// 表 B 是不分用户的全局单行：普通用户拿到它就等于看到别人的数字
	// （store.GetUsageLifetime 刻意没有 scopeUserID 入参，见其注释）。
	// 查询失败按 tps/ttfb 的同一口径处理：WARN + 不带该字段，不让主统计挂掉。
	if scope == "" && r.URL.Query().Get("include_lifetime") == "true" {
		lt, lerr := h.store.GetUsageLifetime(r.Context())
		if lerr != nil {
			slog.Warn("admin stats: lifetime query failed", "error", lerr)
		} else if lt != nil {
			resp.Lifetime = &lifetimeResponse{
				RequestCount:  lt.RequestCount,
				SuccessCount:  lt.SuccessCount,
				ErrorCount:    lt.ErrorCount,
				TotalTokens:   lt.TotalTokens,
				FirstRecordAt: lt.FirstRecordAt,
				PrunedThrough: lt.PrunedThrough,
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseOptionalUnixMilli 解析一个可选的毫秒时间戳查询参数。
// 空串 → 0（表示「不限定」）；非数字 → 报错而非静默置 0。
func parseOptionalUnixMilli(v, name string) (int64, error) {
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be a unix millisecond timestamp", name)
	}
	if n < 0 {
		return 0, fmt.Errorf("%s must not be negative", name)
	}
	return n, nil
}
