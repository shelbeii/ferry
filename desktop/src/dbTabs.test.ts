import { describe, expect, it } from 'vitest'
import { edgeScrollSpeed, moveTab, resolveTabDropIndex, type TabSpan } from './dbTabs'

function layout(widths: readonly number[]): TabSpan[] {
  let left = 0
  return widths.map((width) => {
    const span = { left, width }
    left += width
    return span
  })
}

describe('moveTab', () => {
  it('reorders items both left and right without mutating the source array', () => {
    const orig = ['objects', 'query-1', 'gen_table', 'users']
    expect(moveTab(orig, 2, 0)).toEqual(['gen_table', 'objects', 'query-1', 'users'])
    expect(moveTab(orig, 0, 3)).toEqual(['query-1', 'gen_table', 'users', 'objects'])
    expect(moveTab(orig, 1, 2)).toEqual(['objects', 'gen_table', 'query-1', 'users'])
    expect(orig).toEqual(['objects', 'query-1', 'gen_table', 'users'])
  })

  it('keeps order unchanged when indices are equal or out of bounds', () => {
    const orig = ['a', 'b', 'c']
    expect(moveTab(orig, 1, 1)).toEqual(['a', 'b', 'c'])
    expect(moveTab(orig, -1, 1)).toEqual(['a', 'b', 'c'])
    expect(moveTab(orig, 0, 5)).toEqual(['a', 'b', 'c'])
  })
})

describe('resolveTabDropIndex', () => {
  it('swaps across neighboring tabs when crossing midpoint', () => {
    const spans = layout([120, 120, 120])
    expect(resolveTabDropIndex(spans, 0, 59, 120)).toBe(0)
    expect(resolveTabDropIndex(spans, 0, 61, 120)).toBe(1)
    expect(resolveTabDropIndex(spans, 0, 181, 120)).toBe(2)

    expect(resolveTabDropIndex(spans, 2, 181, 120)).toBe(2)
    expect(resolveTabDropIndex(spans, 2, 179, 120)).toBe(1)
    expect(resolveTabDropIndex(spans, 2, 59, 120)).toBe(0)
  })

  it('never oscillates when dragging a wide tab past narrow tabs or vice versa', () => {
    // 宽标签(220)向右跨过窄标签(80)和中等标签(110)
    const widths = [220, 80, 110]
    const before = layout(widths)
    // 拖到 draggedLeft = 41 -> draggedRight = 261 > B 中点(260) -> 换到 index 1
    const target1 = resolveTabDropIndex(before, 0, 41, 220)
    expect(target1).toBe(1)
    const after1 = layout(moveTab(widths, 0, target1))
    // 同一指针位置(draggedLeft = 41)不能触发回退抖动
    expect(resolveTabDropIndex(after1, target1, 41, 220)).toBe(1)

    // 一步快拖跨过多个窄标签：draggedLeft = 136 -> draggedRight = 356 > C 中点(355) -> 换到 index 2
    const target2 = resolveTabDropIndex(before, 0, 136, 220)
    expect(target2).toBe(2)
    const after2 = layout(moveTab(widths, 0, target2))
    expect(resolveTabDropIndex(after2, target2, 136, 220)).toBe(2)

    // 窄标签(80)向左跨过宽标签(220)
    const narrowLeftWidths = [220, 80]
    const nlBefore = layout(narrowLeftWidths)
    const nlTarget = resolveTabDropIndex(nlBefore, 1, 109, 80)
    expect(nlTarget).toBe(0)
    const nlAfter = layout(moveTab(narrowLeftWidths, 1, nlTarget))
    expect(resolveTabDropIndex(nlAfter, nlTarget, 109, 80)).toBe(0)
  })
})

describe('edgeScrollSpeed', () => {
  it('returns negative near left edge, positive near right edge, and zero inside', () => {
    expect(edgeScrollSpeed(100, 100, 500, 36, 12)).toBe(-12)
    expect(edgeScrollSpeed(118, 100, 500, 36, 12)).toBe(-6)
    expect(edgeScrollSpeed(300, 100, 500, 36, 12)).toBe(0)
    expect(edgeScrollSpeed(482, 100, 500, 36, 12)).toBe(6)
    expect(edgeScrollSpeed(500, 100, 500, 36, 12)).toBe(12)
  })
})
