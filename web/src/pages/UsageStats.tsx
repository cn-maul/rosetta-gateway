import { useCallback, useEffect, useRef, useState } from 'react'
import { useLocation, useSearchParams } from 'react-router-dom'
import {
  Button,
  Input,
  Tabs,
  TextField,
  ToggleButton,
  ToggleButtonGroup,
  toast,
} from '@heroui/react'
import { api, isAdmin } from '../api'
import { RequestGeneration } from '../asyncState'
import { fmtNum, fmtPercent, fmtSec, fmtSpeed, fmtTimeFull, fmtTokens } from '../fmt'
import { rangeBounds } from '../range'
import type { Stats, UsageGroupEntry, UsageTimeseriesRecord } from '../types'
import { PageHeader } from '../ui/PageHeader'
import { SectionCard } from '../ui/SectionCard'
import { SkeletonBlock } from '../ui/SkeletonBlock'
import { StatStrip } from '../ui/StatStrip'
import { UsageByGroup } from '../components/UsageByGroup'
import { UsageByUser } from '../components/UsageByUser'
import { ModelSpeedTable } from '../components/usage/ModelSpeedTable'
import { UsageHeatmap } from '../components/usage/UsageHeatmap'
import { UsageRanking } from '../components/usage/UsageRanking'
import {
  UsageStackedChart,
  type UsageDimension,
  type UsageMetric,
} from '../components/usage/UsageStackedChart'
import { UsageDetail } from './UsageDetail'
import { oneOfInt, readPref, writePref } from '../ui/usePersistedState'

/**
 * 用量统计页（Magpie「用量-请求」布局）：页头范围 → KPI 带 → 趋势 + 排行 →
 * 模型速度 → 53 周热力图 → 分组明细。
 *
 * /history（请求日志）仍由本组件承载：全宽布局 + UsageDetail 表格，不渲染
 * 用量分析与热力图。tab 与 days 继续放在 URL 上，分享/刷新/回退不丢口径。
 */

const RANGE_OPTIONS = [
  { value: 1, label: '今天' },
  { value: 7, label: '近 7 天' },
  { value: 30, label: '近 30 天' },
  { value: 0, label: '全部' },
] as const
const RANGE_VALUES: number[] = RANGE_OPTIONS.map((o) => o.value)

const DIMENSIONS: { key: UsageDimension; label: string }[] = [
  { key: 'model', label: '模型' },
  { key: 'provider', label: '供应商' },
  { key: 'key', label: '密钥' },
  { key: 'user', label: '用户' },
]

const METRICS: { key: UsageMetric; label: string }[] = [
  { key: 'token', label: 'Token' },
  { key: 'count', label: '请求' },
  { key: 'ttfb', label: '首字' },
  { key: 'tps', label: '速度' },
]

const DIM_LABELS: Record<UsageDimension, string> = {
  model: '模型',
  provider: '供应商',
  key: '密钥',
  user: '用户',
}

// fetch 作为模块级稳定引用传给 UsageByGroup，避免 tab 切换/重渲染时重触发加载。
const fetchProviders = (from: number, to: number) => api.usageByProvider(from, to)
const fetchModels = (from: number, to: number) => api.usageByModel(from, to)
const fetchKeys = (from: number, to: number) => api.usageByKey(from, to)

