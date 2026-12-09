import type { ReactNode } from 'react'

// 页面标题区：h1 + 副标题 + 右侧动作列（旧 .page-head 语义）。
export function PageHeader({
  title,
  sub,
  breadcrumb,
  actions,
  className = 'mb-6',
}: {
  title: string
  sub?: ReactNode
  breadcrumb?: ReactNode
  actions?: ReactNode
  className?: string
}) {
  return (
    <header className={`flex flex-wrap items-end justify-between gap-4 ${className}`}>
      <div className="min-w-0">
        <div className="page-kicker" aria-hidden="true">
          <span />
          <span />
          <span />
        </div>
        {breadcrumb ? <div className="mb-1">{breadcrumb}</div> : null}
        <h1 className="text-[clamp(1.65rem,3vw,2.2rem)] font-semibold tracking-tight leading-tight wrap-anywhere">{title}</h1>
        {sub ? <div className="text-muted mt-2 text-sm leading-relaxed">{sub}</div> : null}
      </div>
      {actions ? <div className="flex flex-wrap items-center gap-2">{actions}</div> : null}
    </header>
  )
}
