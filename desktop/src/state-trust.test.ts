import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { FerryResult } from './ferry'

// 只替换启动 ferry 的部分：每次调用记下参数、环境变量，结果按顺序取
const runs: { args: string[]; env: Record<string, string> }[] = []
const results: FerryResult<unknown>[] = []
const history: string[] = []
let dbListMock: Array<{ id: string; container?: string; via?: { config?: string; target?: string } | null }> = []
let inspectMock: Record<string, unknown> = {}
vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  ferry: (args: string[], _onLine: unknown, env: Record<string, string> = {}) => {
    runs.push({ args, env })
    return { done: Promise.resolve(results.shift() ?? { ok: true }), kill: async () => {} }
  },
  call: async (args: string[], env?: Record<string, string>) => {
    if (args[0] === 'task-history' && args[1] === 'save') history.push(env!.FERRY_TASK_VALUE)
    if (args[0] === 'db' && args[1] === 'list') return { connections: dbListMock, opened: [], pendingCount: 0 }
    if (args[0] === 'inspect' && args[1] === '-c') return inspectMock[args[2]] ?? null
    return { removed: [] }
  },
}))
vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })

const { startTask, deployReviewRequest, currentPath, secretRequest, trustRequest } = await import('./state')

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

describe('B199: 无 -c 数据库后台任务的 SSH unknown-host / 凭据上下文解析与防死锁', () => {
  beforeEach(() => {
    runs.length = 0
    results.length = 0
    dbListMock = []
    inspectMock = {}
    while (trustRequest.value) trustRequest.value = null
    while (secretRequest.value) secretRequest.value = null
  })

  it('无 -c 的 db backup 触发 unknown-host 时从本地连接 via 补齐 config 与 target 而不卡死 trustRequest 队列', async () => {
    dbListMock = [{ id: 'db-1', via: { config: 'D:/p/ferry.yaml', target: 'prod-db' } }]
    results.push({ ok: false, error: '未知主机 10.0.0.5:22', detail: { kind: 'unknown-host', addr: '10.0.0.5:22' } })
    startTask('备份：orders / main', ['db', 'backup', 'db-1', 'main'])
    await vi.waitFor(() => {
      expect(trustRequest.value).toMatchObject({ config: 'D:/p/ferry.yaml', target: 'prod-db' })
    })
  })

  it('无 -c 的 db backup 触发 SSH 密码弹窗时补齐 via.config 以支持保存到系统凭据库', async () => {
    dbListMock = [{ id: 'db-2', via: { config: 'D:/p/connections.yaml', target: 'bastion' } }]
    results.push({
      ok: false,
      error: '需要密码',
      detail: { kind: 'password-required', target: 'bastion', env: 'FERRY_PASSWORD_BASTION', prompt: '输入密码' },
    })
    startTask('备份：orders / main', ['db', 'backup', 'db-2', 'main'])
    await vi.waitFor(() => {
      expect(secretRequest.value).toMatchObject({ config: 'D:/p/connections.yaml' })
    })
  })

  it('db native-run 触发无 target 的 unknown-host 时直接从 FERRY_DB_REQ worker 提取目标与配置', async () => {
    results.push({ ok: false, error: '未知主机', detail: { kind: 'unknown-host' } })
    startTask(
      '服务器端迁移数据库 · src → dst',
      ['db', 'native-run', 'src-1', 'appdb', '-c', 'D:/p/worker.yaml'],
      undefined,
      { FERRY_DB_REQ: JSON.stringify({ nativeMigration: { worker: { config: 'D:/p/worker.yaml', target: 'worker-1' } } }) },
    )
    await settle()
    expect(trustRequest.value).toMatchObject({ config: 'D:/p/worker.yaml', target: 'worker-1' })
  })

  it('无法定位 SSH 配置（已删除连接或双隧道歧义）时绝不向 trustRequest 压入空目标/空配置造成队列死锁', async () => {
    dbListMock = []
    results.push({ ok: false, error: '未知主机', detail: { kind: 'unknown-host' } })
    const t1 = startTask('备份：已删连接 / main', ['db', 'backup', 'gone-conn', 'main'])
    await vi.waitFor(() => {
      expect(t1.reviewHint).toContain('缺少该任务对应的 SSH 服务器配置')
    })
    expect(trustRequest.value).toBeNull()

    // 跨库迁移涉及两条不同 SSH 隧道且报错未指明 target 时不猜测、不死锁
    dbListMock = [
      { id: 'src-a', via: { config: 'D:/a/ferry.yaml', target: 'host-a' } },
      { id: 'dst-b', via: { config: 'D:/b/ferry.yaml', target: 'host-b' } },
    ]
    results.push({ ok: false, error: '未知主机', detail: { kind: 'unknown-host' } })
    const t2 = startTask(
      '迁移数据库 · a → b',
      ['db', 'migrate-run', 'src-a', 'db1'],
      undefined,
      { FERRY_DB_REQ: JSON.stringify({ migration: { targetConn: 'dst-b' } }) },
    )
    await vi.waitFor(() => {
      expect(t2.reviewHint).toContain('缺少该任务对应的 SSH 服务器配置')
    })
    expect(trustRequest.value).toBeNull()
  })

  it('R31: db native-run 遇源端 src.Via 报错时优先采纳 detail.config/detail.target 或按隧道匹配，绝不被 worker.config 短路', async () => {
    dbListMock = [
      { id: 'src-1', via: { config: 'D:/p/src.yaml', target: 'src-srv' } },
      { id: 'dst-1', via: { config: 'D:/p/dst.yaml', target: 'dst-srv' } },
    ]
    inspectMock = {
      'D:/p/src.yaml': {
        project: 'src',
        path: 'D:/p/src.yaml',
        dir: 'D:/p',
        apps: [],
        targets: [{ name: 'src-srv', host: '10.10.0.1', port: 22, user: 'ops', hostKey: '' }],
      },
      'D:/p/worker.yaml': {
        project: 'worker',
        path: 'D:/p/worker.yaml',
        dir: 'D:/p',
        apps: [],
        targets: [{ name: 'worker-1', host: '10.20.0.1', port: 22, user: 'root', hostKey: 'SHA256:trusted' }],
      },
    }

    // 1) 后端直接透传权威 detail.config + detail.target -> 精准路由至 src.Via
    results.push({
      ok: false,
      error: '需要密码',
      detail: { kind: 'password-required', config: 'D:/p/src.yaml', target: 'src-srv', env: 'FERRY_PASSWORD_SRC_SRV', prompt: '输入密码' },
    })
    startTask(
      '服务器端迁移数据库 · src → dst',
      ['db', 'native-run', 'src-1', 'appdb', '-c', 'D:/p/worker.yaml'],
      undefined,
      { FERRY_DB_REQ: JSON.stringify({ nativeMigration: { relay: true, targetConn: 'dst-1', worker: { config: 'D:/p/worker.yaml', target: 'worker-1' } } }) },
    )
    await vi.waitFor(() => {
      expect(secretRequest.value).toMatchObject({ config: 'D:/p/src.yaml', detail: { target: 'src-srv' } })
    })
    secretRequest.value = null

    // 2) 未附带 detail.config 但 detail.target 与 worker 不同 -> 查库匹配到 src.yaml 而非被 worker.yaml 短路
    results.push({
      ok: false,
      error: '需要密码',
      detail: { kind: 'password-required', target: 'src-srv', env: 'FERRY_PASSWORD_SRC_SRV', prompt: '输入密码' },
    })
    startTask(
      '服务器端迁移数据库 · src → dst',
      ['db', 'native-run', 'src-1', 'appdb', '-c', 'D:/p/worker.yaml'],
      undefined,
      { FERRY_DB_REQ: JSON.stringify({ nativeMigration: { relay: true, worker: { config: 'D:/p/worker.yaml', target: 'worker-1' } } }) },
    )
    await vi.waitFor(() => {
      expect(secretRequest.value).toMatchObject({ config: 'D:/p/src.yaml', detail: { target: 'src-srv' } })
    })
    secretRequest.value = null

    // 3) 中转模式下 src.Via 触发无 target/config 的 unknown-host，通过 addr + inspect 精准路由至 src.Via
    results.push({
      ok: false,
      error: '未知主机 10.10.0.1:22',
      detail: { kind: 'unknown-host', addr: '10.10.0.1:22', fingerprint: 'SHA256:new-src' },
    })
    startTask(
      '服务器端迁移数据库 · src → dst',
      ['db', 'native-run', 'src-1', 'appdb', '-c', 'D:/p/worker.yaml'],
      undefined,
      { FERRY_DB_REQ: JSON.stringify({ nativeMigration: { relay: true, worker: { config: 'D:/p/worker.yaml', target: 'worker-1' } } }) },
    )
    await vi.waitFor(() => {
      expect(trustRequest.value).toMatchObject({ config: 'D:/p/src.yaml', target: 'src-srv' })
    })
    trustRequest.value = null

    // 4) 中转模式下多隧道完全无特征（无 config/target/addr）时不错误弹出 worker 的 TrustDialog
    results.push({ ok: false, error: '未知主机', detail: { kind: 'unknown-host' } })
    const ambiguous = startTask(
      '服务器端迁移数据库 · src → dst',
      ['db', 'native-run', 'src-1', 'appdb', '-c', 'D:/p/worker.yaml'],
      undefined,
      { FERRY_DB_REQ: JSON.stringify({ nativeMigration: { relay: true, worker: { config: 'D:/p/worker.yaml', target: 'worker-1' } } }) },
    )
    await vi.waitFor(() => {
      expect(ambiguous.reviewHint).toContain('缺少该任务对应的 SSH 服务器配置')
    })
    expect(trustRequest.value).toBeNull()
  })
})
