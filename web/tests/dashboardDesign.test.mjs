import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

// 2026-12-10 仪表盘改造：按「间距 / 字体 / 色彩 / 对齐」四条规则重排总览页。
// 这类视觉规则类型系统管不到，只能把结构钉在源码门禁里：
//   1) 一套 4px 间距刻度；白卡嵌灰托，外圆角 = 内圆角 + 内边距；
//   2) 文字无衬线、数字等宽；
//   3) 灰阶分层 + 单一强调色；
//   4) 侧栏图标列 / 文字列两条共用对齐边。

const src = (path) => readFileSync(new URL(`../src/${path}`, import.meta.url), 'utf8')

test('指标卡：白卡嵌灰托，外圆角 = 内圆角 + 内边距', () => {
  const css = src('theme.css')
  assert.match(css, /--dash-radius:\s*0\.75rem/, '缺少指标卡内圆角令牌')
  assert.match(css, /--dash-tray-pad:\s*0\.5rem/, '缺少灰托内边距令牌')
  assert.match(
    css,
    /\.metric-tray \{[\s\S]*?gap: var\(--dash-tray-pad\);[\s\S]*?padding: var\(--dash-tray-pad\);[\s\S]*?border-radius: calc\(var\(--dash-radius\) \+ var\(--dash-tray-pad\)\)/,
    '灰托的间距、内边距与圆角必须联动同一组令牌',
  )
  assert.match(css, /\.metric-card \{[\s\S]*?border-radius: var\(--dash-radius\)/, '白卡必须使用内圆角令牌')
  assert.match(css, /\.dash-tray \{[\s\S]*?border-radius: calc\(var\(--dash-radius\) \+ var\(--dash-tray-pad\)\)/, '趋势区的灰托必须沿用同一组圆角令牌')

  const page = src('pages/Overview.tsx')
  assert.ok(page.includes("from '../ui/MetricDeck'"), '总览页没有使用指标卡组')
  assert.ok(!page.includes('StatStrip'), '旧的三色指标带不应再出现在总览页')
})

test('字体分工：数值一律等宽、右对齐', () => {
  const css = src('theme.css')
  assert.match(css, /\.metric-value \{[\s\S]*?font-family: var\(--font-mono\)/, 'metric-value 必须使用等宽字体')

  const chart = src('ui/chart.tsx')
  assert.match(chart, /export const CHART_FONT = 'var\(--font-mono\)'/, '图表刻度需要统一的等宽字体令牌')
  assert.match(chart, /<b className="font-mono tabular-nums">/, '提示框里的数值必须等宽')

  const page = src('pages/Overview.tsx')
  assert.ok(page.includes('CHART_FONT'), '趋势图刻度没有使用等宽字体')
  assert.ok(page.includes('metric-value w-16 text-right'), '构成明细的数值必须等宽右对齐')
})

test('色彩层次：趋势图只保留一个强调色 + 灰阶', () => {
  const page = src('pages/Overview.tsx')
  assert.ok(!page.includes('CHART_COLORS.info'), '趋势图不应再引入第二种强调色')
  assert.ok(!page.includes('ToggleButtonGroup'), '双序列同屏后不再需要指标切换器')
  assert.match(page, /<Bar yAxisId="count"[^>]*fill=\{CHART_COLORS\.accent\}/, '主序列必须使用单一强调色')
  assert.match(page, /<Line yAxisId="tokens"[^>]*stroke=\{CHART_COLORS\.muted\}/, '次序列应退到灰阶')
})

test('趋势大图：沿用灰托放大卡片，图例对齐主数值中心线、浅色虚线网格、双序列提示与底部摘要', () => {
  const page = src('pages/Overview.tsx')
  assert.ok(page.includes('gateway-traffic-grid dash-tray'), '趋势 / 构成区域必须沿用灰托')
  assert.match(page, /<header className="flex flex-wrap items-center justify-between gap-4">/, '图例与控件必须对齐主数值中心线')
  assert.ok(page.includes('strokeDasharray="2 6"'), '网格应为浅色虚线')
  assert.ok(page.includes('yAxisId="count"') && page.includes('yAxisId="tokens"'), '请求与 Token 必须同时成序列')
  assert.ok(page.includes('<TrendSummary'), '趋势图底部缺少摘要')
  assert.ok(page.includes('峰值'), '摘要缺少峰值读数')
})

test('构成模块：堆叠占比 + 明细 + 单条洞察', () => {
  const page = src('pages/Overview.tsx')
  assert.ok(page.includes('role="img"'), '堆叠条需要可读的构成说明')
  assert.ok(page.includes('style={{ width: `${share(row.count)}%` }}'), '堆叠条必须按占比画宽度')
  assert.ok(page.includes('<OutcomeInsight'), '底部缺少核心洞察')
  assert.ok(page.includes('查看明细'), '构成模块缺少明细入口')
})

test('侧栏：图标列与文字列各自对齐，共用左对齐边', () => {
  const css = src('theme.css')
  assert.match(
    css,
    /\.workspace-nav-group \{[\s\S]*?grid-template-columns: 1\.125rem minmax\(0, 1fr\);/,
    '侧栏链接必须是「图标列 + 文字列」两列网格',
  )
  assert.match(css, /\.workspace-nav-group \{[\s\S]*?column-gap: \.75rem;/, '图标列与文字列间距必须统一')
  assert.match(css, /\.workspace-nav-group \{[\s\S]*?& > svg \{ inline-size: 1\.125rem; block-size: 1\.125rem; \}/, '图标尺寸必须固定')
})

test('顶栏控件同一高度', () => {
  const page = src('pages/Overview.tsx')
  assert.match(page, /<Select\.Trigger className="h-10">/, '时间范围控件高度未统一')
  assert.match(page, /<Button className="h-10"/, '刷新按钮高度未统一')
})
