import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { FerryResult } from './ferry'

// 只替换启动 ferry 的部分：每次调用记下参数、环境变量，结果按顺序取
const runs: { args: string[]; env: Record<string, string> }[] = []
const results: FerryResult<unknown>[] = []
const history: string[] = []
vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  ferry: (args: string[], _onLine: unknown, env: Record<string, string> = {}) => {
    runs.push({ args, env })
    return { done: Promise.resolve(results.shift() ?? { ok: true }), kill: async () => {} }
  },
  call: async (args: string[], env?: Record<string, string>) => {
    if (args[0] === 'task-history' && args[1] === 'save') history.push(env!.FERRY_TASK_VALUE)
    return { removed: [] }
  },
}))
vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })

const { startTask, deployReviewRequest, currentPath, trustRequest } = await import('./state')

const settle = () => new Promise((r) => setTimeout(r, 0))

it('CSV 驱动原文仅留在本次会话，保存请求只发送受控类别和行号', async () => {
  history.length = 0
  const detail = { kind: 'csv-write', firstRow: 5, lastRow: 9, committedRows: 4, prompt: 'SYNTHETIC_VALUE' }
  results.push({ ok: false, error: "Duplicate entry 'SYNTHETIC_VALUE'", detail, data: { raw: 'SYNTHETIC_VALUE' } })
  const task = startTask('导入 CSV 到 demo', ['db', 'import-csv', 'demo', 'db'])
  task.lines.push({ kind: 'error', msg: 'SYNTHETIC_VALUE' })
  await settle()
  expect(task.error).toContain('SYNTHETIC_VALUE')
  expect(history.length).toBeGreaterThanOrEqual(2)
  expect(history.join('')).not.toContain('SYNTHETIC_VALUE')
  expect(JSON.parse(history.at(-1)!)).toMatchObject({ status: 'failed', operation: 'db import-csv',
    detail: { kind: 'csv-write', firstRow: 5, lastRow: 9, committedRows: 4 } })
})

describe('任务碰到没记录的主机公钥', () => {
  beforeEach(() => {
    runs.length = 0
    results.length = 0
    trustRequest.value = null
  })

  it('弹出核对，记录后用同样的参数和这次输入的密码接着做', async () => {
    results.push({ ok: false, error: '未知主机', detail: { kind: 'unknown-host', target: 'prod-a' } }, { ok: true, data: { localUpdated: true } })
    const done: string[] = []
    const env = { FERRY_PASSWORD_TUNNEL_41: 'pw' }
    startTask('配置免密登录：prod-a', ['keygen', 'prod-a', '-c', 'D:/p/ferry.yaml', '--local'], (t) => done.push(t.status), env)
    await settle()
    expect(done).toEqual(['failed'])
    expect(trustRequest.value).toMatchObject({ target: 'prod-a', config: 'D:/p/ferry.yaml' })
    expect(trustRequest.value?.retry).toBeTypeOf('function')

    trustRequest.value!.retry!()
    await settle()
    expect(runs).toHaveLength(2)
    expect(runs[1].args).toEqual(runs[0].args)
    expect(runs[1].env).toEqual(env)
    // 完成回调也接上了（对话框据此提示成功、页面刷新）
    expect(done).toEqual(['failed', 'ok'])
  })

  it('部署补齐认证后只发起新的审阅', async () => {
    currentPath.value = 'D:/p/ferry.yaml'
    results.push({ ok: false, error: '未知主机 1.2.3.4:22：先执行 ferry trust' })
    startTask('部署 prod：api', ['deploy', 'prod', 'api', '-c', 'D:/p/ferry.yaml'])
    await settle()
    expect(trustRequest.value?.target).toBe('prod')
    trustRequest.value!.retry!()
    await settle()
    expect(runs).toHaveLength(1)
    expect(deployReviewRequest.value).toEqual({ config: 'D:/p/ferry.yaml', targets: ['prod'], apps: ['api'] })
  })
})

it('重复备份不触发原还原回调，导入没有直接重试入口', async () => {
  const restore = vi.fn()
  const task = startTask('备份', ['db', 'backup', 'id', 'db'], restore)
  await settle()
  task.retry!()
  await settle()
  expect(restore).toHaveBeenCalledTimes(1)
  for (const op of ['import-csv', 'import-sql', 'migrate-run']) expect(startTask(op, ['db', op]).retry).toBeUndefined()
  await settle()
})
