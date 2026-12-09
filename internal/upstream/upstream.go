package upstream

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/crypto"
	"github.com/cn-maul/rosetta-gateway/internal/httpx"
	wireproto "github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

type CredentialEntry struct {
	ID            string
	Label         string
	APIKey        string
	Weight        int
	Enabled       bool
	Status        string
	CooldownUntil time.Time
	Client        *rosetta.Client
	connections   map[modelConnection]*rosetta.Client
}

// Pool 是上游 provider/凭据/熔断状态的运行时容器。
//
// credIndex（credID → *CredentialEntry）不是可选优化：MarkCredentialCooldown 与
// RecordCredentialSuccess 在每次流式成功与每次失败时都会被调用，二者都持**写锁**。
// 没有索引时它们要在锁内遍历所有 provider 的所有凭据（O(N×M)），而 GetAnyClient
// 持读锁 —— 于是整个数据面被这两把写锁串行化。加索引把两者降到 O(1)。
type Pool struct {
	mu             sync.RWMutex
	providers      map[string]*ProviderEntry
	credIndex      map[string]*CredentialEntry
	targets        map[string]*targetHealth
	modelCooldowns map[modelCooldownKey]time.Time
	probeToken     ProbeToken
	cooldownSto    CooldownStore
	logger         *slog.Logger
	// view 是最近一次 Install 时构造的客户端视图，与 providers 同生共死。
	//
	// 为什么要缓存：dataplane 在每次请求里都要拿一个 *ClientView（快照没带
	// clients 时兜底），而 ClientView() 每次调用都会分配一个结构体。
	// 实测这是 2.2.0 → 2.3.x 里唯一稳定新增的每请求分配。
	//
	// 只有在 p.mu 写锁下随 providers 一起替换，所以视图里的 providers 指针
	// 永远与当前池一致；Installer 之外的路径（BuildFromConfig / BuildFromStore）
	// 都走 Install，不存在漏更新的入口。
	view *ClientView
}

// CooldownStore 是凭据冷却状态的持久化出口。由 store.Store 实现；
// 为 nil 时 Pool 只改内存（测试与 bootstrap 路径）。
type CooldownStore interface {
	SetCredentialCooldown(ctx context.Context, id, status string, until time.Time) error
}

// targetHealth 是某个链目标（provider+model，按 route_targets.id 归键）的熔断状态。
// consecutiveFails 达到阈值即把 until 推到未来某点，其间该目标被跳过并让位给链上下一个。
type targetHealth struct {
	consecutiveFails int
	until            time.Time
	// halfOpenToken 标记「冷却刚到期、已放哪一个探测请求进去」。
	// 没有它，冷却到期瞬间所有在途请求会同时打向刚恢复（或仍坏）的目标，
	// 形成惊群 —— 要么瞬时并发尖峰，要么全体真实失败各自计一次。
	//
	// # 它只对**冷却到期后的恢复期**有意义（2026-10-21 修 P0-11）
	//
	// 此前 halfOpen 是一个**全局互斥位**：ClaimTargetProbe 无论目标是否
	// 处于冷却，都先查 halfOpen。于是任何时刻一个目标最多只允许 1 个
	// 在途请求 —— 熔断器的「故障期间限流」被误植成了「常态限流」。
	//
	// 后果：开启 failover 后健康路由的并发能力被压成 1，其余请求静默
	// 改投链上下一个目标（route_trace 记 skip/probe_busy_or_cooling）。
	// 链上第二个目标是另一家供应商时，这就是**在健康状态下把流量送往
	// 另一家供应商并按另一家计费**，而界面上熔断状态显示「正常」。
	//
	// 现在它的含义收紧为「这个目标正在半开恢复期，且已放一个探针进去」，
	// 由 recovering 标志划定边界（见 claimTargetProbeLocked）。
	//
	// 这里存令牌而不是 bool：熔断前已经发出的旧请求会在恢复期才返回，
	// 它的 success/failure/release 不能清掉恢复期里**另一个**新探针的名额。
	halfOpenToken ProbeToken
	// halfOpenCycle 记录占用名额的探针属于哪一次熔断周期。
	// 新一轮熔断会把 breakerCycle 加一，于是上一周期遗留的探针即使
	// 还没返回，也不会永久堵住新周期的探针名额。
	halfOpenCycle uint64
	// breakerCycle 每进入一次冷却期加一，用于识别跨周期的迟到结果。
	breakerCycle uint64
	// recovering 标记「这个目标正在半开恢复期」。
	//
	// 它把「健康的目标」与「冷却刚到期、正在半开恢复的目标」区分开 ——
	// 这两种状态在 until 上无法区分（健康目标的 until 是零值，而零值
	// 也可能是「已到期」）。没有这个标志，半开名额要么对健康目标生效
	// （吞吐塌成 1），要么对恢复期失效（惊群重现）。
	//
	// 它的生命周期严格对应「冷却到期 → 探针裁决」这一段：
	//   - RecordTargetFailure 触发熔断时置位（进入冷却）；
	//   - 冷却到期、第一次 ClaimTargetProbe 时仍置位（半开，限一个探针）；
	//   - RecordTargetSuccess（探针成功）清位 —— 目标已确认健康，
	//     回到「健康目标无限并发」；
	//   - RecordTargetFailure（探针失败）重新置位并推入新一轮冷却。
	//
	// 于是「曾经坏过但现在健康」与「从未坏过」在**放行行为上完全一致** ——
	// 区别只在熔断计数（consecutiveFails）上，而它本来就该记着历史失败。
	recovering bool
}

// ProbeToken 标识一次半开探针 claim。0 表示本次请求没有占用探针名额
// （健康目标、未开启故障转移，或目标级熔断被关闭）。
type ProbeToken uint64

// targetBreakerCooldown 是目标达阈值后的熔断时长。与 5xx 凭据冷却同量级：
// 短到能较快自愈，长到不会让一个坏目标在每个请求上都被重新试一遍。
const targetBreakerCooldown = 60 * time.Second

type ProviderEntry struct {
	ID               string
	Slug             string
	Name             string
	Protocol         string
	Endpoint         string
	Enabled          bool
	Timeout          time.Duration
	MaxRetries       int
	Credentials      []*CredentialEntry
	modelConnections map[string]modelConnection
	// modelCredentials maps upstream_models.id to its explicitly selected
	// shared credential. Missing/empty means "use the provider default".
	modelCredentials    map[string]string
	DefaultCredentialID string
	// ProxyURL 是该 provider 实际要用的出站代理（http/https/socks5）。
	// 空 = 不代理，走进程环境变量。
	//
	// 它是**派生**的：provider 行上只存 network_id，实际地址由 networks 表
	// 在读路径 JOIN 出来（见 store.Provider 的 ProxyURL 注释）。
	ProxyURL string
	// NetworkID is the configured outbound network id. Diagnostics report it
	// as metadata; ProxyURL itself must never be logged because it may contain
	// credentials.
	NetworkID string
	// ProxyConfigError 记录该 provider 的代理配置为什么没生效（URL 非法）。
	// 非空时请求仍会发 —— 走直连 —— 但管理面据此把「代理没生效」说出来，
	// 而不是让运维对着一个连不上的上游瞎猜。
	//
	// 实际暴露方式是建池循环里的一条 warn 日志（见 PrepareFromStore），
	// 不是 ProviderFailure —— 那个清单的语义是「未就绪」，而配错代理的
	// provider 是就绪的，混进去会让管理面把一个能用的上游标成坏的。
	//
	// 为什么是字段而不是返回值：buildClient 的调用点有三处，而这三处
	// 各自对「构建失败」的处理策略不同（建池记 failure、探测路径直接返回）。
	// 加返回值会逼着三处都改签名，而它们真正需要区分的只是「能不能用」，
	// 不是「代理有没有配错」。
	ProxyConfigError error
}

// ProviderFailure 描述「一个 provider 为什么没能在本次重建里就绪」。
//
// # 为什么必须有这个结构（P4 / 设计 §4.7）
//
// 重建池时单个 provider 可能因凭据解密失败、client 构建失败而跳过。
// 在此之前这些失败**只进日志**：运维看到的现象是「路由配好了、请求莫名 500」，
// 而根因（某个 key 解不开）躺在日志里没人看 —— 配置界面对此一字不提，
// 这正是本项目最忌讳的「界面在说谎」。
//
// 现在失败项随快照下发到管理面，Providers 页能直接标出
// 「这个 provider 未就绪：原因」。
//
// # 为什么是「一条凭据失败整个 provider 就算失败」
//
// 池里一个 provider 若一条可用凭据都没有，它就没有任何 client ——
// 路由过去必然失败。部分凭据可用时 provider **不算失败**（还能服务），
// 所以只有「零可用凭据」或「连凭据清单都读不出来」才记入这里。
type ProviderFailure struct {
	ID     string // provider id（与 store.Provider.ID 同域）
	Slug   string
	Name   string
	Reason string // 面向运维的一句话原因，直接来自下面的失败分支
	Stage  string // "list_credentials" | "decrypt" | "build_client" | "no_credentials"
	Detail string // 原始错误文本（可能含凭据标签；不含密钥本身）
}

func NewPool(logger *slog.Logger) *Pool {
	return &Pool{
		providers: make(map[string]*ProviderEntry),
		credIndex: make(map[string]*CredentialEntry),
		targets:   make(map[string]*targetHealth),
		logger:    logger,
	}
}

// SetCooldownStore 注入冷却持久化出口。必须在任何数据面请求之前调用
// （main 在建池后立即设置）；之后调用不影响已在途的请求。
func (p *Pool) SetCooldownStore(s CooldownStore) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cooldownSto = s
}

// reindexLocked 重建 credID 索引。调用方必须已持写锁。
func (p *Pool) reindexLocked() {
	idx := make(map[string]*CredentialEntry)
	for _, prov := range p.providers {
		for _, cred := range prov.Credentials {
			idx[cred.ID] = cred
		}
	}
	p.credIndex = idx
}

