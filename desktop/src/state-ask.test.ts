import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { FerryLine } from './ferry'

// 部署中途 ferry 问用户（kind=ask）：弹窗「继续部署 / 停下」，回答交回 ferry
let onLine: ((l: FerryLine) => void) | undefined
const savedRecords: Array<{ release?: string; targetStates?: Array<{ target: string; phase: string }> }> = []
const answers: boolean[] = []
const kill = vi.fn(async (_mode?: 'report-failure', _delivered?: () => void) => {})
let finish: (() => void) | undefined
vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  ferry: (_args: string[], cb: (l: FerryLine) => void) => {
    onLine = cb
    return {
      done: new Promise((r) => (finish = () => r({ ok: true }))),
      kill,
      answer: (yes: boolean) => answers.push(yes),
    }
  },
  call: async (args: string[], env?: Record<string, string>) => {
    if (args[1] === 'save') savedRecords.push(JSON.parse(env!.FERRY_TASK_VALUE))
    return { removed: [] }
  },
}))
const confirm = vi.fn()
vi.mock('element-plus', async (orig) => ({
  ...(await orig<typeof import('element-plus')>()),
  ElMessageBox: { confirm: (...a: unknown[]) => confirm(...a) },
}))
vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })

const { startTask } = await import('./state')
const prompts = await import('./pendingPrompts')
const settle = () => new Promise((r) => setTimeout(r, 0))

describe('部署中途问用户', () => {
  beforeEach(() => {
    answers.length = 0
    savedRecords.length = 0
  })

  it('取消队首部署会显示下一条请求，迟到的提问和旧答复均被丢弃', async () => {
    prompts.setContinueDialogMounted(true)
    try {
      const task = startTask('A', ['deploy', 'a,b'])
      const emitA = onLine!
      const finishA = finish!
      emitA({ kind: 'ask', msg: 'A' })
      startTask('B', ['deploy', 'b,c'])
      onLine!({ kind: 'ask', msg: 'B' })
      expect(prompts.rolloutContinueRequest.value?.msg).toBe('A')
      await task.kill!()
      expect(prompts.rolloutContinueRequest.value?.msg).toBe('B')
      emitA({ kind: 'ask', msg: 'A 取消已送达' })
      finish!()
      await settle()
      expect(prompts.rolloutContinueRequest.value).toBeNull()
      finishA()
      await settle()
      emitA({ kind: 'ask', msg: 'A 已结束' })
      await settle()
      expect(prompts.rolloutContinueRequest.value).toBeNull()
      expect(answers).toEqual([])
    } finally {
      prompts.resetRolloutContinueForTest()
    }
  })

  it('取消送达即移除确认，不等待后台退出宽限期', async () => {
    prompts.setContinueDialogMounted(true)
    let exit!: () => void
    try {
      kill.mockImplementationOnce((_mode, delivered) => new Promise<void>(resolve => {
        exit = resolve
        delivered?.()
      }))
      const task = startTask('慢退出', ['deploy', 'a,b'])
      onLine!({ kind: 'ask', msg: '继续吗' })
      const cancel = task.kill!()
      expect(prompts.rolloutContinueRequest.value).toBeNull()
      onLine!({ kind: 'ask', msg: '迟到的提问' })
      expect(prompts.rolloutContinueRequest.value).toBeNull()
      exit()
      await cancel
    } finally {
      finish!()
      await settle()
      prompts.resetRolloutContinueForTest()
    }
  })

  it('取消发送失败时保留用户在等待期间提交的回答', async () => {
    prompts.setContinueDialogMounted(true)
    try {
      let fail!: (e: Error) => void
      kill.mockImplementationOnce(() => new Promise<void>((_, reject) => { fail = reject }))
      const task = startTask('取消失败', ['deploy', 'a,b'])
      onLine!({ kind: 'ask', msg: '继续吗' })
      const cancel = task.kill!()
      prompts.settleRolloutContinue(prompts.rolloutContinueRequest.value!.id, false)
      await settle()
      expect(answers).toEqual([])
      fail(new Error('取消发送失败'))
      await expect(cancel).rejects.toThrow('取消发送失败')
      expect(answers).toEqual([false])
      finish!()
      await settle()
    } finally {
      prompts.resetRolloutContinueForTest()
    }
  })

  it('仅阶段变化无普通日志时也保存版本及所有目标', async () => {
    const task = startTask('部署 a、b', ['deploy', 'a,b', 'api', '-c', 'D:/p/ferry.yaml'])
    await settle()
    const before = savedRecords.length
    onLine!({ kind: 'target-state', target: 'b', phase: 'switching', release: 'v-01' })
    await settle()
    expect(task.lines).toHaveLength(0)
    expect(savedRecords).toHaveLength(before + 1)
    expect(savedRecords.at(-1)).toMatchObject({ release: 'v-01', targetStates: [
      { target: 'a', phase: 'pending' }, { target: 'b', phase: 'switching' },
    ] })
    finish!()
    await settle()
  })

  it('弹窗，点「继续部署」交回 yes、点「停下」交回 no', async () => {
    const task = startTask('部署 a、b：api', ['deploy', 'a,b', 'api', '-c', 'D:/p/ferry.yaml', '--canary', '1'])
    confirm.mockResolvedValueOnce('confirm')
    onLine!({ kind: 'ask', msg: '先发的 a 已上线。继续部署剩下的 b？' })
    await settle()
    expect(confirm).toHaveBeenCalledWith('先发的 a 已上线。继续部署剩下的 b？', '继续部署？', expect.objectContaining({ confirmButtonText: '继续部署', cancelButtonText: '停下' }))
    expect(answers).toEqual([true])
    expect(task.step?.text).toBe('等你确认：继续部署剩下的？')
    expect(task.lines.at(-1)?.msg).toContain('继续部署剩下的 b？')

    confirm.mockRejectedValueOnce('cancel')
    onLine!({ kind: 'ask', msg: '再问一次？' })
    await settle()
    expect(answers).toEqual([true, false])
    finish!()
    await settle()
  })
})
