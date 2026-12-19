// 横向可滚动的无滚动条容器（如 .toolbar-scroll、.target-states）自动边缘羽化遮罩：
// 当检测到左侧或右侧仍有溢出内容时，动态写入 data-scroll-mask="left|right|both"，
// 由 CSS mask-image 在溢出侧呈现 24px 柔和渐隐，既保持液态玻璃无滚动条的纯净外观，又直观暗示可横向滑动。

const MASK_TARGETS = '.toolbar-scroll, .target-states'

export function syncScrollMask(el: HTMLElement): string {
  const maxScroll = el.scrollWidth - el.clientWidth
  if (maxScroll <= 2) {
    delete el.dataset.scrollMask
    return ''
  }
  const hasLeft = el.scrollLeft > 2
  const hasRight = el.scrollLeft < maxScroll - 2
  const state = hasLeft && hasRight ? 'both' : hasLeft ? 'left' : hasRight ? 'right' : ''
  if (state) {
    if (el.dataset.scrollMask !== state) el.dataset.scrollMask = state
  } else {
    delete el.dataset.scrollMask
  }
  return state
}

let installed = false

export function installScrollMasks() {
  if (installed || typeof document === 'undefined') return
  installed = true

  const observed = new WeakSet<HTMLElement>()
  const ro = typeof ResizeObserver === 'function'
    ? new ResizeObserver((entries) => {
        for (const entry of entries) {
          if (entry.target instanceof HTMLElement) syncScrollMask(entry.target)
        }
      })
    : undefined

  const attachAll = (root: ParentNode = document) => {
    if (typeof root.querySelectorAll !== 'function') return
    for (const el of root.querySelectorAll<HTMLElement>(MASK_TARGETS)) {
      if (!observed.has(el)) {
        observed.add(el)
        ro?.observe(el)
      }
      syncScrollMask(el)
    }
  }

  document.addEventListener(
    'scroll',
    (e) => {
      if (e.target instanceof HTMLElement && e.target.matches?.(MASK_TARGETS)) {
        syncScrollMask(e.target)
      }
    },
    { capture: true, passive: true },
  )

  if (typeof MutationObserver === 'function' && document.body) {
    let raf = 0
    const mo = new MutationObserver(() => {
      if (raf) return
      raf = requestAnimationFrame(() => {
        raf = 0
        attachAll()
      })
    })
    mo.observe(document.body, { childList: true, subtree: true })
  }

  attachAll()
}
