import { afterEach, describe, expect, it, vi } from 'vitest'
import { dialogTransition, layoutRect, setParticles } from './dialogParticles'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  setParticles(true)
})

function deferredAnim() {
  let resolve!: () => void
  const finished = new Promise<void>((r) => { resolve = r })
  return { finished, finish: resolve, cancel: vi.fn(), playbackRate: 1 }
}

class FakeClassList {
  set = new Set<string>()
  add(...names: string[]) { for (const n of names) this.set.add(n) }
  remove(...names: string[]) { for (const n of names) this.set.delete(n) }
  contains(n: string) { return this.set.has(n) }
  toggle(n: string, force?: boolean) {
    const on = force ?? !this.set.has(n)
    if (on) this.set.add(n)
    else this.set.delete(n)
    return on
  }
}

function makeOverlay(opts: { bg?: string; withDialog?: boolean; dialogOpacity?: string } = {}) {
  const maskAnim = deferredAnim()
  const dlgAnim = deferredAnim()
  const dlg = opts.withDialog === false
    ? null
    : {
        offsetWidth: 400,
        offsetHeight: 300,
        getBoundingClientRect: () => ({ left: 100, top: 80, width: 400, height: 300 }),
        animate: vi.fn().mockReturnValue(dlgAnim),
      }
  const styleProps = new Map<string, string>()
  const overlay = {
    classList: new FakeClassList(),
    style: {
      setProperty: (k: string, v: string) => styleProps.set(k, v),
      removeProperty: (k: string) => styleProps.delete(k),
      getPropertyValue: (k: string) => styleProps.get(k) ?? '',
    },
    querySelector: (sel: string) => (sel === '.el-dialog' ? dlg : null),
    animate: vi.fn().mockReturnValue(maskAnim),
  }
  vi.stubGlobal('getComputedStyle', (el: unknown, pseudo?: string) => {
    if (el === overlay && pseudo === '::before') return { opacity: '0.5' }
    if (el === overlay) return { backgroundColor: opts.bg ?? 'rgba(23, 35, 58, 0.24)' }
    return { borderTopLeftRadius: '22px', opacity: opts.dialogOpacity ?? '1' }
  })
  return { overlay, dlg, maskAnim, dlgAnim }
}

const callEnter = dialogTransition.onEnter as (el: Element, done: () => void) => void
const callLeave = dialogTransition.onLeave as (el: Element, done: () => void) => void

describe('dialogParticles 退场遮罩、减动效与中断保护', () => {
  it('onLeave 会等待遮罩平滑淡出完成再调用 done，并立刻加 ferry-fx-leaving 释放点击', async () => {
    vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: () => {} }))
    setParticles(false)
    const { overlay, maskAnim, dlgAnim } = makeOverlay()
    const done = vi.fn()

    callLeave(overlay as unknown as Element, done)
    expect(overlay.classList.contains('ferry-fx-leaving')).toBe(true)

    dlgAnim.finish()
    await Promise.resolve()
    await Promise.resolve()
    // 弹窗先淡完时，遮罩尚未淡完，不得提前截断
    expect(done).not.toHaveBeenCalled()

    maskAnim.finish()
    await vi.waitFor(() => expect(done).toHaveBeenCalledOnce())
    expect(overlay.classList.contains('ferry-fx-leaving')).toBe(false)
    expect(overlay.style.getPropertyValue('--ferry-fx-mask')).toBe('')
  })

  it('无遮罩且无 .el-dialog 时 onLeave 不抛 TypeError 并正常完成 done', () => {
    vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: () => {} }))
    setParticles(false)
    const { overlay } = makeOverlay({ bg: 'rgba(0, 0, 0, 0)', withDialog: false })
    const done = vi.fn()

    expect(() => callLeave(overlay as unknown as Element, done)).not.toThrow()
    expect(done).toHaveBeenCalledOnce()
  })

  it('开启系统 prefers-reduced-motion 时 onEnter/onLeave 跳过 WAAPI 直接完成', () => {
    vi.stubGlobal('matchMedia', () => ({ matches: true, addEventListener: () => {} }))
    setParticles(true)
    const { overlay, dlg } = makeOverlay()
    const enterDone = vi.fn()
    const leaveDone = vi.fn()

    callEnter(overlay as unknown as Element, enterDone)
    callLeave(overlay as unknown as Element, leaveDone)

    expect(enterDone).toHaveBeenCalledOnce()
    expect(leaveDone).toHaveBeenCalledOnce()
    expect(overlay.animate).not.toHaveBeenCalled()
    expect(dlg?.animate).not.toHaveBeenCalled()
  })

  it('进场初始全透明被打断关闭时，不会从 opacity: 1 闪白淡出', () => {
    vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: () => {} }))
    setParticles(false)
    const { overlay, dlg } = makeOverlay({ dialogOpacity: '0' })
    const done = vi.fn()

    callLeave(overlay as unknown as Element, done)
    expect(dlg?.animate).not.toHaveBeenCalled()
  })
})

