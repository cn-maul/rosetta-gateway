package admin

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/cn-maul/rosetta-gateway/internal/identity"
	"github.com/cn-maul/rosetta-gateway/internal/routing"
	"github.com/cn-maul/rosetta-gateway/internal/snapshot"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// ---- 分组与模型白名单（多用户改造 P1）----
//
// # 权限模型
//
// 分组本身**只影响模型可见性**，不影响配额与限速（那两项在 P2）。
// 这条边界是刻意的：把「看得见什么」与「能用多少」混在一个配置项里，
// 会让「我只是想给这组人换个模型清单」顺手改掉额度。
//
// 全部端点都是 admin-only（由 internal/access 的精确路由白名单挡住普通用户）。

// groupResponse 是分组对外的表示。
// @ts-type Group
type groupResponse struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Models 是该组的公开模型名白名单。**空数组 = 该组不限制可见范围**，
	// 不是「什么都看不到」—— 前端必须把这点显式提示给管理员，
	// 否则很容易出现「建了组、忘了配模型、以为收紧了权限」。
	Models      []string `json:"models"`
	MemberCount int      `json:"member_count"`
	KeyCount    int      `json:"key_count"`
	CreatedAt   int64    `json:"created_at"`
}

func (h *GroupHandler) toGroupResponse(id, name, desc string, createdAt int64, models []string, members, keys int) groupResponse {
	if models == nil {
		models = []string{}
	}
	return groupResponse{
		ID: id, Name: name, Description: desc,
		Models: models, MemberCount: members, KeyCount: keys, CreatedAt: createdAt,
	}
}

// GroupHandler 提供分组的增删改查与白名单维护。
//
// # 谁负责把改动刷到数据面
//
// 模型可见性随快照下发（snapshot.UserSnapshot.AllowedModels），
// 而**所有 /admin/api 下的成功写操作都会经 server.AutoReload 重建快照**
// —— 所以本文件刻意**不**再显式调 reload：那会变成一次请求重建两遍。
//
// 这条依赖不是「碰巧如此」：`access_keys.enabled` / `rpm_limit` 等列早就
// 靠同一条路径生效。但它确实是一条**隐式**依赖，所以由端到端脚本以真实
// HTTP 覆盖「改白名单 → 立刻生效」（`internal/server/autoreload_test.go` 与
// `internal/snapshot/rebuild_test.go` 守着这条路径），避免将来有人把分组
// 路由挪出 adminAuto 而无人发现。
type GroupHandler struct {
	store *store.Store
}

// NewGroupHandler 构造分组管理 handler。
func NewGroupHandler(st *store.Store) *GroupHandler {
	return &GroupHandler{store: st}
}

// List 返回全部分组（含白名单与成员数）。
func (h *GroupHandler) List(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	ctx := r.Context()
	groups, err := h.store.ListGroups(ctx)
	if err != nil {
		writeServerError(w, "list groups", err)
		return
	}
	models, err := h.store.ListGroupModels(ctx)
	if err != nil {
		writeServerError(w, "list group models", err)
		return
	}
	bindings, err := h.store.ListGroupBindingCounts(ctx)
	if err != nil {
		writeServerError(w, "list group binding counts", err)
		return
	}

	out := make([]groupResponse, 0, len(groups))
	for i := range groups {
		g := &groups[i]
		count := bindings[g.ID]
		out = append(out, h.toGroupResponse(g.ID, g.Name, g.Description, g.CreatedAt,
			models[g.ID], count.Users, count.Keys))
	}
	writeJSON(w, http.StatusOK, out)
}

type groupRequest struct {
	// Name / Description 用指针表示「本次请求是否提供」（2026-10-21 修 A7-07）。
	//
	// 此前两者都是普通 string，于是 Update 里 name 走「非空才改」、
	// description 却无条件赋值：`PATCH {"name":"研发二组"}` 会把原描述写成
	// 空串。这与 helpers.go 里写明的 PATCH 三态契约（nil = 未提供、
	// 非 nil = 显式赋值、空串是合法值）直接冲突，也让本端点成了
	// 唯一一个「改名必须重贴描述」的 PATCH。
	//
	// Create 仍可用 derefStr 取零值：那里缺省即空描述，语义正确。
	Name        *string `json:"name"`
	Description *string `json:"description"`
}

