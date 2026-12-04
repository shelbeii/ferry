export interface TabSpan {
  left: number
  width: number
}

/** 将数组中的一项从 from 移到 to，返回新数组；索引无效或位置未变时返回原数组浅拷贝。 */
export function moveTab<T>(items: readonly T[], from: number, to: number): T[] {
  const next = items.slice()
  if (from < 0 || from >= next.length || to < 0 || to >= next.length || from === to) return next
  const [moved] = next.splice(from, 1)
  next.splice(to, 0, moved)
  return next
}

/**
 * 根据被拖动标签在滚动内容坐标系中的左边界与宽度，计算应落入的新索引。
 *
 * - 向右拖动：当被拖标签右边界（draggedLeft + draggedWidth）越过右侧邻居的水平中点时换位；
 * - 向左拖动：当被拖标签左边界（draggedLeft）越过左侧邻居的水平中点时换位。
 *
 * 换位前后的双向临界点均为同一坐标，对任意宽窄标签组合都不产生来回抖动。
 */
export function resolveTabDropIndex(
  spans: readonly TabSpan[],
  fromIndex: number,
  draggedLeft: number,
  draggedWidth: number,
): number {
  const n = spans.length
  if (n <= 1 || fromIndex < 0 || fromIndex >= n) return fromIndex

  const draggedRight = draggedLeft + draggedWidth
  let target = fromIndex

  // 检查是否越过右侧邻居的中点
  for (let i = fromIndex + 1; i < n; i++) {
    const mid = spans[i].left + spans[i].width / 2
    if (draggedRight > mid) target = i
    else break
  }
  if (target !== fromIndex) return target

  // 检查是否越过左侧邻居的中点
  for (let i = fromIndex - 1; i >= 0; i--) {
    const mid = spans[i].left + spans[i].width / 2
    if (draggedLeft < mid) target = i
    else break
  }
  return target
}

/** 拖动到可滚动标签栏左右边缘时，计算单帧自动滚动步长（px）。 */
export function edgeScrollSpeed(
  pointerX: number,
  containerLeft: number,
  containerRight: number,
  edge = 36,
  maxSpeed = 12,
): number {
  if (edge <= 0 || maxSpeed <= 0 || containerRight <= containerLeft) return 0
  if (pointerX < containerLeft + edge) {
    const ratio = Math.min(1, Math.max(0, (containerLeft + edge - pointerX) / edge))
    return -Math.ceil(ratio * maxSpeed)
  }
  if (pointerX > containerRight - edge) {
    const ratio = Math.min(1, Math.max(0, (pointerX - (containerRight - edge)) / edge))
    return Math.ceil(ratio * maxSpeed)
  }
  return 0
}
