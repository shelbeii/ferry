// 液态玻璃在浏览器里的部分：全局参数、位移图缓存、跟随指针的高光、自适应明暗。
import { reactive, ref, watchEffect } from 'vue'
import { supportsSvgBackdropFilter } from '../os'
import { nextOverlayZIndex } from '../overlayZIndex'
import { lensField, type LensSpec } from './optics'

/** 当前引擎是否支持在 backdrop-filter 中挂载 SVG 位移滤镜（Chromium 支持，WebKit/macOS WKWebView 不支持）。 */
export const svgBackdropSupported = supportsSvgBackdropFilter()

/** 新装时玻璃的透明度：比较通透，列表从工具栏下面滑过时看得见后面的字（和 Go 的 settings.DefaultGlassTransparency 一致） */
export const GLASS_TRANSPARENCY_DEFAULT = 90

/**
 * 全局参数。enabled 跟着设置里的「液态玻璃效果」，关掉后玻璃控件变回普通的实心样式、没有动效；
 * transparency 跟着设置里的「玻璃透明度」（0～100，新装默认 GLASS_TRANSPARENCY_DEFAULT）；
 * refraction 是位移倍数（1 为默认），frost 是磨砂倍数，这两个和 dispersion 只在实验页上调。
 */
export const glass = reactive({
  enabled: true,
  transparency: GLASS_TRANSPARENCY_DEFAULT,
  refraction: 1,
  frost: 1,
  dispersion: true,
})

/**
 * 透明度换成两个全局倍数，写在 html 上，所有玻璃（包括只用 CSS 磨砂的工具栏、提示条）一起用：
 * --cg-k（tint）乘到底色的不透明度上，--cg-blur-k（blur）乘到磨砂的模糊半径上。50 时都是 1（原来的样子）。
 * 往磨砂那边：每差 25 翻一倍，0 时底色 4 倍（基本不透）；模糊最多 2 倍，再大拖动窗口、滚动时会明显变慢。
 * 往通透那边：模糊比底色退得快，100 时完全不模糊、底色只剩 1/10，能看清玻璃后面的字（90 时模糊只剩 1/25，也基本看得清）。
 * 只在设置改变时写一次，不是每帧（见 GlassPane 的样式说明）。html 上的 cg-on 表示液态玻璃开着，全局样式（提示条）按它切换
 */
export function glassFactors(transparency: number): { tint: number; blur: number } {
  const v = Math.max(0, Math.min(100, transparency))
  if (v <= 50) {
    const k = 2 ** ((50 - v) / 25)
    return { tint: k, blur: Math.min(2, k) }
  }
  const t = (v - 50) / 50
  return { tint: 1 - .9 * t, blur: (1 - t) ** 2 }
}
/**
 * 拖动窗口改大小时：玻璃的折射（SVG 位移滤镜）每帧都要按新的背后内容重算，是拖动时最费的
 * （GPU 进程几乎占满一个核，内容跟不上窗口边缘）。拖动期间 html 上加 cg-resizing，只留磨砂；
 * 停下 0.2 秒后恢复折射、重新生成位移图、重看明暗。
 * modalOpen 表示当前有可见的模态弹窗 / 抽屉（.el-overlay）：打开期间 html 上加 cg-modal-open，
 * 底层被遮挡的玻璃暂停高光转动、明暗探测与 backdrop-filter，避免嵌套 backdrop-filter 局部重绘在
 * Chromium / WebView2 的磨砂弹窗里留下局部矩形残影，同时减少被遮挡区域的无效重绘。
 */
