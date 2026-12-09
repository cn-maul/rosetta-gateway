package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/dialect"
	"github.com/cn-maul/rosetta-gateway/internal/effort"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/store"
	"github.com/cn-maul/rosetta-gateway/internal/upstream"
)

type ModelHandler struct {
	store     *store.Store
	masterKey []byte
	cfg       *config.Config
}

func NewModelHandler(st *store.Store, masterKey []byte, cfg *config.Config) *ModelHandler {
	return &ModelHandler{store: st, masterKey: masterKey, cfg: cfg}
}

// modelRequest 是上游模型的创建 / PATCH 输入。
//
// PATCH 语义（2026-09-21 重构）：字段为指针，nil = 未提供（保持原值）。
// ContextWindow / MaxOutputTokens 传 0 是合法值 —— 会落回 NULL，即「未设置」，
// 旧实现下这两个字段一旦写入就再也无法清空。
// @ts-type UpstreamModelUpdate
type modelRequest struct {
	ModelID            *string `json:"model_id"`
	DisplayName        *string `json:"display_name"`
	ContextWindow      *int    `json:"context_window"`
	MaxOutputTokens    *int    `json:"max_output_tokens"`
	Protocol           *string `json:"protocol"`
	Endpoint           *string `json:"endpoint"`
	ConnectionProtocol *string `json:"connection_protocol"`
	// CredentialID 是该模型指定使用的共享 Key。空串 = 使用上游默认 Key。
	CredentialID           *string `json:"credential_id"`
	NativeResponsesCompact *bool   `json:"native_responses_compact"`
	NativeProtocol         *bool   `json:"native_protocol"`

	// EffortLevels 是该模型支持的思考挡位（空串 = 清除，回到「未配置」）。
	//
	// 用逗号分隔的字符串而不是数组：这份配置天然要照着模型文档手工抄，
	// 字符串形式与库里那列、以及导出的 CSV 完全同形，少一次转换就少一处
	// 「界面能配但库里存不下」的环节。
	EffortLevels *string `json:"effort_levels"`

	// SupportsThinking 是「这个模型能不能思考」开关，三态：
	// 字段缺席 = 不改；true = 支持；false = 确定不支持；**null = 清除**
	// （回到「未配置」，网关不再干预）。
	//
	// 之所以要 null 这一档：库里那一列是可空的，而「清除」是界面上一个明确
	// 的动作（把勾去掉并保存）。裸 *bool 只能表达前三种 —— 省略和 null 都
	// 解不出来，于是「清除」永远做不到，只能从 true 翻到 false，而那在语义上
	// 完全相反（一个是「不知道」，一个是「确定不支持」）。
	//
	// 此前这一列已在 schema 里存在却**既无接口字段也无界面入口**，于是
	// 「配了不生效」—— 那正是这个字段要消灭的状态。
	SupportsThinking *nullableBool `json:"supports_thinking"`

	// ThinkingDialect 是该模型的思考方言。三种输入：
	//   字段缺席 = 不改（PATCH）／自动（Create，按模型名推断）；
	//   空串     = 显式设回「自动」；
	//   已知方言 = 管理员手工指定，推断不再覆盖它。
	//
	// 用 *string 而不是值类型，是为了保住「缺席」与「空串」的区别 ——
	// 前者是「别动」，后者是「改回自动」，两者在 PATCH 语义下完全不同。
	ThinkingDialect *string `json:"thinking_dialect"`

	// CanDisableThinking 是「这个模型能否真正关闭思考」的实测纠正，三态：
	//   字段缺席 = 不改（PATCH）／自动（Create，按厂商文档表）；
	//   true/false = 以实测为准；
	//   null = 清除，回到按厂商文档表判断。
	//
	// 为什么需要它：dialect 里那张「GLM-5.3 / Kimi K3 / MiniMax-M3.1-Flash
	// 不能关」的表描述的是直连厂商端点。中转站会归一化各家写法 ——
	// 实测 opencode.ai 的 glm-5.3、kimi-k3.1-pro 接受 disabled。不提供纠正
	// 入口时，用户点了「关思考」，网关却降级成最低档，上游照旧思考并计费。
	CanDisableThinking *nullableBool `json:"can_disable_thinking"`
}

// nullableBool 解码 JSON 的三态布尔：true / false / null。
//
// 字段缺席由外层的 *nullableBool 表达（指针为 nil），而这里的 null 表示
// 「显式清空」。两者必须分开 —— 缺席是「不改」，null 是「改成未配置」，
// 而 JSON 默认无法区分 null 与缺席（除非解到 *bool 的指针再判）。
type nullableBool struct {
	Value bool
	Valid bool // false = 显式 null，即清除
}

func (b *nullableBool) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		b.Valid = false
		return nil
	}
	var v bool
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("must be true, false or null: %w", err)
	}
	b.Value, b.Valid = v, true
	return nil
}

// asOpt 把已解码的三态转成落库用的可空指针：显式 null → nil（未配置）。
func (b *nullableBool) asOpt() *bool {
	if !b.Valid {
		return nil
	}
	v := b.Value
	return &v
}

// applyEffortLevels 把请求里的逗号分隔挡位解析进模型。
//
// 只做**语法**层面的一致化（大小写、别名、排序、重复），不替管理员判断
// 「这个模型到底支持哪些」—— 那是要照着厂商文档填的事实，网关猜不得。
// 解析不出任何已知档位时返回错误而不是静默忽略：忽略会让「填错了」表现为
// 「配了但没生效」，正是这个功能要消灭的那类沉默故障。
func applyEffortLevels(m *store.UpstreamModel, csv string) error {
	known, unknown := effort.ParseLevels(csv)
	if len(known) == 0 && len(unknown) == 0 {
		return nil // 空串 = 清除
	}
	if len(known) == 0 {
		return fmt.Errorf("effort_levels 里没有一个可识别的挡位（收到 %q），合法值：%s",
			csv, levelListHint())
	}
	m.EffortLevels = known
	m.UnknownLevels = unknown
	return nil
}

