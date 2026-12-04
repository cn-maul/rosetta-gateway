import type { ReactNode } from 'react'
import { Card } from '@heroui/react'

// 带标题的内容块（替代旧 .panel / .card 组合）。
interface SectionCardProps {
  title?: ReactNode
  description?: ReactNode
  actions?: ReactNode
  children: ReactNode
}

export function SectionCard({ title, description, actions, children }: SectionCardProps) {
  const hasHead = title !== undefined || actions !== undefined
  return (
    <Card className="gap-0 rounded-xl border border-separator bg-surface p-0 shadow-none">
      {hasHead ? (
        <Card.Header className="px-4 pt-4 pb-2">
          <div className="flex w-full flex-wrap items-center justify-between gap-3">
            <div>
              {title ? <Card.Title className="text-[13.5px] font-semibold tracking-tight">{title}</Card.Title> : null}
              {description ? <Card.Description className="text-[11.5px] text-muted">{description}</Card.Description> : null}
            </div>
            {actions ? <div className="flex flex-wrap items-center gap-2">{actions}</div> : null}
          </div>
        </Card.Header>
      ) : null}
      <Card.Content className={hasHead ? 'px-4 pb-4' : 'p-4'}>{children}</Card.Content>
    </Card>
  )
}