describe('layoutRect 与下拉浮层跨 DPI 无缩放防跳变约束', () => {
  it('无 transform 时直接保留精确亚像素包围盒，不经 offsetWidth 四舍五入', () => {
    vi.stubGlobal('DOMRect', class {
      constructor(public x = 0, public y = 0, public width = 0, public height = 0) {}
      get left() { return this.x }
      get top() { return this.y }
    })
    vi.stubGlobal('getComputedStyle', () => ({ transform: 'none', transformOrigin: '65px 76.5px' }))
    const el = {
      offsetWidth: 130,
      offsetHeight: 153,
      getBoundingClientRect: () => ({ left: 143.6875, top: 516.796875, width: 129.921875, height: 153 }),
    } as unknown as HTMLElement

    const r = layoutRect(el)
    expect(r.left).toBeCloseTo(143.6875, 4)
    expect(r.top).toBeCloseTo(516.796875, 4)
    expect(r.width).toBeCloseTo(129.921875, 4)
    expect(r.height).toBeCloseTo(153, 4)
  })

  it('存在缩放时按真实 transform-origin（right top / 百分比 / center）反推布局坐标', () => {
    vi.stubGlobal('DOMRect', class {
      constructor(public x = 0, public y = 0, public width = 0, public height = 0) {}
      get left() { return this.x }
      get top() { return this.y }
    })
    const el = {
      offsetWidth: 130,
      offsetHeight: 150,
      // 0.92 缩放绕右上角：真实布局 (144, 500, 130, 150) -> 缩放后 right=274 不变, left=274-119.6=154.4, top=500
      getBoundingClientRect: () => ({ left: 154.4, top: 500, width: 119.6, height: 138 }),
    } as unknown as HTMLElement

    vi.stubGlobal('getComputedStyle', () => ({ transform: 'matrix(0.92, 0, 0, 0.92, 0, 0)', transformOrigin: '130px 0px' }))
    const rightTop = layoutRect(el)
    expect(rightTop.left).toBeCloseTo(144, 4)
    expect(rightTop.top).toBeCloseTo(500, 4)

    vi.stubGlobal('getComputedStyle', () => ({ transform: 'matrix(0.92, 0, 0, 0.92, 0, 0)', transformOrigin: '100% 0%' }))
    const pctOrigin = layoutRect(el)
    expect(pctOrigin.left).toBeCloseTo(144, 4)
    expect(pctOrigin.top).toBeCloseTo(500, 4)

    const centered = {
      offsetWidth: 200,
      offsetHeight: 100,
      getBoundingClientRect: () => ({ left: 108, top: 54, width: 184, height: 92 }),
    } as unknown as HTMLElement
    vi.stubGlobal('getComputedStyle', () => ({ transform: 'matrix(0.92, 0, 0, 0.92, 0, 0)', transformOrigin: '100px 50px' }))
    const centerRect = layoutRect(centered)
    expect(centerRect.left).toBeCloseTo(100, 4)
    expect(centerRect.top).toBeCloseTo(50, 4)
  })

  it('style.css 中下拉/右键浮层过渡禁用 transform 缩放且保持图标 flex-shrink: 0', async () => {
    const fsName = 'node:fs'
    const fs = (await import(/* @vite-ignore */ fsName)) as { readFileSync(p: URL, enc: string): string }
    const css = fs.readFileSync(new URL('../style.css', import.meta.url), 'utf8')
      .replace(/\/\*[\s\S]*?\*\//g, '')
    const zoomBlocks = css.match(/[^{}]*el-zoom-in-top[^{}]*\{[^}]*\}/g) ?? []
    expect(zoomBlocks.length).toBeGreaterThanOrEqual(5)
    for (const block of zoomBlocks) {
      expect(block).not.toMatch(/scale[XY]?\(/i)
      expect(block).not.toMatch(/translate[XY]?\(/i)
      expect(block).not.toMatch(/transition:[^;]*\btransform\b/i)
    }
    expect(css).toMatch(/\.el-dropdown-menu__item\s*>\s*\.el-icon\s*\{\s*flex-shrink:\s*0;\s*\}/)
  })
})