func (p *Pool) BuildFromConfig(cfg *config.Config) error {
	// 先在局部表里完整构建，全部成功才 Install 替换 —— 与 BuildFromStore 同一纪律：
	// 构建中途失败（buildClient 出错）绝不能把旧池清掉，否则 /v1 全站断粮。
	newProviders := make(map[string]*ProviderEntry)
	for _, bp := range cfg.Bootstrap.Providers {
		prov := &ProviderEntry{
			ID:         bp.Slug,
			Slug:       bp.Slug,
			Name:       bp.Name,
			Protocol:   bp.Protocol,
			Endpoint:   bp.Endpoint,
			Enabled:    true,
			Timeout:    cfg.UpstreamTimeout(),
			MaxRetries: cfg.Defaults.MaxRetries,
			ProxyURL:   bp.ProxyURL,
		}

		for _, bc := range bp.Credentials {
			apiKey := bc.ResolveAPIKey(resolveEnv)
			if apiKey == "" {
				p.logger.Warn("skipping credential with empty key", "provider", bp.Slug, "label", bc.Label)
				continue
			}

			client, err := buildClient(context.Background(), prov, apiKey, cfg)
			if err != nil {
				return fmt.Errorf("build client for %s/%s: %w", bp.Slug, bc.Label, err)
			}

			// 代理配错：回落直连、请求照常能发，所以不阻断建池（那会让 /v1
			// 全站断粮），但必须说出来。bootstrap 路径同样要 —— 它是零配置
			// 部署的入口，配错代理时的症状与库路径一模一样。
			if prov.ProxyConfigError != nil {
				p.logger.Warn("provider network proxy_url invalid; falling back to direct connection",
					"provider", bp.Slug, "error", prov.ProxyConfigError)
			}

			cred := &CredentialEntry{
				ID:      bp.Slug + "-" + bc.Label,
				Label:   bc.Label,
				APIKey:  apiKey,
				Weight:  1,
				Enabled: true,
				Status:  "healthy",
				Client:  client,
			}
			prov.Credentials = append(prov.Credentials, cred)
		}

		newProviders[bp.Slug] = prov
	}
	// config bootstrap 路径不存在 route_targets（路由只能来自 DB），
	// 所以存活 target 集合是**空集**（不是 nil）：先前留下的任何熔断条目
	// 都对应一个不存在的目标，应当丢弃。
	p.Install(newProviders, LiveTargets{IDs: map[string]bool{}, Known: true})
	return nil
}

// BuildFromStore 重建池并 Install。
//
// 失败清单**刻意不在这里消费**：本函数只在启动路径上用一次，
// 「哪些 provider 未就绪」的可见化由 reload 路径经快照下发到管理面。
// 这里仍保留原语义（整体失败才返回 error），未就绪的 provider 只记日志。
func (p *Pool) BuildFromStore(ctx context.Context, st *store.Store, masterKey []byte, cfg *config.Config) error {
	providers, failures, err := p.PrepareFromStore(ctx, st, masterKey, cfg)
	if err != nil {
		return err
	}
	for _, f := range failures {
		p.logger.Warn("provider not ready after pool build",
			"provider", f.Slug, "stage", f.Stage, "reason", f.Reason, "detail", f.Detail)
	}
	p.Install(providers, liveTargetIDsFromStore(ctx, st))
	return nil
}

// liveTargetIDsFromStore 读出全部 route target 的 ID 集合。
//
// # 读失败不能当成「集合为空」（2026-10-21 修 A5-P1-2）
//
// 旧实现在读失败时返回空集，而 Install 的语义是「集合外的条目一律丢弃」
// —— 于是一次读取失败就把**全站熔断状态**清空了。
//
// 后果：一次短暂的读池抖动（SQLITE_BUSY / 磁盘瞬时故障）就让所有正在熔断的
// 坏上游立刻复活。它们会被再次打满、再次触发熔断、再次熔断——
// 而这一轮重复对上游的真实压力，在故障期内恰好放大。
//
// 更还有一层：Reload 的路径里「重建成功」与「熔断状态被主动清空」是两件事。
// 旧实现让它们同时发生，而管理面上的状态仍显示「已重建」——没人知道熔断被静默清了。
//
// 正确的区分是三态：
//   - Known=true 且集合非空 → 按集合过滤（正常路径）；
//   - Known=true 且集合为空 → 目标表里真的没了目标，清空熔断状态正确；
//   - Known=false       → 集合未知，**保留**全部既有熔断状态。
func liveTargetIDsFromStore(ctx context.Context, st *store.Store) LiveTargets {
	targets, err := st.ListAllRouteTargets(ctx)
	if err != nil {
		return LiveTargets{Known: false}
	}
	ids := make(map[string]bool, len(targets))
	for _, t := range targets {
		ids[t.ID] = true
	}
	return LiveTargets{IDs: ids, Known: true}
}

// PrepareFromStore 从数据库构建一份完整的 provider 表（含解密、建 client），
// **不触碰池的现有状态**。旧实现「先清空 p.providers 再查库」在 ListProviders
// 失败时会留下一个空池，之后所有 /v1 请求都选不到上游，直到下一次成功 reload。
//
// 三个返回值的分工（P4 / 设计 §4.7 的 partial-failure 通道）：
//   - providers：建好的表；
//   - failures：**没能就绪的 provider 清单**（单 provider 的凭据问题）；
//   - err：整体失败（如 ListProviders 读库失败），此时 providers 为 nil，
//     调用方不得 Install。
//
// failures 与 err 分开是刻意的：单个 provider 的凭据问题不该让整个 reload
// 失败（其它 provider 照样要更新），但**必须可观测** —— 此前这些信息只在日志里，
// 管理面看不到，运维只能靠「路由配了却莫名 500」反推。调用方要把它带进快照，
// 让界面能标出来。
//
// 判定「未就绪」：一条可用凭据都没有。部分凭据可用时 provider 仍能服务，
// 不计入 failures。
func (p *Pool) PrepareFromStore(ctx context.Context, st *store.Store, masterKey []byte, cfg *config.Config) (map[string]*ProviderEntry, []ProviderFailure, error) {
	providers, err := st.ListProviders(ctx)
	if err != nil {
		return nil, nil, err
	}

	var failures []ProviderFailure
	newProviders := make(map[string]*ProviderEntry, len(providers))
	for _, sp := range providers {
		timeout := cfg.UpstreamTimeout()
		if sp.TimeoutMs > 0 {
			timeout = time.Duration(sp.TimeoutMs) * time.Millisecond
		}
		// max_retries 是权威值，直接用。此前写成 `if sp.MaxRetries > 0`，
		// 把用户显式设置的 0（= 不重试）静默换成了全局默认 —— 与项目里
		// 「0 是合法显式值」的 PATCH 契约（见 admin/helpers.go）直接冲突。
		// timeout_ms 的 0 有文档明示的「回落全局默认」语义，max_retries 没有。
		maxRetries := sp.MaxRetries
		prov := &ProviderEntry{
			ID:                  sp.ID,
			Slug:                sp.Slug,
			Name:                sp.Name,
			Protocol:            sp.Protocol,
			Endpoint:            sp.Endpoint,
			Enabled:             sp.Enabled,
			Timeout:             timeout,
			MaxRetries:          maxRetries,
			NetworkID:           sp.NetworkID,
			ProxyURL:            sp.ProxyURL,
			DefaultCredentialID: sp.DefaultCredentialID,
		}

		credErrs := 0

		creds, err := st.ListCredentials(ctx, sp.ID)
		if err != nil {
			p.logger.Error("failed to list credentials", "provider", sp.Slug, "error", err)
			failures = append(failures, ProviderFailure{
				ID: sp.ID, Slug: sp.Slug, Name: sp.Name,
				Stage:  "list_credentials",
				Reason: "读取凭据失败，该 provider 本次未建立任何上游连接",
				Detail: err.Error(),
			})
			continue
		}

		// 该 provider 下各模型的思考能力，注入给 SDK 的模型档案（见
		// buildClient 的说明）。读失败不阻断建池：模型档案只影响「SDK 要不要
		// 拦一次思考请求」，而客户端、能力档案这些都已经配好了 —— 因为档案
		// 读不出来就把整个上游踢出池子，代价远大于收益，且症状会指向「凭据
		// 有问题」这个完全错误的方向。
		models, modelInfos := loadProviderModels(ctx, st, sp.ID, p.logger)

		for _, sc := range creds {
			if !sc.Enabled {
				continue
			}

			apiKey, err := decryptCredentialKey(sc.APIKeyEnc, masterKey)
			if err != nil {
				p.logger.Error("failed to decrypt credential", "provider", sp.Slug, "credential", sc.Label, "error", err)
				credErrs++
				// 同一 provider 的多条凭据可能各自失败，界面上要看到的是
				// 「哪一条、为什么」，所以每条都留一条记录，而不是只留第一条。
				failures = append(failures, ProviderFailure{
					ID: sp.ID, Slug: sp.Slug, Name: sp.Name,
					Stage:  "decrypt",
					Reason: fmt.Sprintf("凭据「%s」解密失败", sc.Label),
					Detail: err.Error(),
				})
				continue
			}

			client, err := buildClient(ctx, prov, apiKey, cfg, modelInfos...)
			if err != nil {
				p.logger.Error("failed to build client", "provider", sp.Slug, "credential", sc.Label, "error", err)
				credErrs++
				failures = append(failures, ProviderFailure{
					ID: sp.ID, Slug: sp.Slug, Name: sp.Name,
					Stage:  "build_client",
					Reason: fmt.Sprintf("凭据「%s」建客户端失败（协议/端点不合法？）", sc.Label),
					Detail: err.Error(),
				})
				continue
			}

			cooldownUntil := time.Time{}
			if sc.CooldownUntil > 0 {
				cooldownUntil = time.UnixMilli(sc.CooldownUntil)
			}

			cred := &CredentialEntry{
				ID:            sc.ID,
				Label:         sc.Label,
				APIKey:        apiKey,
				Weight:        sc.Weight,
				Enabled:       sc.Enabled,
				Status:        sc.Status,
				CooldownUntil: cooldownUntil,
				Client:        client,
			}
			prov.Credentials = append(prov.Credentials, cred)
		}
		configureModelConnections(ctx, prov, sp, cfg, models, modelInfos, p.logger)

		// 「零可用凭据」才是真正的未就绪：一条可用凭据都没有，路由过来必然失败。
		// 部分凭据可用时 provider 仍能服务，那几条失败已在上面各自留痕。
		if len(prov.Credentials) == 0 && credErrs == 0 {
			failures = append(failures, ProviderFailure{
				ID: sp.ID, Slug: sp.Slug, Name: sp.Name,
				Stage:  "no_credentials",
				Reason: "没有已启用的凭据，该 provider 不会有可用上游",
			})
		}

		// 代理配错：client 建成了（回落直连），请求照常能发，所以**不**
		// 记进 failures —— 那个清单的语义是「未就绪」，而这里 provider 是
		// 就绪的，混进去会让管理面把一个能用的上游标成坏的。
		//
		// 但也不能不出声：运维以为流量过了代理，实际在直连，排查「上游连不上」
		// 时会朝着完全错误的方向猜（代理挂了？IP 被封了？）。日志记一次，
		// 且带上 provider 与那个非法值 —— 前者定位是哪家，后者让人看出错在哪。
		if prov.ProxyConfigError != nil {
			p.logger.Warn("provider network proxy_url invalid; falling back to direct connection",
				"provider", sp.Slug, "error", prov.ProxyConfigError)
		}

		newProviders[sp.Slug] = prov
	}
	return newProviders, failures, nil
}

// LiveTargets 是「当前库里还存在的 route target」这个信息的完整表达。
//
// # 为什么不是一个纯集合（2026-10-21 修 A5-P1-2）
//
// 旧接口只传一个 map[string]bool，而下面的 Install 以「集合外一律丢弃」为语义。
// 这个接口无法区分「目标确实没了」与「我读失败了」——而两者的处置
// 完全不同：
//   - 目标确实没了 → 旧熔断状态应当丢掉（它们已无对应的目标）；
//   - 我读失败了   → 旧熔断状态应当**保留**（目标可能还在，只是我不知道）。
//
// 旧实现在读失败时返回空集 → 一次短暂的读池抖动就把全站熔断状态清空，
// 让正在熔断的坏上游立刻复活。
//
// Known=false 表示「集合未知」，Install 就保留全部既有熔断状态。
type LiveTargets struct {
	// IDs 是当前存在的 target ID 集合。Known=false 时无意义。
	IDs map[string]bool
	// Known 表示 IDs 是否可信（即「我成功读到了」。
	Known bool
}

