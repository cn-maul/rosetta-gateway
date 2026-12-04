import {
  Box,
  ChartColumn,
  FileText,
  Globe,
  KeyRound,
  LayoutDashboard,
  Route,
  Server,
  Settings,
  Users,
  Waypoints,
  type LucideIcon,
} from 'lucide-react'

// 侧栏导航：按监控优先组织（总览与用量/日志等高频监控入口排最前，组名是任务
// 语义不是页面类型）。/users 与 /keys 共用同一组件，高亮、标题、h1 必须
// 跟当前页签走（见 Shell 的 activeNavTo）。
export interface NavItem {
  to: string
  label: string
  icon: LucideIcon
}

export interface NavGroup {
  label: string
  items: NavItem[]
}

export const ADMIN_NAV: NavGroup[] = [
  {
    label: '监控',
    items: [
      { to: '/', label: '总览', icon: LayoutDashboard },
      { to: '/connections', label: '连接', icon: Waypoints },
      { to: '/usage', label: '用量统计', icon: ChartColumn },
      { to: '/history', label: '调用日志', icon: FileText },
    ],
  },
  {
    label: '接入',
    items: [
      { to: '/providers', label: '供应商', icon: Server },
      { to: '/routes', label: '路由', icon: Route },
      { to: '/models', label: '可用模型', icon: Box },
      { to: '/networks', label: '代理', icon: Globe },
    ],
  },
  {
    label: '访问与权限',
    items: [
      { to: '/keys', label: 'API 密钥', icon: KeyRound },
      { to: '/users', label: '用户与权限', icon: Users },
    ],
  },
  {
    label: '系统',
    items: [
      { to: '/settings', label: '设置', icon: Settings },
    ],
  },
]

export const USER_NAV: NavGroup[] = [
  {
    label: '我的工作台',
    items: [
      { to: '/', label: '总览', icon: LayoutDashboard },
      { to: '/connections', label: '连接', icon: Waypoints },
      { to: '/keys', label: 'API 密钥', icon: KeyRound },
      { to: '/models', label: '可用模型', icon: Box },
      { to: '/usage', label: '用量统计', icon: ChartColumn },
      { to: '/history', label: '调用日志', icon: FileText },
    ],
  },
]
