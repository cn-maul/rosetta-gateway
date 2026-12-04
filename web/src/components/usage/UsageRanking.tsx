import { useMemo } from 'react'
import { Button } from '@heroui/react'
import { fmtNum } from '../../fmt'
import type { UsageTimeseriesRecord } from '../../types'
import { ChartEmpty } from '../../ui/chart'
import { SkeletonBlock } from '../../ui/SkeletonBlock'
import {
  aggValue,
  aggregateRecords,
  formatUsageValue,
  type UsageDimension,
  type UsageMetric,
} from './UsageStackedChart'

/**
 * 当前维度的排行：与趋势图共用同一套加权口径，避免「图里第一」和
 * 「榜上第一」讲出两个不同的故事。点击一行把搜索框收敛到该名称。
 */

const DIMENSION_LABELS: Record<UsageDimension, string> = {
  model: '模型',
  provider: '供应商',
  key: '密钥',
  user: '用户',
}

function sampleText(
  agg: { count: number; ttfbSamples: number },
  metric: UsageMetric,
): string {
  if (metric === 'ttfb') return `${fmtNum(agg.ttfbSamples)} 个样本`
  return `${fmtNum(agg.count)} 次`
}

export function UsageRanking({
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
  const rows = useMemo(() => {
    return aggregateRecords(records, search)
      .flatMap((r) => {
        const value = aggValue(r.agg, metric)
        return value === null ? [] : [{ ...r, value }]
      })
      .sort((a, b) => b.value - a.value)
  }, [records, search, metric])

  const maxValue = rows.length > 0 ? rows[0].value : 0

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
  if (rows.length === 0) {
    return (
      <div className="flex h-[300px] items-center justify-center">
        <ChartEmpty text={`所选区间没有${DIMENSION_LABELS[dimension]}用量`} />
      </div>
    )
  }

  return (
    <div className="flex max-h-[300px] flex-col gap-1 overflow-y-auto pr-1">
      {rows.map((r) => (
        <Button
          key={r.name}
          variant="ghost"
          size="sm"
          className="h-auto w-full justify-start px-2 py-1.5 text-left"
          onPress={() => onPickName?.(r.name)}
        >
          <div className="w-full min-w-0">
            <div className="flex items-baseline justify-between gap-2">
              <span className="truncate text-[12.5px] font-medium" title={r.name}>
                {r.name}
              </span>
              <span className="shrink-0 text-[11.5px] font-semibold tabular-nums">
                {formatUsageValue(r.value, metric)}
              </span>
            </div>
            <div className="text-muted mt-0.5 flex items-center justify-between gap-2 text-[10.5px] tabular-nums">
              <span>{sampleText(r.agg, metric)}</span>
              <span>{maxValue > 0 ? `${Math.round((r.value / maxValue) * 100)}%` : '—'}</span>
            </div>
            <div
              aria-hidden="true"
              className="bg-default-soft mt-1 h-1 overflow-hidden rounded-full"
            >
              <div
                className="bg-accent h-full rounded-full"
                style={{
                  width: `${maxValue > 0 ? Math.min(100, (r.value / maxValue) * 100) : 0}%`,
                }}
              />
            </div>
          </div>
        </Button>
      ))}
    </div>
  )
}