// Install 以构建好的新表原子替换运行状态。
//
// **熔断状态跨重建保留**：任何 admin 写操作都会触发一次重建，而熔断状态与
// 配置变更是正交的 —— 运维改一个模型的 context_width，不该让正在熔断中的
// 坏上游立刻复活并被打满。旧实现在这里 `make(map[string]*targetHealth)`
// 把全部计数与 until 清零，等于每次保存设置都重置全站熔断。
//
// liveTargetIDs 是重建后仍然存在的 target ID 全集（来自 route_targets）。
// 不在其中的旧条目被丢弃：targetID 每次保存链都重新生成，留着会单调堆积。
func (p *Pool) Install(providers map[string]*ProviderEntry, live LiveTargets) *ClientView {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, provider := range providers {
		for _, cred := range provider.Credentials {
			if prior := p.credIndex[cred.ID]; prior != nil && prior.APIKey == cred.APIKey && prior.Status == "cooling" &&
				cred.Enabled && cred.Status != "disabled" && prior.CooldownUntil.After(cred.CooldownUntil) {
				cred.CooldownUntil = prior.CooldownUntil
				cred.Status = prior.Status
			}
		}
	}
	p.providers = providers
	p.reindexLocked()
	view := &ClientView{pool: p, providers: providers}
	p.view = view

	// 集合未知（读库失败）→ 保留**全部**既有熔断状态。
	//
	// 原因见 LiveTargets 的注释：一次读池抖动就把全站熔断状态清空，
	// 会让正在熔断的坏上游立刻复活。而旧实现的“返回空集”恰好导致这一点。
	if !live.Known {
		return view
	}

	kept := make(map[string]*targetHealth, len(live.IDs))
	for tid := range live.IDs {
		if h, ok := p.targets[tid]; ok {
			h.halfOpenToken = 0
			h.halfOpenCycle = 0
			kept[tid] = h
		} else {
			kept[tid] = &targetHealth{}
		}
	}
	p.targets = kept
	return view
}

type ClientView struct {
	pool      *Pool
	providers map[string]*ProviderEntry
}

func (p *Pool) ClientView() *ClientView {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.view != nil {
		return p.view
	}
	return &ClientView{pool: p, providers: p.providers}
}

// ProvidersSnapshot 返回当前 provider 表的浅拷贝，仅供测试与诊断使用。
func (p *Pool) ProvidersSnapshot() map[string]*ProviderEntry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]*ProviderEntry, len(p.providers))
	for k, v := range p.providers {
		out[k] = v
	}
	return out
}

// ResolvedProtocol returns the protocol actually selected for a provider.
//
// The routing snapshot retains the configured value, which can still be
// "auto"; buildClient resolves that value while constructing the pool entry.
// Callers that need protocol-specific behavior must consult this method rather
// than treating the configured "auto" as a synonym for Chat.
func (p *Pool) ResolvedProtocol(providerSlug string) string {
	return p.ClientView().ResolvedProtocol(providerSlug)
}

func (v *ClientView) ResolvedProtocol(providerSlug string) string {
	return v.ModelProtocol(providerSlug, "")
}

func (v *ClientView) ModelProtocol(providerSlug, modelID string) string {
	if v == nil {
		return ""
	}
	prov, ok := v.providers[providerSlug]
	if !ok || prov == nil {
		return ""
	}
	if connection, ok := prov.modelConnections[modelID]; ok {
		return connection.protocol
	}
	return wireproto.Normalize(prov.Protocol)
}

func (p *Pool) GetAnyClient(providerSlug string) (*rosetta.Client, string, error) {
	return p.getAnyClient(providerSlug, "")
}

// GetAnyClientByAffinity keeps credentials sticky for one conversation when
// the provider has multiple healthy keys. Cache shards and rate-limit quotas
// are commonly scoped to the credential, so random selection on every turn can
// turn a reusable prompt prefix into a cold read on another account.
func (p *Pool) GetAnyClientByAffinity(providerSlug, affinity string) (*rosetta.Client, string, error) {
	return p.getAnyClient(providerSlug, strings.TrimSpace(affinity))
}

func (p *Pool) getAnyClient(providerSlug, affinity string) (*rosetta.Client, string, error) {
	return p.ClientView().GetAnyClientByAffinity(providerSlug, affinity)
}

func (v *ClientView) GetAnyClientByAffinity(providerSlug, affinity string) (*rosetta.Client, string, error) {
	client, credentialID, _, err := v.SelectClient(providerSlug, affinity, "", [32]byte{})
	return client, credentialID, err
}

func (v *ClientView) SelectClient(providerSlug, affinity, pinnedCredential string, pinnedVersion [32]byte) (*rosetta.Client, string, [32]byte, error) {
	return v.SelectModelClient(providerSlug, "", "", affinity, pinnedCredential, pinnedVersion)
}

func (v *ClientView) SelectModelClient(providerSlug, modelID, modelName, affinity, pinnedCredential string, pinnedVersion [32]byte) (*rosetta.Client, string, [32]byte, error) {
	if v == nil {
		return nil, "", [32]byte{}, fmt.Errorf("provider %q not found or disabled", providerSlug)
	}
	p := v.pool
	p.mu.RLock()
	defer p.mu.RUnlock()

	prov, ok := v.providers[providerSlug]
	if !ok || !prov.Enabled {
		return nil, "", [32]byte{}, fmt.Errorf("provider %q not found or disabled", providerSlug)
	}

	healthy := p.getHealthyCredentials(prov)
	connection, overridden := prov.modelConnections[modelID]
	if !overridden {
		connection = modelConnection{prov.Endpoint, wireproto.Normalize(prov.Protocol)}
	}
	clientFor := func(cred *CredentialEntry) *rosetta.Client {
		if overridden {
			return cred.connections[connection]
		}
		return cred.Client
	}
	healthy = p.filterModelCredentials(healthy, connection, modelName, clientFor)
	if len(healthy) == 0 {
		return nil, "", [32]byte{}, fmt.Errorf("no healthy credentials for provider %q", providerSlug)
	}
	if pinnedCredential != "" {
		for _, credential := range healthy {
			if credential.ID == pinnedCredential && sha256.Sum256([]byte(credential.APIKey)) == pinnedVersion {
				return clientFor(credential), credential.ID, pinnedVersion, nil
			}
		}
		return nil, "", [32]byte{}, errors.New("the original upstream credential is unavailable")
	}

	// 模型显式选择的 Key 是硬约束：不静默换到另一把可能属于不同账号的 Key。
	// 提供商默认 Key 是"优先使用"，若它被停用/冷却，则回落到其它健康 Key，
	// 避免一个默认值配置错误把整个模型变成不可用。
	if credentialID := prov.modelCredentials[modelID]; credentialID != "" {
		for _, credential := range healthy {
			if credential.ID == credentialID {
				return clientFor(credential), credential.ID, sha256.Sum256([]byte(credential.APIKey)), nil
			}
		}
		return nil, "", [32]byte{}, errors.New("the selected upstream credential is unavailable")
	}
	if credentialID := prov.DefaultCredentialID; credentialID != "" {
		for _, credential := range healthy {
			if credential.ID == credentialID {
				return clientFor(credential), credential.ID, sha256.Sum256([]byte(credential.APIKey)), nil
			}
		}
	}

	var cred *CredentialEntry
	if affinity = strings.TrimSpace(affinity); affinity == "" {
		cred = p.selectWeighted(healthy)
	} else {
		cred = p.selectWeightedByAffinity(healthy, affinity)
	}
	return clientFor(cred), cred.ID, sha256.Sum256([]byte(cred.APIKey)), nil
}

// MarkCredentialCooldown 把一把凭据踢出健康轮换一段时间（冷却）。
func (p *Pool) MarkCredentialCooldown(credID string, duration time.Duration) {
	// until 必须在锁内取值：cred 是**共享指针**，解锁后别的 goroutine 可能正在
	// 改写 CooldownUntil/Status。锁外读会把撕裂值传进 SetCredentialCooldown，
	// 而冷却是**要落库持久化**的——写进去的就是错的值，且没有任何迹象。
	// （RecordCredentialSuccess 同理，见下。）
	var until time.Time
	var ok bool

	p.mu.Lock()
	cred, found := p.credIndex[credID]
	if found {
		cred.CooldownUntil = time.Now().Add(duration)
		cred.Status = "cooling"
		until = cred.CooldownUntil // 快照：锁外只用它，不再碰 cred
		ok = true
	}
	store := p.cooldownSto
	p.mu.Unlock()

	if !ok {
		return
	}
	p.logger.Info("credential cooling down",
		"credential", credID, "until", until, "duration", duration)
	// 必须落库：冷却是运行时状态，而池会被任何 admin 写操作重建。
	// 只改内存的话，重建时 PrepareFromStore 从库读到 cooldown_until=0，
	// 刚被判 401 无效的 key 立刻回到轮换里。
	if store != nil {
		if err := store.SetCredentialCooldown(context.Background(), credID, "cooling", until); err != nil {
			p.logger.Warn("persist credential cooldown failed", "credential", credID, "error", err)
		}
	}
}

// RecordCredentialSuccess 在一把凭据成功响应后清除其冷却，恢复 healthy。
// 不这样做的话：一次偶发 5xx 把 key 打进 60s cooling，即便它马上又好了，
// 这一分钟内仍被 getHealthyCredentials 跳过 —— 对单 key provider 等于凭空造 outage。
func (p *Pool) RecordCredentialSuccess(credID string) {
	// 与 MarkCredentialCooldown 同一个纪律：**锁内判断、锁外只用自己的局部值**。
	// 这里的落库参数是常量，天然不受竞态影响；但 changed 这个判定若放到锁外
	// 去读 cred.Status，就会与并发的 MarkCredentialCooldown 抢读同一行 ——
	// 后者会把 CooldownUntil 改成未来某一刻，而前者据此判定「本来就是 healthy」，
	// 于是**刚被冷却的凭据被误判为无需恢复**，落库与内存就此分叉。
	var changed bool
	var store CooldownStore

	p.mu.Lock()
	cred, ok := p.credIndex[credID]
	if ok && (cred.Status != "healthy" || !cred.CooldownUntil.IsZero()) {
		cred.Status = "healthy"
		cred.CooldownUntil = time.Time{}
		changed = true
	}
	store = p.cooldownSto
	p.mu.Unlock()

	if !changed {
		return
	}
	p.logger.Info("credential recovered", "credential", credID)
	if store != nil {
		if err := store.SetCredentialCooldown(context.Background(), credID, "healthy", time.Time{}); err != nil {
			p.logger.Warn("persist credential recovery failed", "credential", credID, "error", err)
		}
	}
}