export const viewport = reactive({ resizing: false, modalOpen: false })
let pendingGlassVars = false
function applyGlassVars(transparency: number) {
  if (typeof document === 'undefined') return
  const root = document.documentElement
  const { tint, blur } = glassFactors(transparency)
  setVar(root, '--cg-k', tint.toFixed(3))
  setVar(root, '--cg-blur-k', blur.toFixed(3))
}
if (typeof document !== 'undefined') {
  watchEffect(() => {
    const root = document.documentElement
    const transparency = glass.transparency
    root.classList.toggle('cg-on', glass.enabled)
    // 窗口缩放期间不改写根级 CSS 变量（避免触发 WebView2 131 StyleCascade 崩溃），缩放停稳后再落盘
    if (viewport.resizing) {
      pendingGlassVars = true
      return
    }
    pendingGlassVars = false
    applyGlassVars(transparency)
  })
}
let resizeTimer: number | undefined
function onResize() {
  if (!viewport.resizing) {
    viewport.resizing = true
    document.documentElement.classList.add('cg-resizing')
  }
  clearTimeout(resizeTimer)
  resizeTimer = window.setTimeout(() => {
    viewport.resizing = false
    document.documentElement.classList.remove('cg-resizing')
    invalidateLightRects()
    if (pendingGlassVars) {
      pendingGlassVars = false
      applyGlassVars(glass.transparency)
    }
    if (toned.size) queueProbe()
  }, 200)
}
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') window.addEventListener('resize', onResize)

function isVisibleOverlay(el: Element | null | undefined): el is HTMLElement {
  if (typeof HTMLElement === 'undefined' || !(el instanceof HTMLElement) || !el.isConnected) return false
  if (el.style.display === 'none') return false
  if (typeof getComputedStyle === 'function') {
    const style = getComputedStyle(el)
    if (style.display === 'none' || style.visibility === 'hidden') return false
  }
  return typeof el.getClientRects === 'function' ? el.getClientRects().length > 0 : true
}

export function activeOverlay(): HTMLElement | undefined {
  if (typeof document === 'undefined' || typeof document.querySelectorAll !== 'function') return undefined
  let top: HTMLElement | undefined
  let topZ = -Infinity
  for (const el of document.querySelectorAll('.el-overlay')) {
    if (!isVisibleOverlay(el)) continue
    const z = typeof getComputedStyle === 'function' ? parseFloat(getComputedStyle(el).zIndex) || 0 : 0
    if (!top || z >= topZ) { top = el; topZ = z }
  }
  return top
}

const observedOverlays = new WeakSet<HTMLElement>()
const observedTooltipHosts = new WeakSet<HTMLElement>()
let bodyObserver: MutationObserver | undefined
let overlayAttrObserver: MutationObserver | undefined
let tooltipHostObserver: MutationObserver | undefined
let topOverlayEl: HTMLElement | undefined

function watchOverlay(el: HTMLElement) {
  if (!overlayAttrObserver || observedOverlays.has(el)) return
  observedOverlays.add(el)
  overlayAttrObserver.observe(el, { attributes: true, attributeFilter: ['style', 'class'] })
}

function stampCmTooltip(node: unknown) {
  if (typeof HTMLElement === 'undefined' || !(node instanceof HTMLElement)) return
  if (node.classList?.contains('cm-tooltip')) {
    node.style.zIndex = String(nextOverlayZIndex())
    return
  }
  if (typeof node.querySelectorAll === 'function') {
    for (const tip of node.querySelectorAll<HTMLElement>('.cm-tooltip')) {
      tip.style.zIndex = String(nextOverlayZIndex())
    }
  }
}

function watchBodyAuxHost(node: HTMLElement) {
  if (!tooltipHostObserver || observedTooltipHosts.has(node)) return
  const id = node.id ?? ''
  if (id === 'app' || id.startsWith('el-popper-container-')) return
  observedTooltipHosts.add(node)
  // CodeMirror 6 tooltips({ parent: document.body }) 先挂载外层相对定位宿主 div，再在内部动态插入 .cm-tooltip
  tooltipHostObserver.observe(node, { childList: true })
  stampCmTooltip(node)
}

