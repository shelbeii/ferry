import { describe, expect, it, vi } from 'vitest'
import { diagnosticTargets, diagnosticText, importHistory, taskFailureMessage } from './taskPolicy'
import { trackTransfer } from './fileTransfer'
import type { Task } from './state'
import type { FerryResult, Running } from './ferry'

function makeTask(partial: Partial<Task>): Task {
  const now = Date.now()
  return {
    id: 1,
    hid: 't1',
    title: '部署 prod',
    status: 'failed',
    startedAt: now,
    lastAt: now,
    lines: [],
    ...partial,
  }
}

describe('final audit desktop regressions', () => {
  it('diagnosticTargets does not fabricate fake targets from Chinese colons on single-target tasks', () => {
    const single = makeTask({
      target: 'prod',
      lines: [
        { kind: 'info', msg: '步骤：准备构建' },
        { kind: 'error', msg: 'api：健康检查失败' },
        { kind: 'error', msg: '错误：连接超时' },
      ],
    })
    expect(diagnosticTargets(single)).toEqual({ options: ['prod'], unknown: false, multi: false })

    // 多机旧日志仅匹配已知目标名，不伪造未声明的前缀
    const multi = makeTask({
      target: 'web-1,web-2',
      lines: [
        { kind: 'info', msg: 'web-1：部署成功' },
        { kind: 'error', msg: '错误：不应变成目标' },
        { kind: 'error', msg: 'web-2：启动超时' },
      ],
    })
    expect(diagnosticTargets(multi)).toEqual({ options: ['web-2'], unknown: false, multi: true })
  })

  it('scrubs legacy single-target MCP db-exec titles ("改数据库 …") and db ai-exec operation', () => {
    const legacy = makeTask({
      title: '改数据库 prod/orders',
      operation: 'db ai-exec',
      error: 'ERROR: duplicate value secret_val_999',
      lines: [{ kind: 'error', msg: 'UPDATE secret_val_999' }],
      data: { sql: 'UPDATE secret_val_999' },
    })
    expect(taskFailureMessage(legacy)).not.toContain('secret_val_999')
    expect(diagnosticText(legacy, 'prod', l => l.msg ?? '')).not.toContain('secret_val_999')
    expect(JSON.stringify(importHistory(legacy))).not.toContain('secret_val_999')
  })

  it('trackTransfer marks killDelivered when cancel delivered before done even if kill() grace has not resolved yet', async () => {
    let finishDone!: (r: FerryResult<unknown>) => void
    let cancelDelivered = false
    let finishKill!: () => void
    const run: Running<unknown> = {
      done: new Promise<FerryResult<unknown>>(r => { finishDone = r }),
      wasCancelDelivered: () => cancelDelivered,
      kill: () => {
        // 模拟 cancel 已送达 ferry serve，但 5 秒退出宽限尚未返回
        cancelDelivered = true
        return new Promise<void>(r => { finishKill = () => r() })
      },
    }
    const job = trackTransfer('upload', 'demo.zip', run, vi.fn())
    const killing = job.kill()
    // 后端快速响应取消并先结算 done（早于 kill() 的 Promise.race 返回）
    finishDone({ ok: false, error: 'context canceled' })
    await run.done
    expect(job.killDelivered).toBe(true)
    finishKill()
    await killing
  })

  it('trackTransfer leaves killDelivered false when cancel was not delivered (already exited)', async () => {
    let finishDone!: (r: FerryResult<unknown>) => void
    const run: Running<unknown> = {
      done: new Promise<FerryResult<unknown>>(r => { finishDone = r }),
      wasCancelDelivered: () => false,
      kill: async () => {},
    }
    const job = trackTransfer('upload', 'demo.zip', run, vi.fn())
    await job.kill()
    expect(job.killDelivered).toBe(false)
    finishDone({ ok: false, error: 'already exists', detail: { kind: 'files-exist', names: ['a.txt'] } })
    await run.done
    expect(job.killDelivered).toBe(false)
  })
})
