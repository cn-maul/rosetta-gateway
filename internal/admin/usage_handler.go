package admin

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/identity"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

type UsageHandler struct {
	store *store.Store
	// cfg 提供「手动归档」的默认保留天数。定时剪枝走的是
	// config.UsageRetentionDays（cmd/gateway 的后台循环），两者必须是
	// 同一个来源：曾把手动端点写死 30 天，于是配置了
	// usage_retention_days=7 的部署点一下设置页的「立即归档剪枝」就多删
	// 23 天明细，而隔天定时任务又只按 7 天跑 —— 数据缺口既无声又不可逆。
	cfg *config.Config
}

// NewUsageHandler 构造用量 handler。cfg 可为 nil（测试与探针路径），
// 此时手动归档回落到 store.DefaultRetentionDays。
func NewUsageHandler(st *store.Store, cfg ...*config.Config) *UsageHandler {
	h := &UsageHandler{store: st}
	if len(cfg) > 0 {
		h.cfg = cfg[0]
	}
	return h
}

// 用量查询的分页口径：默认 100，上限 1000（与 History 一致）。
const (
	defaultUsageLimit = 100
	maxUsageLimit     = 1000
)

// exportTimeout 是 CSV 导出的总预算。
//
// 导出会流式扫 usage_records（最重的聚合之外唯一会把整段结果搬进响应的
// 端点）。给它一个上限，客户端断开或超时后查询立刻停：读池只有 4 条连接，
// 一个跑飞的全表扫描就够把管理面拖慢一个数量级。
const exportTimeout = 60 * time.Second

