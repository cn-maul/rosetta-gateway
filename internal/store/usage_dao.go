package store

import (
	"context"
	"strings"
	"time"
)

type UsageRecord struct {
	ID          string
	Ts          int64
	AccessKeyID string
	// UserID 是**冗余固化**的归属（多用户改造 P0），不靠 JOIN access_keys 回溯。
	//
	// 为什么冗余：归属是历史事实。用户改名、key 被删、key 转归别人，
	// 都不该改变「这条消耗是谁的」。若靠 JOIN 回溯，删key 后用量记录
	// 就失去归属，审计链断裂。
	// 空串 = 损坏/人工写入的无归属行；当前写入路径必须固化具体 user id。
	UserID      string
	PublicModel string
	ProviderID  string
	// ProviderName 是落库当时的 provider 展示名，与 ProviderID 一样属于
	// **历史事实**，不靠 JOIN 当前 providers 行回溯。
	//
	// 为什么冗余：provider 可改名、可删除。靠 JOIN 会让旧调用记录在改名后
	// 显示新名字、在删除后显示一片空白 —— 调用历史要回答「当时是谁接的」，
	// 而不是「今天这条配置叫什么」。空串 = 旧记录（升级前未固化）或确实
	// 没有目标，UI 回退到 provider_id 并显式标注未固化。
	ProviderName string
	// KeyName 是落库当时的访问密钥名，与 ProviderName 一样是**历史事实**。
	//
	// 为什么不靠 JOIN access_keys 取：密钥被删之后 JOIN 只剩空串，几百行
	// 历史记录会变回一串 sha256 id —— 而「当时用的是哪把 key」正是排障时
	// 最想知道的。空串 = 升级前的旧记录，UI 回退到 key_id。
	KeyName         string
	UpstreamModel   string
	IngressProtocol string
	// UpstreamProtocol 是本次目标的上游线路协议（chat / response /
	// anthropic）；IngressProtocol 是下游调用网关的协议。两者必须分开：
	// 「客户端用 Responses 进来、网关用 Chat 打上游」是最常见的转换路径，
	// 只显示一个协议无法判断转换是否发生了。
	UpstreamProtocol string
	Stream           bool
	InputTokens      int64
	OutputTokens     int64
	TotalTokens      int64
	ReasoningTokens  int64
	CachedTokens     int64
	// CachedCreationTokens 是 Anthropic cache_creation_input_tokens ——
	// 本次请求写入缓存的输入 token（已含在 InputTokens 里）。OpenAI 系
	// 协议自动缓存、不单独上报写入量，该值恒为 0。
	CachedCreationTokens int64
	UsageState           string
	Status               string
	HTTPStatus           int
	ErrorCode            string
	// ErrorDetail 是上游返回的失败详情（脱敏 + 截断后），供调用历史排查。
	// APIError 保存 message + raw；TransportError 保存底层 DNS/TCP/TLS/
	// proxy/timeout 原因；流失败保存截断/溢出/空闲超时的具体判定。
	// 空串 = 成功或该失败没有可提供的细节。
	ErrorDetail string
	LatencyMs   int64
	TTFBMs      int64
	RequestID   string
	// RequestIP 是客户端来源地址，落库当时固化。它来自入口处的
	// httpx.ClientIPOf（可信代理链已解析），不是上游地址；空串表示旧记录
	// 或调用方未提供，不能从当前配置反推。
	RequestIP string
	// Effort 是**实际下发**给上游的思考档位（经模型能力夹取之后），空串 =
	// 本次没有思考。
	//
	// 存夹取后的而不是客户端请求的原始值：夹取的整个意义就是「客户端要的档位
	// 上游给不了」，落库落原始值会让人在排障时以为上游收到了它其实没收到的
	// 强度。取值见 ingress.EffortLabel。
	Effort string
	// RouteTrace 是失败决策轨迹（2026-10-17）：按发生顺序记录链上每个目标的
	// 决策与原因，形如 "1:deepseek/model -> 404 model_not_found (switch);
	// 2:openai/gpt-4o -> ok"。
	//
	// 为什么用文本而不是结构化列：这张表已有 30 天明细保留期与日归档机制，
	// 轨迹只服务于「这一次为什么走了备用上游」的排障，不需要按字段聚合；
	// 一个 TEXT 列就能在调用明细里原样展示，避免为一次排障新增 JSON schema
	// 与迁移面。空串 = 单目标或成功首跳，没有可讲的决策。
	RouteTrace string
}

