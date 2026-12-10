// 表单可辨识度与「添加上游模型」两档入口的源码门禁。
//
// 守四件在浏览器里才看得见、类型系统完全不管的事：
//
//  1) 输入类控件必须和卡片底色分得开。HeroUI 默认 `--field-background: var(--white)`
//     且 `--field-border: transparent` / `--field-border-width: 0px`，而卡片底也是
//     纯白 —— 输入框只剩 1px 阴影，肉眼分辨不出「哪里能打字」。修法只允许出现在
//     theme.css 的令牌覆盖里（D1：组件里不写魔法值），所以这里断言令牌存在且
//     边框宽度不为 0。
//
//  2) 表单里并排的「显示名称 + 接口方式」必须都带可见标签。Select 只给 aria-label
//     时没有 Label 占位，trigger 会顶到格子顶部，和旁边带 Label 的输入框错开一行。
//
//  3) 探测到的模型列表必须是单列。模型名常带厂商前缀（deepseek/deepseek-chat），
//     两列会把名字截断并挤掉右侧的「思考 / ctx」提示。
//
//  4) 探测拿不到列表时要有「手动添加模型」这一档 —— 有些上游不实现 /models。

import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readdir, readFile } from 'node:fs/promises'
import { dirname, join, relative, sep } from 'node:path'
import { fileURLToPath } from 'node:url'

const WEB = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (rel) => readFile(join(WEB, rel), 'utf8')

/** 递归列出 src 下的 tsx，返回相对 WEB 的路径（统一用 /）。 */
async function listTsx(dir) {
  const out = []
  async function walk(abs) {
    for (const e of await readdir(abs, { withFileTypes: true })) {
      const full = join(abs, e.name)
      if (e.isDirectory()) {
        if (e.name === 'node_modules' || e.name === 'dist') continue
        await walk(full)
      } else if (e.name.endsWith('.tsx')) {
        out.push(relative(WEB, full).split(sep).join('/'))
      }
    }
  }
  await walk(join(WEB, dir))
  return out
}

test('输入控件的底色与边框在 theme.css 里被显式覆盖', async () => {
  const css = await read('src/theme.css')

  // 底色不能沿用 HeroUI 的 --white（暗色下会与卡片同色）：显式落到语义令牌上。
  // 只保留 HeroUI 原生配色后，亮色沿用 --surface（白色 field + 1px 边框分层），
  // 暗色由 [data-theme="dark"] 覆盖成自己的 --surface。
  assert.match(
    css,
    /--field-background:\s*var\(--surface\)/,
    'theme.css 必须显式给 --field-background 赋值，不能沿用 HeroUI 的 --white',
  )
  assert.match(
    css,
    /--field-border:\s*var\(--border\)/,
    'theme.css 必须给 --field-border 指定颜色，默认是 transparent',
  )
  // 只有颜色没有宽度依旧画不出边框：HeroUI base 层把 --field-border-width 定死 0px。
  assert.match(
    css,
    /--field-border-width:\s*1px/,
    'theme.css 必须把 --field-border-width 从 0px 提到 1px，否则设了颜色也没有边框',
  )
})

test('上游表单的协议区域固定三行且带可见标签', async () => {
  for (const rel of ['src/components/provider/ProviderFormModal.tsx']) {
    const src = await read(rel)
    assert.ok(
      src.includes('ProviderConnections'),
      `${rel}: 应使用统一的协议连接编辑器`,
    )
    assert.ok(
      !src.includes('<Label>默认协议</Label>') && !src.includes('aria-label="默认协议"'),
      `${rel}: 旧的“默认协议”单字段应移除，默认连接由连接顺序决定`,
    )
  }
  const connections = await read('src/components/provider/ProviderConnections.tsx')
  assert.match(connections, /<legend[\s\S]*?协议与 EndPoint[\s\S]*?<\/legend>/, '协议区域必须有可见的 legend 标签')
  assert.ok(!connections.includes('<Label>EndPoint</Label>'), 'EndPoint 只在 legend 出现，协议行不应重复标签')
  assert.ok(
    connections.includes('aria-label={`${connectionLabel(protocol)} EndPoint`}'),
    '去掉可见标签后，输入框仍需保留带协议名的可访问名称',
  )
  assert.ok(connections.includes('检测协议'), '协议区域必须提供检测按钮')
  assert.ok(!connections.includes('添加协议'), '协议行固定三行，不应再有添加协议按钮')
  assert.ok(!connections.includes('>删除</Button>'), '协议行不应再有删除按钮')

  const form = await read('src/components/provider/ProviderFormModal.tsx')
  assert.ok(
    !form.includes('<Label>默认 Key</Label>') && !form.includes('aria-label="默认 Key"'),
    '上游表单不应再提供默认 Key 下拉；默认 Key 只在上游详情页手动切换',
  )
})

