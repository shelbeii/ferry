import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { watch } from 'vue'
import { FerryError, type Inspect } from './ferry'

const mock = vi.hoisted(() => ({
  call: vi.fn(),
  ferry: vi.fn(),
}))

vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  call: mock.call,
  ferry: mock.ferry,
}))

const { dbCall, dbConns, dbNativePlan, dbOpened, dbRun } = await import('./db')
const { secretRequest, trustRequest } = await import('./state')

beforeEach(() => {
  mock.call.mockReset()
  mock.ferry.mockReset()
  dbConns.value = []
  for (const k of Object.keys(dbOpened)) delete dbOpened[k]
  secretRequest.value = null
  trustRequest.value = null
})

afterEach(() => {
  secretRequest.value = null
  trustRequest.value = null
})

describe('B223 & B224: dbCall / dbRun / dbNativePlan 重试路由与 dbOpened 隔离', () => {
  it('B223: 直连源库 migrate-plan 遇 SSH 目标库未知主机时弹出目标机 TrustDialog 并成功重试', async () => {
    const directSrc = { id: 'src-direct', name: '直连源', kind: 'postgres' as const, host: '10.1.0.1', port: 5432, user: 'pg' }
    const sshDst = { id: 'dst-ssh', name: 'SSH目标', kind: 'postgres' as const, host: '127.0.0.1', port: 5432, user: 'pg', via: { config: 'D:/b/ferry.yaml', target: 'srv-b' } }
    dbConns.value = [directSrc, sshDst]

    const seenTrust: { config: string | undefined; target: string }[] = []
    const stopWatch = watch(trustRequest, (req) => {
      if (!req) return
      seenTrust.push({ config: req.config, target: req.target })
      req.retry?.()
      trustRequest.value = null
    })

    let calls = 0
    mock.call.mockImplementation(async (args: string[]) => {
      if (args[0] === 'db' && args[1] === 'migrate-plan') {
        calls++
        if (calls === 1) {
          throw new FerryError('未知主机', { kind: 'unknown-host', addr: '10.0.0.2:22', fingerprint: 'SHA256:dst' })
        }
        return { method: 'direct', tables: [] }
      }
      throw new Error('unexpected: ' + args.join(' '))
    })

    try {
      const plan = await dbCall(directSrc, 'migrate-plan', 'app', {
        migration: { targetConn: 'dst-ssh', targetDb: 'app2', whole: true, dataOnly: false },
      })
      expect(plan).toEqual({ method: 'direct', tables: [] })
      expect(seenTrust).toEqual([{ config: 'D:/b/ferry.yaml', target: 'srv-b' }])
      expect(calls).toBe(2)
    } finally {
      stopWatch()
    }
  })

  it('B223: dbNativePlan 跨不同 SSH 项目遇源端密码/未知主机错误时路由至源端而非执行服务器', async () => {
    const sshSrc = { id: 'src-a', name: '源A', kind: 'postgres' as const, host: '127.0.0.1', port: 5432, user: 'pg', via: { config: 'D:/a/ferry.yaml', target: 'srv-a' } }
    const worker = { config: 'D:/c/ferry.yaml', target: 'srv-c' }
    dbConns.value = [sshSrc]

    const seenSecrets: { config: string; target?: string }[] = []
    const seenTrust: { config: string | undefined; target: string }[] = []
    const stopSecret = watch(secretRequest, (req) => {
      if (!req) return
      seenSecrets.push({ config: req.config, target: req.detail.target })
      req.retry?.()
      secretRequest.value = null
    })
    const stopTrust = watch(trustRequest, (req) => {
      if (!req) return
      seenTrust.push({ config: req.config, target: req.target })
      req.retry?.()
      trustRequest.value = null
    })

    let planCalls = 0
    mock.call.mockImplementation(async (args: string[]) => {
      if (args[0] === 'inspect') {
        const cfg = args[2]
        const target = cfg === 'D:/a/ferry.yaml'
          ? { name: 'srv-a', host: '10.0.0.1', port: 22, user: 'root', hostKey: '' }
          : { name: 'srv-c', host: '10.0.0.3', port: 22, user: 'root', hostKey: 'SHA256:worker' }
        return { project: 'P', path: cfg, dir: cfg, apps: [], targets: [target] } as unknown as Inspect
      }
      if (args[0] === 'db' && args[1] === 'native-plan') {
        planCalls++
        if (planCalls === 1) {
          throw new FerryError('未知主机', { kind: 'unknown-host', addr: '10.0.0.1:22', fingerprint: 'SHA256:srcA' })
        }
        if (planCalls === 2) {
          throw new FerryError('需要密码', { kind: 'password-required', target: 'srv-a', account: 'password:root@10.0.0.1:22', env: 'FERRY_PW' })
        }
        return { method: 'pg_basebackup', sourceVersion: '16', tables: 0 }
      }
      throw new Error('unexpected: ' + args.join(' '))
    })

    try {
      const plan = await dbNativePlan(sshSrc, '', { worker, relay: true, scope: 'instance', threads: 4, directory: '/srv/clone' })
      expect(plan.method).toBe('pg_basebackup')
      expect(seenTrust).toEqual([{ config: 'D:/a/ferry.yaml', target: 'srv-a' }])
      expect(seenSecrets).toEqual([{ config: 'D:/a/ferry.yaml', target: 'srv-a' }])
      expect(planCalls).toBe(3)
    } finally {
      stopSecret()
      stopTrust()
    }
  })

  it('B224: 纯本地查询/备份子命令不置 dbOpened，真正连库的子命令才置 dbOpened', async () => {
    const conn = { id: 'c-local', name: 'MySQL', kind: 'mysql' as const, host: '127.0.0.1', port: 3306, user: 'root' }
    mock.call.mockResolvedValue({ items: [] })
    mock.ferry.mockReturnValue({
      done: Promise.resolve({ ok: true, data: { items: [] } }),
      kill: vi.fn().mockResolvedValue(undefined),
    })

    await dbCall(conn, 'queries', 'app')
    await dbCall(conn, 'query-load', 'app', { name: 'q1' })
    await dbCall(conn, 'query-save', 'app', { name: 'q1', sql: 'SELECT 1' })
    await dbCall(conn, 'query-rename', 'app', { old: 'q1', name: 'q2' })
    await dbCall(conn, 'query-delete', 'app', { name: 'q2' })
    await dbCall(conn, 'backups', 'app')
    await dbCall(conn, 'backup-delete', 'app', { name: 'b1.sql' })
    await dbRun(conn, 'queries', 'app', {}).done
    expect(dbOpened[conn.id]).toBeUndefined()

    await dbCall(conn, 'tables', 'app')
    expect(dbOpened[conn.id]).toBe(true)

    delete dbOpened[conn.id]
    await dbRun(conn, 'rows', 'app', { table: 'users' }).done
    expect(dbOpened[conn.id]).toBe(true)
  })
})