export function UsageStats() {
  const [searchParams, setSearchParams] = useSearchParams()
  const admin = isAdmin()
  const logs = useLocation().pathname === '/history'

  const tabs = [
    { key: 'models', label: '按模型' },
    { key: 'providers', label: '按上游' },
    ...(admin ? [{ key: 'users', label: '按用户' }] : []),
    { key: 'keys', label: '按密钥' },
  ]

  const rawTab = searchParams.get('tab') ?? 'models'
  const tab = tabs.some((t) => t.key === rawTab) ? rawTab : 'models'
  // Number(null) === 0 会命中「全部」，所以缺省参数必须先排除。
  const daysParam = searchParams.get('days')
  const daysRaw = daysParam === null ? Number.NaN : Number(daysParam)
  // 时间范围记在本地，且按页面分开记：请求日志与用量页都默认近 7 天，
  // 但偏好键仍分开，避免两处一段时间后互相改写。
  const daysPrefKey = logs ? 'history.days' : 'usage.days'
  const daysDefault = 7
  const days = RANGE_VALUES.includes(daysRaw)
    ? daysRaw
    : readPref(daysPrefKey, daysDefault, oneOfInt(RANGE_VALUES))
  // 总览图点进来时会带绝对时间窗（from/to）。只有调用日志页消费它：日志是
  // 逐条记录，能按任意区间查；用量页以 days 为参数，避免「页头写着某天、
  // 图表却按近 N 天统计」的静默错位。
  const fromRaw = Number(searchParams.get('from'))
  const toRaw = Number(searchParams.get('to'))
  const span =
    logs && Number.isFinite(fromRaw) && toRaw > fromRaw && fromRaw >= 0
      ? { from: fromRaw, to: toRaw }
      : undefined

  const [reloadSeq, setReloadSeq] = useState(0)
  const reload = useCallback(() => setReloadSeq((v) => v + 1), [])

  // KPI 带：只拉一次 stats，失败时整条带静默收起。
  const statsGen = useRef(new RequestGeneration())
  const [summary, setSummary] = useState<Stats | null>(null)
  const [summaryLoading, setSummaryLoading] = useState(!logs)
  const [summaryFailed, setSummaryFailed] = useState(false)
  useEffect(() => {
    if (logs) return
    const requests = statsGen.current
    const generation = requests.begin()
    setSummaryLoading(true)
    setSummaryFailed(false)
    const { from, to } = rangeBounds(days)
    api
      .stats(from, to)
      .then((s) => {
        if (requests.isCurrent(generation)) setSummary(s)
      })
      .catch(() => {
        if (requests.isCurrent(generation)) {
          setSummary(null)
          setSummaryFailed(true)
        }
      })
      .finally(() => {
        if (requests.isCurrent(generation)) setSummaryLoading(false)
      })
  }, [days, logs, reloadSeq])

  // 筛选行（维度/指标/搜索）。维度变化会重拉时间序列；指标与搜索是纯前端。
  const [dimension, setDimension] = useState<UsageDimension>('model')
  const [metric, setMetric] = useState<UsageMetric>('token')
  const [search, setSearch] = useState('')

  const tsGen = useRef(new RequestGeneration())
  const [timeseries, setTimeseries] = useState<UsageTimeseriesRecord[]>([])
  const [tsLoading, setTsLoading] = useState(!logs)
  const [tsError, setTsError] = useState('')
  useEffect(() => {
    if (logs) return
    const requests = tsGen.current
    const generation = requests.begin()
    setTsLoading(true)
    setTsError('')
    const { from, to } = rangeBounds(days)
    api
      .usageTimeseries({
        from,
        to,
        bucket: days === 1 ? 'hour' : 'day',
        dim: dimension,
      })
      .then((res) => {
        if (requests.isCurrent(generation)) setTimeseries(res.records)
      })
      .catch((e) => {
        if (!requests.isCurrent(generation)) return
        if ((e as { status?: number }).status === 401) return
        setTimeseries([])
        setTsError('加载用量趋势失败：' + (e as Error).message)
      })
      .finally(() => {
        if (requests.isCurrent(generation)) setTsLoading(false)
      })
  }, [days, dimension, logs, reloadSeq])

  // 模型速度：by-model 只取前 50，再挑 tps>0 的前 10。
  const modelGen = useRef(new RequestGeneration())
  const [speedRows, setSpeedRows] = useState<UsageGroupEntry[]>([])
  const [speedLoading, setSpeedLoading] = useState(!logs)
  const [speedError, setSpeedError] = useState('')
  useEffect(() => {
    if (logs) return
    const requests = modelGen.current
    const generation = requests.begin()
    setSpeedLoading(true)
    setSpeedError('')
    const { from, to } = rangeBounds(days)
    api
      .usageByModel(from, to, 50)
      .then((page) => {
        if (requests.isCurrent(generation)) setSpeedRows(page.records)
      })
      .catch((e) => {
        if (!requests.isCurrent(generation)) return
        if ((e as { status?: number }).status === 401) return
        setSpeedRows([])
        setSpeedError('加载模型速度失败：' + (e as Error).message)
      })
      .finally(() => {
        if (requests.isCurrent(generation)) setSpeedLoading(false)
      })
  }, [days, logs, reloadSeq])

  const [exporting, setExporting] = useState(false)
  const exportCSV = useCallback(async () => {
    setExporting(true)
    try {
      const { from, to } = rangeBounds(days)
      const result = await api.exportUsageCSV(days, undefined, { from, to })
      if (result.truncated) {
        toast.success('CSV 已开始下载（命中行数上限，仅含最近 1,000 条）')
      } else {
        toast.success('CSV 已开始下载')
      }
    } catch (e) {
      if ((e as { status?: number }).status !== 401) {
        toast.danger('导出失败：' + (e as Error).message)
      }
    } finally {
      setExporting(false)
    }
  }, [days])

  const title = logs ? '调用日志' : '用量统计'
  const dimLabel = DIM_LABELS[dimension]

  const setTab = (key: string) => {
    const next = new URLSearchParams(searchParams)
    next.set('tab', key)
    setSearchParams(next)
  }
  const setDays = (value: number) => {
    writePref(daysPrefKey, value)
    // 换时间范围必须清掉页码：旧页码在新窗口里很可能落在界外。
    const next = new URLSearchParams(searchParams)
    next.set('days', String(value))
    next.delete('page')
    next.delete('from')
    next.delete('to')
    setSearchParams(next)
  }
  const pushRange = (value: { from: number; to: number } | undefined) => {
    const next = new URLSearchParams(searchParams)
    if (value) {
      next.set('from', String(value.from))
      next.set('to', String(value.to))
    } else {
      next.delete('from')
      next.delete('to')
    }
    next.delete('page')
    setSearchParams(next)
  }

  const rangeGroup = (
    <ToggleButtonGroup
      aria-label="时间范围"
      selectionMode="single"
      disallowEmptySelection
      selectedKeys={[String(days)]}
      onSelectionChange={(keys) => {
        const value = [...keys][0]
        if (value !== undefined) setDays(Number(value))
      }}
    >
      {RANGE_OPTIONS.map((d) => (
        <ToggleButton key={d.value} id={String(d.value)} size="sm" isDisabled={Boolean(span)}>
          {d.label}
        </ToggleButton>
      ))}
    </ToggleButtonGroup>
  )

  return (
    <>
      <PageHeader
        title={title}
        sub={span ? `${fmtTimeFull(span.from)} 至 ${fmtTimeFull(span.to)}` : undefined}
        actions={
          <div className="flex flex-wrap items-center gap-2">
            {span ? (
              <Button size="sm" variant="tertiary" onPress={() => pushRange(undefined)}>
                清除时间点
              </Button>
            ) : null}
            {rangeGroup}
            {!logs ? (
              <>
                <Button size="sm" variant="secondary" onPress={reload}>
                  刷新
                </Button>
                <Button size="sm" variant="secondary" isDisabled={exporting} onPress={exportCSV}>
                  导出 CSV
                </Button>
              </>
            ) : null}
          </div>
        }
      />

      {!logs && !summaryFailed ? (
        <StatStrip
          ariaLabel="当前区间合计"
          className="mb-4 lg:grid-cols-5"
          loading={summaryLoading}
          items={[
            {
              label: '请求数',
              value: summary ? fmtNum(summary.total_requests) : '—',
              hint: summary
                ? `成功 ${fmtNum(summary.success_count)} · 失败 ${fmtNum(summary.error_count)} · 取消 ${fmtNum(summary.canceled_count)}`
                : undefined,
            },
            {
              label: 'Token',
              value: summary ? fmtTokens(summary.total_tokens) : '—',
              hint: summary
                ? `输入 ${fmtTokens(summary.input_tokens)} · 输出 ${fmtTokens(summary.output_tokens)} · 缓存 ${fmtTokens(summary.cached_tokens)}`
                : undefined,
            },
            {
              label: '缓存命中率',
              value: summary ? `${fmtPercent(summary.cache_hit_rate)}%` : '—',
            },
            {
              label: '输出速度',
              value:
                summary && summary.throughput_samples > 0
                  ? `${fmtSpeed(summary.avg_tokens_per_sec)} t/s`
                  : '—',
            },
            {
              label: '平均首字',
              value:
                summary && summary.ttfb_samples > 0
                  ? `${fmtSec(summary.avg_ttfb_ms)}s`
                  : '—',
            },
          ]}
        />
      ) : null}

      {!logs ? (
        <div className="mb-4 flex flex-wrap items-center gap-2">
          <ToggleButtonGroup
            aria-label="统计维度"
            selectionMode="single"
            disallowEmptySelection
            selectedKeys={[dimension]}
            onSelectionChange={(keys) => {
              const value = [...keys][0]
              if (value !== undefined) setDimension(String(value) as UsageDimension)
            }}
          >
            {DIMENSIONS.map((d) => (
              <ToggleButton key={d.key} id={d.key} size="sm">
                {d.label}
              </ToggleButton>
            ))}
          </ToggleButtonGroup>
          <ToggleButtonGroup
            aria-label="统计指标"
            selectionMode="single"
            disallowEmptySelection
            selectedKeys={[metric]}
            onSelectionChange={(keys) => {
              const value = [...keys][0]
              if (value !== undefined) setMetric(String(value) as UsageMetric)
            }}
          >
            {METRICS.map((m) => (
              <ToggleButton key={m.key} id={m.key} size="sm">
                {m.label}
              </ToggleButton>
            ))}
          </ToggleButtonGroup>
          <TextField
            aria-label={`搜索${dimLabel}`}
            value={search}
            onChange={setSearch}
            className="min-w-[200px] flex-1"
          >
            <Input type="search" placeholder={`搜索${dimLabel}名称`} autoComplete="off" />
          </TextField>
        </div>
      ) : null}

      {!logs ? (
        <div className="mb-4 grid gap-4 xl:grid-cols-[minmax(0,1fr)_340px]">
          <SectionCard title="用量趋势">
            <UsageStackedChart
              records={timeseries}
              metric={metric}
              dimension={dimension}
              search={search}
              onPickName={setSearch}
              loading={tsLoading}
              error={tsError}
              onRetry={reload}
            />
          </SectionCard>
          <SectionCard title={`Top ${dimLabel}`}>
            <UsageRanking
              records={timeseries}
              metric={metric}
              dimension={dimension}
              search={search}
              onPickName={setSearch}
              loading={tsLoading}
              error={tsError}
              onRetry={reload}
            />
          </SectionCard>
        </div>
      ) : null}

      {!logs ? (
        <div className="mb-4">
          <SectionCard title="模型速度">
            {speedLoading && speedRows.length === 0 ? (
              <SkeletonBlock className="h-[240px] w-full" />
            ) : speedError ? (
              <div className="flex min-h-[160px] flex-col items-center justify-center gap-3">
                <div className="text-warning text-[12.5px]" role="status">
                  {speedError}
                </div>
                <Button size="sm" variant="tertiary" onPress={reload}>
                  重试
                </Button>
              </div>
            ) : (
              <ModelSpeedTable records={speedRows} />
            )}
          </SectionCard>
        </div>
      ) : null}

      {!logs ? (
        <div className="mb-4">
          <SectionCard title="用量热力图">
            <UsageHeatmap />
          </SectionCard>
        </div>
      ) : null}

      {logs ? (
        <UsageDetail days={days} span={span} />
      ) : (
        <SectionCard title="分组明细" description="按模型 / 上游 / 用户 / 密钥聚合">
          <Tabs
            aria-label="用量分析维度"
            selectedKey={tab}
            onSelectionChange={(key) => setTab(String(key))}
          >
            <Tabs.ListContainer className="w-fit max-w-full">
              <Tabs.List>
                {tabs.map((t) => (
                  <Tabs.Tab key={t.key} id={t.key}>
                    <Tabs.Indicator />
                    {t.label}
                  </Tabs.Tab>
                ))}
              </Tabs.List>
            </Tabs.ListContainer>
            <Tabs.Panel id={tab}>
              {tab === 'providers' ? (
                <UsageByGroup key="providers" firstCol="上游名称" kind="provider" fetch={fetchProviders} days={days} />
              ) : null}
              {tab === 'models' ? (
                <UsageByGroup key="models" firstCol="模型" kind="model" fetch={fetchModels} days={days} />
              ) : null}
              {tab === 'users' && admin ? <UsageByUser days={days} /> : null}
              {tab === 'keys' ? (
                <UsageByGroup key="keys" firstCol="密钥" kind="key" fetch={fetchKeys} days={days} />
              ) : null}
            </Tabs.Panel>
          </Tabs>
        </SectionCard>
      )}
    </>
  )
}
