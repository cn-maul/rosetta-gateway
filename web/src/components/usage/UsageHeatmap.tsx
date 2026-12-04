import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Button, ToggleButton, ToggleButtonGroup } from '@heroui/react'
import { api } from '../../api'
import { RequestGeneration } from '../../asyncState'
import { fmtNum, fmtTokens } from '../../fmt'
import { localDayKey } from '../../range'
import type { UsageGroupEntry } from '../../types'
import { ChartEmpty } from '../../ui/chart'
import { SkeletonBlock } from '../../ui/SkeletonBlock'

/** 固定最近 53 周（371 天），不受页头的 days 影响。 */
const HEATMAP_DAYS = 53 * 7
const DAY_MS = 86400_000

type HeatMetric = 'token' | 'count'

const MONTHS = ['1月', '2月', '3月', '4月', '5月', '6月', '7月', '8月', '9月', '10月', '11月', '12月']
const WEEKDAYS = ['一', '二', '三', '四', '五', '六', '日']
const LEVELS = [0.08, 0.2, 0.38, 0.6, 0.9]

interface Cell {
  key: string
  count: number
  tokens: number
}

/**
 * GitHub 风格用量热力图：列=周，行=周一…周日。
 *
 * 色调只表达「相对量级」：先取区间内最大值，再分 5 档 accent 透明度。
 * 空格子保持 bg-default-soft，不用最低档颜色 —— 「没有调用」和「有一点点
 * 调用」必须是两种视觉，否则一眼扫过去会以为那天有流量。
 */
export function UsageHeatmap() {
  const [metric, setMetric] = useState<HeatMetric>('token')
  const [records, setRecords] = useState<Cell[]>([])
  const [loading, setLoading] = useState(true)
  const [err, setErr] = useState('')
  const genRef = useRef(new RequestGeneration())

  const load = useCallback(async () => {
    const requests = genRef.current
    const generation = requests.begin()
    setLoading(true)
    setErr('')
    try {
      const now = Date.now()
      const page = await api.usageByDay(now - HEATMAP_DAYS * DAY_MS, now)
      if (!requests.isCurrent(generation)) return
      setRecords(
        page.records.map((r: UsageGroupEntry) => ({
          key: r.key,
          count: r.count,
          tokens: r.tokens,
        })),
      )
    } catch (e) {
      if (!requests.isCurrent(generation)) return
      if ((e as { status?: number }).status === 401) return
      setErr('加载热力图失败：' + (e as Error).message)
      setRecords([])
    } finally {
      if (requests.isCurrent(generation)) setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const weeks = useMemo(() => {
    const byDay = new Map(records.map((r) => [r.key, r]))
    const today = new Date()
    const monday = new Date(
      today.getFullYear(),
      today.getMonth(),
      today.getDate() - ((today.getDay() + 6) % 7),
    )
    const start = new Date(
      monday.getFullYear(),
      monday.getMonth(),
      monday.getDate() - 52 * 7,
    )

    const result: { cells: Cell[]; label: string }[] = []
    let lastMonth = -1
    for (let w = 0; w < 53; w++) {
      const weekStart = new Date(
        start.getFullYear(),
        start.getMonth(),
        start.getDate() + w * 7,
      )
      const month = weekStart.getMonth()
      const label = month !== lastMonth ? MONTHS[month] : ''
      lastMonth = month

      const cells: Cell[] = []
      for (let d = 0; d < 7; d++) {
        const date = new Date(
          start.getFullYear(),
          start.getMonth(),
          start.getDate() + w * 7 + d,
        )
        const key = localDayKey(date.getTime())
        cells.push(byDay.get(key) ?? { key, count: 0, tokens: 0 })
      }
      result.push({ cells, label })
    }
    return result
  }, [records])

  const maxValue = useMemo(() => {
    let max = 0
    for (const week of weeks) {
      for (const cell of week.cells) {
        const value = metric === 'token' ? cell.tokens : cell.count
        if (value > max) max = value
      }
    }
    return max
  }, [weeks, metric])

  const levelOf = (value: number): number => {
    if (value <= 0 || maxValue <= 0) return 0
    return Math.max(1, Math.min(5, Math.ceil((value / maxValue) * 5)))
  }

  return (
    <div>
      <div className="mb-2 flex justify-end">
        <ToggleButtonGroup
          aria-label="热力图指标"
          selectionMode="single"
          disallowEmptySelection
          selectedKeys={[metric]}
          onSelectionChange={(keys) => {
            const value = [...keys][0]
            if (value !== undefined) setMetric(String(value) as HeatMetric)
          }}
        >
          <ToggleButton id="token" size="sm">
            Token
          </ToggleButton>
          <ToggleButton id="count" size="sm">
            请求
          </ToggleButton>
        </ToggleButtonGroup>
      </div>

      {loading && records.length === 0 ? (
        <SkeletonBlock className="h-[140px] w-full" />
      ) : err ? (
        <div className="flex h-[140px] flex-col items-center justify-center gap-2">
          <div className="text-warning text-[12.5px]" role="status">
            {err}
          </div>
          <Button size="sm" variant="tertiary" onPress={load}>
            重试
          </Button>
        </div>
      ) : records.length === 0 ? (
        <ChartEmpty text="近 53 周没有用量记录" />
      ) : (
        <div className="flex gap-2">
          <div className="flex shrink-0 flex-col gap-[3px] pt-4">
            {WEEKDAYS.map((label) => (
              <div
                key={label}
                className="text-muted flex h-3.5 items-center text-[9.5px] leading-none"
              >
                {label}
              </div>
            ))}
          </div>
          <div className="overflow-x-auto">
            <div className="flex gap-[3px]">
              {weeks.map((week, w) => (
                <div key={w} className="flex flex-col gap-[3px]">
                  <div className="text-muted h-4 text-[9px] leading-none whitespace-nowrap">
                    {week.label}
                  </div>
                  {week.cells.map((cell) => {
                    const value = metric === 'token' ? cell.tokens : cell.count
                    const level = levelOf(value)
                    return (
                      <div
                        key={cell.key}
                        title={`${cell.key} · ${fmtNum(cell.count)} 次 · ${fmtTokens(cell.tokens)} token`}
                        className={`h-3.5 w-3.5 rounded-[2px] ${level === 0 ? 'bg-default-soft' : ''}`}
                        style={
                          level === 0
                            ? undefined
                            : {
                                background: `color-mix(in oklab, var(--accent) ${LEVELS[level - 1] * 100}%, transparent)`,
                              }
                        }
                      />
                    )
                  })}
                </div>
              ))}
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
