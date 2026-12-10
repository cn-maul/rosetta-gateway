import { useCallback, useEffect, useRef, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { Alert, Button, ListBox, Select } from '@heroui/react'
import { Bar, CartesianGrid, ComposedChart, Line, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts'
import { ArrowRight, RefreshCw } from 'lucide-react'
import { api, isAdmin } from '../api'
import { RequestGeneration } from '../asyncState'
import { GatewayIntro } from '../components/GatewayIntro'
import { fmtNum, fmtPercent, fmtSec, fmtTokens } from '../fmt'
import { rangeBounds } from '../range'
import type { Stats, UsageGroupEntry } from '../types'
import { bucketForPoint, buildUsageSeries, type UsageBucket } from '../usageSeries'
import { CHART_COLORS, CHART_FONT, ChartEmpty, ChartTooltipBox, TooltipRow } from '../ui/chart'
import { Meter, MetricDeck, MiniBars, ProgressRing, Sparkline } from '../ui/MetricDeck'
import { PageHeader } from '../ui/PageHeader'
import { SectionCard } from '../ui/SectionCard'
import { SkeletonBlock } from '../ui/SkeletonBlock'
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
              <Select.Trigger className="h-10"><Select.Value /><Select.Indicator /></Select.Trigger>
              <Select.Popover>
                <ListBox aria-label="统计时间范围选项">
                  {ranges.map(({ key, label }) => <ListBox.Item key={key} id={key} textValue={label}>{label}</ListBox.Item>)}
                </ListBox>
              </Select.Popover>
            </Select>
            <Button className="h-10" variant="secondary" isDisabled={busy} onPress={() => void load()}>
              <RefreshCw size={15} aria-hidden /> 刷新
            </Button>
          </div>
        </header>

        {current?.stats.error ? <LoadError message={current.stats.error} stale={stats !== null} /> : null}
        <OverviewMetrics stats={stats} busy={busy} buckets={buckets} />

        <div className="gateway-traffic-grid dash-tray">
          <SectionCard>
            <div className="flex flex-col gap-4">
              <header className="flex flex-wrap items-center justify-between gap-4">
                <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">
                  <h3 className="text-muted text-xs font-medium">调用趋势</h3>
                  <span className="metric-value text-2xl font-semibold leading-none">
                    {stats ? fmtNum(stats.total_requests) : '—'}
                  </span>
                  <span className="text-muted text-xs">次请求 · {range.label}</span>
                </div>
                <div className="text-muted flex shrink-0 items-center gap-4 text-xs">
                  <span className="flex items-center gap-2">
                    <span aria-hidden className="bg-accent size-2 rounded-sm" />请求
                  </span>
                  <span className="flex items-center gap-2">
                    <span aria-hidden className="border-muted w-4 border-t-2 border-dashed" />Token
                  </span>
                </div>
              </header>

              {current?.trend.error ? <LoadError message={current.trend.error} stale={current.trend.data !== null} /> : null}
              {buckets.length > 0 ? (
                <TrendChart buckets={buckets} onPick={openDay} />
              ) : busy ? (
                <SkeletonBlock className="h-60 w-full" />
              ) : !current?.trend.error || current.trend.data ? (
                <ChartEmpty text="所选时段还没有调用记录" />
              ) : null}
              {buckets.length > 0 ? <TrendSummary buckets={buckets} /> : null}
            </div>
          </SectionCard>

          <SectionCard
            className="h-full"
            contentClassName="flex flex-1 flex-col"
            title="请求结果"
            actions={stats ? (
              <Link className="tone-secondary tone-strong text-sm font-medium hover:underline" to={{
                pathname: '/history',
                search: new URLSearchParams({
                  from: String(stats.requested_from),
                  to: String(stats.requested_to),
                }).toString(),
              }}>查看明细</Link>
            ) : undefined}
          >
            <RequestOutcomes stats={stats} />
          </SectionCard>
        </div>
      </section>

      <GatewayIntro admin={admin} />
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

function OverviewMetrics({ stats, busy, buckets }: { stats: Stats | null; busy: boolean; buckets: UsageBucket[] }) {
  const completed = stats ? stats.success_count + stats.error_count : 0
  const rate = stats && completed > 0 ? stats.success_count / completed : null
  const counts = buckets.map((bucket) => bucket.count)
  const tokens = buckets.map((bucket) => bucket.tokens)
  const ttfb = stats && stats.ttfb_samples > 0 ? stats.avg_ttfb_ms / 1000 : null
  const hasCounts = counts.some((value) => value > 0)
  const hasTokens = tokens.some((value) => value > 0)
  return (
    <MetricDeck
      ariaLabel="调用指标"
      loading={busy}
      items={[
        {
          label: '请求数',
          value: stats ? fmtNum(stats.total_requests) : '—',
          visual: hasCounts ? <Sparkline points={counts} color="var(--accent)" fill /> : undefined,
        },
        {
          label: 'Token 用量',
          value: stats ? fmtTokens(stats.total_tokens) : '—',
          visual: hasTokens ? <MiniBars points={tokens} /> : undefined,
        },
        {
          label: '成功率',
          value: rate !== null ? `${fmtPercent(rate)}%` : '—',
          visual: <ProgressRing value={rate ?? 0} />,
        },
        {
          label: '首字延迟',
          unit: '秒',
          value: ttfb !== null ? fmtSec(stats!.avg_ttfb_ms) : '—',
          visual: ttfb !== null ? <Meter value={ttfb} max={2} /> : undefined,
        },
      ]}
    />
  )
}

function RequestOutcomes({ stats }: { stats: Stats | null }) {
  const success = stats?.success_count ?? 0
  const failed = stats?.error_count ?? 0
  const canceled = stats?.canceled_count ?? 0
  const total = success + failed + canceled
  const share = (count: number) => (total > 0 ? (count / total) * 100 : 0)
  const rows = [
    { label: '成功', count: success, tone: 'bg-accent' },
    { label: '失败', count: failed, tone: 'bg-danger' },
    { label: '取消', count: canceled, tone: 'bg-muted/40' },
  ]
  return (
    <div className="flex h-full flex-col gap-4">
      <div
        className="bg-surface-secondary flex h-2 overflow-hidden rounded-full"
        role="img"
        aria-label={stats ? `成功 ${success} 次，失败 ${failed} 次，取消 ${canceled} 次` : '请求结果构成'}
      >
        {stats && total > 0
          ? rows.filter((row) => row.count > 0).map((row) => (
              <span key={row.label} className={row.tone} style={{ width: `${share(row.count)}%` }} />
            ))
          : null}
      </div>
      <ul className="divide-y divide-separator">
        {rows.map((row) => (
          <li key={row.label} className="flex min-h-9 items-center gap-2 text-sm">
            <span aria-hidden className={`size-2 shrink-0 rounded-full ${row.tone}`} />
            <span>{row.label}</span>
            <span className="metric-value text-muted ms-auto w-12 text-right text-xs">
              {stats && total > 0 ? `${fmtPercent(share(row.count) / 100)}%` : '—'}
            </span>
            <span className="metric-value w-16 text-right">
              {stats ? fmtNum(row.count) : '—'}
            </span>
          </li>
        ))}
      </ul>
      <p className="border-separator text-muted mt-auto border-t pt-3 text-xs">
        <OutcomeInsight stats={stats} />
      </p>
    </div>
  )
}

function OutcomeInsight({ stats }: { stats: Stats | null }) {
  if (!stats) return <>—</>
  const failed = stats.error_count
  const canceled = stats.canceled_count
  const completed = stats.success_count + failed
  if (completed === 0) {
    return canceled > 0
      ? <>仅有 {fmtNum(canceled)} 次取消，暂无成功或失败的请求</>
      : <>所选时段还没有请求</>
  }
  return (
    <>
      成功率 <b className="metric-value text-accent">{fmtPercent(stats.success_count / completed)}%</b>
      {failed > 0
        ? <>，失败 <b className="metric-value text-foreground">{fmtNum(failed)}</b> 次待排查</>
        : <>，无失败请求</>}
    </>
  )
}

function TrendSummary({ buckets }: { buckets: UsageBucket[] }) {
  const peak = buckets.reduce((best, bucket) => (bucket.count > best.count ? bucket : best), buckets[0])
  const tokens = buckets.reduce((sum, bucket) => sum + bucket.tokens, 0)
  return (
    <p className="border-separator text-muted flex flex-wrap items-center gap-x-2 gap-y-1 border-t pt-3 text-xs">
      峰值
      <b className="metric-value text-foreground font-medium">{peak.labFull}</b>
      <span aria-hidden>·</span>
      <b className="metric-value text-foreground font-medium">{fmtNum(peak.count)}</b> 次
      <span aria-hidden>·</span>
      合计 <b className="metric-value text-foreground font-medium">{fmtTokens(tokens)}</b> Token
    </p>
  )
}

function TrendChart({ buckets, onPick }: {
  buckets: UsageBucket[]
  onPick: (bucket: UsageBucket) => void
}) {
  return (
    <figure aria-label="调用趋势">
      <ResponsiveContainer width="100%" height={240}>
        <ComposedChart
          data={buckets}
          margin={{ top: 8, right: 0, bottom: 0, left: 0 }}
          className="cursor-pointer"
          accessibilityLayer
          onClick={(state) => {
            const bucket = bucketForPoint(buckets, state)
            if (bucket) onPick(bucket)
          }}
        >
          <CartesianGrid stroke={CHART_COLORS.grid} strokeDasharray="2 6" vertical={false} />
          <XAxis dataKey="key" interval="preserveStartEnd" minTickGap={18} axisLine={false} tickLine={false}
            tick={{ fill: CHART_COLORS.muted, fontSize: 11, fontFamily: CHART_FONT }}
            tickFormatter={(key: string) => buckets.find((bucket) => bucket.key === key)?.labFull ?? key}
          />
          <YAxis yAxisId="count" width={44} allowDecimals={false} axisLine={false} tickLine={false} tickFormatter={fmtNum}
            tick={{ fill: CHART_COLORS.muted, fontSize: 11, fontFamily: CHART_FONT }}
          />
          <YAxis yAxisId="tokens" orientation="right" width={48} allowDecimals={false} axisLine={false} tickLine={false}
            tickFormatter={fmtTokens}
            tick={{ fill: CHART_COLORS.muted, fontSize: 11, fontFamily: CHART_FONT }}
          />
          <Tooltip cursor={{ fill: CHART_COLORS.grid, fillOpacity: 0.35 }} content={({ active, payload }) => {
            if (!active || !payload?.length) return null
            const row = payload[0].payload as UsageBucket
            return (
              <ChartTooltipBox title={row.tip}>
                <TooltipRow color={CHART_COLORS.accent} label="请求" value={fmtNum(row.count)} />
                <TooltipRow color={CHART_COLORS.muted} label="Token" value={fmtTokens(row.tokens)} />
              </ChartTooltipBox>
            )
          }} />
          <Bar yAxisId="count" dataKey="count" fill={CHART_COLORS.accent} radius={[4, 4, 0, 0]} maxBarSize={28} isAnimationActive={false} />
          <Line yAxisId="tokens" type="monotone" dataKey="tokens" stroke={CHART_COLORS.muted} strokeWidth={1.5}
            strokeDasharray="4 4" dot={false} isAnimationActive={false}
          />
        </ComposedChart>
      </ResponsiveContainer>
    </figure>
  )
}
