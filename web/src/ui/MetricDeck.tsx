import type { ReactNode } from 'react'

/**
 * 指标卡组：白卡嵌灰托，外圆角 = 内圆角 + 底托内边距（见 theme.css）。
 * 每张卡底部留一个 visual 插槽，折线 / 柱形 / 进度环 / 刻度条都塞得进去；
 * 数值走 metric-value 的等宽字体，四张卡底边由网格拉齐。
 */
export interface MetricItem {
  label: string
  value: ReactNode
  unit?: string
  visual?: ReactNode
}

export function MetricDeck({
  items,
  loading = false,
  ariaLabel,
}: {
  items: MetricItem[]
  loading?: boolean
  ariaLabel?: string
}) {
  return (
    <div className="metric-tray" role="group" aria-label={ariaLabel} aria-busy={loading || undefined}>
      {items.map((item) => (
        <div key={item.label} className="metric-card">
          <div className="text-muted text-xs">{item.label}</div>
          <div className="flex items-baseline gap-1.5">
            <span className="metric-value text-2xl font-semibold leading-none">{item.value}</span>
            {item.unit ? <span className="text-muted text-xs">{item.unit}</span> : null}
          </div>
          <div className="metric-visual" aria-hidden="true">{item.visual}</div>
        </div>
      ))}
    </div>
  )
}

const VB_W = 100
const VB_H = 32
const PAD = 2

function scaled(points: number[]): { coords: [number, number][]; step: number; max: number } {
  const max = Math.max(1, ...points)
  const step = points.length > 1 ? (VB_W - PAD * 2) / (points.length - 1) : 0
  const coords = points.map((value, index): [number, number] => [
    PAD + index * step,
    VB_H - PAD - (value / max) * (VB_H - PAD * 2),
  ])
  return { coords, step, max }
}

export function Sparkline({
  points,
  color = 'var(--muted)',
  fill = false,
}: {
  points: number[]
  color?: string
  fill?: boolean
}) {
  if (points.length === 0) return null
  const { coords, step } = scaled(points)
  const line = coords.map(([x, y]) => `${x.toFixed(1)},${y.toFixed(1)}`).join(' ')
  const lastX = (PAD + (points.length - 1) * step).toFixed(1)
  return (
    <svg viewBox={`0 0 ${VB_W} ${VB_H}`} preserveAspectRatio="none" className="h-full w-full" aria-hidden="true">
      {fill && coords.length > 1 ? (
        <polygon points={`${PAD},${VB_H} ${line} ${lastX},${VB_H}`} fill={color} opacity={0.12} />
      ) : null}
      {coords.length > 1 ? (
        <polyline
          points={line}
          fill="none"
          stroke={color}
          strokeWidth={1.5}
          strokeLinecap="round"
          strokeLinejoin="round"
          vectorEffect="non-scaling-stroke"
        />
      ) : (
        <line
          x1={PAD}
          y1={VB_H / 2}
          x2={VB_W - PAD}
          y2={VB_H / 2}
          stroke="var(--separator)"
          strokeWidth={1.5}
          vectorEffect="non-scaling-stroke"
        />
      )}
    </svg>
  )
}

export function MiniBars({
  points,
  color = 'color-mix(in oklab, var(--foreground) 22%, transparent)',
}: {
  points: number[]
  color?: string
}) {
  if (points.length === 0) return null
  const max = Math.max(1, ...points)
  const gap = 2
  const barW = Math.max(1, (VB_W - gap * (points.length - 1)) / points.length)
  return (
    <svg viewBox={`0 0 ${VB_W} ${VB_H}`} preserveAspectRatio="none" className="h-full w-full" aria-hidden="true">
      {points.map((value, index) => {
        const h = Math.max(1.5, (value / max) * (VB_H - 2))
        return (
          <rect
            key={index}
            x={index * (barW + gap)}
            y={VB_H - h}
            width={barW}
            height={h}
            rx={1}
            fill={color}
          />
        )
      })}
    </svg>
  )
}

export function ProgressRing({
  value,
  color = 'var(--accent)',
  size = 40,
}: {
  value: number
  color?: string
  size?: number
}) {
  const stroke = 4
  const radius = (size - stroke) / 2
  const circumference = 2 * Math.PI * radius
  const clamped = Math.min(1, Math.max(0, value))
  return (
    <svg width={size} height={size} viewBox={`0 0 ${size} ${size}`} aria-hidden="true">
      <circle
        cx={size / 2}
        cy={size / 2}
        r={radius}
        fill="none"
        stroke="var(--separator)"
        strokeWidth={stroke}
      />
      <circle
        cx={size / 2}
        cy={size / 2}
        r={radius}
        fill="none"
        stroke={color}
        strokeWidth={stroke}
        strokeLinecap="round"
        strokeDasharray={circumference}
        strokeDashoffset={circumference * (1 - clamped)}
        transform={`rotate(-90 ${size / 2} ${size / 2})`}
      />
    </svg>
  )
}

export function Meter({
  value,
  max,
  color = 'color-mix(in oklab, var(--foreground) 22%, transparent)',
}: {
  value: number
  max: number
  color?: string
}) {
  const pct = Math.min(1, Math.max(0, value / max)) * 100
  return (
    <div className="w-full" aria-hidden="true">
      <div className="bg-surface-secondary relative h-1.5 w-full overflow-hidden rounded-full">
        <span className="absolute inset-y-0 start-0 rounded-full" style={{ width: `${pct}%`, background: color }} />
      </div>
      <div className="text-muted mt-1 flex justify-between font-mono text-[10px]">
        <span>0</span>
        <span>{max}s</span>
      </div>
    </div>
  )
}
