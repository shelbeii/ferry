// AI 助手对话区自动跟随滚动状态机：
// 解决流式思考/回答 60fps 刷新期间，WebView2/Chromium 平滑滚轮首帧位移较小（< 底部阈值）或拖动滚动条时
// 被高频 scrollTop 赋值打断并反复拉回底部的锁死问题。

export interface ScrollMetrics {
  scrollTop: number
  scrollHeight: number
  clientHeight: number
}

export interface AutoFollowOptions {
  /** 视为回到底部并恢复自动跟随的像素阈值，默认 24px */
  bottomThreshold?: number
  /** 用户发出向上滚动意图后，抑制因仍在底部容差内而误恢复跟随的时间窗口（ms），默认 320ms */
  upIntentSuppressMs?: number
  now?: () => number
}

export interface AutoFollowController {
  readonly following: boolean
  onWheel: (deltaY: number, m: ScrollMetrics, innerCanScroll?: boolean) => boolean
  onScrollbarPointerDown: (m: ScrollMetrics) => boolean
  onScrollbarPointerUp: (m: ScrollMetrics) => boolean
  onTouchStart: (clientY: number) => void
  onTouchMove: (clientY: number, m: ScrollMetrics, innerCanScroll?: boolean) => boolean
  onTouchEnd: () => void
  onKeyDown: (key: string, shiftKey: boolean, m: ScrollMetrics) => boolean
  onScroll: (m: ScrollMetrics) => boolean
  shouldApplyAutoScroll: (m: ScrollMetrics) => { apply: boolean; targetTop: number }
  syncScrollTop: (scrollTop: number) => void
  forceFollow: (m?: ScrollMetrics) => boolean
  reset: () => void
}

const UP_KEYS = new Set(['ArrowUp', 'PageUp', 'Home'])
const DOWN_KEYS = new Set(['ArrowDown', 'PageDown', 'End'])

export function createAutoFollowController(options: AutoFollowOptions = {}): AutoFollowController {
  const bottomThreshold = options.bottomThreshold ?? 24
  const upIntentSuppressMs = options.upIntentSuppressMs ?? 320
  const now = options.now ?? (() => (typeof performance !== 'undefined' ? performance.now() : Date.now()))

  let following = true
  let lastScrollTop = 0
  let suppressUntil = 0
  let scrollbarDragging = false
  let dragStartScrollTop = 0
  let touchLastY: number | null = null

  const isScrollable = (m: ScrollMetrics) => m.scrollHeight - m.clientHeight > 1
  const distFromBottom = (m: ScrollMetrics) => Math.max(0, m.scrollHeight - m.scrollTop - m.clientHeight)

  function onWheel(deltaY: number, m: ScrollMetrics, innerCanScroll = false): boolean {
    if (!deltaY || innerCanScroll) return following
    if (deltaY < 0) {
      if (isScrollable(m)) {
        following = false
        suppressUntil = now() + upIntentSuppressMs
      }
    } else if (deltaY > 0) {
      suppressUntil = 0
      if (!scrollbarDragging && distFromBottom(m) <= bottomThreshold) {
        following = true
      }
    }
    return following
  }

  function onScrollbarPointerDown(m: ScrollMetrics): boolean {
    if (!isScrollable(m)) return following
    scrollbarDragging = true
    dragStartScrollTop = m.scrollTop
    following = false
    suppressUntil = now() + upIntentSuppressMs
    return following
  }

  function onScrollbarPointerUp(m: ScrollMetrics): boolean {
    if (!scrollbarDragging) return following
    scrollbarDragging = false
    lastScrollTop = m.scrollTop
    if (distFromBottom(m) <= bottomThreshold && m.scrollTop >= dragStartScrollTop - 1) {
      following = true
      suppressUntil = 0
    }
    return following
  }

  function onTouchStart(clientY: number) {
    touchLastY = clientY
  }

  function onTouchMove(clientY: number, m: ScrollMetrics, innerCanScroll = false): boolean {
    if (touchLastY === null) {
      touchLastY = clientY
      return following
    }
    // 手指向下滑动（clientY 增大）表示向上翻阅较早消息，等同于负 deltaY
    const deltaY = touchLastY - clientY
    touchLastY = clientY
    return onWheel(deltaY, m, innerCanScroll)
  }

  function onTouchEnd() {
    touchLastY = null
  }

  function onKeyDown(key: string, shiftKey: boolean, m: ScrollMetrics): boolean {
    if (UP_KEYS.has(key) || (key === ' ' && shiftKey)) {
      if (isScrollable(m)) {
        following = false
        suppressUntil = now() + upIntentSuppressMs
      }
    } else if (DOWN_KEYS.has(key) || (key === ' ' && !shiftKey)) {
      suppressUntil = 0
      if (key === 'End') following = true
    }
    return following
  }

  function onScroll(m: ScrollMetrics): boolean {
    const prevTop = lastScrollTop
    const curTop = m.scrollTop
    lastScrollTop = curTop
    const dist = distFromBottom(m)

    if (scrollbarDragging) {
      following = false
      return following
    }

    // scrollTop 减小且不是内容折叠导致的底部贴合夹紧：明确为用户向上滚动
    if (curTop < prevTop - 0.5 && dist > 2) {
      following = false
      return following
    }

    if (!following && now() >= suppressUntil && dist <= bottomThreshold) {
      // 仅当用户主动向下滚动回到底部，或内容收缩使当前位置已贴紧最底端时恢复跟随
      if (curTop > prevTop + 0.5 || dist <= 2) {
        following = true
      }
    }
    return following
  }

  function shouldApplyAutoScroll(m: ScrollMetrics): { apply: boolean; targetTop: number } {
    if (!following || scrollbarDragging) {
      return { apply: false, targetTop: m.scrollTop }
    }
    const maxTop = Math.max(0, m.scrollHeight - m.clientHeight)
    // 已经在最底端时不重复写 scrollTop，避免 60fps 思考流式期间打断浏览器的平滑滚动动画
    if (maxTop - m.scrollTop <= 1) {
      lastScrollTop = m.scrollTop
      return { apply: false, targetTop: m.scrollTop }
    }
    lastScrollTop = maxTop
    return { apply: true, targetTop: maxTop }
  }

  function syncScrollTop(scrollTop: number) {
    lastScrollTop = scrollTop
  }

  function forceFollow(m?: ScrollMetrics): boolean {
    following = true
    suppressUntil = 0
    scrollbarDragging = false
    if (m) lastScrollTop = Math.max(0, m.scrollHeight - m.clientHeight)
    return following
  }

  function reset() {
    following = true
    lastScrollTop = 0
    suppressUntil = 0
    scrollbarDragging = false
    dragStartScrollTop = 0
    touchLastY = null
  }

  return {
    get following() {
      return following
    },
    onWheel,
    onScrollbarPointerDown,
    onScrollbarPointerUp,
    onTouchStart,
    onTouchMove,
    onTouchEnd,
    onKeyDown,
    onScroll,
    shouldApplyAutoScroll,
    syncScrollTop,
    forceFollow,
    reset,
  }
}
