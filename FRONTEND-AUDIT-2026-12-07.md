# 前端审计报告（2026-12-07）

> 范围：`web/src`（React 19 + Vite 8 + HeroUI 3）。
> 方法：静态阅读 + 用真实网关实例（临时库）在 1440 / 1280 / 1024 三档宽度、
> 明暗两套主题下截图核对；对关键 GET 接口做了载荷与时延测量。
> 按本轮约定：**中途不跑测试/类型检查**，所有验证留到修改完成后的最后一次。

## 一、结论摘要

1. 视觉层的主要问题集中在**宽表在 1024–1440 宽度下的列压缩**：密钥名、模式、操作按钮被压成一字一行或换行。
2. 信息层有一个真实的数据/可用性缺陷：**`protocol=auto` 的上游在编辑弹窗里连接端点为空白**，导致无法只改名/改超时。
3. 性能层有两个可量化的热点：
   - `fmtNum` 每次调用都构造 `Intl.NumberFormat`（约 25µs/次，缓存后 0.45µs/次，**约 56×**）；
   - 路由页为了「最近 24h 命中」下载最多 **1000 条完整调用记录**（含 `error_detail` / `route_trace`），在繁忙实例上可达 MB 级。
4. 「100 倍」不是端到端可测的单一指标；本轮按**热点路径**兑现：数字格式化约 50×、路由页载荷约 30–100×、重复 GET 去重、页面 chunk 悬停预取。

## 二、视觉与信息问题

| 级别 | 问题 | 位置 | 状态 |
|---|---|---|---|
| P1 | 调用日志「密钥 / 模式」列被压成一字一行；Token 行的 `↑ 1.7K ↓ 814` 在箭头处断行；耗时列无单位 | `web/src/pages/UsageDetail.tsx` | 已修 |
| P1 | 1024 宽度：用户/密钥表操作按钮换行，「删除」被挤到第二行，启停被挤出视口 | `web/src/components/users/UserTables.tsx`、`web/src/components/keys/KeysTable.tsx` | 已修 |
| P1 | 上游详情「超时 / 模型列表重试」被 84px 标签列折成三行 | `web/src/components/provider/ProviderOverviewCard.tsx` | 已修 |
| P1 | 上游编辑：`protocol=auto` 的上游连接端点显示为空占位符，保存报「至少填写一个协议地址」 | `web/src/components/provider/ProviderFormModal.tsx` | 已修 |
| P2 | 代理页单指标仍用 4 列 StatStrip，右侧两格灰底像未加载；标题「代理」与导航「出站代理」不一致 | `web/src/pages/Networks.tsx`、`web/src/router.tsx` | 已修 |
| P2 | 用量趋势堆叠图无图例，颜色无法对应模型 | `web/src/components/usage/UsageStackedChart.tsx` | 已修 |
| P2 | 页面无自动刷新；`docs/FEATURES.md` §10.6 明确写「无轮询/WebSocket」 | `web/src/pages/Overview.tsx` 等 | 已修（总览页 30s 静默刷新） |
| P3 | 设置页「本次保留天数」空输入无提示 | `web/src/pages/Settings.tsx` | 已修 |
| P3 | 分组表「0 把密钥」易被读成成员没有密钥 | `web/src/components/users/UserTables.tsx` | 已修 |
| P3 | 账户页「已用 0 / 不限」的大号 0 视觉突兀 | `web/src/pages/AccountSettings.tsx` | 暂不修 |
| P3 | 设置页三个页签的保存按钮位置/宽度不一致 | `web/src/pages/Settings.tsx` | 暂不修 |

## 三、性能分析

### 3.1 `fmtNum` 每次构造 Intl 格式化器（实测 56×）

`web/src/fmt.ts:17`：

```ts
export function fmtNum(n: number): string {
  return new Intl.NumberFormat('zh-CN').format(n)
}
```

