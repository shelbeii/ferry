import { afterEach, describe, expect, it, vi } from 'vitest'
import { glassFactors, syncModalOverlay, trackTone, viewport } from './runtime'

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

  constructor(rect = { left: 0, top: 0, width: 100, height: 40 }) {
    this.rect = { ...rect, right: rect.left + rect.width, bottom: rect.top + rect.height }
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

  querySelector(): FakeElement | null {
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
    listeners,
    setStack: (fn: (x: number, y: number) => FakeElement[]) => { stackForPoint = fn },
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
  it('打开与关闭弹窗时正确切换 cg-modal-open，且运行时不挂载任何全局 pointermove 追光监听', () => {
    const env = setupDom()

    const overlay = new FakeElement({ left: 0, top: 0, width: 1920, height: 1080 })
    overlay.style.zIndex = '2010'
    env.overlays.push(overlay)

    syncModalOverlay()
    expect(viewport.modalOpen).toBe(true)
    expect(env.root.classList.contains('cg-modal-open')).toBe(true)
    expect(env.listeners.get('pointermove')?.size ?? 0).toBe(0)

    overlay.style.display = 'none'
    syncModalOverlay()
    expect(viewport.modalOpen).toBe(false)
    expect(env.root.classList.contains('cg-modal-open')).toBe(false)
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

  it('同规格 GlassPane 共享同一 SVG <filter> 节点，静止态零轮询探测且零 pointermove 追光监听', async () => {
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

    // trackTone 静止 10 秒不再产生 1.5s 轮询 elementsFromPoint 调用，且全局不注册 pointermove
    const glassEl = new FakeElement({ left: 100, top: 100, width: 100, height: 36 })
    let probeHits = 0
    docObj.elementsFromPoint = () => { probeHits++; return [glassEl, env.pageBg] }
    glassEl.classList.add('cg')
    const unTone = mod.trackTone(glassEl as unknown as HTMLElement)
    vi.advanceTimersByTime(120)
    const initialHits = probeHits
    vi.advanceTimersByTime(10_000)
    expect(probeHits).toBe(initialHits)
    expect(env.listeners.get('pointermove')?.size ?? 0).toBe(0)

    // 关闭液态玻璃后立即清理空闲 SVG <filter> 节点，释放离屏滤镜资源
    expect(mod.sharedFilterStats().totalFilters).toBe(1)
    mod.glass.enabled = false
    await Promise.resolve()
    expect(mod.sharedFilterStats()).toEqual({ totalFilters: 0, activeFilters: 0, activeRefs: 0 })
    mod.glass.enabled = true

    unTone()
  })
})
