import { Table } from '@heroui/react'
import { fmtNum, fmtSec, fmtSpeed } from '../../fmt'
import type { UsageGroupEntry } from '../../types'

/**
 * 模型速度清单：按输出速度降序，先把「谁在拖慢整体」摆到最上面。
 *
 * tps=0 表示没有可用的成功样本，不能读成「速度是 0」—— 显示成「—」，
 * 与 KPI 带同一口径。最多 10 行，完整清单仍由下方「分组明细」承担。
 */
export function ModelSpeedTable({ records }: { records: UsageGroupEntry[] }) {
  const rows = [...records].sort((a, b) => b.tps - a.tps).slice(0, 10)

  if (rows.length === 0) {
    return (
      <div className="text-muted flex min-h-[140px] items-center justify-center text-[12.5px]">
        所选区间没有模型速度样本
      </div>
    )
  }

  return (
    <Table>
      <Table.ScrollContainer>
        <Table.Content aria-label="模型速度" className="min-w-[520px]">
          <Table.Header>
            <Table.Column isRowHeader>模型</Table.Column>
            <Table.Column className="text-right">输出速度</Table.Column>
            <Table.Column className="text-right">首字耗时</Table.Column>
            <Table.Column className="text-right">请求数</Table.Column>
          </Table.Header>
          <Table.Body>
            {rows.map((r) => (
              <Table.Row key={r.key}>
                <Table.Cell className="max-w-64">
                  <div className="truncate text-sm font-semibold" title={r.name || r.key}>
                    {r.name || r.key || '未命名'}
                  </div>
                </Table.Cell>
                <Table.Cell className="text-right tabular-nums">
                  {r.tps > 0 ? `${fmtSpeed(r.tps)} t/s` : '—'}
                </Table.Cell>
                <Table.Cell className="text-right tabular-nums">
                  {r.n_ttfb > 0 ? `${fmtSec(r.avg_ttfb_ms)}s` : '—'}
                </Table.Cell>
                <Table.Cell className="text-right tabular-nums">{fmtNum(r.count)}</Table.Cell>
              </Table.Row>
            ))}
          </Table.Body>
        </Table.Content>
      </Table.ScrollContainer>
    </Table>
  )
}
