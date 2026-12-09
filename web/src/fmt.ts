// 展示格式化工具

/**
 * 去掉 toFixed 补出来的小数尾 0（"1.50" → "1.5"，"2.00" → "2"）。
 *
 * 只砍小数点**之后**的 0。早先的写法是 `/\.?0+$/`，那个可选的 `\.` 会把整数
 * 部分的 0 一起吃掉："1000.00" 里从第一个 0 起一路匹配到末尾，结果变成 "1"
 * —— 一个整好跨到下一档的数量被显示成上一档的 1 倍，读数是反的。
 */
function trimZero(s: string): string {
  if (!s.includes('.')) return s
  return s.replace(/0+$/, '').replace(/\.$/, '')
}

// 模块级单例：Intl.NumberFormat 的**构造**比格式化本身贵两个数量级
// （Node 实测 25.3µs vs 0.45µs/次）。旧写法每调一次都 new 一个，
// 一屏 20 行 × 3 个数字就是 60 次构造，200 行分页是 600 次；
// 图表刻度与 Tooltip 还会在每次重绘时重复。这里复用同一个实例。
const numberFormat = new Intl.NumberFormat('zh-CN')

export function fmtNum(n: number): string {
  if (!Number.isFinite(n)) return '0'
  return numberFormat.format(n)
}

// 数量级档位（从大到小）：K 档一位小数，M / B 档两位（沿用旧口径）。
const TOKEN_TIERS = [
  { base: 1e9, suffix: 'B', digits: 2 },
  { base: 1e6, suffix: 'M', digits: 2 },
  { base: 1e3, suffix: 'K', digits: 1 },
] as const

/**
 * Token 数量 → 紧凑展示（K / M / B）。
 *
 * 档位按**取整后的展示值**判定，而不是按原始值判定。
 *
 * 否则边界会给出两种写法：999,999 落进 K 档 → (999.999).toFixed(1) = "1000.0"
 * → 显示「1000K」，而只多 1 的 1,000,000 显示「1M」。同一数轴上相邻的两段，
 * 一个写成 1000K、一个写成 1M，而且「1000K」看着比「1M」大 —— 阈值附近
 * 的读数是反的。现在只要取整后进位到了 1000，就交给上一档重新格式化
 * （999,999 → 「1M」，999,999,999 → 「1B」）。
 */
export function fmtTokens(n: number): string {
  if (!Number.isFinite(n)) return '0'
  // 额度差值可能为负（剩余额度等），负号提到档位之外，别让它混进数量级判断
  const sign = n < 0 ? '-' : ''
  const v = Math.abs(n)
  let i = TOKEN_TIERS.findIndex((t) => v >= t.base)
  if (i < 0) return sign + String(v)
  for (; i > 0; i--) {
    const t = TOKEN_TIERS[i]
    const scaled = v / t.base
    // 用「格式化后再解析回数字」判断是否进位：与界面上真正显示的值同源
    if (Number(scaled.toFixed(t.digits)) < 1000) return sign + trimZero(scaled.toFixed(t.digits)) + t.suffix
  }
  // 走到 B 档（最大单位）就没有更大的单位可退了，照实显示（1000B 以上也只能是 B）
  const top = TOKEN_TIERS[0]
  return sign + trimZero((v / top.base).toFixed(top.digits)) + top.suffix
}

/**
 * 小数位随量级递减：越大越粗、越小越细（速度 token/s 与秒数共用）。
 *
 * 与 fmtTokens 同一个坑 —— 档位必须由**取整后的值**判定。9.996 原本走
 * 「<10 → 两位小数」档显示「10.00」，而更大的 10 却显示「10」：更小的值
 * 反倒多出两位小数，两档在边界处给出不一致的精度。
 */
function fmtScaled(v: number): string {
  if (v >= 100) return String(Math.round(v))
  if (v >= 10) {
    const s = v.toFixed(1)
    return Number(s) >= 100 ? String(Math.round(Number(s))) : trimZero(s)
  }
  const s = v.toFixed(2)
  // 两位小数档进位到 10 以上时改用一位小数档的写法（9.996 → "10" 而不是 "10.00"）
  return Number(s) >= 10 ? trimZero(Number(s).toFixed(1)) : s
}

