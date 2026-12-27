import { describe, expect, it } from 'vitest'
import { HEAD_COMPACT_FALLBACK_PX, HEAD_COMPACT_HYSTERESIS_PX, shouldUseCompactHead } from './headCompact'

describe('shouldUseCompactHead 顶栏自适应紧凑判定', () => {
  it('展开态所需宽度超过容器可用宽度时立即切换为图标模式，杜绝折行死区', () => {
    // 典型场景：连接成功后含「已连接 + 延迟 68 ms + 断开」，展开态需要 1102px，容器 1020px（高于旧 900px 阈值）
    expect(
      shouldUseCompactHead({
        availableWidth: 1020,
        expandedNeededWidth: 1102,
        isCompact: false,
      }),
    ).toBe(true)

    // 宽窗口 1150px 放得下 1102px：保持完整文字
    expect(
      shouldUseCompactHead({
        availableWidth: 1150,
        expandedNeededWidth: 1102,
        isCompact: false,
      }),
    ).toBe(false)
  })

  it('紧凑态恢复展开时应用滞回缓冲，避免临界宽度拖动抖动', () => {
    const needed = 1102
    // 刚好等于所需宽度或低于滞回阈值时保持紧凑
    expect(
      shouldUseCompactHead({
        availableWidth: needed,
        expandedNeededWidth: needed,
        isCompact: true,
      }),
    ).toBe(true)
    expect(
      shouldUseCompactHead({
        availableWidth: needed + HEAD_COMPACT_HYSTERESIS_PX - 1,
        expandedNeededWidth: needed,
        isCompact: true,
      }),
    ).toBe(true)

    // 达到滞回阈值后平滑恢复文字标签
    expect(
      shouldUseCompactHead({
        availableWidth: needed + HEAD_COMPACT_HYSTERESIS_PX,
        expandedNeededWidth: needed,
        isCompact: true,
      }),
    ).toBe(false)
  })

  it('断开连接后展开所需宽度缩小时，同一窗口宽度可自动恢复文字标签', () => {
    // 1020px 窗口：断开后去掉延迟与断开按钮，展开所需宽度降为 940px（940 + 16 <= 1020）
    expect(
      shouldUseCompactHead({
        availableWidth: 1020,
        expandedNeededWidth: 940,
        isCompact: true,
      }),
    ).toBe(false)
  })

  it('不可见（width <= 0）时保持原状态，无测量值时安全回退默认阈值', () => {
    expect(shouldUseCompactHead({ availableWidth: 0, expandedNeededWidth: 1100, isCompact: false })).toBe(false)
    expect(shouldUseCompactHead({ availableWidth: 0, expandedNeededWidth: 1100, isCompact: true })).toBe(true)
    expect(shouldUseCompactHead({ availableWidth: HEAD_COMPACT_FALLBACK_PX - 1, expandedNeededWidth: 0, isCompact: false })).toBe(true)
    expect(shouldUseCompactHead({ availableWidth: HEAD_COMPACT_FALLBACK_PX, expandedNeededWidth: 0, isCompact: false })).toBe(false)
  })
})
