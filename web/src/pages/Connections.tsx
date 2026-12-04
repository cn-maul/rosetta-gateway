import { forwardRef, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import {
  Button,
  ListBox,
  ListBoxItem,
  Select,
  SelectIndicator,
  SelectPopover,
  SelectTrigger,
  SelectValue,
  Table,
  ToggleButton,
  ToggleButtonGroup,
} from '@heroui/react'
import { Box, KeyRound } from 'lucide-react'
import { api } from '../api'
import { fmtNum, fmtPercent, fmtSec, fmtTimeFull, fmtTokens } from '../fmt'
import type { UsageHistoryEntry } from '../types'
import { BrandMark } from '../ui/BrandMark'
import { DataTable } from '../ui/DataTable'
import { PageHeader } from '../ui/PageHeader'
import { SectionCard } from '../ui/SectionCard'
import { SkeletonBlock } from '../ui/SkeletonBlock'
import { StatStrip } from '../ui/StatStrip'

/**
 * 连接页（/connections）：把调用记录按「Key × 模型」聚合成运维视角的连接，
 * 并用星型拓扑回答「哪些 Key 通过网关调用了哪些模型」。
 *
 * 数据源只有调用历史接口（一次取最新 1000 条），Key / 状态筛选与聚合全部在前端
 * 完成，不新增后端调用；普通用户由后端按调用者收窄结果，前端不再二次过滤。
 */

const RANGES = [
  { hours: 1, label: '近 1 小时' },
  { hours: 24, label: '近 24 小时' },
  { hours: 168, label: '近 7 天' },
] as const

const STATUS_OPTIONS = [
  { key: '', label: '全部状态' },
  { key: 'ok', label: '仅成功' },
  { key: 'failed', label: '仅失败' },
] as const

const HOUR_MS = 3600_000

/** 拓扑两侧列表的展示上限：超出部分只在底部提示数量。 */
const TOP_KEYS = 6
const TOP_MODELS = 8

interface KeyNode {
  id: string
  name: string
  user: string
  count: number
}

interface ModelNode {
  id: string
  publicModel: string
  provider: string
  upstream: string
  count: number
}

/** 8 色连接调色板：每条 Key→模型 连接固定取一色，按调用量顺序循环。 */
const PAIR_COLORS = [
  'oklch(0.72 0.16 340)',
  'oklch(0.78 0.15 75)',
  'oklch(0.70 0.14 300)',
  'oklch(0.74 0.12 190)',
  'oklch(0.72 0.14 145)',
  'oklch(0.70 0.14 25)',
  'oklch(0.70 0.12 250)',
  'oklch(0.78 0.10 110)',
] as const

/** 单条连接最多的渲染条数。 */
const MAX_PAIRS = 24

/** 三次贝塞尔：从 (x1,y1) 水平出发，在 (x2,y2) 水平收束。 */
function bezierPath(x1: number, y1: number, x2: number, y2: number): string {
  const dx = x2 - x1
  return `M ${x1} ${y1} C ${x1 + dx * 0.45} ${y1}, ${x2 - dx * 0.45} ${y2}, ${x2} ${y2}`
}

/** 最近使用：近期给相对时间，久远时退回完整时间（title 始终是完整时间）。 */
function relativeTime(ts: number, now: number): string {
  if (!ts) return '—'
  const diff = Math.max(0, now - ts)
  const minute = 60_000
  if (diff < minute) return '刚刚'
  if (diff < 60 * minute) return `${Math.floor(diff / minute)} 分钟前`
  if (diff < 24 * 60 * minute) return `${Math.floor(diff / (60 * minute))} 小时前`
  if (diff < 30 * 24 * 60 * minute) return `${Math.floor(diff / (24 * 60 * minute))} 天前`
  return fmtTimeFull(ts)
}

function keyTitle(keyName: string, keyId: string, deleted: boolean): string {
  const name = keyName || keyId || '—'
  return deleted ? `已删除 · ${name}` : name
}

function userName(userNameValue: string, userId: string): string {
  return userNameValue || userId || '无归属'
}

function providerTitle(name: string, id: string, deleted: boolean): string {
  const value = name || id || '未知上游'
  return deleted ? `已删除 · ${value}` : value
}

/** 拓扑两侧的节点卡片：图标 + 主/副标题 + 连接颜色圆点 + 调用次数。 */
const TopoNodeCard = forwardRef<
  HTMLDivElement,
  {
    icon: typeof KeyRound
    tone: 'accent' | 'default'
    title: string
    sub: string
    count: number
    colors: string[]
    extra: number
  }
>(function TopoNodeCard({ icon: Icon, tone, title, sub, count, colors, extra }, ref) {
  return (
    <div
      ref={ref}
      className="flex w-[250px] items-center gap-3 rounded-2xl border border-separator bg-surface px-4 py-3.5"
    >
      <span
        className={
          'flex size-9 shrink-0 items-center justify-center rounded-xl ' +
          (tone === 'accent'
            ? 'bg-accent-soft text-accent-soft-foreground'
            : 'bg-default-soft text-muted')
        }
      >
        <Icon className="size-4" aria-hidden="true" />
      </span>
      <span className="flex min-w-0 flex-1 flex-col gap-0.5">
        <span className="flex min-w-0 items-center gap-1.5">
          <span className="truncate text-[12.5px] font-semibold" title={title}>{title}</span>
          {colors.length > 0 ? (
            <span className="flex shrink-0 items-center gap-1">
              {colors.map((color, i) => (
                <span
                  key={i}
                  className="size-1.5 rounded-full"
                  style={{ backgroundColor: color }}
                />
              ))}
              {extra > 0 ? <span className="text-[10px] text-muted">+{extra}</span> : null}
            </span>
          ) : null}
        </span>
        <span className="truncate text-[10.5px] text-muted" title={sub}>{sub}</span>
      </span>
      <span className="shrink-0 rounded-full bg-default-soft px-2 py-0.5 text-[10.5px] tabular-nums text-muted">
        {fmtNum(count)}
      </span>
    </div>
  )
})

interface ConnectionGroup {
  keyId: string
  publicModel: string
  providerId: string
  upstreamModel: string
  keyName: string
  userName: string
  userId: string
  keyDeleted: boolean
  providerName: string
  providerDeleted: boolean
  count: number
  okCount: number
  errorCount: number
  latencySum: number
  latencySamples: number
  ttfbSum: number
  ttfbSamples: number
  tokens: number
  lastTs: number
}

/** 按 (key_id, public_model, provider_id, upstream_model) 聚合；展示名取最近一次调用的固化值。 */
function aggregate(rows: UsageHistoryEntry[]): ConnectionGroup[] {
  const map = new Map<string, ConnectionGroup>()
  for (const h of rows) {
    const id = [h.key_id, h.public_model, h.provider_id, h.upstream_model].join('\u0000')
    let g = map.get(id)
    if (!g) {
      g = {
        keyId: h.key_id,
        publicModel: h.public_model,
        providerId: h.provider_id,
        upstreamModel: h.upstream_model,
        keyName: h.key_name,
        userName: h.user_name,
        userId: h.user_id,
        keyDeleted: h.key_deleted,
        providerName: h.provider_name,
        providerDeleted: h.provider_deleted,
        count: 0,
        okCount: 0,
        errorCount: 0,
        latencySum: 0,
        latencySamples: 0,
        ttfbSum: 0,
        ttfbSamples: 0,
        tokens: 0,
        lastTs: -1,
      }
      map.set(id, g)
    }
    g.count += 1
    if (h.status === 'ok') g.okCount += 1
    else if (h.status === 'error') g.errorCount += 1
    if (h.latency_ms > 0) {
      g.latencySum += h.latency_ms
      g.latencySamples += 1
    }
    if (h.ttfb_ms > 0) {
      g.ttfbSum += h.ttfb_ms
      g.ttfbSamples += 1
    }
    g.tokens += h.total_tokens
    if (h.ts >= g.lastTs) {
      g.lastTs = h.ts
      g.keyName = h.key_name
      g.userName = h.user_name
      g.userId = h.user_id
      g.keyDeleted = h.key_deleted
      g.providerName = h.provider_name
      g.providerDeleted = h.provider_deleted
    }
  }
  return [...map.values()].sort((a, b) => b.count - a.count || b.lastTs - a.lastTs)
}

/** 按真实 DOM 位置算出的连线路径（相对拓扑容器左上角）。 */
interface TopoLeftLink {
  id: string
  d: string
}

interface TopoRightLink {
  id: string
  color: string
  d: string
}

export function Connections() {
  const [rangeHours, setRangeHours] = useState(24)
  const [keyFilter, setKeyFilter] = useState('')
  const [statusFilter, setStatusFilter] = useState('')
  const [records, setRecords] = useState<UsageHistoryEntry[]>([])
  const [total, setTotal] = useState(0)
  const [loading, setLoading] = useState(true)
  const [err, setErr] = useState('')
  const seqRef = useRef(0)

  // 拓扑连线测量：容器、网关与两侧节点都持有 DOM ref，按实际布局画线。
  const topoRef = useRef<HTMLDivElement | null>(null)
  const gatewayRef = useRef<HTMLDivElement | null>(null)
  const keyRefs = useRef(new Map<string, HTMLDivElement>())
  const modelRefs = useRef(new Map<string, HTMLDivElement>())
  const [topoSize, setTopoSize] = useState({ w: 0, h: 0 })
  const [topoLeft, setTopoLeft] = useState<TopoLeftLink[]>([])
  const [topoRight, setTopoRight] = useState<TopoRightLink[]>([])
  const [topoPorts, setTopoPorts] = useState<{ lx: number; ly: number; rx: number; ry: number } | null>(null)

  const load = useCallback(async () => {
    const seq = ++seqRef.current
    setLoading(true)
    setErr('')
    const now = Date.now()
    const span = { from: now - rangeHours * HOUR_MS, to: now }
    try {
      const result = await api.usageHistory(1, 1000, 0, undefined, span)
      if (seq !== seqRef.current) return
      setRecords(result.records)
      setTotal(result.total)
    } catch (e) {
      if (seq !== seqRef.current) return
      if ((e as { status?: number }).status !== 401) {
        setErr('连接数据加载失败：' + (e as Error).message)
      }
    } finally {
      if (seq === seqRef.current) setLoading(false)
    }
  }, [rangeHours])

  useEffect(() => {
    void load()
    return () => {
      ++seqRef.current
    }
  }, [load])

  // Key 下拉的候选来自已加载行，只有本区间出现过的 Key 才值得筛。
  const keyOptions = useMemo(() => {
    const seen = new Map<string, { id: string; label: string }>()
    for (const h of records) {
      if (!h.key_id || seen.has(h.key_id)) continue
      seen.set(h.key_id, {
        id: h.key_id,
        label: keyTitle(h.key_name, h.key_id, h.key_deleted),
      })
    }
    return [...seen.values()].sort((a, b) => a.label.localeCompare(b.label, 'zh-CN'))
  }, [records])

  const filtered = useMemo(
    () =>
      records.filter((h) => {
        if (keyFilter && h.key_id !== keyFilter) return false
        if (statusFilter === 'ok' && h.status !== 'ok') return false
        if (statusFilter === 'failed' && h.status === 'ok') return false
        return true
      }),
    [records, keyFilter, statusFilter],
  )

  const groups = useMemo(() => aggregate(filtered), [filtered])

  // 拓扑左列：按当前筛选后的调用次数聚合 Key，降序。
  const keyNodes = useMemo(() => {
    const map = new Map<string, KeyNode>()
    for (const h of filtered) {
      let node = map.get(h.key_id)
      if (!node) {
        node = {
          id: h.key_id,
          name: keyTitle(h.key_name, h.key_id, h.key_deleted),
          user: userName(h.user_name, h.user_id),
          count: 0,
        }
        map.set(h.key_id, node)
      }
      node.count += 1
    }
    return [...map.values()].sort((a, b) => b.count - a.count)
  }, [filtered])

  // 拓扑右列：按 public_model + provider_id + upstream_model 聚合，降序。
  const modelNodes = useMemo(() => {
    const map = new Map<string, ModelNode>()
    for (const h of filtered) {
      const id = [h.public_model, h.provider_id, h.upstream_model].join('\u0000')
      let node = map.get(id)
      if (!node) {
        node = {
          id,
          publicModel: h.public_model || '—',
          provider: providerTitle(h.provider_name, h.provider_id, h.provider_deleted),
          upstream: h.upstream_model || '实际模型未记录',
          count: 0,
        }
        map.set(id, node)
      }
      node.count += 1
    }
    return [...map.values()].sort((a, b) => b.count - a.count)
  }, [filtered])

  const connectionCount = useMemo(
    () => new Set(filtered.map((h) => h.key_id + '\u0000' + h.public_model)).size,
    [filtered],
  )
  const keyCount = useMemo(() => new Set(filtered.map((h) => h.key_id)).size, [filtered])
  const modelCount = useMemo(() => new Set(filtered.map((h) => h.public_model)).size, [filtered])

  const maxTokens = useMemo(() => groups.reduce((m, g) => Math.max(m, g.tokens), 0), [groups])
  const notice = total > records.length
  const pending = loading && records.length === 0
  const now = Date.now()
  const filteredEmptyText = keyFilter || statusFilter ? '当前筛选下没有连接' : '所选范围没有连接'

  // 星型拓扑：只展示调用量最高的一部分节点，其余以数量提示。
  const rangeLabel = RANGES.find((r) => r.hours === rangeHours)?.label ?? '近 24 小时'
  const shownKeys = useMemo(() => keyNodes.slice(0, TOP_KEYS), [keyNodes])
  const shownModels = useMemo(() => modelNodes.slice(0, TOP_MODELS), [modelNodes])
  const hiddenKeys = keyNodes.length - shownKeys.length
  const hiddenModels = modelNodes.length - shownModels.length

  // 按「Key × 模型」连接对聚合：只保留两侧当前展示的节点，按调用量取前 24 条，
  // 再按顺序循环分配固定颜色。每条连接在左右两侧各画一段贝塞尔。
  const pairs = useMemo(() => {
    const keyIds = new Set(shownKeys.map((n) => n.id))
    const modelIds = new Set(shownModels.map((n) => n.id))
    const map = new Map<string, { keyId: string; modelId: string; count: number }>()
    for (const h of filtered) {
      const modelId = [h.public_model, h.provider_id, h.upstream_model].join('\u0000')
      if (!keyIds.has(h.key_id) || !modelIds.has(modelId)) continue
      const id = h.key_id + '\u0000' + modelId
      const pair = map.get(id)
      if (pair) pair.count += 1
      else map.set(id, { keyId: h.key_id, modelId, count: 1 })
    }
    return [...map.values()]
      .sort((a, b) => b.count - a.count)
      .slice(0, MAX_PAIRS)
      .map((p, i) => ({ ...p, color: PAIR_COLORS[i % PAIR_COLORS.length] }))
  }, [filtered, shownKeys, shownModels])

  // 每张节点卡片标题旁的前 3 个连接颜色，以及超出数量。
  const nodeColors = useMemo(() => {
    const keys = new Map<string, { colors: string[]; total: number }>()
    const models = new Map<string, { colors: string[]; total: number }>()
    const add = (
      map: Map<string, { colors: string[]; total: number }>,
      id: string,
      color: string,
    ) => {
      let entry = map.get(id)
      if (!entry) {
        entry = { colors: [], total: 0 }
        map.set(id, entry)
      }
      entry.total += 1
      if (entry.colors.length < 3) entry.colors.push(color)
    }
    for (const pair of pairs) {
      add(keys, pair.keyId, pair.color)
      add(models, pair.modelId, pair.color)
    }
    return { keys, models }
  }, [pairs])

  // 连线依赖真实 DOM：节点 ref 在提交后、布局阶段测量，容器尺寸变化由
  // ResizeObserver 触发重算；任一 ref 缺失时跳过，保持当前结果而不抛错。
  useLayoutEffect(() => {
    const measure = () => {
      const container = topoRef.current
      const gateway = gatewayRef.current
      if (!container || !gateway) return
      const cr = container.getBoundingClientRect()
      if (cr.width <= 0 || cr.height <= 0) return
      const gr = gateway.getBoundingClientRect()
      const gx1 = gr.left - cr.left
      const gx2 = gr.right - cr.left
      const gTop = gr.top - cr.top
      const gH = gr.height
      // 网关左右各只有一个连接点，位于垂直中线；所有连线汇聚/发散于此。
      const gy = gTop + gH / 2
      // 左段：每个 Key 只有一条物理路径，从卡片右缘中点直连网关左侧连接点。
      const left: TopoLeftLink[] = []
      for (const key of shownKeys) {
        const keyEl = keyRefs.current.get(key.id)
        if (!keyEl) continue
        const kr = keyEl.getBoundingClientRect()
        const kx = kr.right - cr.left
        const ky = kr.top + kr.height / 2 - cr.top
        left.push({ id: key.id, d: bezierPath(kx, ky, gx1, gy) })
      }
      // 右段：网关右侧连接点 → 每个模型卡左缘中点，一条 per pair。
      const right: TopoRightLink[] = []
      for (const pair of pairs) {
        const modelEl = modelRefs.current.get(pair.modelId)
        if (!modelEl) continue
        const mr = modelEl.getBoundingClientRect()
        const mx = mr.left - cr.left
        const my = mr.top + mr.height / 2 - cr.top
        right.push({
          id: pair.keyId + '\u0000' + pair.modelId,
          color: pair.color,
          d: bezierPath(gx2, gy, mx, my),
        })
      }
      setTopoSize({ w: cr.width, h: cr.height })
      setTopoPorts({ lx: gx1, ly: gy, rx: gx2, ry: gy })
      setTopoLeft(left)
      setTopoRight(right)
    }

    measure()
    if (typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(() => measure())
    if (topoRef.current) ro.observe(topoRef.current)
    return () => ro.disconnect()
  }, [pairs, shownKeys])

  const toolbar = (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-2.5">
        <Select
          aria-label="来源 Key"
          className="w-[210px] min-w-[160px] flex-1 basis-[180px]"
          selectedKey={keyFilter}
          onSelectionChange={(key) => setKeyFilter(key === null ? '' : String(key))}
        >
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectPopover>
            <ListBox aria-label="来源 Key">
              <ListBoxItem id="" className="text-muted">全部 Key</ListBoxItem>
              {keyOptions.map((k) => (
                <ListBoxItem key={k.id} id={k.id}>{k.label}</ListBoxItem>
              ))}
            </ListBox>
          </SelectPopover>
        </Select>
        <Select
          aria-label="连接状态"
          className="w-[140px] min-w-[120px] flex-1 basis-[128px]"
          selectedKey={statusFilter}
          onSelectionChange={(key) => setStatusFilter(key === null ? '' : String(key))}
        >
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectPopover>
            <ListBox aria-label="连接状态">
              {STATUS_OPTIONS.map((s) => (
                <ListBoxItem key={s.key} id={s.key}>{s.label}</ListBoxItem>
              ))}
            </ListBox>
          </SelectPopover>
        </Select>
        <Button variant="secondary" size="sm" isDisabled={loading} onPress={() => void load()}>
          刷新
        </Button>
      </div>
      {notice ? (
        <p className="rounded-lg bg-warning-soft px-3.5 py-2 text-xs text-warning-foreground" role="alert">
          仅统计最近 {fmtNum(records.length)} 条调用（共 {fmtNum(total)} 条），更早的记录未计入。请缩小时间范围或增加筛选。
        </p>
      ) : null}
    </div>
  )

  return (
    <>
      <PageHeader
        title="连接"
        sub="哪个 Key 通过网关调用了哪个模型"
        actions={
          <ToggleButtonGroup
            aria-label="时间范围"
            selectionMode="single"
            disallowEmptySelection
            selectedKeys={[String(rangeHours)]}
            onSelectionChange={(keys) => {
              const value = [...keys][0]
              if (value !== undefined) setRangeHours(Number(value))
            }}
          >
            {RANGES.map((r) => (
              <ToggleButton key={r.hours} id={String(r.hours)} size="sm">
                {r.label}
              </ToggleButton>
            ))}
          </ToggleButtonGroup>
        }
      />

      <StatStrip
        ariaLabel="连接概况"
        className="mb-4"
        loading={loading}
        items={[
          { label: '连接数', value: pending ? '—' : fmtNum(connectionCount) },
          { label: '调用次数', value: pending ? '—' : fmtNum(filtered.length) },
          { label: 'Key 数', value: pending ? '—' : fmtNum(keyCount) },
          { label: '模型数', value: pending ? '—' : fmtNum(modelCount) },
        ]}
      />

      <div className="mb-4">
        <SectionCard title="连接拓扑" description="左侧 Key 经同一网关访问右侧模型；颜色区分连接">
          <p className="mb-3 text-[12px] text-muted">
            {fmtNum(keyCount)} 个 Key 正在通过 1 个网关调用 {fmtNum(modelCount)} 个模型 · {rangeLabel}
          </p>
          {loading && records.length === 0 ? (
            <SkeletonBlock className="h-[280px] w-full" />
          ) : (
            <div ref={topoRef} className="relative">
              {/* 桌面端连线：viewBox 等于容器实际像素尺寸，按连接对真实边缘绘制。 */}
              <svg
                className="pointer-events-none absolute inset-0 hidden xl:block"
                width={topoSize.w}
                height={topoSize.h}
                viewBox={`0 0 ${topoSize.w} ${topoSize.h}`}
                aria-hidden="true"
              >
                {topoLeft.map((link) => (
                  <path
                    key={link.id}
                    d={link.d}
                    fill="none"
                    stroke="var(--muted)"
                    strokeWidth={1.8}
                    strokeDasharray="3 5"
                    strokeLinecap="round"
                    strokeOpacity={0.55}
                  />
                ))}
                {topoRight.map((link) => (
                  <path
                    key={link.id}
                    d={link.d}
                    fill="none"
                    stroke={link.color}
                    strokeWidth={2}
                    strokeDasharray="3 5"
                    strokeLinecap="round"
                    strokeOpacity={0.75}
                  />
                ))}
                {topoPorts ? (
                  <g>
                    <circle
                      cx={topoPorts.lx}
                      cy={topoPorts.ly}
                      r={3}
                      fill="var(--surface)"
                      stroke="var(--accent)"
                      strokeWidth={2}
                    />
                    <circle cx={topoPorts.lx} cy={topoPorts.ly} r={1.2} fill="var(--accent)" />
                    <circle
                      cx={topoPorts.rx}
                      cy={topoPorts.ry}
                      r={3}
                      fill="var(--surface)"
                      stroke="var(--accent)"
                      strokeWidth={2}
                    />
                    <circle cx={topoPorts.rx} cy={topoPorts.ry} r={1.2} fill="var(--accent)" />
                  </g>
                ) : null}
              </svg>

              <div className="relative z-10 grid grid-cols-1 items-center gap-6 xl:grid-cols-[minmax(0,1fr)_220px_minmax(0,1fr)]">
                <div className="flex flex-col items-start gap-2">
                  {shownKeys.map((node) => {
                    const info = nodeColors.keys.get(node.id)
                    return (
                      <TopoNodeCard
                        key={node.id}
                        tone="accent"
                        icon={KeyRound}
                        title={node.name}
                        sub={node.user}
                        count={node.count}
                        colors={info?.colors ?? []}
                        extra={info ? info.total - info.colors.length : 0}
                        ref={(el) => {
                          if (el) keyRefs.current.set(node.id, el)
                          else keyRefs.current.delete(node.id)
                        }}
                      />
                    )
                  })}
                  {hiddenKeys > 0 ? (
                    <p className="text-center text-[10.5px] text-muted">+{hiddenKeys} 个未展开</p>
                  ) : null}
                  {keyNodes.length === 0 ? (
                    <div className="text-muted flex w-[250px] items-center justify-center rounded-lg border border-dashed border-separator px-3 py-6 text-[12px]">
                      暂无 Key
                    </div>
                  ) : null}
                </div>

                <div className="flex flex-col items-center gap-2">
                  <span className="text-muted text-sm xl:hidden" aria-hidden="true">↓</span>
                  <div ref={gatewayRef} className="w-[220px] rounded-2xl border border-accent bg-surface px-6 py-5 text-center">
                    <div className="flex justify-center"><BrandMark size={44} /></div>
                    <div className="mt-3 text-[13px] font-semibold">Rosetta 网关</div>
                    <div className="text-[10.5px] text-muted">
                      {typeof window !== 'undefined' && window.location.host ? window.location.host : '本机'}
                    </div>
                    <div className="mt-2 flex items-center justify-center gap-1.5 text-[10.5px] text-muted">
                      <span className="size-1.5 rounded-full bg-success" aria-hidden="true" />
                      运行中
                    </div>
                    <div className="mt-3 text-2xl font-semibold tabular-nums">
                      {fmtNum(filtered.length)}
                    </div>
                    <div className="text-[10.5px] text-muted">区间总调用</div>
                    <div className="mt-1 text-[10px] text-muted">所有连接均经由此网关</div>
                  </div>
                  <span className="text-muted text-sm xl:hidden" aria-hidden="true">↓</span>
                </div>

                <div className="flex flex-col items-start gap-2">
                  {shownModels.map((node) => {
                    const info = nodeColors.models.get(node.id)
                    return (
                      <TopoNodeCard
                        key={node.id}
                        tone="default"
                        icon={Box}
                        title={node.publicModel}
                        sub={node.provider + ' · ' + node.upstream}
                        count={node.count}
                        colors={info?.colors ?? []}
                        extra={info ? info.total - info.colors.length : 0}
                        ref={(el) => {
                          if (el) modelRefs.current.set(node.id, el)
                          else modelRefs.current.delete(node.id)
                        }}
                      />
                    )
                  })}
                  {hiddenModels > 0 ? (
                    <p className="text-center text-[10.5px] text-muted">+{hiddenModels} 个未展开</p>
                  ) : null}
                  {modelNodes.length === 0 ? (
                    <div className="text-muted flex w-[250px] items-center justify-center rounded-lg border border-dashed border-separator px-3 py-6 text-[12px]">
                      暂无模型
                    </div>
                  ) : null}
                </div>
              </div>
            </div>
          )}
        </SectionCard>
      </div>

      <DataTable
        label="连接明细"
        loading={loading}
        error={err}
        hasData={groups.length > 0}
        empty={groups.length === 0}
        emptyText={filteredEmptyText}
        onRetry={() => void load()}
        toolbar={toolbar}
      >
        <Table aria-label="连接明细">
          <Table.ScrollContainer>
            <Table.Content className="min-w-[860px] text-[13px]">
              <Table.Header>
                <Table.Column isRowHeader className="min-w-[150px]">来源 Key</Table.Column>
                <Table.Column className="min-w-[190px]">模型</Table.Column>
                <Table.Column className="whitespace-nowrap">请求数</Table.Column>
                <Table.Column className="whitespace-nowrap">成功率</Table.Column>
                <Table.Column className="min-w-[104px] whitespace-nowrap">平均耗时</Table.Column>
                <Table.Column className="min-w-[118px]">Token</Table.Column>
                <Table.Column className="whitespace-nowrap">最近使用</Table.Column>
              </Table.Header>
              <Table.Body>
                {groups.map((g) => {
                  const denom = g.okCount + g.errorCount
                  const rate = denom > 0 ? g.okCount / denom : null
                  const ttfb = g.ttfbSamples > 0 ? fmtSec(g.ttfbSum / g.ttfbSamples) : '—'
                  const latency = g.latencySamples > 0 ? fmtSec(g.latencySum / g.latencySamples) : '—'
                  const modelSub =
                    providerTitle(g.providerName, g.providerId, g.providerDeleted) +
                    ' · ' +
                    (g.upstreamModel || '实际模型未记录')
                  const id = [g.keyId, g.publicModel, g.providerId, g.upstreamModel].join('\u0000')
                  return (
                    <Table.Row key={id}>
                      <Table.Cell>
                        <span className="flex min-w-0 flex-col">
                          <span className="truncate" title={keyTitle(g.keyName, g.keyId, g.keyDeleted)}>
                            {keyTitle(g.keyName, g.keyId, g.keyDeleted)}
                          </span>
                          <span className="truncate text-[11px] text-muted">
                            {userName(g.userName, g.userId)}
                          </span>
                        </span>
                      </Table.Cell>
                      <Table.Cell>
                        <span className="flex min-w-0 flex-col">
                          <span className="truncate font-mono" title={g.publicModel || '—'}>
                            {g.publicModel || '—'}
                          </span>
                          <span className="truncate text-[11px] text-muted" title={modelSub}>
                            {modelSub}
                          </span>
                        </span>
                      </Table.Cell>
                      <Table.Cell className="tabular-nums">{fmtNum(g.count)}</Table.Cell>
                      <Table.Cell>
                        <span
                          className={
                            'tabular-nums ' +
                            (rate !== null && rate < 0.95 ? 'text-warning' : '')
                          }
                          title={`成功 ${g.okCount} · 失败 ${g.errorCount}`}
                        >
                          {rate === null ? '—' : fmtPercent(rate) + '%'}
                        </span>
                      </Table.Cell>
                      <Table.Cell className="whitespace-nowrap tabular-nums">
                        <span title="首字 / 总耗时">
                          {ttfb}
                          {ttfb !== '—' ? 's' : ''}
                          <span className="text-muted"> / </span>
                          {latency}
                          {latency !== '—' ? 's' : ''}
                        </span>
                      </Table.Cell>
                      <Table.Cell>
                        <span className="flex flex-col">
                          <span className="tabular-nums">{fmtTokens(g.tokens)}</span>
                          <span
                            aria-hidden="true"
                            className="mt-1 h-1 w-full overflow-hidden rounded-full bg-default-soft"
                          >
                            <span
                              className="block h-full rounded-full bg-accent"
                              style={{
                                width: `${maxTokens > 0 ? Math.min(100, (g.tokens / maxTokens) * 100) : 0}%`,
                              }}
                            />
                          </span>
                        </span>
                      </Table.Cell>
                      <Table.Cell className="whitespace-nowrap">
                        <span title={fmtTimeFull(g.lastTs)}>{relativeTime(g.lastTs, now)}</span>
                      </Table.Cell>
                    </Table.Row>
                  )
                })}
              </Table.Body>
            </Table.Content>
          </Table.ScrollContainer>
        </Table>
      </DataTable>
    </>
  )
}