// Create 新建分组。新组的白名单为空 = 不限制 —— 这是既有语义，
// 但**新建即不限制**对管理员是个陷阱（以为建组就收紧了权限）。
// 前端必须在创建成功后提示去配置模型白名单。
func (h *GroupHandler) Create(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	var req groupRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	// Create 用 derefStr：新建时缺省即空值，这正是想要的效果
	// （没传 name 就是必填校验失败，没传 description 就是空描述）。
	name := strings.TrimSpace(derefStr(req.Name))
	if name == "" {
		writeError(w, http.StatusBadRequest, "组名必填")
		return
	}
	if len(name) > 64 {
		writeError(w, http.StatusBadRequest, "组名不能超过 64 个字符")
		return
	}

	g := &store.Group{
		ID:          generateID(),
		Name:        name,
		Description: strings.TrimSpace(derefStr(req.Description)),
	}
	if err := h.store.CreateGroup(r.Context(), g); err != nil {
		if store.IsUniqueViolation(err) {
			writeError(w, http.StatusConflict, "组名已存在")
			return
		}
		writeServerError(w, "create group", err)
		return
	}
	writeJSON(w, http.StatusCreated, h.toGroupResponse(g.ID, g.Name, g.Description, g.CreatedAt, nil, 0, 0))
}

// Update 改名/改描述。白名单走 ReplaceModels，不在这里改。
func (h *GroupHandler) Update(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	ctx := r.Context()
	g, err := h.store.GetGroup(ctx, id)
	if err != nil {
		writeServerError(w, "get group", err)
		return
	}
	if g == nil {
		writeError(w, http.StatusNotFound, "分组不存在")
		return
	}
	var req groupRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "组名必填")
			return
		}
		if len(name) > 64 {
			writeError(w, http.StatusBadRequest, "组名不能超过 64 个字符")
			return
		}
		g.Name = name
	}
	// description 只在显式提供时改动；缺失即保持原值（nil = 未提供）。
	// 显式传空串是清空描述，那是合法操作，与「没传」不是一回事。
	if req.Description != nil {
		g.Description = strings.TrimSpace(*req.Description)
	}

	if err := h.store.UpdateGroup(ctx, g); err != nil {
		if store.IsUniqueViolation(err) {
			writeError(w, http.StatusConflict, "组名已存在")
			return
		}
		writeNotFoundOrError(w, "update group", "分组不存在", err)
		return
	}
	models, _ := h.store.ListGroupModelsByGroup(ctx, id)
	writeJSON(w, http.StatusOK, h.toGroupResponse(g.ID, g.Name, g.Description, g.CreatedAt, models, 0, 0))
}

