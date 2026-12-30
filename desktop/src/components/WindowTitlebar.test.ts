// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { all, node, renderer } from './db/testRenderer'

type TestNode = ReturnType<typeof node>

const mocks = vi.hoisted(() => ({
  isTauri: true,
  isMac: false,
  invoke: vi.fn(),
  minimize: vi.fn(),
  toggleMaximize: vi.fn(),
  close: vi.fn(),
  isMaximized: vi.fn(),
  isFocused: vi.fn(),
  startResizeDragging: vi.fn(),
  onResized: vi.fn(),
  onFocusChanged: vi.fn(),
}))

vi.mock('../platform', () => ({
  get isTauri() { return mocks.isTauri },
}))
vi.mock('../os', () => ({
  get isMac() { return mocks.isMac },
}))
vi.mock('@tauri-apps/api/core', () => ({
  invoke: (...args: unknown[]) => mocks.invoke(...args),
}))
vi.mock('@tauri-apps/api/window', () => ({
  getCurrentWindow: () => ({
    minimize: mocks.minimize,
    toggleMaximize: mocks.toggleMaximize,
    close: mocks.close,
    isMaximized: mocks.isMaximized,
    isFocused: mocks.isFocused,
    startResizeDragging: mocks.startResizeDragging,
    onResized: mocks.onResized,
    onFocusChanged: mocks.onFocusChanged,
  }),
}))

let classSet: Set<string>
let resizedCb: (() => void) | undefined
let focusCb: ((e: { payload: boolean }) => void) | undefined
let unlistenResized: ReturnType<typeof vi.fn>
let unlistenFocus: ReturnType<typeof vi.fn>

function hasClass(el: TestNode, cls: string): boolean {
  const raw = String(el.props.class ?? '')
  return raw.split(/\s+/).includes(cls)
}

function findByClass(root: TestNode, cls: string): TestNode | undefined {
  return all(root).find((n) => hasClass(n, cls))
}