function ensureOverlayObserver() {
  if (bodyObserver || typeof document === 'undefined' || !document.body || typeof MutationObserver !== 'function') return
  overlayAttrObserver = new MutationObserver(() => { syncModalOverlay() })
  tooltipHostObserver = new MutationObserver((records) => {
    for (const record of records) {
      for (const added of record.addedNodes) stampCmTooltip(added)
    }
  })
  bodyObserver = new MutationObserver((records) => {
    let changed = false
    for (const record of records) {
      for (const node of record.addedNodes) {
        if (typeof HTMLElement === 'undefined' || !(node instanceof HTMLElement)) continue
        if (node.classList.contains('el-overlay')) {
          watchOverlay(node)
          changed = true
        } else if (node.classList.contains('cm-tooltip')) {
          stampCmTooltip(node)
        } else {
          watchBodyAuxHost(node)
        }
      }
      if (!changed) {
        for (const node of record.removedNodes) {
          if (typeof HTMLElement !== 'undefined' && node instanceof HTMLElement && node.classList.contains('el-overlay')) {
            changed = true
            break
          }
        }
      }
    }
    if (changed) syncModalOverlay()
  })
  bodyObserver.observe(document.body, { childList: true })
  for (const el of document.querySelectorAll<HTMLElement>('.el-overlay')) watchOverlay(el)
  if (document.body.children) {
    for (const child of Array.from(document.body.children)) {
      if (typeof HTMLElement !== 'undefined' && child instanceof HTMLElement && !child.classList.contains('el-overlay')) {
        if (child.classList.contains('cm-tooltip')) stampCmTooltip(child)
        else watchBodyAuxHost(child)
      }
    }
  }
}

/** 同步当前是否有可见模态弹层：标记唯一顶层 .cg-top-overlay，取消挂起的延迟高光转动并冻结底层玻璃。 */
export function syncModalOverlay(): HTMLElement | undefined {
  ensureOverlayObserver()
  const cover = activeOverlay()
  if (cover !== topOverlayEl) {
    topOverlayEl?.classList?.remove('cg-top-overlay')
    cover?.classList?.add('cg-top-overlay')
    topOverlayEl = cover
    invalidateLightRects()
  }
  if (cover) {
    watchOverlay(cover)
    clearTimeout(rest)
    rest = undefined
  }
  const open = !!cover
  if (viewport.modalOpen !== open) {
    viewport.modalOpen = open
    if (typeof document !== 'undefined') document.documentElement?.classList?.toggle('cg-modal-open', open)
    if (!open && toned.size) queueProbe()
  }
  return cover
}

export interface LensImage { url: string; scale: number; width: number; height: number }

// 同样尺寸的控件共用一张位移图；只缓存最近用到的若干张，免得拖动窗口时无限增长。
const cache = new Map<string, LensImage>()
const LIMIT = 48

const lensKey = (spec: LensSpec) => [spec.width, spec.height, spec.radius, spec.bezel, spec.edge, spec.magnify ?? 0].map((n) => Math.round(n * 10) / 10).join(':')

/** 已经生成过的位移图（没有就是 undefined，不现算） */
export function cachedLensImage(spec: LensSpec): LensImage | undefined {
  return cache.get(lensKey(spec))
}

export function lensImage(spec: LensSpec): LensImage | null {
  const key = lensKey(spec)
  const hit = cache.get(key)
  if (hit) {
    cache.delete(key)
    cache.set(key, hit)
    return hit
  }
  // 位移图在面板上会被拉伸铺满：大面板用较低的分辨率生成就够了（偏移按同样比例换回到面板的像素）
  const ratio = Math.min(1, 320 / Math.max(spec.width, spec.height))
  const field = lensField(ratio === 1 ? spec : {
    width: spec.width * ratio, height: spec.height * ratio, radius: spec.radius * ratio,
    bezel: spec.bezel * ratio, edge: spec.edge * ratio, magnify: spec.magnify,
  })
  const canvas = document.createElement('canvas')
  canvas.width = field.width
  canvas.height = field.height
  // 画布默认放在显卡上，toDataURL 要等显卡画完手头的帧再读回来：抽屉滑出时一张小图要等 7～19 毫秒（平时不到 1 毫秒），
  // 滑出动画因此掉帧。willReadFrequently 让画布留在内存里，编码不用等显卡
  const context = canvas.getContext('2d', { willReadFrequently: true })
  if (!context) return null
  const image = context.createImageData(field.width, field.height)
  image.data.set(field.pixels)
  context.putImageData(image, 0, 0)
  const result = { url: canvas.toDataURL(), scale: field.scale / ratio, width: field.width, height: field.height }
  cache.set(key, result)
  if (cache.size > LIMIT) cache.delete(cache.keys().next().value!)
  return result
}

