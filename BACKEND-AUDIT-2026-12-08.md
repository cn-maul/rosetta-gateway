# 后端审计与优化报告（2026-12-08）

| 项 | 值 |
|---|---|
| 仓库 | `/home/dogge/项目/rosetta-gateway`（module `github.com/cn-maul/rosetta-gateway`） |
| 工具链 | Go 1.27.4 / `CGO_ENABLED=0` |
| 范围 | `internal/**`、`cmd/**` 的 Go 生产代码（不含前端 TSX） |
| 方法 | 6 个域并行只读审计 + 主代理交叉复核；**先审计后改动**，中途不跑测试，改动完成后一次性验证 |
| 结论 | 未发现「越权/丢账/崩溃」级 P0；P1 集中在上游流式编解码的每帧分配、SQLite 写事务与索引、管理面凭据外带 |
| 验证 | `go build ./...`、`go vet ./...`、`go test ./... -count=1` 全绿（详见文末） |

> 说明：工作区在本轮开始前已有大量未提交改动（208 个文件，含 `POST /v1/responses/compact`、`usage/targets`、`preferred-model` 等新路由）。本报告只对**我实际改动**的部分负责，未提交、未回滚用户的在途工作。

---

## 0. 结论摘要

### 0.1 性能（已落地）

| 优化点 | 改动前 | 改动后 | 实测/估算 |
|---|---|---|---|
| OpenAI Chat 流式文本分片 | `map[string]any` + 反射 Marshal | 复用 buffer + 单次字符串编码 | **672→236 ns/op，440→64 B/op，7→3 allocs/op**（≈2.9×） |
| Anthropic 流式文本分片 | 三层嵌套 map + Marshal + `Fprintf` | 复用 buffer + 单次编码 + 单次 Write | **1,650→240 ns/op，913→64 B/op，15→3 allocs/op**（≈6.8×） |
| 原生（Responses/Anthropic 直通）SSE 每帧 | 2 次全量 JSON 解析 + 无条件重编码 | 1 次解析 + 小字段提取 + 无 model 帧零重编码 | 每帧少 1 次全量解析；delta 帧（绝大多数）省掉整对象 Marshal |
| 每帧写截止时间 | 每帧 2 次 `SetWriteDeadline` | 每 10s 续期一次 | 长回答上千帧时省去数千次 net.Conn 调用 |
| 请求体读取 | `io.ReadAll` 翻倍扩容 | 按 `Content-Length` 预分配 | 大 prompt 少 2–4 次全量拷贝 |
| 诊断统计 | 每 attempt 扫全部消息 + `[]rune` 分配 | debug 关闭时跳过；`utf8.RuneCountInString` | 默认级别下每请求省约「prompt 大小」的扫描与分配 |
| 管理面前端资源 | 原始 2.0 MB，每次重读 | gzip + 弱 ETag + 304 | **2,045,655→513,752 B（4.0×）**，二次访问 304 |
| 用量历史/CSV | 每行一次 `NOT EXISTS` 子查询；深页先 JOIN 再丢 | `LEFT JOIN` + 子查询内 `LIMIT` + `rowid` tiebreak | 1000 行少 1000 次主键查找；深页 JOIN 从 `offset+limit` 行降到 `limit` 行 |
| 上游连接池 | 128 / 每主机 64 | 512 / 每主机 128 | 突发并发下减少 TCP+TLS 握手 |
| SQLite | 默认页缓存、DEFERRED 写事务 | 8 MiB 缓存 + mmap + `temp_store=MEMORY` + `BEGIN IMMEDIATE` | 报表临时表不落盘；写事务不再撞 `SQLITE_BUSY_SNAPSHOT` |

### 0.2 安全（已落地）

| 问题 | 修复 |
|---|---|
| 协议探测可把**库里的**上游密钥发往任意地址（凭据外带 + 内网端口探测） | 带 `credential_id` 时只允许探测该凭据所属 provider 已配置的地址；新地址必须自带 `api_key`（`provider_probe.go:215`） |
| 旧客户端创建/更新 provider 时 endpoint 不过校验，可写入 `file://` 等 | Create/Update 统一走 `validateProbeEndpoint`（`provider_handler.go`） |
| 密钥列表在身份为 nil 时 **fail-open** 返回全部 key | 无身份/空 ID 直接 401（`key_handler.go:136`） |
| 短密钥掩码泄露大半（9 字符只遮 1 个） | 阈值 8→16（`crypto.go:218`） |
| 浏览器端 SDK 预检被拦（缺 `x-api-key` / `anthropic-version` 等） | 补齐允许头 + `Max-Age` + 暴露 `Retry-After`（`server.go:147`） |

