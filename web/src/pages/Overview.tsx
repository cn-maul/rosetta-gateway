import { useCallback, useEffect, useId, useRef, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { Alert, Button, ListBox, Select, ToggleButton, ToggleButtonGroup } from '@heroui/react'
import { Area, Bar, CartesianGrid, ComposedChart, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts'
import { ArrowRight, RefreshCw } from 'lucide-react'
import { api, isAdmin } from '../api'
import { RequestGeneration } from '../asyncState'
import { GatewayIntro } from '../components/GatewayIntro'
import { fmtNum, fmtPercent, fmtSec, fmtTokens } from '../fmt'
import { rangeBounds } from '../range'
import type { Stats, UsageGroupEntry } from '../types'
import { bucketForPoint, buildUsageSeries, type UsageBucket } from '../usageSeries'
import { CHART_COLORS, ChartEmpty, ChartTooltipBox, TooltipRow } from '../ui/chart'
import { PageHeader } from '../ui/PageHeader'
import { SectionCard } from '../ui/SectionCard'
import { SkeletonBlock } from '../ui/SkeletonBlock'
import { StatStrip } from '../ui/StatStrip'
import { oneOf, usePersistedState } from '../ui/usePersistedState'

const ranges = [
  { key: '1d', label: '今天', days: 1 },
  { key: '3d', label: '近 3 天', days: 3 },
  { key: '7d', label: '近 7 天', days: 7 },
  { key: '14d', label: '近 14 天', days: 14 },
  { key: '1m', label: '近 1 月', days: 30 },
  { key: '1y', label: '近 1 年', days: 365 },
  { key: 'all', label: '全部', days: 0 },
]
const isRangeKey = oneOf(ranges.map(({ key }) => key))
const defaultRange = ranges[2]

const isMetric = oneOf(['count', 'tokens'] as const)
type Metric = 'count' | 'tokens'

interface PanelResult<Data> {
  data: Data | null
  error: string
}

function panelResult<Data>(result: PromiseSettledResult<Data>, previous: Data | null): PanelResult<Data> {
  if (result.status === 'fulfilled') return { data: result.value, error: '' }
  const error = (result.reason as { status?: number })?.status === 401
    ? ''
    : result.reason instanceof Error ? result.reason.message : '请求失败'
  return { data: previous, error }
}

interface OverviewResult {
  rangeKey: string
  stats: PanelResult<Stats>
  trend: PanelResult<{ records: UsageGroupEntry[]; to: number }>
}

export function Overview() {
  const admin = isAdmin()
  const navigate = useNavigate()
  const [params, setParams] = useSearchParams()
  const [preferredRange, setPreferredRange] = usePersistedState('overview.range', defaultRange.key, isRangeKey)
  const [metric, setMetric] = usePersistedState<Metric>('overview.metric', 'count', isMetric)
  const range = ranges.find(({ key }) => key === (params.get('range') ?? preferredRange)) ?? defaultRange
  const [result, setResult] = useState<OverviewResult | null>(null)
  const [loading, setLoading] = useState(true)
  const request = useRef(new RequestGeneration())
  const activeLoads = useRef(0)

  const load = useCallback(async (silent = false) => {
    // 静默刷新在已有请求在途时直接跳过（慢网关下 30s 到了也别叠请求）；
    // 手动刷新/切区间必须能抢占，否则会停在旧区间的空态上。
    if (silent && activeLoads.current > 0) return
    activeLoads.current += 1
    const generation = request.current.begin()
    if (!silent) setLoading(true)
    try {
      const { from, to } = rangeBounds(range.days)
      const [stats, trend] = await Promise.allSettled([
        api.stats(from, to, admin && range.days === 0),
        api.usageByDay(from, to).then((page) => ({ records: page.records, to })),
      ])
      if (!request.current.isCurrent(generation)) return
      setResult((previous) => {
        const sameRange = previous?.rangeKey === range.key ? previous : null
        // 静默刷新失败时保留上一次成功的数据，不把「网络抖了一下」升级成
        // 每 30s 闪一次的告警条；手动刷新仍照常显示错误。
        const keep = <T,>(r: PromiseSettledResult<T>, old: PanelResult<T> | undefined) =>
          silent && r.status === 'rejected' && old?.data ? old : panelResult(r, old?.data ?? null)
        return {
          rangeKey: range.key,
          stats: keep(stats, sameRange?.stats),
          trend: keep(trend, sameRange?.trend),
        }
      })
    } finally {
      activeLoads.current -= 1
      if (!silent && request.current.isCurrent(generation)) setLoading(false)
    }
  }, [admin, range])

  useEffect(() => {
    setPreferredRange(range.key)
  }, [range.key, setPreferredRange])

  useEffect(() => {
    void load()
    const generation = request.current
    return () => { generation.invalidate() }
  }, [load])

  // 总览是监控页：每 30s 静默刷新一次（「全部」区间查询更重，降到 120s）。
  // 只在这一个页面开轮询；日志/用量页翻页或阅读时不应被自动重置。
  // 切回标签页时立即补一次，避免看到离开前的旧数字。
  useEffect(() => {
    const period = range.days === 0 ? 120_000 : 30_000
    const tick = () => {
      if (document.visibilityState === 'visible') void load(true)
    }
    const id = window.setInterval(tick, period)
    document.addEventListener('visibilitychange', tick)
    return () => {
      window.clearInterval(id)
      document.removeEventListener('visibilitychange', tick)
    }
  }, [load, range.days])

  const current = result?.rangeKey === range.key ? result : null
  const busy = loading || (!current && result !== null)
  const stats = current?.stats.data ?? null
  const trend = current?.trend.data
  const buckets = trend?.records.some((day) => day.count > 0)
    ? buildUsageSeries({
        byDay: trend.records,
        days: range.days,
        firstRecordAt: stats?.lifetime?.first_record_at ?? 0,
        now: trend.to,
      })
    : []

  const openDay = (bucket: UsageBucket) => {
    const search = new URLSearchParams({
      from: String(bucket.startTs),
      to: String(Math.min(bucket.endTs, trend?.to ?? bucket.endTs)),
    })
    void navigate({ pathname: '/history', search: search.toString() })
  }

  return (
    <div className="gateway-overview">
      <PageHeader
        title="总览"
        className=""
        actions={
          <Link to="/history" className="button-highlight inline-flex min-h-10 items-center gap-2 rounded-lg border bg-surface px-3 text-sm font-medium">
            调用日志 <ArrowRight size={16} aria-hidden />
          </Link>
        }
      />
      <GatewayIntro admin={admin} />

      <section aria-labelledby="gateway-traffic-title" className="grid min-w-0 gap-4">
        <header className="flex flex-wrap items-center justify-between gap-3">
          <h2 id="gateway-traffic-title" className="text-xl font-semibold tracking-tight">调用概况</h2>
          <div className="flex items-center gap-2">
            <Select
              aria-label="统计时间范围"
              className="w-32"
              selectedKey={range.key}
              onSelectionChange={(key) => {
                if (typeof key !== 'string' || !isRangeKey(key)) return
                setParams((previous) => {
                  const next = new URLSearchParams(previous)
                  next.set('range', key)
                  return next
                })
              }}
            >
              <Select.Trigger><Select.Value /><Select.Indicator /></Select.Trigger>
              <Select.Popover>
                <ListBox aria-label="统计时间范围选项">
                  {ranges.map(({ key, label }) => <ListBox.Item key={key} id={key} textValue={label}>{label}</ListBox.Item>)}
                </ListBox>
              </Select.Popover>
            </Select>
            <Button size="sm" variant="secondary" isDisabled={busy} onPress={() => void load()}>
              <RefreshCw size={15} aria-hidden /> 刷新
            </Button>
          </div>
        </header>

        {current?.stats.error ? <LoadError message={current.stats.error} stale={stats !== null} /> : null}
        <OverviewMetrics stats={stats} busy={busy} />

        <div className="gateway-traffic-grid">
          <SectionCard
            title="调用趋势"
            actions={
              <ToggleButtonGroup
                aria-label="趋势指标"
                selectionMode="single"
                disallowEmptySelection
                selectedKeys={[metric]}
                onSelectionChange={(keys) => {
                  const [key] = keys
                  const next = isMetric(key)
                  if (next !== null) setMetric(next)
                }}
              >
                <ToggleButton id="count" size="sm">请求</ToggleButton>
                <ToggleButton id="tokens" size="sm">Token</ToggleButton>
              </ToggleButtonGroup>
            }
          >
            {current?.trend.error ? <LoadError message={current.trend.error} stale={current.trend.data !== null} /> : null}
            {buckets.length > 0 ? (
              <TrendChart buckets={buckets} metric={metric} onPick={openDay} />
            ) : busy ? (
              <SkeletonBlock className="h-[240px] w-full" />
            ) : !current?.trend.error || current.trend.data ? (
              <ChartEmpty text="所选时段还没有调用记录" />
            ) : null}
          </SectionCard>

          <SectionCard title="请求结果" actions={stats ? (
            <Link className="tone-secondary tone-strong text-sm font-medium hover:underline" to={{
              pathname: '/history',
              search: new URLSearchParams({
                from: String(stats.requested_from),
                to: String(stats.requested_to),
              }).toString(),
            }}>查看明细</Link>
          ) : undefined}>
            <RequestOutcomes stats={stats} />
          </SectionCard>
        </div>
      </section>
    </div>
  )
}

function LoadError({ message, stale }: { message: string; stale: boolean }) {
  return (
    <Alert status={stale ? 'warning' : 'danger'} className="mb-2">
      <Alert.Content><Alert.Title>{stale ? '保留上次结果 · ' : '加载失败 · '}{message}</Alert.Title></Alert.Content>
    </Alert>
  )
}

function OverviewMetrics({ stats, busy }: { stats: Stats | null; busy: boolean }) {
  const completed = stats ? stats.success_count + stats.error_count : 0
  return (
    <StatStrip
      ariaLabel="调用指标"
      loading={busy}
      items={[
        { label: '请求数', value: stats ? fmtNum(stats.total_requests) : '—', tone: 'primary' },
        { label: 'Token 用量', value: stats ? fmtTokens(stats.total_tokens) : '—', tone: 'secondary' },
        { label: '成功率', value: stats && completed > 0 ? `${fmtPercent(stats.success_count / completed)}%` : '—', tone: 'highlight' },
        { label: '平均首字延迟', value: stats && stats.ttfb_samples > 0 ? `${fmtSec(stats.avg_ttfb_ms)} s` : '—', tone: 'primary' },
      ]}
    />
  )
}

function RequestOutcomes({ stats }: { stats: Stats | null }) {
  const outcomes = [
    { label: '成功', count: stats?.success_count, tone: 'bg-success' },
    { label: '失败', count: stats?.error_count, tone: 'bg-danger' },
    { label: '取消', count: stats?.canceled_count, tone: 'bg-muted' },
  ]
  return (
    <ul className="divide-y divide-separator">
      {outcomes.map(({ label, count, tone }) => (
        <li key={label} className="flex min-h-12 items-center gap-3 text-sm">
          <span aria-hidden className={`size-2 rounded-full ${tone}`} />
          {label}
          <span className="ms-auto font-semibold tabular-nums">{count === undefined ? '—' : fmtNum(count)}</span>
        </li>
      ))}
    </ul>
  )
}

function TrendChart({ buckets, metric, onPick }: {
  buckets: UsageBucket[]
  metric: Metric
  onPick: (bucket: UsageBucket) => void
}) {
  const gradient = useId()
  const format = metric === 'tokens' ? fmtTokens : fmtNum
  const color = metric === 'tokens' ? CHART_COLORS.info : CHART_COLORS.accent
  return (
    <figure aria-label={metric === 'tokens' ? 'Token 趋势' : '请求趋势'}>
      <ResponsiveContainer width="100%" height={240}>
        <ComposedChart
          data={buckets}
          margin={{ top: 8, right: 8, bottom: 0, left: 0 }}
          className="cursor-pointer"
          accessibilityLayer
          onClick={(state) => {
            const bucket = bucketForPoint(buckets, state)
            if (bucket) onPick(bucket)
          }}
        >
          <defs>
            <linearGradient id={gradient} x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stopColor={color} stopOpacity={0.26} />
              <stop offset="100%" stopColor={color} stopOpacity={0.03} />
            </linearGradient>
          </defs>
          <CartesianGrid stroke={CHART_COLORS.grid} strokeDasharray="4 5" vertical={false} />
          <XAxis dataKey="key" interval="preserveStartEnd" minTickGap={18} axisLine={false} tickLine={false}
            tick={{ fill: CHART_COLORS.muted, fontSize: 11 }}
            tickFormatter={(key: string) => buckets.find((bucket) => bucket.key === key)?.labFull ?? key}
          />
          <YAxis width={48} allowDecimals={false} axisLine={false} tickLine={false} tickFormatter={format}
            tick={{ fill: CHART_COLORS.muted, fontSize: 11 }}
          />
          <Tooltip content={({ active, payload }) => {
            if (!active || !payload?.length) return null
            const row = payload[0].payload as UsageBucket
            return (
              <ChartTooltipBox title={row.tip}>
                <TooltipRow label="请求" value={fmtNum(row.count)} />
                <TooltipRow label="Token" value={fmtTokens(row.tokens)} />
              </ChartTooltipBox>
            )
          }} />
          {metric === 'count' ? (
            <Bar dataKey="count" fill={color} radius={[4, 4, 0, 0]} maxBarSize={36} isAnimationActive={false} />
          ) : (
            <Area type="monotone" dataKey="tokens" stroke={color} strokeWidth={2} fill={`url(#${gradient})`}
              dot={buckets.length === 1} isAnimationActive={false}
            />
          )}
        </ComposedChart>
      </ResponsiveContainer>
    </figure>
  )
}