const SVG_NS = 'http://www.w3.org/2000/svg'
interface SharedFilterEntry {
  key: string
  id: string
  el: Element
  refs: number
}
const filterPool = new Map<string, SharedFilterEntry>()
const idleFilterKeys: string[] = []
const IDLE_FILTER_LIMIT = 16
let defsSvg: Element | null = null
let nextFilterSeq = 1

function ensureSharedDefsSvg(): Element | null {
  if (typeof document === 'undefined' || !document.body || typeof document.createElementNS !== 'function') return null
  if (defsSvg && defsSvg.ownerDocument === document && (defsSvg as unknown as { isConnected?: boolean }).isConnected !== false) {
    return defsSvg
  }
  filterPool.clear()
  idleFilterKeys.length = 0
  const svg = document.createElementNS(SVG_NS, 'svg')
  svg.setAttribute('id', 'ferry-glass-defs')
  svg.setAttribute('class', 'cg-defs')
  svg.setAttribute('aria-hidden', 'true')
  svg.setAttribute('focusable', 'false')
  svg.setAttribute('width', '0')
  svg.setAttribute('height', '0')
  Object.assign((svg as unknown as HTMLElement).style ?? {}, {
    position: 'fixed',
    width: '0',
    height: '0',
    overflow: 'hidden',
    pointerEvents: 'none',
  })
  document.body.appendChild(svg)
  defsSvg = svg
  return svg
}

function setFilterAttrs(el: Element, attrs: Record<string, string>) {
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v)
}

/**
 * 全局共享 SVG <filter> 池：同尺寸、同曲率、同折射倍数的 <GlassPane> 共用同一棵底层滤镜树，
 * 避免数十个同规格胶囊按钮/标签重复挂载 9 通道色散滤镜节点，让 Chromium/Skia 直接共享编译后的图像滤镜图。
 */
