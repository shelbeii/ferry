import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  clearDockPrompts,
  computeDockZIndex,
  DOCK_URGENT_MS,
  dockHasDanger,
  dockPrimaryPrompt,
  dockPrompts,
  dockTotalCount,
  enqueueRolloutContinue,
  formatDockCountdown,
  hasDockPrompts,
  isContinueDialogMounted,
  removeDockPrompt,
  resetRolloutContinueForTest,
  restoreDockPrompt,
  rolloutContinueRequest,
  setContinueDialogMounted,
  settleRolloutContinue,
  upsertDockPrompt,
} from './pendingPrompts'

afterEach(() => {
  clearDockPrompts()
  resetRolloutContinueForTest()
})

describe('pendingPrompts 挂起托盘状态管理', () => {
  it('支持登记、原地更新、总数聚合、高危标记与恢复回调', () => {
    const restoreA = vi.fn()
    const restoreB = vi.fn()

    expect(hasDockPrompts.value).toBe(false)
    expect(dockTotalCount.value).toBe(0)
    expect(dockHasDanger.value).toBe(false)

    upsertDockPrompt({
      id: 'mcp-approvals',
      kind: 'mcp-approval',
      badge: 'MCP 确认',
      title: '改数据库 test_db',
      count: 2,
      danger: false,
      onRestore: restoreA,
    })
    expect(hasDockPrompts.value).toBe(true)
    expect(dockTotalCount.value).toBe(2)
    expect(dockPrimaryPrompt.value?.id).toBe('mcp-approvals')
    expect(dockHasDanger.value).toBe(false)

    // 同 id 更新不重复新增且保持顺序
    upsertDockPrompt({
      id: 'mcp-approvals',
      kind: 'mcp-approval',
      badge: 'MCP 确认',
      title: '改数据库 test_db（已续期）',
      count: 3,
      danger: true,
      onRestore: restoreA,
    })
    expect(dockPrompts.value).toHaveLength(1)
    expect(dockTotalCount.value).toBe(3)
    expect(dockHasDanger.value).toBe(true)

    upsertDockPrompt({
      id: 'ssh-secret-dialog',
      kind: 'ssh-secret',
      badge: '凭据输入',
      title: '服务器登录密码 · prod-1',
      onRestore: restoreB,
    })
    expect(dockPrompts.value).toHaveLength(2)
    expect(dockTotalCount.value).toBe(4)

    expect(restoreDockPrompt('ssh-secret-dialog')).toBe(true)
    expect(restoreB).toHaveBeenCalledTimes(1)
    expect(restoreA).not.toHaveBeenCalled()

    expect(restoreDockPrompt()).toBe(true)
    expect(restoreA).toHaveBeenCalledTimes(1)

    removeDockPrompt('mcp-approvals')
    expect(dockPrompts.value.map((p) => p.id)).toEqual(['ssh-secret-dialog'])
    expect(dockHasDanger.value).toBe(false)

    removeDockPrompt('ssh-secret-dialog')
    expect(hasDockPrompts.value).toBe(false)
    expect(restoreDockPrompt()).toBe(false)
  })

  it('倒计时格式化正确区分正常、临近超时与已超时', () => {
    const t0 = 1_700_000_000_000
    expect(formatDockCountdown(undefined, t0)).toBeNull()

    const normal = formatDockCountdown(t0 + 4 * 60_000 + 5_000, t0)
    expect(normal).toEqual({
      text: '4:05',
      remainingMs: 245_000,
      urgent: false,
      expired: false,
    })

    const urgent = formatDockCountdown(t0 + DOCK_URGENT_MS, t0)
    expect(urgent).toEqual({
      text: '1:00',
      remainingMs: 60_000,
      urgent: true,
      expired: false,
    })

    const subMin = formatDockCountdown(t0 + 9_200, t0)
    expect(subMin).toEqual({
      text: '0:10',
      remainingMs: 9_200,
      urgent: true,
      expired: false,
    })

    const expired = formatDockCountdown(t0 - 1000, t0)
    expect(expired).toEqual({
      text: '已超时',
      remainingMs: 0,
      urgent: true,
      expired: true,
    })
  })

  it('灰度继续部署队列按 FIFO 串行处理并发询问并正确 resolve', async () => {
    expect(isContinueDialogMounted()).toBe(false)
    setContinueDialogMounted(true)
    expect(isContinueDialogMounted()).toBe(true)

    const p1 = enqueueRolloutContinue('第一批已上线，继续？')
    const p2 = enqueueRolloutContinue('第二批已上线，继续？')

    const first = rolloutContinueRequest.value
    expect(first?.msg).toBe('第一批已上线，继续？')
    settleRolloutContinue(first!.id, true)
    await expect(p1).resolves.toBe(true)

    const second = rolloutContinueRequest.value
    expect(second?.msg).toBe('第二批已上线，继续？')
    settleRolloutContinue(second!.id, false)
    await expect(p2).resolves.toBe(false)

    expect(rolloutContinueRequest.value).toBeNull()
  })

  it('B197: computeDockZIndex 浮在重开抽屉之上且严格低于活跃前台提示弹窗', () => {
    expect(computeDockZIndex([])).toBe(2001)
    // 重开后的抽屉拿到更高 z-index 时，胶囊紧贴其上
    expect(computeDockZIndex([{ zIndex: 2048, foregroundModal: false }])).toBe(2049)
    // 仅有活跃前台提示弹窗时，胶囊绝不反盖活跃弹窗
    expect(computeDockZIndex([{ zIndex: 2005, foregroundModal: true }])).toBe(2001)
    expect(computeDockZIndex([{ zIndex: 2001, foregroundModal: true }])).toBe(2000)
    // 抽屉(2015) + 活跃提示弹窗(2020)并存时，胶囊位于两者之间
    expect(
      computeDockZIndex([
        { zIndex: 2015, foregroundModal: false },
        { zIndex: 2020, foregroundModal: true },
      ]),
    ).toBe(2016)
    // 极端情况下即便其他遮罩更高，仍优先保证低于活跃提示弹窗
    expect(
      computeDockZIndex([
        { zIndex: 2030, foregroundModal: false },
        { zIndex: 2010, foregroundModal: true },
      ]),
    ).toBe(2009)
  })
})