// CreateUsageRecord 落一条用量记录。
//
// Ts 为 0 时取当前时刻；非 0 则用它。此前该字段被**整个忽略**、恒写 time.Now()，
// 于是任何显式带 Ts 的插入都静默落在「现在」—— 回填历史数据时整条时间线错位，
// 而且因为字段名和列名都叫 ts，看不出哪里错了。
func (s *Store) CreateUsageRecord(ctx context.Context, r *UsageRecord) error {
	clampUsageTokens(r)
	if r.Ts == 0 {
		r.Ts = time.Now().UnixMilli()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO usage_records (id, ts, access_key_id, user_id, public_model, provider_id, provider_name, upstream_model, ingress_protocol, upstream_protocol, stream, input_tokens, output_tokens, total_tokens, reasoning_tokens, cached_tokens, cached_creation_tokens, usage_state, status, http_status, error_code, error_detail, latency_ms, ttfb_ms, request_id, request_ip, effort, key_name, route_trace) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		usageInsertArgs(r)...)
	return err
}

// clampUsageTokens 把上游回报的负 token 数归一为 0。
//
// 上游（或某个不守规矩的中转）回报负数时，负值会经两条路径放大：
//   - AFTER INSERT 触发器把 total_tokens 累加进 access_keys.used_tokens
//     与 usage_totals —— **终身累计**直接被拉低，且不会自行恢复；
//   - 配额判定「used >= quota」因此永远不成立，等于凭空发放配额。
//
// 归一为 0 而不是报错：一条用量记录的可信度本就由 usage_state 表达，
// 为一条脏数据拒绝整个请求会让上游的不当行为变成网关的可用性问题。
func clampUsageTokens(r *UsageRecord) {
	if r.InputTokens < 0 {
		r.InputTokens = 0
	}
	if r.OutputTokens < 0 {
		r.OutputTokens = 0
	}
	if r.TotalTokens < 0 {
		r.TotalTokens = 0
	}
	if r.ReasoningTokens < 0 {
		r.ReasoningTokens = 0
	}
	if r.CachedTokens < 0 {
		r.CachedTokens = 0
	}
	if r.CachedCreationTokens < 0 {
		r.CachedCreationTokens = 0
	}
}

// CreateUsageRecordsBatched 批量落库：**一个事务内一条多值 INSERT**。
//
// 单条落库的固定事务开销远高于多值 INSERT；把 N 行并进一个事务后，
// 单写连接（SetMaxOpenConns(1)）下的吞吐不再被钉在落库速率上。
//
// 事务是**全有或全无**：任一行 INSERT 失败（主键冲突等）整个事务回滚，
// 调用方必须把整批当作「全部未落库」处理。
func (s *Store) CreateUsageRecordsBatched(ctx context.Context, recs []*UsageRecord) error {
	if len(recs) == 0 {
		return nil
	}
	// 单条直接走原路径：批量构造（拼 VALUES、分配 args）反而比一次
	// Exec 慢，且引入一条需要单独维护的代码路径毫无收益。
	if len(recs) == 1 {
		return s.CreateUsageRecord(ctx, recs[0])
	}

	now := time.Now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // 已提交时是 no-op

	var (
		sb   strings.Builder
		args = make([]any, 0, len(recs)*usageInsertColumns)
	)
	sb.WriteString(`INSERT INTO usage_records
		(id, ts, access_key_id, user_id, public_model, provider_id, provider_name,
		 upstream_model, ingress_protocol, upstream_protocol, stream, input_tokens, output_tokens, total_tokens,
		 reasoning_tokens, cached_tokens, cached_creation_tokens, usage_state, status, http_status,
		 error_code, error_detail, latency_ms, ttfb_ms, request_id, request_ip, effort, key_name,
		 route_trace) VALUES `)

	for i, r := range recs {
		if i > 0 {
			sb.WriteByte(',')
		}
		clampUsageTokens(r)
		if r.Ts == 0 {
			r.Ts = now
		}
		sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
		args = append(args, usageInsertArgs(r)...)
	}

	if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
		return err
	}
	return tx.Commit()
}

// usageInsertColumns 是 usage_records 写入路径的列数（仅用于容量预估）。
const usageInsertColumns = 29

