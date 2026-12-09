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

  return (
    <>
      <PageHeader
        title="上游服务"
        actions={
          <>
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
            <Table.Content className="min-w-[700px] [&_td]:px-2 [&_th]:px-2">
              <Table.Header>
                <Table.Column isRowHeader className="whitespace-nowrap">上游 / Endpoint</Table.Column>
                <Table.Column className="w-[96px] whitespace-nowrap">网络状态</Table.Column>
                <Table.Column className="min-w-[210px] whitespace-nowrap">凭据状态</Table.Column>
                <Table.Column className="w-[128px] whitespace-nowrap">操作</Table.Column>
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