Node 微基准：构造并格式化 2000 次 **25.3µs/次**；复用单例 **0.45µs/次**。
调用日志一屏 20 行、每行 3 个数字就是 60 次构造；200 行分页是 600 次。
图表刻度、Tooltip、StatStrip 还会在每次重绘时重复调用。

**修复**：模块级单例。风险极低，收益约 50×（该路径）。

### 3.2 路由页下载 1000 条完整历史只为算目标徽标

`web/src/pages/Routes.tsx:268` 调 `api.usageHistory(1, 1000, …)`，随后在
`aggregateTargetStats` 里按 `(public_model, provider_id, upstream_model)` 聚合。
每条记录包含 `route_trace`、`error_detail` 等大字段。

- 种子库 24h 约 300 条 → 98.5KB；
- 生产繁忙实例 1000 条可达 1–2MB；
- 且超过 1000 条/24h 后，「已用 N 次」本身**不再准确**（只统计了最新 1000 条）。

**修复（已落地）**：新增 `GET /admin/api/usage/targets?from&to`，SQL 直接
`GROUP BY public_model, provider_id, upstream_model` 返回 `calls/ok/last_ts/last_ok_ts`。
响应预计 <15KB，**载荷约 30–100× 更小**，且统计口径正确。
实现：`internal/admin/usage_target_handler.go`；路由注册在 `internal/api/api.go`；
前端 `web/src/pages/Routes.tsx` 改为与 `route-catalog` 并行请求。

### 3.3 重复 GET 与导航等待

- `get()` 没有 in-flight 去重：React StrictMode 的双 effect、同页多个组件同时拉同一接口都会重复请求。
- 路由页面是动态 import，首次导航要等 chunk 下载 + 解析。

**修复（已落地）**：
- `get()` 增加 in-flight 去重（同 URL 同时只发一条），失败不缓存；
- 侧栏链接 `onMouseEnter` / `onFocus` 预取对应页面 chunk（`web/src/pageLoaders.ts`），点击时通常已经在内存里。

### 3.4 其他（本轮不改）

- 初始包 `heroui` 484KB + `react` 305KB + CSS 494KB。需要单独做组件级拆包/样式裁剪，风险高，留作后续。
- 200 行表格未虚拟化；在 20–100 行/页的默认配置下不是瓶颈。
- 图表库 443KB 已按路由懒加载，未进入登录页首包。

## 四、本轮决策

**修**：
1. `fmtNum` 单例（性能，50× 热点路径）。
2. 路由目标统计聚合端点 + 前端接入（性能 + 正确性，30–100× 载荷）。
3. GET in-flight 去重 + 页面 chunk 悬停预取（导航体感）。
4. `protocol=auto` 上游的编辑保存（避免空白表单导致无法保存）。
5. 用量趋势图例（信息可读性）。
6. 总览页静默自动刷新（30s，仅可见时；同步改 `docs/FEATURES.md` §10.6）。

**暂不修**（记录在案）：
- 账户页大号 0、设置页保存按钮布局（P3 视觉偏好）。
- 初始包体积裁剪（需要独立构建测量与回归）。
- 1024 以下调用日志的上游列横向滚动（可接受降级）。

## 五、验证计划（最后一次）

修改完成后一次性执行：

1. `cd web && npm run typecheck`
2. `cd web && npm test`
3. `cd web && npm run build`
4. `go test ./internal/admin/...`（新端点）
5. 三档宽度截图复核：`/history`、`/keys`、`/users`、`/routes`、`/`、`/usage`
6. 记录 `usage/targets` 与旧 1000 条历史接口的载荷对比。

## 六、未覆盖 / 风险

- 未在真实高基数（>10 万条/24h）实例上压测；聚合端点收益按载荷线性外推。
- 自动刷新只加在总览页；日志/用量页仍按「进入时拉取 + 手动刷新」，避免翻页/阅读被重置。
- `protocol=auto` 修复只保证「不改协议时能保存」；把 auto 迁移成显式 chat/responses/anthropic 需要后端允许 `auto` 连接，留作后续。

## 七、修改与验证结果（最终）

### 已落地修改

