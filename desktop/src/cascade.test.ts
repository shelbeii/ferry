import { describe, expect, it, vi } from 'vitest'
import { ref } from 'vue'
import { CASCADE_DURATION_MS, CASCADE_MAX_DELAY_MS, computeCascadeDelays, useCascade } from './cascade'

describe('computeCascadeDelays（方案 A · 轻盈对角波）', () => {
  it('空列表返回空数组', () => {
    expect(computeCascadeDelays([])).toEqual([])
  })

  it('5 列 × 2 行网格按左上到右下对角波递增，同行从左到右、次行从上到下', () => {
    // 模拟 5 列卡片网格，带 1-2px 亚像素纵坐标抖动
    const rects = [
      { top: 100, left: 0 },
      { top: 100.5, left: 260 },
      { top: 99.5, left: 520 },
      { top: 100, left: 780 },
      { top: 101, left: 1040 },
      { top: 260, left: 0 },
      { top: 260, left: 260 },
    ]
    const delays = computeCascadeDelays(rects)
    // 第一行严格递增
    expect(delays[0]).toBe(0)
    expect(delays[1]).toBeGreaterThan(delays[0])
    expect(delays[2]).toBeGreaterThan(delays[1])
    expect(delays[3]).toBeGreaterThan(delays[2])
    expect(delays[4]).toBeGreaterThan(delays[3])
    // 第二行首列（R2·C1）大于第一行首列（R1·C1），且早于第一行末列（对角波特征）
    expect(delays[5]).toBeGreaterThan(delays[0])
    expect(delays[5]).toBeLessThan(delays[4])
    // 第二行第二列大于第二行首列与第一行第二列
    expect(delays[6]).toBeGreaterThan(delays[5])
    expect(delays[6]).toBeGreaterThan(delays[1])
  })

  it('单列表格严格从上到下递增并封顶于 240ms', () => {
    const rects = Array.from({ length: 15 }, (_, i) => ({ top: i * 44, left: 10 }))
    const delays = computeCascadeDelays(rects)
    expect(delays[0]).toBe(0)
    for (let i = 1; i < delays.length; i++) {
      expect(delays[i]).toBeGreaterThanOrEqual(delays[i - 1])
      expect(delays[i]).toBeLessThanOrEqual(CASCADE_MAX_DELAY_MS)
    }
    expect(delays[delays.length - 1]).toBe(CASCADE_MAX_DELAY_MS)
  })

  it('输入乱序时仍按视觉坐标排序计算延迟并写回原索引', () => {
    const rects = [
      { top: 200, left: 300 }, // R2·C2
      { top: 100, left: 300 }, // R1·C2
      { top: 200, left: 0 },   // R2·C1
      { top: 100, left: 0 },   // R1·C1
    ]
    const delays = computeCascadeDelays(rects)
    expect(delays[3]).toBe(0)
    expect(delays[1]).toBeGreaterThan(delays[3])
    expect(delays[2]).toBeGreaterThan(delays[3])
    expect(delays[0]).toBeGreaterThan(delays[1])
    expect(delays[0]).toBeGreaterThan(delays[2])
  })
})

describe('useCascade 逐项 animationend 清理与兜底回收', () => {
  function makeMockEl(rect: { top: number; left: number; width: number; height: number }) {
    const classes = new Set<string>()
    const vars = new Map<string, string>()
    const listeners = new Map<string, Set<(ev: Event) => void>>()
    const el = {
      classList: {
        add: (c: string) => classes.add(c),
        remove: (c: string) => classes.delete(c),
        contains: (c: string) => classes.has(c),
      },
      style: {
        setProperty: (k: string, v: string) => vars.set(k, v),
        removeProperty: (k: string) => { vars.delete(k) },
        getPropertyValue: (k: string) => vars.get(k) ?? '',
      },
      addEventListener: (type: string, fn: (ev: Event) => void) => {
        let set = listeners.get(type)
        if (!set) { set = new Set(); listeners.set(type, set) }
        set.add(fn)
      },
      removeEventListener: (type: string, fn: (ev: Event) => void) => {
        listeners.get(type)?.delete(fn)
      },
      dispatch(type: string, ev: { target?: unknown; animationName?: string }) {
        for (const fn of [...(listeners.get(type) ?? [])]) fn(ev as unknown as Event)
      },
      listenerCount: (type: string) => listeners.get(type)?.size ?? 0,
      getBoundingClientRect: () => ({
        ...rect,
        right: rect.left + rect.width,
        bottom: rect.top + rect.height,
      }),
    }
    return el
  }

  it('每项淡入结束时立即独自清理，忽略子节点冒泡与无关动画，未派发事件时由兜底定时器回收', () => {
    vi.useFakeTimers()
    try {
      const a = makeMockEl({ top: 100, left: 0, width: 200, height: 100 })
      const b = makeMockEl({ top: 100, left: 260, width: 200, height: 100 })
      const container = {
        parentElement: null,
        offsetWidth: 600,
        querySelectorAll: () => [a, b],
        getBoundingClientRect: () => ({ top: 0, left: 0, width: 600, height: 800, right: 600, bottom: 800 }),
      } as unknown as HTMLElement

      const rootRef = ref<HTMLElement | undefined>(container)
      const { play, stop } = useCascade(rootRef, '.card')
      play()

      expect(a.classList.contains('ferry-cascade-in')).toBe(true)
      expect(b.classList.contains('ferry-cascade-in')).toBe(true)
      expect(a.listenerCount('animationend')).toBe(1)

      // 子元素冒泡或其他动画名不得误清
      a.dispatch('animationend', { target: {}, animationName: 'ferry-cascade-in' })
      a.dispatch('animationend', { target: a, animationName: 'other-anim' })
      expect(a.classList.contains('ferry-cascade-in')).toBe(true)
      expect(a.listenerCount('animationend')).toBe(1)

      // a 自身动画结束时立刻单独清理，不影响尚未结束的 b
      a.dispatch('animationend', { target: a, animationName: 'ferry-cascade-in' })
      expect(a.classList.contains('ferry-cascade-in')).toBe(false)
      expect(a.style.getPropertyValue('--ferry-cascade-delay')).toBe('')
      expect(a.listenerCount('animationend')).toBe(0)
      expect(b.classList.contains('ferry-cascade-in')).toBe(true)

      // b 若未触发 animationend（例如切页隐藏），兜底定时器会回收
      vi.advanceTimersByTime(CASCADE_DURATION_MS + 200)
      expect(b.classList.contains('ferry-cascade-in')).toBe(false)
      expect(b.listenerCount('animationend')).toBe(0)

      stop()
    } finally {
      vi.useRealTimers()
    }
  })
})
