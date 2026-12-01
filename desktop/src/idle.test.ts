import { afterEach, describe, expect, it, vi } from 'vitest'
import { cancelIdle, scheduleIdle } from './idle'

describe('idle 兼容封装', () => {
  const origReq = globalThis.requestIdleCallback
  const origCancel = globalThis.cancelIdleCallback

  afterEach(() => {
    globalThis.requestIdleCallback = origReq
    globalThis.cancelIdleCallback = origCancel
    vi.useRealTimers()
  })

  it('存在 requestIdleCallback 时优先使用并可取消', () => {
    const cancelSpy = vi.fn()
    const reqSpy = vi.fn(() => 77)
    globalThis.requestIdleCallback = reqSpy as unknown as typeof requestIdleCallback
    globalThis.cancelIdleCallback = cancelSpy as unknown as typeof cancelIdleCallback

    const handle = scheduleIdle(() => {}, 250)
    expect(handle).toEqual({ kind: 'idle', id: 77 })
    expect(reqSpy).toHaveBeenCalledWith(expect.any(Function), { timeout: 250 })

    cancelIdle(handle)
    expect(cancelSpy).toHaveBeenCalledWith(77)
  })

  it('旧版 WKWebView 缺少 requestIdleCallback 时回退到 setTimeout', () => {
    vi.useFakeTimers()
    ;(globalThis as { requestIdleCallback?: unknown }).requestIdleCallback = undefined
    ;(globalThis as { cancelIdleCallback?: unknown }).cancelIdleCallback = undefined

    const cb = vi.fn()
    const handle = scheduleIdle(cb, 300)
    expect(handle.kind).toBe('timeout')
    vi.runAllTimers()
    expect(cb).toHaveBeenCalledOnce()

    const cb2 = vi.fn()
    const h2 = scheduleIdle(cb2, 300)
    cancelIdle(h2)
    vi.runAllTimers()
    expect(cb2).not.toHaveBeenCalled()
  })
})
