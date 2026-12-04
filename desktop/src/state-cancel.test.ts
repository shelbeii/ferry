import { describe, expect, it, vi } from 'vitest'
import type { FerryLine, FerryResult } from './ferry'

let onLine: ((l: FerryLine) => void) | undefined
let finishDone: ((r: FerryResult<unknown>) => void) | undefined
let resolveKill: (() => void) | undefined
const killCalls = vi.fn(() => new Promise<void>((r) => (resolveKill = r)))

vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  ferry: (_args: string[], cb: (l: FerryLine) => void) => {
    onLine = cb
    return {
      done: new Promise<FerryResult<unknown>>((r) => (finishDone = r)),
      kill: killCalls,
    }
  },
  call: async () => ({ removed: [] }),
}))
vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })

const { startTask } = await import('./state')
const settle = () => new Promise((r) => setTimeout(r, 0))

describe('取消进行中的部署任务', () => {
  it('即使 kill 等待先超时返回，仍保持停止中状态并忽略管道内残留进度帧', async () => {
    const task = startTask('部署 group-172.22.18.28：treesync-group', [
      'deploy',
      'group-172.22.18.28',
      'treesync-group',
      '-c',
      'D:/IDEA-WorkSpace/SyncDataDemo/ferry.yaml',
    ])

    onLine!({ kind: 'step', msg: '上传 2 个文件，共 18.7 MB（全量 18.7 MB，12 路并行）' })
    onLine!({ kind: 'progress', label: 'treesync-linux-arm64', done: 9_350_000, total: 18_700_000 })
    expect(task.progress?.done).toBe(9_350_000)
    expect(task.canceling).toBeUndefined()

    const killing = task.kill!()
    expect(task.canceling).toBe(true)
    expect(task.step?.text).toBe('正在取消任务…')
    expect(killCalls).toHaveBeenCalledTimes(1)

    // 重复点击不应重复发送取消指令
    await task.kill!()
    expect(killCalls).toHaveBeenCalledTimes(1)

    // 模拟 spawnFerry.kill 的 5 秒等待先结束、但后台清理阶段尚未发回 exit
    resolveKill!()
    await killing
    expect(task.status).toBe('running')
    expect(task.canceling).toBe(true)
    expect(task.kill).toBeTypeOf('function')

    // 模拟批量缓冲区里迟到的残余进度帧（如归零或残余包进度），不应覆盖或重置当前进度条
    onLine!({ kind: 'progress', label: 'treesync-linux-arm64', done: 0, total: 18_700_000 })
    onLine!({ kind: 'progress', label: 'treesync-linux-arm64', done: 606_000, total: 18_700_000 })
    expect(task.progress?.done).toBe(9_350_000)

    // 后台进程最终退出
    finishDone!({ ok: false, error: '已取消' })
    await settle()
    expect(task.status).toBe('failed')
    expect(task.error).toBe('已取消')
    expect(task.canceling).toBe(false)
    expect(task.kill).toBeUndefined()
  })
})
