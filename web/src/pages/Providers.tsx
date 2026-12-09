import { useEffect, useMemo, useRef, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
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
  Switch,
  Table,
  TextField,
  toast,
} from '@heroui/react'
import { api } from '../api'
import { ProviderFormModal } from '../components/provider/ProviderFormModal'
import { NETWORK_DIRECT_ID, useNetworks } from '../useNetworks'
import { PROTOCOL_TONES, protocolLabel } from '../protocols'
import { PageHeader } from '../ui/PageHeader'
import { DataTable } from '../ui/DataTable'
import { StatusChip } from '../ui/StatusChip'
import { confirmBox } from '../ui/confirm'
import type { Provider } from '../types'

const is401 = (e: unknown): boolean => (e as { status?: number }).status === 401

/**
 * 上游服务页（语义对齐旧 Providers.vue）：搜索 + 状态筛选 + 列表 +
 * 新建弹窗 + 行内启停/删除。列表仅取摘要，凭据与模型请求留在
 * 上游详情页。q/status 都在 URL query 上，刷新与分享不丢口径。
 */

const STATUS_OPTIONS = [
  { key: '', label: '全部状态' },
  { key: 'ready', label: '凭据就绪' },
  { key: 'unready', label: '未就绪' },
  { key: 'disabled', label: '已停用' },
  { key: 'unknown', label: '状态未知' },
]

function providerState(p: Provider): 'ready' | 'unready' | 'disabled' | 'unknown' {
  return !p.enabled ? 'disabled' : p.ready === false ? 'unready' : p.ready === true ? 'ready' : 'unknown'
}
function readyLabel(p: Provider): string {
  if (!p.enabled) return '已停用'
  return p.ready === true ? '凭据就绪' : p.ready === false ? '未就绪' : '状态未知'
}

function readyTone(p: Provider): 'ok' | 'warn' | 'err' | 'dim' {
  if (!p.enabled) return 'dim'
  return p.ready === true ? 'ok' : p.ready === false ? 'err' : 'warn'
}

function isDirectProvider(p: Provider): boolean {
  return !p.network_id || p.network_id === NETWORK_DIRECT_ID
}