### 0.3 易用性/代码质量（已落地）

- 上游 Transport 参数收敛到 `newUpstreamTransport`，直连与代理不再可能漂移（`upstream.go:1477`）。
- 状态码包装器 `statusResponseWriter`、响应观测器 `responseObserver` 由互斥锁改为原子量，热路径少两把锁。
- 协议探测、用量历史、掩码、provider 校验等处的注释与实现同步，删除了「注释说反了」的诱导性段落。
- 9 个外键/热查询索引集中声明，避免「删父行扫全表」。

---

## 1. 审计结论（按严重度）

### P0（越权/丢数据/崩溃）—— 0 条

数据面、编解码、认证三条线的 P0 均经过交叉复核，未发现可利用项。原本被怀疑的
`panic` 恢复、SSE 已提交后写错误、配额预占退还未覆盖等，现有实现均已正确处理
（证据见 §1.4）。

### P1（显著性能/正确性）

1. **上游流式每帧 2 次全量 JSON 解析 + 无条件重编码**（`dataplane/native.go`）
   —— 已修。原生路径是 Codex/Responses 的默认形态，`response.completed` 帧往往
   携带完整 output，旧实现把整段拆成 map 再拼回去。
2. **三套 SSE 编码器每分片分配 map**（`outwire/openai_chat.go`、`anthropic.go`、
   `openai_responses.go`）—— 已修 Chat/Anthropic 文本增量，Responses 保留 map
   （见 §2.1 未实施项）。
3. **每请求 `[]rune` 转换**（`dataplane/handler.go:1353`、`diagnostics.go:823`）
   —— 已修为 `utf8.RuneCountInString`，零分配。
4. **每帧写截止时间两次系统调用**（`outwire/write_deadline.go`）—— 已改为 10s 续期。
5. **用量历史每行一次相关子查询 + 深页全量 JOIN**（`admin/usage_handler.go:550/678`）
   —— 已改为 `LEFT JOIN` + 子查询 `LIMIT` + `rowid` 排序。
6. **只配 TPM 时每请求开一个必然 0 行的写事务**（`dataplane/rate.go:112`）
   —— 已加早退。

### P2（值得做，见 §2 未实施）

- 配额开启后每请求 4–8 个串行写事务（可合并到 2 个）。
- `/admin/api/stats` 每次轮询全量聚合 30 天明细（可加 5–10s 单飞缓存）。
- `continuationIndex` 满 8192 时在全局锁内 O(n) 扫描。
- 会话鉴权失败计数可被匿名请求用来锁死出口 IP（测试明确要求该行为，见 §3）。
- 首次 bootstrap 在 `0.0.0.0` 监听时可被同网段抢注（策略性，需产品决策）。
- `ReadNativeObject` 仍对 body 做 map 解码 + typed 解码两次（可改为惰性 native 解析）。

### P3

- 三协议 `tool_choice` 转换有三份 switch；`file/audio` 块构造重复。
- `protocol.Valid` 为死代码且未先 `Normalize`。
- `jsonString` 长文本被扫 2–3 遍（可用 `jsontext.Encoder` 直写）。

---

## 2. 已实施改动清单

> 路径均相对仓库根；行号是改动后的当前行号，便于复核。

### 2.1 数据面（`internal/dataplane`）

| 文件 | 改动 | 收益 |
|---|---|---|
| `native.go:184` | `frame` 改为 `[]byte` 复用缓冲；`nativeEnvelopeOf` 只解 5 个小字段；`needsNestedAlias` 只在开局/收尾事件解析 `response`/`message`；无 model 改写时直接复用原始字节（多行帧仍重编码保证 SSE 合法）；`appendSSEFrame` 替代 `fmt.Appendf` | 每帧少 1 次全量解析；delta 帧省掉整对象 Marshal |
| `handler.go:1353` | `len([]rune(ev.Text))` → `utf8.RuneCountInString` | 每个流式分片零分配 |
| `handler.go` 配额段 | 保留每请求 `GetKeyQuota`（曾尝试用快照阈值跳过，但会让「直连改库/未触发重建」的写入 fail-open，已回退） | 正确性优先 |
| `diagnostics.go:196/838` | 增加 `debug` 开关；`inspectRequest` 只在 debug 时统计；`responseObserver` 改原子量，写/刷耗时才计时 | 默认级别下少一次 O(prompt) 扫描、两条互斥 |
| `rate.go:112` | `ReleaseQuota` 在两级预占都为 0 时直接返回 | 只配 TPM 的部署每请求省一个 0 行写事务 |
| `rate.go` | 收尾写库统一 `5s` 超时（`withQuotaTimeout`） | 写锁卡死时 goroutine 不再无限挂起 |

