// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, h, nextTick, ref, type SetupContext } from 'vue'

const { invokeMock, browserOpenRef, listenHandlers, unlistenSpies, warningMock } = vi.hoisted(() => ({
  invokeMock: vi.fn(async (cmd: string, _args?: Record<string, unknown>) => {
    if (cmd === 'browser_tabs') return { tabs: [{ id: 1, url: 'https://example.com', title: 'Example', loading: false, devtools: false, icon: '' }], active: 1 }
    return null
  }),
  browserOpenRef: { value: null as unknown },
  listenHandlers: new Map<string, (e: { payload: unknown }) => void>(),
  unlistenSpies: new Map<string, ReturnType<typeof vi.fn>>(),
  warningMock: vi.fn(),
}))

vi.mock('@tauri-apps/api/core', () => ({ invoke: (cmd: string, args?: Record<string, unknown>) => invokeMock(cmd, args) }))
vi.mock('@tauri-apps/api/event', () => ({
  listen: vi.fn(async (ev: string, cb: (e: { payload: unknown }) => void) => {
    listenHandlers.set(ev, cb)
    const un = vi.fn()
    unlistenSpies.set(ev, un)
    return un
  }),
}))
vi.mock('element-plus', () => ({ ElMessage: { warning: warningMock }, ElMessageBox: { confirm: vi.fn() } }))
vi.mock('../platform', () => ({ isTauri: true }))
vi.mock('../os', () => ({ isMac: false }))
vi.mock('../state', async () => {
  const { ref: rf } = await import('vue')
  const open = rf(true)
  browserOpenRef.value = open
  return {
    browserOpen: open,
    browserRequest: rf(null),
    uiPref: () => '',
    setUiPref: vi.fn(),
  }
})
vi.mock('../browser/address', async () => {
  const { ref: rf } = await import('vue')
  return {
    toUrl: (s: string) => s,
    history: rf([]),
    addVisit: vi.fn(),
    removeVisit: vi.fn(),
    clearHistory: vi.fn(),
    siteOf: (s: string) => s,
    visitTime: () => '',
  }
})

const { default: BrowserDrawer } = await import('./BrowserDrawer.vue')
const flush = () => new Promise((r) => setTimeout(r, 0))

class FakeEl {
  id = ''
  isConnected = true
  style: Record<string, string> = {}
  classList: { contains: (c: string) => boolean }
  children: FakeEl[] = []
  private classes: string[]
  private rect: DOMRect
  constructor(classes: string[], rect: { left: number; top: number; right: number; bottom: number }, zIndex = 'auto') {
    this.classes = classes
    this.classList = { contains: (c: string) => this.classes.includes(c) }
    this.style.zIndex = zIndex
    this.rect = {
      ...rect,
      x: rect.left,
      y: rect.top,
      width: rect.right - rect.left,
      height: rect.bottom - rect.top,
      toJSON: () => ({}),
    }
  }
  setRect(rect: { left: number; top: number; right: number; bottom: number }) {
    this.rect = {
      ...rect,
      x: rect.left,
      y: rect.top,
      width: rect.right - rect.left,
      height: rect.bottom - rect.top,
      toJSON: () => ({}),
    }
  }
  matches(sel: string) {
    return sel.split(',').some((s) => this.classes.includes(s.trim().replace(/^\./, '')))
  }
  getClientRects() {
    return this.style.display === 'none' ? [] : [this.rect]
  }
  getBoundingClientRect() {
    return this.rect
  }
  querySelectorAll(sel: string): FakeEl[] {
    const want = sel.split(',').map((s) => s.trim().replace(/^\./, ''))
    const out: FakeEl[] = []
    const walk = (el: FakeEl) => {
      for (const c of el.children) {
        if (want.some((w) => c.classes.includes(w))) out.push(c)
        walk(c)
      }
    }
    walk(this)
    return out
  }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.clearAllMocks()
  listenHandlers.clear()
  unlistenSpies.clear()
  const open = browserOpenRef.value as ReturnType<typeof ref<boolean>>
  open.value = true
})

