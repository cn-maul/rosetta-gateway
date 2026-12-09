import test from 'node:test'
import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'

// /admin/api/usage/* 的授权分类必须**显式**维护。
//
// 背景：AdminGateGuard 用**精确路由匹配**，不在白名单里的模式对普通用户
// 一律 403。好处是新增端点默认 fail-closed；代价是新增一个「普通用户本该
// 能用」的端点时，只会在用户点开页面那一刻以
// 「加载用量趋势失败：需要管理员权限」的形式暴露 —— 2026-12-08 就发生过
// 一次（新增 /usage/timeseries 时漏了白名单）。
//
// 所以这里把「分类」变成一个必须过的关：/admin/api/usage 下每新增一个端点，
// 要么进 ORDINARY_USER（并同步 access.go 白名单），要么进 ADMIN_ONLY
// （全站口径或不可逆操作，普通用户必须 403）。漏掉任何一边都会红。
const ORDINARY_USER = [
  'GET /admin/api/usage/by-day',
  'GET /admin/api/usage/by-key',
  'GET /admin/api/usage/by-model',
  'GET /admin/api/usage/by-provider',
  'GET /admin/api/usage/history',
  'GET /admin/api/usage/history.csv',
  'GET /admin/api/usage/timeseries',
]

const ADMIN_ONLY = [
  'GET /admin/api/usage/by-user',
  'GET /admin/api/usage/targets',
  'POST /admin/api/usage/prune',
]

const root = new URL('../../', import.meta.url)

const read = (path) => readFile(new URL(path, root), 'utf8')

test('每个 /admin/api/usage 端点都已显式分类，且与普通用户白名单一致', async () => {
  const apiSource = await read('internal/api/api.go')
  const accessSource = await read('internal/access/access.go')

  const registered = [
    ...apiSource.matchAll(/Pattern: "((?:GET|POST|PATCH|PUT|DELETE) \/admin\/api\/usage\/[^"]*)"/g),
  ].map((m) => m[1])

  const allowed = new Set(
    [...accessSource.matchAll(/"((?:GET|POST|PATCH|PUT|DELETE) \/admin\/api\/[^"]*)":\s*true/g)].map((m) => m[1]),
  )

  assert.ok(registered.length > 0, '没有从 api.go 解析到任何 usage 路由，正则可能已失效')

  // 1) 新增端点不许「没分类」。
  for (const pattern of registered) {
    assert.ok(
      ORDINARY_USER.includes(pattern) || ADMIN_ONLY.includes(pattern),
      `新增的 ${pattern} 还没分类：普通用户可用就加进 ORDINARY_USER 并同步 internal/access/access.go；` +
        `如果是全站口径/不可逆操作就加进 ADMIN_ONLY`,
    )
  }

  // 2) 分类不能指向已经不存在的路由（防止删端点后清单腐烂）。
  for (const pattern of [...ORDINARY_USER, ...ADMIN_ONLY]) {
    assert.ok(registered.includes(pattern), `${pattern} 已不在 api.go 注册，请从本测试与白名单里删掉`)
  }

  // 3) 分类必须与真实白名单一致 —— 这是本用例的核心。
  for (const pattern of ORDINARY_USER) {
    assert.ok(
      allowed.has(pattern),
      `${pattern} 声明为普通用户可用，但 internal/access/access.go 白名单里没有它：` +
        `普通用户会在网关层拿到 403「需要管理员权限」`,
    )
  }
  for (const pattern of ADMIN_ONLY) {
    assert.ok(!allowed.has(pattern), `${pattern} 声明为 admin-only，却出现在普通用户白名单里`)
  }
})
