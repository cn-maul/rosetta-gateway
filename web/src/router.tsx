import { lazy } from 'react'
import { createHashRouter, Navigate, redirect, type LoaderFunctionArgs } from 'react-router-dom'
import { isAdmin, loadSession, session } from './api'
import { AppRoot, Splash } from './ui/AppRoot'
import { Login } from './ui/Login'
import { Networks, networksLoader } from './pages/Networks'

import { pageLoaders } from './pageLoaders'

const UsageStats = lazy(() => pageLoaders.usageStats().then((m) => ({ default: m.UsageStats })))
const Overview = lazy(() => pageLoaders.overview().then((m) => ({ default: m.Overview })))
const Models = lazy(() => pageLoaders.models().then((m) => ({ default: m.Models })))
const Providers = lazy(() => pageLoaders.providers().then((m) => ({ default: m.Providers })))
const Routes = lazy(() => pageLoaders.routes().then((m) => ({ default: m.Routes })))
const ProviderDetail = lazy(() => pageLoaders.providerDetail().then((m) => ({ default: m.ProviderDetail })))
const Settings = lazy(() => pageLoaders.settings().then((m) => ({ default: m.Settings })))
const AccessControl = lazy(() => pageLoaders.accessControl().then((m) => ({ default: m.AccessControl })))
const AccountSettings = lazy(() => pageLoaders.accountSettings().then((m) => ({ default: m.AccountSettings })))

export interface RouteHandle {
  title: string
  public?: boolean
  adminOnly?: boolean
  /** 内容区是否放开 max-w-app（如请求日志的宽表）。 */
  wide?: boolean
}

// 进程内只探测一次 /session + /me + /bootstrap（对齐旧版「启动时 loadSession 一次」）。
// 登出/登录只改 store 状态，不需要重新探测。
let sessionProbe: Promise<void> | null = null
export function ensureSession(): Promise<void> {
  sessionProbe ??= loadSession()
  return sessionProbe
}

// 旧守卫的等价物，但以 loader 形式在**首次渲染前**执行 ——
// 硬刷新不再有「beforeEach 没跑到」的窗口，旧版的 reapplyGuard 因此可以删除。
const authedLoader = (adminOnly: boolean) => async ({ request }: LoaderFunctionArgs) => {
  await ensureSession()
  const url = new URL(request.url)
  if (!session.get().me) {
    // redirect 只接受站内相对路径（在 loginLoader 里二次校验），防开放重定向
    throw redirect('/login?redirect=' + encodeURIComponent(url.pathname + url.search))
  }
  if (url.pathname === '/users' && url.searchParams.get('tab') === 'keys') {
    throw redirect('/keys')
  }
  // 个人改密的旧地址对两种角色都映射到账号页（先于管理员判断，对齐旧守卫）
  if (url.pathname === '/settings' && url.searchParams.get('tab') === 'password') {
    throw redirect('/account')
  }
  if (adminOnly && !isAdmin()) {
    // 旧守卫：普通用户撞 admin-only 页 → /users 回密钥页，其余回总览
    throw redirect(url.pathname === '/users' ? '/keys' : '/')
  }
  return null
}

const loginLoader = async ({ request }: LoaderFunctionArgs) => {
  await ensureSession()
  if (!session.get().me) return null
  // 已登录的人不该停在登录页；回跳目标只接受站内相对路径（单斜杠开头且非 //）
  const url = new URL(request.url)
  const r = url.searchParams.get('redirect')
  throw redirect(r && r.startsWith('/') && !r.startsWith('//') ? r : '/')
}

// P2 的占位组件辅助：P4/P5 已让全部路由指向真实页面，占位件连同本辅助一起移除。

// 旧 /providers?tab=… 地址兼容（原 beforeEnter）
const providersLoader = async (args: LoaderFunctionArgs) => {
  const url = new URL(args.request.url)
  const tab = url.searchParams.get('tab')
  if (tab === 'routes') throw redirect('/routes')
  return authedLoader(true)(args)
}

export const router = createHashRouter([
  {
    element: <AppRoot />,
    HydrateFallback: Splash,
    // 根 loader 保证任何导航（含登录页）之前会话探测已完成
    loader: async () => {
      await ensureSession()
      return null
    },
    children: [
      { path: '/login', element: <Login />, handle: { title: '登录', public: true }, loader: loginLoader },
      {
        index: true,
        element: <Overview />,
        handle: { title: '总览' },
        loader: authedLoader(false),
      },
      { path: '/connections', loader: () => redirect('/history') },
      {
        path: '/history',
        element: <UsageStats />,
        handle: { title: '调用日志', wide: true },
        loader: authedLoader(false),
      },
      {
        path: '/usage',
        element: <UsageStats />,
        handle: { title: '用量统计' },
        loader: authedLoader(false),
      },
      {
        path: '/models',
        element: <Models />,
        handle: { title: '可用模型' },
        loader: authedLoader(false),
      },
      {
        path: '/keys',
        element: <AccessControl />,
        handle: { title: 'API 密钥' },
        loader: authedLoader(false),
      },
      {
        path: '/users',
        element: <AccessControl />,
        handle: { title: '用户与权限', adminOnly: true },
        loader: authedLoader(true),
      },
      {
        path: '/providers',
        element: <Providers />,
        handle: { title: '上游服务', adminOnly: true },
        loader: providersLoader,
      },
      {
        path: '/routes',
        element: <Routes />,
        handle: { title: '模型路由', adminOnly: true },
        loader: authedLoader(true),
      },
      {
        path: '/networks',
        element: <Networks />,
        handle: { title: '出站代理', adminOnly: true },
        loader: async (args) => {
          await authedLoader(true)(args)
          return networksLoader(args)
        },
      },
      {
        path: '/providers/:id',
        element: <ProviderDetail />,
        handle: { title: '上游详情', adminOnly: true },
        loader: authedLoader(true),
      },
      { path: '/health', element: <Navigate to="/models" replace /> },
      {
        path: '/account',
        element: <AccountSettings />,
        handle: { title: '账号设置' },
        loader: authedLoader(false),
      },
      {
        path: '/settings',
        element: <Settings />,
        handle: { title: '设置', adminOnly: true },
        loader: authedLoader(true),
      },
      { path: '/wallet', element: <Navigate to="/account" replace /> },
      { path: '/profile', element: <Navigate to="/account" replace /> },
      { path: '*', element: <Navigate to="/" replace /> },
    ],
  },
])
