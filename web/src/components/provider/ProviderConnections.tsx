import {
  Button,
  Input,
  TextField,
} from '@heroui/react'
import { PROTOCOL_TONES } from '../../protocols'
import { StatusChip } from '../../ui/StatusChip'
import type {
  ProtocolProbeEntry,
  ProviderConnectionInput,
} from '../../types'

export const CONNECTION_PROTOCOLS = [
  { value: 'chat', label: 'OpenAI Chat' },
  { value: 'response', label: 'OpenAI Responses' },
  { value: 'anthropic', label: 'Anthropic Messages' },
] as const

export type ConnectionProtocol = (typeof CONNECTION_PROTOCOLS)[number]['value']

export function connectionLabel(protocol: string) {
  return CONNECTION_PROTOCOLS.find((option) => option.value === protocol)?.label
    ?? (protocol === 'auto' ? '自动识别' : protocol)
}

/** 固定三行：没有填写的协议用空串保留，保存时再过滤。 */
export function normalizeConnectionInputs(connections: ProviderConnectionInput[]): ProviderConnectionInput[] {
  return CONNECTION_PROTOCOLS.map(({ value }) => ({
    protocol: value,
    endpoint: connections.find((connection) => connection.protocol === value)?.endpoint ?? '',
  }))
}

/**
 * 生成后端需要的「默认连接在前、空地址忽略」列表。
 * 默认协议被清空时自动让第一个有地址的协议接替，不留空连接。
 */
export function connectionPayload(
  connections: ProviderConnectionInput[],
  defaultProtocol: string,
): ProviderConnectionInput[] {
  const configured = normalizeConnectionInputs(connections)
    .filter((connection) => connection.endpoint.trim())
  const index = configured.findIndex((connection) => connection.protocol === defaultProtocol)
  if (index > 0) {
    const [picked] = configured.splice(index, 1)
    configured.unshift(picked)
  }
  return configured.map((connection) => ({
    protocol: connection.protocol,
    endpoint: connection.endpoint.trim(),
  }))
}

function probeTone(entry: ProtocolProbeEntry): 'ok' | 'warn' | 'err' | 'dim' {
  if (entry.ok) return 'ok'
  if (entry.status === 401 || entry.status === 403) return 'warn'
  if (entry.status === 0) return 'err'
  return 'dim'
}

function probeLabel(entry: ProtocolProbeEntry): string {
  if (entry.ok) return '入口可用'
  if (entry.status === 401 || entry.status === 403) return '鉴权失败'
  if (entry.status === 404 || entry.status === 405) return '未发现'
  return '未连通'
}

export function ProviderConnections({
  connections,
  defaultProtocol,
  onChange,
  onDefaultChange,
  disabled,
  probing,
  probeResults,
  onProbe,
}: {
  connections: ProviderConnectionInput[]
  defaultProtocol: string
  onChange: (connections: ProviderConnectionInput[]) => void
  onDefaultChange: (protocol: string) => void
  disabled?: boolean
  probing: boolean
  probeResults: Record<string, ProtocolProbeEntry | undefined>
  onProbe: () => void
}) {
  const rows = normalizeConnectionInputs(connections)
  const configuredRows = rows.filter((connection) => connection.endpoint.trim() !== '')
  const effectiveDefault = configuredRows.some((connection) => connection.protocol === defaultProtocol)
    ? defaultProtocol
    : configuredRows[0]?.protocol ?? ''
  const update = (protocol: string, endpoint: string) => {
    onChange(rows.map((connection) => (
      connection.protocol === protocol ? { ...connection, endpoint } : connection
    )))
  }

  return (
    <fieldset className="col-span-2 min-w-0 space-y-3 border-t border-divider pt-3" disabled={disabled}>
      <legend className="flex w-full items-center justify-between gap-2 pr-2 text-sm font-semibold">
        <span>协议与 EndPoint</span>
        <Button type="button" variant="outline" size="sm" isDisabled={disabled || probing} onPress={onProbe}>
          {probing ? '检测中…' : '检测协议'}
        </Button>
      </legend>

      <div className="space-y-3">
        {rows.map((connection) => {
          const { protocol, endpoint } = connection
          const configured = endpoint.trim() !== ''
          const isDefault = configured && effectiveDefault === protocol
          const result = probeResults[protocol]
          const tone = PROTOCOL_TONES[protocol] ?? 'tone-primary'
          return (
            <div
              key={protocol}
              className={`provider-connection-row ${tone} rounded-lg border p-3`}
            >
              <div className="grid items-center gap-3 sm:grid-cols-[170px_minmax(0,1fr)_auto]">
                <div className="flex min-w-0 items-center gap-2">
                  <span className="tone-strong text-sm font-semibold">{connectionLabel(protocol)}</span>
                  {isDefault ? <StatusChip tone="info">默认</StatusChip> : null}
                </div>
                <TextField
                  name={`${protocol}-endpoint`}
                  type="url"
                  value={endpoint}
                  onChange={(next) => update(protocol, next)}
                >
                  <Input
                    aria-label={`${connectionLabel(protocol)} EndPoint`}
                    placeholder="https://api.example.com/v1"
                    className="font-mono"
                    autoCapitalize="none"
                    autoCorrect="off"
                    spellCheck={false}
                  />
                </TextField>
                <Button
                  type="button"
                  variant={isDefault ? 'ghost' : 'outline'}
                  size="sm"
                  isDisabled={disabled || isDefault || !configured}
                  onPress={() => onDefaultChange(protocol)}
                >
                  {isDefault ? '当前默认' : '设为默认'}
                </Button>
              </div>
              {result ? (
                <div className="mt-2 flex flex-wrap items-center gap-2" role="status">
                  <StatusChip tone={probeTone(result)}>{probeLabel(result)}</StatusChip>
                  <span className="text-muted break-all font-mono text-[11px]">{result.message}</span>
                </div>
              ) : null}
            </div>
          )
        })}
      </div>
    </fieldset>
  )
}
