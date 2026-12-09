package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/cn-maul/rosetta-gateway/internal/crypto"
	"github.com/cn-maul/rosetta-gateway/internal/identity"
	"github.com/cn-maul/rosetta-gateway/internal/snapshot"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

type KeyHandler struct {
	store     *store.Store
	masterKey []byte
}

// NewKeyHandler 接受可选主密钥：生产装配必须传入，才有「再次复制」能力；
// 大量既有单元测试只关心配额、归属等逻辑，不传时仍可运行，但创建出来的
// key 不会保存加密副本，Secret 端点也会明确拒绝。
func NewKeyHandler(st *store.Store, masterKey ...[]byte) *KeyHandler {
	h := &KeyHandler{store: st}
	if len(masterKey) > 0 {
		h.masterKey = masterKey[0]
	}
	return h
}

// keyRequest 是访问密钥的创建 / PATCH 输入。
// PATCH 语义：字段为指针，nil = 未提供（保持原值），非 nil = 显式赋新值。
// quota_tokens 是终身 token 配额（input+output 累计）：0 = 不限，>0 时请求前预检，
// 达到即 429 拒绝（used_tokens 由 usage 触发器实时累加，见 DESIGN §11）。
type keyRequest struct {
	Name        *string `json:"name"`
	Enabled     *bool   `json:"enabled"`
	QuotaTokens *int64  `json:"quota_tokens"`
	// UserID 指定这把 key 归谁。
	//
	// Create 上**一律忽略**：任何人（含管理员）建 key 都只归属自己。
	// 代建走 Update 的认领路径（只有管理员可用），不靠创建接口。
	//
	// Update 语义：nil = 保持原值，非空 = 改判给该用户（仅管理员）。
	UserID *string `json:"user_id"`
	// RPMLimit / TPMLimit：Key 维度每分钟限速（DESIGN §11.4），0 = 不限。
	RPMLimit *int `json:"rpm_limit"`
	TPMLimit *int `json:"tpm_limit"`
	// DailyRequestLimit / DailyTokenLimit：Key 维度每日上限，0 = 不限。
	// 与 rpm/tpm 互斥 —— 一把 key 同时只能启用一种限额（见 validateLimitMode）。
	DailyRequestLimit *int `json:"daily_request_limit"`
	DailyTokenLimit   *int `json:"daily_token_limit"`
	// AllowedModels 是 key 级模型白名单（多用户改造 P1）。
	//
	// PATCH 语义与其它字段一致（nil = 保持原值），但这里多一层含义：
	//   - nil     → 保持原白名单；
	//   - []      → **清除**白名单（回到「不限制」）；
	//   - 非空    → 设为该白名单。
	//
	// 「传空数组 = 不限制」而不是「拒绝全部」：管理界面「取消所有勾选后保存」
	// 的自然读法就是「不限了」。要表达「一把模型都不给用」应该直接禁用这把 key，
	// 让语义落在 enabled 上而不是一个反直觉的空白名单。
	AllowedModels *[]string `json:"allowed_models"`
	// ExpiresAt 是有效期截止（毫秒时间戳，P2）。0 = 永不过期。
	// 用指针是为了区分「不传（保持原值）」与「传 0（改成永不过期）」。
	ExpiresAt *int64 `json:"expires_at"`
	// AllowedIPs 是来源 IP 白名单（逗号分隔的 CIDR 或单 IP，P2）。空串 = 不限制。
	// 与 ExpiresAt 同理用指针：「清空白名单」必须能被表达。
	AllowedIPs *string `json:"allowed_ips"`
	// GroupID 是 key 级分组覆盖（P2，仅管理员可用）。空串 = 沿用归属用户的分组。
	//
	// 为什么只给管理员：普通用户若能自选，就能把自己的 key 指向一个更宽松的组，
	// 绕过自己所属组的限制 —— 这是权限提升，不是配置。
	GroupID *string `json:"group_id"`
}

