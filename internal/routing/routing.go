package routing

import (
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/cn-maul/rosetta-gateway/internal/dialect"
	"github.com/cn-maul/rosetta-gateway/internal/effort"
)

var (
	ErrModelNotFound = errors.New("model_not_found")
)

type Route struct {
	ID              string
	PublicName      string
	ProviderID      string
	UpstreamModelID string
	Enabled         bool

	// 是否启用自动故障转移。链成员来自 route_targets。
	// ProviderID/UpstreamModelID 是「主目标」的镜像视图（等价 position 0），
	// 由写入路径与 route_targets 原子同步。
	//
	// 注意：故障转移的**策略参数**（最多尝试几个目标、熔断阈值、各类超时）是全局的，
	// 由「设置」页写入 app_settings 并在运行时经快照读取 —— 不在这里按 route 覆盖，
	// 避免出现「界面上看不到、却仍在生效」的隐形配置。
	FailoverEnabled  bool
	PreferredModelID string
}

// Target 是故障转移链上的一个成员（一个 provider+model）。
type Target struct {
	ID              string
	RouteID         string
	ProviderID      string
	UpstreamModelID string
	Position        int
	Enabled         bool
}

type ProviderRef struct {
	ID   string
	Slug string
	// Name 是运维填写的人类可读名称，供调用历史的 route_trace 与固化归因
	// 使用。Slug 是路由标识，Name 才是「实际是哪家上游」的可读答案。
	Name     string
	Endpoint string
	// Protocol is the upstream wire protocol ("chat",
	// "response", "anthropic", or "auto"/"" to let the SDK probe).
	// Request construction needs it: protocol-private fields are only valid
	// on the dialect that defines them.
	Protocol string
	// NetworkID and ProxyConfigured are runtime facts for diagnostics. They
	// never contain a proxy URL or credentials: an operator only needs to know
	// whether the outbound path used a configured network.
	NetworkID       string
	ProxyConfigured bool
	Enabled         bool
}

type UpstreamModel struct {
	ID                     string
	ProviderID             string
	ModelID                string
	ContextWindow          int
	MaxOutputTokens        int
	Protocol               string
	Endpoint               string
	NativeResponsesCompact bool
	NativeProtocol         bool

	// SupportsThinking 显式声明该模型能否思考；nil = 未配置（网关不干预）。
	//
	// 三态不可塌成 bool：「未配置」与「确定不支持」必须分开 —— 前者是「不知道」
	// （放行），后者是「知道不支持」（剥掉思考配置）。用 bool 会让所有未
	// 配置的模型一夜之间变成不能思考。
	SupportsThinking *bool

	// EffortLevels 是本模型真实支持的思考挡位（强度升序），nil = 未配置。
	//
	// 数据面用它把客户端请求的挡位夹到模型真正支持的范围内；/v1/models 用它
	// 向 agent 工具披露「这个模型有哪些档可选」—— 没有后者，客户端只能靠
	// 硬编码猜，而猜错的后果是静默降级（inwire.parseEffort 会把 xhigh 压成
	// high），谁也看不见。
	//
	// 与价格字段同理由放在这里：落库时静态、请求时只读，放进快照可以让热
	// 路径零查库地拿到它（见上面价格字段的注释）。
	EffortLevels []effort.Level

	// ThinkingDialect 是该模型的思考字段方言（见 internal/dialect）。
	//
	// 空串 = 自动：数据面按 ModelID 推断，推不出来就只发协议标准字段。
	// 它随快照下发而不是每次回查库，理由与 SupportsThinking/EffortLevels
	// 相同 —— 请求热路径要按目标模型决定 payload 形状。
	ThinkingDialect dialect.Dialect

	// CanDisableThinking 是「这个模型能否真正关闭思考」的实测纠正。
	// nil = 按厂商文档表，true/false = 以实测为准。见 dialect.CanDisable。
	CanDisableThinking *bool
}

// RouteIndex is compiled once for a snapshot and supports concurrent reads.
type RouteIndex struct {
	named          map[string]Resolution
	direct         map[string]Resolution
	routes         []Route
	upstreamModels []UpstreamModelRef
	native         bool
}

func (index *RouteIndex) HasNativeModels() bool { return index.native }

// Candidate holds a target's read-only provider and model from the snapshot.
type Candidate struct {
	TargetID      string // 熔断计数的键（合成目标为 routeID+"#synth"）
	Provider      *ProviderRef
	UpstreamModel *UpstreamModel
}