export function acquireLensFilter(
  spec: LensSpec,
  image: LensImage,
  scale: number,
  dispersed: boolean,
): { id: string; release: () => void } | null {
  const host = ensureSharedDefsSvg()
  if (!host || scale <= 0) return null
  const roundedScale = Math.round(scale * 100) / 100
  const width = Math.max(1, Math.round(spec.width))
  const height = Math.max(1, Math.round(spec.height))
  const key = `${lensKey(spec)}|${roundedScale}|${dispersed ? 1 : 0}`
  let entry = filterPool.get(key)
  if (entry) {
    if (entry.refs === 0) {
      const idleIdx = idleFilterKeys.indexOf(key)
      if (idleIdx >= 0) idleFilterKeys.splice(idleIdx, 1)
    }
    entry.refs++
  } else {
    const id = `cg-shared-${nextFilterSeq++}`
    const filter = document.createElementNS(SVG_NS, 'filter')
    setFilterAttrs(filter, { id, x: '0', y: '0', width: '1', height: '1', 'color-interpolation-filters': 'sRGB' })
    const feImg = document.createElementNS(SVG_NS, 'feImage')
    setFilterAttrs(feImg, {
      href: image.url,
      x: '0',
      y: '0',
      width: String(width),
      height: String(height),
      preserveAspectRatio: 'none',
      result: 'map',
    })
    filter.appendChild(feImg)
    if (dispersed) {
      const addChannel = (s: number, matrix: string, res: string) => {
        const disp = document.createElementNS(SVG_NS, 'feDisplacementMap')
        setFilterAttrs(disp, {
          in: 'SourceGraphic',
          in2: 'map',
          scale: String(Math.round(s * 100) / 100),
          xChannelSelector: 'R',
          yChannelSelector: 'G',
          result: `shift-${res}`,
        })
        const cm = document.createElementNS(SVG_NS, 'feColorMatrix')
        setFilterAttrs(cm, { in: `shift-${res}`, type: 'matrix', values: matrix, result: res })
        filter.appendChild(disp)
        filter.appendChild(cm)
      }
      addChannel(roundedScale * 0.96, '1 0 0 0 0  0 0 0 0 0  0 0 0 0 0  0 0 0 1 0', 'red')
      addChannel(roundedScale, '0 0 0 0 0  0 1 0 0 0  0 0 0 0 0  0 0 0 1 0', 'green')
      addChannel(roundedScale * 1.04, '0 0 0 0 0  0 0 0 0 0  0 0 1 0 0  0 0 0 1 0', 'blue')
      const b1 = document.createElementNS(SVG_NS, 'feBlend')
      setFilterAttrs(b1, { in: 'red', in2: 'green', mode: 'screen', result: 'redGreen' })
      const b2 = document.createElementNS(SVG_NS, 'feBlend')
      setFilterAttrs(b2, { in: 'redGreen', in2: 'blue', mode: 'screen' })
      filter.appendChild(b1)
      filter.appendChild(b2)
    } else {
      const disp = document.createElementNS(SVG_NS, 'feDisplacementMap')
      setFilterAttrs(disp, {
        in: 'SourceGraphic',
        in2: 'map',
        scale: String(roundedScale),
        xChannelSelector: 'R',
        yChannelSelector: 'G',
      })
      filter.appendChild(disp)
    }
    host.appendChild(filter)
    entry = { key, id, el: filter, refs: 1 }
    filterPool.set(key, entry)
  }
  let released = false
  return {
    id: entry.id,
    release() {
      if (released) return
      released = true
      const cur = filterPool.get(key)
      if (!cur) return
      cur.refs = Math.max(0, cur.refs - 1)
      if (cur.refs === 0) {
        idleFilterKeys.push(key)
        while (idleFilterKeys.length > IDLE_FILTER_LIMIT) {
          const evictKey = idleFilterKeys.shift()!
          const victim = filterPool.get(evictKey)
          if (victim && victim.refs === 0) {
            victim.el.remove()
            filterPool.delete(evictKey)
          }
        }
      }
    },
  }
}

export function sharedFilterStats() {
  let activeRefs = 0
  let activeFilters = 0
  for (const entry of filterPool.values()) {
    if (entry.refs > 0) {
      activeFilters++
      activeRefs += entry.refs
    }
  }
  return { totalFilters: filterPool.size, activeFilters, activeRefs }
}

// 高光方向跟着指针：玻璃边缘朝向指针的一侧最亮，指针靠近时整体更亮。
// 所有玻璃共用一个 pointermove 监听，按帧合并更新。只改 transform 和 opacity，
// 不改 CSS 变量（WebView2 131 每帧改 CSS 变量、同时拖动窗口时会崩溃，见 GlassPane 的样式说明）。
// 高光一变，浏览器就要把这块玻璃的磨砂、折射整个重算一遍（实测指针移动时 GPU 进程占满一个多核，关掉高光后不到十分之一）。
// 所以只有指针附近（220px 内）的玻璃实时跟着转；远处的等指针停下 0.25 秒后一起转过去（有 0.4 秒过渡）；
// 指针在弹窗、抽屉上时，被它们盖住的玻璃不动
const lit = new Map<HTMLElement, { angle: number; near: number; rect?: DOMRect; sheen?: HTMLElement; beam?: HTMLElement }>()
let pointer: { x: number; y: number } | undefined
let frame: number | undefined
let rest: number | undefined
let lightScrollListening = false
const REACH = 220
const REST = 250

export function invalidateLightRect(element: HTMLElement) {
  const st = lit.get(element)
  if (st) st.rect = undefined
}

export function invalidateLightRects() {
  for (const st of lit.values()) st.rect = undefined
}

function onLightScroll() {
  invalidateLightRects()
}

