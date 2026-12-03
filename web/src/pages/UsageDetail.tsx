import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useSearchParams } from 'react-router-dom'
import {
  Button,
  Input,
  ListBox,
  ListBoxItem,
  Select,
  SelectIndicator,
  SelectPopover,
  SelectTrigger,
  SelectValue,
  Table,
  TextField,
  toast,
} from '@heroui/react'
import { api, isAdmin } from '../api'
import { effortLabel, effortTitle, effortTone } from '../effortTone'
import { fmtMoney, fmtNum, fmtSec, fmtSpeed, fmtTimeFull, fmtTokens, statusLabel } from '../fmt'
import { protocolLabel } from '../protocols'
import { parseRouteTrace } from '../routeTrace'
import type { AccessKey, User, UsageHistoryEntry } from '../types'
import { DataTable } from '../ui/DataTable'
import { StatusChip } from '../ui/StatusChip'
import { keyName, newInputTokens, statusTone, totalTimeTone, upstreamName, UsageDetailDrawer } from '../components/UsageDetailDrawer'
import { oneOfInt, readPref, writePref } from '../ui/usePersistedState'

/**
 * 调用日志（/history）。全部查询状态都在 URL 上：status/model/key/user/page/size。
 * 输入框只保留草稿；实际请求、分页与 CSV 始终来自 URL 中已应用的条件。
 */

const STATUSES = [
  { value: 'ok', label: '正常' },
  { value: 'error', label: '失败' },
  { value: 'truncated', label: '截断' },
  { value: 'overflow', label: '超限' },
  { value: 'canceled', label: '已取消' },
  { value: 'timeout', label: '网关超时' },
]

const SIZES = [20, 50, 100]

/** 首字超过 10s 红，5–10s 橙，5s 内绿；没有样本保持中性。 */
function timingTitle(h: UsageHistoryEntry): string {
  return `首字 ${h.ttfb_ms > 0 ? fmtSec(h.ttfb_ms) + ' 秒' : '无样本'} | 总耗时 ${h.latency_ms > 0 ? fmtSec(h.latency_ms) + ' 秒' : '无样本'}`
}

function upstreamNameTitle(h: UsageHistoryEntry): string {
  // 已删除的上游：名字是当时固化的，仍然显示，但在 title 里说明它已经不在了，
  // 免得有人照着这个名字去「上游服务」页找。
  const gone = h.provider_deleted ? '（该上游已被删除）' : ''
  const idPart = h.provider_id ? `（provider_id: ${h.provider_id}）` : ''
  if (h.provider_name) return h.provider_name + idPart + gone
  if (h.provider_id) return `旧记录未固化上游名称，provider_id: ${h.provider_id}` + gone
  return '这条记录没有归因到具体上游'
}

/** 日期与时分秒分两行：整串横排要占 180px，1280 宽的笔记本屏放不下右侧列。 */
function TimeCell({ text }: { text: string }) {
  const [date, clock] = text.split(' ')
  return (
    <span className="flex flex-col font-mono leading-tight">
      <span>{date}</span>
      <span className="text-muted tabular-nums">{clock}</span>
    </span>
  )
}

/** 速度格：tps = 0 表示没有可计算样本（上游未报 usage / 错误请求），
 * 不是「速度为零」。所以显示 —，不能把 0 直接印出来。 */
function speedText(h: UsageHistoryEntry): string {
  return h.tps > 0 ? fmtSpeed(h.tps) + ' t/s' : '—'
}

function statusHint(h: UsageHistoryEntry): string {
  const parts = [statusLabel(h.status)]
  if (h.http_status > 0) parts.push('HTTP ' + h.http_status)
  if (h.error_code) parts.push(h.error_code)
  return parts.join(' · ')
}

function tokenTitle(h: UsageHistoryEntry): string {
  return (
    '新增输入 ' + fmtNum(newInputTokens(h)) +
    ' · 输出 ' + fmtNum(h.output_tokens) +
    ' · 缓存命中 ' + fmtNum(h.cached_tokens) +
    ' · 缓存写入 ' + fmtNum(h.cached_creation_tokens) +
    ' · 推理 ' + fmtNum(h.reasoning_tokens) +
    ' · 总计 ' + fmtNum(h.total_tokens)
  )
}