// usageInsertArgs 把一条记录摊成 INSERT 的绑定参数（顺序与列清单一致）。
func usageInsertArgs(r *UsageRecord) []any {
	stream := 0
	if r.Stream {
		stream = 1
	}
	return []any{
		r.ID, r.Ts, r.AccessKeyID, nullIfEmpty(r.UserID), r.PublicModel,
		r.ProviderID, nullIfEmpty(r.ProviderName), r.UpstreamModel, r.IngressProtocol,
		nullIfEmpty(r.UpstreamProtocol), stream,
		r.InputTokens, r.OutputTokens, r.TotalTokens,
		r.ReasoningTokens, r.CachedTokens, r.CachedCreationTokens, r.UsageState, r.Status,
		r.HTTPStatus, nullIfEmpty(r.ErrorCode), nullIfEmpty(r.ErrorDetail),
		r.LatencyMs, r.TTFBMs, nullIfEmpty(r.RequestID), nullIfEmpty(r.RequestIP),
		nullIfEmpty(r.Effort), nullIfEmpty(r.KeyName), nullIfEmpty(r.RouteTrace),
	}
}

type UsageStats struct {
	TotalRequests int64
	SuccessCount  int64
	CanceledCount int64
	TotalTokens   int64
	InputTokens   int64
	OutputTokens  int64
	CachedTokens  int64
	// CachedCreationTokens 是写入缓存的输入 token 累计（Anthropic
	// cache_creation_input_tokens）。它已含在 InputTokens 内，单独成列是为了
	// 让「命中率」与「写入量」可以分开看：命中率的分母仍是全部输入
	// （含写入），而写入量本身是成本分析的另一维。
	CachedCreationTokens int64
	ErrorCount           int64
	// CacheHitRate 是缓存命中率（0~1）：cached_tokens / input_tokens。
	// 分母用 input_tokens 而非 total_tokens —— 缓存命中衡量的是输入侧，
	// 输出 token 与缓存无关，计入分母只会稀释指标。分子分母的语义前提：
	// 两个上游协议的 cached 都 ⊆ input（chat 的
	// prompt_tokens_details.cached_tokens、anthropic 被 SDK 折进 input 的
	// cache_read/cache_creation），故比值恒 ≤ 1。并入本查询是为了省掉对
	// 同一区间的第二次全扫（此前的 stats 页要为它单独再扫一遍 usage_records）。
	CacheHitRate float64
	// LastSuccessAt 是所选区间内最近一次成功请求的时间（毫秒）；0 = 无成功请求。
	// 与 ErrorCount 同源，供总览的“需要处理”直接判断服务是否真的跑通过。
	LastSuccessAt int64
	// FirstRecordAt 是所选区间内最早已有记录的时间（毫秒）；0 = 区间无记录。
	FirstRecordAt int64
	// TTFBMs / TtfbSamples 是**所选区间**内成功流式请求的首字延迟：
	// 分子是成功请求 ttfb 的累加值，分母是真正测到首字的成功请求数。
	TtfbMs      float64
	TtfbSamples int64
	// TokensPerSec / ThroughputSamples 是**所选区间**内成功请求的输出速度：
	// 用输出 token 总和 / 成功请求耗时总和加权，避免单次快慢请求带偏。
	TokensPerSec      float64
	ThroughputSamples int64
	// GenMs / GenSamples 是**首字之后**的生成耗时：成功请求的
	// (latency - ttfb) 之和 / 样本数。TtfbMs + GenMs ≈ 平均总耗时。
	//
	// 为什么把两段拆开：TTFB 只回答「等多久开始吐字」，而用户体感的「慢」
	// 往往在生成阶段（模型吐字慢、长输出的长尾）。合成一个「平均总耗时」，
	// 这两种故障在界面上就分不出来，排查时得先猜是哪一段。
	//
	// 样本口径与 TtfbSamples 对齐（成功 + 测到过首字 + latency>ttfb）：
	// 没有首字就没有「首字之后」可言，两者一起为 0 时界面显示「—」。
	GenMs      float64
	GenSamples int64
}

