/**
 * 项目页顶栏（.head）自适应紧凑模式判定与单行所需宽度测量。
 *
 * 相比固定的宽度阈值（如 < 900px），根据顶栏实际子元素（服务器选择框、项目名与地址、
 * 连接状态/延迟、断开/终端/AI 助手/编辑配置/刷新按钮）展开态所需的真实单行宽度决定是否
 * 切换为图标模式，杜绝中等宽度窗口下顶栏被迫拆成两行的过渡死区。
 */

export const HEAD_COMPACT_HYSTERESIS_PX = 16
export const HEAD_COMPACT_FALLBACK_PX = 900
const SUBPIXEL_SLACK_PX = 2

export function shouldUseCompactHead(params: {
  availableWidth: number
  expandedNeededWidth: number
  isCompact: boolean
  hysteresisPx?: number
}): boolean {
  const { availableWidth, expandedNeededWidth, isCompact, hysteresisPx = HEAD_COMPACT_HYSTERESIS_PX } = params
  if (availableWidth <= 0) return isCompact
  if (expandedNeededWidth <= 0) {
    return isCompact
      ? availableWidth < HEAD_COMPACT_FALLBACK_PX + hysteresisPx
      : availableWidth < HEAD_COMPACT_FALLBACK_PX
  }
  if (isCompact) {
    return availableWidth < expandedNeededWidth + hysteresisPx
  }
  return expandedNeededWidth > availableWidth
}

function parseGap(el: HTMLElement): number {
  const cs = getComputedStyle(el)
  return parseFloat(cs.columnGap || cs.gap) || 0
}

function measureRowChildrenWidth(el: HTMLElement): number {
  const gap = parseGap(el)
  let sum = 0
  let count = 0
  for (const child of Array.from(el.children) as HTMLElement[]) {
    if (getComputedStyle(child).display === 'none') continue
    const w = child.getBoundingClientRect().width
    if (w <= 0) continue
    sum += w
    count++
  }
  return count > 0 ? sum + gap * (count - 1) : 0
}

function measureTitlePillNaturalWidth(pill: HTMLElement): number {
  const cs = getComputedStyle(pill)
  const pad = (parseFloat(cs.paddingLeft) || 0) + (parseFloat(cs.paddingRight) || 0)
  const gap = parseGap(pill)
  let sum = 0
  let count = 0
  for (const child of Array.from(pill.children) as HTMLElement[]) {
    if (child.classList.contains('cg-layer') || child.classList.contains('cg-defs')) continue
    const childStyle = getComputedStyle(child)
    if (childStyle.display === 'none') continue
    const maxW = parseFloat(childStyle.maxWidth)
    const natural = Math.max(child.getBoundingClientRect().width, child.scrollWidth)
    const w = Number.isFinite(maxW) && maxW > 0 ? Math.min(maxW, natural) : natural
    if (w <= 0) continue
    sum += w
    count++
  }
  const byChildren = count > 0 ? pad + sum + gap * (count - 1) : 0
  return Math.max(pill.getBoundingClientRect().width, byChildren)
}

/** 测量顶栏 .head 在非紧凑态下单行完整展示所需的最小宽度（像素）。 */
export function measureExpandedHeadWidth(head: HTMLElement): number {
  const gap = parseGap(head)
  let sum = 0
  let count = 0
  for (const child of Array.from(head.children) as HTMLElement[]) {
    if (getComputedStyle(child).display === 'none') continue
    let w = 0
    if (child.classList.contains('head-actions')) {
      w = measureRowChildrenWidth(child)
    } else if (child.classList.contains('title-pill')) {
      w = measureTitlePillNaturalWidth(child)
    } else {
      w = child.getBoundingClientRect().width
    }
    if (w <= 0) continue
    sum += w
    count++
  }
  if (count === 0) return 0
  return Math.ceil(sum + gap * (count - 1) + SUBPIXEL_SLACK_PX)
}
