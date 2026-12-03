package admin

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/cn-maul/rosetta-gateway/internal/identity"
	"github.com/cn-maul/rosetta-gateway/internal/store"
	"github.com/cn-maul/rosetta-gateway/internal/userauth"
)

// ---- 用户管理（多用户改造 P0.5）----
//
// # 权限模型
//
// 角色只有两级（见 store.RoleAdmin/RoleUser），刻意不引Casbin ——
// new-api 自己已从 Casbin 收敛回静态矩阵（见 MULTIUSER.md §2.3）。
// 规则只有三条，全部写死在这个文件里，不做成可配置的策略表：
//
//	admin  → 用户管理全部端点 + 所有配置（上游/路由/设置）
//	user   → 只能读自己的 key 与用量；改自己的密码
//
// 「key 与用量按归属过滤」不是靠每个 handler 手写 if，
// 而是靠 DAO 方法强制带 user_id 参数（MULTIUSER.md §4.5）——
// 漏加一个的后果是数据泄露，编译期拦住比 review 可靠。

// userResponse 是用户对外的表示。
//
// 刻意**不含** password_hash：它进响应就等于把哈希交给浏览器，
// 哪怕是 PBKDF2 也是不该发生的信息泄漏。
// @ts-type User
type userResponse struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	Status      string `json:"status"`
	// GroupID 是所属分组（P1）。空串 = 不属于任何组 = **不受模型白名单约束**。
	// 前端必须把「未分组」与「分到组」的差别显示出来，否则会有人以为
	// 「没分组」是一种限制。
	GroupID     string `json:"group_id"`
	QuotaTokens int64  `json:"quota_tokens"`
	UsedTokens  int64  `json:"used_tokens"`
	AuthVersion int64  `json:"auth_version"`
	Remark      string `json:"remark,omitempty"`
	// HasPassword 为false 时前端应显示「未设置密码」并引导去设置。
	HasPassword bool  `json:"has_password"`
	KeyCount    int   `json:"key_count"`
	CreatedAt   int64 `json:"created_at"`
	LastLoginAt int64 `json:"last_login_at"`
	// IsSelf 标记这是不是当前登录者自己（前端据此禁用自删按钮）。
	IsSelf bool `json:"is_self"`
}

func toUserResponse(u *store.User, selfID string, keyCount int) userResponse {
	return userResponse{
		ID:          u.ID,
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Role:        u.Role,
		Status:      u.Status,
		GroupID:     u.GroupID,
		QuotaTokens: u.QuotaTokens,
		// 已用量是**派生值**（user_usage_totals / 实时 SUM），不是 users
		// 表上的列。列表路径会在本函数返回后用批量查询结果覆盖它；
		// 其余路径（新建、改资料）不带用量，留 0。
		UsedTokens:  0,
		AuthVersion: u.AuthVersion,
		Remark:      u.Remark,
		HasPassword: u.PasswordHash != "",
		KeyCount:    keyCount,
		CreatedAt:   u.CreatedAt,
		LastLoginAt: u.LastLoginAt,
		IsSelf:      u.ID == selfID,
	}
}

// requireAdmin 返回当前用户，非管理员时已写出 403。
//
// # 空 ID 一律 403（2026-10-12 加固，原为 fail-open）
//
// 原实现在这里放行 `u.ID == ""`（注释称「引导态的合成 user：有 admin 权限
// 但没有真实身份」）。这是**全仓唯一的「空 ID = admin」判定**，与其余各处
// 的 fail-closed 口径相反：key_handler.go:525、usage_handler.go:178、
// group_handler.go:311 都显式拒绝空 ID，ChangePassword（本文件）也显式拒绝。
//
// 放行的后果是整条管理面失守：本文件的 ListUsers/CreateUser/UpdateUser/
// DeleteUser、以及上游凭据的增删改都会被空 ID 越权。
//
// 当前生产不可达：userKey 唯一的注入点是 UserAuthMiddleware
// （internal/server/user_auth.go:302），其身份来自 store.GetUser 的 SQL 查询
// —— 空 id 必然查不到行返回 nil，在那里就被 `u == nil` 拦成 401 了。
// 也就是说这个分支只有测试构造才能触发。
//
// 但「不可达」不等于「该留着」：它是一条纯靠调用方自律维持的闸门，
// 任何后续改动（新增注入点、测试替身复用、缓存层提前返回）都可能让它
// 变成真实的越权路径，而且方向恰好是最危险的那一种 —— 静默放行。
// 统一为 403 后，闸门由本函数自己保证，与全仓口径一致。
func requireAdmin(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	u := identity.UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "需要登录")
		return nil, false
	}
	if !u.IsAdmin() || u.ID == "" {
		// 合并成一条判定而不是先判空再判角色：两者的处置动作相同（403），
		// 分开写只会让「空 ID」看起来像一种特殊的合法状态。
		// 宁可拒掉一个没有真实身份的 admin，也不要留一条能静默放行的口子。
		writeError(w, http.StatusForbidden, "需要管理员权限")
		return nil, false
	}
	return u, true
}