// clampLimit 解析并钳制 limit。
//
// 必须钳制：SQLite 的 `LIMIT -1` 语义是「不限制」，而 strconv.ParseInt("-1")
// 恰好得到 -1 —— `limit=-1` 会静默拉全表，`limit=999999999` 同理把整表
// 物化进内存。所有分页端点都走这里，避免各 handler 各写一遍。
func clampLimit(raw string, def, max int64) int64 {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// queryRangeExplicit 解析 from/to，并区分「显式传 from=0（=全部历史）」与
// 「未传 from（=取默认 window）」。总览页的「全部」档需要前者。
// 返回 (from, to, explicit)；explicit 为 true 表示请求里带了 from 参数。
//
// 解析失败必须显式报错，不能像旧实现那样把错误丢进 `_` 后置 0 ——
// `?from=abc` 会让 from=0，而「from=0 且 explicit」本会被解读为「全部历史」——
// 不生成 ts >= ? 下界，直接退化成全表扫描。usage_records 没有保留策略、
// 行数无上界，全表聚合是本项目最重的一条查询。
//
// # 唯一的区间解析入口（2026-10-10）
//
// 此前还有一个 queryRange，它把显式 from=0 回落成默认窗口，于是
// 「全部历史」静默变成「最近 7 天」。/stats 用的是本函数、history 与 CSV
// 用的是那个错的 —— 两边对同一个「全部」给出不同结果。现已全部收敛到本函数，
// 那个错的一并删除：留着它等于留一个「看起来能用、实际静默给错数据」的坑。
func queryRangeExplicit(q url.Values, window time.Duration) (from, to int64, explicit bool, err error) {
	rawFrom := q.Get("from")
	from, err = parseOptionalUnixMilli(rawFrom, "from")
	if err != nil {
		return 0, 0, false, err
	}
	to, err = parseOptionalUnixMilli(q.Get("to"), "to")
	if err != nil {
		return 0, 0, false, err
	}
	explicit = rawFrom != ""
	if !explicit {
		from = time.Now().Add(-window).UnixMilli()
	}
	if to == 0 {
		to = time.Now().UnixMilli()
	}
	if err := validateRange(from, to); err != nil {
		return 0, 0, false, err
	}
	return from, to, explicit, nil
}

// validateRange 拒绝反区间（from > to）。
//
// from > to 的查询在 SQL 里恒为空集，返回 200 只会让人以为「这个时段
// 真的没有调用」—— 而实际是参数写反了。运维排查时会先去怀疑采集或剪枝，
// 唯独不会怀疑自己把两个时间戳填反了。
//
// 校验必须放在**区间解析的公共入口**：/stats 早就单独校验过（它不走
// queryRangeExplicit），而 6 个 usage 端点全走这里，此前只在 /stats 拦，
// 于是同一个错误参数在 /stats 报 400、在 /usage 报 200 空表（CSV 更是
// 只给一行表头）。
//
// from=0（显式「全部历史」）不参与比较：它不是时间点而是「不设下界」。
func validateRange(from, to int64) error {
	if from > 0 && to > 0 && from > to {
		return fmt.Errorf("from must not be greater than to")
	}
	return nil
}

// groupFilter 是 by-* 端点用的条件构造：与 usageFilter 同源、同一套语义，
// 但不带明细独有的那三个维度过滤（by-* 的过滤维度就是分组维度本身，
// 另加过滤会与 GROUP BY 打架）。
//
// from=0 且 explicit 时表示「全部历史」（不设下界）；否则按 from/to 过滤。
//
// scopeUserID 与 usageFilter 同义：非空时强制按 user_id 收窄。
// **每个 by-* 端点都必须过这里** —— 漏掉一个，对应的端点就会把全局数据
// 暴露给普通用户（白名单前缀只保证「能进来」，不保证「只看到自己的」）。
func groupFilter(from, to int64, explicit bool, scopeUserID string) (where string, args []any, f store.UsageFilter) {
	q := url.Values{} // 无额外维度过滤
	return usageFilter(from, to, explicit, q, scopeUserID)
}

// usageFilter 构造明细查询的 WHERE，并把同一组条件翻译成 store.UsageFilter
// 供聚合查询（by-*）复用。
//
// 之所以一次返回两种形态：明细列表与聚合合计**必须落在同一组过滤条件上**。
// 之前靠的是「两处各拆一遍参数」，那正是 usageFilter 这类单一构造点要消灭的
// 重复；现在多返回一个结构体仍然只有一处拆解，且改条件只需改这一处。
//
// 只构造一次、两处复用。分开拼两份迟早会漂移 —— 任一分支只取 from/to 而丢掉
// key_id / model / provider_id，就会静默返回全量数据。
//
// explicit && from==0 → 「全部历史」（不设下界），与 by-* 端点同口径，
// 避免同名参数在不同端点语义相反。
//
// # scopeUserID：多用户改造的权限收窄（最要命的一类漏洞）
//
// 传入非空值时**强制**追加 `user_id = ?`。这是所有用量端点
// （by-key / by-model / by-provider / by-day / by-user / History / CSV）
// 共用的唯一 WHERE 构造点 —— 收在这里而不是各 handler 里，
// 是因为**漏一处就是数据泄露**，而漏写是这类改动最常见的失误。
//
// 空值 = admin（不加过滤）。调用方用 callerScope 决定传什么。
func usageFilter(from, to int64, explicit bool, q url.Values, scopeUserID string) (where string, args []any, f store.UsageFilter) {
	f = store.UsageFilter{UserID: scopeUserID}
	if explicit && from == 0 {
		// 「全部历史」：from 不设下界。明细侧与聚合侧都不收下界。
		from = 0
	} else {
		f.From = from
	}
	f.To = to

	conds := []string{"ts <= ?"}
	args = []any{to}
	if from > 0 {
		conds = append([]string{"ts >= ?"}, conds...)
		args = append([]any{from}, args...)
	}
	// 权限过滤放在**用户显式过滤条件之前**：这样即使请求带了
	// ?key_id=别人的key，也只会得到空集而不是别人的记录 ——
	// AND 是可交换的，但顺序影响的是索引选择，先user_id 走索引更快。
	if scopeUserID != "" {
		conds = append(conds, `user_id = ?`)
		args = append(args, scopeUserID)
	}
	for _, flt := range []struct{ param, col string }{
		{"key_id", "access_key_id"},
		{"model", "public_model"},
		{"provider_id", "provider_id"},
	} {
		if v := q.Get(flt.param); v != "" {
			conds = append(conds, flt.col+` = ?`)
			args = append(args, v)
		}
	}
	// 明细侧要按原始 user_id 过滤（列可空），而聚合侧走 UsageSource
	// 内部统一的 COALESCE 归一，两边语义等价：usage_records 里的
	// NULL user_id 归一后是 ''，不会匹配任何真实用户 id。
	f.KeyID = q.Get("key_id")
	f.PublicModel = q.Get("model")
	f.ProviderID = q.Get("provider_id")
	return " WHERE " + strings.Join(conds, " AND "), args, f
}

// callerScope 决定本次请求能看到谁的数据。
//
// admin（含引导态合成用户）返回空串 = 不限制；普通用户返回自己的 id。
//
// 为什么不从 query参数里读 ?user_id=：那等于任何普通用户都能
// 传别人的 id 来看数据。作用域只能由**服务端**根据会话身份判定。
func callerScope(r *http.Request) string {
	me := identity.UserFromContext(r.Context())
	if me == nil {
		// 没有身份：给一个不可能匹配任何行的哨兵值。
		// 刻意**不返回空串**（那是 admin 语义），否则未鉴权请求会看到全量。
		return "\x00none"
	}
	// 空 ID **不**当admin（fail-closed）：返回哨兵值而非空串，
	// 空串是 admin 语义（不限作用域）。统一认证后该状态不可达，
	// 但留着等于给「拿不到身份」发一张全量通行证。
	if me.ID == "" {
		return "\x00none"
	}
	if me.IsAdmin() {
		return "" // admin
	}
	return me.ID
}

// usageHistoryEntry 是「调用历史」表格的一行：一次真实请求的精简视图。
// KeyName 来自 access_keys（密钥被删后为空，前端回退显示 KeyID）。
// @ts-type UsageHistoryEntry
type usageHistoryEntry struct {
	Ts            int64  `json:"ts"`
	PublicModel   string `json:"public_model"`
	UpstreamModel string `json:"upstream_model"`
	ProviderID    string `json:"provider_id"`
	// ProviderName 是落库当时的 provider 展示名。旧记录没有固化值时为空，
	// 前端回退到 ProviderID —— 不能 JOIN 当前 providers 行，否则改一次名
	// 就把全部历史记录改写成「新名字」。
	ProviderName    string `json:"provider_name"`
	IngressProtocol string `json:"ingress_protocol"`
	// UpstreamProtocol 是实际目标的上游协议；IngressProtocol 是客户端入口
	// 协议。列表把两者上下排显示，才能看出「Responses 进、Chat 出」这类
	// 协议转换。
	UpstreamProtocol string `json:"upstream_protocol"`
	KeyName          string `json:"key_name"`
	KeyID            string `json:"key_id"`
	// UserID / UserName 是这条调用的归属用户（usage_records.user_id 冗余固化）。
	//
	// # 为什么调用历史要带用户
	//
	// 密钥名**没有唯一约束**（access_keys.name 只是 TEXT NOT NULL），
	// 两个用户各建一把都叫「主力」是完全合法的。此时只显示 key_name 的
	// 历史表里，两条记录看起来一模一样，管理员无法判断这条到底是谁调的。
	// 归属用户是密钥之外唯一能区分它们的维度。
	//
	// UserName 是**当前**用户名（users.username，可改）；用户已被删除时为空，
	// 前端回退显示 UserID —— 与 key_deleted 一样，留白会被误读成「无归属」。
	UserID   string `json:"user_id"`
	UserName string `json:"user_name"`
	// KeyDeleted / ProviderDeleted 说明这一行指向的密钥 / 上游**已经不在库里**了。
	//
	// # 为什么这件事必须由后端回答
	//
	// 名字是落库时固化的（key_name / provider_name），所以「已删除」并不会
	// 让名字消失 —— 但它也不足以判断对象还在不在：前端拿不到 access_keys 与
	// providers 的当前状态，只能靠「名字为空」猜，而空名字既可能是旧记录
	// 也可能是被删。两个 EXISTS 子查询把这件事问清楚，界面才能显示
	// 「已删除 · 腾讯WorkBuddy」而不是把那串 id 当成名字。
	KeyDeleted      bool  `json:"key_deleted"`
	ProviderDeleted bool  `json:"provider_deleted"`
	InputTokens     int64 `json:"input_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
	// OutputTokens 是本次**生成**出来的 token 数（2026-10-11 新增）。
	//
	// 为什么必须单独下发、不能拿 TotalTokens 顶替：TotalTokens = 输入 + 输出，
	// 而输入 token 是请求侧送进去的、不是模型"吐"出来的。用总量算速度会把
	// 速度虚高好几倍（一个 1 万输入 / 2 百输出的请求，用总量算出来的"速度"
	// 是真实生成速度的 50 倍），而表格里那一列只有数字、看不出错。
	OutputTokens int64 `json:"output_tokens"`
	// CachedTokens / ReasoningTokens 是同一份 usage 里的细分计数：
	// 前者解释缓存命中，后者解释思考模型的隐式输出。历史页把它们放在
	// 详情里，排障时不必再回数据库拼一次原始记录。
	CachedTokens int64 `json:"cached_tokens"`
	// CachedCreationTokens 是写入缓存的输入 token（Anthropic
	// cache_creation_input_tokens）。与 CachedTokens 分开，才能区分
	// 「读缓存省下的」和「这次写入缓存的」。
	CachedCreationTokens int64 `json:"cached_creation_tokens"`
	ReasoningTokens      int64 `json:"reasoning_tokens"`
	// Tps 是本次请求的平均输出速度（token/s），**由后端算好**（2026-10-11 新增）。
	//
	// # 为什么在后端算而不是前端拿 output_tokens/latency_ms 现算
	//
	// 口径必须与总览页「平均速度」逐字一致，否则同一批请求会在两个页面给出
	// 两个数，而这种偏差没有任何迹象。总览页读的是 store.GetRecentThroughput，
	// 其公式是 `SUM(output_tokens) * 1000.0 / NULLIF(SUM(latency_ms), 0)`
	// —— 单条记录下 SUM 退化，等价于 `output_tokens * 1000 / latency_ms`。
	// 把这条公式写在后端、紧挨着 tpsFor 的注释，全项目只有一处实现；
	// 放前端就等于让 TS 与 SQL 各持一份同样的公式，改一处忘一处时
	// 两个页面会静默分叉。
	//
	// 除零/无样本的边界同理：`NULLIF(...,0)` 那半边保护只存在于后端，
	// 前端复刻一份就要在 JS 里再写一次 `latency_ms > 0` 判断。
	//
	// # 0 值语义：不是「速度为零」，而是「没有可算的样本」
	//
	// 上游没报 usage（output_tokens=0）、非流式短请求、或错误请求
	// （latency_ms=0）时这里恒为 0，前端据此显示 '—' 而不是 '0.0'。
	//
	// 为什么不能显示 0.0：本列的可算样本里 tps 恒 > 0（分子分母都 > 0 的
	// 商不可能为 0），所以 0.0 只可能来自"没有样本"。把它印成 0.0 会被读成
	// 「这次生成极慢」，而真相是「这次压根没有能算速度的数据」—— 与
	// GetRecentThroughput 用 NULLIF 挡住除零是同一个意图：
	// 宁可说"不知道"，也不给一个会被误读的数。
	Tps       float64 `json:"tps"`
	TTFBMs    int64   `json:"ttfb_ms"`
	LatencyMs int64   `json:"latency_ms"`
	Status    string  `json:"status"`
	// Stream 标记这次调用是否为流式（2026-10-10 新增）。
	//
	// 为什么必要：流式与非流式的**首字时间含义完全不同** —— 非流式的 ttfb
	// 大致等于总耗时（响应一次性回来），而流式的 ttfb 是「多久出第一个字」。
	// 两者混在同一列里、不加标注，运维看到「首字 15 秒」无法判断是模型慢
	// 还是压根没用流式。
	Stream bool `json:"stream"`
	// HTTPStatus / ErrorCode / ErrorDetail 是失败三件套（2026-10-14 新增）。
	//
	// 为什么三个都下发：只有 status（ok/error/truncated…）回答不了
	// 「为什么失败」。HTTPStatus 给量级（429 限流 vs 401 换 key vs 5xx 上游坏了），
	// ErrorCode 给归一化短码，ErrorDetail 给上游原文（脱敏+截断后）。
	// TransportError 没有上游正文时，这里保存底层 DNS / TCP / TLS /
	// proxy / timeout 原因；流式失败保存截断、溢出或空闲超时的判定。
	// 前端把它们挂在失败徽章的 title 上 —— 成功记录三者皆空，不占显示。
	//
	// 注意 ErrorDetail 只存在于明细层（随保留期一起剪枝）：30 天前的
	// 失败只有短码没有原文，UI 文案要能自洽。
	HTTPStatus  int    `json:"http_status"`
	ErrorCode   string `json:"error_code,omitempty"`
	ErrorDetail string `json:"error_detail,omitempty"`
	// RouteTrace 是失败决策轨迹（2026-10-17）：链上每个目标的决策与原因，
	// 形如 "1:deepseek/deepseek-chat -> fail_switch:upstream_error;
	// 2:openai/gpt-4o -> ok"。只在发生过转移或非首跳结束时才有内容。
	// 它回答的是 ErrorCode 回答不了的问题：这次为什么走了备用上游、
	// 或者为什么明明失败了却没有换上游。
	RouteTrace string `json:"route_trace,omitempty"`
	// RequestID 是网关/上游链路使用的请求标识，详情抽屉里用于和日志对号。
	// 旧记录可能没有值，因此空串是正常的“未记录”，不是损坏。
	RequestID string `json:"request_id"`
	// RequestIP 是这次请求的客户端地址，落库时固化。它来自入口处的
	// httpx.ClientIPOf（可信代理链已解析），不是上游地址；旧记录为空。
	RequestIP string `json:"request_ip"`
	// Effort 是这次调用**实际下发**给上游的思考档位（已按模型能力夹取），
	// 空串 = 没思考。unknown 之外的值（minimal/low/medium/high/xhigh/max）
	// 原样来自请求；anthropic 预算透传记成 "budget:<tokens>"。
	//
	// 存夹取后的档位而不是客户端要的档位：客户端要 high、模型只支持到
	// medium 时，列表里写 high 就是在骗人。
	Effort string `json:"effort"`
}

// usageHistoryColumns / usageHistoryJoins 是 History 与 CSV 共用的读取口径。
//
// 两处以前各写一份 SELECT，新增字段时只改页面接口、忘了 CSV 的情况很难
// 在编译期发现；把列顺序与 FROM 收成一处后，页面和导出件读到的就是同一批
// 事实。CSV 表头仍保持原列的前 14 个下标不变，新列追加在末尾。
const (
	usageHistoryColumns = `u.ts, u.public_model, u.upstream_model,
		COALESCE(u.provider_id, ''), COALESCE(u.provider_name, ''),
		COALESCE(u.ingress_protocol, ''), COALESCE(u.upstream_protocol, ''),
		COALESCE(NULLIF(u.key_name, ''), a.name, ''), u.access_key_id,
		u.input_tokens, u.output_tokens, u.total_tokens,
		u.cached_tokens, u.cached_creation_tokens, u.reasoning_tokens,
		u.ttfb_ms, u.latency_ms, u.status, u.stream,
		u.http_status,
		COALESCE(u.error_code, ''), COALESCE(u.error_detail, ''),
		COALESCE(u.route_trace, ''), COALESCE(u.request_id, ''),
		COALESCE(u.request_ip, ''), COALESCE(u.effort, ''),
		CASE WHEN COALESCE(u.access_key_id, '') <> '' AND a.id IS NULL THEN 1 ELSE 0 END,
		CASE WHEN COALESCE(u.provider_id, '') <> '' AND p.id IS NULL THEN 1 ELSE 0 END,
		COALESCE(u.user_id, ''), COALESCE(ur.username, '')`
	// LEFT JOIN 而不是每行一次 NOT EXISTS 子查询：CSV 一页 1000 行就是
	// 1000 次 providers 主键查找，而 LEFT JOIN 只查一次。
	usageHistoryJoins = ` LEFT JOIN providers p ON p.id = u.provider_id
		LEFT JOIN access_keys a ON a.id = u.access_key_id
		LEFT JOIN users ur ON ur.id = u.user_id`
)

type usageHistoryScanner interface {
	Scan(dest ...any) error
}

func scanUsageHistoryEntry(scanner usageHistoryScanner, e *usageHistoryEntry) error {
	return scanner.Scan(
		&e.Ts, &e.PublicModel, &e.UpstreamModel, &e.ProviderID, &e.ProviderName,
		&e.IngressProtocol, &e.UpstreamProtocol,
		&e.KeyName, &e.KeyID, &e.InputTokens, &e.OutputTokens, &e.TotalTokens,
		&e.CachedTokens, &e.CachedCreationTokens, &e.ReasoningTokens, &e.TTFBMs, &e.LatencyMs,
		&e.Status, &e.Stream, &e.HTTPStatus, &e.ErrorCode, &e.ErrorDetail,
		&e.RouteTrace, &e.RequestID, &e.RequestIP, &e.Effort,
		&e.KeyDeleted, &e.ProviderDeleted,
		&e.UserID, &e.UserName,
	)
}

// tpsFor 计算单条请求的平均输出速度（token/s）；无样本时返回 0。
//
// # 公式来源（不许在这里"顺手改进"）
//
// 逐字取自 store.GetRecentThroughput：
//
//	SUM(output_tokens) * 1000.0 / NULLIF(SUM(latency_ms), 0)
//
// 单条记录下两个 SUM 各自退化成该行自己的列，于是得到
// `output_tokens * 1000 / latency_ms`。这是刻意的：表格每行的速度与
// 总览页的「平均速度」必须是同一套算法，否则同一批请求会出现两个数
// （表格逐行平均 ≠ 总量加权平均），而对不上时没人知道该信哪个。
//
// # 口径的一个已知性质（不是缺陷）
//
// 分母用 latency_ms —— **总耗时**，含首字延迟与输入处理时间，不是纯粹的
// 解码时长。所以这个数系统性略低于"吐字速率"。保持它是对的：改成分母
// 只取 (latency - ttfb) 会让本列与总览页立刻分叉，而分叉的代价大于
// 「略保守」这点偏差。
//
// # 为什么 latency_ms <= 0 或 output_tokens <= 0 直接返回 0
//
// latency_ms=0 是真会出现的（错误请求在触碰上游前就返回，没走计时），
// 直接相除会得到 +Inf 并序列化成 JSON 里非法的 `Inf` 字面量 —— 前端
// JSON.parse 会当场抛错，整张表打不开。这与 GetRecentThroughput 的
// NULLIF(SUM(latency_ms), 0) 是同一处保护。
func tpsFor(outputTokens, latencyMs int64) float64 {
	if outputTokens <= 0 || latencyMs <= 0 {
		return 0
	}
	return float64(outputTokens) * 1000 / float64(latencyMs)
}

// usageHistoryResponse 是「调用历史」的分页结果：当页明细 + 过滤后的总条数。
// 前端要靠 total 才能显示「第 x / y 页」并正确禁用翻页按钮。
// @ts-type UsageHistoryPage
type usageHistoryResponse struct {
	Records []usageHistoryEntry `json:"records"`
	Total   int64               `json:"total"`
}

// usageHistoryFilters 组装 History/CSV 共用的过滤子句：时间范围之外支持
// status（精确）、public_model（精确）、access_key_id（精确）、
// user_id（精确，管理员用）。
// 列名是字面量、值全参数化，无注入面。返回 WHERE 子句与配套参数。
// usageHistoryFilters 构造历史/CSV 查询的 WHERE。
//
// scopeUserID 的语义同 usageFilter —— **这里也必须收**，否则
// 普通用户能通过 /admin/api/usage/history 或 history.csv 看到
// 全公司的调用明细（这比看到自己的用量严重得多：明细里有模型名与时间戳，
// 足以推断出同事在做什么项目）。
//
// # userID 与 scopeUserID 为什么是两个参数
//
// scopeUserID 是**权限**：由服务端按会话身份决定，非空即强制收窄。
// userID 是**用户主动选的筛选条件**（管理员在「调用历史」里按人看）。
// 两者都写成 AND，顺序上权限在前：
//   - 管理员：scope 为空，user_id 生效 = 按人筛选；
//   - 普通用户：scope 是自己，即使用 query 传了别人的 user_id，
//     两个条件同时成立才算命中，结果只会是空集 —— 不能靠参数越权。
//
// 把 userID 塞进 scopeUserID 是不行的：那等于让 query 参数决定权限。
func usageHistoryFilters(from, to int64, status, model, keyID, userID, scopeUserID string) (string, []any) {
	conds := []string{"u.ts >= ?", "u.ts <= ?"}
	args := []any{from, to}
	if scopeUserID != "" {
		conds = append(conds, "u.user_id = ?")
		args = append(args, scopeUserID)
	}
	if userID != "" {
		conds = append(conds, "u.user_id = ?")
		args = append(args, userID)
	}
	if status != "" {
		conds = append(conds, "u.status = ?")
		args = append(args, status)
	}
	if model != "" {
		conds = append(conds, "u.public_model = ?")
		args = append(args, model)
	}
	if keyID != "" {
		conds = append(conds, "u.access_key_id = ?")
		args = append(args, keyID)
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// clampOffset 解析分页偏移，钳制为非负；非法输入按 0（首页）。
// 与 clampLimit 同理：负 offset 在 SQLite 里虽是合法语法，但语义诡异，
// 不如在入口处挡掉。
func clampOffset(raw string) int64 {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ExportCSV 以 CSV 流式导出调用明细（与 History 同一套过滤参数，
// 一次最多导 maxUsageLimit 行）。排障取证用：把一段时间的明细拉进表格工具。
// Content-Disposition 带 filename，浏览器直接触发下载。
//
// # 静默截断是排障场景里最贵的一种 bug
//
// 这个端点原本把 limit 拉满到 maxUsageLimit，于是「共 12 万条、导出后只有
// 1000 行」看起来像是「上游只失败过 1000 次」—— 一个被截断的证据被读成了
// 完整的证据。现在上限命中时写 X-Export-Truncated: 1 与 X-Export-Total，
// 让前端能在下载后明确提示「已截断」而不是让人对着一个假象做判断。
func (h *UsageHandler) ExportCSV(w http.ResponseWriter, r *http.Request) {
	// 导出是管理面唯一会「长时间占着读连接」的端点：它会流式扫全表。
	// 用请求上下文派生一个总预算，客户端断开或超时后查询立刻停 —— 否则
	// 浏览器关了、代理先超时了，SELECT 还在读池里跑（读池只有 4 条连接，
	// 几次这样的残留就够把管理面拖慢）。
	//
	// 注意：**响应头一旦写出就无法回滚**。所以超时只保证「不再继续扫」，
	// 中途超时仍会是一个被截断的 CSV —— 这一点无法避免，只能做到不留
	// 后台查询。写出的行数与 X-Export-Total 对不上时，调用方自己就能看出
	// 截断（这也是不把 total 塞进 body 而放响应头的原因）。
	ctx, cancel := context.WithTimeout(r.Context(), exportTimeout)
	defer cancel()

	q := r.URL.Query()
	// 与 History 同一个理由改用 queryRangeExplicit：显式 from=0 是「全部」，
	// 不能被回落成默认 7 天，否则导出的文件与页面上「全部」看到的不一致，
	// 而这种不一致要等对账时才发现（2026-10-10 修复）。
	from, to, _, err := queryRangeExplicit(q, 7*24*time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := clampLimit(q.Get("limit"), maxUsageLimit, maxUsageLimit)
	where, args := usageHistoryFilters(from, to, q.Get("status"), q.Get("model"), q.Get("key_id"), q.Get("user_id"), callerScope(r))

	// 总条数与 History 同源：多一次 COUNT 换来「导出的到底是不是全部」。
	var total int64
	if err := h.store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM usage_records u`+where, args...).Scan(&total); err != nil {
		writeServerError(w, "usage export count", err)
		return
	}

	rows, err := h.store.Reader().QueryContext(ctx,
		// 先在子查询里 LIMIT 再 JOIN：深页 offset 时旧写法要把 offset+limit
		// 行全部 JOIN 一遍再丢掉前 offset 行。rowid 作 tiebreak 让排序直接
		// 走 (ts, rowid) 索引，不再建临时 B 树。
		//
		// 外层**显式**再写一次 ORDER BY：SQL 标准不保证子查询的顺序会被
		// 外层的 LEFT JOIN 保留（当前 SQLite 把子查询当 co-routine 保序，
		// 但这是实现细节，换 JOIN 顺序或升级优化器都可能变）。行数上限
		// 是 limit（≤ maxUsageLimit），多一次排序的代价可以忽略。
		//
		// rowid 必须在子查询里**显式**取别名：`SELECT *` 不包含 rowid，
		// 外层直接写 u.rowid 会报 no such column。别名只用于排序，不参与
		// 列契约，也不会和 usage_records 的任何列重名。
		`SELECT `+usageHistoryColumns+` FROM (SELECT rowid AS __rowid, * FROM usage_records u`+where+
			` ORDER BY u.ts DESC, u.rowid DESC LIMIT ?) u`+usageHistoryJoins+
			` ORDER BY u.ts DESC, u.__rowid DESC`,
		append(args, limit)...)
	if err != nil {
		writeServerError(w, "usage export", err)
		return
	}
	defer rows.Close()

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="usage-history.csv"`)
	w.Header().Set("X-Export-Total", strconv.FormatInt(total, 10))
	if total > limit {
		w.Header().Set("X-Export-Truncated", "1")
	}
	cw := csv.NewWriter(w)
	// 列名与页面表格一一对应：导出件要能独立读懂，缺了 stream/协议/
	// token 细分就得回网关上看，而 CSV 的常见用途恰恰是拿出去单独分析。
	//
	// 新增列一律追加在末尾，原有前 14 列的下标保持不变，避免既有脚本与
	// Excel 模板按下标取值时静默错位。前 14 列分别是：
	// ts/public_model/upstream_model/key_name/key_id/total_tokens/ttfb_ms/
	// latency_ms/status/stream/cost/output_tokens/tps/route_trace。
	// 计费已移除，但 cost 列仍保留在原位置（数据行写空串），这样
	// output_tokens 及之后各列的下标对旧模板保持不变。
	_ = cw.Write([]string{"ts", "public_model", "upstream_model", "key_name", "key_id",
		"total_tokens", "ttfb_ms", "latency_ms", "status", "stream", "cost",
		"output_tokens", "tps", "route_trace", "provider_id", "ingress_protocol",
		"input_tokens", "cached_tokens", "reasoning_tokens", "request_id",
		"http_status", "error_code", "error_detail", "cached_creation_tokens",
		"provider_name", "upstream_protocol", "request_ip", "effort",
		"key_deleted", "provider_deleted", "user_name", "user_id"})
	for rows.Next() {
		var e usageHistoryEntry
		if err := scanUsageHistoryEntry(rows, &e); err != nil {
			return
		}
		e.Tps = tpsFor(e.OutputTokens, e.LatencyMs)
		stream := "false"
		if e.Stream {
			stream = "true"
		}
		// tps 无样本时写空串而不是 0：CSV 是拿去做数值分析的，空单元格会被
		// 读成"缺失"（AVERAGE 等函数自动跳过），而 0 会被算进平均值里、
		// 把整体速度往下拽。页面显示 '—' 与这里留空是同一个意图。
		tps := ""
		if e.Tps > 0 {
			tps = strconv.FormatFloat(e.Tps, 'f', -1, 64)
		}
		_ = cw.Write([]string{
			time.UnixMilli(e.Ts).Format(time.RFC3339),
			csvCell(e.PublicModel), csvCell(e.UpstreamModel),
			csvCell(e.KeyName), csvCell(e.KeyID),
			strconv.FormatInt(e.TotalTokens, 10), strconv.FormatInt(e.TTFBMs, 10),
			strconv.FormatInt(e.LatencyMs, 10), e.Status, stream,
			"", // cost 占位：计费已移除，保留空列以兼容按列下标取值的旧模板
			strconv.FormatInt(e.OutputTokens, 10), tps,
			csvCell(e.RouteTrace),
			csvCell(e.ProviderID), csvCell(e.IngressProtocol),
			strconv.FormatInt(e.InputTokens, 10),
			strconv.FormatInt(e.CachedTokens, 10),
			strconv.FormatInt(e.ReasoningTokens, 10),
			csvCell(e.RequestID), strconv.Itoa(e.HTTPStatus),
			csvCell(e.ErrorCode), csvCell(e.ErrorDetail),
			strconv.FormatInt(e.CachedCreationTokens, 10),
			csvCell(e.ProviderName), csvCell(e.UpstreamProtocol),
			csvCell(e.RequestIP), csvCell(e.Effort),
			strconv.FormatBool(e.KeyDeleted), strconv.FormatBool(e.ProviderDeleted),
			csvCell(e.UserName), csvCell(e.UserID),
		})
	}
	cw.Flush()
}

// csvCell 拦掉电子表格公式注入。
//
// encoding/csv 只做引号与分隔符转义，**不做**公式防护：单元格以
// `=` / `+` / `-` / `@`（或前导制表符、回车）开头时，Excel、LibreOffice、
// Google Sheets 打开文件就会当公式求值。这里导出的字段里至少 key_name 与
// public_model 是**用户可控**的（任何登录用户都能给自己的 key 起名），
// route_trace 则含上游原样文本，于是「用户 A 起一个恶意名字 → 管理员导出
// CSV → 打开即执行」是一条真实路径。
//
// 处置是给危险前缀加一个前导单引号：表格把它当文本，值本身肉眼不变。
// 只对危险首字符生效，正常单元格（时间戳、数字、模型名）完全不受影响。
func csvCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// History 返回调用明细（时间倒序，分页），供「调用历史」页展示。
// 参数：from/to（毫秒时间戳，默认近 7 天）、limit（默认 200，上限 1000）、offset（默认 0）、
// status / model / key_id（可选精确过滤，与 CSV 导出共用同一套过滤，口径一致）。
//
// 排序必须带唯一列兜底（`u.ts DESC, u.id DESC`）：毫秒时间戳在并发下会重复，
// 只按 ts 排序时同值行的相对顺序不确定 —— 配上 OFFSET 分页就会出现
// 「某条记录在两页里各出现一次、另一条被整个跳过」。id 是主键，唯一且稳定，
// 用它当 tiebreaker 才能保证翻页不漏不重。
func (h *UsageHandler) History(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	// 用 queryRangeExplicit 而不是 queryRange：前端的「全部」档发的是
	// from=0，而 queryRange 会把显式 0 回落成默认 7 天 —— 用户选「全部」
	// 实际只看到最近一周，且没有任何提示（2026-10-10 修复）。
	// 与 /stats 现在是同一套口径，「总览选全部」与「历史选全部」一致。
	from, to, _, err := queryRangeExplicit(q, 7*24*time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := clampLimit(q.Get("limit"), 200, maxUsageLimit)
	offset := clampOffset(q.Get("offset"))
	where, args := usageHistoryFilters(from, to, q.Get("status"), q.Get("model"), q.Get("key_id"), q.Get("user_id"), callerScope(r))

	// 总条数单独统计（计数不需要 JOIN access_keys，WHERE 只引用 u 列）。
	var total int64
	if err := h.store.Reader().QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM usage_records u`+where, args...).Scan(&total); err != nil {
		writeServerError(w, "usage history count", err)
		return
	}

	rows, err := h.store.Reader().QueryContext(r.Context(),
		`SELECT `+usageHistoryColumns+` FROM (SELECT rowid AS __rowid, * FROM usage_records u`+where+
			` ORDER BY u.ts DESC, u.rowid DESC LIMIT ? OFFSET ?) u`+usageHistoryJoins+
			` ORDER BY u.ts DESC, u.__rowid DESC`,
		append(args, limit, offset)...)
	if err != nil {
		writeServerError(w, "usage history", err)
		return
	}
	defer rows.Close()

	entries := make([]usageHistoryEntry, 0)
	for rows.Next() {
		var e usageHistoryEntry
		if err := scanUsageHistoryEntry(rows, &e); err != nil {
			writeServerError(w, "usage history scan", err)
			return
		}
		// tps 在 Scan 之后算，不放进 SELECT：公式只有一处（tpsFor），
		// 且 SQL 里再写一遍除法意味着除零保护也要在 SQL 与 Go 两边各写一份。
		e.Tps = tpsFor(e.OutputTokens, e.LatencyMs)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, "usage history rows", err)
		return
	}
	writeJSON(w, http.StatusOK, usageHistoryResponse{Records: entries, Total: total})
}

