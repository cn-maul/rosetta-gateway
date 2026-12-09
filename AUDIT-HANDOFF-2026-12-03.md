# rosetta-gateway 全面代码审计 · 交接说明（2026-12-03，第 2 版）

> 本文件是给**新对话**的交接单。上一个会话在"把低档子代理跑起来"这件事上反复踩坑，
> 审计本身**尚未产出任何报告**。新对话请从「四、派活」直接开工，不要重复排查历史问题。
> 本文件是未跟踪文件，审计完成后可直接删除。
>
> 第 2 版变更：low 路由有两条（`rosetta/ds-low` 与 `opencode-go/deepseek-v4.1-flash`），
> 已建两个 agent 定义；opencode 那条**最多同时 2 个**子代理。

---

## 一、用户要求（不要跑偏）

- 对 `/home/dogge/项目/rosetta-gateway` 做**全面代码审计**（Go 93.6k 行 + 前端 98 个 TSX）。
- **主代理只做：分配任务、调度、验收、汇总**。不亲自逐文件读代码、不写分析文档。
- **子代理只用 low 档**，有两条路由可用，都是同一档位：
  - `magpie/rosetta/ds-low`（主用，并发不设硬限制）
  - `magpie/opencode-go/deepseek-v4.1-flash`（备用，**同时最多 2 个**）
- 报告落盘到 `/tmp/rosetta-audit-2026-12-03/`，文件名 `0N-<域>.md`。

## 二、环境事实（已验证，别再试错）

1. **Agent 工具没有模型参数**：只有 `description` / `prompt` / `subagent_type`。
   模型与档位只能来自 agent 类型定义的 frontmatter。
2. **自定义 agent 定义的正确位置是 `~/.zcode/agents/*.md`**
   （不是 `~/.zcode/cli/agents/`，那个目录放的是子代理会话输出；不是项目内 `.zcode/agents/`）。
   已就绪两个文件：
   ```yaml
   # ~/.zcode/agents/audit-flash.md      -> 主用，ds-low
   name: audit-flash
   tools: Read, Bash, Write, TodoWrite
   model: magpie/rosetta/ds-low
   thoughtLevel: low
   permissionMode: bypassPermissions
   maxTurns: 160
   ```
   ```yaml
   # ~/.zcode/agents/audit-flash-oc.md   -> 备用，opencode-go（同时最多 2 个）
   name: audit-flash-oc
   tools: Read, Bash, Write, TodoWrite
   model: magpie/opencode-go/deepseek-v4.1-flash
   thoughtLevel: low
   permissionMode: bypassPermissions
   maxTurns: 160
   ```
3. **子代理档案按"轮"快照**：改完 md 文件，必须**下一轮对话**才生效（同一轮里改文件没用，
   删除重建也没用）。所以定义文件改好后要新起一轮再派活。
4. **子会话的 permissionMode 会持久化到 DB**：若定义里写成 `permissionMode: auto`，
   子会话就是 `{"mode":"auto"}`，而该 build **未实现 auto 模式**，所有工具调用一律报
   `Auto mode is reserved but not implemented yet`，且 resume 该会话也救不回来，只能新建子代理。
   现两个定义都已写 `bypassPermissions`（**尚未实测**，第一次派活请先做 1 个金丝雀确认）。
5. 校验子代理是否真的用了指定模型/权限：查 `~/.zcode/cli/log/zcode-YYYY-MM-DD.jsonl`，
   事件 `model.sdk.stream.completed` 的 `context.modelId`；或查
   `~/.zcode/cli/db/db.sqlite` 的 `session.permission`。
   注意：子代理的**最终报告不会展示给用户**，必须由主代理转述或读文件。
6. `AGENTS.md` 里的 XERJ 索引**对前端已过期**（仍指向已删除的 `.vue`）：子代理一律用
   `rg`/`grep`/`Read`，不要相信指向 `web/src/views/*.vue` 的命中。
7. 仓库当前工作区有用户自己未提交的改动，**不要 git add/commit，不要改动任何产品代码**。

## 三、开场自检（新对话第一件事）

先用 `audit-flash`（ds-low）做金丝雀，确认模型与工具都通：

