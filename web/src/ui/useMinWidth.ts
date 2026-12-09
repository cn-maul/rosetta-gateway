import { useEffect, useState } from 'react'

/**
 * 媒体查询订阅：用于按可用宽度**增删列**（而不是给单元格加 hidden）——
 * react-aria 的 Table 用 grid 布局，display:none 的格子会留下空列轨道，
 * 行与表头之间还会错位。
 *
 * 列宽是固定像素的，靠 `flex-wrap` 让它们自己挤会让中文竖排（一字一行），
 * 所以宽度不够时应当整列收起而不是硬塞。断点按内容区可用宽度估算：
 * 视口减去侧栏 219px 和内容留白。
 */
export function useMinWidth(query: string): boolean {
  const [match, setMatch] = useState(() =>
    typeof window === 'undefined' ? true : window.matchMedia(query).matches,
  )
  useEffect(() => {
    const mq = window.matchMedia(query)
    const onChange = (e: MediaQueryListEvent) => setMatch(e.matches)
    setMatch(mq.matches)
    mq.addEventListener('change', onChange)
    return () => mq.removeEventListener('change', onChange)
  }, [query])
  return match
}