// GetUsageStats 返回累计统计。from/to 为毫秒时间戳，0 表示不设该边界
// （from=0 即统计全部历史）。ErrorCount 排除 canceled：那是「客户端主动断开」，
// 既不是上游故障也不是本网关的失败，算进错误率只会让成功率虚低。
// 仪表盘需要精确成功率的，请用 SuccessCount + ErrorCount 作分母；
// CanceledCount 单独返回，不能把它算进成功或失败。
//
// scopeUserID 非空时只统计该用户的用量（多用户改造的作用域收窄）。
// 空串 = 全局（admin 视角）。**这个参数不能省略** —— 它由
// admin.callerScope 提供，是普通用户看不到全局数据的唯一保障。
//
// 数据源是 UsageSource（明细 ∪ 日归档）：只查明细的话，30 天后每次剪枝
// 都会让这个数字**自动变小**，总览「全部」档就成了数据丢失而非优化。
func (s *Store) GetUsageStats(ctx context.Context, from, to int64, scopeUserID string) (*UsageStats, error) {
	var stats UsageStats
	src, args := UsageSource(UsageFilter{From: from, To: to, UserID: scopeUserID})
	err := s.read.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(u.n), 0), `+UsageSumExpr("total_tokens", "u")+`,
		        `+UsageSumExpr("input_tokens", "u")+`, `+UsageSumExpr("output_tokens", "u")+`,
		        `+UsageSumExpr("cached_tokens", "u")+`,
		        `+UsageSumExpr("cached_creation_tokens", "u")+`,
		        COALESCE(SUM(u.n_err), 0),
		        COALESCE(SUM(u.cached_tokens) * 1.0 / NULLIF(SUM(u.input_tokens), 0), 0),
		        COALESCE(SUM(u.n_ok), 0),
		        COALESCE(SUM(u.n), 0) - COALESCE(SUM(u.n_ok), 0) - COALESCE(SUM(u.n_err), 0),
		        COALESCE(SUM(u.ttfb_ok_sum) * 1.0 / NULLIF(SUM(u.n_ttfb_ok), 0), 0),
		        COALESCE(SUM(u.n_ttfb_ok), 0),
		        COALESCE(SUM(CASE WHEN u.out_ok > 0 AND u.lat_ok > 0 THEN u.out_ok ELSE 0 END) * 1000.0
		                 / NULLIF(SUM(CASE WHEN u.out_ok > 0 AND u.lat_ok > 0 THEN u.lat_ok ELSE 0 END), 0), 0),
		        COALESCE(SUM(u.n_ok_speed), 0),
		        `+UsageRatioExpr("gen_ok_sum", "n_gen_ok", "u")+`,
		        COALESCE(SUM(u.n_gen_ok), 0),
		        CASE WHEN COALESCE(SUM(u.n_ok), 0) > 0
		             THEN COALESCE(MAX(CASE WHEN u.n_ok > 0 THEN u.bucket_ts END), 0)
		             ELSE 0 END,
		        COALESCE(MIN(CASE WHEN u.n > 0 THEN u.bucket_ts END), 0)
		   FROM `+src,
		args...).
		Scan(&stats.TotalRequests, &stats.TotalTokens, &stats.InputTokens, &stats.OutputTokens, &stats.CachedTokens, &stats.CachedCreationTokens, &stats.ErrorCount, &stats.CacheHitRate,
			&stats.SuccessCount, &stats.CanceledCount, &stats.TtfbMs, &stats.TtfbSamples, &stats.TokensPerSec, &stats.ThroughputSamples,
			&stats.GenMs, &stats.GenSamples,
			&stats.LastSuccessAt, &stats.FirstRecordAt)
	if err != nil {
		return nil, err
	}
	return &stats, nil
}

// GetRecentThroughput 返回最近若干次成功调用的平均输出速度（token/s）。
// 用聚合口径（输出 token 之和 / 延迟之和），比逐条速率平均更稳，不会被单次快慢请求带偏。
// 只统计 status='ok' 且确有输出、确有耗时的记录；不足样本时返回 0。
//
// scopeUserID 非空时只看该用户的最近记录（作用域收窄，用途同 GetUsageStats）。
func (s *Store) GetRecentThroughput(ctx context.Context, limit int, scopeUserID string) (float64, error) {
	if limit <= 0 {
		limit = 50
	}
	userCond, args := scopeClause("", scopeUserID)
	var v float64
	err := s.read.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(output_tokens) * 1000.0 / NULLIF(SUM(latency_ms), 0), 0)
		   FROM (SELECT output_tokens, latency_ms FROM usage_records
		          WHERE status = 'ok' AND output_tokens > 0 AND latency_ms > 0`+userCond+`
		          ORDER BY ts DESC LIMIT ?)`, append(args, limit)...).
		Scan(&v)
	if err != nil {
		return 0, err
	}
	return v, nil
}