```
subagent_type: audit-flash
prompt: 用 Read 读取 /home/dogge/项目/rosetta-gateway/go.mod 第一行并原样回复，
        再用 Bash 执行 `wc -l /home/dogge/项目/rosetta-gateway/internal/billing/*.go` 并原样回复。
        不要写文件，最多 3 次工具调用。
```

- 回复里有 module 名与行数 → 环境正常。
- 再对 `audit-flash-oc` 重复一次同样的金丝雀（它决定备用通道是否可用）。
- 若报 `Auto mode ... not implemented` → `permissionMode` 没生效：检查对应 md，
  改完**结束本轮**，下一轮再试。
- 若 opencode 报 429 → 它只能 1 个并发，改为串行使用，或把该域整体挪到 `audit-flash`。

## 四、派活（8 个域 + 调度矩阵）

统一写作要求（每个 prompt 都要带）：

> 只读；禁止修改仓库文件；禁止 git 写操作；禁止跑长时间测试/构建/装依赖；
> 每条发现必须给 `file:line` + 代码证据，无法从源码确认的不写；
> 分级 P0（越权/错账/丢数据/线上崩溃）> P1 > P2 > P3（P3 最多 3 条）；
> 报告末尾列「已核查未发现问题」与「未覆盖部分」；
> 回复只给：报告路径、P0/P1 数量、10 行以内要点，不要贴整份报告。

八个域、报告路径、指派通道：

| # | 域 | 报告 | 子代理类型 |
|---|---|---|---|
| 1 | 数据面核心 | `01-dataplane.md` | `audit-flash` |
| 2 | 协议编解码 | `02-protocol.md` | `audit-flash` |
| 3 | 上游与路由 | `03-upstream.md` | `audit-flash` |
| 4 | 计费与用量 | `04-billing.md` | `audit-flash` |
| 5 | 存储层 | `05-store.md` | `audit-flash-oc`（第 1 批，2 个之一） |
| 6 | 认证鉴权与管理面 | `06-auth.md` | `audit-flash` |
| 7 | HTTP 外壳与配置 | `07-http.md` | `audit-flash-oc`（第 2 批，2 个之一） |
| 8 | 前端 | `08-web.md` | `audit-flash-oc`（第 1 批，2 个之一） |

调度规则：
- `audit-flash`（ds-low）：1/2/3/4/6 五个**一次齐发**。
- `audit-flash-oc`：**同时最多 2 个**。第 1 批 `05-store` + `08-web`；这两个回来后再起
  第 2 批 `07-http`（若还有别域失败重跑，也走这个通道，但同样不超过 2 个）。
- 任何子代理 429 / 失败：先 `SendMessage` 原地续跑一次；仍失败就换另一条通道新建子代理，
  并把失败原因记在汇总里（不要静默丢弃）。

各域范围与重点：

1. **数据面核心**：`internal/dataplane`（5545 行，handler.go 1985）、`internal/protocol`、
   `internal/dialect`。重点：分发主循环、流式 flush、超时与 context 取消、背压与缓冲增长、
   半关闭、panic 恢复、并发共享状态、重试幂等边界、方言差异。
2. **协议编解码**：`internal/inwire`（5587 行）、`internal/outwire`（5876 行）。
   重点：三格式互转字段保真（tool_calls、finish_reason、usage、cache token、reasoning 块、
   多模态）、SSE 分片边界、半截 JSON、错误映射、默认值语义、token 口径。
3. **上游与路由**：`internal/upstream`（4009 行）、`routing`、`guard`、`ratelimit`、
   `lifecycle`、`snapshot`。重点：Transport 复用、超时分层、非幂等请求重放、故障转移、
   限流计数并发、熔断隔离、快照一致性、goroutine/timer 泄漏、连接池耗尽。
4. **计费与用量**：`internal/billing`、`internal/usage`（recorder.go 1028）、`store` 的
   `usage_dao.go`、`balance_dao.go`、`usage_archive*`、`balance_settle*`。
   重点：金额类型与精度、舍入、单位换算、并发扣费与透支、事务隔离与 CAS、补扣/退款幂等、
   flush 重试导致重复计费或丢账、跨表事务边界、负余额判定。
5. **存储层**：`internal/store` 其余（整包 20127 行）、`cmd/dbcompact`。
   重点：SQL 拼接注入、rows/Stmt 泄漏、事务未回滚、循环 defer、sqlite 并发写、迁移幂等、
   索引缺失、压缩任务并发安全、JSON 兼容、级联删除与软删除一致性。
6. **认证鉴权与管理面**：`internal/auth`、`userauth`、`authhttp`、`identity`、`crypto`、
   `access`、`internal/admin`（18288 行）。重点：认证绕过、JWT 校验、API key 熵与比较、
   会话失效、IDOR、权限矩阵、脱敏、管理员二次校验、哈希参数、IV 复用、
   管理接口的 SSRF/注入入口。
7. **HTTP 外壳与配置**：`internal/api`、`httpx`、`ingress`、`server`、`runtime`、
   `gatewayapp`、`config`、`catalog`、`effort`、`delivery`、`webui`、`cmd/gateway` 非测试部分。
   重点：路由→中间件顺序、请求体上限、CORS/CSRF、错误泄露、优雅关闭、配置默认值与校验、
   敏感配置入日志、静态资源路径穿越、embed 一致性。
8. **前端**：`web/src`（98 个 TSX）。重点：XSS、token 存储与日志泄露、错误信息直出、
   请求竞态与陈旧闭包、金额/单位展示错误、重复提交、列表 key、定时器泄漏。

## 五、验收标准（主代理必做）

1. 8 份报告是否都存在且非空；每份必须能对上它声明的范围。
2. **抽验 P0/P1**：随机挑 3–5 条，用 Read 打开对应 `file:line` 核对；
   站不住的直接剔除或降级，并在汇总里注明"已复核 N 条，剔除 M 条"。
3. **交叉复核**：计费↔存储（同一笔扣费的两侧）、鉴权↔HTTP（中间件是否真的挂在路由上）——
   两域结论冲突时，用 SendMessage 追问对应子代理要证据。
4. 汇总时按 **资损 > 越权 > 丢数据 > 崩溃 > 其他** 排修复顺序，只列可执行项。
5. 汇总里必须写明：每个域实际使用的模型、报告文件路径、未覆盖范围、失败/重跑记录。

## 六、当前状态

- 审计子代理：**0 份有效报告**（上一轮 8 个全部失败：6 个 429、3 个因 `auto` 权限模式）。
- agent 定义：已拆分两条通道并修正权限模式，待新会话首轮实测。
- 用户已更换上游；`rosetta/ds-low` 可放开并发，`opencode-go` 通道最多同时 2 个。
- 未改动任何仓库文件；`~/.zcode/cli/config.json` 已还原；项目内 `.zcode/` 已删除。
