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
  call: async (args: string[], env: Record<string, string>) => {
    if (args[0] === 'software') return remote
    if (env?.FERRY_TASK_VALUE) snapshots.push(JSON.parse(env.FERRY_TASK_VALUE))
    return { removed: [], warning }
  },
}))
vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })

const snapshots: { cancelled?: boolean; status: string }[] = []
let remote: { status: string; phase: string } | undefined
let warning = ''
const { startTask, taskHistoryWarning, reconcileInstallTask, trustRequest, removeTasks, tasks } = await import('./state')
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

  it('取消请求未发出时恢复原步骤和保存状态，重试后收到真实成功结果', async () => {
    warning = '任务记录超限'
    const task = startTask('部署', ['deploy', 'dev'])
    onLine!({ kind: 'step', msg: '传输中' })
    killCalls.mockRejectedValueOnce(Error('发送失败'))
    await expect(task.kill!()).rejects.toThrow('发送失败')
    await settle()
    expect(task.canceling).toBe(false)
    expect(task.step?.text).toBe('传输中')
    expect(snapshots.at(-1)?.cancelled).toBeFalsy()
    expect(taskHistoryWarning.value).toBe(warning)
    await removeTasks([task])
    expect(tasks).toContain(task)
    warning = ''
    const stopping = task.kill!()
    finishDone!({ ok: true })
    resolveKill!()
    await stopping
    await settle()
    expect(task.status).toBe('ok')
    expect(task.cancelled).toBe(false)
    expect(taskHistoryWarning.value).toBe('')
  })

  it('确认停止后忽略迟到的交互请求，回调执行一次', async () => {
    const callback = vi.fn()
    const task = startTask('部署', ['deploy', 'dev'], callback)
    const stopping = task.kill!()
    resolveKill!()
    await stopping
    finishDone!({ ok: false, error: '未知主机' })
    await settle()
    expect(task.cancelled).toBe(true)
    expect(trustRequest.value).toBeFalsy()
    expect(callback).toHaveBeenCalledTimes(1)
  })

  it('取消请求尚未送达时后端崩溃，不把异常退出误判为已取消', async () => {
    const task = startTask('部署', ['deploy', 'dev'])
    // 发起取消但尚未送达（kill 仍在途）
    const stopping = task.kill!()
    // 在 kill 送达前进程先因异常崩溃退出
    finishDone!({ ok: false, error: 'ferry 异常退出（退出码 -1）' })
    resolveKill!()
    await stopping
    await settle()
    expect(task.status).toBe('failed')
    expect(task.cancelled).toBe(false)
    expect(task.error).toContain('ferry 异常退出')
  })

  it.each(['failed', 'ok'])('取消安装后查询到明确结果 %s，清除待核对标记', async status => {
    const t = startTask('安装', ['software', 'install', 'dev', '-c', 'demo.yaml'])
    const stopping = t.kill!()
    resolveKill!()
    await stopping
    finishDone!({ ok: false, error: '已取消' })
    await settle()
    t.installId = 'install-test'
    remote = { status, phase: '核实结果' }
    await reconcileInstallTask(t)
    expect(t.status).toBe(status)
    expect(t.cancelled).toBe(false)
    expect(t.error).not.toBe('已取消')
  })
})

it('SQL 解压和转码过程中总量未知时仍更新语句数和字节数', async () => {
  const t = startTask('执行 SQL 文件', ['db', 'import-sql', 'demo'])
  onLine!({ kind: 'progress', label: '已执行 3 条语句', done: 10000, total: 0 })
  expect(t.step?.text).toBe('已执行 3 条语句')
  expect(t.progress).toMatchObject({ done: 10000, total: 0, eta: undefined })
  finishDone!({ ok: true, data: { stmts: 3, lastSuccessfulStatement: 3 } })
  await settle()
  expect(t.progress).toBeUndefined()
  expect(t.status).toBe('ok')
})
