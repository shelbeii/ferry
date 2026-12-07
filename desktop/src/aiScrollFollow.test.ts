import { describe, expect, it } from 'vitest'
import { createAutoFollowController } from './aiScrollFollow'

describe('AI 对话区自动跟随滚动状态机（aiScrollFollow）', () => {
  it('60fps 思考流式期间滚轮向上滚动，首帧小位移不会被误判回底并拉回底部', () => {
    let now = 1000
    const ctrl = createAutoFollowController({ now: () => now })

    // 初始在底部（maxScrollTop = 1000）
    let scrollTop = 1000
    const metrics = (scrollHeight = 1600) => ({ scrollTop, scrollHeight, clientHeight: 600 })

    // 思考中内容高度未变时，不应重复要求写 scrollTop
    expect(ctrl.shouldApplyAutoScroll(metrics())).toEqual({ apply: false, targetTop: 1000 })

    // 用户向上滚动一格滚轮（deltaY < 0）：立即退出跟随，不再锁死
    expect(ctrl.onWheel(-100, metrics())).toBe(false)
    expect(ctrl.following).toBe(false)

    // 模拟 WebView2 平滑滚动首帧只上移 12px（仍在旧版 48px 阈值内）
    now += 16
    scrollTop = 988
    expect(ctrl.onScroll(metrics())).toBe(false)

    // 同一帧 streamPacer 推入新思考字符并尝试自动滚底：必须放行，绝不能拉回
    expect(ctrl.shouldApplyAutoScroll(metrics(1620)).apply).toBe(false)

    // 后续帧继续平滑上滚到 880
    now += 16
    scrollTop = 940
    expect(ctrl.onScroll(metrics(1620))).toBe(false)
    now += 16
    scrollTop = 880
    expect(ctrl.onScroll(metrics(1620))).toBe(false)
    expect(ctrl.following).toBe(false)
  })

  it('用户向上滚离开底部后再向下滚回底部，自动恢复跟随', () => {
    let now = 1000
    const ctrl = createAutoFollowController({ now: () => now })
    const m = (scrollTop: number, scrollHeight = 1600) => ({ scrollTop, scrollHeight, clientHeight: 600 })

    ctrl.syncScrollTop(1000)
    ctrl.onWheel(-100, m(1000))
    ctrl.onScroll(m(800))
    expect(ctrl.following).toBe(false)

    // 向下滚轮回到接近底部（距离 10px <= 24px）
    now += 50
    ctrl.onWheel(100, m(800))
    expect(ctrl.onScroll(m(990))).toBe(true)
    expect(ctrl.shouldApplyAutoScroll(m(990, 1640))).toEqual({ apply: true, targetTop: 1040 })
  })

  it('拖动滚动条向上查看时，流式更新不会抢回滚动条；拖回底部松手后恢复跟随', () => {
    let now = 2000
    const ctrl = createAutoFollowController({ now: () => now })
    const m = (scrollTop: number, scrollHeight = 1600) => ({ scrollTop, scrollHeight, clientHeight: 600 })

    ctrl.syncScrollTop(1000)
    // 按住滚动条滑块
    expect(ctrl.onScrollbarPointerDown(m(1000))).toBe(false)
    // 即使还在底部附近，拖拽期间也不允许自动滚底
    expect(ctrl.shouldApplyAutoScroll(m(1000, 1650)).apply).toBe(false)

    // 向上拖 20px 并松手：仍保持未跟随
    now += 100
    ctrl.onScroll(m(980, 1650))
    expect(ctrl.onScrollbarPointerUp(m(980, 1650))).toBe(false)

    // 再按住滑块拖回最底端并松手：恢复跟随
    now += 100
    ctrl.onScrollbarPointerDown(m(980, 1650))
    ctrl.onScroll(m(1050, 1650))
    expect(ctrl.onScrollbarPointerUp(m(1050, 1650))).toBe(true)
  })

  it('键盘 PageUp / ArrowUp 立即解除跟随，End 恢复跟随', () => {
    const ctrl = createAutoFollowController({ now: () => 3000 })
    const m = { scrollTop: 1000, scrollHeight: 1600, clientHeight: 600 }

    expect(ctrl.onKeyDown('PageUp', false, m)).toBe(false)
    expect(ctrl.shouldApplyAutoScroll(m).apply).toBe(false)
    expect(ctrl.onKeyDown('End', false, m)).toBe(true)
  })

  it('思考区收起导致总高度变矮、浏览器自动夹紧 scrollTop 时，不会误判为用户向上滚动', () => {
    const ctrl = createAutoFollowController({ now: () => 4000 })
    // 先处于底部跟随状态
    ctrl.syncScrollTop(1000)
    expect(ctrl.following).toBe(true)

    // 思考区从 96px 折叠，scrollHeight 从 1600 降为 1504，scrollTop 被浏览器夹紧为 904（dist=0）
    expect(ctrl.onScroll({ scrollTop: 904, scrollHeight: 1504, clientHeight: 600 })).toBe(true)
  })

  it('滚轮位于内部可滚动子容器且子容器还能继续滚时，不提前打断外层跟随', () => {
    const ctrl = createAutoFollowController({ now: () => 5000 })
    const m = { scrollTop: 1000, scrollHeight: 1600, clientHeight: 600 }
    expect(ctrl.onWheel(-100, m, true)).toBe(true)
    expect(ctrl.onWheel(-100, m, false)).toBe(false)
  })
})
