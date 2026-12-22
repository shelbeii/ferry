import { getCurrentInstance, nextTick, onBeforeUnmount, type Ref } from 'vue'

function prefersReducedMotion(): boolean {
  return typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches
}

/** 方案 A（轻盈对角波）参数：按真实几何坐标 (row, col) 从左上向右下平滑铺开 */
export const CASCADE_STEP_MS = 28
export const CASCADE_ROW_WEIGHT = 1.15
export const CASCADE_COL_WEIGHT = 0.85
export const CASCADE_MAX_DELAY_MS = 240
export const CASCADE_DURATION_MS = 280
export const CASCADE_ROW_TOLERANCE_PX = 12
export const CASCADE_MAX_ITEMS = 28

const CASCADE_CLASS = 'ferry-cascade-in'
const CASCADE_VAR = '--ferry-cascade-delay'

export interface CascadeRect {
  top: number
  left: number
}

/**
 * 纯几何计算：把一组元素矩形按行聚类（容差 12px），同行按左到右排序，
 * 按方案 A（轻盈对角波）返回与输入数组一一对应的延迟毫秒数（封顶 240ms）。
 */
export function computeCascadeDelays(rects: readonly CascadeRect[]): number[] {
  const n = rects.length
  if (!n) return []
  const delays = new Array<number>(n).fill(0)
  const rows: { top: number; entries: { index: number; left: number }[] }[] = []

  for (let i = 0; i < n; i++) {
    const { top, left } = rects[i]
    let row = rows.find((r) => Math.abs(r.top - top) <= CASCADE_ROW_TOLERANCE_PX)
    if (!row) {
      row = { top, entries: [] }
      rows.push(row)
    }
    row.entries.push({ index: i, left })
  }

  rows.sort((a, b) => a.top - b.top)
  for (let r = 0; r < rows.length; r++) {
    const entries = rows[r].entries
    entries.sort((a, b) => a.left - b.left)
    for (let c = 0; c < entries.length; c++) {
      const raw = Math.round((r * CASCADE_ROW_WEIGHT + c * CASCADE_COL_WEIGHT) * CASCADE_STEP_MS)
      delays[entries[c].index] = Math.min(CASCADE_MAX_DELAY_MS, raw)
    }
  }
  return delays
}

function findScrollClip(container: HTMLElement): { top: number; bottom: number } {
  const vh = typeof window !== 'undefined' ? window.innerHeight : 1200
  let top = 0
  let bottom = vh
  if (typeof getComputedStyle !== 'function') return { top, bottom }
  for (let cur: HTMLElement | null = container; cur; cur = cur.parentElement) {
    const oy = getComputedStyle(cur).overflowY
    if (oy === 'auto' || oy === 'scroll' || oy === 'clip' || oy === 'hidden') {
      const r = cur.getBoundingClientRect()
      if (r.height > 0) {
        top = Math.max(top, r.top)
        bottom = Math.min(bottom, r.bottom)
      }
    }
  }
  return bottom > top ? { top, bottom } : { top: 0, bottom: vh }
}

function clearElement(el: HTMLElement) {
  el.classList?.remove?.(CASCADE_CLASS)
  el.style?.removeProperty?.(CASCADE_VAR)
}

/**
 * 为指定容器内匹配选择器的可见元素播放「轻盈对角波」从上到下、从左到右淡入动画。
 * - 自动适配响应式列数（按真实布局坐标计算行列）
 * - 仅对视口可见区域内的前 28 项播放，屏外行保持立即可见
 * - 纯 opacity 淡入配合逐项 animationend 清理（无 transform / will-change），杜绝结束临界点合成层拆层导致的文字与边框跳动
 * - 尊重系统减少动效设置（prefers-reduced-motion）
 */