test('说明文案由布局与组件承担，表单不再堆解释性小字', async () => {
  const card = await read('src/ui/SectionCard.tsx')
  assert.ok(!card.includes('description'), 'SectionCard 不应再提供说明副标题入口')

  const token = await read('src/ui/TokenField.tsx')
  assert.ok(!token.includes('hint'), 'TokenField 不应再提供额外说明文案')
  assert.ok(!token.includes('0 = 未设置'), 'TokenField 不应在占位符里解释空值含义')

  const provider = await read('src/components/provider/ProviderFormModal.tsx')
  assert.ok(!provider.includes('slot="description"'), '上游表单不应再渲染字段说明')
  assert.ok(!provider.includes('将作为第一把凭据'), '上游表单不应再解释凭据行为')

  const connections = await read('src/components/provider/ProviderConnections.tsx')
  assert.ok(!connections.includes('填写需要接入'), '协议区不应再解释 EndPoint 用法')

  for (const page of ['Overview', 'Providers', 'Routes', 'Models', 'AccessControl']) {
    const source = await read(`src/pages/${page}.tsx`)
    assert.ok(!/sub=/.test(source), `${page} 不应再挂页面副标题说明`)
  }

  for (const rel of [
    'src/pages/Settings.tsx',
    'src/components/keys/KeyFormModals.tsx',
    'src/components/provider/ModelEditModal.tsx',
  ]) {
    const source = await read(rel)
    assert.ok(!/placeholder="[^"]*(留空|0 =)/.test(source), `${rel}: 占位符不应解释空值语义`)
  }
})

test('必填星号只由 TextField 渲染一次', async () => {
  const files = (await listTsx('src'))
  const violations = []
  for (const rel of files) {
    const source = await read(rel)
    for (const match of source.matchAll(/<TextField[^>]*\bisRequired\b[\s\S]{0,260}?<Label>[^<]*\*/g)) {
      violations.push(`${rel}: ${match[0].replace(/\s+/g, ' ').slice(0, 120)}`)
    }
  }
  assert.deepEqual(violations, [], 'TextField 已自动渲染必填星号，标签里不要再手写：\n' + violations.join('\n'))
})

test('发现到的模型按单列渲染', async () => {
  const src = await read('src/components/provider/ModelEditModal.tsx')
  // 定位到列表容器本身（唯一带 max-h-[320px] 的那个 div）。
  const at = src.indexOf('max-h-[320px]')
  assert.ok(at > 0, '找不到模型列表容器')
  const tag = src.slice(src.lastIndexOf('<div', at), src.indexOf('>', at) + 1)
  assert.ok(
    !tag.includes('sm:grid-cols-2'),
    `模型列表不许再切成两列（模型名长，两列会截断并挤掉右侧提示）：${tag}`,
  )
  assert.ok(tag.includes('grid-cols-1'), `模型列表应显式声明 grid-cols-1：${tag}`)
})

test('模型编辑：协议显示完整地址，并可走所选协议/Key 刷新能力', async () => {
  const src = await read('src/components/provider/ModelEditModal.tsx')
  assert.ok(src.includes('上游协议'), '「协议连接」应改名为「上游协议」')
  assert.ok(src.includes('fullConnectionURL('), '协议标题后应显示拼接后的完整请求地址')
  assert.ok(src.includes('api.modelCapabilities('), '缺少按所选协议/Key 拉取模型能力的调用')
  assert.ok(src.includes('从上游获取'), '缺少能力刷新按钮')
  assert.ok(src.includes('connection_protocol'), '能力刷新必须把当前选择的协议发给后端')
  assert.ok(src.includes('credential_id'), '能力刷新必须把当前选择的 Key 发给后端')
})

