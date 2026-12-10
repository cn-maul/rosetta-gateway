import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

const src = (path) => readFileSync(new URL(`../src/${path}`, import.meta.url), 'utf8')

test('主题提供主色、辅助色、强调色三套令牌', () => {
  const css = src('theme.css')
  for (const token of ['--accent', '--info', '--highlight']) {
    assert.match(css, new RegExp(`${token}:`), `theme.css 缺少 ${token}`)
  }
  assert.match(css, /\[data-theme="dark"\][\s\S]*?--info:/, '暗色主题缺少辅助色')
})

test('三色落到导航框、页面底色和选中态，而不是只有小色点', () => {
  const css = src('theme.css')
  for (const token of ['--nav-bg', '--nav-active-bg', '--page-tint']) {
    assert.match(css, new RegExp(`${token}:`), `theme.css 缺少布局级色令牌 ${token}`)
  }
  assert.match(css, /\.workspace-nav \{[\s\S]*?background: var\(--nav-bg\)/)
  assert.match(css, /\[aria-current="page"\][\s\S]*?background: var\(--nav-active-bg\)/)
  assert.match(css, /\.stat-strip-item \{[\s\S]*?var\(--stat-tone\) 13%/)
  assert.match(css, /\.section-card \{[\s\S]*?linear-gradient\(90deg, var\(--accent-bright\), var\(--info\) 52%, var\(--highlight\)\)/)
})

test('页面标题与指标带显式使用三色', () => {
  const header = src('ui/PageHeader.tsx')
  assert.equal((header.match(/<span \/>/g) ?? []).length, 3, '页面标题下的三色短线必须有三个色段')

  const stats = src('ui/StatStrip.tsx')
  assert.match(stats, /TONE_CYCLE = \['primary', 'secondary', 'highlight'\]/, '指标带必须按三色循环')

  const intro = src('components/GatewayIntro.tsx')
  for (const tone of ['tone-primary', 'tone-secondary', 'tone-highlight']) {
    assert.ok(intro.includes(tone), `网关接入卡片缺少 ${tone}`)
  }
})

// 只保留 HeroUI 原生配色。海盐蓝 / 深青金两套已删除：任何一处残留都会让
// 「删掉了」变成半真半假 —— 主题变量还在、但没有任何入口能选中它。
test('只保留 HeroUI 原生配色，另两套已彻底删除', () => {
  const css = src('theme.css')
  assert.doesNotMatch(css, /data-palette="mist"/, '海盐蓝配色必须删除')
  assert.doesNotMatch(css, /data-palette="sand"/, '深青金配色必须删除')

  const shell = src('ui/Shell.tsx')
  assert.doesNotMatch(shell, /PALETTE_SWATCHES|切换配色/, '配色切换菜单必须删除')
  assert.doesNotMatch(shell, /usePalette/, '配色 Hook 必须删除')

  const theme = src('ui/theme.ts')
  assert.doesNotMatch(theme, /'mist'|'sand'/, '主题模块不应再认识已删除的配色')
})

test('默认主题是 HeroUI 原生令牌', () => {
  const css = src('theme.css')
  assert.match(css, /:root \{[\s\S]*?--page-tint: oklch\(0\.9702 0 0\)/, '默认背景必须是 HeroUI 中性灰')
  assert.match(css, /:root \{[\s\S]*?--accent: oklch\(0\.6204 0\.195 253\.83\)/, '默认强调色必须是 HeroUI 蓝')

  const init = readFileSync(new URL('../public/theme-init.js', import.meta.url), 'utf8')
  assert.match(init, /dataset\.palette = 'hero'/, '首帧必须写出 hero 配色属性')
})

test('HeroUI 原生配色去掉装饰性三色渐变与色块', () => {
  const css = src('theme.css')
  assert.match(css, /\[data-palette="hero"\] \.workspace-brand::after[\s\S]*?display: none/)
  assert.match(css, /\[data-palette="hero"\] \.workspace-main[\s\S]*?background-image: none/)
  assert.match(css, /\[data-palette="hero"\] \.page-kicker[\s\S]*?display: none/)
  assert.match(css, /\[data-palette="hero"\] \.section-card::before/)
  assert.match(css, /\[data-palette="hero"\] \.stat-strip-item::before/)
})