func (h *UserHandler) ListUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	ctx := r.Context()
	users, err := h.store.ListUsers(ctx)
	if err != nil {
		writeServerError(w, "list users", err)
		return
	}
	self := ""
	if u := identity.UserFromContext(ctx); u != nil {
		self = u.ID
	}
	out := make([]userResponse, 0, len(users))
	// 已用量与密钥把数走**两条批量查询**，不再对每个用户各查两次。
	//
	// 循环里的 SumUserUsedTokens + ListAccessKeysByUser 是 1+2N 条查询，而
	// 后者为了取一个计数把每把密钥的完整行（含 key_hash / key_enc）读进
	// 内存 —— 既慢又读了不该读的列。用户数一多，打开本页就是几百条查询。
	usedByUser, keysByUser, cerr := h.store.UserUsageCounts(ctx)
	if cerr != nil {
		// 保持与旧实现相同的降级口径：派生量取不到时**只退这一块**，
		// 列表本身照常返回（已用量回落到导入快照，密钥数回落 0）。
		usedByUser, keysByUser = nil, nil
	}
	for i := range users {
		// 已用量取累加列的批量结果（与配额预检同一个数据源）。取不到时
		// 保持 toUserResponse 的 0 —— 绝不能回落到另一份「快照」口径，
		// 那会让界面数字与后端判超额的依据分叉。
		used := usedByUser[users[i].ID]
		resp := toUserResponse(&users[i], self, keysByUser[users[i].ID])
		resp.UsedTokens = used
		out = append(out, resp)
	}
	writeJSON(w, http.StatusOK, out)
}

type createUserRequest struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	GroupID     string `json:"group_id"`
	QuotaTokens int64  `json:"quota_tokens"`
	Remark      string `json:"remark"`
}

// resolveGroupID 校验目标分组存在，返回规范化后的 id。
//
// 空串是合法值（= 不属于任何组，模型不受限）。非空时必须真实存在：
// 写进一个不存在的 id，快照重建时 groupModelAllow 会回落成「不限制」，
// 于是「以为把人放进了一个受限组，实际放得更开」—— 静默放宽，正是
// 要消除的那类失败。
func (h *UserHandler) resolveGroupID(ctx context.Context, raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", nil
	}
	g, err := h.store.GetGroup(ctx, id)
	if err != nil {
		return "", err
	}
	if g == nil {
		return "", errGroupNotFound
	}
	return id, nil
}

// errGroupNotFound 由 handler 映射成 400（而不是 404）：
// 出问题的是**请求体里的字段**，不是被请求的那个资源。
var errGroupNotFound = errors.New("指定的分组不存在")

