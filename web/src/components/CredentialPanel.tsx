import { Button, Table } from '@heroui/react'
import { DataTable } from '../ui/DataTable'
import { StatusChip } from '../ui/StatusChip'
import type { Credential } from '../types'

interface CredentialPanelProps {
  creds: Credential[]
  defaultId: string
  toggling: string[]
  error?: string
  onRetry?: () => void
  onAdd: () => void
  onEdit: (cred: Credential) => void
  onRemove: (cred: Credential) => void
  onToggle: (cred: Credential) => void
  onSetDefault: (cred: Credential) => void
}

export function CredentialPanel({
  creds,
  defaultId,
  toggling,
  error,
  onRetry,
  onAdd,
  onEdit,
  onRemove,
  onToggle,
  onSetDefault,
}: CredentialPanelProps) {
  return (
    <section className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-sm font-semibold">Key 列表（{creds.length}）</h2>
        <Button variant="outline" size="sm" onPress={onAdd}>
          添加 Key
        </Button>
      </div>

      <DataTable
        label="上游 Key"
        error={error}
        hasData={creds.length > 0}
        empty={creds.length === 0}
        emptyText="还没有 Key"
        onRetry={onRetry}
        emptyAction={
          <Button variant="outline" size="sm" onPress={onAdd}>
            添加 Key
          </Button>
        }
      >
        <Table aria-label="上游 Key">
          <Table.ScrollContainer>
            <Table.Content className="min-w-[680px]">
              <Table.Header>
                <Table.Column isRowHeader className="whitespace-nowrap">Key</Table.Column>
                <Table.Column className="whitespace-nowrap">掩码</Table.Column>
                <Table.Column className="w-[96px] whitespace-nowrap">状态</Table.Column>
                <Table.Column className="w-[330px] whitespace-nowrap">操作</Table.Column>
              </Table.Header>
              <Table.Body>
                {creds.map((credential) => {
                  const isDefault = credential.id === defaultId
                  const busy = toggling.includes(credential.id)
                  return (
                    <Table.Row key={credential.id}>
                      <Table.Cell>
                        <span className="font-medium">{credential.label || credential.id.slice(0, 8)}</span>
                      </Table.Cell>
                      <Table.Cell>
                        <span className="text-muted font-mono text-xs">{credential.api_key_mask || '—'}</span>
                      </Table.Cell>
                      <Table.Cell>
                        {isDefault && credential.enabled ? (
                          <StatusChip tone="info">默认</StatusChip>
                        ) : credential.enabled ? (
                          <StatusChip tone="ok">可用</StatusChip>
                        ) : (
                          <StatusChip tone="dim">{isDefault ? '默认 · 已停用' : '已停用'}</StatusChip>
                        )}
                      </Table.Cell>
                      <Table.Cell>
                        <div className="flex flex-wrap items-center gap-1">
                          <Button
                            variant="outline"
                            size="sm"
                            isDisabled={busy || !credential.enabled || isDefault}
                            onPress={() => onSetDefault(credential)}
                          >
                            设为默认
                          </Button>
                          <Button variant="outline" size="sm" isDisabled={busy} onPress={() => onToggle(credential)}>
                            {credential.enabled ? '停用' : '启用'}
                          </Button>
                          <Button variant="ghost" size="sm" onPress={() => onEdit(credential)}>
                            换钥
                          </Button>
                          <Button variant="danger-soft" size="sm" onPress={() => onRemove(credential)}>
                            删除
                          </Button>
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
    </section>
  )
}