// TargetAvailable 报告链上某目标当前是否**可能**可打（未处于熔断冷却期）。
//
// 它是**纯查询**，不占用任何名额 —— 「冷却到期后只放一个探测请求」这个
// half-open 语义由 ClaimTargetProbe 承担，两者必须分开：调用方会先把整条链
// 问一遍，再按 failover_max_targets 预算截断，被截掉的目标根本没进请求
// 循环，也就永远等不到 RecordTargetSuccess/RecordTargetFailure 来释放名额。
// 副作用留在查询里会让「探测名额」被预算裁掉的健康目标永久占住：
// 主目标熔断期间明明有可用上游，却稳定返回 502，且必须人工调高预算或重启
// 才能恢复（Install 沿用旧健康状态，reload 也救不回来）。
func (p *Pool) TargetAvailable(targetID string) bool {
	// RLock 而非 Lock（2026-10-12 修 P2-17）：本函数只读 targets 与 h.until，
	// 不改任何状态（上方注释也写明「纯查询，不占任何名额」）。取写锁会让它
	// 与所有写路径（冷却 / 恢复记账）互相排队 —— 而它正跑在故障转移的候选
	// 筛选里，一排队就把 credIndex 的 O(1) 收益抵消掉了。
	p.mu.RLock()
	defer p.mu.RUnlock()
	h, ok := p.targets[targetID]
	if !ok {
		return true
	}
	return !time.Now().Before(h.until)
}

// ClaimTargetProbe 在**真的要向该目标发请求**时调用：原子地判断可用并占用
// half-open 探测名额。
//
// 冷却刚到期时只放行一个探测请求，其余请求仍看到不可用 —— 不这样做，
// 冷却到期瞬间所有请求会同时打向这个目标：若已自愈则是并发尖峰，若仍坏则
// 全体真实失败并各自计一次，熔断-惊群会按「冷却时长 + 攒满阈值的时长」
// 周期性循环。成败由 RecordTargetSuccess / RecordTargetFailure 收敛：
// 成功清零计数并释放名额，失败立刻重新熔断。
//
// 返回 (0, true) 表示健康目标可以直接打，但没有占用半开名额；
// 返回 (token, true) 表示领到了一次半开探针名额；
// 返回 (0, false) 表示「此刻不打」：仍在冷却中，或探测名额已被别的请求领走。
// 调用方应当把后者当作本次不可用并继续沿链转移。
func (p *Pool) ClaimTargetProbe(targetID string) (ProbeToken, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.claimTargetProbeLocked(targetID)
}

// claimTargetProbeLocked 是 ClaimTargetProbe 的加锁实现。
//
// # 三种状态，三种处置（2026-10-21 修 P0-11）
//
//  1. **健康目标**（!recovering）：
//     无限并发地放行。熔断器不该在健康期限流 —— 那不是熔断器的职责，
//     而是把「故障期间限流」误植成「常态限流」。
//
//  2. **仍在冷却中**（now < until）：
//     拒绝。冷却未到期，本来就不该打。
//
//  3. **半开恢复期**（recovering && 冷却已到期）：
//     只放**一个**探测请求。惊群只发生在这个瞬间：所有在途请求同时
//     打向刚恢复（或仍坏）的目标。要么瞬时并发尖峰，要么全体真实失败
//     各自计一次，把「冷却到期」变成周期性惊群。
//
// 第 3 种的「半开期」边界由 recovering 标志给出，而不是靠 until 判断 ——
// 因为 until 过期后会一直留着（过期），靠它判断会导致「过期即永久限流」。
// recovering 在探针成功时清掉（目标确认健康，回到第 1 种），在探针失败
// 时重新推入冷却（回到第 2 种）。
func (p *Pool) claimTargetProbeLocked(targetID string) (ProbeToken, bool) {
	h, ok := p.targets[targetID]
	if !ok {
		return 0, true // 从未见过的目标没有熔断状态，直接可打
	}
	if time.Now().Before(h.until) {
		return 0, false
	}
	if !h.recovering {
		// 从未熔断：健康目标不参与半开限流。
		return 0, true
	}
	// 冷却已过期，且仍在恢复期 —— 这才是「半开」。
	//
	// halfOpenToken 记的是「已放哪个探针进去、结果还没回来」。
	// 探针回来之后（成功或失败）它会被清掉；这里不设过期时间，
	// 因为「探针在途」这件事本身有明确的结束点（记账路径），
	// 与「冷却何时到期」是两件事。
	if h.halfOpenToken != 0 && h.halfOpenCycle == h.breakerCycle {
		return 0, false // 探测请求已在途，不放第二个
	}
	p.probeToken++
	if p.probeToken == 0 {
		p.probeToken++
	}
	h.halfOpenToken = p.probeToken
	h.halfOpenCycle = h.breakerCycle
	return h.halfOpenToken, true
}

// RecordTargetFailure 给目标累计一次失败；达到 threshold 则熔断 targetBreakerCooldown。
// threshold<=0 表示不启用目标级熔断（仅凭据级冷却生效）。
func (p *Pool) RecordTargetFailure(targetID string, token ProbeToken, threshold int) {
	if threshold <= 0 {
		p.ReleaseTargetProbe(targetID, token)
		// 熔断被显式关闭 → 这个目标**不进入恢复期**。
		// 不清它的话，targetHealth.recovering 会一直挂着，而调用方
		// （cmd/gateway）在 threshold=0 时仍会调 ClaimTargetProbe ——
		// 于是「运维以为已关闭熔断」的目标仍被限成一个探针，且余下的
		// 请求静默改投链上下一个目标（见 A5 P1-3）。
		p.mu.Lock()
		if h, ok := p.targets[targetID]; ok {
			h.recovering = false
		}
		p.mu.Unlock()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	h := p.targets[targetID]
	if h == nil {
		h = &targetHealth{}
		p.targets[targetID] = h
	}
	h.consecutiveFails++
	// 进入「恢复期」：这个目标坏过，冷却到期后要走一次半开探测。
	// 健康目标（recovering=false）不受半开名额限制 —— 见
	// claimTargetProbeLocked 的三态说明。
	h.recovering = true
	if token != 0 && h.halfOpenToken == token {
		h.halfOpenToken = 0 // 当前探针已被本次结果消耗
		h.halfOpenCycle = 0
	}
	if h.consecutiveFails >= threshold {
		h.until = time.Now().Add(targetBreakerCooldown)
		h.consecutiveFails = 0
		// 新冷却周期：上一代探针即便仍在途，也属于旧周期。这里不清
		// halfOpenToken —— 它的迟到结果必须能按令牌被忽略；新周期
		// 的 claim 会通过 halfOpenCycle 判定它已失效并替换。
		h.breakerCycle++
		p.logger.Warn("target circuit opened",
			"target", targetID, "threshold", threshold, "until", h.until)
	}
}

// RecordTargetSuccess 清零目标的连续失败计数（成功即认为健康）。
//
// **不碰until**：熔断期内的成功可能来自熔断之前就已发出的在途请求
// （非流式默认超时 120s，远长于 60s 熔断），拿它解除熔断等于让陈旧响应
// 推翻新判定的故障。只有冷却期真正结束后的成功才允许清零计数 ——
// 而那本来就由 TargetAvailable 的时间比较负责，无需显式动作。
func (p *Pool) RecordTargetSuccess(targetID string, token ProbeToken) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h, ok := p.targets[targetID]; ok {
		h.consecutiveFails = 0
		// 只有当前探针自己的结果才能释放名额。熔断前发出的旧请求 token=0，
		// 或恢复期里上一代探针的过期 token，都不能误清新探针。
		if token == 0 || h.halfOpenToken != token {
			return
		}
		h.halfOpenToken = 0
		// 目标确认健康 → 退出恢复期。**必须**清掉它：否则这个目标
		// 在下一次冷却到期时仍会被当作「半开中」而限成一个探针 ——
		// 而它早就被证明是好的，那正是 P0-11 那个 bug 的残留形态。
		//
		// 注意这只在「冷却已过期」时才真正回到健康态：熔断期内的成功
		// 可能来自熔断之前就已发出的在途请求，拿它解除恢复期等于让
		// 陈旧响应推翻新判定的故障（见本函数上方关于 until 的说明）。
		// 因此这里只在 until 已过期时才清 recovering。
		if !time.Now().Before(h.until) {
			h.recovering = false
		}
	}
}

// ReleaseTargetProbe 归还一次**未走到记账**的探测名额。
//
// 名额的正常出路是 RecordTargetSuccess / RecordTargetFailure，但热路径上有
// 两种合法形态既领了名额、又永远不会走到记账：
//  1. 不可转移错误（如上游 400）：不参与故障转移记账，直接沿链返回；
//  2. 客户端中断：刻意不记失败（把用户点「停止」算成目标故障会把健康目标
//     误熔断），同样直接返回。
//
// 两种形态若不显式归还，halfOpenToken 永久非零，该目标被 ClaimTargetProbe
// 恒拒绝 —— 一次 400 就把链上的目标废到下一次 Install 为止，且这正发生在
// 上游故障期间（本来就在频繁转移）。
//
// 不得在已调用 Record* 之后再调。调用方用「已记账则不归还」的本地标志
// 保证这一点；令牌比较则保证迟到的旧请求不会误清新探针。
func (p *Pool) ReleaseTargetProbe(targetID string, token ProbeToken) {
	if token == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if h, ok := p.targets[targetID]; ok {
		if h.halfOpenToken == token {
			h.halfOpenToken = 0
		}
	}
}

func (p *Pool) getHealthyCredentials(prov *ProviderEntry) []*CredentialEntry {
	now := time.Now()
	var result []*CredentialEntry
	for _, cred := range prov.Credentials {
		if !cred.Enabled {
			continue
		}
		health := cred
		if current := p.credIndex[cred.ID]; current != nil && current.APIKey == cred.APIKey {
			health = current
		}
		if health.Status == "cooling" && now.Before(health.CooldownUntil) {
			continue
		}
		if health.Status == "disabled" {
			continue
		}
		result = append(result, cred)
	}
	return result
}

func (p *Pool) selectWeighted(creds []*CredentialEntry) *CredentialEntry {
	if len(creds) == 0 {
		return nil
	}
	if len(creds) == 1 {
		return creds[0]
	}

	totalWeight := 0
	for _, c := range creds {
		totalWeight += c.Weight
	}

	// 权重全为 0 时不能走加权逻辑：rand.IntN(0) 会 panic，直接把网关打挂。
	// 这是可达状态 —— 后台把每条凭据的权重都改成 0 即可。退化为均匀随机。
	if totalWeight <= 0 {
		return creds[rand.IntN(len(creds))]
	}

	r := rand.IntN(totalWeight)
	for _, c := range creds {
		r -= c.Weight
		if r < 0 {
			return c
		}
	}
	return creds[0]
}