export function Providers() {
  const [searchParams, setSearchParams] = useSearchParams()
  const navigate = useNavigate()

  const [loading, setLoading] = useState(true)
  const [err, setErr] = useState('')
  const [providers, setProviders] = useState<Provider[]>([])
  const [pending, setPending] = useState<Set<string>>(new Set())
  const [createOpen, setCreateOpen] = useState(false)
  const loadSeqRef = useRef(0)
  // 连接协议实测：`testingAll` 是顶部「测试全部连接」，`testingConn` 是行内单测。
  // 绿点读的是 providers.connection_health，必须真的探一次才有结论。
  const [testingAll, setTestingAll] = useState(false)
  const [testingConn, setTestingConn] = useState<Set<string>>(new Set())
  // 从未测过连接的上游，进页面后自动补测一次：绿点本该是「事实」，
  // 不该要求用户先知道去哪个按钮点。结果落库，之后不再重复。
  const [autoProbing, setAutoProbing] = useState(false)
  const autoProbedRef = useRef<Set<string>>(new Set())

  // 网络清单不参与 load() 的成败判定：它只是展示辅助（行内的网络名与
  // 新建表单的下拉），读不到时那两处退化即可，不该让整页变成错误态。
  const { networks, load: loadNetworks } = useNetworks()

  const q = searchParams.get('q') ?? ''
  const status = searchParams.get('status') ?? ''

  // 搜索框走本地草稿 + 200ms 防抖回写 URL，避免每敲一键压一条历史。
  const [searchDraft, setSearchDraft] = useState(q)
  const debounceRef = useRef<number | undefined>(undefined)
  useEffect(() => {
    setSearchDraft(q)
  }, [q])
  useEffect(() => {
    if (searchDraft === q) return
    window.clearTimeout(debounceRef.current)
    debounceRef.current = window.setTimeout(() => {
      setSearchParams((prev) => {
        const next = new URLSearchParams(prev)
        if (searchDraft) next.set('q', searchDraft)
        else next.delete('q')
        return next
      })
    }, 200)
    return () => window.clearTimeout(debounceRef.current)
  }, [searchDraft, q, setSearchParams])

  const networkLabel = useMemo(() => {
    const map: Record<string, string> = {}
    for (const n of networks) map[n.id] = n.name
    return (id: string) => map[id] ?? id.slice(0, 8)
  }, [networks])

  const filtered = useMemo(
    () =>
      providers.filter((p) => {
        const needle = q.trim().toLowerCase()
        const matches =
          !needle ||
          [
            p.name,
            p.slug,
            p.endpoint,
            p.protocol,
            protocolLabel(p.protocol),
            isDirectProvider(p) ? '直连' : `代理 ${networkLabel(p.network_id)}`,
          ].some((v) => v.toLowerCase().includes(needle))
        return matches && (!status || status === providerState(p))
      }),
    [providers, q, status, networkLabel],
  )

  const load = async () => {
    const seq = ++loadSeqRef.current
    setLoading(true)
    setErr('')
    try {
      const result = await api.providers()
      if (seq === loadSeqRef.current) setProviders(result)
    } catch (e) {
      if (seq !== loadSeqRef.current) return
      if (is401(e)) return
      // 失败必须留下可见错误态：呈现成「暂无数据」会让运维误判为无流量，
      // 从而排除掉网关/上游故障这个真正的方向。
      setErr('加载上游失败：' + (e as Error).message)
      toast.danger('加载失败：' + (e as Error).message)
    } finally {
      if (seq === loadSeqRef.current) setLoading(false)
    }
  }

  useEffect(() => {
    void load()
    void loadNetworks()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  /**
   * 自动补测「还没有连接健康记录」的上游。
   *
   * 为什么值得在列表页自动做：绿点的语义是「这条协议实测通过」，而用户
   * 面对一张全灰的表并不知道要先点测试。自动测一次、结果落库，之后每次
   * 进页面都直接是绿的，且**不会重复外呼**（有记录就不再测）。
   *
   * 上限 20 个、并发 2：一次性把几十个上游全打一遍既没必要，也可能把
   * 弱上游打出 429。失败不弹 toast（后台行为），下次刷新会再试。
   */
  useEffect(() => {
    if (loading || providers.length === 0) return
    const pending = providers
      .filter((provider) => !provider.connection_health || Object.keys(provider.connection_health).length === 0)
      .filter((provider) => !autoProbedRef.current.has(provider.id))
      .slice(0, 20)
    if (pending.length === 0) return
    // 先登记再发请求：effect 会在 load() 后重跑，不先登记会重复探测。
    for (const provider of pending) autoProbedRef.current.add(provider.id)

    let cancelled = false
    const queue = pending.slice()
    const worker = async () => {
      for (;;) {
        const provider = queue.shift()
        if (!provider || cancelled) return
        try {
          await api.testProviderConnections(provider.id)
        } catch {
          // 后台探测失败不打扰用户：没有记录的话下次进页面会再试。
        }
      }
    }
    const run = async () => {
      setAutoProbing(true)
      await Promise.all([worker(), worker()])
      if (cancelled) return
      setAutoProbing(false)
      await load()
    }
    void run()
    return () => {
      cancelled = true
    }
    // load 每次渲染都是新函数，纳入依赖会让 effect 无限重跑。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loading, providers])

  const openCreate = () => {
    setCreateOpen(true)
    void loadNetworks()
  }

  const clearFilters = () => {
    setSearchDraft('')
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev)
      next.delete('q')
      next.delete('status')
      return next
    })
  }

  const setPendingId = (id: string, on: boolean) => {
    setPending((prev) => {
      const next = new Set(prev)
      if (on) next.add(id)
      else next.delete(id)
      return next
    })
  }

  const detailLocation = (p: Provider) => {
    return { pathname: `/providers/${p.id}`, search: searchParams.toString() }
  }

  const toggleProvider = async (p: Provider) => {
    if (pending.has(p.id)) return
    setPendingId(p.id, true)
    try {
      // 只发改动字段：其余字段后端保持原值（PATCH 是字段级部分更新）。
      await api.updateProvider(p.id, { enabled: !p.enabled })
      toast.success(!p.enabled ? '已启用' : '已停用')
      await load()
    } catch (e) {
      if (!is401(e)) toast.danger('操作失败：' + (e as Error).message)
    } finally {
      setPendingId(p.id, false)
    }
  }

  const removeProvider = async (p: Provider) => {
    if (pending.has(p.id)) return
    const ok = await confirmBox({
      title: `删除上游「${p.name}」？`,
      body: '将同时影响其下模型与路由的可用性；关联数据不会自动清理。',
      danger: true,
      confirmLabel: '删除',
    })
    if (!ok || pending.has(p.id)) return
    setPendingId(p.id, true)
    try {
      await api.deleteProvider(p.id)
      toast.success('已删除')
      await load()
    } catch (e) {
      if (!is401(e)) toast.danger('删除失败：' + (e as Error).message)
    } finally {
      setPendingId(p.id, false)
    }
  }

  /**
   * 测一个上游已配置的连接协议，并把结论落库（列表上的绿点读的就是它）。
   *
   * 空 body 路径探测，不产生推理计费；只验「这条协议接不接、
   * 凭据能不能过」，不涉及模型是否可用。
   */
  const testConnection = async (p: Provider) => {
    if (testingConn.has(p.id) || testingAll) return
    setTestingConn((prev) => new Set(prev).add(p.id))
    try {
      const response = await api.testProviderConnections(p.id)
      const okCount = response.results.filter((item) => item.ok).length
      const failed = response.results.length - okCount
      if (failed === 0) {
        toast.success(`${p.name}：${okCount} 条连接协议可用`)
      } else {
        toast.danger(`${p.name}：${failed} 条连接协议不可用`)
      }
      // 结论已落库，重拉列表让绿点立即反映。
      await load()
    } catch (e) {
      if (!is401(e)) toast.danger('测试失败：' + (e as Error).message)
    } finally {
      setTestingConn((prev) => {
        const next = new Set(prev)
        next.delete(p.id)
        return next
      })
    }
  }

  /**
   * 一键测完列表里全部上游的连接协议。
   *
   * 并发压到 2：一次点下去是「上游数 × 协议数」个外呼，全部并发既打上游
   * 也打浏览器连接池；2 路串行推进已经足够快，也不会把弱上游打出 429。
   */
  const testAllConnections = async () => {
    if (testingAll) return
    const targets = filtered.slice()
    if (targets.length === 0) return
    setTestingAll(true)
    let okProviders = 0
    let badProviders = 0
    const queue = targets.slice()
    const worker = async () => {
      for (;;) {
        const provider = queue.shift()
        if (!provider) return
        try {
          const response = await api.testProviderConnections(provider.id)
          if (response.results.every((item) => item.ok)) okProviders++
          else badProviders++
        } catch {
          badProviders++
        }
      }
    }
    try {
      await Promise.all([worker(), worker()])
      await load()
      if (badProviders === 0) {
        toast.success(`${okProviders} 个上游的连接协议全部可用`)
      } else {
        toast.danger(`${okProviders} 个可用，${badProviders} 个有不可用连接（悬停协议标签看原因）`)
      }
    } finally {
      setTestingAll(false)
    }
  }

  return (
    <>
      <PageHeader
        title="上游服务"
        actions={
          <>
            {/* 测试全部上游已配置的连接协议：一次点完，绿点全部就位。 */}
            <Button
              variant="secondary"
              isDisabled={loading || testingAll || providers.length === 0}
              aria-label="测试全部上游已配置的连接协议"
              onPress={() => void testAllConnections()}
            >
              {testingAll ? '测试中…' : '测试全部连接'}
            </Button>
            <Button variant="secondary" isDisabled={loading} onPress={() => void load()}>
              刷新
            </Button>
            <Button variant="primary" onPress={openCreate}>
              新建上游
            </Button>
          </>
        }
      />

      <div className="mb-4 flex flex-wrap items-center gap-3">
        <TextField aria-label="搜索上游" value={searchDraft} onChange={setSearchDraft} className="min-w-[220px] flex-1">
          <Input type="search" placeholder="搜索名称、类型、网络或 Endpoint" autoComplete="off" />
        </TextField>
        <Select
          aria-label="上游状态"
          className="w-[150px]"
          selectedKey={status}
          onSelectionChange={(key) => {
            if (key === null) return
            setSearchParams((prev) => {
              const next = new URLSearchParams(prev)
              if (key) next.set('status', String(key))
              else next.delete('status')
              return next
            })
          }}
        >
          <SelectTrigger>
            <SelectValue />
            <SelectIndicator />
          </SelectTrigger>
          <SelectPopover>
            <ListBox aria-label="上游状态">
              {STATUS_OPTIONS.map((o) => (
                <ListBoxItem key={o.key} id={o.key}>
                  {o.label}
                </ListBoxItem>
              ))}
            </ListBox>
          </SelectPopover>
        </Select>
        <span className="text-xs text-muted">
          {filtered.length} / {providers.length} 个上游
        </span>
        {autoProbing ? (
          <span className="text-muted text-xs" role="status">
            正在检测连接协议…
          </span>
        ) : null}
      </div>

      <DataTable
        label="上游列表"
        loading={loading}
        error={err}
        hasData={!!providers.length}
        empty={!filtered.length}
        onRetry={() => void load()}
        emptyText={
          providers.length ? '没有匹配的上游' : '尚未接入上游'
        }
        emptyAction={
          providers.length ? (
            <Button variant="tertiary" size="sm" onPress={clearFilters}>
              清除筛选
            </Button>
          ) : <Button size="sm" variant="primary" onPress={openCreate}>新建上游</Button>
        }
      >
        <Table aria-label="上游列表">
          <Table.ScrollContainer>
            <Table.Content className="min-w-[780px] [&_td]:px-2 [&_th]:px-2">
              <Table.Header>
                <Table.Column isRowHeader className="whitespace-nowrap">上游 / Endpoint</Table.Column>
                <Table.Column className="w-[96px] whitespace-nowrap">网络状态</Table.Column>
                <Table.Column className="min-w-[210px] whitespace-nowrap">凭据状态</Table.Column>
                <Table.Column className="w-[190px] whitespace-nowrap">操作</Table.Column>
                <Table.Column className="w-[64px] whitespace-nowrap">启用</Table.Column>
              </Table.Header>
              <Table.Body>
                {filtered.map((p) => (
                  <Table.Row key={p.id}>
                    <Table.Cell>
                      <div className="min-w-0 px-2 py-1">
                        <Link to={detailLocation(p)} className="block w-fit font-semibold text-accent hover:underline">{p.name}</Link>
                        <span className="text-muted block truncate font-mono text-xs">{p.endpoint}</span>
                        <span className="text-muted mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
                          {[...new Set([p.protocol, ...(p.connections ?? []).map((connection) => connection.protocol)])]
                            .filter(Boolean)
                            .map((wire) => {
                              // 测通过的协议标绿：一眼看出「这个上游哪几种协议真能用」。
                              // 没测过 / 失败保持协议自身色相，靠 title 说明 ——
                              // 把「未知」也画成异常色，会让刚加的上游看起来像坏了。
                              const health = p.connection_health?.[wire]
                              const ok = health?.ok === true
                              const title = !health
                                ? `${protocolLabel(wire)} · 尚未测试这条连接协议`
                                : ok
                                  ? `${protocolLabel(wire)} · 已测通 ${health.latency_ms} ms · ${new Date(health.tested_at).toLocaleString('zh-CN')}`
                                  : `${protocolLabel(wire)} · 测试未通过：${health.message || '原因未知'}`
                              return (
                                <span
                                  key={wire}
                                  title={title}
                                  className={`${ok ? 'tone-ok' : (PROTOCOL_TONES[wire] ?? 'tone-primary')} protocol-pill`}
                                >
                                  <span className="tone-dot size-1.5 rounded-full" aria-hidden="true" />
                                  {protocolLabel(wire)}
                                </span>
                              )
                            })}
                          <span>· {p.model_count ?? '—'} 模型 / {p.cred_count ?? '—'} 共享凭据</span>
                        </span>
                      </div>
                    </Table.Cell>
                    <Table.Cell>
                      {isDirectProvider(p) ? (
                        <StatusChip tone="dim" title="直接连接，不经过代理">
                          直连
                        </StatusChip>
                      ) : (
                        <StatusChip tone="info" title={networkTitle(p, networkLabel)}>
                          代理 · {networkLabel(p.network_id)}
                        </StatusChip>
                      )}
                    </Table.Cell>
                    <Table.Cell>
                      <StatusChip tone={readyTone(p)}>{readyLabel(p)}</StatusChip>
                      {p.ready === false ? (
                        <span className="text-muted mt-0.5 block max-w-[260px] text-xs leading-snug">
                          {p.ready_reason || '未建立可用凭据池，请检查凭据'}
                        </span>
                      ) : null}
                    </Table.Cell>
                    <Table.Cell>
                      <div className="flex items-center gap-1">
                        {/* 行内单测：只测这一个上游已配置的协议，结论落库后
                            上面那排协议标签变绿。 */}
                        <Button
                          variant="ghost"
                          size="sm"
                          isDisabled={pending.has(p.id) || testingAll || testingConn.has(p.id)}
                          aria-label={`测试 ${p.name} 已配置的连接协议`}
                          onPress={() => void testConnection(p)}
                        >
                          {testingConn.has(p.id) ? '测试中…' : '测协议'}
                        </Button>
                        <Button
                          variant="ghost"
                          size="sm"
                          isDisabled={pending.has(p.id)}
                          onPress={() => void removeProvider(p)}
                        >
                          删除
                        </Button>
                      </div>
                    </Table.Cell>
                    <Table.Cell>
                      <Switch
                        isSelected={p.enabled}
                        isDisabled={pending.has(p.id)}
                        aria-label={`启用 ${p.name}`}
                        onChange={() => void toggleProvider(p)}
                      >
                        <Switch.Content>
                          <Switch.Control>
                            <Switch.Thumb />
                          </Switch.Control>
                        </Switch.Content>
                      </Switch>
                    </Table.Cell>
                  </Table.Row>
                ))}
              </Table.Body>
            </Table.Content>
          </Table.ScrollContainer>
        </Table>
      </DataTable>

      <ProviderFormModal
        provider={null}
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        networks={networks}
        onSaved={async (created) => {
          setCreateOpen(false)
          if (created) void navigate(detailLocation(created))
        }}
      />
    </>
  )
}

function networkTitle(p: Provider, label: (id: string) => string): string {
  if (isDirectProvider(p)) return '直接连接，不经过代理'
  return p.proxy_url ? `代理地址：${p.proxy_url}` : `代理：${label(p.network_id)}`
}
