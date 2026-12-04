import type { ReactNode } from 'react'

// 页面标题区：h1 + 副标题 + 右侧动作列（旧 .page-head 语义）。
export function PageHeader({
  title,
  sub,
  breadcrumb,
  actions,
}: {
  title: string
  sub?: ReactNode
  breadcrumb?: ReactNode
  actions?: ReactNode
}) {
  return (
    <header className="mb-5 flex flex-wrap items-center justify-between gap-3.5">
      <div>
        {breadcrumb ? <div className="mb-1">{breadcrumb}</div> : null}
        <h1 className="text-[22px] font-semibold tracking-tight leading-tight">{title}</h1>
        {sub ? <div className="text-muted mt-1 text-[12.5px]">{sub}</div> : null}
      </div>
      {actions ? <div className="flex flex-wrap items-center gap-2">{actions}</div> : null}
    </header>
  )
}