export function useCascade(
  rootRef: Ref<HTMLElement | undefined>,
  selector: string | (() => string),
) {
  interface ActiveEntry {
    el: HTMLElement
    onEnd: (ev: Event) => void
  }
  let activeEntries: ActiveEntry[] = []
  let cleanupTimer: ReturnType<typeof setTimeout> | undefined
  let runSeq = 0

  function detachEntry(entry: ActiveEntry) {
    entry.el.removeEventListener?.('animationend', entry.onEnd)
    clearElement(entry.el)
  }

  function stop() {
    runSeq++
    if (cleanupTimer !== undefined) {
      clearTimeout(cleanupTimer)
      cleanupTimer = undefined
    }
    for (const entry of activeEntries) detachEntry(entry)
    activeEntries = []
  }

  function applyNow(container: HTMLElement, sel: string): boolean {
    if (typeof container.querySelectorAll !== 'function' || typeof container.getBoundingClientRect !== 'function') {
      return false
    }
    const candidates = Array.from(container.querySelectorAll<HTMLElement>(sel))
    if (!candidates.length) return false

    const clip = findScrollClip(container)
    const visible: { el: HTMLElement; rect: CascadeRect }[] = []
    for (const el of candidates) {
      if (typeof el.getBoundingClientRect !== 'function') continue
      const r = el.getBoundingClientRect()
      if (r.width <= 0 || r.height <= 0) continue
      if (r.bottom < clip.top - 60 || r.top > clip.bottom + 60) continue
      visible.push({ el, rect: { top: r.top, left: r.left } })
      if (visible.length >= CASCADE_MAX_ITEMS) break
    }
    if (!visible.length) return false

    // 若同一批节点此前已有动画类，先清除并触发一次重排以重新起播
    let hadActive = false
    for (const { el } of visible) {
      if (el.classList?.contains?.(CASCADE_CLASS)) {
        clearElement(el)
        hadActive = true
      }
    }
    if (hadActive) void container.offsetWidth

    const delays = computeCascadeDelays(visible.map((v) => v.rect))
    let maxDelay = 0
    const entries: ActiveEntry[] = []
    for (let i = 0; i < visible.length; i++) {
      const d = delays[i]
      if (d > maxDelay) maxDelay = d
      const el = visible[i].el
      const onEnd = (ev: Event) => {
        if (ev.target !== el) return
        const animName = (ev as AnimationEvent).animationName
        if (animName && animName !== CASCADE_CLASS) return
        detachEntry(entry)
        const idx = activeEntries.indexOf(entry)
        if (idx >= 0) activeEntries.splice(idx, 1)
        if (!activeEntries.length && cleanupTimer !== undefined) {
          clearTimeout(cleanupTimer)
          cleanupTimer = undefined
        }
      }
      const entry: ActiveEntry = { el, onEnd }
      entries.push(entry)
      el.addEventListener?.('animationend', onEnd)
      el.style?.setProperty?.(CASCADE_VAR, `${d}ms`)
      el.classList?.add?.(CASCADE_CLASS)
    }
    activeEntries = entries
    // 兜底清理：若元素中途隐藏、切换页签或测试环境不派发 animationend，超时后统一回收
    cleanupTimer = setTimeout(() => {
      cleanupTimer = undefined
      for (const entry of activeEntries) detachEntry(entry)
      activeEntries = []
    }, maxDelay + CASCADE_DURATION_MS + 100)
    return true
  }

  /**
   * 触发一次对角波淡入。
   * 首次在当前微任务 / nextTick 中同步测量并起播（避免首帧闪现）；
   * 若 Element Plus 表格行等子节点晚一拍渲染，自动补测一次。
   */
  function play(customSelector?: string) {
    stop()
    if (prefersReducedMotion()) return
    const seq = runSeq
    const resolveSel = () => customSelector ?? (typeof selector === 'function' ? selector() : selector)

    const attempt = (retriesLeft: number) => {
      if (seq !== runSeq) return
      const root = rootRef.value
      if (!root) {
        if (retriesLeft > 0) void nextTick(() => attempt(retriesLeft - 1))
        return
      }
      if (applyNow(root, resolveSel())) return
      if (retriesLeft > 0) void nextTick(() => attempt(retriesLeft - 1))
    }

    // 若 DOM 已就绪则立刻起播（在浏览器首帧绘制前挂上 backwards 动画，零闪烁）；否则等 Vue 刷新后再试
    const root = rootRef.value
    if (root && applyNow(root, resolveSel())) return
    void nextTick(() => attempt(2))
  }

  if (getCurrentInstance()) onBeforeUnmount(stop)

  return { play, stop }
}