function paint(all = false) {
  frame = undefined
  if (!pointer) return
  // 已挂载 bodyObserver 时直接复用实时维护的 topOverlayEl，避免 pointermove 每帧全量 querySelectorAll('.el-overlay')
  const cover = bodyObserver
    ? (topOverlayEl && topOverlayEl.isConnected && isVisibleOverlay(topOverlayEl) ? topOverlayEl : (viewport.modalOpen ? syncModalOverlay() : undefined))
    : syncModalOverlay()
  const vw = typeof window !== 'undefined' ? window.innerWidth : 0
  const vh = typeof window !== 'undefined' ? window.innerHeight : 0
  let waiting = false
  // 读写分离：先批量读取未缓存的包围盒，再统一写入合成层 transform / opacity
  const tasks: Array<{
    state: { angle: number; near: number; rect?: DOMRect; sheen?: HTMLElement; beam?: HTMLElement }
    box: DOMRect
    near: number
  }> = []
  for (const [element, state] of lit) {
    if (cover && !cover.contains(element) && !element.closest?.('.el-popper')) continue
    const box = (state.rect ??= element.getBoundingClientRect())
    if (!box.width || (vw > 0 && vh > 0 && (box.right <= 0 || box.left >= vw || box.bottom <= 0 || box.top >= vh))) continue
    const dx = Math.max(box.left - pointer.x, 0, pointer.x - box.right)
    const dy = Math.max(box.top - pointer.y, 0, pointer.y - box.bottom)
    const near = Math.round(Math.max(0, 1 - Math.hypot(dx, dy) / REACH) * 50) / 50
    if (!near && !state.near && !all) { waiting = true; continue }
    state.sheen ??= element.querySelector<HTMLElement>(':scope > .cg-rim > .cg-sheen') ?? undefined
    state.beam ??= state.sheen?.querySelector<HTMLElement>('.cg-beam') ?? undefined
    if (!state.sheen || !state.beam) continue
    tasks.push({ state, box, near })
  }
  for (const { state, box, near } of tasks) {
    const cx = box.left + box.width / 2, cy = box.top + box.height / 2
    let angle = Math.atan2(pointer!.x - cx, cy - pointer!.y) * 180 / Math.PI
    while (angle - state.angle > 180) angle -= 360
    while (angle - state.angle < -180) angle += 360
    // 近距离实时追光零延迟直驱（不每帧打断 400ms CSS 过渡）；仅在指针停稳 0.25s 后的远距补齐开启 .cg-rest 缓动
    state.sheen!.classList?.toggle?.('cg-rest', all && !near)
    if (Math.abs(angle - state.angle) >= 1) {
      state.angle = angle
      state.beam!.style.transform = `rotate(${angle.toFixed(1)}deg)`
    }
    if (near !== state.near) {
      state.near = near
      state.sheen!.style.opacity = (.62 + .38 * near).toFixed(2)
    }
  }
  clearTimeout(rest)
  rest = waiting ? window.setTimeout(() => paint(true), REST) : undefined
}

function move(event: PointerEvent) {
  pointer = { x: event.clientX, y: event.clientY }
  if (frame === undefined) frame = requestAnimationFrame(() => paint())
}

export function trackLight(element: HTMLElement): () => void {
  syncModalOverlay()
  if (!lit.size) {
    window.addEventListener('pointermove', move, { passive: true })
    if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
      document.addEventListener('scroll', onLightScroll, { capture: true, passive: true })
      lightScrollListening = true
    }
  }
  // KeepAlive 重激活或重开玻璃时清理旧内联高光状态，避免角度差超 360° 狂转或亮度卡在 1.0
  const sheen = element.querySelector<HTMLElement>(':scope > .cg-rim > .cg-sheen') ?? undefined
  const beam = sheen?.querySelector<HTMLElement>('.cg-beam') ?? undefined
  sheen?.classList?.remove?.('cg-rest')
  sheen?.style?.removeProperty?.('opacity')
  beam?.style?.removeProperty?.('transform')
  lit.set(element, { angle: -45, near: 0, sheen, beam })
  return () => {
    lit.delete(element)
    if (lit.size) return
    window.removeEventListener('pointermove', move)
    if (lightScrollListening && typeof document !== 'undefined' && typeof document.removeEventListener === 'function') {
      document.removeEventListener('scroll', onLightScroll, { capture: true })
      lightScrollListening = false
    }
    if (frame !== undefined) cancelAnimationFrame(frame)
    clearTimeout(rest)
    frame = rest = undefined
  }
}

