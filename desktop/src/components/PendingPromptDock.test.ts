// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, h, nextTick, type SetupContext } from 'vue'
import { all, node } from './db/testRenderer'
import { clearDockPrompts, upsertDockPrompt } from '../pendingPrompts'

vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), error: vi.fn() },
}))

type MockOverlay = {
  className: string
  classList: { contains: (c: string) => boolean }
  style: { display: string; zIndex: string }
  hasPromptModal: boolean
  querySelector: (sel: string) => unknown
  querySelectorAll: (sel: string) => MockOverlay[]
}

function makeOverlay(zIndex: number, opts: { display?: string; promptModal?: boolean; className?: string } = {}): MockOverlay {
  const cls = opts.className ?? 'el-overlay'
  return {
    className: cls,
    classList: { contains: (c: string) => cls.split(/\s+/).includes(c) },
    style: { display: opts.display ?? '', zIndex: String(zIndex) },
    hasPromptModal: !!opts.promptModal,
    querySelector: (sel: string) => (sel === '.ferry-prompt-modal' && opts.promptModal ? {} : null),
    querySelectorAll: () => [],
  }
}

const { default: PendingPromptDock } = await import('./PendingPromptDock.vue')

afterEach(() => {
  clearDockPrompts()
  vi.unstubAllGlobals()
  vi.clearAllMocks()
})

describe('B197: PendingPromptDock 双向 z-index 同步（重开抽屉不遮挡 & 绝不反盖活跃弹窗）', () => {
  it('监听已驻留抽屉的 style 变更并钳制在活跃 .ferry-prompt-modal 之下', async () => {
    const overlays: MockOverlay[] = []
    const observedTargets = new Map<object, { cb: MutationCallback; opts: MutationObserverInit }>()

    class FakeMutationObserver {
      cb: MutationCallback
      constructor(cb: MutationCallback) {
        this.cb = cb
      }
      observe(target: object, opts: MutationObserverInit) {
        observedTargets.set(target, { cb: this.cb, opts })
      }
      disconnect() {
        for (const [k, v] of observedTargets) {
          if (v.cb === this.cb) observedTargets.delete(k)
        }
      }
    }

    const fakeBody = {
      querySelectorAll: (sel: string) => (sel === '.el-overlay' ? overlays : []),
    }
    vi.stubGlobal('MutationObserver', FakeMutationObserver)
    vi.stubGlobal('getComputedStyle', (el: MockOverlay) => ({
      display: el.style.display || 'block',
      zIndex: el.style.zIndex || 'auto',
    }))
    vi.stubGlobal('document', {
      hidden: false,
      body: fakeBody,
      documentElement: { classList: { toggle: vi.fn() } },
      querySelectorAll: (sel: string) => (sel === '.el-overlay' ? overlays : []),
    })
    vi.stubGlobal('window', {
      setInterval: vi.fn(() => 1),
      clearInterval: vi.fn(),
      setTimeout: globalThis.setTimeout.bind(globalThis),
      clearTimeout: globalThis.clearTimeout.bind(globalThis),
      requestAnimationFrame: (fn: FrameRequestCallback) => { fn(0); return 0 },
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      innerWidth: 1280,
      innerHeight: 800,
    })

    // 1. 抽屉（如常驻的 TunnelDrawer / 重开的 DbDrawer）先挂载且初始隐藏
    const drawerOverlay = makeOverlay(2002, { display: 'none' })
    overlays.push(drawerOverlay)

    const root = node('root')
    const bodyHost = node('body')
    const teleportRenderer = createRenderer({
      createElement: (tag) => node(tag),
      createText: (t) => node('text', t),
      createComment: () => node('comment'),
      setText(n, t) { n.text = t },
      setElementText(n, t) { n.text = t; n.children = [] },
      patchProp(n, k, _old, value) { n.props[k] = value },
      insert(n, p, before) {
        if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n)
        n.parent = p
        p.children.splice(before ? p.children.indexOf(before) : p.children.length, 0, n)
      },
      remove(n) { if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n) },
      parentNode: (n) => n.parent ?? null,
      nextSibling: (n) => n.parent?.children[n.parent.children.indexOf(n) + 1] ?? null,
      querySelector: () => bodyHost,
    })
    const app = teleportRenderer.createApp({
      render: () => h(PendingPromptDock),
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElIcon', {
      setup(_p: Record<string, unknown>, { slots }: SetupContext) {
        return () => h('span', null, slots.default?.())
      },
    })
    app.mount(root)

    try {
      const dockLayerZ = () => {
        const layer = all(bodyHost).find((n) => String(n.props.class ?? '').includes('ferry-dock-layer'))
        return (layer?.props.style as { zIndex?: number } | undefined)?.zIndex
      }

      // 2. 收起一条待处理提示进入胶囊
      upsertDockPrompt({
        id: 'mcp-approvals',
        kind: 'mcp-approval',
        badge: 'MCP 确认',
        title: '改数据库 orders',
        onRestore: vi.fn(),
      })
      await nextTick()
      expect(dockLayerZ()).toBe(2001)

      // 3. 场景 A：已驻留 DOM 的抽屉重新打开（仅原地修改 style.display 与 style.zIndex，不增删 body 子节点）
      drawerOverlay.style.display = ''
      drawerOverlay.style.zIndex = '2040'
      const attrEntry = observedTargets.get(drawerOverlay)
      expect(attrEntry).toBeDefined()
      expect(attrEntry!.opts.attributes).toBe(true)
      attrEntry!.cb([] as unknown as MutationRecord[], {} as MutationObserver)
      await nextTick()
      expect(dockLayerZ()).toBe(2041)

      // 4. 场景 B：新的活跃前台提示弹窗（.ferry-prompt-modal）挂载在 z-index 2045，胶囊绝不能反盖在其上方
      const promptOverlay = makeOverlay(2045, { promptModal: true })
      overlays.push(promptOverlay)
      const bodyEntry = observedTargets.get(fakeBody)!
      bodyEntry.cb([{ addedNodes: [promptOverlay] }] as unknown as MutationRecord[], {} as MutationObserver)
      await nextTick()
      expect(dockLayerZ()).toBeLessThan(2045)
      expect(dockLayerZ()).toBeGreaterThan(2040)

      // 5. 抽屉关闭后，仅剩活跃提示弹窗（2005），胶囊保持在 2005 以下
      drawerOverlay.style.display = 'none'
      promptOverlay.style.zIndex = '2005'
      observedTargets.get(promptOverlay)!.cb([] as unknown as MutationRecord[], {} as MutationObserver)
      await nextTick()
      expect(dockLayerZ()).toBeLessThan(2005)
    } finally {
      app.unmount()
    }
  })
})
