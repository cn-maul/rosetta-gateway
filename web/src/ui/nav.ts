import {
  Box,
  ChartColumn,
  FileText,
  KeyRound,
  LayoutDashboard,
  Route,
  Server,
  Users,
  type LucideIcon,
} from 'lucide-react'

export interface NavItem {
  to: string
  label: string
  icon: LucideIcon
}

export interface NavGroup {
  label: string
  items: NavItem[]
}

const overview = { to: '/', label: '总览', icon: LayoutDashboard }
const models = { to: '/models', label: '可用模型', icon: Box }
const keys = { to: '/keys', label: 'API 密钥', icon: KeyRound }
const activity = {
  label: '运行观察',
  items: [
    { to: '/history', label: '调用日志', icon: FileText },
    { to: '/usage', label: '用量统计', icon: ChartColumn },
  ],
}

export const ADMIN_NAV: NavGroup[] = [
  { label: '工作台', items: [overview] },
  {
    label: '网关配置',
    items: [
      { to: '/providers', label: '上游服务', icon: Server },
      { to: '/routes', label: '模型路由', icon: Route },
      models,
      keys,
      { to: '/users', label: '用户与权限', icon: Users },
    ],
  },
  activity,
]

export const USER_NAV: NavGroup[] = [
  { label: '工作台', items: [overview] },
  { label: '接入网关', items: [keys, models] },
  activity,
]