test('探测不到列表时能手动添加模型', async () => {
  const src = await read('src/components/provider/ModelEditModal.tsx')
  assert.ok(src.includes('手动添加模型'), '缺少「手动添加模型」入口')
  assert.ok(src.includes('返回获取列表'), '手动档需要能切回探测档')
  assert.ok(src.includes('submitManual'), '缺少手动添加的提交函数')
  // 手动档也走同一个导入接口：后端 ImportModels 会把 <=0 的窗口/输出回落到默认值，
  // 前端另起一条创建接口只会多一套校验口径。
  assert.match(
    src.slice(src.indexOf('const submitManual')),
    /api\.importModels\(/,
    '手动添加必须复用 api.importModels',
  )
})

// HeroUI 3 的 Checkbox 是复合组件：`Checkbox` 本身只渲染一个空 div，
// 真正的 <input> 来自 Checkbox.Content → Checkbox.Control。
// 只传文本子节点时编译能过、界面上也有字，但既看不见方框也点不动 ——
// 「模型白名单只能全选/清空」正是这样发生的。类型系统管不到，只能源码门禁。
test('每个 Checkbox 都渲染了可点击的 Content/Control', async () => {
  const files = (await listTsx('src'))
  const violations = []
  for (const rel of files) {
    const src = await read(rel)
    // (?![.\w]) 排除 <Checkbox.Content> / <Checkbox.Control> 这类子组件。
    for (const m of src.matchAll(/<Checkbox(?![.\w])[\s\S]*?<\/Checkbox>/g)) {
      if (!m[0].includes('<Checkbox.Content')) violations.push(rel + ': ' + m[0].slice(0, 80))
    }
    // 自闭合的 Checkbox 同样没有 input（例如表格里的裸勾选框）。
    for (const m of src.matchAll(/<Checkbox(?![.\w])[^>]*\/>/g)) violations.push(rel + ': ' + m[0].slice(0, 80))
  }
  assert.deepEqual(
    violations,
    [],
    'Checkbox 缺少 Content/Control，会渲染成空 div、点不动：\n' + violations.join('\n'),
  )
})

// HeroUI 3 的 Switch 同样是复合组件：`Switch` 只渲染外层 div；真正可点击的
// <label> 与其内隐藏的 <input> 来自 Switch.Content。只放 Control/Thumb 时
// 界面看着完全正常（轨道和滑块都在），但整块开关点不动。
test('每个 Switch 都渲染了可点击的 Content', async () => {
  const files = (await listTsx('src'))
  const violations = []
  for (const rel of files) {
    const src = await read(rel)
    for (const m of src.matchAll(/<Switch(?![.\w])[\s\S]*?<\/Switch>/g)) {
      if (!m[0].includes('<Switch.Content')) violations.push(rel + ': ' + m[0].slice(0, 80))
    }
    for (const m of src.matchAll(/<Switch(?![.\w])[^>]*\/>/g)) violations.push(rel + ': ' + m[0].slice(0, 80))
  }
  assert.deepEqual(
    violations,
    [],
    'Switch 缺少 Content，会渲染成没有 input 的装饰性 div、点不动：\n' + violations.join('\n'),
  )
})

test('探测列表的思考挡位按强度上色，并与模型表共用同一份色阶', async () => {
  const src = await read('src/components/provider/ModelEditModal.tsx')
  assert.ok(
    src.includes("import { effortTone } from '../../effortTone'"),
    '探测列表必须从 effortTone 取色阶，不能自带一份映射',
  )
  assert.ok(
    !/const EFFORT_TONE/.test(src),
    'ModelEditModal 里不该再有一份 EFFORT_TONE —— 与模型表各写一份必然漂移',
  )
  // 胶囊必须逐档渲染：整串「low,medium,high」糊在纯文本里就丢了配色。
  assert.match(src, /splitLevels\(d\.effort_levels\)\.map\(/, '挡位要拆开后逐枚渲染')
  assert.match(src, /tone=\{effortTone\(lvl\)\}/, '每枚胶囊的配色必须走 effortTone')
  // 上游没报挡位时不能伪造颜色。
  assert.match(src, /思考 待配置/, '上游没报挡位时应显示「待配置」而不是冒充某一档')
})

test('勾选思考挡位会把「未配置」的思考开关升到「支持」', async () => {
  const src = await read('src/components/provider/ModelEditModal.tsx')
  const at = src.indexOf('const toggleEffortLevel')
  assert.ok(at > 0, '找不到 toggleEffortLevel')
  const body = src.slice(at, src.indexOf('\n  }', at))
  assert.match(
    body,
    /if \(next && thinking === 'unset'\) setThinkingState\('yes'\)/,
    '手动勾了挡位就该把开关从「未配置」切到「支持」，否则出现「配了 high 却显示未配置」',
  )
  // 只从 unset 升到 yes，不得篡改管理员显式选择的「不支持」。
  assert.ok(
    !/thinking === 'no'[\s\S]{0,40}setThinkingState\('yes'\)/.test(body),
    '「不支持」不应被勾选挡位改写 —— 那样会覆盖管理员的明确声明',
  )
})

test('上游模型表有「上下文 / 最大输出」列', async () => {
  const src = await read('src/components/UpstreamModelPanel.tsx')
  assert.ok(src.includes('<Table.Column>上下文 / 最大输出</Table.Column>'), '缺少容量列')
  assert.ok(src.includes('capacityCell(m)'), '容量列必须渲染上下文与最大输出')
  assert.ok(
    src.includes("import { fmtSpeed, fmtSec, fmtPercent, fmtTokens } from '../fmt'"),
    '容量列要用 fmtTokens 缩写（131072 → 131.1K），不能直接堆原始数字',
  )
})

test('密钥页 Endpoint 显示 base URL，不带具体协议路径', async () => {
  const src = await read('src/components/keys/EndpointBar.tsx')
  // 只看代码行：注释里会把旧路径当作反例写出来，那不是违规。
  const code = src
    .split('\n')
    .filter((l) => !/^\s*(\*|\/\/|\/\*)/.test(l))
    .join('\n')
  assert.ok(
    !/\/v1\/chat\/completions|\/v1\/messages|\/v1\/responses/.test(code),
    'Endpoint 应显示 <origin>/v1，完整请求路径交给客户端自己拼',
  )
  assert.match(
    code,
    /window\.location\.origin \+ '\/v1'/,
    '三种协议共用 <origin>/v1，不再按协议拼完整路径',
  )
  assert.ok(
    !/Select|selectedKey|协议类型/.test(code),
    '协议下拉不改变任何结果，应从 Endpoint 栏移除',
  )
})