beforeEach(() => {
  vi.resetModules()
  mocks.isTauri = true
  mocks.isMac = false
  mocks.invoke.mockReset().mockResolvedValue(undefined)
  mocks.minimize.mockReset().mockResolvedValue(undefined)
  mocks.toggleMaximize.mockReset().mockResolvedValue(undefined)
  mocks.close.mockReset().mockResolvedValue(undefined)
  mocks.isMaximized.mockReset().mockResolvedValue(false)
  mocks.isFocused.mockReset().mockResolvedValue(true)
  mocks.startResizeDragging.mockReset().mockResolvedValue(undefined)
  unlistenResized = vi.fn()
  unlistenFocus = vi.fn()
  resizedCb = undefined
  focusCb = undefined
  mocks.onResized.mockReset().mockImplementation(async (cb: () => void) => {
    resizedCb = cb
    return unlistenResized
  })
  mocks.onFocusChanged.mockReset().mockImplementation(async (cb: (e: { payload: boolean }) => void) => {
    focusCb = cb
    return unlistenFocus
  })

  classSet = new Set<string>()
  vi.stubGlobal('document', {
    documentElement: {
      classList: {
        add: (...names: string[]) => names.forEach((n) => classSet.add(n)),
        remove: (...names: string[]) => names.forEach((n) => classSet.delete(n)),
        toggle: (name: string, force?: boolean) => {
          const on = force === undefined ? !classSet.has(name) : force
          if (on) classSet.add(name)
          else classSet.delete(name)
          return on
        },
        contains: (name: string) => classSet.has(name),
      },
    },
  })
  vi.stubGlobal('window', {
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    setTimeout: (fn: () => void) => { fn(); return 1 },
    clearTimeout: vi.fn(),
  })
})

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('WindowTitlebar.vue', () => {
  it('Windows 模式渲染悬浮拖拽区与控制按钮（不占用左栏顶部空白），且正确触发最小化/最大化/关闭、顶部拉伸、右键系统菜单与焦点态', async () => {
    const { default: WindowTitlebar } = await import('./WindowTitlebar.vue')
    const root = node('root')
    const app = renderer.createApp(WindowTitlebar as never)
    app.mount(root)
    try {
      await vi.waitFor(() => expect(mocks.onResized).toHaveBeenCalledOnce())
      await nextTick()

      expect(classSet.has('ferry-custom-titlebar')).toBe(true)
      expect(classSet.has('ferry-titlebar-mac')).toBe(false)

      const header = findByClass(root, 'win-titlebar')!
      const drag = findByClass(root, 'tb-drag')!
      expect(drag.props['data-tauri-drag-region']).toBe('deep')
      expect(findByClass(root, 'resize-n')).toBeTruthy()
      expect(findByClass(root, 'resize-nw')).toBeTruthy()
      expect(findByClass(root, 'resize-ne')).toBeTruthy()

      // 顶部边缘拉伸
      const north = findByClass(root, 'resize-n')!
      ;(north.props.onPointerdown as (e: { button: number; preventDefault: () => void }) => void)({
        button: 0,
        preventDefault: vi.fn(),
      })
      expect(mocks.startResizeDragging).toHaveBeenCalledWith('North')

      // 最小化、最大化切换、关闭
      const minBtn = findByClass(root, 'tb-min')!
      ;(minBtn.props.onClick as () => void)()
      expect(mocks.minimize).toHaveBeenCalledOnce()

      mocks.isMaximized.mockResolvedValueOnce(true)
      const maxBtn = findByClass(root, 'tb-max')!
      await (maxBtn.props.onClick as () => Promise<void>)()
      await nextTick()
      expect(mocks.toggleMaximize).toHaveBeenCalledOnce()
      expect(hasClass(header, 'maximized')).toBe(true)
      expect(findByClass(root, 'tb-max')?.props['aria-label']).toBe('还原窗口')
      // 最大化后移除顶部 3px 拉伸热区，保证右上角关闭按钮遵循 Fitts 定律
      expect(findByClass(root, 'resize-n')).toBeUndefined()

      // 窗口尺寸变化事件自动同步还原状态
      mocks.isMaximized.mockResolvedValueOnce(false)
      resizedCb?.()
      await vi.waitFor(() => expect(hasClass(header, 'maximized')).toBe(false))

      // 失焦/聚焦状态切换
      focusCb?.({ payload: false })
      await nextTick()
      expect(hasClass(header, 'unfocused')).toBe(true)
      focusCb?.({ payload: true })
      await nextTick()
      expect(hasClass(header, 'unfocused')).toBe(false)

      // 右键拖拽区弹出 Windows 原生系统菜单
      ;(drag.props.onContextmenu as (e: { preventDefault: () => void }) => void)({ preventDefault: vi.fn() })
      expect(mocks.invoke).toHaveBeenCalledWith('show_window_menu')

      const closeBtn = findByClass(root, 'tb-close')!
      ;(closeBtn.props.onClick as () => void)()
      expect(mocks.close).toHaveBeenCalledOnce()
    } finally {
      app.unmount()
    }
    expect(unlistenResized).toHaveBeenCalledOnce()
    expect(unlistenFocus).toHaveBeenCalledOnce()
    expect(classSet.has('ferry-custom-titlebar')).toBe(false)
  })

  it('macOS 模式采用统一顶栏表面避开红绿灯，不渲染 Windows 按钮与右键系统菜单', async () => {
    mocks.isMac = true
    const { default: WindowTitlebar } = await import('./WindowTitlebar.vue')
    const root = node('root')
    const app = renderer.createApp(WindowTitlebar as never)
    app.mount(root)
    try {
      await vi.waitFor(() => expect(mocks.onFocusChanged).toHaveBeenCalledOnce())
      await nextTick()

      expect(classSet.has('ferry-custom-titlebar')).toBe(true)
      expect(classSet.has('ferry-titlebar-mac')).toBe(true)
      expect(findByClass(root, 'tb-mac-bar')).toBeTruthy()
      expect(findByClass(root, 'tb-controls')).toBeUndefined()
      expect(findByClass(root, 'resize-n')).toBeUndefined()
      expect(findByClass(root, 'tb-drag')).toBeUndefined()
    } finally {
      app.unmount()
    }
  })

  it('全局液态玻璃按钮规则排除 .tb-btn，且最大化与非最大化保持一致的圆角悬停样式', async () => {
    const fsName = 'node:fs'
    const fs = (await import(/* @vite-ignore */ fsName)) as { readFileSync(p: URL, enc: string): string }
    const cssRel = '../glass/buttons.css'
    const tsRel = '../glass/buttons.ts'
    const vueRel = './WindowTitlebar.vue'
    const buttonsCss = fs.readFileSync(new URL(cssRel, import.meta.url), 'utf8')
    const buttonsTs = fs.readFileSync(new URL(tsRel, import.meta.url), 'utf8')
    const titlebarVue = fs.readFileSync(new URL(vueRel, import.meta.url), 'utf8')
    expect(buttonsCss).toMatch(/button:not\([^)]*\.tb-btn[^)]*\)/)
    expect(buttonsTs).toMatch(/button:not\([^)]*\.tb-btn[^)]*\)/)
    expect(titlebarVue).not.toMatch(/\.maximized\s+\.tb-btn\s*\{[^}]*border-radius:\s*0/)
  })
})
