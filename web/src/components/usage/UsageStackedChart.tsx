import { useMemo } from 'react'
import { Button } from '@heroui/react'
import {
  Bar,
  BarChart,
  CartesianGrid,
  Line,
  LineChart,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts'
import { fmtNum, fmtSec, fmtSpeed, fmtTokens } from '../../fmt'
import type { UsageTimeseriesRecord } from '../../types'
import { ChartEmpty, ChartTooltipBox, CHART_COLORS, TooltipRow } from '../../ui/chart'
import { SkeletonBlock } from '../../ui/SkeletonBlock'

/**
 * 用量-请求趋势：按所选维度拆成多条序列。
 *
 * Token / 请求是「量」，用堆叠柱回答「这段时间主要由谁贡献」；
 * 首字 / 速度是「均值」，用折线回答「谁快谁慢」，堆叠会得到一个没有意义的
 * 相加值。取前 8 名，其余合并成「其他」，避免颜色和刻度被长尾冲散。
 */

export type UsageMetric = 'token' | 'count' | 'ttfb' | 'tps'
export type UsageDimension = 'model' | 'provider' | 'key' | 'user'

export const USAGE_METRIC_LABELS: Record<UsageMetric, string> = {
  token: 'Token',
  count: '请求',
  ttfb: '首字',
  tps: '速度',
}

export interface UsageAgg {
  tokens: number
  count: number
  ttfbWeighted: number
  ttfbSamples: number
  tpsWeighted: number
  tpsSamples: number
}

const DIMENSION_LABELS: Record<UsageDimension, string> = {
  model: '模型',
  provider: '供应商',
  key: '密钥',
  user: '用户',
}

// 8 色盘：主题语义色 + 两个 OKLCH 紫/粉，未端「其他」用中性灰。
const SERIES_COLORS = [
  CHART_COLORS.accent,
  CHART_COLORS.info,
  CHART_COLORS.warning,
  CHART_COLORS.success,
  CHART_COLORS.danger,
  'oklch(0.70 0.14 300)',
  'oklch(0.72 0.16 340)',
  'oklch(0.72 0.12 250)',
]

export function emptyAgg(): UsageAgg {
  return {
    tokens: 0,
    count: 0,
    ttfbWeighted: 0,
    ttfbSamples: 0,
    tpsWeighted: 0,
    tpsSamples: 0,
  }
}

export function addRecordToAgg(agg: UsageAgg, r: UsageTimeseriesRecord): void {
  agg.tokens += r.tokens
  agg.count += r.count
  agg.ttfbWeighted += r.avg_ttfb_ms * r.n_ttfb
  agg.ttfbSamples += r.n_ttfb
  agg.tpsWeighted += r.tps * r.count
  agg.tpsSamples += r.count
}

export function mergeAgg(target: UsageAgg, source: UsageAgg): void {
  target.tokens += source.tokens
  target.count += source.count
  target.ttfbWeighted += source.ttfbWeighted
  target.ttfbSamples += source.ttfbSamples
  target.tpsWeighted += source.tpsWeighted
  target.tpsSamples += source.tpsSamples
}

export function aggValue(agg: UsageAgg, metric: UsageMetric): number | null {
  switch (metric) {
    case 'token':
      return agg.tokens
    case 'count':
      return agg.count
    case 'ttfb':
      return agg.ttfbSamples > 0 ? agg.ttfbWeighted / agg.ttfbSamples : null
    case 'tps':
      return agg.tpsSamples > 0 ? agg.tpsWeighted / agg.tpsSamples : null
  }
}

export function formatUsageValue(value: number | null | undefined, metric: UsageMetric): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return '—'
  switch (metric) {
    case 'token':
      return fmtTokens(value)
    case 'count':
      return `${fmtNum(value)} 次`
    case 'ttfb':
      return `${fmtSec(value)}s`
    case 'tps':
      return `${fmtSpeed(value)} t/s`
  }
}

export function nameOf(r: UsageTimeseriesRecord): string {
  return r.name || r.id || '未命名'
}

export interface NamedAgg {
  name: string
  agg: UsageAgg
}

/** 按展示名汇总（搜索按名称做客户端过滤）。 */
export function aggregateRecords(
  records: UsageTimeseriesRecord[],
  search: string,
): NamedAgg[] {
  const q = search.trim().toLowerCase()
  const map = new Map<string, UsageAgg>()
  for (const r of records) {
    const name = nameOf(r)
    if (q && !name.toLowerCase().includes(q)) continue
    let agg = map.get(name)
    if (!agg) {
      agg = emptyAgg()
      map.set(name, agg)
    }
    addRecordToAgg(agg, r)
  }
  return [...map.entries()].map(([name, agg]) => ({ name, agg }))
}

