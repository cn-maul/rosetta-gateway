import { useCallback, useEffect, useRef, useState } from 'react'
import { Avatar, Button, Table } from '@heroui/react'
import { api } from '../api'
import { fmtNum, fmtTokens } from '../fmt'
import { rangeBounds } from '../range'
import { RequestGeneration } from '../asyncState'
import type { UsageByUserEntry } from '../types'
import { DataTable } from '../ui/DataTable'
import { StatStrip } from '../ui/StatStrip'
import { StatusChip } from '../ui/StatusChip'
import { CHART_COLORS } from '../ui/chart'
import { userInitial, userRowName, userRowTag } from '../userDisplay'

/**
 * 用量统计的「按用户」面板（管理员）：按用户统计请求数与 Token。
 *
 * 显示名/标记规则集中在 src/userDisplay.ts，
 * 但时间口径不同：这里跟着页面上的近 1/7/30 天走。
 * total 是后端给的有调用记录用户数，截断时必须显式说明 —— 否则「前 N 名」
 * 会被读成「全部用户」。
 */
const BY_USER_LIMIT = 200

export function UsageByUser({ days }: { days: number }) {
  const [rows, setRows] = useState<UsageByUserEntry[]>([])
  const [total, setTotal] = useState<number | null>(null)
  const [err, setErr] = useState('')
  const [loading, setLoading] = useState(true)
  const genRef = useRef(new RequestGeneration())

  const load = useCallback(async () => {
    const requests = genRef.current
    const generation = requests.begin()
    setLoading(true)
    setErr('')
    try {
      const { from, to } = rangeBounds(days)
      const page = await api.usageByUser(from, to, BY_USER_LIMIT)
      if (requests.isCurrent(generation)) {
        setRows(page.records)
        setTotal(page.total)
      }
    } catch (e) {
      if (!requests.isCurrent(generation)) return
      setErr('加载按用户统计失败：' + (e as Error).message)
      setRows([])
      setTotal(null)
    } finally {
      if (requests.isCurrent(generation)) setLoading(false)
    }
  }, [days])

  useEffect(() => {
    void load()
  }, [load])

  const truncated = total !== null && total > rows.length
  const totals = rows.reduce(
    (acc, row) => {
      acc.count += row.count
      acc.tokens += row.tokens
      return acc
    },
    { count: 0, tokens: 0 },
  )
  const maxTokens = rows.reduce((m, row) => Math.max(m, row.tokens), 0)

  return (
    <DataTable
      label="按用户用量统计"
      loading={loading}
      error={err}
      empty={rows.length === 0}
      emptyText="该时段没有用户调用记录"
      onRetry={load}
      toolbar={
        <div className="flex flex-col gap-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="text-muted text-xs">
              {truncated ? (
                <>
                  按用量展示前{" "}
                  <b className="text-foreground tabular-nums">{fmtNum(rows.length)}</b> 位，共{" "}
                  {fmtNum(total ?? 0)} 位用户
                </>
              ) : (
                <>当前区间共 {fmtNum(rows.length)} 位用户</>
              )}
            </div>
            <Button size="sm" variant="secondary" isDisabled={loading} onPress={load}>
              {loading ? '加载中…' : '刷新'}
            </Button>
          </div>
          <StatStrip
            className="lg:grid-cols-3"
            ariaLabel={truncated ? `前 ${rows.length} 位用户汇总，共 ${total} 位` : '当前范围汇总'}
            items={[
              { label: '请求', value: fmtNum(totals.count) },
              { label: 'Token', value: fmtTokens(totals.tokens) },
              {
                label: truncated ? '范围' : '用户',
                value: truncated
                  ? `${fmtNum(rows.length)} / ${fmtNum(total ?? 0)}`
                  : fmtNum(rows.length),
                hint: truncated ? '合计只覆盖当前展示的行' : '有调用记录的用户',
              },
            ]}
          />
          {truncated ? (
            <div
              className="text-muted border-separator bg-default-soft rounded-lg border px-2.5 py-1.5 text-xs"
              role="note"
            >
              按用量只显示前 {fmtNum(rows.length)} 位，共 {fmtNum(total ?? 0)} 位用户；上面的合计是这{' '}
              {fmtNum(rows.length)} 位的合计，不是整个区间的合计。
            </div>
          ) : null}
        </div>
      }
    >
      <Table>
        <Table.ScrollContainer>
          <Table.Content aria-label="按用户用量统计，可横向滚动">
            <Table.Header>
              <Table.Column isRowHeader>用户</Table.Column>
              <Table.Column className="text-right">调用次数</Table.Column>
              <Table.Column className="text-right">Tokens</Table.Column>
            </Table.Header>
            <Table.Body>
              {rows.map((r) => {
                const tag = userRowTag(r)
                return (
                  <Table.Row key={r.key || '__orphan__'}>
                    <Table.Cell>
                      <div className="flex items-center gap-2.5">
                        <Avatar size="sm">
                          <Avatar.Fallback>{userInitial(r)}</Avatar.Fallback>
                        </Avatar>
                        <div className="min-w-0">
                          <div className={`truncate text-sm font-semibold ${!r.user_name ? 'font-mono' : ''}`}>
                            {userRowName(r)}
                          </div>
                          {tag ? (
                            <div className="mt-1">
                              <StatusChip tone={tag.tone}>{tag.text}</StatusChip>
                            </div>
                          ) : null}
                        </div>
                      </div>
                    </Table.Cell>
                    <Table.Cell className="text-right tabular-nums">{fmtNum(r.count)}</Table.Cell>
                    <Table.Cell className="text-right tabular-nums">
                      <div className="text-sm font-semibold">{fmtTokens(r.tokens)}</div>
                      <div
                        aria-hidden="true"
                        className="bg-default-soft mt-1.5 h-1 overflow-hidden rounded-full"
                      >
                        <div
                          className="h-full rounded-full"
                          style={{
                            width: `${maxTokens > 0 ? Math.min(100, (r.tokens / maxTokens) * 100) : 0}%`,
                            background: CHART_COLORS.accent,
                          }}
                        />
                      </div>
                    </Table.Cell>
                  </Table.Row>
                )
              })}
            </Table.Body>
          </Table.Content>
        </Table.ScrollContainer>
      </Table>
    </DataTable>
  )
}