func (p *Pool) selectWeightedByAffinity(creds []*CredentialEntry, affinity string) *CredentialEntry {
	if len(creds) == 0 {
		return nil
	}
	if len(creds) == 1 {
		return creds[0]
	}

	h := fnv.New64a()
	_, _ = h.Write([]byte(affinity))
	pick := h.Sum64()

	totalWeight := 0
	for _, c := range creds {
		totalWeight += c.Weight
	}
	if totalWeight <= 0 {
		return creds[int(pick%uint64(len(creds)))]
	}

	r := int(pick % uint64(totalWeight))
	for _, c := range creds {
		r -= c.Weight
		if r < 0 {
			return c
		}
	}
	return creds[0]
}

// resolveCredential 取出 provider 定义及其第一个可用（已启用、可解密、非空）凭据的明文 API Key。
func resolveCredential(ctx context.Context, st *store.Store, providerID string, masterKey []byte) (*store.Provider, string, error) {
	p, err := st.GetProvider(ctx, providerID)
	if err != nil {
		return nil, "", err
	}
	if p == nil {
		return nil, "", fmt.Errorf("provider not found")
	}
	key, err := resolveAPIKeyForProvider(ctx, st, p, "", masterKey)
	return p, key, err
}

// resolveAPIKeyForProvider 按「显式 Key → 提供商默认 Key → 最早添加的启用 Key」
// 解析出一把可解密的明文 Key。显式 Key 不存在/停用/解密失败时直接报错，
// 不静默改用其它账号的 Key；默认 Key 损坏则回落到下一把可用 Key。
func resolveAPIKeyForProvider(ctx context.Context, st *store.Store, provider *store.Provider, credentialID string, masterKey []byte) (string, error) {
	_, key, err := resolveCredentialForProvider(ctx, st, provider, credentialID, masterKey)
	return key, err
}

// resolveCredentialForProvider 选凭据的规则与 resolveAPIKeyForProvider 完全
// 相同，但把**选中的那一条凭据**一起带出来。
//
// # 为什么探测需要知道「用的是哪把 Key」
//
// 探测与真实流量选凭据的规则**不同**，这是「测试绿、真用 403」的一个真实成因：
//   - 探测：模型指定 Key → 提供商默认 Key → 最早添加的启用 Key（确定性）；
//   - 数据面：在**健康**凭据里按权重 + 会话亲和挑（见 SelectModelClient）。
//
// 同一个上游挂多把 Key 而它们权限不同时（最典型：某把 Key 所在地区不提供
// 该模型、或免费模型额度按 Key 计），探测可能恰好打在那把能用的 Key 上，
// 真实请求却轮到了不能用的那把。把凭据回显出来，这种分歧才有迹可循。
func resolveCredentialForProvider(ctx context.Context, st *store.Store, provider *store.Provider, credentialID string, masterKey []byte) (store.Credential, string, error) {
	creds, err := st.ListCredentials(ctx, provider.ID)
	if err != nil {
		return store.Credential{}, "", err
	}

	decrypt := func(c store.Credential) (string, error) {
		if !c.Enabled {
			return "", fmt.Errorf("所选 API Key 已停用")
		}
		key, err := decryptCredentialKey(c.APIKeyEnc, masterKey)
		if err != nil {
			return "", fmt.Errorf("所选 API Key 解密失败")
		}
		if key == "" {
			return "", fmt.Errorf("所选 API Key 为空")
		}
		return key, nil
	}
	if credentialID != "" {
		for _, c := range creds {
			if c.ID != credentialID {
				continue
			}
			key, err := decrypt(c)
			return c, key, err
		}
		return store.Credential{}, "", fmt.Errorf("所选 API Key 不存在或不属于该上游")
	}
	if provider.DefaultCredentialID != "" {
		for _, c := range creds {
			if c.ID != provider.DefaultCredentialID {
				continue
			}
			if key, err := decrypt(c); err == nil {
				return c, key, nil
			}
			break
		}
	}
	for _, c := range creds {
		if !c.Enabled {
			continue
		}
		key, err := decryptCredentialKey(c.APIKeyEnc, masterKey)
		if err != nil {
			continue
		}
		if key != "" {
			return c, key, nil
		}
	}
	return store.Credential{}, "", fmt.Errorf("该上游没有可用凭据，请先添加 API Key")
}

// probeMaxTokens 是单模型可用性探测的 max_tokens。
//
// 取 1：探测的目的是回答「这个名字现在能不能真的推理」，而判断这一点只需
// 上游接受请求并产出一个 token —— 生成 1 个 token 与生成 1000 个对
// 「模型是否存在 / 账号有没有权限 / 名字有没有写错」给出的答案完全相同，
// 成本却相差三个数量级。这也是本函数相对「跑一次真实对话」的全部成本优势。
//
// 取 1 而不是 0：0 在 OpenAI 协议里含义是「由上游决定」，某些上游会因此
// 生成到 stop 或 max_output，把一次探测变成一次完整（且计费可观）的推理。
const probeMaxTokens = 1

// probeInput 是探测请求的提示词。
//
// 单字符 "hi" 而不是空串：空 messages 会被 rosetta 的 validate 直接拒绝
// （Messages must not be empty），而空 content 又被部分上游当成非法输入。
// "hi" 是最短的、所有协议都接受的输入，输入 token 数约 1~2 个。
const probeInput = "hi"

// ModelProbeMode 决定探测请求的形态。
type ModelProbeMode string

const (
	// ModelProbeQuick 是最小请求：单条 "hi" + max_tokens=1。
	//
	// 它回答的是「这个名字现在能不能推理」，成本几乎为零 —— 但它**不能**
	// 代表真实对话：请求里没有 system、响应只要求一个 token，而上游对
	// 「能不能用」的判定（地区限制、免费模型限流、必须有 system 的模型）
	// 可能恰好不在这条路径上体现。
	ModelProbeQuick ModelProbeMode = "probe"

	// ModelProbeChat 走真实对话形态：system + user、max_tokens 足够产出一段
	// 正文，并且要求响应里**真的有非空回答**（200 + 空正文也算失败）。
	//
	// 这是默认模式：「测试通过但真用 403 / 没内容」正是它要消灭的那类假绿。
	ModelProbeChat ModelProbeMode = "chat"
)

// ParseModelProbeMode 解析 mode 参数，空串按 chat 处理。
func ParseModelProbeMode(raw string) (ModelProbeMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "chat", "conversation":
		return ModelProbeChat, nil
	case "probe", "quick":
		return ModelProbeQuick, nil
	default:
		return "", fmt.Errorf("mode 只能是 chat 或 probe，收到 %q", raw)
	}
}

// chatProbeMaxTokens 是对话探测的 max_tokens。
//
// 32 而不是 1：对话探测买的不是那点 token，而是**真实形态** —— 带 system
// 提示、要求一段非空正文。上游的地区限制、免费模型限流、对 system 的强制
// 要求都只会在这种请求上显形。仍然很小，单模型成本可忽略。
const chatProbeMaxTokens = 32

const (
	chatProbeSystem = "You are a connectivity probe for an API gateway. Follow the instruction exactly."
	chatProbeInput  = "Reply with exactly: PONG"
)

// ModelProbeResult 是一次单模型可用性探测的结果。
//
// 分三层信息，因为三者的可操作性完全不同：
//   - OK：这个模型现在能推理（唯一可信的「可用」证据）；
//   - LatencyMs：观测到的往返耗时，用于区分「可用但很慢」与「可用」；
//   - Err / InBand：失败原因。InBand 表示上游用 HTTP 200 + 错误体回绝
//     （部分中转站如此），此时 OK=false 但 HTTP 是成功的 —— 只看状态码
//     会把这种「200 但没推理」误判成可用。
type ModelProbeResult struct {
	OK        bool
	LatencyMs int64
	// OutputTokens / InputTokens 是上游回报的真实用量。探测的计费依据在这里 ——
	// 数值小（通常 output=1）是这个设计成立的前提，所以把它带出来让调用方
	// 有机会显示「这次探测花了多少」，而不是让成本隐形成事实。
	InputTokens  int64
	OutputTokens int64
	// Err 为 nil 表示请求在协议层成功；与 OK 的区别见 InBand。
	Err error
	// InBand 为真表示上游以 2xx 返回了错误体（InBand=true 的 APIError）。
	InBand bool
	// HTTPStatus 是上游返回的 HTTP 状态码（0 = 没拿到响应，例如建连失败）。
	//
	// 与 Err 并存而不是替代它：错误原文回答「上游说了什么」，状态码回答
	// 「是哪一类问题」。地区限制这类 403 的原文千变万化，只有状态码稳定。
	HTTPStatus int
	// Protocol 是这次探测实际走的线上协议（chat / response / anthropic）。
	Protocol string
	// CredentialID / CredentialLabel 是这次探测实际用的那一条凭据。
	//
	// 探测与数据面选凭据的规则不同（见 resolveCredentialForProvider），
	// 多把 Key 权限不一致时，把它们回显出来才能解释「测试绿、真用红」。
	CredentialID    string
	CredentialLabel string
	// Mode 是这次探测用的形态（chat / probe）。
	Mode ModelProbeMode
	// Reply 是模型真的回答了什么都（已截断）。
	//
	// 「能不能对话」的最终证据不是状态码而是这段文字：空回答、报错文案、
	// 拒绝话术都能被一眼看出来。
	Reply string
}

// TestUpstreamModel 对**单个上游模型**做一次最小真实推理，验证它现在可用。
//
// # 为什么不能用 ListModels 代替（本函数存在的全部理由）
//
// provider 级的连通性测试调的是 client.ListModels，它证明的是
// 「这个 endpoint + 这把凭据能拉到模型列表」。这与「某个具体 model_id
// 能推理」是两件不同的事，而且差别恰好落在管理员最需要答案的几种情形上：
//   - 模型已下架 / 改名：仍在 /models 里缓存着，或干脆不在列表里而配置还留着；
//   - 账号对该模型无权限：列表里看得见，调用返回 403/404；
//   - 名字写错 / 大小写不符：列表能通，调用报 model_not_found；
//   - 模型需要特定参数（如 reasoning 模型拒绝某些字段）：列表完全测不出来。
//
// 所以「测试模型是否可用」必须真的发一次推理请求。代价是真的花钱 —— 见
// probeMaxTokens 的取值理由，以及本函数只做**非流式**单次调用的原因：
// 流式会在同一件事上多引入 SSE 解析、首字看门狗与断流判定三条失败路径，
// 而探测要回答的问题不需要其中任何一条。buildClient 已用
// WithQuirks{NoIdempotencyKey: true} 关掉了 SDK 的对话 POST 重试，
// 因此一次探测最多对上游产生一次计费调用（不会因重试翻倍）。
//
// 注意：这里的开销走的是 **provider 自带凭据**（resolveCredential 取的那把），
// 与请求它的管理员账号余额无关，因此不经 usage_recorder、不扣任何网关用户的钱。
//
// mode 决定请求形态：ModelProbeChat（默认）走真实对话并要求非空回答，
// ModelProbeQuick 只验证「能推理」。
func TestUpstreamModel(ctx context.Context, st *store.Store, m *store.UpstreamModel, masterKey []byte, cfg *config.Config, mode ModelProbeMode) ModelProbeResult {
	provider, err := st.GetProvider(ctx, m.ProviderID)
	if err != nil {
		return ModelProbeResult{Err: err}
	}
	if provider == nil {
		return ModelProbeResult{Err: errors.New("provider not found")}
	}
	connection, ok := provider.ModelConnection(*m)
	if !ok {
		return ModelProbeResult{Err: store.ErrProviderConnectionMissing}
	}
	credential, key, err := resolveCredentialForProvider(ctx, st, provider, m.CredentialID, masterKey)
	if err != nil {
		return ModelProbeResult{Err: err}
	}
	return probeModelConnection(ctx, cfg, provider, credential, key, nil, m, connection, mode).ModelProbeResult
}