func levelListHint() string {
	names := make([]string, 0, len(effort.KnownLevels))
	for _, l := range effort.KnownLevels {
		names = append(names, string(l))
	}
	return strings.Join(names, " / ")
}

// applyThinkingDialect 校验并写入方言。
//
// 空串是合法值 = 自动，不是「无效」。非法值直接 400 而不是回落到自动：
// 静默回落会让「填错了」表现为「配了但没生效」，而方言猜错的代价是
// 真实请求 400。
func applyThinkingDialect(m *store.UpstreamModel, raw string) error {
	d, ok := dialect.Parse(raw)
	if !ok {
		names := make([]string, 0, len(dialect.All)+1)
		for _, known := range dialect.All {
			names = append(names, string(known))
		}
		return fmt.Errorf("thinking_dialect 取值不认识（收到 %q），合法值：auto（空串）/ %s",
			raw, strings.Join(names, " / "))
	}
	m.ThinkingDialect = d
	return nil
}

// canDisableSource 说明「能否关闭思考」这个判定来自哪里，供前端显示。
func canDisableSource(v *bool) string {
	if v == nil {
		return string(dialect.SourceDetected)
	}
	return "manual"
}

// @ts-type UpstreamModel
type modelResponse struct {
	ID                     string  `json:"id"`
	ProviderID             string  `json:"provider_id"`
	ModelID                string  `json:"model_id"`
	DisplayName            string  `json:"display_name"`
	ContextWindow          int     `json:"context_window"`
	MaxOutputTokens        int     `json:"max_output_tokens"`
	TokensPerSec           float64 `json:"tokens_per_sec,omitempty"`
	TtfbMs                 float64 `json:"ttfb_ms,omitempty"`
	SuccessRate            float64 `json:"success_rate"`
	CallCount              int     `json:"call_count,omitempty"`
	Protocol               string  `json:"protocol"`
	Endpoint               string  `json:"endpoint,omitempty"`
	ConnectionProtocol     string  `json:"connection_protocol"`
	CredentialID           string  `json:"credential_id"`
	NativeResponsesCompact bool    `json:"native_responses_compact"`
	NativeProtocol         bool    `json:"native_protocol"`

	// EffortLevels 是该模型真实支持的思考挡位（强度升序）。
	// 空切片 = 未配置，此时数据面不干预思考强度。
	EffortLevels []effort.Level `json:"effort_levels"`
	// UnknownLevels 是配置里出现但网关不认识的原样值：前端必须显示出来，
	// 否则「配了不生效」会变成无从排查的静默失败。
	UnknownLevels []string `json:"unknown_effort_levels,omitempty"`
	// SupportsThinking 三态：nil = 未配置（不下发该字段），
	// true/false 才是显式声明。
	SupportsThinking *bool `json:"supports_thinking,omitempty"`
	// CanDisableThinking 是实测纠正值：nil = 按厂商文档表（默认）。
	CanDisableThinking *bool `json:"can_disable_thinking,omitempty"`
	// EffectiveCanDisable 是**最终会不会依据它下发关闭**，由后端算好下发，
	// 前端不再自己推一遍（与方言的 effective 字段同一理由）。
	EffectiveCanDisable bool `json:"effective_can_disable_thinking"`
	// CanDisableSource 说明 EffectiveCanDisable 来自实测纠正还是文档表。
	CanDisableSource string `json:"can_disable_thinking_source"`

	// ThinkingDialect 是库里配的方言，空串 = 自动。
	// EffectiveDialect 是**真正会用的那个**（自动 + 模型名推断的结果），
	// 由后端算好下发：前端自己再推一遍就是两套口径，早晚对不上。
	ThinkingDialect  dialect.Dialect `json:"thinking_dialect"`
	EffectiveDialect dialect.Dialect `json:"effective_thinking_dialect"`
	// DialectSource 说明 EffectiveDialect 是手工配的、推断的、还是兜底。
	DialectSource dialect.Source `json:"thinking_dialect_source"`

	// RouteCount 是引用该模型的路由链数量；IsRouteHead 表示它是不是
	// 某条链的**链首**（2026-10-14 随「可删除非链首模型」一起加）。
	//
	// 前端要靠这两个字段把删除按钮置灰并说清原因：链首删不掉（后端回 409），
	// 让用户点下去撞一次再读错误消息，不如一开始就告诉他该去「路由」页改。
	RouteCount  int  `json:"route_count,omitempty"`
	IsRouteHead bool `json:"is_route_head"`
}

func applyModelConnection(model *store.UpstreamModel, request modelRequest) error {
	if request.ConnectionProtocol != nil {
		if request.Protocol != nil || request.Endpoint != nil {
			return errors.New("connection_protocol cannot be combined with protocol or endpoint overrides")
		}
		wire := protocol.Normalize(*request.ConnectionProtocol)
		if _, ok := protocol.ToSDK(wire); wire != "" && !ok {
			return errors.New("connection_protocol must be empty, chat, response, or anthropic")
		}
		model.ConnectionProtocol, model.Protocol, model.Endpoint = wire, "", ""
	} else if request.Protocol != nil || request.Endpoint != nil {
		model.ConnectionProtocol = ""
	}
	if request.Protocol != nil {
		value := protocol.Normalize(*request.Protocol)
		if _, ok := protocol.ToSDK(value); value != "" && !ok {
			return errors.New("protocol must be empty, chat, response, or anthropic")
		}
		model.Protocol = value
	}
	if request.Endpoint != nil {
		model.Endpoint = strings.TrimSpace(*request.Endpoint)
		if model.Endpoint != "" {
			if err := validateProbeEndpoint(model.Endpoint); err != nil {
				return err
			}
		}
	}
	if request.NativeResponsesCompact != nil {
		model.NativeResponsesCompact = *request.NativeResponsesCompact
	}
	if request.CredentialID != nil {
		model.CredentialID = strings.TrimSpace(*request.CredentialID)
	}
	if request.NativeProtocol != nil {
		model.NativeProtocol = *request.NativeProtocol
	}
	wire := cmp.Or(model.ConnectionProtocol, model.Protocol)
	if model.NativeResponsesCompact && wire != "" && wire != protocol.Response {
		return errors.New("native Responses compaction requires the Responses protocol")
	}
	return nil
}

