import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import 'element-plus'
import type { AppSettings } from './ferry'

const { rpc, invoke, setTheme, setBackgroundColor, nativeTheme, syncIcon, syncFavicon, waitIcon, glassThemeChanged } = vi.hoisted(() => ({
  rpc: vi.fn(),
  invoke: vi.fn(),
  setTheme: vi.fn(),
  setBackgroundColor: vi.fn(),
  nativeTheme: vi.fn(),
  syncIcon: vi.fn(),
  syncFavicon: vi.fn(),
  waitIcon: vi.fn(),
  glassThemeChanged: vi.fn(),
}))
vi.mock('./ferry', async original => ({ ...await original<typeof import('./ferry')>(), call: rpc }))
vi.mock('./platform', () => ({ isTauri: true, storeGet: vi.fn() }))
vi.mock('@tauri-apps/api/core', () => ({ invoke }))
vi.mock('@tauri-apps/api/window', () => ({ getCurrentWindow: () => ({ setTheme, setBackgroundColor, theme: nativeTheme }) }))
vi.mock('@tauri-apps/api/webview', () => ({ getCurrentWebview: () => ({ setBackgroundColor }) }))
vi.mock('./appIcon', () => ({ syncAppIcon: syncIcon, syncFavicon, waitForAppIcon: waitIcon }))
vi.mock('./glass/runtime', () => ({
  glass: { enabled: true, transparency: 90 }, GLASS_TRANSPARENCY_DEFAULT: 90, themeChanged: glassThemeChanged,
}))

let media: { matches: boolean; onchange: (() => void) | null }
let dark: boolean
let dataset: Record<string, string>
let cache: Map<string, string>
beforeEach(() => {
  vi.resetModules()
  rpc.mockReset()
  invoke.mockReset().mockResolvedValue(undefined)
  setTheme.mockReset().mockResolvedValue(undefined)
  setBackgroundColor.mockReset().mockResolvedValue(undefined)
  nativeTheme.mockReset().mockResolvedValue('light')
  syncIcon.mockReset().mockResolvedValue(undefined)
  syncFavicon.mockReset()
  waitIcon.mockReset().mockResolvedValue(undefined)
  glassThemeChanged.mockReset()
  dark = false
  dataset = {}
  cache = new Map()
  media = { matches: false, onchange: null }
  vi.stubGlobal('window', { matchMedia: () => media })
  vi.stubGlobal('document', {
    documentElement: {
      dataset,
      classList: {
        contains: () => dark,
        toggle: (_name: string, value: boolean) => { dark = value },
      },
    },
  })
  vi.stubGlobal('localStorage', {
    getItem: (key: string) => cache.get(key), setItem: (key: string, value: string) => cache.set(key, value),
  })
})
afterEach(() => vi.unstubAllGlobals())