// ProviderModelProbe 是「批量测试某上游全部模型」里的一行。
type ProviderModelProbe struct {
	ModelID   string
	ModelName string
	ModelProbeResult
}

// TestProviderModels 对某个上游下的**全部模型**各做一次探测。
//
// 并发上限 3：一次批量测试可能同时打到同一个上游，无上限会把它当成压测
// （免费模型/低额度账号会直接 429，把「模型不可用」误报出来）。3 是
// 「等待可接受」与「不打爆上游」的折中。
//
// 每个模型独立的超时：一个卡住的目标不该让整批等到外层预算耗尽 ——
// 那会让「全部测试」这种交互变成一次长阻塞。
func TestProviderModels(ctx context.Context, st *store.Store, providerID string, masterKey []byte, cfg *config.Config, mode ModelProbeMode) ([]ProviderModelProbe, error) {
	provider, err := st.GetProvider(ctx, providerID)
	if err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, errors.New("provider not found")
	}
	models, err := st.ListUpstreamModels(ctx, providerID)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return []ProviderModelProbe{}, nil
	}

	timeout := cfg.UpstreamTimeout()
	if provider.TimeoutMs > 0 {
		timeout = time.Duration(provider.TimeoutMs) * time.Millisecond
	}
	// 与单模型测试同一口径：一次对话探测不该超过 60s，否则是上游卡住了。
	if timeout <= 0 || timeout > 60*time.Second {
		timeout = 60 * time.Second
	}

	const maxParallel = 3
	sem := make(chan struct{}, maxParallel)
	results := make([]ProviderModelProbe, len(models))
	var workers sync.WaitGroup
	for index := range models {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			modelCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			model := models[index]
			results[index] = ProviderModelProbe{
				ModelID:          model.ModelID,
				ModelName:        model.DisplayName,
				ModelProbeResult: TestUpstreamModel(modelCtx, st, &model, masterKey, cfg, mode),
			}
		}(index)
	}
	workers.Wait()
	return results, nil
}

func ProbeModelProtocols(ctx context.Context, st *store.Store, model *store.UpstreamModel, masterKey []byte, cfg *config.Config) ([]ModelProtocolProbe, error) {
	provider, err := st.GetProvider(ctx, model.ProviderID)
	if err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, errors.New("provider not found")
	}
	legacyEndpoint := cmp.Or(model.Endpoint, provider.Endpoint)
	legacyWire := cmp.Or(model.Protocol, provider.Protocol)
	hasLegacyOverride := model.Endpoint != "" || model.Protocol != ""
	connections := make([]store.ProviderConnection, 0, 4)
	switch {
	case hasLegacyOverride && len(provider.Connections) > 1:
		// 旧模型既有自己的地址、又配置了多条新连接时，只探测模型实际
		// 会走的那条，避免用别的连接误导诊断。
		connections = append(connections, store.ProviderConnection{Protocol: legacyWire, Endpoint: legacyEndpoint})
	case hasLegacyOverride || len(provider.Connections) == 0:
		// 旧模型专用地址（或尚未建立连接列表）没有「其它连接」可枚举，
		// 就对同一个地址试三种协议，找出上游实际支持哪一种。
		for _, wire := range []string{wireproto.Chat, wireproto.Response, wireproto.Anthropic} {
			connections = append(connections, store.ProviderConnection{Protocol: wire, Endpoint: legacyEndpoint})
		}
	default:
		connections = append(connections, provider.Connections...)
	}
	credential, key, keyErr := resolveCredentialForProvider(ctx, st, provider, model.CredentialID, masterKey)
	results := make([]ModelProtocolProbe, len(connections))
	var workers sync.WaitGroup
	for index, connection := range connections {
		workers.Go(func() {
			// 协议探测用 quick 模式：它要回答的是「哪条协议能通」，
			// 每协议跑一次真实对话会成倍放大成本，且不能改变协议判定。
			results[index] = probeModelConnection(ctx, cfg, provider, credential, key, keyErr, model, connection, ModelProbeQuick)
		})
	}
	workers.Wait()
	return results, nil
}

type ModelProtocolProbe struct {
	ModelProbeResult
}

func probeModelConnection(ctx context.Context, cfg *config.Config, provider *store.Provider, credential store.Credential, key string, keyErr error, model *store.UpstreamModel, connection store.ProviderConnection, mode ModelProbeMode) ModelProtocolProbe {
	result := ModelProtocolProbe{ModelProbeResult: ModelProbeResult{
		Protocol:        connection.Protocol,
		CredentialID:    credential.ID,
		CredentialLabel: credential.Label,
		Mode:            mode,
	}}
	if keyErr != nil {
		result.Err = keyErr
		return result
	}
	result.ModelProbeResult = testModelConnection(ctx, cfg, provider, credential, key, model, connection, mode)
	return result
}

// newModelProbeRequest 按模式构造探测请求。
func newModelProbeRequest(model *store.UpstreamModel, mode ModelProbeMode, wire rosetta.Protocol) *rosetta.ChatRequest {
	// 显式不请求思考：推理模型的思考预算会绕过 max_tokens 下限
	// （Anthropic 侧 budget >= max_tokens 时会把 max_tokens 顶到
	// budget+4096），一次「最小」探测会因此变成几千 token。探测要的是
	// 「能不能对话」，不是「思考得对不对」。
	if mode == ModelProbeChat {
		zero := 0.0
		return &rosetta.ChatRequest{
			Model:           model.ModelID,
			Messages:        []rosetta.Message{rosetta.System(chatProbeSystem), rosetta.User(chatProbeInput)},
			MaxOutputTokens: chatProbeMaxTokens,
			Temperature:     &zero,
			Thinking:        nil,
		}
	}
	maxTokens := probeMaxTokens
	if wire == rosetta.ProtoOpenAIResponses {
		// Responses 的 max_output_tokens 语义比 chat 的 max_tokens 更"硬"：
		// 16 足够产出一个 token，又不会触发某些上游的最小值校验。
		maxTokens = 16
	}
	return &rosetta.ChatRequest{
		Model:           model.ModelID,
		Messages:        []rosetta.Message{rosetta.User(probeInput)},
		MaxOutputTokens: maxTokens,
		Thinking:        nil,
	}
}

// truncateProbeReply 截断回显的回答，避免一段长回答把管理接口撑大。
// 按 rune 截断而不是字节：中文/emoji 被切一半会变成非法 UTF-8。
func truncateProbeReply(s string) string {
	s = strings.TrimSpace(s)
	const maxRunes = 160
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

func testModelConnection(ctx context.Context, cfg *config.Config, provider *store.Provider, credential store.Credential, apiKey string, model *store.UpstreamModel, connection store.ProviderConnection, mode ModelProbeMode) ModelProbeResult {
	start := time.Now()
	result := ModelProbeResult{
		Protocol:        connection.Protocol,
		CredentialID:    credential.ID,
		CredentialLabel: credential.Label,
		Mode:            mode,
	}
	timeout := cfg.UpstreamTimeout()
	if provider.TimeoutMs > 0 {
		timeout = time.Duration(provider.TimeoutMs) * time.Millisecond
	}
	entry := &ProviderEntry{Slug: provider.Slug, Endpoint: connection.Endpoint, Protocol: connection.Protocol, Timeout: timeout, ProxyURL: provider.ProxyURL}
	client, err := buildClient(ctx, entry, apiKey, cfg)
	if err != nil {
		result.Err = err
		return result
	}

	// OpenCode Go rejects chat requests without a conversation session. Model
	// probes are not a real conversation, but still need a stable value while
	// this one request and its retries are in flight.
	probeSession := strings.TrimSpace(httpx.RequestIDFromContext(ctx))
	if probeSession == "" {
		probeSession = fmt.Sprintf("%d", start.UnixNano())
	}
	ctx = WithOpenCodeSession(ctx, "probe-"+probeSession)

	resp, err := client.Chat(ctx, newModelProbeRequest(model, mode, client.Protocol()))
	result.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		// 把上游错误原样带出：那是管理员唯一能据以行动的信息（401 换 key、
		// 404 改模型名、403 开权限）。rosetta 的 APIError.Error() 已对凭据
		// 做掩码（httpx.MaskSecrets），不会把 key 回显出来。
		var apiErr *rosetta.APIError
		if errors.As(err, &apiErr) {
			result.InBand = apiErr.InBand
			result.HTTPStatus = apiErr.StatusCode
		}
		result.Err = err
		return result
	}

	result.OK = true
	result.HTTPStatus = http.StatusOK
	result.InputTokens = resp.Usage.InputTokens
	result.OutputTokens = resp.Usage.OutputTokens
	result.Reply = truncateProbeReply(resp.Text())

	// 对话模式的额外判据：HTTP 成功不等于「能对话」。
	// 有些中转站对不可用模型返回 200 + 空正文（或 200 + 一句"model unavailable"
	// 却放在非正文位置），只看状态码就会变成假绿 —— 而这正是这个模式存在的理由。
	if mode == ModelProbeChat && strings.TrimSpace(resp.Text()) == "" && len(resp.ToolCalls()) == 0 {
		result.OK = false
		result.Err = errors.New("上游返回成功，但响应里既没有正文也没有工具调用")
	}
	return result
}

// ModelCandidate 是模型发现返回的原始条目；容量字段为 0 表示上游未暴露。
type ModelCandidate struct {
	ID              string
	DisplayName     string
	ContextWindow   int
	MaxOutputTokens int
	// EffortLevels 是上游自报的思考挡位集合，**空表示上游没报**（而不是
	// 「不支持思考」—— 这两件事必须可区分，见 rawModelEntry 的注释）。
	//
	// 2026-10-14 新增：effort_levels 原本是纯手工填的列，但部分上游的
	// /models 明明带着答案（实测某上游返回
	// reasoning_supported_efforts=[low,medium,high,xhigh,max] 且
	// reasoning_default_effort=max）。手工填意味着管理员要么不知道、
	// 要么照着文档抄 —— 于是网关不披露、也不夹取，客户端发的档位裸奔。
	// 让发现路径把它带上来，导入时就填好，配置与上游同源。
	EffortLevels []string
	// SupportsThinking 三态：nil = 上游没报（不知道），指针 = 上游明说。
	// 用指针而不是 bool 是为了保住「不知道」—— 把「没报」当成 false 会让
	// 全部模型的思考被剥掉。
	SupportsThinking *bool
}

