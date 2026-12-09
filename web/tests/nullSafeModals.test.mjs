import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

// 弹窗在「数据还没到」的那一刻就会渲染：主文件为了拿到稳定的 hook 顺序，
// 通常无条件渲染弹窗、只用 open 控制显隐。这时 props 里的实体可能是 null，
// 用 `provider!` 这种非空断言只是把 TS 的嘴堵上，运行时照样在 render 期
// 读 null.name 把整页炸进 ErrorBoundary（用户实测过一次）。
//
// 守住两条：①弹窗自己的 props 允许 null 并在 render 期短路；
// ②调用点不许再写非空断言。
const src = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')

test('ProviderFormModal 用 null 表示新建，且不读空实体字段', () => {
  const modal = src('../src/components/provider/ProviderFormModal.tsx')
  assert.match(modal, /provider: Provider \| null/, 'ProviderFormModal 的 provider 必须可空')
  assert.match(modal, /const isEdit = provider !== null/, 'null 必须是新建模式')
  assert.match(modal, /provider\?\.name/, '新建模式只能通过可选链读 provider 字段')
  assert.match(modal, /if \(!open\) return/, '弹窗关闭时不应重置/读取表单')
})

test('ProviderDetail 不用非空断言喂 ProviderFormModal', () => {
  const page = src('../src/pages/ProviderDetail.tsx')
  assert.match(page, /provider=\{provider\}/)
  assert.doesNotMatch(page, /provider=\{provider!\}/)
})
