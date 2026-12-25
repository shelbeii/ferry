import { expect, it, vi } from 'vitest'
import { cancelEffect, closeWarning, taskBadge, taskOperation, taskPhase } from './taskPolicy'
import { activeFileJobs, fileEffect, trackTransfer } from './fileTransfer'
import { useTaskList } from './taskList'
import type { Task } from './state'
import type { FerryResult } from './ferry'

const stopping = { status: 'running', canceling: true } as const
const stopped = { status: 'failed', cancelled: true } as const

it('取消请求、已停止、真正失败及中断的徽章和筛选一致', () => {
  expect(taskBadge(stopping)).toMatchObject({ label: '正在取消', type: 'warning' })
  expect(taskBadge(stopped)).toMatchObject({ label: '取消后待核对', type: 'warning' })
  expect(taskBadge({ status: 'ok', cancelled: true }).state).toBe('ok')
  expect(taskBadge({ status: 'interrupted' }).type).toBe('warning')
  const tasks = [stopping, stopped, { status: 'failed' }, { status: 'interrupted' }] as Task[]
  const { statusFilter, filteredTasks } = useTaskList(tasks)
  statusFilter.value = 'failed'
  expect(filteredTasks.value).toEqual([tasks[2]])
  statusFilter.value = 'finished'
  expect(filteredTasks.value).toHaveLength(3)
  statusFilter.value = 'running'
  expect(filteredTasks.value).toEqual([tasks[0]])
})

it.each(['connecting', 'preflight', 'runtime', 'uploading', 'switching'])('中断后的 %s 阶段静止并标注最后一次上报', phase => {
  expect(taskPhase({ status: 'running' }, phase).tone).toBe('active')
  for (const task of [stopping, stopped, { status: 'interrupted' } as const]) {
    expect(taskPhase(task, phase)).toEqual({ tone: 'idle', label: expect.stringContaining('最后已知阶段') })
    expect(taskPhase(task, 'ok').label).toBe('已完成')
    expect(taskPhase(task, 'failed').tone).toBe('bad')
  }
  const t = { ...stopped, operation: 'deploy', targetStates: [{ target: 'one', phase }] }
  expect(cancelEffect(t).includes('尚未收到开始切换')).toBe(phase !== 'switching')
  t.targetStates.push({ target: 'two', phase: 'switching' })
  expect(cancelEffect(t)).toContain('切换可能继续')
})

it('关窗确认包含实际操作和终端，忽略已结束任务及重复提示', () => {
  const done = { ...stopped, operation: 'deploy' }
  const local = { status: 'running', operation: taskOperation(['runtime', 'download']) } as const
  expect(closeWarning([done], [], 0)).toBe('')
  expect(closeWarning([], [], 1)).toContain('1 个终端')
  const message = closeWarning([done, local, local, { status: 'running', operation: 'db import-sql' }], ['extract'], 1)
  expect(message.match(/本机运行环境缓存/g)).toHaveLength(1)
  for (const text of ['4 个任务', 'SQL', '解压', '终端']) expect(message).toContain(text)
  expect(message).not.toContain('切换')
  expect(closeWarning([], ['download'], 0)).toContain('下载到本机')
})

it.each([['upload', '上传到服务器'], ['download', '下载到本机'], ['compress', '压缩'], ['extract', '解压']] as const)(
  '%s 的取消作用域、重复点击及主窗口跟踪', async (kind, scope) => {
    let finish!: (result: FerryResult<unknown>) => void
    const done = new Promise<FerryResult<unknown>>(resolve => { finish = resolve })
    const kill = vi.fn(async () => {})
    const job = trackTransfer(kind, 'demo', { done, kill }, vi.fn())
    expect(fileEffect(kind, 'running')).toContain(scope)
    await Promise.all([job.kill(), job.kill()])
    expect(kill).toHaveBeenCalledTimes(1)
    expect(job.canceling).toBe(true)
    expect(fileEffect(kind, 'canceling')).toContain('已请求取消')
    expect(activeFileJobs()).toEqual([kind])
    finish({ ok: false, error: '已取消' })
    await done
    expect(fileEffect(kind, 'cancelled')).toContain('已停止')
    expect(activeFileJobs()).toEqual([])
    await job.kill()
    expect(kill).toHaveBeenCalledTimes(1)
  })

it('取消请求失败仍可重试，多个面板独立清理', async () => {
  const failed = vi.fn()
  let reject!: (error: Error) => void
  const done = new Promise<FerryResult<unknown>>((_, fail) => { reject = fail })
  const kill = vi.fn().mockRejectedValueOnce(Error('暂忙')).mockResolvedValue(undefined)
  const job = trackTransfer('download', '', { done, kill }, failed)
  trackTransfer('upload', '', { done: Promise.resolve({ ok: true }), kill }, failed)
  await job.kill()
  expect(failed).toHaveBeenCalledWith(expect.stringContaining('暂忙'))
  expect(activeFileJobs()).toEqual(['download'])
  expect(job.canceling).toBe(false)
  await job.kill()
  expect(kill).toHaveBeenCalledTimes(2)
  reject(Error('断开'))
  await Promise.resolve()
  expect(activeFileJobs()).toEqual([])
})

it('单文件下载取消提示区分于多文件/目录下载，明确说明临时文件已自动清理', () => {
  expect(fileEffect('download', 'running', true)).toContain('临时文件会自动清理')
  expect(fileEffect('download', 'canceling', true)).toContain('正在取消下载')
  expect(fileEffect('download', 'cancelled', true)).toContain('未完成的临时文件已清理')
  expect(fileEffect('download', 'cancelled', true)).not.toContain('核对两端文件清单')
  expect(fileEffect('download', 'cancelled', false)).toContain('核对两端文件清单')
})