// validUsername 校验登录名。
//
// 只允许字母数字与 _ - .，长度 3~32。**刻意不允许中文与空格**：
// 用户名会出现在 URL 路径、日志、以及工单里，含空白或控制字符的
// 登录名能造成一连串难查的问题（复制粘贴带尾空格就登不上）。
func validUsername(s string) bool {
	if len(s) < 3 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

func (h *UserHandler) CreateUser(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	var req createUserRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	username := store.CanonicalUsername(req.Username)
	if !validUsername(username) {
		writeError(w, http.StatusBadRequest,
			"用户名需为 3-32 位的字母、数字、下划线、连字符或点")
		return
	}
	role := req.Role
	if role == "" {
		role = store.RoleUser
	}
	if role != store.RoleAdmin && role != store.RoleUser {
		writeError(w, http.StatusBadRequest, "role 必须是 admin 或 user")
		return
	}
	if req.QuotaTokens < 0 {
		writeError(w, http.StatusBadRequest, "quota_tokens 不能为负")
		return
	}

	// 所有新账号都必须带初始密码。空密码账号无法登录，过去依赖一次性
	// 设密链接补设；该链接已删除，留空只会建出一个永远进不去的账号。
	// admin 尤其不能留空：空密码 admin 会让免鉴权的引导判定重新命中。
	if req.Password == "" {
		writeError(w, http.StatusBadRequest, "创建用户必须设置初始密码")
		return
	}
	hash, err := userauth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	u := &store.User{
		ID:           generateID(),
		Username:     username,
		DisplayName:  strings.TrimSpace(req.DisplayName),
		PasswordHash: hash,
		Role:         role,
		Status:       store.UserStatusActive,
		QuotaTokens:  req.QuotaTokens,
		Remark:       strings.TrimSpace(req.Remark),
	}
	groupID, gerr := h.resolveGroupID(r.Context(), req.GroupID)
	if gerr != nil {
		if errors.Is(gerr, errGroupNotFound) {
			writeError(w, http.StatusBadRequest, gerr.Error())
			return
		}
		writeServerError(w, "resolve group", gerr)
		return
	}
	u.GroupID = groupID

	if err := h.store.CreateUser(r.Context(), u); err != nil {
		if store.IsUniqueViolation(err) {
			writeError(w, http.StatusConflict, "用户名已存在")
			return
		}
		writeServerError(w, "create user", err)
		return
	}
	// 新建用户若带分组，其模型可见性已被收窄，需要重建快照才对数据面生效。
	// 重建统一由外层 server.AutoReload 负责，handler 不再自己调：此前这里的
	// 同步重建一旦失败就回 500，而 AutoReload 对 >=400 的响应直接返回 ——
	// 既不审计也不 MarkDirty，后台兜底完全不触发，库里的写却已提交，数据面
	// 继续按旧快照放行（这正是本缺陷的形态）。重建的唯一所有者是 AutoReload。
	writeJSON(w, http.StatusCreated, toUserResponse(u, "", 0))
}

type updateUserRequest struct {
	DisplayName *string `json:"display_name"`
	Role        *string `json:"role"`
	Status      *string `json:"status"`
	// GroupID 传空串 = 移出分组（模型可见性变回不限制）；
	// 不传（nil）= 保持原组。两种意图必须能区分，所以用指针。
	GroupID     *string `json:"group_id"`
	QuotaTokens *int64  `json:"quota_tokens"`
	Remark      *string `json:"remark"`
}

// UpdateUser 修改用户。PATCH 语义：nil = 保持原值。
func (h *UserHandler) UpdateUser(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	ctx := r.Context()
	u, err := h.store.GetUser(ctx, id)
	if err != nil {
		writeServerError(w, "get user", err)
		return
	}
	if u == nil {
		writeError(w, http.StatusNotFound, "用户不存在")
		return
	}

	var req updateUserRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	// self 标记用于阻止「管理员把自己降级/禁用」这类把自己锁死的操作。
	// 唯一的自锁出口是另一个管理员 —— 局域网小团队里这够用。
	self := identity.UserFromContext(ctx)
	isSelf := self != nil && self.ID == id

	bumpVersion := false
	// 改分组与改角色/状态的语义边界：分组变化**不需要** bumpVersion ——
	// 用户的身份没变，把会话踢下线是过度反应；它需要的是重建快照
	// （模型可见性随之改变），生效由外层 server.AutoReload 统一承担。
	// 这个边界此前由独立的 groupChanged 标志表达，重建收口到 AutoReload
	// 后 handler 不再需要该标志，但「不混用两种失效语义」的原则不变。
	if req.DisplayName != nil {
		u.DisplayName = strings.TrimSpace(*req.DisplayName)
	}
	if req.GroupID != nil {
		groupID, gerr := h.resolveGroupID(ctx, *req.GroupID)
		if gerr != nil {
			if errors.Is(gerr, errGroupNotFound) {
				writeError(w, http.StatusBadRequest, gerr.Error())
				return
			}
			writeServerError(w, "resolve group", gerr)
			return
		}
		if groupID != u.GroupID {
			// 只改分组：不 bumpVersion（既有会话仍有效），模型可见性的生效
			// 交给 AutoReload 的快照重建。
			u.GroupID = groupID
		}
	}
	if req.QuotaTokens != nil {
		if *req.QuotaTokens < 0 {
			writeError(w, http.StatusBadRequest, "quota_tokens 不能为负")
			return
		}
		u.QuotaTokens = *req.QuotaTokens
	}
	if req.Remark != nil {
		u.Remark = strings.TrimSpace(*req.Remark)
	}
	if req.Role != nil {
		role := *req.Role
		if role != store.RoleAdmin && role != store.RoleUser {
			writeError(w, http.StatusBadRequest, "role 必须是 admin 或 user")
			return
		}
		if isSelf && role != store.RoleAdmin {
			writeError(w, http.StatusBadRequest, "不能降低自己的权限（会把自己锁在门外）")
			return
		}
		// 升级成 admin 前必须已有密码：空密码账号不能当管理员 —— 它会让
		// 免鉴权引导端点（POST /admin/api/bootstrap）的判定重新命中，任何
		// 能连到端口的人都能借道给它设上自己的密码并拿到 admin 会话。
		// 存量空密码账号需由管理员先重置密码，再升级。
		if role == store.RoleAdmin && u.Role != store.RoleAdmin && u.PasswordHash == "" {
			writeError(w, http.StatusBadRequest,
				"该账号尚未设置密码，请先重置密码，再升级为管理员")
			return
		}
		if role != u.Role {
			u.Role = role
			bumpVersion = true // 角色变了，旧会话必须失效
		}
	}
	if req.Status != nil {
		st := *req.Status
		if st != store.UserStatusActive && st != store.UserStatusDisabled {
			writeError(w, http.StatusBadRequest, "status 必须是 active 或 disabled")
			return
		}
		if isSelf && st != store.UserStatusActive {
			writeError(w, http.StatusBadRequest, "不能禁用自己的账号")
			return
		}
		if st != u.Status {
			u.Status = st
			bumpVersion = true // 禁用必须让既有会话立刻失效
		}
	}

	// store.UpdateUser 刻意不写 auth_version（见 store.UpdateUser 注释）：
	// 这里的 u 是读库时的旧快照，若随 UPDATE 把快照里的旧版本号写回，
	// 读库与落库之间发生的改密（auth_version 已原子递增）会被覆盖回旧值，
	// 改密前被窃取的旧 JWT 重新通过校验。角色/状态变更需要的会话失效
	// 由 auth_version 递增承担 —— 它在 SQL 里相对递增，不依赖快照。
	//
	// 审计 A7-02：这两步此前是两次独立提交，第二步失败时字段已落库而响应是
	// 500 —— 账号已禁用/已降权，旧 JWT 却在自然过期前照常可用。改走
	// UpdateUserAndBumpAuthVersion 让「改字段」与「吊销会话」同事务，失败即
	// 整体回滚，不会再留下「状态改了、吊销没发生」的半套结果。
	if bumpVersion {
		if err := h.store.UpdateUserAndBumpAuthVersion(ctx, u); err != nil {
			writeNotFoundOrError(w, "update user", "用户不存在", err)
			return
		}
		u.AuthVersion++
	} else if err := h.store.UpdateUser(ctx, u); err != nil {
		writeNotFoundOrError(w, "update user", "用户不存在", err)
		return
	}
	// 角色/状态/分组变了都需要重建快照才能对数据面生效：
	//   - 角色/状态 → 被禁用用户的 key 在数据面还能用；
	//   - 分组     → 模型可见性（组白名单）在数据面还是旧的。
	// 重建统一由外层 server.AutoReload 负责：handler 内的同步重建一旦失败
	// 就回 500，AutoReload 对 >=400 的响应直接返回 —— 既不审计也不 MarkDirty，
	// 后台兜底完全不触发，而库里的写已提交（与 CreateUser 同一缺陷形态）。

	keys, _ := h.store.ListAccessKeysByUser(ctx, id)
	writeJSON(w, http.StatusOK, toUserResponse(u, selfIDOf(self), len(keys)))
}

func (h *UserHandler) DeleteUser(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	self := identity.UserFromContext(r.Context())
	if self != nil && self.ID == id {
		writeError(w, http.StatusBadRequest, "不能删除自己的账号")
		return
	}
	if err := h.store.DeleteUser(r.Context(), id); err != nil {
		writeNotFoundOrError(w, "delete user", "用户不存在", err)
		return
	}
	// 名下 key 被外键级联删除，快照里的 KeysByHash 仍有旧条目（虽然它们已被
	// 禁用逻辑挡下，但 map 会一直涨），重建后清掉。重建统一由外层
	// server.AutoReload 负责：handler 内的同步重建失败会回 500，恰好绕过
	// AutoReload 的审计与置脏兜底（与 CreateUser/UpdateUser 同一缺陷形态）。
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

type resetPasswordRequest struct {
	Password string `json:"password"`
}

// ResetPassword 由管理员为某用户设置新密码。
//
// 递增 auth_version 是隐式的（SetUserPassword 内做了）—— 改密码
// 与「让所有旧会话失效」必须是同一个原子动作。
func (h *UserHandler) ResetPassword(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	var req resetPasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Password == "" {
		writeError(w, http.StatusBadRequest, "password 必填")
		return
	}
	hash, err := userauth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.store.SetUserPassword(r.Context(), id, hash); err != nil {
		writeNotFoundOrError(w, "reset password", "用户不存在", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"message": "密码已重置，该用户的所有既有会话已失效",
	})
}

// ---- 自助改密 ----

type changePasswordRequest struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

// ChangePassword 允许登录用户改自己的密码。
//
// 必须验旧密码：否则一个拿到会话 cookie 的人（比如XSS 后的临时凭据）
// 可以把账号永久锁死 —— 受害者既不知道密码被改了，也没法改回来。
func (h *UserHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	u := identity.UserFromContext(r.Context())
	if u == nil || u.ID == "" {
		writeError(w, http.StatusUnauthorized, "需要登录")
		return
	}
	var req changePasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	// 旧密码校验必须限速，且按**用户 ID** 而非 IP 归键。
	//
	// 会话被临时窃取时（XSS 后的凭据），攻击者已能无限次调用本端点；
	// 没有限速时他可以对着旧密码做在线爆破，撞中即永久改掉密码、
	// 把受害者锁在门外。会话本身不携带失败计数，这是那条防护的缺口。
	//
	// 用与登录端点同族的 FailureThrottle（成功即释限），但独立实例 ——
	// 共用会让「改密输错几次」把该 IP 的正常登录一起锁掉。
	thr := h.throttleForPassword()
	if !thr.Allow(u.ID) {
		w.Header().Set("Retry-After", strconv.Itoa(int(thr.RetryAfter(u.ID).Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "原密码尝试过于频繁，请稍后再试")
		return
	}
	// 必须与 Allow 配对（2026-10-10 修复的 P1）：Allow 占用的并发额度
	// 只有 Fail 与 Release 会归还，而 Success **刻意不动** inflight
	// （它要保留条目给仍在跑的并发请求）。所以缺了这一行，每成功校验一次
	// 旧密码就永久漏掉一个额度。
	//
	// 最容易触发的方式甚至不需要改密成功：旧密码校验通过 → Success →
	// 新密码太弱 → HashPassword 报错 → 400 返回，额度已经漏了。四次之后
	// inflight 触顶，该账号**永久**无法改密，报的却是「原密码尝试过于频繁」
	// —— 没有一次失败尝试发生过，这句提示纯属误导。
	//
	// 而限速按用户 ID 归键，这口「漏」跨登出、重登、乃至改密本身递增的
	// auth_version 都不会自愈（sweepLocked 也不回收：它只在条目数超阈值时
	// 清理，且这里 until 为零值）。
	defer thr.Release(u.ID)

	if !userauth.VerifyPassword(u.PasswordHash, req.OldPassword) {
		thr.Fail(u.ID)
		writeError(w, http.StatusUnauthorized, "原密码不正确")
		return
	}
	thr.Success(u.ID)
	hash, err := userauth.HashPassword(req.NewPassword)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.store.SetUserPassword(r.Context(), u.ID, hash); err != nil {
		writeNotFoundOrError(w, "change password", "用户不存在", err)
		return
	}
	// 改密后自己这个会话也失效了（auth_version 已递增），
	// 前端应跳回登录页。
	identity.ClearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"message": "密码已更新，请重新登录",
	})
}

func selfIDOf(u *store.User) string {
	if u == nil {
		return ""
	}
	return u.ID
}
