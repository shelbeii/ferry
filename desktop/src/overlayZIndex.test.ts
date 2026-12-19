import { describe, expect, it } from 'vitest'
import { nextOverlayZIndex } from './overlayZIndex'

describe('nextOverlayZIndex', () => {
  it('单调递增且从 Element Plus 基础层级之上分配', () => {
    const a = nextOverlayZIndex()
    const b = nextOverlayZIndex()
    const c = nextOverlayZIndex()
    expect(a).toBeGreaterThanOrEqual(2001)
    expect(b).toBeGreaterThan(a)
    expect(c).toBeGreaterThan(b)
  })
})