// @ts-type UsageGroupEntry
type usageGroupEntry struct {
	Key    string `json:"key"`
	Count  int64  `json:"count"`
	Tokens int64  `json:"tokens"`
	// Ok / Err 是成功与失败次数（status 口径见 usage_source 的 n_ok / n_err：
	// canceled 既不算成功也不算失败 —— 它由客户端断开造成，不是上游的问题）。
	//
	// 下发原始计数而不是算好的比率：前端要同时显示「98%」和「196/200」，
	// 而 196/200 是判断「这 2 次失败值不值得查」的唯一依据。只给比率的话
	// 99%（1/100 里错 1 次）与 99%（10000 次里错 100 次）在界面上完全同形，
	// 前者可以忽略、后者是事故。
	Ok  int64 `json:"ok"`
	Err int64 `json:"err"`
	// Name：按密钥分组时下发的密钥名称（JOIN access_keys）；其余维度为空。
	Name string `json:"name,omitempty"`
	// AvgTtfbMs 是「测到过首字的请求」的平均首字延迟；N_ttfb 是那些请求
	// 的数量。两者一起下发，前端才能区分「平均 0.4 秒」与「没有流式请求、
	// 无从得知」—— 后者显示成 0 会让管理员以为首字快得不可思议。
	AvgTtfbMs float64 `json:"avg_ttfb_ms"`
	NTtfb     int64   `json:"n_ttfb"`
	// Tps 是平均输出速度（output_tokens × 1000 / latency_ms 之和）。
	// 与 usage_dao.go 的 GetRecentThroughput 同口径：只算 status='ok' 且
	// 两者都 > 0 的请求，否则一次 latency=0 的脏数据能把均值拉到 infinity。
	Tps float64 `json:"tps"`
	// CachedTokens / CacheHitRate 是缓存命中的输入 token 与命中率
	// （cached_tokens / input_tokens，与 /stats 的 cache_hit_rate 同口径）。
	// 总览的趋势表按天显示它，「今天命中率掉了」才有趋势可比。
	CachedTokens int64   `json:"cached_tokens"`
	CacheHitRate float64 `json:"cache_hit_rate"`
	// AvgGenMs / NGen 是「首字之后」的平均生成耗时与样本数：
	// avg_ttfb_ms + avg_gen_ms ≈ 平均总耗时。样本口径与 n_ttfb 一致，
	// 为 0 时前端显示「—」而不是 0 秒。
	AvgGenMs float64 `json:"avg_gen_ms"`
	NGen     int64   `json:"n_gen"`
}