function traceNodeTone(step: ReturnType<typeof parseRouteTrace>[number]): string {
  if (!step.parsed) return 'text-muted'
  if (step.outcome === 'ok') return 'text-success'
  if (step.outcome === 'skip') return 'text-muted'
  return 'text-danger'
}

/** 视口断点。表格列必须按断点**增删列**而不是给单元格加 hidden：
 *  react-aria 的 Table 用 grid 布局，display:none 的格子会留下空列轨道，
 *  行与表头之间还会错位。 */
function useMinWidth(query: string): boolean {
  const [match, setMatch] = useState(() =>
    typeof window === 'undefined' ? true : window.matchMedia(query).matches,
  )
  useEffect(() => {
    const mq = window.matchMedia(query)
    const onChange = (e: MediaQueryListEvent) => setMatch(e.matches)
    setMatch(mq.matches)
    mq.addEventListener('change', onChange)
    return () => mq.removeEventListener('change', onChange)
  }, [query])
  return match
}

function PathFlow({ entry }: { entry: UsageHistoryEntry }) {
  const steps = useMemo(() => parseRouteTrace(entry.route_trace), [entry])
  if (!steps.length) return null
  return (
    <span className="flex flex-wrap items-center gap-1.5">
      {steps.map((step, i) => (
        <span key={i} className="flex items-center gap-1.5">
          {i > 0 ? <span aria-hidden="true" className="text-muted">→</span> : null}
          <span className={traceNodeTone(step)} title={step.parsed ? undefined : step.raw}>
            {step.parsed ? step.provider : '旧记录'}
          </span>
        </span>
      ))}
    </span>
  )
}

