/**
 * 页面模块工厂 + 路由预取。
 *
 * 单独成文件是为了避免循环依赖：router 用这些工厂创建 lazy 组件，
 * Shell 在侧栏 hover/focus 时预取同一个 chunk。若把 prefetch 放在
 * router 里，Shell → router → AppRoot → Shell 会形成运行时环。
 *
 * 动态 import 本身由浏览器按 URL 缓存，重复调用不会重复下载。
 */
export const pageLoaders = {
  usageStats: () => import('./pages/UsageStats'),
  overview: () => import('./pages/Overview'),
  models: () => import('./pages/Models'),
  providers: () => import('./pages/Providers'),
  routes: () => import('./pages/Routes'),
  providerDetail: () => import('./pages/ProviderDetail'),
  settings: () => import('./pages/Settings'),
  accessControl: () => import('./pages/AccessControl'),
  accountSettings: () => import('./pages/AccountSettings'),
} as const

const ROUTE_PREFETCH: Record<string, () => Promise<unknown>> = {
  '/': pageLoaders.overview,
  '/history': pageLoaders.usageStats,
  '/usage': pageLoaders.usageStats,
  '/models': pageLoaders.models,
  '/keys': pageLoaders.accessControl,
  '/users': pageLoaders.accessControl,
  '/providers': pageLoaders.providers,
  '/routes': pageLoaders.routes,
  '/settings': pageLoaders.settings,
  '/account': pageLoaders.accountSettings,
}

/** 侧栏悬停/聚焦时预取页面 chunk。失败静默：预取只是加速，不能弹错。 */
export function prefetchRoute(path: string): void {
  const loader = ROUTE_PREFETCH[path] ?? (path.startsWith('/providers/') ? pageLoaders.providerDetail : undefined)
  void loader?.().catch(() => {})
}