// 输出速度（token/s）：整数级不带小数，个位数保留一位，过小则显式两位。
export function fmtSpeed(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0'
  return fmtScaled(n)
}

// 首字延迟：毫秒 → 秒，展示口径与速度一致（大数少位、小数多位）。
export function fmtSec(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return '0'
  return fmtScaled(ms / 1000)
}

/**
 * 比率（0~1）→ 百分比字符串。
 *
 * 两条下限保护：
 *   - 命中率极低但不为 0 时不显示成「0」，否则「几乎没命中」和「完全没有」无法区分；
 *   - 99.5% 不许进位成「100%」。四舍五入到 100 会把「有失败」说成「全成功」，
 *     而调用方往往同时按 `rate < 1` 打了警告色 —— 于是界面出现「100%」配橙色告警
 *     这种自相矛盾的显示。小于 1 时一律向下取到一位小数。
 */
export function fmtPercent(rate: number): string {
  if (!Number.isFinite(rate) || rate <= 0) return '0'
  if (rate >= 1) return '100'
  const p = rate * 100
  if (p >= 10) {
    const r = Math.round(p)
    if (r >= 100) return (Math.floor(p * 10) / 10).toFixed(1)
    return String(r)
  }
  if (p >= 0.1) return p.toFixed(1)
  return '<0.1'
}

// 毫秒时间戳 → 「YYYY-MM-DD HH:MM:SS」。请求日志用它：排障时经常要跨天/跨年
// 翻记录，只给 MM-DD 的话年份得靠上下文猜。
export function fmtTimeFull(tsMs: number): string {
  if (!tsMs) return '—'
  const d = new Date(tsMs)
  const p = (x: number) => String(x).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

// 毫秒时间戳 → 「MM-DD HH:MM:SS」。请求详情等「最近的记录」用它：
// 每一行都必然是同一年，省下的宽度留给内容。
export function fmtTimeMs(tsMs: number): string {
  if (!tsMs) return '—'
  const d = new Date(tsMs)
  const p = (x: number) => String(x).padStart(2, '0')
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

export function fmtDateTime(unixSecOrMs: number): string {
  if (!unixSecOrMs) return '—'
  // 判断是秒级还是毫秒级：如果值大于 1e12，则是毫秒级
  const ts = unixSecOrMs > 1e12 ? unixSecOrMs : unixSecOrMs * 1000
  const d = new Date(ts)
  const p = (x: number) => String(x).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

/**
 * 调用状态的展示标签。库内 status 是机器可读值（ok / truncated /
 * overflow / canceled / timeout / error），界面统一中文化，未知值原样显示以便排查。
 */
export function statusLabel(status: string): string {
  switch (status) {
    case 'ok':
      return '正常'
    case 'truncated':
      return '截断'
    case 'overflow':
      return '超限'
    case 'canceled':
      return '已取消'
    case 'timeout':
      return '网关超时'
    case 'error':
      return '失败'
    default:
      return status || '—'
  }
}

export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text)
    return true
  } catch {
    // 非安全上下文（http://）下 clipboard API 不可用，退回 execCommand。
    //
    // 注意这条路径在本项目的部署形态下是**常用路径**（局域网 HTTP，
    // clipboard 要求安全上下文），而它的唯一用途之一是复制那把
    // 明文网关密钥 —— 所以明文会短暂进入 DOM。
    // 清除 value 再移除节点：能让明文在 DOM 里停留的时间尽量短，
    // 且不依赖节点被 GC 才消失（devtools / 扩展仍可读到节点的话，
    // 读到的是空值而不是密钥）。
    try {
      const ta = document.createElement('textarea')
      ta.value = text
      ta.readOnly = true
      ta.setAttribute('aria-hidden', 'true')
      ta.style.position = 'fixed'
      ta.style.opacity = '0'
      document.body.appendChild(ta)
      ta.select()
      const ok = document.execCommand('copy')
      ta.value = '' // 先抹掉 DOM 里的明文，再移除节点
      document.body.removeChild(ta)
      return ok
    } catch {
      return false
    }
  }
}
