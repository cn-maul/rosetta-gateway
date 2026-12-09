import { useEffect, useState } from 'react'
import {
  Button,
  Input,
  Label,
  ListBox,
  ListBoxItem,
  Select,
  SelectIndicator,
  SelectPopover,
  SelectTrigger,
  SelectValue,
  TextField,
  toast,
} from '@heroui/react'
import { api } from '../../api'
import { NETWORK_DIRECT_ID } from '../../useNetworks'
import { AppModal } from '../../ui/AppModal'
import { confirmBox } from '../../ui/confirm'
import {
  connectionPayload,
  normalizeConnectionInputs,
  ProviderConnections,
} from './ProviderConnections'
import type {
  Credential,
  Network,
  ProtocolProbeEntry,
  Provider,
  ProviderConnectionInput,
} from '../../types'

const is401 = (e: unknown): boolean => (e as { status?: number }).status === 401

function initialConnections(provider: Provider | null): ProviderConnectionInput[] {
  return normalizeConnectionInputs(provider?.connections ?? [])
}

function initialDefaultProtocol(provider: Provider | null): string {
  return provider?.connections[0]?.protocol || provider?.protocol || 'chat'
}

function sameConnections(left: ProviderConnectionInput[], right: ProviderConnectionInput[]): boolean {
  const normalize = (connections: ProviderConnectionInput[]) => connections.map(({ protocol, endpoint }) => (
    `${protocol}\u0000${endpoint.trim()}`
  ))
  return JSON.stringify(normalize(left)) === JSON.stringify(normalize(right))
}

