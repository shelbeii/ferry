import { describe, expect, it } from 'vitest'
import { syncScrollMask } from './scrollMask'

describe('横向滚动溢出边缘羽化遮罩', () => {
  it('按 scrollLeft / clientWidth / scrollWidth 准确切换空、right、both 与 left 四种遮罩状态', () => {
    const makeEl = (scrollLeft: number, clientWidth: number, scrollWidth: number) =>
      ({
        scrollLeft,
        clientWidth,
        scrollWidth,
        dataset: {} as Record<string, string>,
      }) as unknown as HTMLElement

    const fit = makeEl(0, 500, 500)
    expect(syncScrollMask(fit)).toBe('')
    expect(fit.dataset.scrollMask).toBeUndefined()

    const start = makeEl(0, 320, 640)
    expect(syncScrollMask(start)).toBe('right')
    expect(start.dataset.scrollMask).toBe('right')

    start.scrollLeft = 120
    expect(syncScrollMask(start)).toBe('both')
    expect(start.dataset.scrollMask).toBe('both')

    start.scrollLeft = 320
    expect(syncScrollMask(start)).toBe('left')
    expect(start.dataset.scrollMask).toBe('left')
  })
})