// Delete 删除分组。组内还有成员时拒绝（见 store.ErrGroupNotEmpty）——
// 靠外键 SET NULL 放行等于悄悄把那一组人的权限从「受限」放大到「不受限」。
func (h *GroupHandler) Delete(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	if err := h.store.DeleteGroup(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrGroupNotEmpty) {
			msg := "该分组下还有账号或访问密钥，请先将账号移到别的组，并解除访问密钥的分组覆盖（否则模型权限会被放大）"
			if count, cerr := h.store.CountGroupBindings(r.Context(), id); cerr == nil {
				switch {
				case count.Users > 0 && count.Keys > 0:
					msg = fmt.Sprintf("该分组下还有 %d 个账号和 %d 把访问密钥，请先迁移账号并解除访问密钥的分组覆盖（否则模型权限会被放大）", count.Users, count.Keys)
				case count.Users > 0:
					msg = fmt.Sprintf("该分组下还有 %d 个账号，请先把他们移到别的组或移出分组（否则模型权限会被放大）", count.Users)
				case count.Keys > 0:
					msg = fmt.Sprintf("该分组下还有 %d 把访问密钥，请先解除这些密钥的分组覆盖（否则模型权限会被放大）", count.Keys)
				}
			}
			writeError(w, http.StatusConflict, msg)
			return
		}
		writeNotFoundOrError(w, "delete group", "分组不存在", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

type groupModelsRequest struct {
	Models []string `json:"models"`
}

// SetModels 整体替换某组的模型白名单。
//
// 传空数组 = 清空白名单 = 该组不限制可见范围（不是拒绝全部）。
// 这个语义必须在响应里讲明，否则「清空」看起来像「禁用全部」。
func (h *GroupHandler) SetModels(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	var req groupModelsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if !validateModelAllowlist(w, req.Models) {
		return
	}
	if err := h.store.ReplaceGroupModels(r.Context(), id, req.Models); err != nil {
		writeNotFoundOrError(w, "replace group models", "分组不存在", err)
		return
	}
	// 快照重建由 server.AutoReload 在本请求返回后完成（见 GroupHandler 注释）。
	models, _ := h.store.ListGroupModelsByGroup(r.Context(), id)
	if models == nil {
		models = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models": models,
		"note":   "白名单为空表示该组不限制模型可见范围",
	})
}

// ModelNames 返回「当前调用者可以选用的公开模型名清单」，供前端的白名单选择器用。
//
// # 为什么单独开一个端点，而不是让前端复用 /admin/api/routes
//
// /admin/api/routes 是 admin-only（它会暴露全部路由拓扑）。而 key 级模型白名单
// 的设计意图是**用户可以自己收紧**—— 如果普通用户读不到模型清单，这个功能
// 对他们就等于不存在，只能让管理员代配。
//
// # 返回值按身份收窄
//
//   - 管理员 / 运维凭据：全部路由名（前端校验也接受这些名字，包括暂时停用的
//     路由——允许为新模型预先配好名单）。
//   - 普通用户：与**其所属组**的白名单求交。这正是「他用任何一把 key 最多能用到
//     什么」；key 那一层要等具体选中某把 key 才能收窄，而 key 的收窄只能更紧，
//     所以这里给全集不会让他越权。
//
// restricted 字段告诉前端「这份清单是全集还是已经被组收窄过」，
// 避免界面把过滤后的清单当成全集展示。
func (h *GroupHandler) ModelNames(w http.ResponseWriter, r *http.Request) {
	me := identity.UserFromContext(r.Context())
	if me == nil {
		writeError(w, http.StatusUnauthorized, "需要登录")
		return
	}

	all := make([]string, 0, 32)
	seen := make(map[string]struct{}, 32)
	// meta 与 all **逐位对应**：meta[i] 描述 all[i]。
	//
	// 它只带供应商显示名，供模型卡片的副标题使用；走 Candidates[0] 解析路径。
	meta := make([]modelMeta, 0, 32)
	routes := snapshot.Get().Routes
	for _, route := range routes.ListRoutes() {
		if _, dup := seen[route.PublicName]; dup {
			continue
		}
		seen[route.PublicName] = struct{}{}
		all = append(all, route.PublicName)
		meta = append(meta, metaForModel(routes, route.PublicName))
	}
	sort.Strings(all)
	// meta 必须**跟着一起排**：它是按 all 的下标对齐的平行数组，
	// 不排会让 meta 留在构造顺序上 —— 而构造顺序是 ListRoutes 的
	// map 遍历顺序（随机），供应商名会张冠李戴。
	sort.Slice(meta, func(i, j int) bool { return meta[i].Name < meta[j].Name })

	// 管理员不受分组白名单约束。
	//
	// 空 ID **不**当admin（fail-closed）：统一认证后所有会话都对应 users 行，
	// 该状态不可达；原实现把它当admin 是静默提权，方向全错。
	// 代价：若真出现空 ID，用户会看到「模型列表受限」而非全量——这是
	// 可见且可修的失败方向，远好于「拿不到身份 = 拿到最高权限」。
	if me.ID == "" {
		writeError(w, http.StatusUnauthorized, "需要登录")
		return
	}
	if me.IsAdmin() {
		writeJSON(w, http.StatusOK, map[string]any{"models": all, "restricted": false, "meta": meta})
		return
	}

	// fail-closed（2026-10-31 修，后端接口审计）：快照里查不到这个用户时
	// **不能**当成「不受限」。与上面「空 ID 不当 admin」同一条教义 ——
	// 拿不到身份信息就等于拿不到权限。零值 ModelAllow 是「不受限为假 +
	// 白名单为空」，会自然走到下面的空交集分支（restricted=true + 空列表）。
	var allow snapshot.ModelAllow
	if u := snapshot.Get().UsersByID[me.ID]; u != nil {
		allow = u.AllowedModels
	}
	if allow.Unrestricted {
		writeJSON(w, http.StatusOK, map[string]any{"models": all, "restricted": false, "meta": meta})
		return
	}
	// 组白名单生效：只给他组内那部分。交集为空时返回空数组而不是全集 ——
	// 「全都看不到」和「什么都能看到」是两回事，返回全集会静默放宽。
	filtered := make([]string, 0, len(allow.Models))
	filteredMeta := make([]modelMeta, 0, len(allow.Models))
	for i, m := range all {
		if allow.Allows(m) {
			filtered = append(filtered, m)
			// meta 与 all 已按同一顺序排好，逐位取即可（见上面的构造）。
			filteredMeta = append(filteredMeta, meta[i])
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models": filtered, "restricted": true, "meta": filteredMeta,
	})
}

// modelMeta 把公开模型名连到上游模型行，供可用模型卡片显示供应商副标题。
//
// 只含上游模型行 id 与供应商显示名 —— 刻意**不给** endpoint、凭据、协议、
// 上游模型名本身之外的东西：这份端点普通用户也能读（见 server 里的
// userAccessibleRoutes），多给一个字段就多一个可被枚举的信息。
//
// 供应商名取快照里的 slug 而非「人类填的 name」：见 metaForModel 的说明。
// @ts-type ModelMeta
type modelMeta struct {
	// Name 是所属的公开模型名 —— 排序与对齐用的键，靠它与 models 逐位对齐。
	Name string `json:"name"`
	// ProviderName 是所属上游的显示名，仅用于给卡片加一个可读的副标题。
	ProviderName string `json:"provider_name"`
}

// metaForModel 取公开名对应的供应商名。
//
// 走 routing.RouteIndex.Resolve 的 Candidates[0]，与数据面解析公开名同源。
func metaForModel(routes *routing.RouteIndex, name string) modelMeta {
	out := modelMeta{Name: name}
	res, err := routes.Resolve(name)
	if err != nil || len(res.Candidates) == 0 || res.Candidates[0].UpstreamModel == nil {
		return out
	}
	c := res.Candidates[0]
	// slug 在创建上游时由后端生成且**唯一**，比人类填的 name 更适合当
	// 稳定标识；但用户看到的往往是 name，所以这里优先 name、再 slug、
	// 两者都空时才回退短 id（见 frontend 的同类实现）。
	if c.Provider != nil {
		out.ProviderName = c.Provider.Slug
		if out.ProviderName == "" {
			out.ProviderName = c.Provider.ID
		}
	}
	return out
}

// unknownModels 返回白名单里「当前不存在」的公开模型名。
//
// # 为什么要校验
//
// 白名单是精确匹配。拼错一个字符的结果是「这个模型谁都看不到」，
// 而界面上看不出任何异常 —— 管理员会以为配对了。更糟的是全组都拼错时，
// 该组**所有模型都不可见**，现象是「组内用户全部 403」，排查要从
// 权限链一路查到拼写。在写入点挡住，把静默故障变成一条 400 错误信息。
//
// 校验用的是当前快照里的公开模型名，与数据面判定同源 —— 用别的来源
// （比如查库）会出现「校验通过但转发时判不通过」的不一致。
func unknownModels(models []string) (unknown []string, blanks bool) {
	if len(models) == 0 {
		return nil, false
	}
	snap := snapshot.Get()
	known := make(map[string]struct{}, 32)
	for _, route := range snap.Routes.ListRoutes() {
		known[route.PublicName] = struct{}{}
	}
	// **直连形式**（`provider/model`）也是合法的模型名，必须一起认。
	//
	// 数据面的 Resolve 先查具名路由，查不到再按 provider/model 直连兜底，
	// 所以组白名单只放行具名路由的话，会出现「数据面认得、白名单不认」的不一致：
	// 用户照着 `/v1/models?include=upstream` 给出的 id 填白名单（界面就是列这些），
	// 写入端却恒回 400 —— 而界面上没有任何提示说这些 id 不能用。
	//
	// 这个方向的失败尤其坏：它会逼运维「干脆不设白名单」（fail-closed 的一侧
	// 被改成 fail-open），等于把一次校验 bug 变成权限漏洞。
	for _, m := range snap.Routes.ListUpstreamModels() {
		known[m.ProviderSlug+"/"+m.ModelID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(models))
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" {
			// 空白条目**不能**静默跳过。
			//
			// 修复前这里 continue，于是 {"allowed_models":["  "]} 校验通过，
			// 落库时被 store.NormalizeModelNames 归一成空 → 写 NULL → 读回 nil
			// → keyModelAllow(nil) = AllowAll()：一把**不限制**的 key。
			// 本意「收紧到某个模型」的结果是「完全不限制」，且界面无任何提示。
			// 全空白（["  "] / [""]）等价于清空白名单，那要用 [] 显式表达。
			blanks = true
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		if _, ok := known[m]; !ok {
			unknown = append(unknown, m)
		}
	}
	return unknown, blanks
}

// validateModelAllowlist 统一校验 key/组两处共用的模型白名单入参。
func validateModelAllowlist(w http.ResponseWriter, models []string) bool {
	unknown, blanks := unknownModels(models)
	if len(unknown) > 0 {
		writeError(w, http.StatusBadRequest,
			"以下模型名不存在，请从当前模型列表中选择："+strings.Join(unknown, ", "))
		return false
	}
	if blanks {
		writeError(w, http.StatusBadRequest,
			"模型白名单里不能有空白条目（会被当成「不限制」）；清空请传空数组 []")
		return false
	}
	return true
}
