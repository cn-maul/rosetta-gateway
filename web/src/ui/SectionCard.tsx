import type { ReactNode } from 'react'
import { Card } from '@heroui/react'

// 带标题的内容块（替代旧 .panel / .card 组合）。
interface SectionCardProps {
  title?: ReactNode
  actions?: ReactNode
  children: ReactNode
  className?: string
  contentClassName?: string
}

export function SectionCard({ title, actions, children, className = '', contentClassName = '' }: SectionCardProps) {
  const hasHead = title !== undefined || actions !== undefined
  return (
    <Card className={`section-card gap-0 rounded-xl border border-separator bg-surface p-0 shadow-none ${className}`}>
      {hasHead ? (
        <Card.Header className="px-5 pt-5 pb-3">
          <div className="flex w-full flex-wrap items-center justify-between gap-3">
            {title ? <Card.Title className="text-base font-semibold tracking-tight">{title}</Card.Title> : null}
            {actions ? <div className="flex flex-wrap items-center gap-2">{actions}</div> : null}
          </div>
        </Card.Header>
      ) : null}
      <Card.Content className={(hasHead ? 'px-5 pb-5' : 'p-5') + (contentClassName ? ' ' + contentClassName : '')}>
        {children}
      </Card.Content>
    </Card>
  )
}