function axisText(value: number, metric: UsageMetric): string {
  switch (metric) {
    case 'token':
      return fmtTokens(value)
    case 'count':
      return fmtNum(value)
    case 'ttfb':
      return `${fmtSec(value)}s`
    case 'tps':
      return fmtSpeed(value)
  }
}

function bucketLabel(bucket: string, multiDay: boolean): string {
  if (bucket.includes(' ')) {
    const [day, hour] = bucket.split(' ')
    return multiDay ? `${day.slice(5)} ${hour}:00` : `${hour}:00`
  }
  return bucket.slice(5)
}

function bucketUnitOf(records: UsageTimeseriesRecord[]): 'day' | 'hour' {
  return records[0]?.bucket.includes(' ') ? 'hour' : 'day'
}

export function UsageStackedChart({
  records,
  metric,
  dimension,
  search,
  onPickName,
  loading = false,
  error = '',
  onRetry,
}: {
  records: UsageTimeseriesRecord[]
  metric: UsageMetric
  dimension: UsageDimension
  search: string
  onPickName?: (name: string) => void
  loading?: boolean
  error?: string
  onRetry?: () => void
}) {
  const model = useMemo(() => {
    const q = search.trim().toLowerCase()
    const perBucket = new Map<string, Map<string, UsageAgg>>()
    for (const r of records) {
      const name = nameOf(r)
      if (q && !name.toLowerCase().includes(q)) continue
      let names = perBucket.get(r.bucket)
      if (!names) {
        names = new Map()
        perBucket.set(r.bucket, names)
      }
      let agg = names.get(name)
      if (!agg) {
        agg = emptyAgg()
        names.set(name, agg)
      }
      addRecordToAgg(agg, r)
    }

    const overall = new Map<string, UsageAgg>()
    for (const names of perBucket.values()) {
      for (const [name, agg] of names) {
        let total = overall.get(name)
        if (!total) {
          total = emptyAgg()
          overall.set(name, total)
        }
        mergeAgg(total, agg)
      }
    }

    const ranked = [...overall.entries()]
      .map(([name, agg]) => ({ name, value: aggValue(agg, metric) }))
      .filter((r): r is { name: string; value: number } => r.value !== null)
      .sort((a, b) => b.value - a.value)

    const topNames = ranked.slice(0, 8).map((r) => r.name)
    const restNames = new Set(ranked.slice(8).map((r) => r.name))

    const buckets = [...perBucket.keys()].sort()
    const rows = buckets.map((bucket) => {
      const names = perBucket.get(bucket) ?? new Map<string, UsageAgg>()
      const row: Record<string, number | null | string> = { bucket }
      topNames.forEach((name, i) => {
        const agg = names.get(name)
        row[`v${i}`] = agg
          ? aggValue(agg, metric)
          : metric === 'token' || metric === 'count'
            ? 0
            : null
      })
      if (restNames.size > 0) {
        const rest = emptyAgg()
        for (const [name, agg] of names) {
          if (restNames.has(name)) mergeAgg(rest, agg)
        }
        row.vOther = aggValue(rest, metric)
      }
      const total = emptyAgg()
      for (const agg of names.values()) mergeAgg(total, agg)
      row.__total = aggValue(total, metric)
      return row
    })

    const series = topNames.map((name, i) => ({
      key: `v${i}`,
      name,
      color: SERIES_COLORS[i % SERIES_COLORS.length],
    }))
    if (restNames.size > 0) {
      series.push({ key: 'vOther', name: '其他', color: CHART_COLORS.muted })
    }
    return { rows, series }
  }, [records, metric, search])

  const unit = bucketUnitOf(records)
  const multiDay =
    unit === 'hour' && new Set(records.map((r) => r.bucket.slice(0, 10))).size > 1
  const single = model.rows.length === 1
  const stacked = metric === 'token' || metric === 'count'

  if (loading && records.length === 0) {
    return <SkeletonBlock className="h-[300px] w-full" />
  }
  if (error) {
    return (
      <div className="flex h-[300px] flex-col items-center justify-center gap-3">
        <div className="text-warning text-[12.5px]" role="status">
          {error}
        </div>
        {onRetry ? (
          <Button size="sm" variant="tertiary" onPress={onRetry}>
            重试
          </Button>
        ) : null}
      </div>
    )
  }
  if (model.rows.length === 0) {
    return (
      <div className="flex h-[300px] items-center justify-center">
        <ChartEmpty text={`所选区间没有${DIMENSION_LABELS[dimension]}用量`} />
      </div>
    )
  }

  const xAxis = (
    <XAxis
      dataKey="bucket"
      tick={{ fill: CHART_COLORS.muted, fontSize: 10.5 }}
      axisLine={{ stroke: CHART_COLORS.grid }}
      tickLine={false}
      interval="preserveStartEnd"
      minTickGap={18}
      tickFormatter={(value: string) => bucketLabel(value, multiDay)}
    />
  )
  const yAxis = (
    <YAxis
      tick={{ fill: CHART_COLORS.muted, fontSize: 10.5 }}
      axisLine={false}
      tickLine={false}
      width={48}
      tickFormatter={(value: number) => axisText(value, metric)}
    />
  )
  const tooltip = (
    <Tooltip
      cursor={{ stroke: CHART_COLORS.muted, strokeDasharray: '3 4' }}
      content={({ active, payload }) => {
        if (!active || !payload?.length) return null
        const row = payload[0].payload as Record<string, unknown>
        const total = row.__total
        return (
          <ChartTooltipBox title={bucketLabel(String(row.bucket ?? ''), multiDay)}>
            {payload.map((entry) => {
              const value = typeof entry.value === 'number' ? entry.value : Number(entry.value)
              if (!Number.isFinite(value)) return null
              return (
                <TooltipRow
                  key={String(entry.dataKey)}
                  color={entry.color}
                  label={String(entry.name ?? '')}
                  value={formatUsageValue(value, metric)}
                />
              )
            })}
            {typeof total === 'number' ? (
              <div className="border-separator mt-1 border-t pt-1">
                <TooltipRow label="合计" value={formatUsageValue(total, metric)} />
              </div>
            ) : null}
          </ChartTooltipBox>
        )
      }}
    />
  )

  return (
    <div>
      {/* 图例：堆叠柱/折线的颜色必须能对应到模型，否则颜色只是装饰。
          可以点击时与柱体同一点击行为（下钻到该名称）。 */}
      <div className="mb-1 flex flex-wrap items-center gap-x-3 gap-y-1.5">
        {model.series.map((s) =>
          onPickName ? (
            <Button
              key={s.key}
              variant="ghost"
              size="sm"
              onPress={() => onPickName(s.name)}
              className="text-muted hover:text-foreground h-6 min-h-6 max-w-[12rem] gap-1.5 px-1.5 text-[11.5px] font-normal"
              aria-label={s.name}
            >
              <span className="size-2 shrink-0 rounded-full" style={{ background: s.color }} aria-hidden="true" />
              <span className="truncate">{s.name}</span>
            </Button>
          ) : (
            <span key={s.key} className="text-muted inline-flex max-w-[12rem] items-center gap-1.5 text-[11.5px]" title={s.name}>
              <span className="size-2 shrink-0 rounded-full" style={{ background: s.color }} aria-hidden="true" />
              <span className="truncate">{s.name}</span>
            </span>
          ),
        )}
      </div>
      <div
        role="img"
        aria-label={`用量趋势，按${DIMENSION_LABELS[dimension]}拆分为 ${model.series.length} 条序列`}
      >
      <ResponsiveContainer width="100%" height={300}>
        {stacked ? (
          <BarChart data={model.rows} margin={{ top: 10, right: 8, bottom: 0, left: -10 }}>
            <CartesianGrid stroke={CHART_COLORS.grid} strokeDasharray="3 5" vertical={false} />
            {xAxis}
            {yAxis}
            {tooltip}
            {model.series.map((s) => (
              <Bar
                key={s.key}
                dataKey={s.key}
                name={s.name}
                stackId="a"
                fill={s.color}
                maxBarSize={36}
                className={onPickName ? 'cursor-pointer' : undefined}
                onClick={onPickName ? () => onPickName(s.name) : undefined}
              />
            ))}
          </BarChart>
        ) : (
          <LineChart data={model.rows} margin={{ top: 10, right: 8, bottom: 0, left: -10 }}>
            <CartesianGrid stroke={CHART_COLORS.grid} strokeDasharray="3 5" vertical={false} />
            {xAxis}
            {yAxis}
            {tooltip}
            {model.series.map((s) => (
              <Line
                key={s.key}
                type="monotone"
                dataKey={s.key}
                name={s.name}
                stroke={s.color}
                strokeWidth={2}
                connectNulls={false}
                dot={single ? { r: 4, fill: s.color, strokeWidth: 0 } : false}
                activeDot={{ r: 4 }}
                className={onPickName ? 'cursor-pointer' : undefined}
                onClick={onPickName ? () => onPickName(s.name) : undefined}
              />
            ))}
          </LineChart>
        )}
      </ResponsiveContainer>
      </div>
    </div>
  )
}