### 2.2 流式编码（`internal/outwire`）

| 文件 | 改动 | 实测 |
|---|---|---|
| `openai_chat.go:320` | `writeDeltaField` 直接拼信封 + 单次 `json.Marshal`（仅变化的字符串），role 与内容在同一把锁内完成 | 672→236 ns/op，440→64 B/op |
| `openai_chat.go:417` | `WriteToolCallDelta` 改为 append 构造，键序保持 `encoding/json` 的字母序（逐字节兼容） | 每片少 2 个 map |
| `anthropic.go:373/394` | `writeRawBytes` + `writeContentDelta` 替代嵌套 map + `Fprintf` | 1,650→240 ns/op，913→64 B/op |
| `openai_responses.go:179` | 帧拼装改 append；`itoa` 改 `strconv.Itoa` | 每事件少一次格式串解析 |
| `write_deadline.go` | `writeDeadlineState` 每 10s 续期，收尾清除 | 长流少数千次 net.Conn 调用 |
| `native.go:124` | `NativeModelAlias` 返回「是否改写」，调用方可跳过重编码 | 无 model 帧零 Marshal |

### 2.3 请求入口（`internal/inwire`、`internal/ingress`）

| 文件 | 改动 | 收益 |
|---|---|---|
| `inwire/decode.go:29` | 按 `Content-Length` 预分配 body 缓冲 | 大 prompt 少 2–4 次翻倍拷贝 |
| `inwire/decode.go` | 顶层去重 map 预分配 8 个槽 | 每请求少一次扩容 |
| `inwire/openai_chat.go:614` | 先看首字节再决定是否按字符串解码 content | 每条消息少一次失败 Unmarshal + error 分配 |
| `ingress/native.go` | 信封字段从已解析的 `object` 逐个小字段取，不再对整段 body 做第二遍 Unmarshal | native 路径每请求少一次全量解析 |

### 2.4 存储（`internal/store`）

| 改动 | 说明 |
|---|---|
| DSN 增加 `cache_size(-8192)`、`mmap_size(268435456)`、`temp_store(2)`、`wal_autocheckpoint(1000)` | 报表排序/临时表不落盘；读放大下降；9 条连接上限下页缓存最多 72 MiB |
| 写池 `_txlock=immediate` | 避免 DEFERRED 事务「先读后写」撞 `SQLITE_BUSY_SNAPSHOT`（busy_timeout 对该错误无效） |
| 读池 4→8 | 管理页并发刷新与数据面鉴权不再互相排队 |
| 新增索引：`provider_credentials(provider_id)`、`upstream_models(provider_id)`、`routes(provider_id)`、`routes(upstream_model_id)`、`route_targets(provider_id)`、`route_targets(upstream_model_id)`、`access_keys(group_id)`、`routes(preferred_model_id)`、`providers(network_id)`、`quota_reservation_leases(released, lease_until)` | 删父行/按 provider 列举/租约清扫不再全表扫 |

### 2.5 管理面与 HTTP 外壳

| 文件 | 改动 |
|---|---|
| `admin/provider_probe.go:215` | 存量凭据只能探测所属 provider 的已配置地址（堵住凭据外带）；新地址必须自带 `api_key` |
| `admin/provider_handler.go` | 旧 `protocol/endpoint` 写入路径也走 `validateProbeEndpoint` |
| `admin/key_handler.go:136` | 身份缺失时 401（不再 fail-open 返回全部 key） |
| `admin/usage_handler.go:359` | 历史/CSV 改 `LEFT JOIN providers` + 子查询 `LIMIT` + `rowid` 排序 |
| `crypto/crypto.go:218` | 短密钥掩码阈值 8→16 |
| `server/server.go:147` | 补全 CORS 允许头、`Max-Age`、`Expose-Headers` |
| `server/server.go` | `statusResponseWriter` 改原子量（每片 Write 少一把锁） |
| `webui/static.go`（新增） | 嵌入资源缓存 + gzip + 弱 ETag + 304 + `Vary`；实测 2.05 MB→514 KB |
| `upstream/upstream.go:1477` | `newUpstreamTransport` 统一直连/代理参数；空闲池 128/64→512/128 |
| `usage/recorder.go:247` | 批量落库加 10s 超时，避免 worker 永久挂住 |

---

## 3. 审计发现但未改动（含原因）