// scopeClause 构造「按用户收窄」的 AND 条件片段（含前导 AND）。
//
// prefix 是列限定前缀（"u." 或空）。scopeUserID 为空时返回空串 ——
// 那是 admin 语义。**调用方必须确保这个空值来自 callerScope 而非漏传**。
func scopeClause(prefix, scopeUserID string) (string, []any) {
	if scopeUserID == "" {
		return "", nil
	}
	return " AND " + prefix + "user_id = ?", []any{scopeUserID}
}

// ModelStat 是单个上游模型的运行时统计（只来自历史 usage_records，不做探测）。
type ModelStat struct {
	Tps           float64 // 近 5 次可测调用的平均输出速度（token/s）
	TtfbMs        float64 // 近 5 次可测调用的平均首字延迟（毫秒）
	SuccessRate   float64 // 近 100 次调用的成功率（0~1）
	SuccessSample int     // 成功率样本量（≤100）；>0 说明该模型被调用过
}

// throughputWindow 界定「近期表现」类统计（模型速度/成功率/TTFB）的回看窗口。
const throughputWindow = 30 * 24 * time.Hour

// ListModelThroughput 返回某上游下每个 model_id 的近期速度（近 5 次）与成功率（近 100 次）。
// 用窗口函数按模型分区取最近 N 条：速度只统计成功且有输出/耗时的记录，
// 成功率 = 最近 100 次里 status='ok' 的占比。未调用过的模型不出现在结果里。
//
// 统计范围限定近 throughputWindow：窗口函数要对该 provider 的全部历史排序，
// 调用量大的 provider 积累几十万行后，挂在本查询上的
// GET /providers/{id}/models 每次打开模型页都会全表扫一遍 —— 而它持着唯一的
// DB 连接（SetMaxOpenConns(1)），会直接阻塞配额预检与用量写入。
// 「近期表现」本来就只关心最近的数据，超窗的老记录没有统计价值。
func (s *Store) ListModelThroughput(ctx context.Context, providerID string) (map[string]ModelStat, error) {
	cutoff := time.Now().Add(-throughputWindow).UnixMilli()
	rows, err := s.read.QueryContext(ctx,
		`WITH base AS (
		   SELECT upstream_model, ts, output_tokens, latency_ms, ttfb_ms,
		          CASE WHEN status = 'ok' THEN 1 ELSE 0 END AS is_ok,
		          CASE WHEN status = 'ok' AND output_tokens > 0 AND latency_ms > 0 THEN 1 ELSE 0 END AS is_meas,
		          CASE WHEN status = 'ok' AND ttfb_ms > 0 THEN 1 ELSE 0 END AS is_ttfb
		     FROM usage_records
		    WHERE provider_id = ? AND status <> 'canceled' AND ts >= ?
		 ),
		 ranked AS (
		   SELECT upstream_model, output_tokens, latency_ms, ttfb_ms, is_ok, is_meas, is_ttfb,
		          ROW_NUMBER() OVER (PARTITION BY upstream_model ORDER BY ts DESC) AS rn_all,
		          ROW_NUMBER() OVER (PARTITION BY upstream_model, is_meas ORDER BY ts DESC) AS rn_meas,
		          ROW_NUMBER() OVER (PARTITION BY upstream_model, is_ttfb ORDER BY ts DESC) AS rn_ttfb
		     FROM base
		 )
		 SELECT upstream_model,
		        COALESCE(SUM(CASE WHEN is_meas = 1 AND rn_meas <= 5 THEN output_tokens END) * 1000.0
		                 / NULLIF(SUM(CASE WHEN is_meas = 1 AND rn_meas <= 5 THEN latency_ms END), 0), 0) AS tps,
		        COALESCE(SUM(CASE WHEN rn_all <= 100 AND is_ok = 1 THEN 1 ELSE 0 END) * 1.0
		                 / NULLIF(SUM(CASE WHEN rn_all <= 100 THEN 1 ELSE 0 END), 0), 1) AS success_rate,
		        SUM(CASE WHEN rn_all <= 100 THEN 1 ELSE 0 END) AS sample_n,
		        COALESCE(AVG(CASE WHEN is_ttfb = 1 AND rn_ttfb <= 5 THEN ttfb_ms END), 0) AS ttfb_ms
		   FROM ranked
		  GROUP BY upstream_model`, providerID, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]ModelStat)
	for rows.Next() {
		var model string
		var st ModelStat
		if err := rows.Scan(&model, &st.Tps, &st.SuccessRate, &st.SuccessSample, &st.TtfbMs); err != nil {
			return nil, err
		}
		out[model] = st
	}
	return out, rows.Err()
}