// 自适应明暗：看玻璃背后内容的亮度，深色内容上换成深色玻璃、浅色字，反之亦然（苹果原生也这样做）。
// 取玻璃上几个点下面的元素，向上找第一个有背景色或渐变的，取颜色平均亮度。滚动、尺寸变化时重新看。
const toned = new Set<HTMLElement>()
let toneTimer: number | undefined
let settleTimer: number | undefined

function luminance(rgb: number[]): number {
  const [r, g, b] = rgb.map((c) => { const v = c / 255; return v <= .04045 ? v / 12.92 : ((v + .055) / 1.055) ** 2.4 })
  return .2126 * r + .7152 * g + .0722 * b
}
function colors(text: string): { rgb: number[]; alpha: number }[] {
  const out: { rgb: number[]; alpha: number }[] = []
  for (const m of text.matchAll(/rgba?\(([^)]+)\)/g)) {
    const parts = m[1].split(/[\s,/]+/).filter(Boolean).map(Number)
    if (parts.length >= 3 && parts.slice(0, 3).every(Number.isFinite)) {
      out.push({ rgb: parts.slice(0, 3), alpha: Number.isFinite(parts[3]) ? parts[3] : 1 })
    }
  }
  // Chromium 对 color-mix(in srgb, ...) 序列化为 CSS Color 4 的 color(srgb r g b / a)
  for (const m of text.matchAll(/color\(\s*srgb\s+([^)]+)\)/gi)) {
    const parts = m[1].split(/[\s/]+/).filter(Boolean).map(Number)
    if (parts.length >= 3 && parts.slice(0, 3).every(Number.isFinite)) {
      out.push({
        rgb: parts.slice(0, 3).map((v) => Math.max(0, Math.min(255, v * 255))),
        alpha: Number.isFinite(parts[3]) ? parts[3] : 1,
      })
    }
  }
  return out
}
function elementLuminance(element: Element, seen: Map<Element, number | null>): number | null {
  const cached = seen.get(element)
  if (cached !== undefined) return cached
  const style = getComputedStyle(element)
  const found = [...colors(style.backgroundImage), ...colors(style.backgroundColor)].filter((c) => c.alpha >= .5)
  const value = found.length ? found.reduce((sum, c) => sum + luminance(c.rgb), 0) / found.length : null
  seen.set(element, value)
  return value
}
function backdropLuminance(glassElement: HTMLElement, x: number, y: number, seen: Map<Element, number | null>): number | undefined {
  // 只看叠在玻璃下面的：盖在上面的（对话框遮罩、弹出菜单）不算
  const stack = document.elementsFromPoint(x, y)
  const own = stack.findIndex((element) => glassElement.contains(element))
  if (own < 0) return undefined
  const hit = stack.slice(own + 1).find((element) => !element.closest('.cg'))
  for (let element: Element | null = hit ?? null; element; element = element.parentElement) {
    const value = elementLuminance(element, seen)
    if (value !== null) return value
  }
  return undefined
}
// 滚动时只重看和滚动区域重叠的玻璃（打开 AI 助手滚对话时，不用重看项目页上的按钮）；undefined 表示全部重看
let scrolled: Set<Element> | undefined = new Set()
function overlaps(a: DOMRect, b: DOMRect) {
  return a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom
}
function probe() {
  toneTimer = undefined
  const areas = scrolled && [...scrolled].map((element) => element.getBoundingClientRect())
  scrolled = new Set()
  const vw = window.innerWidth, vh = window.innerHeight
  const cover = activeOverlay()
  // 读写分离：先集中读取所有玻璃背后亮度，再一次性回写 dataset.tone，避免切换主题时循环内反复触发布局重算
  const seen = new Map<Element, number | null>()
  const updates: [HTMLElement, 'dark' | 'light'][] = []
  for (const element of toned) {
    if (cover && !cover.contains(element) && !element.closest?.('.el-popper')) continue
    const box = element.getBoundingClientRect()
    if (!box.width || (vw > 0 && vh > 0 && (box.right <= 0 || box.left >= vw || box.bottom <= 0 || box.top >= vh))) continue
    if (areas && !areas.some((area) => overlaps(area, box))) continue
    const samples = [.2, .5, .8].map((fx) => backdropLuminance(element, box.left + box.width * fx, box.top + box.height / 2, seen)).filter((v): v is number => v !== undefined)
    if (!samples.length) continue
    const value = samples.reduce((a, b) => a + b, 0) / samples.length
    // 留一段滞后，亮度在中间来回时不闪
    const current = element.dataset.tone
    if (!current) updates.push([element, value < .28 ? 'dark' : 'light'])
    else if (value < .22 && current !== 'dark') updates.push([element, 'dark'])
    else if (value > .34 && current !== 'light') updates.push([element, 'light'])
  }
  for (const [element, next] of updates) element.dataset.tone = next
}
function queueProbe() {
  scrolled = undefined
  if (toneTimer === undefined) toneTimer = window.setTimeout(probe, 90)
}
function onScroll(event: Event) {
  const target = event.target
  if (target instanceof Element) scrolled?.add(target)
  else scrolled = undefined
  if (toneTimer === undefined) toneTimer = window.setTimeout(probe, 90)
}
// 自适应明暗按事件驱动探测（滚动、尺寸变化、弹层开关、视图/页签切换、主题切换），不再使用 1.5s 常驻轮询定时器，静止界面 0% CPU 唤醒。
export function trackTone(element: HTMLElement): () => void {
  syncModalOverlay()
  if (!toned.size) {
    document.addEventListener('scroll', onScroll, { capture: true, passive: true })
  }
  toned.add(element)
  queueProbe()
  return () => {
    toned.delete(element)
    if (toned.size) return
    document.removeEventListener('scroll', onScroll, { capture: true })
    clearTimeout(toneTimer)
    clearTimeout(settleTimer)
    toneTimer = settleTimer = undefined
    scrolled = new Set()
  }
}
export function retone() { queueProbe() }