// DiscoverUpstreamModels 通过 rosetta 的 ListModels 拉取上游模型目录。
// 能力字段（上下文窗口/最大输出/思考挡位/思考三态）由 SDK 内置解析填好，
// 路径回退（/v1/models → /models，仅 404/410 触发）也由 SDK 承担。
// 网关只做「SDK ModelInfo → 本网关 ModelCandidate」的字段搬运。
func DiscoverUpstreamModels(ctx context.Context, st *store.Store, providerID string, masterKey []byte, cfg *config.Config) ([]ModelCandidate, error) {
	p, apiKey, err := resolveCredential(ctx, st, providerID, masterKey)
	if err != nil {
		return nil, err
	}

	// 与数据面使用同一个 provider 出站网络，同时禁止重定向：一个 302
	// 就能把带 API key 的探测扩大到任意主机，包括云元数据地址。
	client, err := probeHTTPClientFor(p.ProxyURL, 15*time.Second)
	if err != nil {
		return nil, err
	}

	rc, err := discoveryClient(ctx, p, apiKey, client)
	if err != nil {
		return nil, err
	}

	infos, err := rc.ListModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("模型列表探测失败：%w", err)
	}

	result := make([]ModelCandidate, 0, len(infos))
	for _, mi := range infos {
		if mi.ID == "" {
			continue
		}
		result = append(result, modelCandidateFromModelInfo(mi))
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("上游未返回任何模型")
	}
	return result, nil
}

// DiscoverModelCapabilities 用**指定的协议连接与 Key** 拉取单个模型的能力
// 元数据。存在这个入口的原因：默认连接可能只支持 Chat，而模型实际走
// Responses/Messages 时 /models 暴露的上下文与思考挡位并不相同；用默认连接
// 探测会把错误的能力值写进配置。
func DiscoverModelCapabilities(
	ctx context.Context,
	st *store.Store,
	providerID, modelID string,
	connection store.ProviderConnection,
	credentialID string,
	masterKey []byte,
) (ModelCandidate, error) {
	p, err := st.GetProvider(ctx, providerID)
	if err != nil {
		return ModelCandidate{}, err
	}
	if p == nil {
		return ModelCandidate{}, fmt.Errorf("provider not found")
	}
	apiKey, err := resolveAPIKeyForProvider(ctx, st, p, credentialID, masterKey)
	if err != nil {
		return ModelCandidate{}, err
	}
	client, err := probeHTTPClientFor(p.ProxyURL, 15*time.Second)
	if err != nil {
		return ModelCandidate{}, err
	}

	selected := *p
	selected.Endpoint = connection.Endpoint
	selected.Protocol = connection.Protocol
	rc, err := discoveryClient(ctx, &selected, apiKey, client)
	if err != nil {
		return ModelCandidate{}, err
	}
	info, err := rc.ModelInfo(ctx, modelID)
	if err != nil {
		return ModelCandidate{}, fmt.Errorf("上游未返回模型 %q 的能力信息：%w", modelID, err)
	}
	return modelCandidateFromModelInfo(info), nil
}

// discoveryClient 建一个只用于模型发现的 rosetta client。协议解析与数据面
// buildClient 同一份约定：配置值优先，auto 用 DetectClient 探测。
func discoveryClient(ctx context.Context, p *store.Provider, apiKey string, client *http.Client) (*rosetta.Client, error) {
	opts := []rosetta.Option{
		rosetta.WithEndpoint(p.Endpoint),
		rosetta.WithAPIKey(apiKey),
		rosetta.WithHTTPClient(client),
		rosetta.WithTimeout(15 * time.Second),
		// 与 buildClient 同一个决定：Anthropic 只发 x-api-key。
		rosetta.WithAnthropicBearerAuth(false),
	}
	configured := wireproto.Normalize(p.Protocol)
	if configured != "" && configured != wireproto.Auto {
		sdkProto, ok := wireproto.ToSDK(configured)
		if !ok {
			return nil, fmt.Errorf("provider %s: 未知的 protocol %q（合法值：%s）",
				p.Slug, configured, wireproto.AllowedValues)
		}
		opts = append(opts, rosetta.WithProtocol(sdkProto))
		return rosetta.NewClient(opts...)
	}
	detected, err := rosetta.DetectClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	opts = append(opts, rosetta.WithProtocol(detected.Protocol()))
	return rosetta.NewClient(opts...)
}

// modelCandidateFromModelInfo 把 SDK 的 ModelInfo 转成网关的 ModelCandidate。
// 三态映射：ThinkingReported=false 表示「上游没报」，映射为 nil；否则按
// SupportsThinking 给指针。
func modelCandidateFromModelInfo(mi rosetta.ModelInfo) ModelCandidate {
	c := ModelCandidate{
		ID:              mi.ID,
		DisplayName:     mi.DisplayName,
		ContextWindow:   mi.ContextWindow,
		MaxOutputTokens: mi.MaxOutputTokens,
		EffortLevels:    mi.EffortLevels,
	}
	if mi.ThinkingReported {
		v := mi.SupportsThinking
		c.SupportsThinking = &v
	}
	return c
}

// upstreamHTTPClient 是所有 rosetta 客户端共享的 HTTP 客户端（共用一个连接池）。
// 不用 SDK 自建 transport 的两个原因：它的 Proxy 为 nil，不读 HTTP_PROXY/
// HTTPS_PROXY；ResponseHeaderTimeout 固定 30s，而非流式上游要等完整生成才发
// 响应头，慢生成会在 30s 被掐断（网关非流式超时默认 120s）。这里恢复环境
// 代理、头超时放宽到 60s，连接池参数与 SDK 默认保持一致。CheckRedirect 留空，
// 由 SDK 补跨主机重定向防护；client.Timeout 也不设，超时一律走 ctx。
var upstreamHTTPClient = &http.Client{
	Transport: newUpstreamTransport(http.ProxyFromEnvironment),
}

// newUpstreamTransport 是所有上游连接的唯一构造点。
//
// 直连与走代理的 client 必须**逐字相同**，否则「走代理的上游」和
// 「直连的上游」在连接复用、超时行为上表现不同，排查时会被这个差异带偏。
// 把参数收敛到一个函数，是让两者不可能漂移的唯一可靠办法。
//
// 参数取值：
//   - MaxIdleConnsPerHost=128：流式请求在响应期间一直占用连接，空闲池太小
//     会让突发流量反复建连（TLS 握手 + TCP 慢启动）。128 覆盖单机网关的
//     并发流峰值，同时远低于会耗尽文件描述符的数量级。
//   - IdleConnTimeout=90s：略大于常见代理/LB 的 60s 空闲回收，避免用到
//     刚被对端关掉的连接。
//   - DialContext/TLSHandshakeTimeout=10s：黑洞上游（SYN 无响应）必须在
//     十秒级判定失败并转移，而不是拖到看门狗。
func newUpstreamTransport(proxy func(*http.Request) (*url.URL, error)) *http.Transport {
	return &http.Transport{
		Proxy:                 proxy,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: 60 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
	}
}

// upstreamProxyClients 按 proxy URL 缓存「走该代理的 http.Client」。
//
// # 为什么不能只改那一个共享 client 的 Proxy
//
// Proxy 是 **Transport 级**的属性，而 Transport 由 client 持有。一个全局
// 共享 client 意味着「要么全走代理、要么全不走」—— 而现实是上游服务商的
// 网络位置差异很大：api.openai.com 要翻墙、deepseek 直连即可、公司内网
// 的 vLLM 只能走内网代理。做成全局开关会让能直连的那些也平白多绕一跳，
// 延迟和故障面都上去。
//
// # 为什么按 URL 缓存而不是每把凭据建一个
//
// 每个 Transport 自带一套连接池。同一个 provider 下 N 把凭据若各建一个，
// 就是 N 套到同一个代理的连接池 —— MaxIdleConnsPerHost=64 会被 N 等分，
// 且代理侧同时维持 N 倍的空闲连接。而「同一 provider 的凭据共享代理配置」
// 是既定事实（出站网络挂在 provider 上，不在凭据行上），所以按 URL 缓存
// 恰好命中这个粒度。多个 provider 选同一条网络时也共享同一个 client ——
// 那正是「共享清单」想达成的效果。
//
// # 为什么值里放 *http.Client 而不是 *http.Transport
//
// buildClient 需要的是 client（WithHTTPClient 收 *http.Client）。放在值里
// 顺带把 Transport 的构造细节收拢在这一处。
var (
	upstreamProxyMu       sync.Mutex
	upstreamProxyClients  = make(map[string]*http.Client)
	upstreamProxyBuildErr = make(map[string]error)
)

// proxyHTTPClientFor 返回走指定代理的 client；proxyURL 为空表示不代理
// （回落到进程环境变量），此时返回全局共享的那个。
//
// 代理 URL 非法时返回错误，同时回落全局 client（调用方 buildClient 把错误
// 记进 prov.ProxyConfigError）。理由：代理配错是**配置错误**，不是运行时
// 故障 —— 但让整个 provider 建池失败会把症状变成「路由配好了、请求莫名 500」，
// 而根因躺在建池日志里没人看（这正是 ProviderFailure 机制要消灭的东西）。
// 更合适的做法是让它继续用直连 client 服务，同时把「代理没生效」说出来。
func proxyHTTPClientFor(proxyURL string) (*http.Client, error) {
	if strings.TrimSpace(proxyURL) == "" {
		return upstreamHTTPClient, nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" &&
		u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return upstreamHTTPClient, fmt.Errorf("网络 %q 的代理地址不合法（支持 http/https/socks5，如 http://127.0.0.1:7897）", proxyURL)
	}

	upstreamProxyMu.Lock()
	defer upstreamProxyMu.Unlock()
	if c, ok := upstreamProxyClients[proxyURL]; ok {
		return c, nil
	}
	// 代理地址的 scheme 已校验，这里不再判错；http.ProxyURL 只吃 *url.URL。
	tr := newUpstreamTransport(http.ProxyURL(u))
	c := &http.Client{Transport: tr}
	upstreamProxyClients[proxyURL] = c
	return c, nil
}

// probeHTTPClientFor 为模型发现、余额等辅助查询构造 client。
//
// 它与数据面共用 provider 的出站网络和连接池，但额外设置短超时并禁止
// 重定向 —— 这些请求携带 API key，且不该因为辅助功能拖住管理页面。
func probeHTTPClientFor(proxyURL string, timeout time.Duration) (*http.Client, error) {
	base, err := proxyHTTPClientFor(proxyURL)
	if err != nil {
		return nil, err
	}
	c := *base
	c.Timeout = timeout
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c, nil
}

