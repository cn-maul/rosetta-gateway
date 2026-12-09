import type { ReactNode } from 'react'

/**
 * 页面级读数带：总览七项指标、用量页的合计都走同一个外壳。
 *
 * 之前用量页把合计做成几颗胶囊、总览做成一条指标带，同一类信息有两种外观。
 * 这里固定成「一条带 + 细分隔线」：数值仍能横着比较，但不再像筛选控件。
 */
export interface StatItem {
  label: string
  value: ReactNode
  /** 未指定时按主色 / 辅助色 / 强调色循环，避免整条读数带只有一种颜色。 */
  tone?: 'primary' | 'secondary' | 'highlight' | 'warning' | 'danger'
}

const TONE_CYCLE = ['primary', 'secondary', 'highlight'] as const

export function StatStrip({
  items,
  loading = false,
  ariaLabel,
  className = '',
}: {
  items: StatItem[]
  loading?: boolean
  ariaLabel?: string
  className?: string
}) {
  return (
    <div
      className={
        'grid grid-cols-2 gap-px overflow-hidden rounded-xl border border-separator bg-separator md:grid-cols-4 ' +
        className
      }
      role="group"
      aria-label={ariaLabel}
      aria-busy={loading || undefined}
    >
      {items.map((item, index) => {
        const tone = item.tone ?? TONE_CYCLE[index % TONE_CYCLE.length]
        const valueClass = tone === 'warning'
          ? 'text-warning'
          : tone === 'danger'
            ? 'text-danger'
            : 'stat-strip-value'
        return (
          <div key={item.label} className="stat-strip-item px-4 py-3.5" data-tone={tone}>
            <div className="text-muted text-[11.5px]">{item.label}</div>
            <div className={`mt-1 text-[24px] leading-none font-semibold tabular-nums ${valueClass}`}>
              {item.value}
            </div>
          </div>
        )
      })}
    </div>
  )
}