/** 新建与编辑共用的上游表单：字段、校验与保存路径只维护一份。 */
export function ProviderFormModal({
  provider,
  creds = [],
  open,
  onClose,
  networks,
  onSaved,
}: {
  /** null = 新建。 */
  provider: Provider | null
  creds?: Credential[]
  open: boolean
  onClose: () => void
  networks: Network[]
  onSaved: (created?: Provider) => Promise<void> | void
}) {
  const isEdit = provider !== null
  // config.json 引导出来的上游可能带 protocol="auto"（不属于三个显式连接协议）。
  // 旧表单按三个显式协议初始化，会把 auto 连接整行丢掉：端点显示为空、保存
  // 时又要求至少填一个地址，于是「只改个名字」都做不到。这类上游改为只读
  // 展示连接，保存时不提交 connections，后端会保留原值。
  const autoConnection = provider?.connections.find((connection) => connection.protocol === 'auto')
  const isAutoProvider = isEdit && (provider?.protocol === 'auto' || !!autoConnection)
  const [name, setName] = useState('')
  const [connections, setConnections] = useState<ProviderConnectionInput[]>(normalizeConnectionInputs([]))
  const [defaultProtocol, setDefaultProtocol] = useState('chat')
  const [timeoutSec, setTimeoutSec] = useState('0')
  const [maxRetries, setMaxRetries] = useState('0')
  const [networkId, setNetworkId] = useState(NETWORK_DIRECT_ID)
  const [apiKey, setApiKey] = useState('')
  const [saving, setSaving] = useState(false)
  const [probing, setProbing] = useState(false)
  const [probeResults, setProbeResults] = useState<Record<string, ProtocolProbeEntry | undefined>>({})
  const [formErr, setFormErr] = useState('')

  useEffect(() => {
    if (!open) return
    setName(provider?.name ?? '')
    setConnections(initialConnections(provider))
    setDefaultProtocol(initialDefaultProtocol(provider))
    setTimeoutSec(provider ? String(provider.timeout_ms / 1000) : '0')
    setMaxRetries(provider ? String(provider.max_retries) : '0')
    setNetworkId(provider?.network_id || NETWORK_DIRECT_ID)
    setApiKey('')
    setSaving(false)
    setProbing(false)
    setProbeResults({})
    setFormErr('')
  }, [open, provider])

  const baselineConnections = initialConnections(provider)
  const baselineDefault = initialDefaultProtocol(provider)
  const dirty = !isEdit || (
    name !== provider.name ||
    !sameConnections(connections, baselineConnections) ||
    defaultProtocol !== baselineDefault ||
    (Number(timeoutSec) || 0) !== provider.timeout_ms / 1000 ||
    (Number(maxRetries) || 0) !== provider.max_retries ||
    networkId !== (provider.network_id || NETWORK_DIRECT_ID)
  )

  const close = async () => {
    if (isEdit && dirty) {
      const discard = await confirmBox({
        title: '放弃未保存的改动？',
        body: '基础信息有未保存的修改，关闭后这些修改会丢失。',
        confirmLabel: '放弃改动',
      })
      if (!discard) return
    }
    onClose()
  }

  const payload = connectionPayload(connections, defaultProtocol)

  const probeAll = async () => {
    if (probing || saving) return
    if (!payload.length) {
      setFormErr('至少填写一个协议地址')
      return
    }
    const credentialId = isEdit
      ? (provider.default_credential_id || creds.find((credential) => credential.enabled)?.id || '')
      : ''
    setProbing(true)
    setFormErr('')
    setProbeResults({})
    try {
      const entries = await Promise.all(payload.map(async (connection) => {
        const result = await api.probeProtocols({
          endpoint: connection.endpoint,
          ...(isEdit ? { credential_id: credentialId || undefined } : { api_key: apiKey.trim() || undefined }),
          network_id: networkId,
          // 编辑已保存的上游时带上 id：探测结论会落库，列表页据此把
          // 测通的协议标绿。新建时还没有 id，只在表单里显示。
          ...(isEdit ? { provider_id: provider.id } : {}),
        })
        return [
          connection.protocol,
          result.results.find((entry) => entry.protocol === connection.protocol),
        ] as const
      }))
      setProbeResults(Object.fromEntries(entries))
    } catch (e) {
      if (!is401(e)) setFormErr('检测失败：' + (e as Error).message)
    } finally {
      setProbing(false)
    }
  }

  const submit = async () => {
    if (saving) return
    if (!isAutoProvider && !payload.length) {
      setFormErr('至少填写一个协议地址')
      return
    }
    if (isEdit && !dirty) return
    setSaving(true)
    setFormErr('')
    try {
      const timeoutMs = Math.max(0, Math.round((Number(timeoutSec) || 0) * 1000))
      const retries = Math.max(0, Number(maxRetries) || 0)
      if (!provider) {
        const created = await api.createProvider({
          name: name.trim(),
          protocol: payload[0].protocol,
          endpoint: payload[0].endpoint,
          connections: payload,
          timeout_ms: timeoutMs,
          max_retries: retries,
          network_id: networkId,
          api_key: apiKey.trim() || undefined,
        })
        toast.success('上游已创建，继续添加模型')
        await onSaved(created)
        return
      }
      await api.updateProvider(provider.id, isAutoProvider ? {
        name: name.trim() || provider.name,
        timeout_ms: timeoutMs,
        max_retries: retries,
        network_id: networkId,
      } : {
        name: name.trim() || payload[0].endpoint,
        connections: payload,
        timeout_ms: timeoutMs,
        max_retries: retries,
        network_id: networkId,
      })
      toast.success('上游已更新')
      await onSaved()
      onClose()
    } catch (e) {
      if (!is401(e)) setFormErr('保存失败：' + (e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  return (
    <AppModal
      open={open}
      onClose={() => void close()}
      title={isEdit ? '编辑上游' : '新建上游'}
      dismissable={false}
      maxWidth="720px"
      footer={
        <>
          <Button type="button" variant="ghost" isDisabled={saving} onPress={() => void close()}>
            取消
          </Button>
          <Button
            type="submit"
            form="provider-form"
            variant="primary"
            isDisabled={saving || (isEdit && !dirty)}
          >
            {saving ? '保存中…' : isEdit ? '保存' : '创建并配置'}
          </Button>
        </>
      }
    >
      <form
        id="provider-form"
        onSubmit={(event) => {
          event.preventDefault()
          void submit()
        }}
        className="grid grid-cols-2 gap-4"
      >
        <TextField aria-label="显示名称" value={name} onChange={setName} className="col-span-2">
          <Label>显示名称</Label>
          <Input placeholder="DeepSeek" autoComplete="off" />
        </TextField>

        {isAutoProvider ? (
          <div className="border-separator bg-surface-secondary col-span-2 rounded-lg border px-3.5 py-3">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-sm font-semibold">自动识别协议</span>
              <span className="bg-default-soft text-muted rounded-full px-2 py-0.5 font-mono text-[11px]">auto</span>
            </div>
            <p className="text-muted mt-1 text-[12px] leading-relaxed">
              该上游由配置文件创建，连接协议是 auto，不属于 Chat / Responses / Messages
              中的任何一种。此处保存名称、超时、重试与代理；连接本身保持原样。
              要改成固定协议，请新建上游后迁移模型。
            </p>
            <div className="mt-2 font-mono text-[12px] break-all">{autoConnection?.endpoint || provider?.endpoint || '—'}</div>
          </div>
        ) : (
          <ProviderConnections
            connections={connections}
            defaultProtocol={defaultProtocol}
            onChange={(next) => {
              setConnections(next)
              setProbeResults({})
            }}
            onDefaultChange={(protocol) => {
              setDefaultProtocol(protocol)
              setProbeResults({})
            }}
            disabled={saving}
            probing={probing}
            probeResults={probeResults}
            onProbe={() => void probeAll()}
          />
        )}

        <TextField aria-label="超时（秒）" value={timeoutSec} onChange={setTimeoutSec}>
          <Label>超时（秒）</Label>
          <Input type="number" min={0} step={0.1} />
        </TextField>
        <TextField aria-label="模型列表最大重试次数" value={maxRetries} onChange={setMaxRetries}>
          <Label>模型列表最大重试次数</Label>
          <Input type="number" min={0} max={10} step={1} />
        </TextField>

        <div className="col-span-2 flex flex-col gap-1">
          <Label>代理</Label>
          <Select
            aria-label="代理"
            selectedKey={networkId}
            onSelectionChange={(key) => key !== null && setNetworkId(String(key))}
          >
            <SelectTrigger>
              <SelectValue />
              <SelectIndicator />
            </SelectTrigger>
            <SelectPopover>
              <ListBox aria-label="出站网络">
                <ListBoxItem id={NETWORK_DIRECT_ID}>直连（不经过代理）</ListBoxItem>
                {networks.map((network) => (
                  <ListBoxItem key={network.id} id={network.id}>
                    {network.name} — {network.proxy_url}
                  </ListBoxItem>
                ))}
              </ListBox>
            </SelectPopover>
          </Select>
        </div>

        {!isEdit ? (
          <TextField name="api_key" value={apiKey} onChange={setApiKey} className="col-span-2">
            <Label>共享 API Key</Label>
            <Input
              type="password"
              placeholder="sk-..."
              className="font-mono"
              autoComplete="new-password"
            />
          </TextField>
        ) : null}

        {formErr ? (
          <div className="col-span-2 text-danger text-xs" role="alert">
            {formErr}
          </div>
        ) : null}
      </form>
    </AppModal>
  )
}