export function UsageDetail({
  days,
  span,
}: {
  days: number
  span?: { from: number; to: number }
}) {
  // 普通用户看的是「我自己调了哪些路由」，后台怎么转发跟他的排障无关：
  // 上游那一列整列不渲染，模型只显示路由名（public_model），不露背后实际模型。
  const admin = isAdmin()
  const [searchParams, setSearchParams] = useSearchParams()
  const [rows, setRows] = useState<UsageHistoryEntry[]>([])
  const [total, setTotal] = useState(0)
  const [loading, setLoading] = useState(true)
  const [err, setErr] = useState('')
  const [keys, setKeys] = useState<AccessKey[]>([])
  const [keyError, setKeyError] = useState('')
  // 归属用户筛选只给管理员：普通用户的结果集本来就只有自己，
  // 多一个恒等于「我自己」的下拉没有信息量。
  const [users, setUsers] = useState<User[]>([])
  const [userError, setUserError] = useState('')
  const [selected, setSelected] = useState<UsageHistoryEntry | null>(null)
  const [exporting, setExporting] = useState(false)
  const [exportNotice, setExportNotice] = useState('')
  const [loadedPage, setLoadedPage] = useState(1)
  const [loadedDays, setLoadedDays] = useState(days)
  const [loadedSpan, setLoadedSpan] = useState(span)
  const [fStatus, setFStatus] = useState('')
  const [fModel, setFModel] = useState('')
  const [fKey, setFKey] = useState('')
  const [fUser, setFUser] = useState('')
  // 窄屏优先保留「哪条请求 / 成没成 / 多久 / 用了多少」，其余列按宽度补回。
  const showKey = useMinWidth('(min-width: 768px)')
  // 11 列在 1024px 就全开时，长模型名（DeepSeek-V4.1-Flash 这类）会被压成
  // 一字一行，连「上游」表头都竖排。宽列必须等到真正放得下再出现。
  const showLg = useMinWidth('(min-width: 1280px)')
  const showXl = useMinWidth('(min-width: 1440px)')
  const show2xl = useMinWidth('(min-width: 1536px)')

  const queryText = (key: string) => searchParams.get(key) ?? ''
  const request = useMemo(() => {
    const status = queryText('status')
    const size = Number(queryText('size'))
    return {
      status: STATUSES.some((s) => s.value === status) ? status : '',
      model: queryText('model').trim(),
      keyId: queryText('key'),
      userId: queryText('user'),
      page: Math.max(1, Math.min(1000000, Math.floor(Number(queryText('page'))) || 1)),
      // 每页条数没写在 URL 上时用上次的选择（URL 带 size 的分享链接照旧优先）。
      size: SIZES.includes(size) ? size : readPref('history.size', 20, oneOfInt(SIZES)),
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [searchParams])

  const totalPages = Math.max(1, Math.ceil(total / request.size))
  const reqSeq = useRef(0)

  // 输入框保留草稿；URL 条件变化（含外部跳转）时把草稿拉回与 URL 一致。
  useEffect(() => {
    setFStatus(request.status)
    setFModel(request.model)
    setFKey(request.keyId)
    setFUser(request.userId)
  }, [request.status, request.model, request.keyId, request.userId])

  const pushQuery = useCallback(
    (patch: Record<string, string | undefined>) => {
      const sp = new URLSearchParams(searchParams)
      for (const [k, v] of Object.entries(patch)) {
        if (v === undefined || v === '') sp.delete(k)
        else sp.set(k, v)
      }
      setSearchParams(sp)
    },
    [searchParams, setSearchParams],
  )

  const filters = (status: string, model: string, keyId: string, userId: string) => ({
    status: status || undefined,
    model: model || undefined,
    keyId: keyId || undefined,
    userId: userId || undefined,
  })

  const load = useCallback(async () => {
    const seq = ++reqSeq.current
    const r = request
    setLoading(true)
    setErr('')
    try {
      const result = await api.usageHistory(
        days,
        r.size,
        (r.page - 1) * r.size,
        filters(r.status, r.model, r.keyId, r.userId),
        span,
      )
      if (seq !== reqSeq.current) return
      const last = Math.max(1, Math.ceil(result.total / r.size))
      if (r.page > last) {
        pushQuery({ page: last === 1 ? undefined : String(last) })
        return
      }
      setRows(result.records)
      setTotal(result.total)
      setLoadedPage(r.page)
      setLoadedDays(days)
      setLoadedSpan(span)
    } catch (e) {
      if (seq === reqSeq.current && (e as { status?: number }).status !== 401) {
        setErr('调用日志加载失败：' + (e as Error).message)
      }
    } finally {
      if (seq === reqSeq.current) setLoading(false)
    }
  }, [days, request, pushQuery, span])

  useEffect(() => {
    void load()
    return () => {
      ++reqSeq.current
    }
  }, [load])

  const applyFilters = useCallback(
    (override?: { status?: string; model?: string; key?: string; user?: string }) => {
      const status = override?.status ?? fStatus
      const model = (override?.model ?? fModel).trim()
      const key = override?.key ?? fKey
      const user = override?.user ?? fUser
      const changed =
        status !== request.status ||
        model !== request.model ||
        key !== request.keyId ||
        user !== request.userId
      if (!changed) {
        void load()
        return
      }
      pushQuery({
        status: status || undefined,
        model: model || undefined,
        key: key || undefined,
        user: user || undefined,
        page: undefined,
      })
    },
    [fStatus, fModel, fKey, fUser, request, load, pushQuery],
  )

  const onModelBlur = () => {
    if (fModel.trim() !== request.model) applyFilters()
  }

  const resetFilters = () => {
    setFStatus('')
    setFModel('')
    setFKey('')
    setFUser('')
    applyFilters({ status: '', model: '', key: '', user: '' })
  }

  const go = (page: number) => {
    if (loading || page < 1 || page > totalPages) return
    pushQuery({ page: page === 1 ? undefined : String(page) })
  }

  const loadKeys = useCallback(async () => {
    setKeyError('')
    try {
      setKeys(await api.keys())
    } catch {
      setKeyError('密钥筛选暂不可用')
    }
  }, [])

  useEffect(() => {
    void loadKeys()
  }, [loadKeys])

  const loadUsers = useCallback(async () => {
    if (!admin) return
    setUserError('')
    try {
      setUsers(await api.users())
    } catch {
      setUserError('用户筛选暂不可用')
    }
  }, [admin])

  useEffect(() => {
    void loadUsers()
  }, [loadUsers])

  const exportCSV = async () => {
    setExporting(true)
    try {
      // 草稿还没应用时先写回 URL（分页会随之清掉），CSV 始终按草稿条件导。
      applyFilters()
      const result = await api.exportUsageCSV(days, filters(fStatus, fModel.trim(), fKey, fUser), span)
      if (result.truncated) {
        setExportNotice(
          (result.total === undefined ? '' : '共 ' + fmtNum(result.total) + ' 条，') +
            '本次仅导出最近 1,000 条。请缩小时间范围或增加筛选后重新导出。',
        )
      } else {
        setExportNotice('')
        toast.success('CSV 已开始下载')
      }
    } catch (e) {
      if ((e as { status?: number }).status !== 401) toast.danger('导出失败：' + (e as Error).message)
    } finally {
      setExporting(false)
    }
  }

  const windowText = loadedSpan
    ? `${fmtTimeFull(loadedSpan.from)} 至 ${fmtTimeFull(loadedSpan.to)}`
    : `近 ${loadedDays} 天`
  const errText = err + (rows.length ? `（${windowText}，第 ${loadedPage} 页）` : '')

  /** 密钥下拉的展示名。密钥名没有唯一约束，两个用户都建一把「主力」时
   *  只写名字会得到两个完全相同的选项 —— 选中哪一个都是猜。归属用户是
   *  唯一可靠的区分维度，因此在列表里名字唯一的正常情况不额外加噪声，
   *  重名时才补上归属。 */
  const duplicateKeyNames = useMemo(() => {
    const seen = new Set<string>()
    const dup = new Set<string>()
    for (const k of keys) {
      const name = k.name || k.key_prefix
      if (seen.has(name)) dup.add(name)
      seen.add(name)
    }
    return dup
  }, [keys])

  /** 按用户筛选后，密钥下拉只列这个人的密钥 —— 否则「选了张三，
   *  下拉里却还有李四的 key」会让下一步筛出空集，而界面不会解释原因。 */
  const keyOptions = useMemo(
    () => (fUser ? keys.filter((k) => k.user_id === fUser) : keys),
    [keys, fUser],
  )

  const toolbar = (
    <>
      <div className="mb-4 flex flex-wrap items-center gap-2.5">
        <Select
          aria-label="请求状态"
          className="w-[120px] min-w-[104px] flex-1 basis-[104px]"
          selectedKey={fStatus}
          onSelectionChange={(key) => {
            const v = key === null ? '' : String(key)
            setFStatus(v)
            applyFilters({ status: v })
          }}
        >
          <SelectTrigger>
            <SelectValue />
            <SelectIndicator />
          </SelectTrigger>
          <SelectPopover>
            <ListBox aria-label="请求状态">
              <ListBoxItem id="" className="text-muted">全部状态</ListBoxItem>
              {STATUSES.map((s) => (
                <ListBoxItem key={s.value} id={s.value}>{s.label}</ListBoxItem>
              ))}
            </ListBox>
          </SelectPopover>
        </Select>
        <TextField
          aria-label="公开模型名"
          value={fModel}
          onChange={setFModel}
          className="min-w-[176px] flex-[1.6] basis-[200px]"
        >
          <Input
            placeholder="公开模型名（精确匹配）"
            className="font-mono"
            autoComplete="off"
            onBlur={onModelBlur}
            onKeyDown={(e) => {
              // isComposing：中文/日文输入法组词时按 Enter 是「选字」，
              // 不该当成提交，否则会把还没上屏的模型名直接 blur 掉。
              if (e.key === 'Enter' && !e.nativeEvent.isComposing) onModelBlur()
            }}
          />
        </TextField>
        {admin ? (
          <Select
            aria-label="归属用户"
            className="w-[150px] min-w-[128px] flex-1 basis-[128px]"
            isDisabled={!!userError}
            selectedKey={fUser}
            onSelectionChange={(key) => {
              const v = key === null ? '' : String(key)
              setFUser(v)
              // 换人时清掉密钥条件：上一把 key 属于别人，留着两个条件
              // 同时生效只会得到空集，而空集看起来像「这个人没有调用」。
              setFKey('')
              applyFilters({ user: v, key: '' })
            }}
          >
            <SelectTrigger>
              <SelectValue />
              <SelectIndicator />
            </SelectTrigger>
            <SelectPopover>
              <ListBox aria-label="归属用户">
                <ListBoxItem id="" className="text-muted">全部用户</ListBoxItem>
                {users.map((u) => (
                  <ListBoxItem key={u.id} id={u.id}>
                    {u.username}
                    {u.role === 'admin' ? '（管理员）' : ''}
                  </ListBoxItem>
                ))}
              </ListBox>
            </SelectPopover>
          </Select>
        ) : null}
        <Select
          aria-label="调用密钥"
          className="w-[190px] min-w-[150px] flex-1 basis-[160px]"
          isDisabled={!!keyError}
          selectedKey={fKey}
          onSelectionChange={(key) => {
            const v = key === null ? '' : String(key)
            setFKey(v)
            applyFilters({ key: v })
          }}
        >
          <SelectTrigger>
            <SelectValue />
            <SelectIndicator />
          </SelectTrigger>
          <SelectPopover>
            <ListBox aria-label="调用密钥">
              <ListBoxItem id="" className="text-muted">全部密钥</ListBoxItem>
              {keyOptions.map((k) => (
                <ListBoxItem key={k.id} id={k.id}>
                  {k.name || k.key_prefix}
                  {duplicateKeyNames.has(k.name || k.key_prefix)
                    ? `（${k.username || k.user_id || '无归属'}）`
                    : ''}
                </ListBoxItem>
              ))}
            </ListBox>
          </SelectPopover>
        </Select>
        <Button variant="ghost" size="sm" onPress={resetFilters}>重置</Button>
      </div>
      <div className="mb-4 flex flex-wrap items-center justify-between gap-3 text-xs text-muted">
        <span>按时间倒序 · 共 {fmtNum(total)} 条</span>
        <div className="flex items-center gap-2.5">
          <Select
            aria-label="每页条数"
            className="w-[110px]"
            selectedKey={String(request.size)}
            onSelectionChange={(key) => {
              if (key !== null) {
                writePref('history.size', Number(key))
                pushQuery({ size: String(key), page: undefined })
              }
            }}
          >
            <SelectTrigger>
              <SelectValue />
              <SelectIndicator />
            </SelectTrigger>
            <SelectPopover>
              <ListBox aria-label="每页条数">
                {SIZES.map((n) => (
                  <ListBoxItem key={n} id={String(n)}>{n} 条/页</ListBoxItem>
                ))}
              </ListBox>
            </SelectPopover>
          </Select>
          <Button variant="secondary" size="sm" isDisabled={exporting || loading} onPress={() => void exportCSV()}>
            {exporting ? '导出中…' : '导出 CSV'}
          </Button>
          <Button variant="secondary" size="sm" isDisabled={loading} onPress={() => void load()}>刷新</Button>
        </div>
      </div>
      {keyError ? (
        <p className="mb-4 flex items-center gap-2 rounded-lg bg-warning-soft px-3.5 py-2 text-xs text-warning-foreground" role="status">
          {keyError}
          <Button variant="tertiary" size="sm" onPress={() => void loadKeys()}>重试</Button>
        </p>
      ) : null}
      {userError ? (
        <p className="mb-4 flex items-center gap-2 rounded-lg bg-warning-soft px-3.5 py-2 text-xs text-warning-foreground" role="status">
          {userError}
          <Button variant="tertiary" size="sm" onPress={() => void loadUsers()}>重试</Button>
        </p>
      ) : null}
      {exportNotice ? (
        <p className="mb-4 rounded-lg bg-warning-soft px-3.5 py-2 text-xs text-warning-foreground" role="alert">
          {exportNotice}
        </p>
      ) : null}
    </>
  )

  const footer = (
    <div className="flex items-center justify-center gap-2 py-2">
      <Button variant="secondary" size="sm" isDisabled={request.page <= 1 || loading} onPress={() => go(1)}>首页</Button>
      <Button variant="secondary" size="sm" isDisabled={request.page <= 1 || loading} onPress={() => go(request.page - 1)}>上一页</Button>
      <span className="text-xs tabular-nums text-muted">第 {request.page} / {totalPages} 页</span>
      <Button variant="secondary" size="sm" isDisabled={request.page >= totalPages || loading} onPress={() => go(request.page + 1)}>下一页</Button>
      <Button variant="secondary" size="sm" isDisabled={request.page >= totalPages || loading} onPress={() => go(totalPages)}>末页</Button>
    </div>
  )

  return (
    <div>
      <DataTable
        label="调用日志"
        loading={loading}
        error={err ? errText : ''}
        hasData={rows.length > 0}
        empty={!rows.length}
        emptyText="当前条件下没有调用记录"
        onRetry={() => void load()}
        toolbar={toolbar}
        footer={footer}
      >
        <Table aria-label="调用日志">
          <Table.ScrollContainer>
            <Table.Content
              className={
                showLg
                  ? 'min-w-[1130px] text-[13px]'
                  : 'min-w-[760px] text-[13px] [&_td]:px-2.5 [&_th]:px-2.5'
              }
            >
              <Table.Header>
                <Table.Column isRowHeader className="min-w-[104px] whitespace-nowrap">请求时间</Table.Column>
                <Table.Column className="min-w-[150px]">模型</Table.Column>
                <Table.Column className="whitespace-nowrap">状态</Table.Column>
                {admin ? <Table.Column className="min-w-[96px] whitespace-nowrap">上游</Table.Column> : null}
                <Table.Column className="whitespace-nowrap">耗时</Table.Column>
                {admin ? <Table.Column className="whitespace-nowrap">用户</Table.Column> : null}
                {showKey ? <Table.Column className="whitespace-nowrap">密钥</Table.Column> : null}
                <Table.Column className="min-w-[112px] whitespace-nowrap">Token 用量</Table.Column>
                {showLg ? <Table.Column className="whitespace-nowrap">费用</Table.Column> : null}
                {showXl ? <Table.Column className="whitespace-nowrap">模式</Table.Column> : null}
                {showLg ? <Table.Column className="whitespace-nowrap">协议</Table.Column> : null}
                {show2xl ? <Table.Column className="whitespace-nowrap">速度</Table.Column> : null}
                {show2xl ? <Table.Column className="whitespace-nowrap">请求 IP</Table.Column> : null}
              </Table.Header>
              <Table.Body>
                {rows.map((h, i) => (
                  <Table.Row key={h.ts + ':' + i}>
                    <Table.Cell className="whitespace-nowrap">
                      <TimeCell text={fmtTimeFull(h.ts)} />
                    </Table.Cell>
                    <Table.Cell className="min-w-0">
                      <span className="flex min-w-0 flex-col">
                        <span className="truncate font-mono" title={h.public_model || '—'}>{h.public_model || '—'}</span>
                        {admin ? (
                          <span className="truncate font-mono text-[11.5px] text-muted" title={h.upstream_model || '实际模型未记录'}>
                            {h.upstream_model || '实际模型未记录'}
                          </span>
                        ) : null}
                      </span>
                    </Table.Cell>
                    <Table.Cell>
                      {h.status === 'ok' ? (
                        <span title={statusHint(h)} className="flex flex-col items-start gap-1 whitespace-nowrap">
                          <StatusChip tone={statusTone(h.status)}>{statusLabel(h.status)}</StatusChip>
                          {h.http_status > 0 ? <span className="text-[11px] text-muted">HTTP {h.http_status}</span> : null}
                        </span>
                      ) : (
                        <Button
                          variant="ghost"
                          size="sm"
                          aria-label={'查看' + statusLabel(h.status) + '错误详情'}
                          onPress={() => setSelected(h)}
                        >
                          <span title={statusHint(h) + ' · 点击查看错误详情'} className="flex flex-col items-start gap-1 whitespace-nowrap">
                            <StatusChip tone={statusTone(h.status)}>{statusLabel(h.status)}</StatusChip>
                            {h.http_status > 0 ? <span className="text-[11px] text-muted">HTTP {h.http_status}</span> : null}
                          </span>
                        </Button>
                      )}
                    </Table.Cell>
                    {admin ? (
                      <Table.Cell className="whitespace-nowrap">
                        {parseRouteTrace(h.route_trace).length ? (
                          <PathFlow entry={h} />
                        ) : (
                          <span title={upstreamNameTitle(h)} className="flex flex-col">
                            <span>{upstreamName(h)}</span>
                            {!h.provider_name && h.provider_id ? (
                              <span className="text-[11px] text-muted">名称未固化</span>
                            ) : h.provider_deleted ? (
                              <span className="text-[11px] text-warning">上游已删除</span>
                            ) : null}
                          </span>
                        )}
                      </Table.Cell>
                    ) : null}
                    <Table.Cell>
                      <span title={timingTitle(h)} className="flex items-center gap-1.5 tabular-nums">
                        <span className={h.ttfb_ms <= 0 ? 'text-muted' : h.ttfb_ms <= 5000 ? 'text-success' : h.ttfb_ms <= 10000 ? 'text-warning' : 'text-danger'}>
                          {h.ttfb_ms > 0 ? fmtSec(h.ttfb_ms) : '—'}
                        </span>
                        <span className="text-muted">/</span>
                        <span className={totalTimeTone(h)}>
                          {h.latency_ms > 0 ? fmtSec(h.latency_ms) : '—'}
                        </span>
                      </span>
                    </Table.Cell>
                    {admin ? (
                      <Table.Cell>
                        <span title={h.user_id || '这条记录没有归属用户'}>
                          {h.user_name || h.user_id || '无归属'}
                        </span>
                      </Table.Cell>
                    ) : null}
                    {showKey ? (
                      <Table.Cell>
                        <span title={keyName(h) + (h.user_name || h.user_id ? `（归属 ${h.user_name || h.user_id}）` : '')}>
                          {keyName(h)}
                        </span>
                      </Table.Cell>
                    ) : null}
                    <Table.Cell>
                      <span title={tokenTitle(h)} className="flex flex-col">
                        <span className="tabular-nums">
                          <span aria-hidden="true" className="text-muted">↑</span>
                          <span className="sr-only">输入</span> {fmtTokens(newInputTokens(h))}{' '}
                          <span aria-hidden="true" className="text-muted">↓</span>
                          <span className="sr-only">输出</span> {fmtTokens(h.output_tokens)}
                        </span>
                        <span className="text-[11px] text-muted">缓存命中 {fmtTokens(h.cached_tokens)}</span>
                      </span>
                    </Table.Cell>
                    {showLg ? <Table.Cell>¥{fmtMoney(h.cost)}</Table.Cell> : null}
                    {showXl ? (
                      <Table.Cell>
                        <span className="flex flex-col items-start gap-1">
                          <StatusChip tone={h.stream ? 'info' : 'dim'}>{h.stream ? '流式' : '非流式'}</StatusChip>
                          {h.effort ? (
                            <StatusChip tone={effortTone(h.effort)} title={effortTitle(h.effort)}>
                              {effortLabel(h.effort)}
                            </StatusChip>
                          ) : null}
                        </span>
                      </Table.Cell>
                    ) : null}
                    {showLg ? (
                      <Table.Cell>
                        <span title={`上行协议：${protocolLabel(h.upstream_protocol, '未记录')}；下行协议：${protocolLabel(h.ingress_protocol, '未记录')}`} className="flex flex-col gap-0.5 text-[11.5px]">
                          <span className="flex items-center gap-1.5">
                            <span aria-hidden="true" className="text-muted">↑</span>
                            <span className="sr-only">上行</span>
                            <span className="font-mono">{protocolLabel(h.upstream_protocol, '未记录')}</span>
                          </span>
                          <span className="flex items-center gap-1.5">
                            <span aria-hidden="true" className="text-muted">↓</span>
                            <span className="sr-only">下行</span>
                            <span className="font-mono">{protocolLabel(h.ingress_protocol, '未记录')}</span>
                          </span>
                        </span>
                      </Table.Cell>
                    ) : null}
                    {show2xl ? <Table.Cell>{speedText(h)}</Table.Cell> : null}
                    {show2xl ? (
                      <Table.Cell>
                        <span className="font-mono" title={h.request_ip || '未记录'}>{h.request_ip || '—'}</span>
                      </Table.Cell>
                    ) : null}
                  </Table.Row>
                ))}
              </Table.Body>
            </Table.Content>
          </Table.ScrollContainer>
        </Table>
      </DataTable>
      <UsageDetailDrawer entry={selected} onClose={() => setSelected(null)} />
    </div>
  )
}