| 文件 | 内容 |
|---|---|
| `web/src/fmt.ts` | `Intl.NumberFormat` 改为模块级单例 |
| `internal/admin/usage_target_handler.go`（新增） | `GET /admin/api/usage/targets`，SQL 聚合目标活动 |
| `internal/admin/usage_targets_test.go`（新增） | 聚合口径、失败不推进 `last_ok_ts`、普通用户 403 |
| `internal/api/api.go` | 注册 `/usage/targets` |
| `web/src/api.ts` | `usageTargets()`；GET in-flight 去重 |
| `web/src/types.ts` | `UsageTargetStat` / `UsageTargetsPage` |
| `web/src/pages/Routes.tsx` | 与 `route-catalog` 并行拉聚合，删除 1000 条 history 请求 |
| `web/src/pageLoaders.ts`（新增） | 页面模块工厂 + 路由 chunk 预取 |
| `web/src/router.tsx` / `web/src/ui/Shell.tsx` | 使用上述工厂；侧栏 hover/focus 预取 |
| `web/src/pages/Overview.tsx` | 总览 30s / 120s 静默刷新 + 可见性恢复刷新；在途守卫 |
| `web/src/components/usage/UsageStackedChart.tsx` | 图例（可点击下钻） |
| `web/src/components/provider/ProviderFormModal.tsx` | `auto` 上游只读连接 + 不提交 connections 的保存路径 |
| `web/src/components/UpstreamModelPanel.tsx` | 思考列 112→160px，low/medium/high 同行 |
| `web/src/pages/UsageDetail.tsx` | 列宽/断点/nowrap/耗时单位 |
| `web/src/components/users/UserTables.tsx` | 窄屏收起用量列、操作不换行、分组文案 |
| `web/src/components/keys/KeysTable.tsx` | 窄屏合并归属用户、收起有效期、操作不换行 |
| `web/src/pages/Providers.tsx` | 表格最小宽度 700px，1024 下开关不再被切 |
| `web/src/components/provider/ProviderOverviewCard.tsx` | 标签列 84→112px |
| `web/src/pages/Networks.tsx` / `web/src/router.tsx` | 单指标小卡；标题统一「出站代理」 |
| `web/src/pages/Settings.tsx` | 保留天数留空提示 |
| `docs/FEATURES.md` §10.6 | 同步自动刷新语义 |

### 最终验证（本轮唯一一次）

- `cd web && npm run typecheck`：通过
- `cd web && npm test`：118 / 118 通过
- `cd web && npm run build`：通过
- `npm run sync`：已同步到 `internal/webui/dist`
- `go test ./internal/admin/ -count=1`：通过（含新增 `TestUsageTargets_*`）
- `go test ./internal/webui/ -count=1`：通过
- 运行时实测（种子库，24h）：
  - 旧 `usage/history?limit=1000`：**98,553 B / 3.1 ms**
  - 新 `usage/targets`：**3,517 B / 1.3 ms**（本数据集约 28×；生产 1000 条满载时约 30–100×）
- 自动刷新：总览停留 32s，`/stats` 请求计数 +1（30s 周期生效）
- 三档宽度截图复核：1440 / 1280 / 1024 的调用日志、密钥、用户、上游、路由均无中文字符竖排；1024 密钥/用户表操作区保持一行
- 上游编辑：`auto` 上游弹窗显示只读连接与端点，保存不再要求重填
- 最终二进制冒烟：`/admin/` 返回 200，入口为 `index-Dc9f8Ze3.js`；`/usage/targets` 返回 15 行 / 3,517 B

### 未达成「端到端 100×」的部分

- 初始包仍是 `heroui` 495KB + `react` 312KB + CSS 506KB（gzip 后约 149 + 99 + 51KB）。要继续压缩需要组件级拆包/样式裁剪与独立构建回归，本轮未做。
- 200 行表格未虚拟化；默认 20 行/页，未构成瓶颈。
- 大号 0、设置页按钮布局等 P3 视觉偏好未动。
