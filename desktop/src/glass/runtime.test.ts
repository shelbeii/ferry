import { afterEach, describe, expect, it, vi } from 'vitest'
import { glassFactors, syncModalOverlay, trackLight, trackTone, viewport } from './runtime'

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  viewport.modalOpen = false
})

class FakeClassList {
  private set = new Set<string>()
  add(...names: string[]) { for (const n of names) this.set.add(n) }
  remove(...names: string[]) { for (const n of names) this.set.delete(n) }
  contains(name: string) { return this.set.has(name) }
  toggle(name: string, force?: boolean) {
    const on = force ?? !this.set.has(name)
    if (on) this.set.add(name)
    else this.set.delete(name)
    return on
  }
}

class FakeElement {
  classList = new FakeClassList()
  style: Record<string, string> = {}
  dataset: Record<string, string> = {}
  isConnected = true
  parentElement: FakeElement | null = null
  private childSet = new Set<FakeElement>()
  private rect: { left: number; top: number; right: number; bottom: number; width: number; height: number }
  private sheen?: FakeElement
  private beam?: FakeElement

  constructor(rect = { left: 0, top: 0, width: 100, height: 40 }) {
    this.rect = { ...rect, right: rect.left + rect.width, bottom: rect.top + rect.height }
  }

  attachGlassParts() {
    this.sheen = new FakeElement()
    this.beam = new FakeElement()
    this.sheen.beam = this.beam
    return { sheen: this.sheen, beam: this.beam }
  }

  append(child: FakeElement) {
    child.parentElement = this
    this.childSet.add(child)
  }

  contains(target: FakeElement): boolean {
    if (target === this) return true
    for (const child of this.childSet) if (child.contains(target)) return true
    return false
  }

  querySelector(selector: string): FakeElement | null {
    if (selector === ':scope > .cg-rim > .cg-sheen') return this.sheen ?? null
    if (selector === '.cg-beam') return this.beam ?? null
    return null
  }

  getBoundingClientRect() { return this.rect }
  getClientRects() { return this.style.display === 'none' ? [] : [this.rect] }
  closest(selector: string) { return selector === '.cg' && this.classList.contains('cg') ? this : null }
}

function setupDom() {
  const overlays: FakeElement[] = []
  const listeners = new Map<string, Set<(event: unknown) => void>>()
  const root = new FakeElement()
  const pageBg = new FakeElement({ left: 0, top: 0, width: 1920, height: 1080 })
  const bgMap = new Map<FakeElement, { backgroundColor: string; backgroundImage: string; display: string; visibility: string; zIndex: string }>()
  bgMap.set(pageBg, { backgroundColor: 'rgb(244, 239, 228)', backgroundImage: 'none', display: 'block', visibility: 'visible', zIndex: '0' })

  let stackForPoint: (x: number, y: number) => FakeElement[] = () => [pageBg]

  const add = (map: Map<string, Set<(event: unknown) => void>>, type: string, fn: (event: unknown) => void) => {
    let set = map.get(type)
    if (!set) { set = new Set(); map.set(type, set) }
    set.add(fn)
  }
  const remove = (map: Map<string, Set<(event: unknown) => void>>, type: string, fn: (event: unknown) => void) => {
    map.get(type)?.delete(fn)
  }

  vi.stubGlobal('HTMLElement', FakeElement)
  vi.stubGlobal('Element', FakeElement)
  vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => setTimeout(() => cb(0), 16) as unknown as number)
  vi.stubGlobal('cancelAnimationFrame', (id: number) => clearTimeout(id))
  vi.stubGlobal('getComputedStyle', (el: FakeElement) => {
    const base = bgMap.get(el)
    if (base) return { ...base, backgroundColor: el.style.backgroundColor || base.backgroundColor }
    return {
      backgroundColor: el.style.backgroundColor || 'rgba(0, 0, 0, 0)',
      backgroundImage: 'none',
      display: el.style.display || 'block',
      visibility: el.style.visibility || 'visible',
      zIndex: el.style.zIndex || '2000',
    }
  })
  vi.stubGlobal('window', {
    innerWidth: 1920,
    innerHeight: 1080,
    addEventListener: (type: string, fn: (event: unknown) => void) => add(listeners, type, fn),
    removeEventListener: (type: string, fn: (event: unknown) => void) => remove(listeners, type, fn),
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
  })
  vi.stubGlobal('document', {
    hidden: false,
    documentElement: root,
    body: null,
    addEventListener: () => {},
    removeEventListener: () => {},
    querySelectorAll: (selector: string) => (selector === '.el-overlay' ? overlays : []),
    elementsFromPoint: (x: number, y: number) => stackForPoint(x, y),
  })

  return {
    root,
    overlays,
    pageBg,
    setStack: (fn: (x: number, y: number) => FakeElement[]) => { stackForPoint = fn },
    pointerMove: (x: number, y: number) => {
      for (const fn of listeners.get('pointermove') ?? []) fn({ clientX: x, clientY: y })
    },
  }
}