// @ts-type AccessKey
type keyResponse struct {
	ID        string `json:"id"`
	KeyPrefix string `json:"key_prefix"`
	// CanCopy 表示这把 key 有加密副本，可以通过列表里的「复制」再次取得
	// 明文。升级前创建的 key 只有哈希，因此为 false。
	CanCopy bool   `json:"can_copy"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// UserID 是归属用户。空串 = **无归属**：鉴权直接 401。
	// 界面上必须显式标注
	// 「无归属（不可用）」，否则运维会以为它还能用。
	UserID      string `json:"user_id"`
	Username    string `json:"username,omitempty"`
	QuotaTokens int64  `json:"quota_tokens"`
	UsedTokens  int64  `json:"used_tokens"`
	RPMLimit    int    `json:"rpm_limit"`
	TPMLimit    int    `json:"tpm_limit"`
	// DailyRequestLimit / DailyTokenLimit 是每日上限（0 = 不限）。
	// 与 rpm/tpm 互斥：四者里最多只有一个非 0。
	DailyRequestLimit int `json:"daily_request_limit"`
	DailyTokenLimit   int `json:"daily_token_limit"`
	// AllowedModels 为空数组 = 该 key 不限制模型（与「用户所属组」求交）。
	// 前端要能区分「空 = 不限」与「有值 = 白名单」，否则会把它渲染成
	// 「一个模型都不允许」。
	AllowedModels []string `json:"allowed_models"`
	// ExpiresAt / AllowedIPs / GroupID 是 P2 的三个字段。
	ExpiresAt  int64  `json:"expires_at"`
	AllowedIPs string `json:"allowed_ips"`
	GroupID    string `json:"group_id"`
	CreatedAt  int64  `json:"created_at"`
}

// @ts-type KeyCreateResponse
type keyCreateResponse struct {
	keyResponse
	PlaintextKey string `json:"plaintext_key"`
}

// @ts-type KeySecretResponse
type keySecretResponse struct {
	PlaintextKey string `json:"plaintext_key"`
}

// List 返回访问密钥列表。
//
// # 作用域收窄（多用户改造 P0.5，最要命的一类漏洞）
//
// 改造前这里返回**全部** key。多用户后普通用户若看到全部，
// 就等于拿到了同事的 key_prefix、已用量、以及名字里可能带的项目代号。
//
// 所以：admin 看全部，普通用户只看自己的。
// 这个过滤**不靠调用方自觉** —— 它由中间件注入的 identity.UserFromContext 决定，
// 漏写在这里等于数据泄露。
func (h *KeyHandler) List(w http.ResponseWriter, r *http.Request) {
	me := identity.UserFromContext(r.Context())
	// 没有身份时**必须拒绝**。旧实现落到 else 分支调用 ListAccessKeys()，
	// 于是任何能绕过身份注入的路径都会拿到全部 key 的前缀、配额与用量 ——
	// 与 callerScope/ownedByCaller 的 fail-closed 口径正好相反。
	if me == nil || me.ID == "" {
		writeError(w, http.StatusUnauthorized, "需要登录")
		return
	}
	var keys []store.AccessKey
	var err error
	if !me.IsAdmin() {
		// 普通用户：只看自己的。me.ID 为空是引导态合成用户，
		// 已被 requireAdmin 类的端点挡住，这里不重复判断。
		keys, err = h.store.ListAccessKeysByUser(r.Context(), me.ID)
	} else {
		keys, err = h.store.ListAccessKeys(r.Context())
	}
	if err != nil {
		writeServerError(w, "list keys", err)
		return
	}
	result := make([]keyResponse, 0, len(keys))
	for _, k := range keys {
		result = append(result, toKeyResponse(k))
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *KeyHandler) Create(w http.ResponseWriter, r *http.Request) {
	// 自助发 key 对所有登录用户开放（普通用户与管理员同等）。
	//
	// # 为什么当初关掉，现在又能开
	//
	// 这里曾有一道 callerIsAdmin → 403，把发 key 收敛为管理动作。理由是
	// 兜底挡不住绕过：管理员落在**具体某把 key** 上的强制策略 —— 禁用、
	// 更紧的配额、RPM/TPM、有效期、IP 白名单 —— 用户随时重新建一把
	// （enabled=true、无期限、无 IP 限制）即可全部绕开。
	//
	// 现在的口径变了，关键在于「重建」不再是无条件的逃逸口：
	//
	//   - 额度被封顶到用户级 quota（见下方封顶段），用户级不限才是真不限；
	//   - rpm/tpm 被强制清零，等于**放弃**限速能力而不是获得它；
	//   - 有效期与 IP 白名单允许自设，但那是**给自己加限制**（收紧），
	//     管理员施加的那一份仍由 guardNoLoosening 守着，撤销不了；
	//   - 管理员能在**别人的** key 上做的事，一个用户在自己身上做不出
	//     更宽松的结果 —— 绕开某把 key 的封顶，最优解本来就是自建一把
	//     干净的 key，代价是失去该 key 上已有的所有限制性配置。
	//
	// 残留的真实敞口是「用户级 quota 未设（0）时可以自铸不限额凭证」。
	// 这由部署侧兜：给普通用户配 users.quota_tokens 就是硬天花板。
	// 界面上也直接提示了这一点（Keys.vue 的用量提示）。
	//
	// 身份缺失一律 401：不靠「拿不到身份就当普通用户」来兜底 ——
	// 那会让匿名请求走到封顶逻辑之外。

	me := identity.UserFromContext(r.Context())
	if me == nil || me.ID == "" {
		// 与 ownedByCaller 同一口径：空 ID 绝不放行（fail-closed）。
		// 走这个分支意味着中间件没注入身份，此时若继续执行，归属会被
		// 写成空串，造出一把「谁都用不了」的死 key。
		writeError(w, http.StatusUnauthorized, "需要登录")
		return
	}

	var req keyRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	name := strings.TrimSpace(derefStr(req.Name))
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	plainKey := "sk-gw-" + crypto.GenerateKey()
	hash := sha256.Sum256([]byte(plainKey))
	keyHash := hex.EncodeToString(hash[:])
	keyPrefix := plainKey[:11] + "..."

	var keyEnc []byte
	if len(h.masterKey) > 0 {
		enc, err := encryptSecret(plainKey, h.masterKey)
		if err != nil {
			writeServerError(w, "encrypt access key", err)
			return
		}
		keyEnc = enc
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	var quota int64
	if req.QuotaTokens != nil {
		if *req.QuotaTokens < 0 {
			writeError(w, http.StatusBadRequest, "quota_tokens cannot be negative")
			return
		}
		quota = *req.QuotaTokens
	}

	limits, bad := limitsFromRequest(req)
	if bad != "" {
		writeError(w, http.StatusBadRequest, bad)
		return
	}

	// 自助建 key 的额度必须**封顶**。这段在开放自助建 key 之后**是生效的**
	// （原实现里它被上面那道 admin 403 挡住，是永不执行的死代码）。
	//
	// 原实现让普通用户在创建请求里任意填 quota/rpm/tpm，而 0 = 不限 ——
	// 于是任何人建一把 key 就能得到「不限额、不限速」的凭证，key 级限速
	// 被完全架空。用户级配额（users.quota_tokens）是三级配额的**外层总闸**，
	// 但内层被自己拆掉之后，总闸形同虚设：只要额度够，总闸本就会拦住，
	// 于是真正起作用的是「无限的内层」，总闸反而成了摆设。
	//
	// 上限从哪来：用户级**只有** quota_tokens（users 表刻意没有 rpm/tpm 列，
	// 见 store.go 的注释 —— 那两个能力没有用户级执行点）。所以：
	//   - quota ≤ 用户级额度；用户级不限（0）时才允许 key 不限；
	//   - rpm/tpm **强制为 0**（不限速）。它们没有用户级上限可比，保留
	//     任意填的能力就是留一个不限速的口子，而 rpm/tpm 的**约束**已由
	//     用户级配额间接实现（总额封顶）。
	//
	// 管理员不受此限制：管理员本来就该能建任意额度的 key —— 额度封顶的
	// 目的是不让用户给自己造出超出其自身授权的额度，而不是限制管理员。
	//
	// 与 guardNoLoosening 的口径一致性：那条守的是 PATCH（与**库中现值**
	// 比），这里守的是 CREATE（与**用户级额度**比）。两者同向 ——
	// 普通用户的额度上限恒等于用户级额度，任何一条路径都放宽不了。
	//
	// expires_at / allowed_ips 这里**不**封顶：它们只有「设」和「不设」，
	// 用户自设的方向是给**自己**加限制（更早到期、来源更窄），属于收紧，
	// 没有「比用户级上限更宽」这个概念。反过来说，若这里允许用户把
	// 有效期设成过去（= 立即失效）那是自伤，允许；管理员施加给具体 key
	// 的那一份仍由 guardNoLoosening 守着不被撤销。
	if !me.IsAdmin() {
		var userQuota int64
		if u := snapshot.Get().UsersByID[me.ID]; u != nil {
			userQuota = u.QuotaTokens
		}
		if quota == 0 {
			if userQuota > 0 {
				quota = userQuota
			}
			// userQuota==0 时保持 0（不限）：用户自己没有总额上限，
			// 不该由 key 级凭空造一个。
		} else if userQuota > 0 && quota > userQuota {
			writeError(w, http.StatusForbidden,
				"quota_tokens 不能超过你的用户级额度")
			return
		}
		// rpm/tpm 与每日限额一律清零：没有用户级上限可比，留任意填就是
		// 不限速的口子。
		limits.rpm, limits.tpm, limits.dailyRequests, limits.dailyTokens = 0, 0, 0, 0
	}
	// 新建时四种限额全部来自请求（普通用户已在上面清零），没有库中旧值
	// 要合并。互斥校验放在清零之后：否则普通用户传了会被忽略的
	// rpm+tpm 组合，会收到一个与最终结果无关的 400。
	if msg := validateLimitMode(limits); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	// 归属：**一律是调用者自己**，管理员也不例外。
	//
	// 请求里的 user_id 被**完全忽略**（不报错、不生效）。管理员要替别人
	// 建 key 只能建好之后走 Update 的「认领」（UpdateAccessKeyWithOwner）——
	// 那是一次可审计的独立动作，而不是在创建接口里留一个字段。
	// 这样 key 的来源永远是「谁建的」，而归属变更永远是「谁改的」，
	// 审计日志里两件事不会混在一条记录里。
	//
	// 这里刻意选「静默忽略」而不是 403：user_id 仍在 keyRequest 里
	// （PATCH 的认领路径要用同一个结构体），前端旧版本可能还在发它。
	// 拒绝会让一个本来能成功的建 key 操作变成硬失败，而忽略的结果
	// （key 归你自己）恰恰是调用方唯一能接受的结果 —— 越权没有发生，
	// 就没有理由为此中断。
	owner := me.ID
	// 这里**刻意不再查库确认 owner 存在**。
	//
	// 原实现会查，理由是防「user_id 指向不存在的用户 → 一把永远 401 的死
	// key」—— 那时 owner 来自**请求里的 user_id**，是不可信输入，值得校验。
	// 现在 owner = 已认证会话的 id：中间件解析会话时就已经查过 users 行并
	// 比对了 auth_version，能走到这里就说明这一行存在。再查一次是在校验
	// 我们自己的认证层，而不是校验调用方的输入。
	//
	// 真正需要 fail-closed 的是「拿不到身份」（上面已 401）—— 那条一旦可达
	// 就是往匿名开了一条写库路径，方向全错。
	_ = req.UserID // 保留字段：PATCH 的认领路径复用同一结构体

	k := &store.AccessKey{
		ID:                generateID(),
		KeyHash:           keyHash,
		KeyPrefix:         keyPrefix,
		KeyEnc:            keyEnc,
		Name:              name,
		Enabled:           enabled,
		QuotaTokens:       quota,
		UserID:            owner,
		RPMLimit:          limits.rpm,
		TPMLimit:          limits.tpm,
		DailyRequestLimit: limits.dailyRequests,
		DailyTokenLimit:   limits.dailyTokens,
	}
	// 模型白名单（P1）：与组白名单求交，且 key 级只能更紧。
	// 校验名字真实存在 —— 拼错的后果是「这个模型谁都调不了」而界面无异常。
	if req.AllowedModels != nil {
		if !validateModelAllowlist(w, *req.AllowedModels) {
			return
		}
		k.AllowedModels = *req.AllowedModels
	}

	// P2：有效期 / 来源 IP / 分组覆盖。
	if !h.applyP2(w, r, req, k) {
		return
	}

	if err := h.store.CreateAccessKey(r.Context(), k); err != nil {
		writeServerError(w, "create key", err)
		return
	}

	writeJSON(w, http.StatusCreated, keyCreateResponse{
		keyResponse:  toKeyResponse(*k),
		PlaintextKey: plainKey,
	})
}

// applyP2 写入 P2 的三个字段（有效期 / 来源 IP 白名单 / 分组覆盖）。
// 返回 false 表示已写出错误响应，调用方应立即 return。
//
// 抽出来是因为 Create 与 Update 的校验必须**完全一致**：
// 「Create 校验了 CIDR、Update 忘了校验」这种漂移，会让同一个非法值
// 从另一个入口悄悄写进库 —— 而读路径只能把它折叠成「全拒」，
// 症状是那把 key 从所有地址都连不上，错误信息还指向 IP 而非配置。
func (h *KeyHandler) applyP2(w http.ResponseWriter, r *http.Request, req keyRequest, k *store.AccessKey) bool {
	if req.ExpiresAt != nil {
		if *req.ExpiresAt < 0 {
			writeError(w, http.StatusBadRequest, "expires_at 不能为负（0 = 永不过期）")
			return false
		}
		k.ExpiresAt = *req.ExpiresAt
	}
	if req.AllowedIPs != nil {
		// 写库前解析一遍：坏值一旦落库，读路径会折叠成「全部拒绝」。
		// 解析结果**回写**而不是保留原文：ParseAllowedNets 会逐段 trim、
		// 丢掉空段（"10.0.0.0/8," 与 "10.0.0.0/8" 语义完全相同），
		// 存原文等于让回显与实际生效的规则长得不一样。
		nets, err := store.ParseAllowedNets(*req.AllowedIPs)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return false
		}
		k.AllowedIPs = store.FormatAllowedNets(nets)
	}
	if req.GroupID != nil {
		// 分组覆盖是**管理员的强制手段**，设置与清除都只该由管理员操作。
		// 原实现只拦「设置」：清除分支（id == ""）排在管理员判定之前，
		// 管理员把某把 key 压到更严的组之后，用户一条 {"group_id":""}
		// 就能退回归属用户自带的（往往更宽松的）分组 —— 收紧被静默撤销，
		// 且不走 guardNoLoosening（清空对它来说是「无此字段」）。
		if !callerIsAdmin(r) {
			writeError(w, http.StatusForbidden, "只有管理员可以设置分组覆盖")
			return false
		}
		id := strings.TrimSpace(*req.GroupID)
		if id == "" {
			k.GroupID = "" // 显式清空 = 回到「沿用归属用户的分组」
		} else {
			g, err := h.store.GetGroup(r.Context(), id)
			if err != nil {
				writeServerError(w, "resolve group", err)
				return false
			}
			if g == nil {
				writeError(w, http.StatusBadRequest, "group_id 指向的分组不存在")
				return false
			}
			k.GroupID = id
		}
	}
	return true
}

// callerIsAdmin 报告当前调用者是否是管理员。
//
// 现在的两处用途：applyP2 的分组覆盖判定（管理员的收紧手段）、
// guardNoLoosening 的「只能收紧」守卫。**建 key 本身不再用它判定** ——
// 自助建 key 已对所有登录用户开放，归属一律是自己（见 Create）。
func callerIsAdmin(r *http.Request) bool {
	me := identity.UserFromContext(r.Context())
	return me != nil && me.IsAdmin()
}

// guardNoLoosening 对普通用户执行「只能收紧」规则：管理员通过 Create/Update
// 施加的强制措施（禁用、配额、限速、有效期、IP 白名单）不能被归属者用一条
// PATCH 撤销 —— 否则「因泄露禁用某把 key」这个安全动作对懂 API 的用户形同虚设
// （审计 actor 恒为 "admin"，事后连是谁翻转的都查不到）。
//
// 各字段规则（管理员不受限，直接放行）：
//   - enabled：被禁用的 key 不能自行重新启用（自行禁用仍允许）；
//   - 配额/限速（0 = 不限）：现值非 0 时新值必须是相等或更紧的正数，
//     现值为 0（还没设过）时允许任意设置 —— 那是给自己加限制；
//   - 有效期：现值非 0 时只能缩短或保持，不能清零或顺延（已过期 key 的
//     「复活」路径就在这里堵死）；现值为 0（永不过期）时可设期限；
//   - IP 白名单：现值为空（不限）时可任意收紧；现值非空时新集合必须 ⊆ 现集合
//     （每个新网段都落在某个现有网段内），且不能清空。
//
// allowed_models follows the same monotonic rule: the current key-level set is
// an existing restriction. An owner may preserve it or narrow it, but cannot
// clear, replace, or widen it; only an admin may remove or broaden it.
//
// 返回 false 表示已写出 403，调用方应立即 return。必须在任何字段写入前调用。
func (h *KeyHandler) guardNoLoosening(w http.ResponseWriter, r *http.Request, req keyRequest, existing *store.AccessKey) bool {
	if callerIsAdmin(r) {
		return true
	}
	if req.Enabled != nil && *req.Enabled && !existing.Enabled {
		writeError(w, http.StatusForbidden, "密钥已被管理员禁用，不能自行重新启用")
		return false
	}
	if req.QuotaTokens != nil && !canTightenQuota(existing.QuotaTokens, *req.QuotaTokens) {
		writeError(w, http.StatusForbidden, "配额只能收紧不能放宽或清零（0 = 不限，需管理员修改）")
		return false
	}
	if req.RPMLimit != nil && !canTightenLimit(int64(existing.RPMLimit), int64(*req.RPMLimit)) {
		writeError(w, http.StatusForbidden, "RPM 限速只能调紧不能放宽或清零（0 = 不限，需管理员修改）")
		return false
	}
	if req.TPMLimit != nil && !canTightenLimit(int64(existing.TPMLimit), int64(*req.TPMLimit)) {
		writeError(w, http.StatusForbidden, "TPM 限速只能调紧不能放宽或清零（0 = 不限，需管理员修改）")
		return false
	}
	if req.DailyRequestLimit != nil && !canTightenLimit(int64(existing.DailyRequestLimit), int64(*req.DailyRequestLimit)) {
		writeError(w, http.StatusForbidden, "每日请求上限只能调紧不能放宽或清零（0 = 不限，需管理员修改）")
		return false
	}
	if req.DailyTokenLimit != nil && !canTightenLimit(int64(existing.DailyTokenLimit), int64(*req.DailyTokenLimit)) {
		writeError(w, http.StatusForbidden, "每日 token 上限只能调紧不能放宽或清零（0 = 不限，需管理员修改）")
		return false
	}
	if req.ExpiresAt != nil && !canTightenExpiry(existing.ExpiresAt, *req.ExpiresAt) {
		writeError(w, http.StatusForbidden, "有效期只能缩短不能顺延或清除（0 = 永不过期，需管理员修改）")
		return false
	}
	if req.AllowedIPs != nil {
		if msg := ipAllowlistWidened(existing.AllowedIPs, *req.AllowedIPs); msg != "" {
			writeError(w, http.StatusForbidden, msg)
			return false
		}
	}
	if req.AllowedModels != nil && !modelAllowlistCanTighten(existing.AllowedModels, *req.AllowedModels) {
		writeError(w, http.StatusForbidden,
			"模型白名单只能收紧不能清空或更换（需管理员修改）")
		return false
	}
	return true
}

// modelAllowlistCanTighten reports whether next preserves or narrows the
// existing key-level allowlist. nil and a decoded empty slice both grant all
// models in store.AccessKey; a non-nil slice is the restricted set.
func modelAllowlistCanTighten(existing, next []string) bool {
	if existing == nil {
		return true
	}
	current := make(map[string]struct{}, len(existing))
	for _, m := range existing {
		current[m] = struct{}{}
	}
	if len(next) == 0 {
		return false
	}
	for _, m := range store.NormalizeModelNames(next) {
		if _, ok := current[m]; !ok {
			return false
		}
	}
	return true
}

// canTightenQuota / canTightenLimit：0 = 不限。现值非 0 时新值必须是相等或更紧的正数；
// 现值为 0 时任何非负新值都是收紧或保持。负值返回 true —— 那是非法值不是放宽，
// 交给调用方的 400 校验去拒绝。
func canTightenQuota(existing, new int64) bool {
	if new < 0 {
		return true
	}
	if existing <= 0 {
		return true
	}
	return new > 0 && new <= existing
}

func canTightenLimit(existing, new int64) bool {
	return canTightenQuota(existing, new)
}

// canTightenExpiry：0 = 永不过期。现值非 0（设过期限）时新值必须是相等或更早的
// 正数时间戳；现值为 0 时可设任何期限（含 0 = 保持不过期）。负值同上交给 400。
func canTightenExpiry(existing, new int64) bool {
	if new < 0 {
		return true
	}
	if existing <= 0 {
		return true
	}
	return new > 0 && new <= existing
}

// ipAllowlistWidened 报告把 allowed_ips 从 old 改成 new 是否构成放宽。
// 返回空串 = 允许；非空 = 403 文案。
//
// 两个方向都要拦：清空（= 全部来源放行）与「换个更大的网段」。包含判定用
// 「新集合的每个网段都落在旧集合的某个网段内」—— 保守方向：个别合法的
// 拆分组合会被拒（要求管理员改），漏放比错拒严重得多。
//
// 新值解析失败时返回空串交给 applyP2 去报 400 —— 非法值本来就该 400 而非 403。
// 旧值解析失败（损坏数据）则一律拒绝：在不知道旧集合是什么的情况下，
// 任何改写都可能是在放宽。
func ipAllowlistWidened(old, new string) string {
	oldNets, err := store.ParseAllowedNets(old)
	if err != nil {
		return "现有 IP 白名单无法解析，请联系管理员修正后再改"
	}
	newNets, err := store.ParseAllowedNets(new)
	if err != nil {
		return ""
	}
	if len(oldNets) == 0 {
		// 现在是不限：设任何集合都是收紧（含清空 = 维持不限）。
		return ""
	}
	if len(newNets) == 0 {
		return "IP 白名单只能收紧不能清空（清空 = 不限制来源，需管理员修改）"
	}
	for _, p := range newNets {
		covered := false
		for _, q := range oldNets {
			if q.Bits() <= p.Bits() && q.Contains(p.Addr()) {
				covered = true
				break
			}
		}
		if !covered {
			return "IP 白名单只能收紧不能放宽（新网段必须落在现有网段内）"
		}
	}
	return ""
}

// ownedByCaller 校验「当前调用者有权操作这把 key」。
//
// 改造前所有 /admin/api/keys/{id} 端点都不校验归属，多用户后
// 普通用户改别人的 key 就是数据越权。这里是唯一的判定点：
// admin 放行一切；普通用户必须满足 k.UserID == 自己。
//
// 注意**无归属 key（UserID 为空）对普通用户是不可见的**：
// 放行等于让任何登录用户接管一把不属于任何人的 key。
func (h *KeyHandler) ownedByCaller(w http.ResponseWriter, r *http.Request, k *store.AccessKey) bool {
	me := identity.UserFromContext(r.Context())
	if me == nil {
		writeError(w, http.StatusUnauthorized, "需要登录")
		return false
	}
	// 只有真admin 才放行。**空 ID 一律拒绝**（fail-closed）：
	// 统一认证后代码里已无任何构造 ID=="" 用户的路径（会话都对应 users 行），
	// 所以这条分支形同虚设；但它一旦可达就是**静默提权** —— 空 ID 等于
	// admin，方向全错。宁可让某个真 admin 被误判成普通用户（可见、可修），
	// 也不要让「拿不到身份」等价于「拿到最高权限」。
	if me.ID == "" {
		writeError(w, http.StatusUnauthorized, "需要登录")
		return false
	}
	if me.IsAdmin() {
		return true
	}
	if k.UserID != me.ID {
		// 刻意回 404 而不是 403：不告诉调用者「这把 key 存在，只是
		// 不是你的」，那本身也是信息（可枚举他人 key 的 id）。
		writeError(w, http.StatusNotFound, "密钥不存在")
		return false
	}
	return true
}

func (h *KeyHandler) Update(w http.ResponseWriter, r *http.Request, id string) {
	existing, err := h.store.GetAccessKey(r.Context(), id)
	if err != nil {
		writeServerError(w, "get key", err)
		return
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "key not found")
		return
	}
	if !h.ownedByCaller(w, r, existing) {
		return
	}

	var req keyRequest
	if err := decodeJSON(w, r, &req); err != nil {
		if decodeFailed(err) {
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	// 「只能收紧」守卫必须在任何字段写入**之前**：它比较的是请求想写的新值
	// 与库里现值，先改后判就没了比较基准。
	if !h.guardNoLoosening(w, r, req, existing) {
		return
	}

	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		existing.Name = name
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.QuotaTokens != nil {
		if *req.QuotaTokens < 0 {
			writeError(w, http.StatusBadRequest, "quota_tokens cannot be negative")
			return
		}
		existing.QuotaTokens = *req.QuotaTokens
	}
	// 限速字段沿用 PATCH 语义：nil = 保持原值，显式数字（含 0 = 取消限制）才覆盖。
	if req.RPMLimit != nil {
		if *req.RPMLimit < 0 {
			writeError(w, http.StatusBadRequest, "rpm_limit cannot be negative")
			return
		}
		existing.RPMLimit = *req.RPMLimit
	}
	if req.TPMLimit != nil {
		if *req.TPMLimit < 0 {
			writeError(w, http.StatusBadRequest, "tpm_limit cannot be negative")
			return
		}
		existing.TPMLimit = *req.TPMLimit
	}
	if req.DailyRequestLimit != nil {
		if *req.DailyRequestLimit < 0 {
			writeError(w, http.StatusBadRequest, "daily_request_limit cannot be negative")
			return
		}
		existing.DailyRequestLimit = *req.DailyRequestLimit
	}
	if req.DailyTokenLimit != nil {
		if *req.DailyTokenLimit < 0 {
			writeError(w, http.StatusBadRequest, "daily_token_limit cannot be negative")
			return
		}
		existing.DailyTokenLimit = *req.DailyTokenLimit
	}
	// 互斥校验必须用**更新后**的完整状态：PATCH 只传一个字段时，库里
	// 另一个限额可能还开着。放在这里（所有限额字段都写好之后）才能正确
	// 判断用户到底留下了几种。
	//
	// 只在请求确实动了限额字段时才校验：老库里存在互斥规则上线前写入的
	// 「rpm 与 tpm 同时非 0」的记录，用户改个名字不该被一条自己没碰的
	// 历史冲突拦住 —— 那种组合仍按原样继续生效，等情况被编辑时再收敛。
	if req.RPMLimit != nil || req.TPMLimit != nil ||
		req.DailyRequestLimit != nil || req.DailyTokenLimit != nil {
		if msg := validateLimitMode(limitValues{
			rpm:           existing.RPMLimit,
			tpm:           existing.TPMLimit,
			dailyRequests: existing.DailyRequestLimit,
			dailyTokens:   existing.DailyTokenLimit,
		}); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	}
	// 模型白名单：nil = 保持原值，[] = 清除（回到不限制），非空 = 覆盖。
	// 空数组归一成 nil 再落库，使「清除」与「从没配过」在数据层是同一状态
	// —— 两个语义本来就该是同一个：都不限制。
	if req.AllowedModels != nil {
		if !validateModelAllowlist(w, *req.AllowedModels) {
			return
		}
		if len(*req.AllowedModels) == 0 {
			existing.AllowedModels = nil
		} else {
			existing.AllowedModels = *req.AllowedModels
		}
	}

	// 归属（认领）：nil = 保持原值，非空 = 改判给该用户。
	//
	// 修复前 Update **从不读** req.UserID（keyRequest 里声明了它），
	// 于是「先建后认领」这个 Create 注释里明确承诺的流程不存在：
	// 实测 PATCH {"user_id":"<真实用户>"} -> 200，响应里 user_id 仍是 ""，
	// 那把 key 之后永远 401（auth.go 的 ErrKeyUnowned）。
	//
	// 只能管理员改归属 —— 与 Create 同一口径；普通用户即使传了也忽略。
	// 落库与其余字段同事务（UpdateAccessKeyWithOwner）：归属仍不走
	// UpdateAccessKey，但也不再是独立的第二步自动提交。
	//
	// # 不能认领给管理员（2026-10-10）
	//
	// 管理员已彻底退出数据面：internal/auth 的 Authenticate 会拒绝任何
	// 归属管理员的 key（403 admin_cannot_call_model）。所以把 key 认领给
	// 管理员 = 造出一把**永远用不了**的死物，且症状与「key 坏了」完全一样，
	// 排查时会被带偏（管理员会以为是自己配置错了）。
	//
	// 拦在这里而不是只在前端藏下拉：前端过滤是**体验**，这里是**正确性**。
	// 绕过界面直接 curl 就能造出死 key。
	claimTo := ""
	claim := false
	if req.UserID != nil {
		if me := identity.UserFromContext(r.Context()); me != nil && me.IsAdmin() {
			claimTo = strings.TrimSpace(*req.UserID)
			claim = true
			if claimTo != "" {
				target, terr := h.store.GetUser(r.Context(), claimTo)
				if terr != nil {
					writeServerError(w, "resolve key owner", terr)
					return
				}
				if target == nil {
					// 与 Create 同理：指向不存在的用户 = 一把永远用不了的死物。
					writeError(w, http.StatusBadRequest, "user_id 指向的用户不存在")
					return
				}
				if target.IsAdmin() {
					// 明确说清「为什么不行」，而不是回一句含糊的 400 ——
					// 管理员会问「那怎么给运维发 key」，答案是建一个普通用户。
					writeError(w, http.StatusBadRequest,
						"密钥不能归属管理员：管理员账号不参与 API 调用，请把 key 认领给一个普通用户")
					return
				}
			}
		}
	}

	// P2：有效期 / 来源 IP / 分组覆盖（与 Create 共用同一套校验）。
	if !h.applyP2(w, r, req, existing) {
		return
	}

	// 落库走**一个事务**（2026-10-21 修 A7-P2-08）。
	//
	// 原来是两次自动提交：先 UpdateAccessKey、再单独改归属。第二步
	// 失败时第一步已经落库，而响应是 404/500 —— 调用方看到失败、库里却是
	// 新配置，重试与手工核对都会把「半截修改」当成原点。归属那一半更糟：
	// 重命名成功、改归属失败，界面按旧响应显示新主人，下一次调用就用错了
	// 身份计费。现在要么全成，要么全不成。
	if err := h.store.UpdateAccessKeyWithOwner(r.Context(), id, existing, claimTo, claim); err != nil {
		writeNotFoundOrError(w, "update key", "密钥不存在（可能已被并发删除）", err)
		return
	}
	if claim {
		existing.UserID = claimTo
	}

	writeJSON(w, http.StatusOK, toKeyResponse(*existing))
}

func (h *KeyHandler) Delete(w http.ResponseWriter, r *http.Request, id string) {
	existing, err := h.store.GetAccessKey(r.Context(), id)
	if err != nil {
		writeServerError(w, "get key", err)
		return
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "key not found")
		return
	}
	if !h.ownedByCaller(w, r, existing) {
		return
	}
	if err := h.store.DeleteAccessKey(r.Context(), id); err != nil {
		writeDeleteError(w, "delete key", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// Secret 返回一把访问密钥的明文，供管理界面再次复制。
//
// 明文不可从哈希反推：本端点只对创建时保存了 key_enc 的密钥有效。升级前
// 创建的历史密钥没有密文，明确返回 409，而不是伪装成「密钥不存在」——
// 后者会让用户反复刷新，且无法理解为什么同一行仍能正常调用。
func (h *KeyHandler) Secret(w http.ResponseWriter, r *http.Request, id string) {
	existing, err := h.store.GetAccessKey(r.Context(), id)
	if err != nil {
		writeServerError(w, "get key", err)
		return
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "key not found")
		return
	}
	if !h.ownedByCaller(w, r, existing) {
		return
	}
	if len(h.masterKey) == 0 {
		writeError(w, http.StatusConflict, "主密钥不可用，无法读取密钥明文")
		return
	}
	enc, found, err := h.store.AccessKeySecret(r.Context(), id)
	if err != nil {
		writeServerError(w, "read access key secret", err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "key not found")
		return
	}
	if len(enc) == 0 {
		writeError(w, http.StatusConflict,
			"这把密钥创建于「再次复制」上线之前，明文已不可恢复；请新建一把密钥")
		return
	}
	plain, err := decryptSecret(enc, h.masterKey)
	if err != nil {
		writeServerError(w, "decrypt access key", err)
		return
	}
	// 密钥明文不得进入浏览器缓存或中间缓存。
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, keySecretResponse{PlaintextKey: plain})
}

// toKeyResponse 把内部结构转成响应。username 从**快照**里的
// snapshot.Get().UsersByID 取，不额外查库。
//
// 此前 username 字段声明了却**永远为空**（死契约）：管理员在密钥列表里
// 只能看到裸 user_id，要确认「这把 key 属于谁」只能去用户页逐个比对 id。
// 用快照零成本 —— UsersByID 本来就随每次重建全量更新（数据面鉴权要读它）。
func toKeyResponse(k store.AccessKey) keyResponse {
	username := ""
	if k.UserID != "" {
		if u := snapshot.Get().UsersByID[k.UserID]; u != nil {
			username = u.Name
		}
	}
	return keyResponse{
		ID:                k.ID,
		KeyPrefix:         k.KeyPrefix,
		CanCopy:           k.HasSecret,
		Name:              k.Name,
		Enabled:           k.Enabled,
		UserID:            k.UserID,
		Username:          username,
		QuotaTokens:       k.QuotaTokens,
		UsedTokens:        k.UsedTokens,
		RPMLimit:          k.RPMLimit,
		TPMLimit:          k.TPMLimit,
		DailyRequestLimit: k.DailyRequestLimit,
		DailyTokenLimit:   k.DailyTokenLimit,
		AllowedModels:     allowedModelsForResponse(k.AllowedModels),
		ExpiresAt:         k.ExpiresAt,
		AllowedIPs:        k.AllowedIPs,
		GroupID:           k.GroupID,
		CreatedAt:         k.CreatedAt,
	}
}

// allowedModelsForResponse 把内部的 nil（= 不限制）转成空数组，并按
// **落库时的同一套规则**去重、排序、裁掉空白。
//
// 修复前它直接返回原值，于是创建响应回显**请求原文**
// （["  "," pub-chat ","pub-chat"]），而 600ms 后 GET 读回来是
// ["pub-chat"] —— 同一把 key 前后两个答案。界面「限 N 个模型」徽标
// （web/src/views/Keys.vue:270）读的就是这个回显，管理员会看到「限 3 个」
// 而实际限 1 个。归一后两个答案必然一致。
//
// 「空 = 拒绝全部」这个内部约定**不会**从 API 暴露出去
// （见 store.AccessKey.AllowedModels 的注释：非 nil 空切片只出现在
// 库里 JSON 损坏的兜底路径上，属于故障态）。
func allowedModelsForResponse(models []string) []string {
	if models == nil {
		return []string{}
	}
	return store.NormalizeModelNames(models)
}

// limitValues 是「生效后」的四种限额取值（0 = 未启用）。
type limitValues struct {
	rpm           int
	tpm           int
	dailyRequests int
	dailyTokens   int
}

// limitsFromRequest 解析请求里声明的四种限额，顺带做非负校验。
// 未声明的字段保持 0 —— 调用方负责把它与库里现值合并后再校验互斥。
func limitsFromRequest(req keyRequest) (limitValues, string) {
	var v limitValues
	if req.RPMLimit != nil {
		if *req.RPMLimit < 0 {
			return v, "rpm_limit cannot be negative"
		}
		v.rpm = *req.RPMLimit
	}
	if req.TPMLimit != nil {
		if *req.TPMLimit < 0 {
			return v, "tpm_limit cannot be negative"
		}
		v.tpm = *req.TPMLimit
	}
	if req.DailyRequestLimit != nil {
		if *req.DailyRequestLimit < 0 {
			return v, "daily_request_limit cannot be negative"
		}
		v.dailyRequests = *req.DailyRequestLimit
	}
	if req.DailyTokenLimit != nil {
		if *req.DailyTokenLimit < 0 {
			return v, "daily_token_limit cannot be negative"
		}
		v.dailyTokens = *req.DailyTokenLimit
	}
	return v, ""
}

// validateLimitMode 强制「同一时刻只启用一种限额」。
//
// # 为什么是互斥而不是叠加
//
// 四种限额的计量口径互不相通：rpm 数请求、tpm 数 token/分钟，每日两档数
// 请求 / token 每天。同时开两种，运维看到 429 时无法判断是哪一条拦的
// —— 错误码一样、排查入口却有两套。明确「一次只开一个」之后，限流只有
// 一个可能来源。
//
// # 判定对象必须是「合并后的完整状态」
//
// PATCH 允许只传一个字段，所以不能只数请求里出现了几个非 0 值：改 rpm 时
// 库里可能还留着 daily_token_limit=1000。调用方要先把库里现值与请求合并，
// 再交给这里 —— 否则「从每日限额切到 RPM」会永远被用户没碰的那个旧字段挡住。
func validateLimitMode(v limitValues) string {
	var active []string
	if v.rpm > 0 {
		active = append(active, "rpm_limit")
	}
	if v.tpm > 0 {
		active = append(active, "tpm_limit")
	}
	if v.dailyRequests > 0 {
		active = append(active, "daily_request_limit")
	}
	if v.dailyTokens > 0 {
		active = append(active, "daily_token_limit")
	}
	if len(active) <= 1 {
		return ""
	}
	return "一把密钥同时只能启用一种限额，当前同时设置了 " +
		strings.Join(active, " / ") + "；请只保留一个，其余置 0"
}