func (h *ModelHandler) List(w http.ResponseWriter, r *http.Request, providerID string) {
	if !requireProvider(w, r, h.store, providerID) {
		return
	}

	models, err := h.store.ListUpstreamModels(r.Context(), providerID)
	if err != nil {
		writeServerError(w, "list upstream models", err)
		return
	}
	// 统计只来自历史真实调用，不做探测；未调用过的模型不在 map 中，速度/成功率留空。
	stats, _ := h.store.ListModelThroughput(r.Context(), providerID)

	// 路由引用关系：一次性拉全链再本地映射，不对每个模型各查一次（N+1）。
	// 链首判定同时看 route_targets 的 position=0 与 routes 的镜像列：
	// 正常写入路径会让两者一致，异常数据下两处都查可避免界面给出可点但必败的删除按钮。
	refs, err := h.store.RouteReferencesByModel(r.Context())
	if err != nil {
		writeServerError(w, "load route references", err)
		return
	}
	mirrorHeads, err := h.store.RouteHeadMirrorsByModel(r.Context())
	if err != nil {
		writeServerError(w, "load route compat heads", err)
		return
	}

	result := make([]modelResponse, 0, len(models))
	for _, m := range models {
		resp := toModelResponse(m)
		if st, ok := stats[m.ModelID]; ok {
			resp.TokensPerSec = st.Tps
			resp.TtfbMs = st.TtfbMs
			resp.SuccessRate = st.SuccessRate
			resp.CallCount = st.SuccessSample
		}
		resp.RouteCount = refs.Count(m.ID)
		resp.IsRouteHead = refs.IsHead(m.ID) || mirrorHeads[m.ID]
		result = append(result, resp)
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *ModelHandler) Create(w http.ResponseWriter, r *http.Request, providerID string) {
	if !requireProvider(w, r, h.store, providerID) {
		return
	}

	var req modelRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	modelID := strings.TrimSpace(derefStr(req.ModelID))
	if modelID == "" {
		writeError(w, http.StatusBadRequest, "model_id is required")
		return
	}

	ctxWindow := derefInt(req.ContextWindow)
	maxOut := derefInt(req.MaxOutputTokens)
	if ctxWindow < 0 || maxOut < 0 {
		writeError(w, http.StatusBadRequest, "context_window and max_output_tokens cannot be negative")
		return
	}

	m := &store.UpstreamModel{
		ID:              generateID(),
		ProviderID:      providerID,
		ModelID:         modelID,
		DisplayName:     strings.TrimSpace(derefStr(req.DisplayName)),
		ContextWindow:   ctxWindow,
		MaxOutputTokens: maxOut,
	}
	// 挡位：nil = 不设置（与 PATCH 的 nil 语义一致）。单条创建多用于「导入时
	// 顺手补一条」，管理员此刻往往没有档位信息，所以只在显式传了才校验。
	if req.EffortLevels != nil {
		if err := applyEffortLevels(m, *req.EffortLevels); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.SupportsThinking != nil {
		m.SupportsThinking = req.SupportsThinking.asOpt()
	}
	if req.ThinkingDialect != nil {
		if err := applyThinkingDialect(m, *req.ThinkingDialect); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.CanDisableThinking != nil {
		m.CanDisableThinking = req.CanDisableThinking.asOpt()
	}
	if err := applyModelConnection(m, req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := h.store.CreateUpstreamModel(r.Context(), m); err != nil {
		if errors.Is(err, store.ErrProviderConnectionMissing) || errors.Is(err, store.ErrProviderCredentialMissing) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if store.IsUniqueViolation(err) {
			writeError(w, http.StatusConflict, "该上游下已存在同名模型")
			return
		}
		writeServerError(w, "create upstream model", err)
		return
	}

	writeJSON(w, http.StatusCreated, toModelResponse(*m))
}

func (h *ModelHandler) Update(w http.ResponseWriter, r *http.Request, id string) {
	existing, err := h.store.GetUpstreamModel(r.Context(), id)
	if err != nil {
		writeServerError(w, "get upstream model", err)
		return
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}

	var req modelRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	if req.ModelID != nil {
		v := strings.TrimSpace(*req.ModelID)
		if v == "" {
			writeError(w, http.StatusBadRequest, "model_id cannot be empty")
			return
		}
		// A7-12：已有历史用量时不允许改名。
		//
		// 用量归档以 (provider_id, upstream_model) 定位历史行；改名后
		// 旧数据留在旧名下、配置指向新名，按模型分组与对账会永久分叉。
		// 还没产生过用量的模型仍允许改名 —— 那正是“建完发现拼错了”的
		// 正常场景，一刀切禁止只会逼用户删了重建、顺带丢掉已配好的路由。
		if v != existing.ModelID {
			used, err := h.store.UpstreamModelUsageExists(r.Context(), existing.ProviderID, existing.ModelID)
			if err != nil {
				writeServerError(w, "check model usage history", err)
				return
			}
			if used {
				writeError(w, http.StatusConflict,
					"该上游模型已有历史用量，不能改名（历史归档按 model_id 定位）。请新建模型并迁移路由，或保留原名")
				return
			}
		}
		existing.ModelID = v
	}
	// 可清空字段：空串即清空
	if req.DisplayName != nil {
		existing.DisplayName = strings.TrimSpace(*req.DisplayName)
	}
	// 传 0 = 显式清空（落 NULL）；负数是非法输入
	if req.ContextWindow != nil {
		if *req.ContextWindow < 0 {
			writeError(w, http.StatusBadRequest, "context_window cannot be negative")
			return
		}
		existing.ContextWindow = *req.ContextWindow
	}
	if req.MaxOutputTokens != nil {
		if *req.MaxOutputTokens < 0 {
			writeError(w, http.StatusBadRequest, "max_output_tokens cannot be negative")
			return
		}
		existing.MaxOutputTokens = *req.MaxOutputTokens
	}
	// 挡位：nil = 不改；空串 = 清除（回到「未配置」，数据面不再干预强度）。
	if req.EffortLevels != nil {
		if err := applyEffortLevels(existing, *req.EffortLevels); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// 支持思考：nil = 不改；null = 清除（回到未配置）；true/false = 显式声明。
	if req.SupportsThinking != nil {
		existing.SupportsThinking = req.SupportsThinking.asOpt()
	}
	// 方言：nil = 不改；空串 = 改回自动（按模型名推断）；已知值 = 手工指定。
	if req.ThinkingDialect != nil {
		if err := applyThinkingDialect(existing, *req.ThinkingDialect); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// 能否关闭思考：nil = 不改；null = 清除（回到文档表）；true/false = 实测值。
	if req.CanDisableThinking != nil {
		existing.CanDisableThinking = req.CanDisableThinking.asOpt()
	}
	if err := applyModelConnection(existing, req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := h.store.UpdateUpstreamModel(r.Context(), id, existing); err != nil {
		if errors.Is(err, store.ErrProviderConnectionMissing) || errors.Is(err, store.ErrProviderCredentialMissing) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if store.IsUniqueViolation(err) {
			writeError(w, http.StatusConflict, "该上游下已存在同名模型")
			return
		}
		writeNotFoundOrError(w, "update upstream model", "上游模型不存在（可能已被并发删除）", err)
		return
	}

	writeJSON(w, http.StatusOK, toModelResponse(*existing))
}

// Delete 删除一个上游模型，并自动把它从故障转移链里摘掉（2026-10-14）。
//
// 与旧行为的差别如下，都是往「让删除可用」的方向改的：
//   - 摘链：链上的非链首成员可以被删掉，不必先去「路由」页手工移除。
//     原来 route_targets.upstream_model_id 是 ON DELETE RESTRICT，删任何
//     被引用的模型都会被数据库直接拒绝，界面上只是一句不明的错误。
//
// 链首仍然拒绝（409）：链的顺序是「先试谁」的显式配置，替管理员顺延等于
// 悄悄改了他的流量分配。处置办法写进错误消息，让他知道去哪儿改。
func (h *ModelHandler) Delete(w http.ResponseWriter, r *http.Request, id string) {
	affected, err := h.store.DeleteUpstreamModelDetaching(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrModelIsRouteHead) {
			writeError(w, http.StatusConflict,
				"该模型是某条路由的首选目标（链首），不能直接删除 —— 请先到「路由」页把该路由的首选目标换成别的模型")
			return
		}
		writeDeleteError(w, "delete upstream model", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":               "deleted",
		"detached_from_routes": affected,
		"detached_route_count": len(affected),
	})
}

// modelTestResponse 是单模型可用性探测的响应体。
//
// # 为什么状态码恒为 200，失败放在 body 里
//
// 与 provider 的 Test 同一口径：探测失败的原因有十几种（凭据错、模型不存在、
// 没权限、上游 5xx、超时、网络不通），每一种都是**探测的结论**而不是
// 「这个管理接口调用失败」。用 4xx/5xx 表达它们，会让前端只能拿到
// ApiFail 里那句统一的错误文案，反而丢掉了真正的诊断信息。
//
// 只有「你调的 id 不存在」才用 404 —— 那是调用方用错了接口，不是模型不可用。
// @ts-type ModelTestResult
type modelTestResponse struct {
	Status string `json:"status"` // "ok" | "error"
	// ModelID 回显被探测的上游模型名。前端把它显示在结果里，
	// 避免「点了 A 行、结果来自 B 行」这种复核不了的错觉。
	ModelID    string `json:"model_id"`
	ProviderID string `json:"provider_id"`
	Message    string `json:"message"`
	// LatencyMs 是端到端往返耗时（含上游生成 1 个 token 的时间）。
	LatencyMs int64 `json:"latency_ms"`
	// InputTokens / OutputTokens 是上游回报的真实用量。带出来是为了让
	// 「这次探测花了多少」可见 —— 探测会真实计费，不该是个隐形成本。
	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
	// InBand 表示上游用 HTTP 200 + 错误体回绝了请求（部分中转网关如此）。
	// 前端据此把文案说明白，否则「HTTP 成功却报错」看起来像网关自己坏了。
	InBand bool `json:"in_band,omitempty"`
	// Hint 是把上游错误翻成的**下一步动作**（失败时才有）。
	//
	// 为什么 message 不够：message 是上游英文原文，它准确但不回答「所以呢」。
	// 而 401/403/404/402/429 在「这个模型现在能不能用」这个场景下各自对应
	// 一个完全不同的动作（换 key / 开权限 / 改模型名 / 充值 / 等一会），
	// 必须点破，否则用户只能自己把英文错误翻译成操作判断。
	Hint string `json:"hint,omitempty"`
	// Mode 是这次探测用的形态：chat（真实对话）或 probe（最小推理）。
	Mode string `json:"mode,omitempty"`
	// HTTPStatus 是上游返回的状态码（0 = 没拿到响应）。地区限制这类 403
	// 的原文各家不同，状态码才是稳定的那部分。
	HTTPStatus int `json:"http_status,omitempty"`
	// Protocol 是实际走的线上协议；CredentialID/Label 是实际用的那把 Key。
	//
	// 探测与数据面选 Key 的规则不同（数据面在健康 Key 里按权重挑），
	// 多 Key 权限不一致时，这两个字段是解释「测试绿、真用红」的唯一线索。
	Protocol        string `json:"protocol,omitempty"`
	CredentialID    string `json:"credential_id,omitempty"`
	CredentialLabel string `json:"credential_label,omitempty"`
	// Reply 是模型真的回答了什么（截断到 160 字符）。「能对话」的最终证据。
	Reply string `json:"reply,omitempty"`
}

// probeErrorHint 把上游错误翻成管理员下一步该做什么。
//
// 刻意逐个状态码手写而不是按文案猜：文案是上游的、随时可能变，状态码是
// 协议层稳定的。这是三家审计里 new-api 做对的一条 —— 判定优先用结构化信号
// （HTTP 状态码 / vendor 的 code），关键词匹配只当最后兜底。
func probeErrorHint(err error) string {
	var apiErr *rosetta.APIError
	if !errors.As(err, &apiErr) {
		return "上游连接失败或超时：检查 endpoint 是否可达，以及网络与代理设置"
	}
	message := strings.ToLower(apiErr.Message)
	if strings.Contains(message, "missingsessionid") || strings.Contains(message, "x-opencode-session") {
		return "OpenCode 要求会话标识：确认客户端发送 x-opencode-session，并让网关转发该头"
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		return "凭据无效或已过期：更新该上游的 API Key"
	case http.StatusForbidden:
		return "账号无权使用该模型：在上游后台开通权限，或换一个模型"
	case http.StatusNotFound, http.StatusGone:
		return "上游没有这个模型：核对模型名拼写与大小写，或改用上游列表里的名字"
	case http.StatusPaymentRequired:
		return "上游余额不足：充值，或换一把凭据"
	case http.StatusTooManyRequests:
		return "被上游限流：稍后重试，或换一把凭据"
	}
	if apiErr.StatusCode >= 500 {
		return "上游服务端错误：该模型此刻不可用，故障转移链会改打其他上游"
	}
	return "上游拒绝了这次请求：对照上面的错误原文检查请求参数"
}

// @ts-type ModelProtocolTestResult
type modelProtocolTestResponse struct {
	Protocol string `json:"protocol"`
	modelTestResponse
}

func (h *ModelHandler) TestProtocols(w http.ResponseWriter, r *http.Request, id string) {
	model, err := h.store.GetUpstreamModel(r.Context(), id)
	if err != nil {
		writeServerError(w, "get upstream model", err)
		return
	}
	if model == nil {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	cfg := h.cfg
	if cfg == nil {
		cfg = config.Default()
	}
	ctx, cancel := context.WithTimeout(r.Context(), protocolProbeBudget)
	defer cancel()
	results, err := upstream.ProbeModelProtocols(ctx, h.store, model, h.masterKey, cfg)
	if err != nil {
		writeServerError(w, "read provider protocol connections", err)
		return
	}
	response := make([]modelProtocolTestResponse, 0, len(results))
	for _, result := range results {
		response = append(response, modelProtocolTestResponse{result.Protocol, modelTestReply(model, result.ModelProbeResult)})
	}
	writeJSON(w, http.StatusOK, response)
}

// @ts-type ModelCapabilityPayload
type modelCapabilityPayload struct {
	// ModelID 允许带上编辑框里尚未保存的模型名；空串 = 用库里的值。
	ModelID string `json:"model_id"`
	// ConnectionProtocol 为空串表示上游默认连接；nil = 用模型已保存的选择。
	ConnectionProtocol *string `json:"connection_protocol"`
	// CredentialID 为空串表示上游默认 Key；nil = 用模型已保存的选择。
	CredentialID *string `json:"credential_id"`
}

// @ts-type ModelCapability
type modelCapabilityResponse struct {
	Status           string `json:"status"`
	Message          string `json:"message,omitempty"`
	ModelID          string `json:"model_id"`
	ContextWindow    int    `json:"context_window"`
	MaxOutputTokens  int    `json:"max_output_tokens"`
	EffortLevels     string `json:"effort_levels"`
	SupportsThinking *bool  `json:"supports_thinking,omitempty"`
	ThinkingDialect  string `json:"thinking_dialect,omitempty"`
}

// Capabilities 用当前表单选择的协议连接与 Key 拉取单个模型的能力元数据。
// 这是给「编辑模型」里那个刷新按钮用的：默认连接可能只支持 Chat，拿它去
// 探测会把另一个协议下的上下文/思考挡位读错。
func (h *ModelHandler) Capabilities(w http.ResponseWriter, r *http.Request, id string) {
	model, err := h.store.GetUpstreamModel(r.Context(), id)
	if err != nil {
		writeServerError(w, "get upstream model", err)
		return
	}
	if model == nil {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}

	var req modelCapabilityPayload
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	provider, err := h.store.GetProvider(r.Context(), model.ProviderID)
	if err != nil {
		writeServerError(w, "get provider", err)
		return
	}
	if provider == nil {
		writeError(w, http.StatusNotFound, "provider not found")
		return
	}

	var connection store.ProviderConnection
	if req.ConnectionProtocol == nil {
		selected, ok := provider.ModelConnection(*model)
		if !ok {
			writeError(w, http.StatusBadRequest, store.ErrProviderConnectionMissing.Error())
			return
		}
		connection = selected
	} else if wire := protocol.Normalize(*req.ConnectionProtocol); wire == "" {
		if len(provider.Connections) > 0 {
			connection = provider.Connections[0]
		} else {
			connection = store.ProviderConnection{Protocol: provider.Protocol, Endpoint: provider.Endpoint}
		}
	} else {
		selected, ok := provider.Connection(wire)
		if !ok {
			writeError(w, http.StatusBadRequest, store.ErrProviderConnectionMissing.Error())
			return
		}
		connection = selected
	}

	modelID := strings.TrimSpace(req.ModelID)
	if modelID == "" {
		modelID = model.ModelID
	}
	credentialID := model.CredentialID
	if req.CredentialID != nil {
		credentialID = *req.CredentialID
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	candidate, err := upstream.DiscoverModelCapabilities(
		ctx, h.store, provider.ID, modelID, connection, credentialID, h.masterKey,
	)
	if err != nil {
		writeJSON(w, http.StatusOK, modelCapabilityResponse{
			Status: "error", Message: err.Error(), ModelID: modelID,
		})
		return
	}
	effective, _ := dialect.Resolve(dialect.Auto, modelID)
	writeJSON(w, http.StatusOK, modelCapabilityResponse{
		Status:           "ok",
		ModelID:          modelID,
		ContextWindow:    candidate.ContextWindow,
		MaxOutputTokens:  candidate.MaxOutputTokens,
		EffortLevels:     effortCSV(candidate.EffortLevels),
		SupportsThinking: candidate.SupportsThinking,
		ThinkingDialect:  string(effective),
	})
}

// Test 对单个上游模型发一次最小真实推理，验证它现在可用。
//
// 与 ProviderHandler.Test 的分工：那个测的是「provider 这个 endpoint + 凭据
// 通不通」（拉 /models），**证明不了任何具体模型能推理** —— 模型下架、
// 账号无权限、名字写错时 /models 全都照常返回。所以这里的判据只能是
// 真的发一次推理请求，见 upstream.TestUpstreamModel 的说明与成本分析。
//
// 路径用 upstream_models.id 而不是 model_id 字符串：前者是稳定的主键，
// 后者在同一 provider 下唯一但在跨 provider 之间会重名，拿它做路径参数
// 无法唯一定位（而且可能含 / 等需要转义的字符）。
func (h *ModelHandler) Test(w http.ResponseWriter, r *http.Request, id string) {
	m, err := h.store.GetUpstreamModel(r.Context(), id)
	if err != nil {
		writeServerError(w, "get upstream model", err)
		return
	}
	if m == nil {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}

	// 超时取「provider 自身超时 + 余量」：探测走的是同一条上游路径，
	// 给它比 provider 更短的预算会得到一个无法归因的 ctx 超时。
	// 上界 60s：一次 max_tokens=1 的调用不该更久，真卡住就得报出来，
	// 而不是让管理请求也跟着挂住。
	//
	// cfg 的空值兜底：NewModelHandler 的其它调用点（Discover）不碰 cfg，
	// 所以历史上允许传 nil（测试里就是这么用的）。本端点要经 cfg 算超时，
	// 是第一个真正依赖它的路径 ——
	// 请求路径上 deref 一个 nil 指针会把 500 变成 panic，这里补上兜底。
	cfg := h.cfg
	if cfg == nil {
		cfg = config.Default()
	}
	timeout := cfg.UpstreamTimeout()
	if timeout <= 0 || timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	mode, err := upstream.ParseModelProbeMode(r.URL.Query().Get("mode"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res := upstream.TestUpstreamModel(ctx, h.store, m, h.masterKey, cfg, mode)
	writeJSON(w, http.StatusOK, modelTestReply(m, res))
}

// @ts-type ProviderModelTestResult
type providerModelTestResult struct {
	// ModelName 是展示名（可空）。model_id 已由内嵌的 modelTestResponse 提供，
	// 这里不能再声明一次同名字段 —— 同深度不同名字段会在 JSON 里产生重复键，
	// 编码器只会保留浅层那个，另一处就成了永远不生效的死字段。
	ModelName string `json:"model_name,omitempty"`
	modelTestResponse
}

// @ts-type ProviderModelTestResponse
type providerModelTestResponse struct {
	Mode    string                    `json:"mode"`
	Total   int                       `json:"total"`
	OK      int                       `json:"ok"`
	Failed  int                       `json:"failed"`
	Results []providerModelTestResult `json:"results"`
}

// TestProviderModels 对某个上游下的全部模型做一次对话测试（批量）。
//
// 结果**逐模型**返回而不是整批一个状态：批量测试的价值就在于看哪几个红、
// 以及红在哪一步（403 地区限制 / 404 名字 / 429 限流 各自动作不同）。
//
// 预算：并发 3（见 upstream.TestProviderModels）、每模型最长 60s、整批上限
// 5 分钟。超时是**每个模型独立**的，所以最坏情况是一两个卡住的模型吃掉
// 自己的预算，不会把整批拖死。
func (h *ModelHandler) TestProviderModels(w http.ResponseWriter, r *http.Request, providerID string) {
	if !requireProvider(w, r, h.store, providerID) {
		return
	}
	mode, err := upstream.ParseModelProbeMode(r.URL.Query().Get("mode"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg := h.cfg
	if cfg == nil {
		cfg = config.Default()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	results, err := upstream.TestProviderModels(ctx, h.store, providerID, h.masterKey, cfg, mode)
	if err != nil {
		writeServerError(w, "test provider models", err)
		return
	}
	response := providerModelTestResponse{
		Mode:    string(mode),
		Total:   len(results),
		Results: make([]providerModelTestResult, 0, len(results)),
	}
	for index := range results {
		item := results[index]
		if item.OK {
			response.OK++
		} else {
			response.Failed++
		}
		response.Results = append(response.Results, providerModelTestResult{
			ModelName:         item.ModelName,
			modelTestResponse: modelTestReply(&store.UpstreamModel{ModelID: item.ModelID, ProviderID: providerID}, item.ModelProbeResult),
		})
	}
	writeJSON(w, http.StatusOK, response)
}

func modelTestReply(m *store.UpstreamModel, res upstream.ModelProbeResult) modelTestResponse {
	resp := modelTestResponse{
		Status:          "ok",
		ModelID:         m.ModelID,
		ProviderID:      m.ProviderID,
		LatencyMs:       res.LatencyMs,
		InputTokens:     res.InputTokens,
		OutputTokens:    res.OutputTokens,
		InBand:          res.InBand,
		Mode:            string(res.Mode),
		HTTPStatus:      res.HTTPStatus,
		Protocol:        res.Protocol,
		CredentialID:    res.CredentialID,
		CredentialLabel: res.CredentialLabel,
		Reply:           res.Reply,
	}
	if res.Err != nil {
		resp.Status = "error"
		resp.Message = res.Err.Error()
		resp.Hint = probeErrorHint(res.Err)
	} else {
		resp.Message = fmt.Sprintf("模型可对话，%dms", res.LatencyMs)
	}
	return resp
}

// @ts-type DiscoveredModel
type discoveredModel struct {
	ModelID         string `json:"model_id"`
	DisplayName     string `json:"display_name,omitempty"`
	ContextWindow   int    `json:"context_window,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	// EffortLevels 是从上游 /models 读到的挡位集合，**空串 = 上游没报**。
	//
	// 空串与「上游报了但一个都不认识」在响应里**刻意不可区分**：
	// 前端据此把两者都呈现为「未预填、需手工勾选」。区分它们需要多带一个
	// 字段与一层 UI，而处置动作完全相同（去勾选框看一眼），不值得。
	// 真正会被保留的是 unknown（见 importEffortLevels 的注释）。
	EffortLevels string `json:"effort_levels,omitempty"`
	// SupportsThinking 三态：字段缺席 = 上游没报（不知道，网关不干预）；
	// true/false = 上游明说。用 *bool 就是为了保住这个「不知道」。
	SupportsThinking *bool `json:"supports_thinking,omitempty"`
	// ThinkingDialect / DialectSource 是按模型名推断出的方言，供添加时
	// **预填**给管理员看；他不认同可以改成别的，改过之后就不再推断。
	ThinkingDialect dialect.Dialect `json:"thinking_dialect"`
	DialectSource   dialect.Source  `json:"thinking_dialect_source"`
}

// effortCSV 把上游报的挡位数组转成库里那一列的 CSV 形状。
//
// 走 effort.ParseLevels 是必须的：它做去重、按强度升序排序、把
// UnknownLevels 原样留下。直接 strings.Join 的话，
// 「high,low,low」会以这种形态落库，且厂商私有值会被丢掉 ——
// 而那些值恰恰是**上游可能认得、网关不认识**的，扔掉等于配了不生效
// 且无从查起（见 effort 包的说明）。
func effortCSV(levels []string) string {
	if len(levels) == 0 {
		return ""
	}
	known, unknown := effort.ParseLevels(strings.Join(levels, ","))
	return effort.FormatLevels(known, unknown)
}

// Discover 直接拉取上游原始 /models，带出各家扩展的上下文/最大输出容量；
// 探测不到的条目用「设置」里的默认容量兜底，一并返回给前端。
func (h *ModelHandler) Discover(w http.ResponseWriter, r *http.Request, providerID string) {
	if !requireProvider(w, r, h.store, providerID) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	cands, err := upstream.DiscoverUpstreamModels(ctx, h.store, providerID, h.masterKey, h.cfg)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "error", "message": err.Error()})
		return
	}

	def, err := h.store.GetModelDefaults(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "error", "message": err.Error()})
		return
	}

	result := make([]discoveredModel, 0, len(cands))
	for _, c := range cands {
		name := c.DisplayName
		if name == "" {
			name = c.ID
		}
		ctxWindow := c.ContextWindow
		if ctxWindow <= 0 {
			ctxWindow = def.ContextWindow
		}
		maxOut := c.MaxOutputTokens
		if maxOut <= 0 {
			maxOut = def.MaxOutputTokens
		}
		effective, source := dialect.Resolve(dialect.Auto, c.ID)
		result = append(result, discoveredModel{
			ModelID:          c.ID,
			DisplayName:      name,
			ContextWindow:    ctxWindow,
			MaxOutputTokens:  maxOut,
			EffortLevels:     effortCSV(c.EffortLevels),
			SupportsThinking: c.SupportsThinking,
			ThinkingDialect:  dialect.Auto,
			DialectSource:    source,
		})
		// 推断出的方言直接写进 ThinkingDialect 会让「发现」看起来像
		// 「已有配置」；这里只回 DialectSource，真正的建议值放在
		// 下一次响应里由 Resolve 给出。为了让前端能预填，仍把建议值
		// 带上 —— 但来源标记为 detected，前端据此显示「已自动识别」。
		result[len(result)-1].ThinkingDialect = effective
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "models": result})
}

// modelImportItem 是批量导入的单条模型。
// @ts-type ModelImportItem
type modelImportItem struct {
	ModelID         string `json:"model_id"`
	DisplayName     string `json:"display_name"`
	ContextWindow   int    `json:"context_window"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	// EffortLevels / SupportsThinking 来自发现结果（2026-10-14）。
	// 两者都是「**有值才写**」语义，理由见 importThinking 的注释。
	EffortLevels     string `json:"effort_levels"`
	SupportsThinking *bool  `json:"supports_thinking"`
	// ThinkingDialect 是手工指定的方言。空串/缺席 = 自动（按模型名推断）。
	// 探测导入时前端不传，让后端推断；手工添加时管理员可以直接选一家。
	ThinkingDialect string `json:"thinking_dialect"`
	// CanDisableThinking 是实测纠正值；nil = 按厂商文档表。
	CanDisableThinking *bool `json:"can_disable_thinking,omitempty"`
}

// ImportModels 批量 upsert 模型（按 provider_id+model_id 幂等），一次写入避免逐条 reload。
func (h *ModelHandler) ImportModels(w http.ResponseWriter, r *http.Request, providerID string) {
	if !requireProvider(w, r, h.store, providerID) {
		return
	}

	var body struct {
		Models []modelImportItem `json:"models"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	def, err := h.store.GetModelDefaults(r.Context())
	if err != nil {
		writeServerError(w, "get model defaults", err)
		return
	}

	models := make([]*store.UpstreamModel, 0, len(body.Models))
	for _, it := range body.Models {
		if strings.TrimSpace(it.ModelID) == "" {
			continue
		}
		ctxWindow := it.ContextWindow
		if ctxWindow <= 0 {
			ctxWindow = def.ContextWindow
		}
		maxOut := it.MaxOutputTokens
		if maxOut <= 0 {
			maxOut = def.MaxOutputTokens
		}
		models = append(models, &store.UpstreamModel{
			ID:              generateID(),
			ProviderID:      providerID,
			ModelID:         strings.TrimSpace(it.ModelID),
			DisplayName:     it.DisplayName,
			ContextWindow:   ctxWindow,
			MaxOutputTokens: maxOut,
		})
		importThinking(models[len(models)-1], it)
	}

	if err := h.store.ImportUpstreamModels(r.Context(), models); err != nil {
		writeServerError(w, "import upstream models", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "imported": len(models)})
}

// importThinking 把发现结果里的思考信息落进待导入的模型（2026-10-14）。
//
// # 三条规则，每条都对应一种「看起来能省事、实际会出事」的写法
//
//  1. **挡位解析失败要报错，不能静默跳过**。CSV 里一个都不认识时
//     ParseLevels 返回空 known + 非空 unknown。unknown 非空而 known 为空，
//     说明上游报的东西网关全不认 —— 原样存进 UnknownLevels，与手工填
//     「厂商私有值」时的处置一致（存下来、看得见、不参与夹取）。
//     真正解析不出来的（一个 known 都没有且没有 unknown，即空串）才跳过。
//
//  2. **SupportsThinking 只在上游明确表态时写**，nil 一律不写。
//     把「上游没报」当成 false 会剥掉全部模型的思考，且没有任何提示。
//
//  3. **不覆盖已有配置**：见下面 upsert 那条注释。
func importThinking(m *store.UpstreamModel, it modelImportItem) {
	if csv := strings.TrimSpace(it.EffortLevels); csv != "" {
		known, unknown := effort.ParseLevels(csv)
		if len(known) > 0 || len(unknown) > 0 {
			m.EffortLevels = known
			m.UnknownLevels = unknown
		}
	}
	if it.SupportsThinking != nil {
		v := *it.SupportsThinking
		m.SupportsThinking = &v
	}
	// 方言只写显式给出的值：空串在这个接口里意味着「让后端推断」，
	// 而库里的 NULL 恰好就是「自动」，两者一致，不需要额外区分。
	//
	// 非法值不在这里报错（导入是批量接口，一条脏数据不该拖垮整批）——
	// 但也不能静默丢掉：记一条日志，管理员能从服务日志追到是哪一条。
	if csv := strings.TrimSpace(it.ThinkingDialect); csv != "" {
		if d, ok := dialect.Parse(csv); ok {
			m.ThinkingDialect = d
		} else {
			slog.Warn("import: unknown thinking_dialect, falling back to auto",
				"model", m.ModelID, "value", csv)
		}
	}
	// 实测纠正值：只有显式带上才写，nil = 按厂商文档表。
	if it.CanDisableThinking != nil {
		v := *it.CanDisableThinking
		m.CanDisableThinking = &v
	}
}

func toModelResponse(m store.UpstreamModel) modelResponse {
	// 挡位切片必须是**非 nil** 的：JSON 里 null 与 [] 对前端是两种状态，
	// 而这里对外承诺的就是「空数组 = 未配置」，nil 会序列化成 null。
	levels := m.EffortLevels
	if levels == nil {
		levels = []effort.Level{}
	}
	effective, source := dialect.Resolve(m.ThinkingDialect, m.ModelID)
	return modelResponse{
		ID:                     m.ID,
		ProviderID:             m.ProviderID,
		ModelID:                m.ModelID,
		DisplayName:            m.DisplayName,
		ContextWindow:          m.ContextWindow,
		MaxOutputTokens:        m.MaxOutputTokens,
		EffortLevels:           levels,
		UnknownLevels:          m.UnknownLevels,
		SupportsThinking:       m.SupportsThinking,
		CanDisableThinking:     m.CanDisableThinking,
		EffectiveCanDisable:    dialect.CanDisable(effective, m.ModelID, m.CanDisableThinking),
		CanDisableSource:       canDisableSource(m.CanDisableThinking),
		ThinkingDialect:        m.ThinkingDialect,
		EffectiveDialect:       effective,
		DialectSource:          source,
		Protocol:               m.Protocol,
		Endpoint:               m.Endpoint,
		ConnectionProtocol:     m.ConnectionProtocol,
		CredentialID:           m.CredentialID,
		NativeResponsesCompact: m.NativeResponsesCompact,
		NativeProtocol:         m.NativeProtocol,
	}
}