// ProbeHTTPClientFor 供管理面做「协议探测」这类一次性探测用的 client。
//
// 为什么导出而不是让 admin 自己搓一个：出站网络（proxy）的 transport 参数
// 必须与数据面逐字一致（见 proxyHTTPClientFor 的注释）—— 探测「这条 endpoint
// 能不能走通」却用了另一套连接参数，结论就无法迁移到真实转发上，用户会看到
// 「探测通过但请求失败」。
//
// 重定向策略直接沿用 probeHTTPClientFor 的 http.ErrUseLastResponse：探测请求
// 携带 api_key，跟随跳转等于把凭据重发到响应头指定的任意地址（其中可能包含
// 内网主机），所以宁可把 3xx 当作这条路径的真实状态码上报，也不跟跳。
//
// timeout 由调用方给（协议探测用 10s），不复用其它探测的超时常量：单条探测的
// 时间上限是编排层（三条并发 + 总超时）的事，写死在 transport 层会让两层超时
// 打架。
func ProbeHTTPClientFor(proxyURL string, timeout time.Duration) (*http.Client, error) {
	return probeHTTPClientFor(proxyURL, timeout)
}

func buildClient(ctx context.Context, prov *ProviderEntry, apiKey string, cfg *config.Config, modelInfos ...rosetta.ModelInfo) (*rosetta.Client, error) {
	opts := []rosetta.Option{
		rosetta.WithEndpoint(prov.Endpoint),
		rosetta.WithAPIKey(apiKey),
		rosetta.WithMaxRetries(prov.MaxRetries),
		// NoIdempotencyKey 关闭 SDK 自带的对话 POST 重试（传输层错误与 429/503）。
		// SDK v1.0.0 起把 chat POST 标为 RetryIdempotent（"behaves like RetryAlways"），
		// 而 MaxRetries 默认 2 —— 与 DESIGN「对话是 POST，SDK 不重试，重试由
		// 故障转移链承担」的假设相反。不改的话，非流式慢生成（响应头晚于
		// ResponseHeaderTimeout=60s）会被原样重发，上游重复生成重复计费，
		// 且 Idempotency-Key 对 DeepSeek/vLLM/各类中转普遍无效。
		// 网关自己的重试策略：故障转移链（route_targets），不是同一个上游反复打。
		rosetta.WithQuirks(rosetta.Quirks{NoIdempotencyKey: true}),
		// Anthropic 只发 x-api-key，不额外发 Authorization: Bearer。
		// SDK 1.3.2 起 Bearer 变成默认（对齐官方 SDK 在 API 2026-10-21 的
		// 做法），于是一次请求会同时带两份同一把密钥。官方端点两种都收，
		// 但网关的上游绝大多数是第三方 Anthropic 兼容端点（DeepSeek / GLM /
		// Qwen / MiniMax 的 /anthropic，以及各类中转），它们对重复凭据的
		// 处理并不一致；而且同一个 secret 落到两条认证通道上，代理与访问日志
		// 的脱敏面也翻倍。旧行为（只发 x-api-key）对所有兼容端点都成立，
		// 关掉 Bearer 没有任何收益损失。r6_transport_test.go 守着这条约束。
		rosetta.WithAnthropicBearerAuth(false),
		// 只放行 thinking 一个保留键：显式关闭思考必须把它写进上游 payload，
		// 而各协议的开关形状不同（DeepSeek chat/anthropic 都是
		// {"thinking":{"type":"disabled"}}，responses 是 reasoning.effort:none）。
		// responses 侧走 EffortRaw，不需要这个键；chat 侧它不是保留键；
		// 真正需要放开的只有 anthropic 目标（SDK 把 thinking 列为保留键）。
		//
		// 不装 WithExtraOverrides(true)（全放开）：那会让未来任何越界写入
		// 静默覆盖 SDK 算好的 payload，extra_override_test.go 会当场红。
		//
		// 曾经要覆盖的 messages（Responses→chat 的 turn 合并）已在入站
		// ToRosetta 修掉：一轮 assistant 直接合成一条 Message 多 Block，
		// 出站编码器不再需要被改写。其余字段（tool_choice / response_format /
		// seed / user / penalties / prompt_cache_key / parallel_tool_calls /
		// store / previous_response_id …）本来就已迁到类型化字段。
		//
		// 保持默认（碰撞即 ErrInvalidRequest）是一道免费的护栏：未来谁再
		// 往 Extra 塞保留键，会在网关进程内被当场拒掉，而不是静默覆盖
		// SDK 算好的 payload。回归防线见 extra_override_test.go。
		// output_config 是第二个：DeepSeek/GLM/Qwen/MiniMax 的 Anthropic
		// 兼容端点忽略 budget_tokens，强度只认 output_config.effort
		// （见 internal/dialect）。SDK 只在结构化输出时写这个键，思考强度
		// 得由网关补进去；不放开就会撞上 ErrInvalidRequest。
		rosetta.WithExtraOverrideKeys("thinking", "output_config"),
	}
	// WithTimeout also bounds DetectClient's /models probe. Install it before
	// auto-detection so a hanging endpoint cannot hold pool construction for
	// the probe's standalone default timeout.
	if prov.Timeout > 0 {
		opts = append(opts, rosetta.WithTimeout(prov.Timeout))
	}
	// 代理：为空走全局共享 client（读进程环境变量），否则用该 provider
	// 独享的 client。代理配错时**不失败**，而是回落到全局 client 并把错误
	// 记进 ProviderFailure —— 理由见 proxyHTTPClientFor 的注释。
	hc, proxyErr := proxyHTTPClientFor(prov.ProxyURL)
	// Trace the transport for every protocol, including Anthropic. The
	// conversation-affinity wrapper remains protocol-specific; observation
	// must not be, because Anthropic and auto-probed providers otherwise have
	// no network timings exactly when an operator needs them.
	tracedHC := withHTTPTransport(hc, withAttemptTraceTransport(transportFor(hc)))
	opts = append(opts, rosetta.WithHTTPClient(tracedHC))
	prov.ProxyConfigError = proxyErr
	prov.Protocol = wireproto.Normalize(prov.Protocol)
	if prov.Protocol == "" || prov.Protocol == wireproto.Auto {
		// NewClient defaults to OpenAI Chat when no protocol is pinned; it does
		// not probe. Use DetectClient explicitly so "auto" means what the config
		// says. The probe inherits prov.Timeout installed above.
		// A failed probe must not make reload/build fail: keep serving with the
		// Chat fallback, then let the normal request path and failover logic
		// report the real upstream failure.
		detected, err := rosetta.DetectClient(ctx, opts...)
		if err != nil {
			prov.Protocol = wireproto.Chat
			opts = append(opts, rosetta.WithProtocol(rosetta.ProtoOpenAIChat))
		} else {
			prov.Protocol = wireproto.FromSDK(detected.Protocol())
			opts = append(opts, rosetta.WithProtocol(detected.Protocol()))
		}
	} else {
		switch prov.Protocol {
		case wireproto.Chat:
			opts = append(opts, rosetta.WithProtocol(rosetta.ProtoOpenAIChat))
		case wireproto.Response:
			opts = append(opts, rosetta.WithProtocol(rosetta.ProtoOpenAIResponses))
		case wireproto.Anthropic:
			opts = append(opts, rosetta.WithProtocol(rosetta.ProtoAnthropic))
		default:
			// 拼错的协议名此前被静默忽略 —— 不加 WithProtocol，退化成 SDK 的
			// 自动探测，请求打到错误的端点形态上，报出来的错误指向下游而非配置。
			// 配置错了就说配置错了。管理 API 在写入时已用同一份白名单校验过，
			// 这里是运行时（含 bootstrap 配置）的最后一道。
			return nil, fmt.Errorf("provider %s: 未知的 protocol %q（合法值：%s）",
				prov.Slug, prov.Protocol, wireproto.AllowedValues)
		}
	}
	// The affinity wrapper must be selected from the resolved protocol, not
	// the possibly-"auto" config value. Anthropic must not receive OpenAI's
	// cache-affinity headers.
	opts = append(opts, rosetta.WithHTTPClient(
		withConversationAffinityTransport(tracedHC, prov.Endpoint, prov.Protocol, prov.Slug)))
	opts = append(opts, rosetta.WithUnknownEvents(prov.Protocol == wireproto.Anthropic))

	// 把网关这一侧配好的模型能力注入 SDK 的模型档案。
	//
	// 为什么在这里而不是各自调用点：模型能力是**这个上游的**属性，而一个
	// client 恰好就是「一个上游 + 一把凭据」—— 数据面、探测、连通性测试三条
	// 路径都经过这里，注入一次就全覆盖，漏不掉。
	//
	// 为什么值得注入：这让 SDK 自己的 gateThinking 生效 —— 它会在「模型
	// 明确声明不支持思考」时返回 ErrThinkingUnsupported，而不是把一个思考
	// 请求发给一个根本不思考的模型、拿回一个 200 与一段不含推理的正文。
	// 注入前这个机制对本网关**形同虚设**：SDK 只信「Known」的条目，而除了
	// models 文件，网关从没告诉过它任何模型叫什么。
	//
	// 可变参数而非新参数：绝大多数调用点（bootstrap 配置、探测、连通性测试）
	// 没有模型档案可注入，而为一个「通常没有」的参数改全部调用点的签名
	// 只会制造噪音。
	if len(modelInfos) > 0 {
		opts = append(opts, rosetta.WithModelInfo(modelInfos...))
	}

	return rosetta.NewClient(opts...)
}

// loadProviderModels 把库里配好的模型思考能力转成 SDK 的 ModelInfo。
//
// 三态处理：nil = 未配置 → 不产出条目（让 SDK 放行），false = 明确不支持
// → 产出条目并设 DisableThinking，true = 支持。
func loadProviderModels(ctx context.Context, st *store.Store, providerID string, logger *slog.Logger) ([]store.UpstreamModel, []rosetta.ModelInfo) {
	models, err := st.ListUpstreamModels(ctx, providerID)
	if err != nil {
		logger.Warn("failed to read model capabilities for provider (thinking gate disabled)",
			"provider", providerID, "error", err)
		return nil, nil
	}
	infos := make([]rosetta.ModelInfo, 0, len(models))
	for _, m := range models {
		if m.SupportsThinking == nil && len(m.EffortLevels) == 0 {
			continue
		}
		info := rosetta.ModelInfo{ID: m.ModelID}
		if m.SupportsThinking != nil {
			info.SupportsThinking = *m.SupportsThinking
		}
		if m.SupportsThinking != nil && !*m.SupportsThinking {
			// 显式否认思考时必须同时设 DisableThinking：合并语义是 OR，
			// 单靠 SupportsThinking=false 压不过任何低优先级层（见 SDK 的
			// mergeInfo 注释）。设了它，「配了挡位」也不会把思考复活。
			info.DisableThinking = true
		}
		if len(m.EffortLevels) > 0 {
			levels := make([]string, 0, len(m.EffortLevels))
			for _, l := range m.EffortLevels {
				levels = append(levels, string(l))
			}
			info.EffortLevels = levels
		}
		infos = append(infos, info)
	}
	return models, infos
}

func resolveEnv(name string) string {
	return os.Getenv(name)
}

func decryptCredentialKey(enc []byte, masterKey []byte) (string, error) {
	if len(masterKey) == 0 {
		return "", crypto.ErrNoMasterKey
	}
	plain, err := crypto.Decrypt(enc, masterKey)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