describe('主题初始化与系统跟随', () => {
  it('启动和项目初始化共用设置读取，预览不覆盖已保存的启动主题', async () => {
    const settings = { ui: { theme: 'light' } } as AppSettings
    rpc.mockResolvedValue({ settings })
    const { loadSettings, applyTheme, waitForTheme } = await import('./state')
    const startup = loadSettings()
    const projects = loadSettings()
    expect(startup).toBe(projects)
    await startup
    await waitForTheme()
    expect(rpc).toHaveBeenCalledOnce()
    applyTheme('dark')
    await waitForTheme()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('dark')
    expect(cache.get('ferry.theme')).toBe('light')
    applyTheme('light') // 取消预览。
    await waitForTheme()
    expect(dark).toBe(false)
    expect(dataset.theme).toBe('light')
    expect(syncIcon).toHaveBeenLastCalledWith('light')
  })

  it('记着上次的主题时，不等后台读完设置就可以显示窗口', async () => {
    cache.set('ferry.theme', 'warm-dusk')
    let finish!: (value: unknown) => void
    rpc.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const { startTheme, waitForTheme, resolvedTheme } = await import('./state')
    await startTheme()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('warm-dusk')
    expect(resolvedTheme.value).toBe('warm-dusk')
    expect(setTheme).toHaveBeenLastCalledWith('dark')
    expect(syncIcon).toHaveBeenLastCalledWith('warm-dusk')
    // 设置晚到、主题没变：界面不变
    finish({ settings: { ui: { theme: 'warm-dusk' } } })
    await vi.waitFor(() => expect(syncIcon).toHaveBeenCalledTimes(2))
    await waitForTheme()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('warm-dusk')
    expect(syncIcon).toHaveBeenLastCalledWith('warm-dusk')
  })

  it('冷启动同步恢复上次保存的液态玻璃开关与透明度缓存，并在读完设置后持久化', async () => {
    cache.set('ferry.theme', 'light')
    cache.set('ferry.glass', '0')
    cache.set('ferry.glassTransparency', '42')
    let finish!: (value: unknown) => void
    rpc.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const { glass } = await import('./glass/runtime')
    const { startTheme, waitForTheme } = await import('./state')
    await startTheme()
    expect(glass.enabled).toBe(false)
    expect(glass.transparency).toBe(42)
    finish({ settings: { ui: { theme: 'light', glass: true, glassTransparency: 75 } } })
    await vi.waitFor(() => expect(cache.get('ferry.glass')).toBe('1'))
    await waitForTheme()
    expect(glass.enabled).toBe(true)
    expect(glass.transparency).toBe(75)
    expect(cache.get('ferry.glassTransparency')).toBe('75')
  })

  it('没记过主题时等正式设置，读不到就跟随系统', async () => {
    let finish!: (value: unknown) => void
    let fail!: (error: Error) => void
    rpc.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const { startTheme } = await import('./state')
    let ready = false
    const waiting = startTheme().then(() => { ready = true })
    await Promise.resolve()
    expect(ready).toBe(false)
    expect(setTheme).not.toHaveBeenCalled()
    finish({ settings: { ui: { theme: 'dark' } } })
    await waiting
    expect(dark).toBe(true)
    expect(cache.get('ferry.theme')).toBe('dark')

    vi.resetModules()
    cache.clear()
    setTheme.mockClear()
    vi.spyOn(console, 'warn').mockImplementation(() => {})
    rpc.mockImplementationOnce(() => new Promise((_, reject) => { fail = reject }))
    const again = await import('./state')
    const failed = again.startTheme()
    fail(new Error('ferry 没启动起来'))
    await failed
    expect(setTheme).toHaveBeenLastCalledWith(null)
  })

  it('切回跟随系统时只按原生解析结果同步一次图标，并防抖响应后续系统主题变化', async () => {
    nativeTheme.mockResolvedValue('dark')
    const { applyTheme, waitForTheme } = await import('./state')
    applyTheme('system')
    await waitForTheme()
    expect(setTheme).toHaveBeenCalledWith(null)
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('dark')
    // media.matches 初始为 false，但原生解析结果为 dark：不能先按 false 误触发一次外壳图标同步。
    expect(syncIcon).toHaveBeenCalledExactlyOnceWith('dark')
    media.matches = false
    media.onchange!()
    await waitForTheme()
    expect(dark).toBe(false)
    expect(dataset.theme).toBe('light')
    expect(syncIcon).toHaveBeenLastCalledWith('light', { debounceMs: 500 })
    expect(invoke).toHaveBeenLastCalledWith('sync_window_chrome', {
      captionColor: '#f2f5fa',
      borderColor: '#cfd8e6',
    })
    applyTheme('dark')
    await waitForTheme()
    expect(media.onchange).toBeNull()
    expect(dark).toBe(true)
  })

  it('设置页预览只切换界面、favicon 与标题栏，不触发桌面和任务栏图标同步', async () => {
    const { applyTheme, waitForTheme } = await import('./state')
    applyTheme('obsidian', { preview: true })
    await waitForTheme()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('obsidian')
    expect(setTheme).toHaveBeenLastCalledWith('dark')
    expect(invoke).toHaveBeenLastCalledWith('sync_window_chrome', {
      captionColor: '#050507',
      borderColor: '#222631',
    })
    expect(syncFavicon).toHaveBeenLastCalledWith('obsidian')
    expect(syncIcon).not.toHaveBeenCalled()

    nativeTheme.mockResolvedValue('light')
    applyTheme('system', { preview: true })
    await waitForTheme()
    expect(dark).toBe(false)
    expect(dataset.theme).toBe('light')
    expect(setTheme).toHaveBeenLastCalledWith(null)
    media.matches = true
    media.onchange!()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('dark')
    expect(syncFavicon).toHaveBeenLastCalledWith('dark')
    expect(syncIcon).not.toHaveBeenCalled()
  })

  it('四套新主题按各自明暗基座同步标题栏、图标，并在同基座切换时通知玻璃重测明暗', async () => {
    const { applyTheme, waitForTheme, resolvedTheme } = await import('./state')
    applyTheme('warm-paper')
    await waitForTheme()
    expect(dark).toBe(false)
    expect(dataset.theme).toBe('warm-paper')
    expect(resolvedTheme.value).toBe('warm-paper')
    expect(setTheme).toHaveBeenLastCalledWith('light')
    expect(syncIcon).toHaveBeenLastCalledWith('warm-paper')

    glassThemeChanged.mockClear()
    setTheme.mockClear()
    applyTheme('warm-dusk')
    await waitForTheme()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('warm-dusk')
    expect(setTheme).toHaveBeenCalledExactlyOnceWith('dark')
    expect(syncIcon).toHaveBeenLastCalledWith('warm-dusk')
    expect(glassThemeChanged).toHaveBeenCalledTimes(1)

    // 同为深色基座切换：warm-dusk -> dimmed-sage -> obsidian 不重复调用原生 setTheme，但仍通知液态玻璃刷新明暗
    applyTheme('dimmed-sage')
    await waitForTheme()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('dimmed-sage')
    expect(setTheme).toHaveBeenCalledTimes(1)
    expect(invoke).toHaveBeenLastCalledWith('sync_window_chrome', {
      captionColor: '#1b2326',
      borderColor: '#36464c',
    })
    expect(syncIcon).toHaveBeenLastCalledWith('dimmed-sage')
    expect(glassThemeChanged).toHaveBeenCalledTimes(2)

    applyTheme('obsidian')
    await waitForTheme()
    expect(dark).toBe(true)
    expect(dataset.theme).toBe('obsidian')
    expect(setTheme).toHaveBeenCalledTimes(1)
    expect(invoke).toHaveBeenLastCalledWith('sync_window_chrome', {
      captionColor: '#050507',
      borderColor: '#222631',
    })
    expect(syncIcon).toHaveBeenLastCalledWith('obsidian')
    expect(glassThemeChanged).toHaveBeenCalledTimes(3)
  })

  it('过期的原生系统主题查询不会覆盖后选的固定主题', async () => {
    let finish!: (theme: string) => void
    nativeTheme.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const { applyTheme, waitForTheme } = await import('./state')
    applyTheme('system')
    await vi.waitFor(() => expect(nativeTheme).toHaveBeenCalledOnce())
    applyTheme('warm-paper')
    finish('dark')
    await waitForTheme()
    expect(dark).toBe(false)
    expect(dataset.theme).toBe('warm-paper')
    expect(setTheme).toHaveBeenLastCalledWith('light')
    expect(syncIcon).toHaveBeenLastCalledWith('warm-paper')
  })

  it('窗口显示的等待条件包含原生主题和图标完成', async () => {
    let finishNative!: () => void
    let finishIcon!: () => void
    setTheme.mockImplementationOnce(() => new Promise<void>(resolve => { finishNative = resolve }))
    waitIcon.mockImplementationOnce(() => new Promise<void>(resolve => { finishIcon = resolve }))
    const { applyTheme, waitForTheme } = await import('./state')
    applyTheme('dark')
    let ready = false
    const waiting = waitForTheme().then(() => { ready = true })
    await vi.waitFor(() => expect(setTheme).toHaveBeenCalledOnce())
    expect(ready).toBe(false)
    finishNative()
    await vi.waitFor(() => expect(waitIcon).toHaveBeenCalledOnce())
    expect(ready).toBe(false)
    finishIcon()
    await waiting
    expect(ready).toBe(true)
  })
})