// usageGroupPage 是四个 by-* 端点的响应：当页行 + 分组总数。
//
// # 为什么四个 by-* 从裸数组改成对象（2026-10-31）
//
// 上一版把 by-key / by-model / by-provider 写成裸数组，理由写在
// usage_by_user_handler.go 的注释里：「它们只用来画 Top 10，截断是既定语义」。
// 那个理由在用量统计页改版之后就过期了：UsageStats 现在用 limit=200 拉全量
// 列表，并在表头把行求和当成「当前范围汇总」展示 —— 一旦某天参与调用的
// 上游/模型超过 200 个，界面会把「前 200 名的合计」印成全量合计，而且
// 与同一页顶部那张全局汇总卡对不上账，却没有任何线索说明为什么。
//
// 与 by-user 同一个原则（也见 ExportCSV 的 X-Export-Truncated）：
// **截断必须可见**。所以四个维度统一下发 total，前端才能说出
// 「显示前 N / 共 M」并决定那个合计该怎么称呼。
//
// Total 的语义是「不受 limit 影响的分组数」：by-day 不带 limit（时间序列
// 必须覆盖整个区间），它的 Total 恒等于当页行数；其余三个在结果**恰好等于
// limit**（即可能被截断）时才多跑一条 COUNT，没被截断时 Total = 行数 ——
// 正常情况下不为「我知道没截断」这一点付第二条查询的钱。
// @ts-type UsageGroupPage
type usageGroupPage struct {
	Records []usageGroupEntry `json:"records"`
	Total   int64             `json:"total"`
}