describe('玻璃透明度', () => {
  it('50 是原来的样子', () => {
    expect(glassFactors(50)).toEqual({ tint: 1, blur: 1 })
  })
  it('往磨砂那边每差 25 翻一倍，模糊最多 2 倍', () => {
    expect(glassFactors(25)).toEqual({ tint: 2, blur: 2 })
    expect(glassFactors(0)).toEqual({ tint: 4, blur: 2 })
  })
  it('往通透那边模糊退得更快，最右边完全不模糊、底色很淡，看得清后面的字', () => {
    const at75 = glassFactors(75), at90 = glassFactors(90), at100 = glassFactors(100)
    expect(at75.blur).toBeLessThan(at75.tint)
    expect(at90.blur).toBeLessThan(.1)
    expect(at100.blur).toBe(0)
    expect(at100.tint).toBeCloseTo(.1)
  })
  it('超出范围按两端算', () => {
    expect(glassFactors(-20)).toEqual(glassFactors(0))
    expect(glassFactors(180)).toEqual(glassFactors(100))
  })
})

describe('模态弹层冻结底层玻璃', () => {
  it('打开弹窗时立刻取消待触发的延迟高光转动，并保持底层玻璃静止、弹层内玻璃照常响应', () => {
    vi.useFakeTimers()
    const env = setupDom()

    // 底层远处的玻璃（在 220px 外，会预约 REST 250ms 后的延迟高光转动）
    const bgGlass = new FakeElement({ left: 600, top: 220, width: 300, height: 50 })
    const bgParts = bgGlass.attachGlassParts()
    const unBg = trackLight(bgGlass as unknown as HTMLElement)

    // 先在左侧移动鼠标（类似点「+」下拉菜单里的「新建项目…」），此时尚未打开弹窗
    env.pointerMove(100, 150)
    vi.advanceTimersByTime(20)
    expect(bgParts.beam.style.transform).toBeUndefined()

    // 250ms 到点之前弹窗打开：必须立刻取消延迟转动并打上 cg-modal-open
    const overlay = new FakeElement({ left: 0, top: 0, width: 1920, height: 1080 })
    overlay.style.zIndex = '2010'
    const modalGlass = new FakeElement({ left: 800, top: 180, width: 120, height: 36 })
    const modalParts = modalGlass.attachGlassParts()
    overlay.append(modalGlass)
    env.overlays.push(overlay)
    const unModal = trackLight(modalGlass as unknown as HTMLElement)

    syncModalOverlay()
    expect(viewport.modalOpen).toBe(true)
    expect(env.root.classList.contains('cg-modal-open')).toBe(true)

    // 推进超过 REST(250ms)，底层玻璃不能被延迟高光驱动
    vi.advanceTimersByTime(400)
    expect(bgParts.beam.style.transform).toBeUndefined()
    expect(bgParts.sheen.style.opacity).toBeUndefined()

    // 鼠标移到弹窗上时，底层玻璃依然静止，弹窗内的玻璃照常跟随高光
    env.pointerMove(820, 190)
    vi.advanceTimersByTime(30)
    expect(bgParts.beam.style.transform).toBeUndefined()
    expect(bgParts.sheen.style.opacity).toBeUndefined()
    expect(modalParts.beam.style.transform).toMatch(/^rotate\(/)
    expect(modalParts.sheen.style.opacity).toBe('1.00')

    // 关闭弹窗后解除冻结，恢复底层玻璃响应
    overlay.style.display = 'none'
    syncModalOverlay()
    expect(viewport.modalOpen).toBe(false)
    expect(env.root.classList.contains('cg-modal-open')).toBe(false)

    env.pointerMove(650, 230)
    vi.advanceTimersByTime(30)
    expect(bgParts.beam.style.transform).toMatch(/^rotate\(/)

    unModal()
    unBg()
  })

  it('弹窗打开期间跳过底层玻璃的自适应明暗探测，关掉后自动补测', () => {
    vi.useFakeTimers()
    const env = setupDom()

    const bgGlass = new FakeElement({ left: 320, top: 220, width: 200, height: 48 })
    bgGlass.classList.add('cg')
    env.setStack(() => [bgGlass, env.pageBg])

    const overlay = new FakeElement({ left: 0, top: 0, width: 1920, height: 1080 })
    overlay.style.zIndex = '2020'
    env.overlays.push(overlay)
    syncModalOverlay()

    const untone = trackTone(bgGlass as unknown as HTMLElement)
    vi.advanceTimersByTime(200)
    expect(bgGlass.dataset.tone).toBeUndefined()

    overlay.style.display = 'none'
    syncModalOverlay()
    vi.advanceTimersByTime(120)
    expect(bgGlass.dataset.tone).toBe('light')

    untone()
  })

  it('叠层模态框仅在唯一顶层 .el-overlay 上标记 .cg-top-overlay，关闭顶层后回退到下层', () => {
    const env = setupDom()
    const lower = new FakeElement({ left: 0, top: 0, width: 1920, height: 1080 })
    lower.style.zIndex = '2010'
    const upper = new FakeElement({ left: 0, top: 0, width: 1920, height: 1080 })
    upper.style.zIndex = '2020'
    env.overlays.push(lower)

    syncModalOverlay()
    expect(lower.classList.contains('cg-top-overlay')).toBe(true)

    env.overlays.push(upper)
    syncModalOverlay()
    expect(lower.classList.contains('cg-top-overlay')).toBe(false)
    expect(upper.classList.contains('cg-top-overlay')).toBe(true)

    upper.style.display = 'none'
    syncModalOverlay()
    expect(upper.classList.contains('cg-top-overlay')).toBe(false)
    expect(lower.classList.contains('cg-top-overlay')).toBe(true)

    lower.style.display = 'none'
    syncModalOverlay()
    expect(lower.classList.contains('cg-top-overlay')).toBe(false)
    expect(viewport.modalOpen).toBe(false)
  })

  it('trackTone 能正确解析 color-mix 产生的 color(srgb ...) 背景亮度', () => {
    vi.useFakeTimers()
    const env = setupDom()
    env.pageBg.style.backgroundColor = 'color(srgb 0.05 0.06 0.09 / 0.95)'

    const glassEl = new FakeElement({ left: 100, top: 100, width: 180, height: 40 })
    glassEl.classList.add('cg')
    env.setStack(() => [glassEl, env.pageBg])

    const untone = trackTone(glassEl as unknown as HTMLElement)
    vi.advanceTimersByTime(120)
    expect(glassEl.dataset.tone).toBe('dark')
    untone()
  })

  it('浏览器环境首次加载模块时不触发 viewport 未初始化错误并立刻写入 --cg-k / --cg-blur-k', async () => {
    const vars = new Map<string, string>()
    const root = {
      classList: new FakeClassList(),
      style: {
        getPropertyValue: (k: string) => vars.get(k) ?? '',
        setProperty: (k: string, v: string) => { vars.set(k, v) },
      },
    }
    vi.stubGlobal('document', { documentElement: root, hidden: false })
    vi.resetModules()
    const mod = await import('./runtime')
    expect(root.classList.contains('cg-on')).toBe(true)
    expect(vars.get('--cg-k')).toBe('0.280')
    expect(vars.get('--cg-blur-k')).toBe('0.040')
    expect(mod.viewport.resizing).toBe(false)
  })

  it('CodeMirror 6 嵌套在宿主容器（body > div > .cm-tooltip）中的浮层自动获得高于弹层的递增 z-index', async () => {
    const observers: { target?: unknown; cb: (records: { addedNodes: unknown[]; removedNodes: unknown[] }[]) => void }[] = []
    class MockMutationObserver {
      cb: (records: { addedNodes: unknown[]; removedNodes: unknown[] }[]) => void
      constructor(cb: (records: { addedNodes: unknown[]; removedNodes: unknown[] }[]) => void) {
        this.cb = cb
      }
      observe(target: unknown) {
        observers.push({ target, cb: this.cb })
      }
      disconnect() {}
    }
    class MockHtmlEl extends FakeElement {
      id = ''
      childList: MockHtmlEl[] = []
      get children() { return this.childList }
      querySelectorAll(sel: string): MockHtmlEl[] {
        return sel === '.cm-tooltip' ? this.childList.filter((c) => c.classList.contains('cm-tooltip')) : []
      }
    }
    const root = new MockHtmlEl()
    root.style.setProperty = (() => {}) as unknown as string
    root.style.getPropertyValue = (() => '') as unknown as string
    const body = new MockHtmlEl()
    vi.stubGlobal('HTMLElement', MockHtmlEl)
    vi.stubGlobal('MutationObserver', MockMutationObserver)
    vi.stubGlobal('document', {
      hidden: false,
      documentElement: root,
      body,
      querySelectorAll: () => [],
    })
    vi.resetModules()
    const mod = await import('./runtime')
    mod.syncModalOverlay()

    // 模拟 CM6 挂载外层容器 div.ͼ1 到 document.body
    const cmHost = new MockHtmlEl()
    cmHost.classList.add('ͼ1')
    body.childList.push(cmHost)
    const bodyObs = observers.find((o) => o.target === body)
    expect(bodyObs).toBeDefined()
    bodyObs!.cb([{ addedNodes: [cmHost], removedNodes: [] }])

    // 模拟后续打开自动补全：向 div.ͼ1 内插入 .cm-tooltip
    const tip1 = new MockHtmlEl()
    tip1.classList.add('cm-tooltip')
    const tip2 = new MockHtmlEl()
    tip2.classList.add('cm-tooltip')
    const hostObs = observers.find((o) => o.target === cmHost)
    expect(hostObs).toBeDefined()
    hostObs!.cb([{ addedNodes: [tip1, tip2], removedNodes: [] }])

    expect(Number(tip1.style.zIndex)).toBeGreaterThan(2000)
    expect(Number(tip2.style.zIndex)).toBeGreaterThan(Number(tip1.style.zIndex))
  })

  it('同规格 GlassPane 共享同一 SVG <filter> 节点，近距追光直驱无 .cg-rest 过渡且静止态零轮询探测', async () => {
    vi.useFakeTimers()
    const env = setupDom()
    env.root.style.setProperty = (() => {}) as unknown as string
    env.root.style.getPropertyValue = (() => '') as unknown as string
    class SvgMockNode {
      tag: string
      attrs: Record<string, string> = {}
      children: SvgMockNode[] = []
      style: Record<string, string> = {}
      ownerDocument: unknown
      isConnected = true
      constructor(tag: string, doc: unknown) {
        this.tag = tag
        this.ownerDocument = doc
      }
      setAttribute(k: string, v: string) { this.attrs[k] = v }
      appendChild(c: SvgMockNode) { this.children.push(c); return c }
      remove() { this.isConnected = false }
    }
    const bodyNodes: SvgMockNode[] = []
    const docObj = {
      hidden: false,
      documentElement: env.root,
      body: {
        appendChild: (n: SvgMockNode) => { bodyNodes.push(n); return n },
      },
      createElementNS: (_ns: string, tag: string) => new SvgMockNode(tag, docObj),
      addEventListener: () => {},
      removeEventListener: () => {},
      querySelectorAll: () => [],
      elementsFromPoint: () => [env.pageBg],
    }
    vi.stubGlobal('document', docObj)
    vi.resetModules()
    const mod = await import('./runtime')

    const spec = { width: 108, height: 34, radius: 17, bezel: 10, edge: 8.5, magnify: 0 }
    const img = { url: 'data:image/png;base64,AA==', scale: 14, width: 108, height: 34 }
    const h1 = mod.acquireLensFilter(spec, img, 14, true)!
    const h2 = mod.acquireLensFilter(spec, img, 14, true)!
    expect(h1.id).toBe(h2.id)
    expect(mod.sharedFilterStats()).toEqual({ totalFilters: 1, activeFilters: 1, activeRefs: 2 })
    h1.release()
    expect(mod.sharedFilterStats().activeRefs).toBe(1)
    h2.release()
    expect(mod.sharedFilterStats().activeRefs).toBe(0)

    // 近距实时追光（<220px）不挂 .cg-rest，停稳 250ms 后的远距补齐才挂 .cg-rest
    const nearGlass = new FakeElement({ left: 100, top: 100, width: 100, height: 36 })
    const nearParts = nearGlass.attachGlassParts()
    const farGlass = new FakeElement({ left: 700, top: 500, width: 100, height: 36 })
    const farParts = farGlass.attachGlassParts()
    const unNear = mod.trackLight(nearGlass as unknown as HTMLElement)
    const unFar = mod.trackLight(farGlass as unknown as HTMLElement)

    let rectReads = 0
    const origNearRect = nearGlass.getBoundingClientRect.bind(nearGlass)
    nearGlass.getBoundingClientRect = () => { rectReads++; return origNearRect() }

    env.pointerMove(120, 115)
    vi.advanceTimersByTime(20)
    expect(nearParts.sheen.classList.contains('cg-rest')).toBe(false)
    expect(rectReads).toBe(1)

    // 连续第二次移动复用缓存的包围盒，0 次额外 getBoundingClientRect
    env.pointerMove(135, 118)
    vi.advanceTimersByTime(20)
    expect(rectReads).toBe(1)

    // 停稳 250ms 后远距玻璃开启 .cg-rest 平滑过渡
    vi.advanceTimersByTime(260)
    expect(farParts.sheen.classList.contains('cg-rest')).toBe(true)

    // trackTone 静止 10 秒不再产生 1.5s 轮询 elementsFromPoint 调用
    let probeHits = 0
    docObj.elementsFromPoint = () => { probeHits++; return [nearGlass, env.pageBg] }
    nearGlass.classList.add('cg')
    const unTone = mod.trackTone(nearGlass as unknown as HTMLElement)
    vi.advanceTimersByTime(120)
    const initialHits = probeHits
    vi.advanceTimersByTime(10_000)
    expect(probeHits).toBe(initialHits)

    unTone()
    unNear()
    unFar()
  })
})
