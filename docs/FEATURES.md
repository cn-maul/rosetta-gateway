# Rosetta Gateway 功能清单

| 项 | 值 |
|---|---|
| 基线分支 | `refactor/remove-billing` |
| 基线 commit | `7aed8b3` |
| 生成日期 | 2026-12-04 |
| 依据 | 当前工作树源码；计费/余额/充值/价格已全部移除 |
| 口径 | **以源码为准**。数字与行为以 `internal/api/api.go`、`internal/access/access.go`、`web/src/router.tsx` 为准；本文与旧设计文档冲突时以源码为准 |

本文是接手维护用的系统能力总览：说清系统有什么、边界在哪、哪些能力被刻意不做。
行号指向当前基线，随重构可能漂移，定位问题时以符号名（函数/常量）为准。

## 目录

- [0. 系统定位与能力总览](#0-系统定位与能力总览)
- [1. 对外数据面 API](#1-对外数据面-api)
- [2. 协议与格式转换](#2-协议与格式转换)
- [3. 路由与故障转移](#3-路由与故障转移)
- [4. 限额与配额](#4-限额与配额)
- [5. 用量统计与报表](#5-用量统计与报表)
- [6. 管理面 API](#6-管理面-api)
- [7. 认证、权限与安全](#7-认证权限与安全)
- [8. 上游配置与管理](#8-上游配置与管理)
- [9. 数据存储与生命周期](#9-数据存储与生命周期)
- [10. 前端](#10-前端)
- [11. 配置项与默认值](#11-配置项与默认值)
- [12. 部署与运维](#12-部署与运维)
- [13. 可观测性](#13-可观测性)
- [14. 明确不支持 / 已移除](#14-明确不支持--已移除)

---

## 0. 系统定位与能力总览

**做什么**：一个跑在局域网的 LLM 网关。上游接若干 AI 服务商（provider），每个 provider 挂自己的模型；下游只暴露一个接入地址，可选择 OpenAI Chat / OpenAI Responses / Anthropic Messages 三种协议。网关把 `(provider, 上游模型)` 的二维复杂性挡在后面。

**对外命名双轨**：**虚拟模型名**（主）是路由表 `routes.public_name`（如 `gpt-4o`），客户端只认这个名字；**`providerSlug/modelID` 前缀**（快捷）用于未建路由时合成单目标直连。**结构性约束**：单进程 + SQLite 本地文件，不做多节点集群；管理面与数据面分离，管理员账号不能调用数据面。

### 域 → 核心能力 → 规模

| 域 | 核心能力 | 规模/事实 |
|---|---|---|
| 数据面 | 三协议推理入口、模型目录、JSON 404 兜底 | 9 条数据面路由 + 3 条子树 404 |
| 协议转换 | Chat/Responses/Anthropic 互转，思考、工具、多模态、usage | 统一中间模型 `ChatRequest`/`ChatResponse` |
| 路由 | 公开名解析、目标链、故障转移、熔断、凭据冷却 | 单链最多 64 目标 |
| 限额 | key 终身/每日/RPM/TPM，用户终身，全局流式并发 | 日额度只按 key；无全局 token 配额 |
| 用量 | 明细 + 日归档 + 终身累计，报表、CSV | 队列 8192、批量 50、明细保留 30 天默认 |
| 管理面 | 用户、密钥、分组、上游、模型、路由、报表、设置、品牌 | 65 条端点，含 5 条公开端点 |
| 安全 | JWT 会话、PBKDF2、AES-GCM、CSRF 三重防线、审计 | 角色仅 admin/user |
| 存储 | schema v3、配额租约、日额度、rollup、v2→v3 迁移 | 纯 Go SQLite（`modernc.org/sqlite`） |
| 前端 | React 19 + React Router 7 hash 路由 + HeroUI | 13 个页面 + 4 个重定向 |
| 运维 | 单二进制、embed 前端、健康检查、优雅关停、Docker | 关停名义 22s / 上界 26s |

应用共 84 条路由（`internal/api/api.go`）。其中管理面端点 65 条，数据面端点 9 条，管理面方法兜底 5 条，数据面 JSON 404 子树 3 条，另有管理前端入口与健康检查各 1 条。

---

## 1. 对外数据面 API

### 1.1 端点矩阵

| 方法 路径 | 请求/响应 | 流式 | 说明 |
|---|---|---|---|
| `POST /v1/chat/completions` | OpenAI Chat JSON → JSON / SSE | `stream:true` | 错误信封 `{error:{...}}` |
| `POST /v1/responses` | OpenAI Responses JSON → JSON / SSE（`response.*` 事件） | `stream:true` | 事件名以 `response.` 开头 |
| `POST /v1/responses/compact` | 原生 Responses 压缩 | 否 | 仅转给启用原生压缩的 Responses 目标 |
| `POST /v1/messages` | Anthropic Messages JSON → JSON / SSE（`message_start` 等） | `stream:true` | 错误信封 `{type:"error"}` |
| `GET /v1/models` | OpenAI list 或 Anthropic list，按认证头自动选形 | 否 | `X-Api-Key` 且无 Bearer → Anthropic，否则 OpenAI（`catalog/models.go:132-140`） |
| `GET /openai/v1/models` | 强制 OpenAI 形状 | 否 | 显式别名优先 |
| `GET /anthropic/v1/models` | 强制 Anthropic 形状 | 否 | 显式别名优先 |
| `GET /v1/models/{model...}` | 单模型详情：`context_length`、`max_output_tokens`、`supports_thinking`、`supported_reasoning` | 否 | `{model...}` 允许模型名含 `/` |
| `GET /openai/v1/models/{model...}` | 同上，强制 OpenAI 形状 | 否 | 别名 |
| `GET /anthropic/v1/models/{model...}` | 同上，强制 Anthropic 形状 | 否 | 别名 |
| 未匹配的 `/v1/*`、`/openai/v1/*`、`/anthropic/v1/*` | JSON 404 `invalid_request_error` | 否 | `/anthropic/v1/` 用 Anthropic 信封（`api/notfound.go`） |

管理面通过 `/admin/api/route-catalog` 提供上游模型列表，通过 `/admin/api/model-names` 提供普通用户可选的模型名。

### 1.2 鉴权

- 只读 `Authorization: Bearer <key>` 或 `X-Api-Key: <key>`；**不支持** `?key=` 查询参数（`internal/auth/auth.go:176-190`）。
- 校验链：key 启用 → 未过期 → 来源 IP 白名单 → 归属用户启用 → 管理员不得调用（`auth.go:60-151`）；管理员/无归属用户分别返回 403/401（`authhttp/auth.go:16-35`），错误码 `admin_cannot_call_model`。
- 明文格式 `sk-gw-` + 32B base64url；库中按 SHA-256 哈希 O(1) 查找。

### 1.3 请求体上限与 CORS

| 项 | 行为 |
|---|---|
| 请求体上限 | 中间件 `http.MaxBytesReader`，默认 32 MiB，可配至 512 MiB（`internal/server/server.go:128-135`、`config/config.go:348,434`） |
| 超限响应 | 413 `request_too_large` |
| 数据面 CORS | `Access-Control-Allow-Origin: *`，放行 `Authorization, X-Api-Key, X-OpenCode-Session`（`server.go:137-157`） |
| 管理面 CORS | 不设 CORS 头（防 CSRF 的一环） |

### 1.4 错误信封

| 入口 | 形状 |
|---|---|
| OpenAI Chat / Responses | `{"error":{"message":...,"type":...,"code":...}}` |
| Anthropic Messages | `{"type":"error","error":{"type":...,"message":...}}` |
| Anthropic 别名 404 | 同上 Anthropic 信封 |
| 其他 `/v1` 404 | OpenAI 信封 `invalid_request_error` |

---

## 2. 协议与格式转换

统一中间模型为 `rosetta.ChatRequest`/`ChatResponse`；入站编解码在 `internal/inwire`，出站在 `internal/outwire`。

### 2.1 三协议字段矩阵

| 能力 | OpenAI Chat | OpenAI Responses | Anthropic Messages |
|---|---|---|---|
| 工具调用 | `tools[].function`、`tool_calls` | `function_call` / `function_call_output`；`custom`、`local_shell` 降级为 function（出站按 `DowngradedTools` 还原） | `tool_use` / `tool_result` |
| 思考/推理 | 入站 `thinking`、`reasoning_effort`；出站 `reasoning_content` | `reasoning` item：`id`、`summary`、`encrypted_content`；流式 `response.reasoning_summary_text.delta` | `thinking` / `redacted_thinking`（含 `signature`） |
| 多模态输入 | `image_url`、`input_audio`、`file` | `input_image`、`input_file`、`input_audio` | `image`、`document`（PDF/text）、`tool_result` 内媒体 |
| 多模态输出 | 只 text/thinking/tool_call | 只 text/thinking/tool_call | 只 text/thinking/tool_call |
| usage 字段 | `prompt_tokens`/`completion_tokens`/`total_tokens` + cached/reasoning details | input/output/total + 两个 details | `input_tokens`（已扣缓存）、`cache_read_input_tokens`、`cache_creation_input_tokens`、`output_tokens` |
| 结束原因 | `finish_reason`：length/tool_calls/content_filter/stop | `incomplete_details.reason`：max_output_tokens/content_filter/refusal | `stop_reason`：max_tokens/tool_use/refusal/end_turn |
| 结构化输出 | `response_format`：text/json_object/json_schema | `text.format` | `output_config.format` |
| 常用参数 | temperature/top_p、max_tokens、stop、seed、user、presence/frequency_penalty、parallel_tool_calls、prompt_cache_key、stream_options.include_usage | store、previous_response_id、verbosity、max_output_tokens | temperature/top_p/top_k、max_tokens、stop、thinking |
| 缓存键 | `prompt_cache_key` | `prompt_cache_key`（若提供） | 由元数据映射 |

### 2.2 明确不支持 / 丢弃

| 项 | 行为 |
|---|---|
| Chat `n>1` | 直接 400；`n<0` 也 400（`inwire/openai_chat.go:248-255`） |
| Chat `top_k`、`logprobs` | 未建模，不转发 |
| `json_schema.description` | 丢弃（`inwire/openai_chat.go:438-439`） |
| 未知 `response_format.type` | 静默丢弃 |
| Anthropic 历史非白名单块 | `server_tool_use`、`web_search_tool_result` 等返回 400（`inwire/anthropic.go:304-327`） |
| 跨协议非流式 `Unknown` 块 | 丢弃；仅 Anthropic→Anthropic 用 `WriteSameProtocolAnthropicResponse` 保留（`handler.go:1711-1719`） |
| Responses 未支持 item | `item_reference`、内建 `web_search` 等显式 400；`namespace` 工具被展平（`inwire/openai_responses.go:228-240`） |
| Anthropic `EventUnknown` | 仅入口与上游都是 Anthropic 时透传（`handler.go:1289-1293`） |
| 输出媒体 | 不产生图片/音频/视频块 |

思考块回放按目标协议裁剪：Chat 剥签名思考/无文本思考，Anthropic 剥无签名思考（`dataplane/replay.go:26-99`）。

### 2.3 方言（dialect）

| 方言 | 关闭/调整思考的写法 |
|---|---|
| `auto` | 按模型名推断，未知回退 `passthrough` |
| `anthropic` / `deepseek` / `glm` / `minimax` | `thinking:{type:disabled}` |
| `qwen` | `enable_thinking:false` |
| `kimi` | K3 只发 `reasoning_effort`（无 thinking，且始终思考） |
| `openai` | `reasoning_effort:none` |
| `passthrough` | 不干预 |

- 方言（`internal/dialect/dialect.go:35-59,183-343`）：`auto/anthropic/deepseek/glm/qwen/minimax/kimi/openai/passthrough`；按模型名推断，未知回退 `passthrough`。文档上不能关思考的模型（GLM-5.3、MiniMax-M3.1-Flash、Kimi K3/K2.7-code、DeepSeek R1/reasoner）命中关闭请求时降级到最低档 `low` 并记日志；可用 `CanDisableThinking` 实测覆盖。模型名后缀优先于请求体：`@thinking:off|on|adaptive|<budget>`、`@effort:<level>`、`@dialect:<name>`（`inwire/modelsuffix.go:12-146`）。

---

### 2.4 同协议原生转发

在上游模型编辑页启用「同协议原生转发」。仅在下游与目标协议一致时保留 JSON 字段和 SSE 事件类型；模型名仍按路由映射，响应回显公开模型名，并经过网关鉴权、配额和计量。跨协议继续用 SDK。Responses 原生路径可应用已有思考挡位策略；需要现有转换器处理的方言或模型后缀继续走原转换。Kimi 工具 schema 只补充可确定的缺失类型。

`previous_response_id` 仅在拥有绑定的用户、密钥和公开模型下可续接。手动切换首选目标只影响新请求：已绑定的会话仍回原端点、模型与凭据版本。原生压缩产物用密文摘要绑定签发目标。两类绑定均限时存在内存中；网关不缓存对话正文，不跨供应商重放，绑定失效时客户端须重发完整历史。

## 3. 路由与故障转移

### 3.1 选路规则

快照发布前由 `internal/routing/compile.go` 建好具名路由和 `providerSlug/modelID` 直连索引，将候选链按 `position` 排序并计算整链最大输出上限。编译时排除已禁用的目标、缺失或禁用的上游，以及不存在或不属于该上游的模型。只有没有任何目标行的旧路由会从主目标合成一条候选。

请求按精确名称查表。具名路由优先，命中禁用路由或空链时返回 404。手动选择的目标在编译后的候选链中靠前，配置里的 `position` 与其他候选的相对顺序保持原样。恢复自动后按链顺序选择。路由成员按顺序尝试，凭据在无亲和时按 `weight` 加权随机选择，权重全为 0 时改为均匀随机。

### 3.2 故障转移

| 项 | 规则 |
|---|---|
| attempt 预算 | `FailoverMaxTargets`，设置页优先，默认 3（`dataplane/policy.go:13-18`）；`failover_enabled=false` 时只取 1 个 |
| 续接绑定 | `previous_response_id` 只匹配绑定的目标、上游、端点、模型和实际 Responses 协议 |
| 结构化输出 | `json_object` 按实际解析的上游协议排除 Anthropic 候选 |
| 可用性优先 | 启用故障转移且无续接时，优先选择非冷却候选直到用完预算。兼容候选全部冷却时按原顺序交由尝试层处理 |
| 同 provider 换钥 | **不**就地换同 provider 下一把，失败转下一目标（`handler.go:721-730`） |

`internal/dataplane/attempt_set.go` 根据本次请求筛选候选，余额预检使用同一组目标。Chat、Responses 和 Messages 各自通过入口和出口编解码器处理协议约束。每次尝试按目标模型和实际上游协议构建独立请求。

### 3.3 可转移 / 不可转移错误

| 可转移（尚未向下游提交字节，`Eligible=true`） | 不可转移 |
|---|---|
| transport/timeout | 400 |
| 上游 401/403/404/410/402/408/429/5xx | 上下文超长 |
| `ErrUpstreamMalformed` | 网关溢出 |
| `ErrResponseTooLarge` | 客户端取消 |
| | 网关总预算到期 |
| | 已提交（SSE 首事件或非流式已写） |

依据 `outwire/errors.go:361-411`、`outcome.go:288-411`。

### 3.4 熔断 / 冷却 / 半开

| 对象 | 规则 |
|---|---|
| 目标熔断 | 连续失败达 `FailoverFailureThreshold`（默认 3）后冷却 60s；半开期只放 1 个探针，成功清零退出恢复期，失败重新冷却（`upstream.go:722-907`） |
| 探针名额 | 仅 `failover_enabled` 且 threshold>0 才领取；threshold<=0 完全跳过（`handler.go:684-719`） |
| 凭据 401/403 | 冷却 30 分钟 |
| 凭据 402 | 冷却 1 小时 |
| 凭据 429 | 按 `Retry-After`，夹在 1s..1m |
| 已确认的模型级权限/限流 | 仅冷却当前凭据版本下的该端点、协议和模型，不影响同凭据的其他模型 |
| 其它错误 | 不罚凭据 |
| 成功 | 立即清除冷却（`outwire/errors.go:425-440`、`upstream.go:646-711`） |
| 客户端取消 / 总预算到期 | 不累计目标失败、不冷却凭据（`handler.go:814-836`） |

### 3.5 重试边界与连接

网关不在同一 POST 上重试；SDK 的对话 POST 重试被 `NoIdempotencyKey:true` 关闭，重试边界是故障转移链（`upstream.go:1418-1431`）。`max_retries` 仍传给 SDK（默认 2），主要用于非对话请求；provider `timeout_ms` 优先于全局。共享 Transport：`ResponseHeaderTimeout=60s`、Dial/TLS 10s、空闲 90s；`protocol=auto` 由 `DetectClient` 探测，失败回落 Chat（`upstream.go:1277-1306,1482-1496`）。

---

## 4. 限额与配额

> 本节是**唯一**的限额矩阵，其他章节只引用本节。

### 4.1 准入顺序（`dataplane/handler.go:215-632`）

| # | 闸门 | 数据源/字段 | 单位 | 0 值语义 | 拒绝 |
|---|---|---|---|---|---|
| 1 | 鉴权 | key hash → KeySnapshot/UserSnapshot；过期、IP、角色、用户状态 | — | — | 401/403 `invalid_api_key`/`key_expired`/`ip_not_allowed`/`admin_cannot_call_model` |
| 2 | RPM | `access_keys.rpm_limit` | 次/分钟，key 级内存固定窗口 | 0=不限 | 429 `rate_limit_exceeded` + `Retry-After`；被拒请求不计数 |
| 3 | 解码 | 请求体 JSON/参数；`max_request_body_bytes` | 字节 | — | 413 `request_too_large`；400 `invalid_request_error` |
| 4 | 流式并发 | 全局 `chan struct{}`，容量 `max_concurrent_streams` | 并发数 | 配置 >0；默认 256 | 等待上限默认 5s；超时 503 `server_overloaded` |
| 5 | 路由解析 | `route.PublicName` | — | — | 404 `model_not_found`（附相似模型建议） |
| 6 | key 终身配额 | `access_keys.quota_tokens`，`used+reserved+est<=quota` | token | 0=不限 | 429 `insufficient_quota`（"this API key..."） |
| 7 | 用户终身配额 | `users.quota_tokens`，`user_usage_totals.total_tokens` | token | 0=不限 | 429 `insufficient_quota`（"this account..."） |
| 8 | TPM | `access_keys.tpm_limit`，key 级内存窗口；est=输入估算+输出上界 | token/分钟 | 0=不限 | 429 `rate_limit_exceeded`；单请求 est 超窗口只占满额度 |
| 9 | 模型白名单 | `key.AllowedModels ∩ group.AllowedModels`，精确匹配公开名 | — | 未配置=AllowAll；显式空列表=全拒 | 403 `model_not_allowed` |
| 10 | 候选可用 | 续接绑定、结构化输出、目标可用性 | — | — | 400 `invalid_request_error` |
| 11 | 每日额度 | `access_key_daily_usage` 请求数 + token，按本地日 `YYYY-MM-DD` | 请求数/token | 0=该档不限 | 429 `rate_limit_exceeded`（"daily quota exceeded"） |

### 4.2 三层矩阵

| 层级 | 配额/限速 | 说明 |
|---|---|---|
| key 级 | 终身 token `quota_tokens`；RPM；TPM；每日请求数；每日 token | 每日额度只按 key，无用户级/全局级 |
| 用户级 | 终身 token `quota_tokens` | 用户所有 key 的累计上限 |
| 全局级 | 仅流式并发数 `max_concurrent_streams` | 无全局 token/请求配额；非流式无并发上限 |

### 4.3 预占 / 结算 / 释放

| 对象 | 预占 | 结算 | 释放 |
|---|---|---|---|
| key/用户终身配额 | 打上游前原子累加 `reserved_tokens`，判定 `used+reserved+est<=quota` | usage 落库成功后由触发器累加真实用量，再退预占（`handler.go:1533-1588`、`usage/recorder.go:148-167`） | 最终放弃时退预占；崩溃启动/周期 sweep 清零租约 |
| TPM | 打上游前预占估算 | usage 已知时按 `total_tokens` 校正 | usage 缺失时只退配额，**故意保留** TPM 估算 |
| 每日请求数 | 准入时 +1 | **不回滚** | — |
| 每日 token | 准入时预占 | `StartDaily` 标记上游已开始，结算按真实 `total_tokens` 校正 | 从未打到上游的 `ReleaseDaily` 才退回请求数与 token（`store/daily_quota.go:84-180`） |

- 写库失败一律 **fail-open** 但记 ERROR。
- 估算规则：ASCII 1 token/4 字符，非 ASCII 1 token/字符；图片 6000、音频 2000+载荷、文件 12000+内联载荷；工具定义计入；输出上界取客户端 `max_output_tokens`，否则候选链最大 `MaxOutputTokens`（`ingress/estimate.go:16-88`）。

### 4.4 拒绝状态码速查

| 状态码 | 错误码 | 触发 |
|---|---|---|
| 401 | `invalid_api_key` / `key_expired` | 鉴权失败 / 过期 |
| 403 | `ip_not_allowed` / `admin_cannot_call_model` / `model_not_allowed` | IP / 角色 / 白名单 |
| 404 | `model_not_found` | 路由不存在 |
| 413 | `request_too_large` | 请求体超限 |
| 429 | `rate_limit_exceeded` / `insufficient_quota` | RPM/TPM/日额度 / 终身配额 |
| 503 | `server_overloaded` | 流式并发等待超时 |

---

## 5. 用量统计与报表

### 5.1 落库字段与口径

明细 `usage_records` 一行一次请求（`store/usage_dao.go:9-92`）。关键字段：`input_tokens/output_tokens/total_tokens/reasoning_tokens/cached_tokens/cached_creation_tokens/usage_state/status/http_status/error_code/error_detail/latency_ms/ttfb_ms/request_id/request_ip/effort/key_name/route_trace` 等。负 token 归一为 0；原样保存上游上报值。Anthropic 出站编码时把缓存读写从 `input_tokens` 拆出，**不改落库值**；`cached_creation_tokens` 仅 Anthropic，OpenAI 系恒 0。

### 5.2 `usage_state` 三态

| 值 | 含义 |
|---|---|
| `none` | 未发生可计量的上游调用 |
| `missing` | 上游没报任何 token |
| `reported` | 有非零 usage |

`usageStateFor` 只产出后两者（`handler.go:1945-1956`）。

### 5.3 各终态落库

| 场景 | `status` | `usage_state` | 备注 |
|---|---|---|---|
| 非流式成功 | `ok` | `reported`/`missing` | 原样落库 |
| 编码失败 | `error` | `none` | HTTP 500 |
| 写下游失败 | `canceled` | 视上游 usage | `downstream_write_failed`；有 usage 仍保存并结算 |
| 流式成功 | `ok` | 以 `EventMessageEnd` 为准 | 末事件 usage |
| 首字后断流 | `truncated`/`overflow`/`error`/`timeout`/`canceled` | 视已收内容 | 按 `stream.Err()` 分类 |
| 客户端中断且无上游 usage | `canceled` | `reported`，零字符则 `missing` | 输出 1 token/字符、输入用请求估算兜底（`handler.go:1473-1531`） |
| 未提交的链耗尽 | `error`/`canceled`/`timeout` | `none` | 外层补一条记录 |
| 准入阶段被拒 | 不产生记录 | — | 鉴权/RPM/配额/白名单/模型不存在 |

状态集合：`ok/error/canceled/truncated/overflow/timeout`（`store/usage_contract.go`）。

### 5.4 流式 usage 下发

| 协议 | 行为 |
|---|---|
| Chat | 仅 `stream_options.include_usage=true` 时发末尾 usage 分片 |
| Responses | `response.completed` 恒带 usage |
| Anthropic | `message_delta` 恒带 usage |

依据 `ingress/codec.go:155-161,96,132`。

### 5.5 异步队列

| 项 | 值 |
|---|---|
| 队列 | 有界 8192，1 个 worker |
| 批量 | 每批最多 50 |
| 队列满 | 先等 1s，仍满则请求线程同步写兜底 |
| 批失败 | 重试 3 次（20ms 间隔），再降级逐条；主键冲突视为已落库 |
| 关停 | drain 并执行配额释放回调 |

依据 `usage/recorder.go:176-228,450-535,576-667`。

### 5.6 归档与保留

明细默认保留 30 天（`usage_retention_days`，1..3650）；后台剪枝先聚合进 `usage_daily_rollups` 再删明细；终身累计在 `usage_totals`/`user_usage_totals` 不受影响。也可 `POST /admin/api/usage/prune` 手动触发（`store/usage_archive.go:83-89,125`、`gatewayapp/serve.go:193`）。聚合一律走 `store.UsageSource`（明细 ∪ 日归档），剪枝后数字不缩水。

### 5.7 报表维度与 CSV

| 端点 | 维度 | 说明 |
|---|---|---|
| `GET /admin/api/stats` | 时间区间 | 请求/成功/错误/取消、token 细分、缓存命中率、TPS/TTFB/生成耗时、`last_success_at`、quota/used |
| `GET /admin/api/usage/by-key` | key | 按 key 汇总 |
| `GET /admin/api/usage/by-model` | 上游模型 | `upstream_model` 分组 |
| `GET /admin/api/usage/by-provider` | provider | 带 provider 名 |
| `GET /admin/api/usage/by-day` | 本地日 | 升序，不设 limit |
| `GET /admin/api/usage/by-user` | 用户 | **管理员专属**，handler 内 `requireAdmin` |
| `GET /admin/api/usage/history` | 明细 | 分页，`limit` 默认 200、上限 1000 |
| `GET /admin/api/usage/history.csv` | 明细导出 | 流式 CSV，`limit` 上限 1000 |

- 聚合口径：`count=SUM(n)`；成功 `status='ok'`；`tps = SUM(成功 output_tokens)*1000 / SUM(成功 latency_ms)`；TTFB 只统计 `ttfb_ms>0`；生成耗时只统计成功且 `latency>ttfb`；缓存命中率 `cached_tokens/input_tokens`；按天用本地时区。
- CSV：列顺序固定，第 11 列为 `cost`，**计费已移除、数据行写空串**以保持旧模板下标；`tps` 无样本写空串；`csvCell` 对 `= + - @ \t \r` 前缀加 `'` 防公式注入；超限写 `X-Export-Truncated:1` 与 `X-Export-Total`；60s 预算。

---

## 6. 管理面 API

生产注册在 `internal/api/api.go:233-363`。**管理面端点共 64 条**，另有 5 条 `/admin/api/` 方法兜底（不算端点）。
权限列：**P**=公开，**U**=普通用户可访问，**A**=管理员专属。普通用户白名单是精确路由匹配（`internal/access/access.go:52-78`），默认 fail-closed。

> 与第 1 节去重：数据面 `/v1/models` 系列归第 1 节；本节只列 `/admin/api/*`。`GET /admin/api/model-names` 是管理面给普通用户的自助白名单读接口，不是数据面模型目录。

**6.1 认证 / 会话 / 当前用户（7）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `POST /admin/api/login` | P | 用户名密码登录，签发 JWT+Cookie；失败原因不细分；IP+账号双限速 |
| `GET /admin/api/session` | P | `{enabled,env,min_len=32}` 会话是否启用 |
| `GET /admin/api/bootstrap` | P | `{needs_setup,username,session_enabled}` |
| `POST /admin/api/bootstrap` | P | `{password}` 为待初始化 admin 设密并签发会话；完成后 409 |
| `GET /admin/api/me` | U | 本人信息：用户名/显示名/角色/状态/配额/用量/`must_set_password` |
| `POST /admin/api/logout` | U | 递增 `auth_version` 吊销本人全部会话并清 Cookie |
| `POST /admin/api/me/password` | U | `old_password,new_password`，按用户限速；成功后清 Cookie |

**6.2 用户（5）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/users` | A | 用户列表，含 `quota_tokens/used_tokens/key_count/is_self`；批量查询不 N+1 |
| `POST /admin/api/users` | A | `username(3-32)`、`password`、`display_name`、`role`、`group_id`、`quota_tokens`、`remark`；重名 409 |
| `PATCH /admin/api/users/{id}` | A | 指针三态；不能降自己权/禁自己/删自己；角色/状态变更 bump `auth_version` |
| `DELETE /admin/api/users/{id}` | A | 删用户，key 级联删；不能删自己 |
| `POST /admin/api/users/{id}/password` | A | `{password}` 管理员重置，递增 `auth_version` |

**6.3 访问密钥（5）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/keys` | U | A 看全部，U 只看自己；含配额/限额/白名单/过期/IP |
| `POST /admin/api/keys` | U | 创建即归调用者；`DenyAdminKeyCreate` 使管理员 403；响应含 `plaintext_key` |
| `GET /admin/api/keys/{id}/secret` | U | 归属者/管理员；解密回明文，`Cache-Control: no-store`；无密文 409 |
| `PATCH /admin/api/keys/{id}` | U | 归属者/管理员；普通用户受 `guardNoLoosening` 只能收紧；`user_id` 仅管理员可认领 |
| `DELETE /admin/api/keys/{id}` | U | 归属者/管理员 |

**6.4 分组与模型名（6）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/groups` | A | 分组列表，含模型白名单、成员数、key 数 |
| `POST /admin/api/groups` | A | `name(<=64)`、`description`；重名 409 |
| `PATCH /admin/api/groups/{id}` | A | 改名/描述（PATCH 三态） |
| `DELETE /admin/api/groups/{id}` | A | 组内仍有用户或 key 时 409 |
| `PUT /admin/api/groups/{id}/models` | A | **整体替换**白名单；空数组=清空=不限制；校验模型名存在 |
| `GET /admin/api/model-names` | U | 可选公开模型名，按身份收窄；U 与所属组白名单求交 |

**6.5 上游 provider / 出站网络（10）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/providers` | A | 列表 + 运行时 `ready/ready_reason` + 模型/凭据计数 |
| `POST /admin/api/providers` | A | `name,protocol,endpoint,network_id,api_key`；slug 自动生成；可原子建默认凭据 |
| `GET /admin/api/providers/{id}` | A | 单条 |
| `PATCH /admin/api/providers/{id}` | A | 改 name/protocol/endpoint/enabled/timeout_ms/max_retries/network_id；超时上限 24h |
| `DELETE /admin/api/providers/{id}` | A | 被路由引用时 409（FK RESTRICT） |
| `POST /admin/api/providers/probe-protocols` | A | `{endpoint,api_key,network_id}` 并发探测三协议；恒 200 |
| `GET /admin/api/networks` | A | 出站代理清单，含 `provider_count` |
| `POST /admin/api/networks` | A | `name,proxy_url`；支持 http/https/socks5/socks5h；重名 409 |
| `PATCH /admin/api/networks/{id}` | A | PATCH 三态，至少一字段 |
| `DELETE /admin/api/networks/{id}` | A | 被引用 provider 由 FK SET NULL 回直连 |

**6.6 凭据 / 上游模型（11）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/providers/{id}/credentials` | A | 凭据列表（掩码） |
| `POST /admin/api/providers/{id}/credentials` | A | `label,api_key,weight,enabled`；同 provider 同时仅一把启用 |
| `PATCH /admin/api/credentials/{id}` | A | 改 label/api_key/weight/enabled；启用走原子切换 |
| `DELETE /admin/api/credentials/{id}` | A | 删除凭据 |
| `GET /admin/api/providers/{id}/models` | A | 模型列表 + 吞吐统计 + 路由引用 |
| `POST /admin/api/providers/{id}/models` | A | 单条建模型；`model_id` 必填；重名 409 |
| `POST /admin/api/providers/{id}/models/discover` | A | 拉上游 `/models`，20s 超时；失败也 200 + status=error |
| `POST /admin/api/providers/{id}/models/import` | A | 批量 upsert，按 `(provider_id,model_id)` 幂等 |
| `PATCH /admin/api/models/{id}` | A | 改模型配置；已有历史用量时禁改名（409） |
| `DELETE /admin/api/models/{id}` | A | 非链首自动摘链；链首 409 |
| `POST /admin/api/models/{id}/test` | A | 发一次 `max_output_tokens=1` 真实推理；恒 200；60s 上限 |

**6.7 路由与目标链（7）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/route-catalog` | A | 一次取 routes/providers/models/targets + 链统计 |
| `POST /admin/api/routes` | A | `public_name`（不得含 `/`）、`provider_id`、`upstream_model_id`、`enabled`、`failover_enabled`；重名 409 |
| `PATCH /admin/api/routes/{id}` | A | 改公开名/主目标/启用/故障转移；主目标与链首原子对齐 |
| `DELETE /admin/api/routes/{id}` | A | 删除路由 |
| `GET /admin/api/routes/{id}/targets` | A | 有序目标链 |
| `PUT /admin/api/routes/{id}/targets` | A | **整体替换**，最多 64 个，禁止重复 `(provider,model)`；至少 1 个 |
| `PUT /admin/api/routes/{id}/preferred-model` | A | 用 `model_id` 选择优先目标，空字符串恢复自动。开启故障转移时，其余可用目标按原链顺序尝试。 |

**6.8 用量 / 报表（9）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/stats` | U | 按用户收窄；A 可加 `lifetime` |
| `GET /admin/api/usage/by-key` | U | `from,to,limit` |
| `GET /admin/api/usage/by-model` | U | 按上游模型 |
| `GET /admin/api/usage/by-provider` | U | 按 provider |
| `GET /admin/api/usage/by-day` | U | 按本地日，不设 limit |
| `GET /admin/api/usage/by-user` | A | handler 内 `requireAdmin`；全站每用户汇总 |
| `POST /admin/api/usage/prune` | A | handler 内 `requireAdmin`；`keep_days` 默认 `usage_retention_days` |
| `GET /admin/api/usage/history` | U | 分页明细，`limit` 默认 200、上限 1000 |
| `GET /admin/api/usage/history.csv` | U | 流式 CSV，`limit` 上限 1000；导出头 |

**6.9 设置 / 品牌（4）**

| 方法 路径 | 权限 | 作用 / 关键参数 |
|---|---|---|
| `GET /admin/api/settings` | A | 回显生效值（DB 0 回落 config） |
| `PUT /admin/api/settings` | A | 同事务保存模型默认与运行时默认；字段全部 >=1 |
| `GET /admin/api/site` | P | `{site_name,site_logo}`，登录页品牌 |
| `PUT /admin/api/site` | A | 全量覆盖；名称 <=64 rune；LOGO 仅 `data:image/...;base64,...`，解码后 <=256KB |

**计数核对**：7+5+5+6+10+12+6+9+4 = **64**；公开 5（login/session/bootstrap GET/bootstrap POST/site GET）；普通用户 16。

---

## 7. 认证、权限与安全

### 7.1 角色与权限模型

- 角色仅 `admin` / `user`（`internal/store/user_dao.go:52-53`），无 Casbin/动态策略；状态 `active` / `disabled`。
- 普通用户可访问的管理端点由**精确路由白名单**决定（`internal/access/access.go`），默认 fail-closed；管理员在 `AdminGateGuard` 直接放行；空 ID 一律拒绝，不当管理员（防止空身份被 `IsAdmin()` 误判）。
- 管理员不能调用数据面：`internal/auth/auth.go:138` 按归属用户 role 拒绝 `admin_cannot_call_model`。

### 7.2 会话 / JWT

| 项 | 值 |
|---|---|
| 算法 | HS256 JWT |
| 默认 TTL | 8h |
| Cookie | `rosetta_session`，Path=/admin，HttpOnly，SameSite=Strict |
| Secure | `public_origin` 为 https 时启用 |
| Bearer | 也接受 `Authorization: Bearer <jwt>` |
| 栅栏 | `auth_version`：改密/禁用/改角色/登出 bump 后旧 token 全部失效 |
| 会话密钥 | `ROSETTA_GW_SESSION_SECRET`（>=32 字符优先）或 `session_secret` 文件 |

### 7.3 Bootstrap

- users 表为空时启动创建 `admin`（空 `password_hash`）；`GET /admin/api/bootstrap` 报 `needs_setup`。
- `POST /admin/api/bootstrap` 条件 UPDATE（`AND password_hash=''`）+ 同事务写 `bootstrap_completed`，并签发会话；`AuditOnly` 记录成功与失败；完成后再次 POST 返回 409。

### 7.4 CSRF 三重防线

管理写请求强制 `Content-Type: application/json`（`application/*+json` 亦接受，`text/plain` 415）；管理面不设 CORS 头（`server.CORS` 仅对非 `/admin` 放行 `*`）；Cookie 鉴权的非安全方法必须同源（`httpx.SameOrigin`，看 Origin/Sec-Fetch-Site），登录与 bootstrap 也做同源判定；另加 Cookie `SameSite=Strict`。

### 7.5 可信代理与客户端 IP

- `trusted_proxy_cidrs` 校验/去重为 `netip.Prefix`；`server.WithTrustedProxies` 仅当直接对端命中时才解析 `Forwarded`/`X-Forwarded-For` 并回写 `RemoteAddr`。
- `auth.peerHost`、限速、审计共用该结果；不能仅靠伪造头绕过 IP 白名单。

### 7.6 口令、密钥与加密

| 项 | 实现 |
|---|---|
| 用户口令 | PBKDF2-SHA256 210k 迭代、16B 盐、32B 输出；恒定时间比较；强度 >=8 且至少两类字符 |
| API key | `sk-gw-` + 32B base64url；库存 SHA-256 hex（`key_hash`）与可选 AES-256-GCM 密文（`key_enc`）；`key_prefix` 前 11 字符+`...` |
| key 查找 | `KeysByHash` map O(1)；无逐 key 常量时间比较（高熵随机 key，设计明确不做） |
| 加密 | AES-256-GCM，nonce 前置；主密钥来自 `ROSETTA_GW_MASTER_KEY` 或 `master.key`（32B random base64url，0600，原子写），SHA-256 派生 |
| 弱主密钥 | <32 字符 WARN；`require_strong_master_key=true` 时拒绝启动 |

### 7.7 脱敏、审计与安全头

- 管理面错误不回显底层 SQL/路径（`writeServerError`）。
- 审计表 `audit_log(id,ts,actor,remote,method,path,status,fields)`：只记**请求体顶层字段名**（排序逗号分隔），不记值；`actor` 取会话用户名，匿名入口为 `anonymous`；`remote` 取可信代理解析后的客户端 IP。仅管理写方法（POST/PATCH/PUT/DELETE）留痕；`POST /bootstrap` 由 `AuditOnly` 记录成功与失败；`keep_days` 以 `name=value` 白名单进审计；审计写失败只 WARN。
- 审计保留：`PruneAuditLog` 按行数保留最新 N 条，`audit_log_keep_rows=0/-1` 表示永久。
- `/admin` 安全头：CSP（`default-src 'self'` 等）、`X-Frame-Options: DENY`、`nosniff`、`no-referrer`、`Cache-Control: no-store`；请求体大小限制与 panic recovery 全局生效。

---

## 8. 上游配置与管理

### 8.1 provider

| 字段 | 说明 |
|---|---|
| `endpoint` | 上游基址 |
| `protocol` | `chat` / `response` / `anthropic`（含旧名归一）；`auto` 由探测决定 |
| `enabled` | 禁用后不参与路由 |
| `timeout_ms` | 0=全局默认；上限 24h |
| `max_retries` | 传给 SDK，主要非对话请求 |
| `network_id` | 空=直连（`store.NetworkDirectID`） |
| `slug` | 系统生成、唯一、不可改 |

### 8.2 凭据

- `provider_credentials` 存 AES-GCM 密文；`status`（healthy/disabled 等）与 `cooldown_until`；`weight`。
- 同一 provider **同时最多一把 enabled**（`EnableExclusiveCredential` 原子切换）；池在请求失败时 `MarkCredentialCooldown` 写入冷却（内存 + 库），重建后保留。
- 列表只回掩码；明文仅在创建响应与 `GET /{id}/secret` 回读。

### 8.3 模型发现 / 协议探测 / 单模型测试

| 能力 | 行为 |
|---|---|
| 模型发现 | `POST /admin/api/providers/{id}/models/discover` 用 provider 凭据拉 `/models`；SDK 负责 `/v1/models`→`/models` 的 404/410 回退；20s 超时、禁止重定向（`upstream.go:1188-1250`） |
| 导入 | `POST .../models/import` 按 `(provider_id,model_id)` 幂等 upsert；可带 capacity/effort/supports_thinking/dialect。冲突时 `display_name/context_window/max_output_tokens = excluded.*`（导入项为空会写成 NULL/默认值，**会覆盖**手工配置）；`supports_thinking = COALESCE(excluded, existing)`；`effort_levels = COALESCE(existing, excluded)`（依据 `internal/store/model_dao.go:502-507`） |
| 协议探测 | `POST /admin/api/providers/probe-protocols` 并发试 `/chat/completions`、`/responses`、`/messages`；判据“非 404/405 即存在”；单条 10s、总 15s；请求体固定 `{}`；恒 200（`admin/provider_probe.go:39-61,99-170`） |
| 单模型测试 | `POST /admin/api/models/{id}/test` 按配置的协议发最小推理请求 |
| 单模型协议实测 | `POST /admin/api/models/{id}/protocols/test` 并行测试已保存的连接，各用自己的地址，统一使用模型选择的 Key（未选择则用提供商默认 Key）。尚未配置连接时在原地址尝试三个协议。测试可能消耗上游额度，不写网关用户用量，不更改配置 |

同一个提供商可保存多条协议连接，每条独立配置协议与基础地址；数组顺序即优先级，第一条是默认连接。API Key 不再属于连接，而是提供商级通用 Key 列表：提供商可指定默认 Key（未指定时取最早添加的可用 Key），模型可选继承默认 Key 或固定一把（`credential_id`）。模型可继承默认连接或固定选一条协议连接（`connection_protocol`），请求不会自动改用其他协议。已使用的协议连接不能删除，须先切换相应模型。旧模型级 `protocol`、`endpoint` 覆盖保留，直到手动切换。模型发现仍用默认连接；模型探测不改配置。

失败按 HTTP 状态给 `hint`：401 换 key、403 开权限、402 上游账户余额不足（给上游账号充值或更换凭据；这是上游厂商额度，网关本身无计费/余额）、429 限流、5xx 上游故障。

### 8.4 路由配置

- `public_name` 唯一且不得含 `/`（保留 `provider/model` 直连命名空间）；`enabled` 控制公开可见；`failover_enabled` 开关。
- 目标链按 `position` 升序；`route_targets` 唯一约束 `(route_id,provider_id,upstream_model_id)`，最多 64；主目标列与链首原子同步；删除链首会被 409 拒绝。

---

## 9. 数据存储与生命周期

### 9.1 schema v3

版本常量 `currentSchemaVersion = 3`（`store/schema.go:24`）。空库建 canonical DDL；v2 库自动 `migrateV2toV3`；其余版本拒绝启动。

### 9.2 关键表

| 表 | 用途 |
|---|---|
| `networks` | 出站代理共享清单 |
| `providers` | 上游 |
| `provider_credentials` | 凭据密文、冷却、权重 |
| `upstream_models` | 上游模型配置 |
| `groups` / `user_group_models` | 分组与模型可见性白名单 |
| `users` | 用户、配额、`auth_version` |
| `access_keys` | key、配额、限速、白名单、组覆盖 |
| `routes` / `route_targets` | 公开路由与有序目标链 |
| `usage_records` | 请求明细 |
| `usage_daily_rollups` | 日归档聚合 |
| `usage_totals` / `user_usage_totals` | 终身累计 |
| `app_settings` | 热改设置与品牌 |
| `audit_log` | 审计 |
| `quota_reservation_leases` | 终身配额预占租约 |
| `access_key_daily_usage` | 每日额度分桶 |
| `daily_quota_reservations` | 每日额度预占租约 |

### 9.3 配额租约与每日额度

终身配额：`access_keys.reserved_tokens` / `users.reserved_tokens`，判定 `used+reserved+est<=quota`；崩溃恢复在启动及周期 sweep 中清零并关闭 `quota_reservation_leases`。每日额度：`access_key_daily_usage(access_key_id,day,requests,tokens)` 按本地日分桶；`ReserveDailyQuota` 用单条条件 UPDATE 原子判定+占用；`daily_quota_reservations` 记录租约，`Settle/Release/Start` 校正或退回，过期由 `SweepExpiredDailyQuota` 回收；请求数不因结算回退（除非未打到上游的 Release）。

### 9.4 rollup 与 UsageSource

- `usage_daily_rollups` 主键 `(day,user_id,access_key_id,public_model,upstream_model,provider_id,ingress_protocol,stream)`，保存请求/成功/错误、token 细分、ttfb、成功样本与生成耗时。
- `UsageSource` 合并明细与归档，剪枝后报表数字不缩水。

### 9.5 v2→v3 迁移

先把 billing 数据导出为 CSV 到 `<db>.pre-v3-export-<ms>/`（内存库跳过）→ 归一化 `cost_pending` → 关外键后删 `balance_*` 表与各价格/余额/费用列 → 必要时按 canonical DDL 重建表 → 恢复触发器并做 `foreign_key_check` → 同事务写 `user_version=3`。

### 9.6 归档剪枝与 `cmd/dbcompact`

| 工具 | 行为 |
|---|---|
| 定时归档 | 明细先聚合进 `usage_daily_rollups` 再删，单轮最多 20000 行；终身累计不动 |
| 手动归档 | `POST /admin/api/usage/prune`，`keep_days` 默认配置值 |
| `cmd/dbcompact` | `-src/-dst` 重建为当前 schema；删多余表/列；`-dry-run` 只报告；`-force` 覆盖；`-no-vacuum`；`-allow-wal`；复制时关外键、停用触发器、按依赖顺序复制、校验行数/integrity/FK，最后 VACUUM 并转 DELETE journal |

### 9.7 备份注意

WAL 模式，`synchronous=NORMAL`；需连同 `-wal/-shm` 或停机/`VACUUM INTO` 快照。`master.key` 与 `session_secret` 必须与库一起备份，否则凭据不可解、会话全失效。

---

## 10. 前端

技术栈（`web/package.json`）：**React 19**、`react-router-dom` 7（hash router）、HeroUI 3.2、Recharts 3、Vite 8、TypeScript。

### 10.1 路由总表

`web/src/router.tsx` 包含 13 个页面与 5 个重定向条目。

| # | path | 组件 | 标题 | 可见性 | loader/守卫 | 主要功能 |
|---|---|---|---|---|---|---|
| 1 | `/login` | `Login` | 登录 | 公开 | `loginLoader` | 登录/首次设密/离线/降级四态 |
| 2 | `/` (index) | `Overview` | 总览 | 登录 | `authedLoader(false)` | 接入地址、按角色显示常用任务、调用指标与趋势 |
| 3 | `/history` | `UsageStats`（宽布局） | 调用日志 | 登录 | `authedLoader(false)` | 明细表、筛选、分页、CSV、错误抽屉 |
| 4 | `/usage` | `UsageStats` | 用量统计 | 登录 | `authedLoader(false)` | 按上游/模型/用户/密钥汇总 |
| 5 | `/models` | `Models` | 可用模型 | 登录 | `authedLoader(false)` | 可用模型清单、搜索、复制 |
| 6 | `/keys` | `AccessControl` | API 密钥 | 登录 | `authedLoader(false)` | 密钥增删改查、复制、导入、限额 |
| 7 | `/users` | `AccessControl` | 用户与权限 | 管理员 | `authedLoader(true)` | 用户管理、分组与模型白名单 |
| 8 | `/providers` | `Providers` | 上游服务 | 管理员 | `providersLoader` | 上游列表、启停、删除、新建 |
| 9 | `/providers/:id` | `ProviderDetail` | 上游详情 | 管理员 | `authedLoader(true)` | 概览、凭据、模型、探测 |
| 10 | `/routes` | `Routes` | 模型路由 | 管理员 | `authedLoader(true)` | 公开名 → 目标链、故障转移、按模型查看调用 |
| 11 | `/networks` | `Networks` | 代理 | 管理员 | `networksLoader` | 共享代理增删改查 |
| 12 | `/settings` | `Settings` | 设置 | 管理员 | `authedLoader(true)` | 站点/模型默认/运行时/归档 |
| 13 | `/account` | `AccountSettings` | 账号设置 | 登录 | `authedLoader(false)` | 配额展示、自助改密 |
| 14 | `/health` | — | — | — | 重定向 | `Navigate to="/models"` |
| 15 | `/wallet` | — | — | — | 重定向 | `Navigate to="/account"`（旧地址） |
| 16 | `/profile` | — | — | — | 重定向 | `Navigate to="/account"` |
| 17 | `*` | — | — | — | 重定向 | `Navigate to="/"` |
| 18 | `/connections` | — | — | — | 重定向 | `/history` |

`/settings?tab=password` 跳到 `/account`，`/users?tab=keys` 跳到 `/keys`。管理员从「网关配置」管理上游、模型路由、密钥和用户权限，从账号菜单访问网关设置和出站代理。普通用户从「接入网关」进入密钥与模型清单。两种角色都能从「运行观察」打开调用日志和用量统计。宽屏显示侧栏，窄屏使用原生 Popover 导航。

### 10.2 逐页功能

| 页面 | 能做什么 / 交互 |
|---|---|
| 登录 / 引导 | 四态互斥：`offline`（`/session` 失败）、`degraded`（`/session` 成功但 `/bootstrap` 失败，只给重试）、`setup`（`needsSetup` 设密 + 强度校验 + 二次确认）、`login`；品牌区 + 明暗主题 |
| 总览 | 复制 Base URL。管理员可进入上游、模型路由和用户权限，普通用户可管理密钥和复制模型名。调用概况展示请求数、Token 用量、成功率、平均首字延迟和请求结果。切换统计时间范围后可分享 URL，点击图表带绝对 `from/to` 打开调用日志。 |
| 调用日志 | 按视口增删列；状态/模型/密钥/用户筛选（入 URL）；分页 20/50/100；CSV 导出；错误抽屉含失败决策轨迹与原始响应；`from/to` 时间点与「清除」 |
| 用量统计 | 页签：按上游/模型/（管理员）用户/密钥；`days` 1/7/30；截断提示「展示前 N 名 / 共 M」；Token 构成前 8 名贡献条 |
| 可用模型 | 只读清单（按身份收窄）；搜索模型/供应商；`restricted` 提示；复制模型名；管理员「管理路由」链接 |
| 上游服务 | 搜索名称、slug、地址、协议或代理，按凭据状态筛选。点击上游名称进入配置，支持行内启停、删除以及带协议检测的新建流程。 |
| 上游详情 | 概览/Key/模型三面板；多把 Key 可同时启用并可「设为默认」；模型测试、编辑、建路由、删除；模型速度 Top 12 图；模型发现多选导入/手动添加；`?model=` 深链 |
| 路由 | 点击目标为新请求选择优先上游，链顺序保留。支持恢复自动、搜索筛选、编辑目标链和配置故障转移。 |
| 代理 | loader 读清单；表格增删改查；删除说明引用上游回退直连；loader 错误条内重试 |
| 密钥 | Base URL 复制；普通用户可新建，管理员不显示创建按钮；列表限制胶囊/用量配额/有效期；复制完整密钥；导入客户端；新建/编辑弹窗（模型白名单、有效期、IP、分组覆盖、配额、限额方式四选一） |
| 用户与分组 | 用户表与安全前置（不能禁/删自己、未设密码不能升管理员）；新建/编辑/重置密码；分组表与白名单编辑；有绑定成员时前端阻止删除 |
| 账号 | Token 配额展示（进入拉 `api.stats()`，失败回落 `/me`）；自助改密后清 token 跳登录 |
| 设置 | 页签：站点（名称/LOGO，≤256KB，共享 branding store）、模型默认（128K/64K 推荐）、运行时（三组看门狗/故障转移，只读总预算）、用量归档（prune 结果） |

### 10.3 交互组件

`DataTable` 提供工具栏、加载骨架、错误与重试、空态操作和横向滚动。业务弹窗、抽屉和通知复用 HeroUI，图表使用 Recharts 与主题令牌。顶栏可切换雾蓝与暖砂，配色和明暗模式分别记忆。总览的时间范围和图表指标、用量与日志的时间范围和分页规格也可记忆。

### 10.4 权限可见性

| 层级 | 规则 |
|---|---|
| 路由级 | 管理员专属：`/users`、`/providers`、`/providers/:id`、`/routes`、`/networks`、`/settings`；由 loader 首次渲染前拦截 |
| 普通用户路由 | `/`、`/history`、`/usage`、`/models`、`/keys`、`/account` |
| 页内裁剪 | Usage「按用户」页签、History 上游/用户列与实际模型、Keys 配额/限额/分组覆盖、Models 管理路由链接、Settings/AccessControl 页签按角色分支 |
| 安全边界 | 前端隐藏只是 UI 层；后端 `requireAdmin`、`DenyAdminKeyCreate`、`guardNoLoosening`、`usage/by-user` 403 兜底 |

### 10.5 请求层

`auth` 存 token（`sessionStorage` 键 `rosetta_gw_admin_token`）；`request()` 统一加 `Authorization: Bearer`；`publicPost` 用于 `/login`、`/bootstrap`，不继承 401 处理。`session` 内存 store 含 `me`、`needsSetup`、`setupUsername`、`backendReady`、`bootstrapCheckFailed`、`checked`；`loadSession()` 依次 `/session` → `/bootstrap` → `/me`，三步错误隔离。非 2xx 抛 `ApiFail(status, message)`，解析 `{"error":{"message":...}}`；401 统一清 token、置空 `me`，由 `AppRoot` watcher 跳登录。网络/超时（`AbortSignal.timeout`，默认 30s，探测/导出/测试更长）抛 `ApiFail(0)`。写操作 `mutate()` 只发请求（服务端 AutoReload 负责重建）。`download()` 用 fetch 带 Authorization，解析 `Content-Disposition`、`X-Export-Total`、`X-Export-Truncated`。

### 10.6 状态与实时性

总览页每 30s 静默刷新一次（「全部」区间 120s；仅页面可见时；切回标签页立即补一次），
其余页面仍是「进入时拉取 + 手动刷新」，避免日志翻页或读数被自动重置。
写后按需重载自身数据。`ensureSession()` 模块级 Promise 只探测一次；401 watcher 处理运行中掉登录。
品牌 `ui/branding.ts` 全局 store，登录页与侧栏共享一次 `GET /site`。
请求竞态：Overview/Usage 用 `RequestGeneration`，History 递增序号，ProviderDetail 比对 id，Routes 链请求序号。

---

## 11. 配置项与默认值

### 11.1 运行时可配项（`app_settings`，热更新）

| 键 | 默认值 | 说明 |
|---|---|---|
| `default_context_window` | 131072（128K） | 模型缺失容量时回落 |
| `default_max_output_tokens` | 65536（64K） | 同上 |
| `upstream_timeout_ms` | 300000 | 非流式整体超时 |
| `stream_idle_timeout_ms` | 120000 | 流式空闲看门狗 |
| `stream_first_token_timeout_ms` | 60000 | 首字看门狗 |
| `failover_max_targets` | 3 | attempt 预算 |
| `failover_failure_threshold` | 3 | 目标熔断阈值 |
| `site_branding` | — | 名称 + LOGO |
| `bootstrap_completed` | — | 引导完成标记 |
| `config_bootstrap_completed` | — | 配置文件导入完成标记 |

### 11.2 进程级配置（`config.json` / 环境变量）

| 字段 | 默认值 | 范围/说明 |
|---|---|---|
| `listen` | `0.0.0.0:8666`（Docker） | 必填 |
| `db_path` | 状态目录 | SQLite 文件 |
| `log_level` / `log_format` | — | 日志 |
| `public_origin` | — | 影响 Secure Cookie 与同源判定 |
| `trusted_proxy_cidrs` | 空 | 可信代理解析 |
| `timezone` | 空（沿用进程/TZ） | 同时设 `TZ` 与 `time.Local` |
| `usage_retention_days` | 30 | 1..3650 |
| `audit_log_keep_rows` | 20000 | 0/-1=永久；1..10000000 |
| `max_request_body_bytes` | 32 MiB | 1..512 MiB |
| `max_concurrent_streams` | 256 | 1..10000 |
| `stream_admission_timeout_ms` | 5000 | 流式并发等待上限 |
| `max_retries` | 2 | SDK 非对话请求 |
| `require_strong_master_key` | false | true 时弱主密钥拒绝启动 |
| `require_tls_for_public_listen` | false | TLS 契约检查 |
| `bootstrap.providers/routes` | — | 首次导入图，可含 `api_key_env` |

### 11.3 热更新机制

所有 `/admin/api` 成功写操作经 `server.AutoReload` 同步重建上游池 + 快照（`runtime.Reloader.Reload`）；失败置 dirty，由 `WatchRetry` 指数退避（30s 起，上限 10min）重试。探测类（`probe-protocols`、`*/test`、`*/discover`）与 bootstrap 不重建；GET 不触发。快照 `RebuildFromDB` 全量读 providers/upstream_models/routes/route_targets/groups/user_group_models/users/access_keys，生成 `Routes`、`KeysByHash`、`UsersByID`、`AllowedModels`；`snapshot.Swap` 原子切换，在途请求继续用旧视图。

---

## 12. 部署与运维

### 12.1 启动装配（`gatewayapp.Run`）

解析 home（`ROSETTA_GW_HOME` 或 exe 目录）→ 读/生成 `config.json` → 应用 timezone（同时设 `TZ` 与 `time.Local`）→ 检查保留端口 → 加载/生成主密钥 → 打开 store（schema/迁移/预占恢复）→ `bootstrapDB` 导入 config 中的 provider/route 图 → 建池与 reloader 首建 → 启动用量 recorder 与 reload retry worker → 首次管理员 bootstrap（建空密码 admin 或校验状态）→ TLS 契约检查 → 加载/生成会话密钥 → `api.BuildHandler` → `Serve`。

### 12.2 优雅关停预算

| 阶段 | 预算 |
|---|---|
| UsagePrune | 5s |
| DailyQuotaSweep | 2s |
| HTTPDrain | 10s |
| UsageDrain | 5s |
| **名义合计** | **22s** |
| 失败路径追加 UsageAbortJoin | 2s |
| 失败路径追加 RuntimeRetryJoin | 2s |
| **上界** | **26s** |
| compose `stop_grace_period` | 27s |

顺序：置 stopping → 停并等待 prune/reconcile → `srv.Shutdown` → 排空用量队列（必要时 abort+join）→ 确认 workers joined 后再关库。依据 `lifecycle/budget.go`。

### 12.3 健康检查

`GET /healthz` 免鉴权，返回 `{status,checks:{database,runtime,bootstrap}}`；任一非 ok 回 503，错误只回稳定 `error_code`。典型码：`database_unavailable`、`runtime_lags_behind_database`、`service_stopping`/`workers_draining`、`bootstrap_failed`（`api/healthz.go:30-56`、`lifecycle/readiness.go:133-176`）。

### 12.4 embed / 静态资源

前端产物经 `//go:embed all:dist` 编进 `webui.StaticFS`；`/admin/` 读 `index.html`（no-cache），`/admin/assets/*` 长缓存 immutable，`/admin/theme-init.js` no-cache；显式路径白名单，其余 404，`/admin/assets/` 本身也被排除以避免目录列表。

### 12.5 Docker

多阶段构建，`CGO_ENABLED=0` 静态二进制，alpine 运行层；非 root（`ROSETTA_GW_UID/GID`，默认 1000）；状态目录 `/data`（config/master.key/session_secret/db 全在此）；默认 `TZ=Asia/Shanghai`、listen `0.0.0.0:8666`；HEALTHCHECK 从 config 解析 listen 端口后 `wget /healthz`。

### 12.6 环境变量与脚本

| 项 | 说明 |
|---|---|
| `ROSETTA_GW_HOME` | 状态根 |
| `ROSETTA_GW_MASTER_KEY` | 主密钥（否则读/生成 `master.key`） |
| `ROSETTA_GW_SESSION_SECRET` | >=32 字符优先于文件 |
| `ROSETTA_GW_UID/GID` | 运行用户 |
| `TZ` | 时区 |
| `scripts/livecheck` | 只读运维工具：真实 key 打真实上游，以响应是否含思考内容/`reasoning_tokens` 验证 `@thinking:off/@effort`；支持 chat/anthropic/response、流式、repeat |
| `scripts/authz_probe` | 启动真实二进制（隔离 home、独立端口），验证匿名 401、普通用户访问 admin 403、管理员建 key 403、认领 key 给自己 400、引导窗口关闭、登出会话失效 |

---

## 13. 可观测性

### 13.1 请求 ID 与 trace

每请求生成 16 hex `X-Request-Id`，写入 context 与响应头；入站 `traceparent` 被捕获并提取 `trace_id`（`server/server.go:42-60`、`dataplane/diagnostics.go:174-179`）。

### 13.2 `route_trace`

- 文本格式 `N:provider/model -> outcome[:reason]`。
- provider 名/模型名对 `\`、`;`、provider 的 `/` 做反斜杠转义。
- 记录跳转、跳过（冷却/探针忙）、失败原因与成功（`outcome.go:19-71`）。

### 13.3 diagnostics

`gateway_request_diagnostic` 仅 debug 级别输出；字段包括 request/trace id、鉴权与各阶段耗时（auth/decode/admission/quota/routing/credential select）、请求形状、token/字节、tool 数、上下游 id、网络阶段 DNS/connect/TLS/headers、TTFB、写/flush 耗时、`route_trace`、每次 attempt 的成功/失败归因与 confidence（`diagnostics.go:400-473`）。

### 13.4 日志与健康端点

- 普通访问日志：method/path/status/duration_ms/request_id/remote（`server/server.go:49-64`）。
- 健康检查见 §12.3。
- **无** Prometheus/OpenTelemetry 指标导出端点；诊断是每请求结构化日志，不是聚合指标。

---

## 14. 明确不支持 / 已移除

| 项 | 状态 / 说明 |
|---|---|
| 计费、余额、充值、扣款、价格计算；钱包/账单/充值页 | **已移除**。schema v3 已删除 `balance_*`、`price_*`、`cost_*`、`charge_*` 等列与表；仅保留旧库迁移导出/删除逻辑（`store/schema.go:362-423,590-609`）；CSV 第 11 列 `cost` 写空串仅为兼容旧模板；`/wallet`、`/profile` 仅重定向到 `/account` |
| 全局 token/请求配额；用户级 RPM/TPM；每日额度的用户级/全局级 | 均不存在；RPM/TPM 与每日额度只按 key |
| per-key 并发上限 | 不存在；并发限制只有全局 `max_concurrent_streams` 与流式准入等待；非流式无并发上限 |
| tokens/sec 限速 | 不存在；只有每分钟窗口 RPM/TPM，无令牌桶或秒级速率 |
| 基于 IP 的数据面失败限速 | 不存在；`guard.FailureThrottle` 只用于管理登录/改密 |
| 分组倍率/分组配额/分组限速 | 不存在；分组只做模型可见性白名单 |
| `n>1` 多候选、Chat `top_k`/`logprobs`、输出图片/音频/视频 | 不支持（`n>1` 直接 400） |
| `/v1/embeddings`、`/v1/completions`、`/v1/images/*`、`/v1/audio/*`、`/v1/batches` | 未注册，落 JSON 404 |
| 跨重启/多实例 Responses 续接状态 | 不存在；`previous_response_id` 绑定仅进程内 |
| 多节点集群；Prompt 编排/Agent 框架/RAG/向量库；上游 Responses 会话状态托管 | 不做；单进程 + SQLite 本地文件；`previous_response_id`/`store` 在 chat/anthropic 上游被丢弃，客户端须自带全量历史 |
| 管理面审计日志页面 | 已移除；`/settings` 无「审计日志」「安全」页签 |