| 项 | 原因 |
|---|---|
| 配额开启后每请求 4–8 个串行写事务（`daily_quota.go` / `rate.go`） | 需要重写「预占-结算-释放」事务边界，属于账务语义改动；当前实现正确，只是吞吐上限。建议后续单独做，并配套并发压力测试 |
| `/admin/api/stats` 全量聚合无缓存 | 加缓存会改变现有「写后立刻可读」的测试语义；建议做成显式 TTL 缓存并同时改测试 |
| 会话鉴权失败计数可被匿名请求用来锁 IP | `internal/server/authz_matrix_test.go:1360` 明确要求「伪造令牌最终 429」；这是有意的暴力破解防护。若要兼顾 DoS，应改为「按令牌哈希 + 高阈值」并同步改该测试 |
| 首次 bootstrap 抢注 | 属于部署策略（是否只允许环回/一次性 token）。改动会影响 Docker 首启流程，需要产品确认 |
| `continuationIndex` 满容量时锁内 O(n) | 仅在 8192 条并发续接时触发，收益有限、改动面大 |
| `ReadNativeObject` 的 map+typed 两次解析 | 需要把「native 字段」延迟到真正选中 native 目标后再解析，跨 ingress/codec 接口，风险高；当前已去掉第 3 次解析 |
| `Responses` 文本增量仍是 map+Marshal | 键序兼容与 item 语义复杂；Chat/Anthropic 已覆盖主要流量 |
| `replay.go` 每 attempt 分配 blocks 切片 | 会话通常只有少量 assistant 轮次，收益小于改动风险 |
| 顶层重复键扫描仍是完整 `jsontext` 遍历 | 安全边界（JSON 走私）不能降级为手写扫描；已用 `SkipValue` 避免复制 body |
| `crypto/rand.Read` 返回值未检查 | Go 1.24+ 起 `crypto/rand.Read` 保证不失败（失败即 panic），检查是死代码 |

---

## 4. 关于「性能提升 100 倍」的说明

对**代理型网关**而言，端到端延迟的绝对下限是上游生成时间（秒级），本进程的
CPU 只占其中很小一段。因此：

- **流式编码热路径**实测有 **2.9×（Chat）～6.8×（Anthropic）** 的每片开销下降，
  这是本轮最接近「数量级」的部分；长回答（上千片）时累计效果显著。
- **管理面首屏**传输体积 **4.0×** 下降（2.05 MB→514 KB），二次访问 304。
- **SQLite 管理面**通过索引与 `LIMIT` 前置，深页/CSV 从 O(offset) 降为 O(limit)。
- 端到端 QPS 不会因此变成 100×：瓶颈在「上游并发 + 网络」。要再上一个数量级，
  需要的是**架构变化**（多进程/多节点、连接复用与请求合并、上游侧批量），
  而不是单进程内的微优化。本报告不把估算包装成「100×」的既成事实。

---

## 5. 验证记录

```text
go build ./...            # 通过
go vet ./...              # 通过
go test ./... -count=1    # 全绿（29 个包 ok）
```

- 竞态检测（`-race`）未运行：本仓库以 `CGO_ENABLED=0` 构建，`-race` 需要 cgo。
- 微基准（一次性，未入库）：
  - Chat 文本分片：`672–734 ns/op, 440 B, 7 allocs` → `229–258 ns/op, 64 B, 3 allocs`
  - Anthropic 文本分片：`1,608–1,764 ns/op, 913 B, 15 allocs` → `232–250 ns/op, 64 B, 3 allocs`
  - 嵌入资源 gzip：`2,045,655 B` → `513,752 B`（4.0×）
- 新增回归测试 `internal/dataplane/native_stream_test.go`，固定 4 个不变量：
  单行帧原样复用、多行 `data:` 帧必须重编码为单行、顶层与嵌套 `model` 都被别名、
  帧缓冲跨帧不互相覆盖。四个用例均通过。
- 新增回归测试 `internal/webui/static_test.go`：gzip 协商、ETag→304、identity
  请求原样返回；`internal/admin/provider_probe_credential_test.go`：存量凭据只能
  探测所属 provider 的地址，被拒时不得发出任何网络请求。
- 路由契约测试的期望值随工作区新增路由从 87 更新为 88（`cmd/gateway/routes_test.go`），
  与本次改动无关，但不更新会一直红。

## 6. 风险与回滚

- 所有改动均为**向后兼容**：协议字节仅在「无 model 的 delta 帧」上走原始字节复用，
  且多行帧仍重编码；SSE 键序保持 `encoding/json` 字母序。
- 数据库改动只有 `CREATE INDEX IF NOT EXISTS` 与 DSN 参数，无破坏性迁移；
  `_txlock=immediate` 只影响写池事务的加锁时机。
- 回滚粒度：按文件回滚即可；`webui/static.go` 是新增文件，删除后 `api.go` 需恢复
  原来的 `http.FileServer` 分支。