/** 视图、页签或局部布局切换后通知玻璃层失效几何缓存并按需补测背后明暗 */
export function notifyLayoutChanged() {
  invalidateLightRects()
  if (!viewport.resizing && !viewport.modalOpen && toned.size) queueProbe()
}

/** 主题切换计数：供 KeepAlive 中暂时脱离文档树的 GlassPane 在重激活时识别并清理过期的 data-tone */
export const themeVersion = ref(0)

/**
 * 切换深色 / 浅色主题后马上调用：背后的颜色整个换了，旧的明暗判断（滞后区间也是按旧颜色定的）全部作废。
 * 以前要等上面 1.5 秒一次的检查，期间深色主题里还挂着浅色玻璃（白块、字看不清）。
 * 先把所有玻璃（包括切走的页面里的）的判断去掉，按新主题的默认样子画；再当场重看一次，和主题在同一帧生效
 */
export function themeChanged() {
  themeVersion.value++
  for (const element of document.querySelectorAll<HTMLElement>('.cg[data-tone]')) delete element.dataset.tone
  clearTimeout(toneTimer)
  toneTimer = undefined
  clearTimeout(settleTimer)
  settleTimer = undefined
  scrolled = undefined
  if (!toned.size) return
  probe()
  // 背后有带颜色过渡的元素（按钮、卡片 0.3 秒左右）时，上面读到的可能是过渡中间的颜色：过渡完再看一次
  settleTimer = window.setTimeout(() => { settleTimer = undefined; queueProbe() }, 400)
}

/** 写 CSS 变量，值没变就不写：拖动窗口时尺寸回调很频繁，WebView2 131 在频繁改 CSS 变量、同时重算样式时会崩溃 */
export function setVar(element: HTMLElement, name: string, value: string) {
  if (element.style.getPropertyValue(name) !== value) element.style.setProperty(name, value)
}

export function reducedMotion(): boolean {
  return typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches
}