// groupBy 的分组列取自归一化来源。传的是**列名**而非表达式，四个调用点
// （day / upstream_model / provider_id / access_key_id）都是表 A 与明细表
// 双方都有的维度列 —— 剪枝后要能靠它把归档重新分桶。
func (h *UsageHandler) GroupByKey(w http.ResponseWriter, r *http.Request) {
	// 分组键仍是 access_key_id，但把展示口径换成密钥名（access_keys.name）。
	// 密钥被删除后 LEFT JOIN 取不到名字，前端回退显示原始 key。
	//
	// 时间过滤在 groupBy 里统一拼，调用方只给列名与展示名表达式。
	h.groupBy(w, r, "access_key_id", `COALESCE(a.name, '')`, "access_keys")
}

// GroupByModel 按上游模型（u.upstream_model）聚合用量。
func (h *UsageHandler) GroupByModel(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to, explicit, err := queryRangeExplicit(q, 7*24*time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := clampLimit(q.Get("limit"), defaultUsageLimit, maxUsageLimit)

	_, _, filter := groupFilter(from, to, explicit, callerScope(r))
	src, args := store.UsageSource(filter)
	args = append(args, limit)

	query := `SELECT u.upstream_model AS key, ` +
		`COALESCE(SUM(u.n), 0) AS count, ` +
		store.UsageSumExpr("total_tokens", "u") + ` AS tokens, ` +
		// 成功率 / 首字 / 速度：口径与 groupBy 逐字相同（同归一化列、同分母），
		// 两条 SQL 各自演进的话，「按上游」与「按模型」两页上的同一个数
		// 会因为一条改了另一条没改而对不上 —— 而它们本该能互相校验。
		`COALESCE(SUM(u.n_ok), 0) AS ok, COALESCE(SUM(u.n_err), 0) AS err, ` +
		store.UsageRatioExpr("ttfb_sum", "n_ttfb", "u") + ` AS avg_ttfb_ms, ` +
		`COALESCE(SUM(u.n_ttfb), 0) AS n_ttfb, ` +
		`COALESCE(SUM(u.out_ok) * 1000.0 / NULLIF(SUM(u.lat_ok), 0), 0) AS tps, ` +
		// 缓存命中与生成耗时：与 groupBy 逐字同一组表达式（理由见那里的注释）。
		`COALESCE(SUM(u.cached_tokens), 0) AS cached_tokens, ` +
		`COALESCE(SUM(u.cached_tokens) * 1.0 / NULLIF(SUM(u.input_tokens), 0), 0) AS cache_hit_rate, ` +
		store.UsageRatioExpr("gen_ok_sum", "n_gen_ok", "u") + ` AS avg_gen_ms, ` +
		`COALESCE(SUM(u.n_gen_ok), 0) AS n_gen, ` +
		`'' AS name` +
		` FROM ` + src +
		` GROUP BY u.upstream_model` +
		` ORDER BY tokens DESC`

	// LIMIT 单独拼：同一条 query 去掉 LIMIT 就是一个统计分组总数的子查询，
	// 两个数字因此来自**同一个** WHERE / JOIN / GROUP BY，不会因为哪一边
	// 多加了条件而互相矛盾。
	countArgs := args
	args = append(args, limit)

	rows, err := h.store.Reader().QueryContext(r.Context(), query+` LIMIT ?`, args...)
	if err != nil {
		writeServerError(w, "usage group by model", err)
		return
	}
	entries, err := scanGroupEntries(rows, true)
	rows.Close()
	if err != nil {
		writeServerError(w, "usage group by model", err)
		return
	}

	// 只有「取满了 limit」才可能被截断，也才值得多跑一条 COUNT。
	total := int64(len(entries))
	if total == limit {
		total, err = h.groupTotal(r.Context(), query, countArgs)
		if err != nil {
			writeServerError(w, "usage group by model total", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, usageGroupPage{Records: entries, Total: total})
}

func (h *UsageHandler) GroupByProvider(w http.ResponseWriter, r *http.Request) {
	// 按 provider_id 分组，但**下发上游名字**：provider_id 是内部 id
	// （8 位随机串），界面上显示它等于什么都没显示，而这一页的存在意义
	// 就是「哪个上游在花钱 / 哪个上游不好用」。
	//
	// 上游被删除后 LEFT JOIN 取不到名字，此时 name 为空串，前端回退显示
	// provider_id —— 但那种行的用量通常也随路由停用而不再新增。
	// 别名统一是 `a`（groupBy 内部固定），表名才随维度变 ——
	// 之前写成 `p.name` 而 JOIN 的别名是 `a`，报「no such column: p.name」。
	h.groupBy(w, r, "provider_id", `COALESCE(a.name, '')`, "providers")
}

func (h *UsageHandler) GroupByDay(w http.ResponseWriter, r *http.Request) {
	// 直接取归一化来源的 day 列：明细侧由 dayExpr 按**本地时区**算出，
	// 归档侧是表 A 已有的本地 day，两支逐字同一个表达式（同一口径）。
	//
	// 不要写 ts / 86400000（那是「epoch 以来的第几天」，客户端拿到
	// 20709 这种整数无法还原成日期），也不要在这里重新 strftime 一次 ——
	// 那样表 A 的 day 就会被当成 UTC 二次偏移。
	//
	// 这一条顺带修掉了「全部」档趋势起点：合并来源后最早的一天来自表 A，
	// 剪枝不再让图上凭空少掉 30 天以前。
	// 按天是时间序列，必须覆盖请求区间的全部日期。四个 by-* 共用的
	// clampLimit 默认 100、上限 1000；直接套在 by-day 上会让「近一年」
	// 静默只剩下最早的 100 天（旧实现还是 ORDER BY day ASC，丢的正是最近数据）。
	// 因此 by-day 不带 limit，用明确的区间过滤作为唯一的截断来源。
	h.groupBy(w, r, "day", "", "")
}

// usageMetricsExpr 是 by-* 与时间序列共用的成功率 / 首字 / 速度表达式。
//
// 抽出来而不是各写一遍：这几个指标的分母与过滤条件都很容易在某一处被
// 「顺手改一下」，于是「按模型」与「时间序列」页上的同一个数对不上，
// 而它们本该能互相校验。调用点只传别名（u），不传用户输入。
func usageMetricsExpr(alias string) string {
	return `, COALESCE(SUM(` + alias + `.n_ok), 0) AS ok, COALESCE(SUM(` + alias + `.n_err), 0) AS err, ` +
		store.UsageRatioExpr("ttfb_sum", "n_ttfb", alias) + ` AS avg_ttfb_ms, ` +
		`COALESCE(SUM(` + alias + `.n_ttfb), 0) AS n_ttfb, ` +
		`COALESCE(SUM(` + alias + `.out_ok) * 1000.0 / NULLIF(SUM(` + alias + `.lat_ok), 0), 0) AS tps`
}

// usageHourMetricsExpr 是小时间序列专用的同一组指标。
//
// 小时分支直接打明细（归档没有小时粒度），所以不能复用 UsageSource 的
// 归一化列；但口径必须与 usageMetricsExpr 逐字等价：
//   - ok  = status='ok'
//   - err = status 不在 ok/canceled 之列
//   - ttfb 只统计 ttfb_ms > 0 的请求
//   - tps 只统计 status='ok' 的 output/latency
func usageHourMetricsExpr(alias string) string {
	okCond := alias + `.status = '` + store.UsageStatusOK + `'`
	return `, COALESCE(SUM(CASE WHEN ` + okCond + ` THEN 1 ELSE 0 END), 0) AS ok, ` +
		`COALESCE(SUM(CASE WHEN ` + alias + `.status NOT IN ('` + store.UsageStatusOK + `', '` + store.UsageStatusCanceled + `') THEN 1 ELSE 0 END), 0) AS err, ` +
		`COALESCE(SUM(CASE WHEN ` + alias + `.ttfb_ms > 0 THEN ` + alias + `.ttfb_ms ELSE 0 END) * 1.0 / NULLIF(SUM(CASE WHEN ` + alias + `.ttfb_ms > 0 THEN 1 ELSE 0 END), 0), 0) AS avg_ttfb_ms, ` +
		`COALESCE(SUM(CASE WHEN ` + alias + `.ttfb_ms > 0 THEN 1 ELSE 0 END), 0) AS n_ttfb, ` +
		`COALESCE(SUM(CASE WHEN ` + okCond + ` THEN ` + alias + `.output_tokens ELSE 0 END) * 1000.0 / NULLIF(SUM(CASE WHEN ` + okCond + ` THEN ` + alias + `.latency_ms ELSE 0 END), 0), 0) AS tps`
}

// usageDimension 描述时间序列的分组维度。
//
// column 是 UsageSource / usage_records 都有的维度列；nameTable 非空时
// 用 LEFT JOIN 取展示名，nameCol 是展示名列（providers/access_keys 用
// name，users 用 username）。
type usageDimension struct {
	column    string
	nameTable string
	nameCol   string
}

// timeseriesDimension 把 dim 参数映射成维度。**只接受四个字面量**，
// 列名绝不来自用户输入。
func timeseriesDimension(dim string) (usageDimension, bool) {
	switch dim {
	case "model":
		return usageDimension{column: "public_model"}, true
	case "provider":
		return usageDimension{column: "provider_id", nameTable: "providers", nameCol: "name"}, true
	case "key":
		return usageDimension{column: "access_key_id", nameTable: "access_keys", nameCol: "name"}, true
	case "user":
		return usageDimension{column: "user_id", nameTable: "users", nameCol: "username"}, true
	default:
		return usageDimension{}, false
	}
}

// idExpr 返回分组值表达式。user_id 可空，统一按空串展示（与 UsageSource 一致）。
func (d usageDimension) idExpr(alias string) string {
	if d.column == "user_id" {
		return `COALESCE(` + alias + `.user_id, '')`
	}
	return alias + `.` + d.column
}

// nameExpr 返回展示名表达式，**查不到时回退 id**。
// model 没有独立展示名，直接用分组值本身。
func (d usageDimension) nameExpr(alias string) string {
	if d.nameTable == "" {
		return d.idExpr(alias)
	}
	return `COALESCE(NULLIF(a.` + d.nameCol + `, ''), ` + d.idExpr(alias) + `)`
}

// TimeSeries 返回用量分组的时间序列（GET /admin/api/usage/timeseries）。
//
// bucket=day 走 store.UsageSource（明细 ∪ 日归档），保证剪枝前后一致；
// bucket=hour 只能打 usage_records（归档没有小时粒度），from 早于保留期时
// 接受缺口而不报错。两个分支都不带 limit —— 时间序列必须覆盖整个区间，
// 前端自行取 Top N。
//
// 权限与 by-* 一致：统一走 callerScope，普通用户只会看到自己的行。
func (h *UsageHandler) TimeSeries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	bucket := strings.TrimSpace(q.Get("bucket"))
	if bucket == "" {
		bucket = "day"
	}
	dim := strings.TrimSpace(q.Get("dim"))
	if dim == "" {
		dim = "model"
	}
	if bucket != "day" && bucket != "hour" {
		writeError(w, http.StatusBadRequest, "bucket must be day or hour")
		return
	}
	d, ok := timeseriesDimension(dim)
	if !ok {
		writeError(w, http.StatusBadRequest, "dim must be model, provider, key or user")
		return
	}

	from, to, explicit, err := queryRangeExplicit(q, 7*24*time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var query string
	var args []any
	if bucket == "day" {
		_, _, filter := groupFilter(from, to, explicit, callerScope(r))
		src, srcArgs := store.UsageSource(filter)
		query = `SELECT u.day AS bucket, ` + d.idExpr("u") + ` AS id, ` +
			d.nameExpr("u") + ` AS name, ` +
			`COALESCE(SUM(u.n), 0) AS count, ` +
			store.UsageSumExpr("total_tokens", "u") + ` AS tokens` +
			usageMetricsExpr("u") +
			` FROM ` + src
		if d.nameTable != "" {
			query += ` LEFT JOIN ` + d.nameTable + ` a ON a.id = u.` + d.column
		}
		query += ` GROUP BY u.day, ` + d.idExpr("u") +
			` ORDER BY bucket ASC, tokens DESC`
		args = srcArgs
	} else {
		// 小时桶直接对明细聚合。strftime 的 'localtime' 与明细 dayExpr
		// 同一时区口径，桶文本与 day 分支的日期前缀可直接对齐。
		where, whereArgs, _ := groupFilter(from, to, explicit, callerScope(r))
		query = `SELECT strftime('%Y-%m-%d %H', ts / 1000, 'unixepoch', 'localtime') AS bucket, ` +
			d.idExpr("u") + ` AS id, ` + d.nameExpr("u") + ` AS name, ` +
			`COUNT(*) AS count, ` +
			store.UsageSumExpr("total_tokens", "u") + ` AS tokens` +
			usageHourMetricsExpr("u") +
			` FROM usage_records u`
		if d.nameTable != "" {
			query += ` LEFT JOIN ` + d.nameTable + ` a ON a.id = u.` + d.column
		}
		query += where + ` GROUP BY bucket, ` + d.idExpr("u") +
			` ORDER BY bucket ASC, tokens DESC`
		args = whereArgs
	}

	rows, err := h.store.Reader().QueryContext(r.Context(), query, args...)
	if err != nil {
		writeServerError(w, "usage timeseries", err)
		return
	}
	records, err := scanTimeseriesRecords(rows)
	rows.Close()
	if err != nil {
		writeServerError(w, "usage timeseries scan", err)
		return
	}

	// total = 不同 bucket 数量（不是行数）：一行是「一个桶 × 一个维度值」。
	seen := make(map[string]struct{}, len(records))
	for _, rec := range records {
		seen[rec.Bucket] = struct{}{}
	}
	writeJSON(w, http.StatusOK, usageTimeseriesResponse{
		Bucket:    bucket,
		Dimension: dim,
		Records:   records,
		Total:     int64(len(seen)),
	})
}

// @ts-type UsageTimeseriesRecord
type usageTimeseriesRecord struct {
	Bucket    string  `json:"bucket"`
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Count     int64   `json:"count"`
	Tokens    int64   `json:"tokens"`
	Ok        int64   `json:"ok"`
	Err       int64   `json:"err"`
	AvgTtfbMs float64 `json:"avg_ttfb_ms"`
	NTtfb     int64   `json:"n_ttfb"`
	Tps       float64 `json:"tps"`
}

// @ts-type UsageTimeseriesResponse
type usageTimeseriesResponse struct {
	Bucket    string                  `json:"bucket"`
	Dimension string                  `json:"dimension"`
	Records   []usageTimeseriesRecord `json:"records"`
	Total     int64                   `json:"total"`
}

// scanTimeseriesRecords 扫描时间序列结果。空结果必须是 [] 而不是 null。
func scanTimeseriesRecords(rows *sql.Rows) ([]usageTimeseriesRecord, error) {
	records := make([]usageTimeseriesRecord, 0)
	for rows.Next() {
		var rec usageTimeseriesRecord
		if err := rows.Scan(&rec.Bucket, &rec.ID, &rec.Name, &rec.Count, &rec.Tokens,
			&rec.Ok, &rec.Err, &rec.AvgTtfbMs, &rec.NTtfb, &rec.Tps); err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

// groupBy 是四个 by-* 端点的唯一实现。
//
// 数据源是 store.UsageSource（明细 ∪ 日归档）。若只查明细，剪枝一跑起来
// 「全部」档的分项统计就会逐日缩水，而这几个数字正是运维判断流量分布的依据。
//
// count 用 SUM(u.n) 而**不是 COUNT(*)**：归档一行代表一天×一维度下的一组
// 请求（n=request_count），COUNT(*) 会把它当成 1 次请求，直接少算。
//
// column 与 nameExpr 只由本文件的字面量调用点传入，不含用户输入。
// nameTable 是 nameExpr 里那个别名（`a` / `p`）对应的**真实表名**。
// 它只来自本文件的字面量调用点，不含用户输入；JOIN 语句要按维度换表
// （密钥名在 access_keys、上游名在 providers），而 groupBy 原本把
// JOIN 目标写死成 access_keys —— 于是 by-provider 拿不到上游名字。
func (h *UsageHandler) groupBy(w http.ResponseWriter, r *http.Request, column, nameExpr, nameTable string) {
	q := r.URL.Query()
	from, to, explicit, err := queryRangeExplicit(q, 7*24*time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var limit int64
	if column != "day" {
		limit = clampLimit(q.Get("limit"), defaultUsageLimit, maxUsageLimit)
	}

	_, _, filter := groupFilter(from, to, explicit, callerScope(r))
	src, args := store.UsageSource(filter)

	// 按天分组时返回时间序列，必须按日期升序；
	// 其余维度按用量降序更有意义（找最耗量的 key / 模型）。
	order := "ORDER BY tokens DESC"
	if column == "day" {
		order = "ORDER BY key ASC"
	}
	withName := nameExpr != ""
	query := `SELECT u.` + column + ` AS key, COALESCE(SUM(u.n), 0) AS count, ` +
		store.UsageSumExpr("total_tokens", "u") + ` AS tokens`
	// 成功率与速度：分子分母都走归一化列，明细与归档两支自动同口径。
	//
	// 速度必须**只算 status='ok' 的请求**，这一点比看上去重要：
	// canceled（客户端中途断开）的 latency 是「断开前跑了多久」，
	// output_tokens 是断开前吐出的量 —— 拿它当分母，一个提前断开的慢请求
	// 会把整个上游的平均速度压下去，而它根本没跑完、用速度评价它没有意义。
	// 同时把 ok 的 latency 与 output 配对成两个独立 CASE，而不是过滤行 ——
	// 过滤会让「ok 但 ttfb/latency 为 0」的脏数据把分母带走。
	query += usageMetricsExpr("u") + `, ` +
		// 缓存命中率与「首字之后」的生成耗时：总览的趋势表按天要显示全七个
		// 指标，而这几个此前只有 /stats 的区间合计有 —— 于是「今天命中率
		// 掉了」只能靠一天一天改区间去比，等于没有趋势。
		//
		// 命中率的分母用 input_tokens（与 /stats 的 cache_hit_rate、store
		// 的 CacheHitRate 逐字同口径）：缓存衡量的是输入侧，把输出 token
		// 算进分母只会稀释指标。
		`COALESCE(SUM(u.cached_tokens), 0) AS cached_tokens, ` +
		`COALESCE(SUM(u.cached_tokens) * 1.0 / NULLIF(SUM(u.input_tokens), 0), 0) AS cache_hit_rate, ` +
		store.UsageRatioExpr("gen_ok_sum", "n_gen_ok", "u") + ` AS avg_gen_ms, ` +
		`COALESCE(SUM(u.n_gen_ok), 0) AS n_gen`
	if withName {
		// JOIN 放在归一化来源之外：密钥名是展示属性，不参与聚合，
		// 放里面会因一条密钥对应多行来源而把计数复制多份。
		query += `, ` + nameExpr + ` AS name`
	}
	query += ` FROM ` + src
	if withName {
		// 展示属性（名字）是**逐行**的取值，不参与聚合。放在归一化来源
		// 里面会让一条密钥/上游对应多行来源时被复制多份；放在外面
		// GROUP BY 之后只影响 SELECT 的一列，不影响计数。
		query += ` LEFT JOIN ` + nameTable + ` a ON a.id = u.` + column
	}
	// 聚合别名在 ORDER BY 里可直接引用（SQLite 允许），GROUP BY 不行 ——
	// 那里必须写原列名。
	query += ` GROUP BY u.` + column + ` ` + order

	// LIMIT 与 COUNT 用的是同一条 query 的两种拼法（见 usageGroupPage 注释）：
	// baseQuery 不带 LIMIT，countArgs 不带 limit 参数，两条查询因此必然同源。
	baseQuery := query
	countArgs := args
	if limit > 0 {
		args = append(args, limit)
		query += ` LIMIT ?`
	}

	rows, err := h.store.Reader().QueryContext(r.Context(), query, args...)
	if err != nil {
		writeServerError(w, "usage group by "+column, err)
		return
	}
	entries, err := scanGroupEntries(rows, withName)
	rows.Close()
	if err != nil {
		writeServerError(w, "usage group by "+column, err)
		return
	}

	total := int64(len(entries))
	if limit > 0 && total == limit {
		total, err = h.groupTotal(r.Context(), baseQuery, countArgs)
		if err != nil {
			writeServerError(w, "usage group by "+column+" total", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, usageGroupPage{Records: entries, Total: total})
}

// Prune 手动触发用量归档（POST /admin/api/usage/prune?keep_days=N）。
//
// **必须 admin-only，且不能只靠路径白名单**：本路径落在普通用户可访问的
// /admin/api/usage 前缀下，白名单只保证「能进来」，不保证「有权限」。
// 剪枝是**不可逆**的数据删除（明细被聚合进表 A 后，单次调用的记录就没了），
// 让普通用户能触发就是把一个只读面变成了破坏性操作。
//
// 存在的理由：自动剪枝按 24h 周期跑，运维无法回答「上个月的用量还在吗」。
// 这个端点让它当场可查、可控 —— 干完还会回 PruneResult（删了多少行、
// 剪到哪一天），不需要再去翻库。
//
// keep_days 缺省用 config.UsageRetentionDays —— 与后台定时剪枝**同一个来源**。
// 参数非法时 store 侧返回 skipped=true 而不是报错，所以这里**不**预先拒绝 ——
// 两处各有一套校验，迟早在某个边界上给出不同答案。越界的语义（1 或 99999）
// 写进 reason 字段回给调用方。
func (h *UsageHandler) Prune(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	keepDays := store.DefaultRetentionDays
	if h.cfg != nil && h.cfg.UsageRetentionDays > 0 {
		keepDays = h.cfg.UsageRetentionDays
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("keep_days")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "keep_days 必须是整数")
			return
		}
		keepDays = n
	}
	res, err := h.store.PruneOldUsage(r.Context(), keepDays)
	if err != nil {
		writeServerError(w, "prune usage", err)
		return
	}
	// 走 POST：AutoReload 中间件据此触发审计。keep_days 在 query string 里，
	// 由 autoreload.appendQueryAuditFields 白名单采集（审计 A7-16）。
	writeJSON(w, http.StatusOK, res)
}

// scanGroupEntries 扫描分组查询结果。
//
// 初始化为空切片而非 nil：nil 切片会被编码成 JSON null，客户端拿到 null
// 再 .map() 会直接 TypeError。空结果必须是 []。
//
// 只扫描、不写响应：调用方还要决定 total（可能得多跑一条 COUNT），
// 所以写 JSON 留在 handler 里，避免「响应已经写出去、又发现要补字段」。
func scanGroupEntries(rows *sql.Rows, withName bool) ([]usageGroupEntry, error) {
	entries := make([]usageGroupEntry, 0)
	for rows.Next() {
		var e usageGroupEntry
		var key, name string
		var err error
		// 扫描顺序必须与 groupBy / GroupByModel 里 SELECT 的列顺序**逐字对应**：
		// key, count, tokens, ok, err, avg_ttfb_ms, n_ttfb, tps,
		// cached_tokens, cache_hit_rate, avg_gen_ms, n_gen[, name]。
		// 加列时漏改这里的表现是 Scan 报「期望 N 列、实际 M 列」—— 报错点
		// 在 Scan，读代码的人会先查 Scan 本身，而不是想到「上面那条 SELECT
		// 加了一列」。name 恒在最后，因为它只由 withName 决定位置。
		if withName {
			err = rows.Scan(&key, &e.Count, &e.Tokens,
				&e.Ok, &e.Err, &e.AvgTtfbMs, &e.NTtfb, &e.Tps,
				&e.CachedTokens, &e.CacheHitRate, &e.AvgGenMs, &e.NGen, &name)
		} else {
			err = rows.Scan(&key, &e.Count, &e.Tokens,
				&e.Ok, &e.Err, &e.AvgTtfbMs, &e.NTtfb, &e.Tps,
				&e.CachedTokens, &e.CacheHitRate, &e.AvgGenMs, &e.NGen)
		}
		if err != nil {
			return nil, err
		}
		e.Key = key
		e.Name = name
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// groupTotal 统计某个分组查询的**分组数**（不受 limit 影响）。
//
// 传进来的 query 必须是调用方那条 SELECT 去掉 LIMIT 的版本：包成子查询后
// COUNT(*) 数的是分组行（一行一个上游/模型/密钥），而不是底层明细行数。
func (h *UsageHandler) groupTotal(ctx context.Context, query string, args []any) (int64, error) {
	var total int64
	err := h.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+query+")", args...).Scan(&total)
	return total, err
}