func (candidate Candidate) Endpoint() string {
	if candidate.UpstreamModel != nil && candidate.UpstreamModel.Endpoint != "" {
		return candidate.UpstreamModel.Endpoint
	}
	return candidate.Provider.Endpoint
}

type Resolution struct {
	Route           Route
	candidates      []Candidate
	maxOutputTokens int
}

func (resolution Resolution) Len() int { return len(resolution.candidates) }

func (resolution Resolution) Candidate(index int) Candidate {
	return resolution.candidates[index]
}

func (resolution Resolution) MaxOutputTokens() int { return resolution.maxOutputTokens }

// Resolve looks up the configured route first, including disabled routes that
// shadow an imported provider/model name.
func (index *RouteIndex) Resolve(model string) (Resolution, error) {
	if resolution, exists := index.named[model]; exists {
		if resolution.Len() != 0 {
			return resolution, nil
		}
		return Resolution{}, ErrModelNotFound
	}
	if resolution, exists := index.direct[model]; exists {
		return resolution, nil
	}
	return Resolution{}, ErrModelNotFound
}

func (index *RouteIndex) ListRoutes() []Route {
	return slices.Clone(index.routes)
}

// SuggestModel 对一个未命中的模型名给出可用名建议，返回 nil 表示没有可建议的。
//
// # 为什么要给建议（而不是让用户自己对着 /v1/models 找）
//
// 「模型名打错」是最高频的接入故障，而它现在的报错只有一句
// `model "xxx" not found`：用户不知道是名字错了、还是这个模型根本没配、
// 还是自己没权限，于是只能去翻管理界面逐个比对。给出「你是不是想用 X」
// 把这一步消掉，是 magpie 的 unknownModel + provider.Closest 做的事
// （错误信息即产品）。
//
// 判定分两档，都刻意不用编辑距离那种需要浮点阈值的算法 —— 阈值调不准会出现
// 「明显不像的名字被推荐出来」，那比不给建议更糟：
//  1. 前缀/包含匹配：命中最强的信号。用户多打了一段前缀、漏了版本后缀、
//     或把 gpt-4o 写成 gpt4o 时都能命中。
//  2. 子序列匹配：字符按序出现即可，用来接住漏字符/多字符的笔误。
//
// 上限 5 条：再多就成了清单噪音，与错误文案的定位相悖。
func (ri *RouteIndex) SuggestModel(requested string, max int) []string {
	if max <= 0 {
		max = 5
	}
	lower := strings.ToLower(requested)
	type hit struct {
		name     string
		contains bool
	}
	hits := make([]hit, 0, min(max, len(ri.routes)))
	for _, route := range ri.routes {
		n := route.PublicName
		ln := strings.ToLower(n)
		if strings.Contains(ln, lower) {
			hits = append(hits, hit{name: n, contains: true})
			continue
		}
		if isSubsequence(lower, ln) {
			hits = append(hits, hit{name: n})
		}
	}
	if len(hits) == 0 {
		return nil
	}
	// 含 requested 的排前面（最可能是漏了前缀/后缀），其次按长度升序
	// 让更具体的名字优先，最后按字典序保证输出稳定（map 遍历无序）。
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].contains != hits[j].contains {
			return hits[i].contains
		}
		if len(hits[i].name) != len(hits[j].name) {
			return len(hits[i].name) < len(hits[j].name)
		}
		return hits[i].name < hits[j].name
	})
	if len(hits) > max {
		hits = hits[:max]
	}
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.name
	}
	return out
}

// isSubsequence 判断 want 的字符是否按序出现在 have 中（调用方已转小写）。
// 长度必须不大于 have，否则直接否 —— 否则 requested 的超长部分恒为子序列，
// 会把「明显不是它」的模型全推荐出来。
func isSubsequence(want, have string) bool {
	if len(want) == 0 || len(want) > len(have) {
		return false
	}
	i := 0
	for j := 0; j < len(have) && i < len(want); j++ {
		if want[i] == have[j] {
			i++
		}
	}
	return i == len(want)
}

// UpstreamModelRef 是轨道二（slug/model 直连）的枚举项。
type UpstreamModelRef struct {
	ProviderSlug string
	ModelID      string
	Enabled      bool
}

// ListUpstreamModels returns a copy of the configured provider/model pairs.
func (ri *RouteIndex) ListUpstreamModels() []UpstreamModelRef {
	return slices.Clone(ri.upstreamModels)
}