describe('B240: BrowserDrawer 遮挡检测覆盖 PendingPromptDock 摘要浮层与拖入网页区的胶囊', () => {
  it('胶囊在顶部导航区时不遮挡网页，展开摘要浮层或拖动胶囊进入网页区时实时隐藏原生子 WebView', async () => {
    const observed = new Map<object, { cb: MutationCallback; opts: MutationObserverInit }>()
    class FakeMutationObserver {
      cb: MutationCallback
      constructor(cb: MutationCallback) {
        this.cb = cb
      }
      observe(target: object, opts: MutationObserverInit) {
        observed.set(target, { cb: this.cb, opts })
      }
      disconnect() {
        for (const [k, v] of observed) {
          if (v.cb === this.cb) observed.delete(k)
        }
      }
    }

    const selfOverlay = new FakeEl(['el-overlay', 'browser-overlay'], { left: 0, top: 0, right: 1280, bottom: 800 }, '2002')
    const dockLayer = new FakeEl(['ferry-dock-layer'], { left: 0, top: 0, right: 1280, bottom: 800 }, '2003')
    const dockAnchor = new FakeEl(['ferry-dock-anchor'], { left: 440, top: 10, right: 840, bottom: 48 })
    const dockPill = new FakeEl(['ferry-dock-pill'], { left: 440, top: 10, right: 840, bottom: 48 })
    const dockPopover = new FakeEl(['ferry-dock-popover'], { left: 420, top: 56, right: 860, bottom: 320 })
    dockAnchor.children.push(dockPill)
    dockLayer.children.push(dockAnchor)

    const fakeBody = { nodeName: 'BODY' }
    vi.stubGlobal('HTMLElement', FakeEl)
    vi.stubGlobal('Document', class {})
    vi.stubGlobal('ShadowRoot', class {})
    vi.stubGlobal('MutationObserver', FakeMutationObserver)
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
    vi.stubGlobal('getComputedStyle', (el: FakeEl) => ({
      display: el.style.display || 'block',
      visibility: 'visible',
      zIndex: el.style.zIndex || 'auto',
    }))
    vi.stubGlobal('requestAnimationFrame', (fn: FrameRequestCallback) => {
      queueMicrotask(() => fn(0))
      return 1
    })
    vi.stubGlobal('document', {
      hidden: false,
      activeElement: null,
      body: fakeBody,
      querySelector: (sel: string) => (sel === 'body > .el-overlay.browser-overlay' ? selfOverlay : null),
      querySelectorAll: (sel: string) => {
        if (sel === 'body > .el-overlay') return [selfOverlay]
        if (sel === 'body > .ferry-dock-layer') return [dockLayer]
        return []
      },
    })
    vi.stubGlobal('window', {
      devicePixelRatio: 1,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      setInterval: vi.fn(() => 1),
      clearInterval: vi.fn(),
      setTimeout: globalThis.setTimeout.bind(globalThis),
      clearTimeout: globalThis.clearTimeout.bind(globalThis),
    })

    interface DomNode {
      tag: string
      text: string
      props: Record<string, unknown>
      children: DomNode[]
      parent?: DomNode
      style: Record<string, string>
      value: string
      type?: string
      composing?: boolean
      querySelector: () => null
      getAttribute: () => null
      getRootNode: () => object
      addEventListener: () => void
      removeEventListener: () => void
      focus: () => void
      blur: () => void
      select: () => void
      getBoundingClientRect: () => DOMRect
    }
    const zeroRect: DOMRect = { left: 0, top: 0, right: 0, bottom: 0, x: 0, y: 0, width: 0, height: 0, toJSON: () => ({}) }
    const vpRect: DOMRect = { left: 200, top: 82, right: 1280, bottom: 800, x: 200, y: 82, width: 1080, height: 718, toJSON: () => ({}) }
    const makeNode = (tag: string, t = ''): DomNode => ({
      tag,
      text: t,
      props: {},
      children: [],
      style: {},
      value: '',
      type: 'text',
      composing: false,
      querySelector: () => null,
      getAttribute: () => null,
      getRootNode: () => ({}),
      addEventListener: () => {},
      removeEventListener: () => {},
      focus: () => {},
      blur: () => {},
      select: () => {},
      getBoundingClientRect: () => zeroRect,
    })
    const insertNode = (n: DomNode, p: DomNode, before?: DomNode | null) => {
      if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n)
      n.parent = p
      p.children.splice(before ? p.children.indexOf(before) : p.children.length, 0, n)
    }
    const domRenderer = createRenderer<DomNode, DomNode>({
      createElement: (tag) => makeNode(tag),
      createText: (t) => makeNode('text', t),
      createComment: () => makeNode('comment'),
      setText(n, t) { n.text = t },
      setElementText(n, t) { n.text = t; n.children = [] },
      patchProp(n, k, _old, value) {
        n.props[k] = value
        if (k === 'class' && (value === 'viewport' || value === 'page')) {
          n.getBoundingClientRect = () => vpRect
        }
      },
      insert: insertNode,
      insertStaticContent(content, parent, anchor) {
        const n = makeNode('static', content)
        insertNode(n, parent, anchor)
        return [n, n]
      },
      remove(n) { if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n) },
      parentNode: (n) => n.parent ?? null,
      nextSibling: (n) => n.parent?.children[n.parent.children.indexOf(n) + 1] ?? null,
    })

    const root = makeNode('root')
    let emitOpened!: () => void
    const app = domRenderer.createApp(BrowserDrawer as never, { side: 200 })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElDrawer', {
      props: ['modelValue'],
      emits: ['update:modelValue', 'opened', 'close'],
      setup(_p: Record<string, unknown>, { slots, emit }: SetupContext) {
        emitOpened = () => emit('opened')
        return () => h('div', { class: 'el-drawer' }, slots.default?.())
      },
    })
    app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.mount(root)

    try {
      await flush()
      emitOpened()
      await nextTick()
      await flush()

      const layoutCalls = () =>
        invokeMock.mock.calls
          .filter((c) => c[0] === 'browser_layout')
          .map((c) => c[1] as { page: unknown } | undefined)

      // 1. 胶囊仅在顶部 y=10..48（未重叠 y=82..800 的网页区域）：子 WebView 正常显示
      expect(layoutCalls().at(-1)?.page).not.toBeNull()

      // 验证 MutationObserver 监听了 .ferry-dock-layer 的子树与 style 变化
      const dockObs = observed.get(dockLayer)
      expect(dockObs).toBeDefined()
      expect(dockObs!.opts.subtree).toBe(true)
      expect(dockObs!.opts.childList).toBe(true)
      expect(dockObs!.opts.attributes).toBe(true)

      // 2. 展开 PendingPromptDock 摘要浮层（y=56..320，与网页区重叠）：立即让位隐藏子 WebView
      dockAnchor.children.push(dockPopover)
      dockObs!.cb([] as unknown as MutationRecord[], {} as MutationObserver)
      await flush()
      expect(layoutCalls().at(-1)?.page).toBeNull()

      // 3. 收起摘要浮层：恢复显示子 WebView
      dockAnchor.children = [dockPill]
      dockObs!.cb([] as unknown as MutationRecord[], {} as MutationObserver)
      await flush()
      expect(layoutCalls().at(-1)?.page).not.toBeNull()

      // 4. 向下拖动胶囊进入网页区域（y=100..138）：立即隐藏子 WebView
      dockPill.setRect({ left: 440, top: 100, right: 840, bottom: 138 })
      dockObs!.cb([] as unknown as MutationRecord[], {} as MutationObserver)
      await flush()
      expect(layoutCalls().at(-1)?.page).toBeNull()
    } finally {
      app.unmount()
    }
  })

  it('R34 + R54: 预展开浮层在 onOpened 时重算遮挡，窗口/视口 resize 更新遮挡，且监听 browser-notice 提示并在卸载时解绑', async () => {
    let resizeCb: (() => void) | undefined
    const winListeners = new Map<string, Set<(...args: unknown[]) => void>>()

    const selfOverlay = new FakeEl(['el-overlay', 'browser-overlay'], { left: 0, top: 0, right: 1280, bottom: 800 }, '2002')
    const dockLayer = new FakeEl(['ferry-dock-layer'], { left: 0, top: 0, right: 1280, bottom: 800 }, '2003')
    const dockAnchor = new FakeEl(['ferry-dock-anchor'], { left: 440, top: 10, right: 840, bottom: 48 })
    const dockPill = new FakeEl(['ferry-dock-pill'], { left: 440, top: 10, right: 840, bottom: 48 })
    // 抽屉打开前就已经展开的摘要浮层（覆盖 y=56..320）
    const dockPopover = new FakeEl(['ferry-dock-popover'], { left: 420, top: 56, right: 860, bottom: 320 })
    dockAnchor.children.push(dockPill, dockPopover)
    dockLayer.children.push(dockAnchor)

    const fakeBody = { nodeName: 'BODY' }
    vi.stubGlobal('HTMLElement', FakeEl)
    vi.stubGlobal('Document', class {})
    vi.stubGlobal('ShadowRoot', class {})
    vi.stubGlobal('MutationObserver', class { observe() {} disconnect() {} })
    vi.stubGlobal('ResizeObserver', class {
      constructor(cb: () => void) { resizeCb = cb }
      observe() {}
      disconnect() {}
    })
    vi.stubGlobal('getComputedStyle', (el: FakeEl) => ({
      display: el.style.display || 'block',
      visibility: 'visible',
      zIndex: el.style.zIndex || 'auto',
    }))
    vi.stubGlobal('requestAnimationFrame', (fn: FrameRequestCallback) => {
      queueMicrotask(() => fn(0))
      return 1
    })
    vi.stubGlobal('document', {
      hidden: false,
      activeElement: null,
      body: fakeBody,
      querySelector: (sel: string) => (sel === 'body > .el-overlay.browser-overlay' ? selfOverlay : null),
      querySelectorAll: (sel: string) => {
        if (sel === 'body > .el-overlay') return [selfOverlay]
        if (sel === 'body > .ferry-dock-layer') return [dockLayer]
        return []
      },
    })
    vi.stubGlobal('window', {
      devicePixelRatio: 1,
      addEventListener: vi.fn((ev: string, fn: (...args: unknown[]) => void) => {
        const set = winListeners.get(ev) ?? new Set()
        set.add(fn)
        winListeners.set(ev, set)
      }),
      removeEventListener: vi.fn((ev: string, fn: (...args: unknown[]) => void) => {
        winListeners.get(ev)?.delete(fn)
      }),
      setInterval: vi.fn(() => 1),
      clearInterval: vi.fn(),
      setTimeout: globalThis.setTimeout.bind(globalThis),
      clearTimeout: globalThis.clearTimeout.bind(globalThis),
    })

    interface DomNode {
      tag: string
      text: string
      props: Record<string, unknown>
      children: DomNode[]
      parent?: DomNode
      style: Record<string, string>
      value: string
      type?: string
      composing?: boolean
      querySelector: () => null
      getAttribute: () => null
      getRootNode: () => object
      addEventListener: () => void
      removeEventListener: () => void
      focus: () => void
      blur: () => void
      select: () => void
      getBoundingClientRect: () => DOMRect
    }
    const zeroRect: DOMRect = { left: 0, top: 0, right: 0, bottom: 0, x: 0, y: 0, width: 0, height: 0, toJSON: () => ({}) }
    // 模拟抽屉展开动画前 viewport 宽高为 0，进入 onOpened 后就位
    let currentVpRect: DOMRect = zeroRect
    const makeNode = (tag: string, t = ''): DomNode => ({
      tag,
      text: t,
      props: {},
      children: [],
      style: {},
      value: '',
      type: 'text',
      composing: false,
      querySelector: () => null,
      getAttribute: () => null,
      getRootNode: () => ({}),
      addEventListener: () => {},
      removeEventListener: () => {},
      focus: () => {},
      blur: () => {},
      select: () => {},
      getBoundingClientRect: () => zeroRect,
    })
    const insertNode = (n: DomNode, p: DomNode, before?: DomNode | null) => {
      if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n)
      n.parent = p
      p.children.splice(before ? p.children.indexOf(before) : p.children.length, 0, n)
    }
    const domRenderer = createRenderer<DomNode, DomNode>({
      createElement: (tag) => makeNode(tag),
      createText: (t) => makeNode('text', t),
      createComment: () => makeNode('comment'),
      setText(n, t) { n.text = t },
      setElementText(n, t) { n.text = t; n.children = [] },
      patchProp(n, k, _old, value) {
        n.props[k] = value
        if (k === 'class' && (value === 'viewport' || value === 'page')) {
          n.getBoundingClientRect = () => currentVpRect
        }
      },
      insert: insertNode,
      insertStaticContent(content, parent, anchor) {
        const n = makeNode('static', content)
        insertNode(n, parent, anchor)
        return [n, n]
      },
      remove(n) { if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n) },
      parentNode: (n) => n.parent ?? null,
      nextSibling: (n) => n.parent?.children[n.parent.children.indexOf(n) + 1] ?? null,
    })

    const root = makeNode('root')
    let emitOpened!: () => void
    const app = domRenderer.createApp(BrowserDrawer as never, { side: 200 })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElDrawer', {
      props: ['modelValue'],
      emits: ['update:modelValue', 'opened', 'close'],
      setup(_p: Record<string, unknown>, { slots, emit }: SetupContext) {
        emitOpened = () => emit('opened')
        return () => h('div', { class: 'el-drawer' }, slots.default?.())
      },
    })
    app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.mount(root)

    try {
      await flush()

      // R34 (a): 抽屉滑出到位，onOpened() 触发时 viewport 已有尺寸，立即检出预展开的 dockPopover 重叠，绝不盖住浮层
      currentVpRect = { left: 200, top: 82, right: 1280, bottom: 800, x: 200, y: 82, width: 1080, height: 718, toJSON: () => ({}) }
      emitOpened()
      await nextTick()
      await flush()

      const layoutCalls = () =>
        invokeMock.mock.calls
          .filter((c) => c[0] === 'browser_layout')
          .map((c) => c[1] as { page: unknown } | undefined)
      expect(layoutCalls().at(-1)?.page).toBeNull()

      // R34 (b): 无任何 DOM 变更，仅 viewport 经 ResizeObserver 缩小右移脱离浮层区域 -> 恢复显示子 WebView
      currentVpRect = { left: 900, top: 82, right: 1280, bottom: 800, x: 900, y: 82, width: 380, height: 718, toJSON: () => ({}) }
      resizeCb?.()
      await nextTick()
      await flush()
      expect(layoutCalls().at(-1)?.page).not.toBeNull()

      // 窗口 resize 使 viewport 再次左移与浮层重叠 -> 立即隐藏子 WebView
      currentVpRect = { left: 200, top: 82, right: 1280, bottom: 800, x: 200, y: 82, width: 1080, height: 718, toJSON: () => ({}) }
      for (const fn of winListeners.get('resize') ?? []) fn()
      await nextTick()
      await flush()
      expect(layoutCalls().at(-1)?.page).toBeNull()

      // R54: 收到后端 browser-notice 事件时通过 ElMessage.warning 提示用户
      const noticeHandler = listenHandlers.get('browser-notice')
      expect(noticeHandler).toBeDefined()
      noticeHandler!({ payload: { message: '最多同时打开 20 个标签页，请先关闭不需要的标签' } })
      expect(warningMock).toHaveBeenCalledWith('最多同时打开 20 个标签页，请先关闭不需要的标签')
    } finally {
      app.unmount()
    }
    // 卸载时自动注销 browser-notice 与 window resize 监听
    expect(unlistenSpies.get('browser-notice')).toHaveBeenCalledTimes(1)
    expect(winListeners.get('resize')?.size ?? 0).toBe(0)
  })
})
