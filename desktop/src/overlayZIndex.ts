import { useZIndex } from 'element-plus'

let fallback = 2000
let allocator: (() => number) | undefined

/** 与 Element Plus 共用同一单调递增的弹层层级计数器，避免硬编码 4000/5000 在长会话或新弹窗下层级反转。 */
export function nextOverlayZIndex(): number {
  if (typeof window === 'undefined') return ++fallback
  allocator ??= useZIndex().nextZIndex
  return allocator()
}
