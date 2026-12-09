import { Button, toast } from '@heroui/react'
import { ArrowRight, Box, Copy, KeyRound, Route, Server, Terminal, Users } from 'lucide-react'
import { Link } from 'react-router-dom'
import { copyText } from '../fmt'
import { StatusChip } from '../ui/StatusChip'

const adminTasks = [
  { to: '/providers', label: '接入上游', icon: Server },
  { to: '/routes', label: '发布模型', icon: Route },
  { to: '/users', label: '授权调用', icon: Users },
]

const userTasks = [
  { to: '/keys', label: '管理 API 密钥', icon: KeyRound },
  { to: '/models', label: '浏览可用模型', icon: Box },
]

const taskTones = ['tone-primary', 'tone-secondary', 'tone-highlight'] as const

export function GatewayIntro({ admin }: { admin: boolean }) {
  const endpoint = `${window.location.origin}/v1`

  const copyEndpoint = async () => {
    if (await copyText(endpoint)) toast.success('Base URL 已复制')
    else toast.danger('复制失败，可手动选择并复制地址')
  }

  return (
    <div className="gateway-intro">
      <section aria-labelledby="gateway-endpoint-title" className="gateway-endpoint flex min-w-0 flex-col justify-center rounded-2xl border border-separator p-5 sm:p-7">
        <div className="tone-primary tone-soft mb-4 grid size-10 place-items-center rounded-xl">
          <Terminal size={20} aria-hidden />
        </div>
        <h2 id="gateway-endpoint-title" className="text-xl font-semibold">网关接入</h2>
        <div className="mt-3 flex flex-wrap gap-1.5">
          <StatusChip tone="dim">OpenAI Chat</StatusChip>
          <StatusChip tone="dim">OpenAI Responses</StatusChip>
          <StatusChip tone="dim">Anthropic Messages</StatusChip>
        </div>
        <div className="gateway-endpoint-url mt-5 flex items-center gap-2 rounded-xl border p-2 ps-3">
          <div className="min-w-0 flex-1">
            <div className="text-xs text-muted">Base URL</div>
            <code className="block wrap-anywhere text-sm select-all">{endpoint}</code>
          </div>
          <Button className="shrink-0" size="sm" variant="secondary" aria-label="复制 Base URL" onPress={() => void copyEndpoint()}>
            <Copy size={15} aria-hidden /> 复制
          </Button>
        </div>
      </section>

      <section aria-labelledby="gateway-tasks-title" className="gateway-tasks rounded-2xl border border-separator p-5">
        <h2 id="gateway-tasks-title" className="text-base font-semibold">{admin ? '配置网关' : '连接客户端'}</h2>
        <ul className="mt-2 divide-y divide-separator">
          {(admin ? adminTasks : userTasks).map(({ to, label, icon: Icon }, index) => (
            <li key={to} className={taskTones[index % taskTones.length]}>
              <Link to={to} className="gateway-task-link group flex min-h-13 items-center gap-3 rounded-lg px-1 py-2">
                <span className="tone-soft grid size-8 shrink-0 place-items-center rounded-lg"><Icon size={16} aria-hidden /></span>
                <span className="min-w-0 flex-1 text-sm font-semibold">{label}</span>
                <ArrowRight size={16} className="shrink-0 text-muted group-hover:text-[var(--tone)]" aria-hidden />
              </Link>
            </li>
          ))}
        </ul>
      </section>
    </div>
  )
}
