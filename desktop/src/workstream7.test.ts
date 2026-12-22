import { describe, expect, it } from 'vitest'
import { computeProjectHealth } from './overview'
import { beginSample, configureCoverage, isTargetDisconnected, markTargetDisconnected, type Coverage } from './projectCoverage'
import { diagnosticTargets, diagnosticText, importHistory, importKind, taskFailureMessage } from './taskPolicy'
import type { AppStatus, Inspect } from './ferry'
import type { Task } from './state'

function makeTask(partial: Partial<Task>): Task {
  return {
    id: 1,
    hid: 'ws7-task-01',
    title: '测试任务',
    status: 'failed',
    lines: [],
    startedAt: 1000,
    lastAt: 2000,
    endedAt: 2000,
    ...partial,
  }
}

describe('Workstream 7 — Desktop 脱敏、多机诊断与总览健康回归', () => {
  it('MCP db-exec 在线审批与历史标题兜底均严格脱敏，仅保留安全计数', () => {
    const batch = makeTask({
      title: '批量改数据库（Cursor 请求）',
      operation: 'mcp db-exec',
      error: 'pq: duplicate key (secret_email=bob@corp.local)',
      data: [
        { ok: true, sql: 'UPDATE t SET pwd="s1"' },
        { ok: false, sql: 'DELETE FROM secret_table', error: 'fk_secret' },
        { skipped: true, sql: 'INSERT INTO secret_table VALUES (1)' },
      ],
    })
    const saved = importHistory(batch)
    expect(saved).toEqual({ data: { total: 3, succeeded: 1, failed: 1, skipped: 1 } })
    expect(JSON.stringify(saved)).not.toContain('secret')
    expect(taskFailureMessage(batch)).not.toContain('bob@corp.local')
    expect(diagnosticText(batch, 'prod', l => l.msg ?? '')).toContain('已隐藏原始 SQL 和驱动报错')

    const legacy = makeTask({
      title: 'MCP 改数据库（Claude 请求）',
      operation: undefined,
      data: { ok: false, statements: 2, sql: 'DROP TABLE secret_x', error: 'raw_err' },
    })
    expect(importHistory(legacy)).toEqual({ data: { ok: false, statements: 2 } })
    expect(taskFailureMessage(legacy)).toContain('数据库写操作失败')
  })

  it('db migrate-run 与 db native-run 匹配真实结构与旧标题兜底，并保留 detail.migration', () => {
    expect(importKind({ operation: 'import-sql' })).toBe('SQL')

    const mig = makeTask({
      title: '迁移数据库 · prod → staging',
      operation: undefined,
      data: {
        phase: '复制数据',
        rows: 100,
        created: [{ schema: 'public', name: 'orders', raw: 'DROP_ME' }],
        skipped: [{ schema: 'public', name: 'users' }],
        secret: 'LEAK',
      },
      detail: {
        kind: 'migration-failed',
        raw: 'LEAK_DETAIL',
        migration: {
          phase: '建表',
          rows: 0,
          skipped: [{ schema: 'public', name: 'users' }],
        },
      } as unknown as Task['detail'],
    })
    const savedMig = importHistory(mig)
    expect(savedMig).toEqual({
      data: {
        phase: '复制数据',
        rows: 100,
        created: [{ schema: 'public', name: 'orders' }],
        completed: undefined,
        skipped: [{ schema: 'public', name: 'users' }],
      },
      detail: {
        migration: {
          phase: '建表',
          rows: 0,
          created: undefined,
          completed: undefined,
          skipped: [{ schema: 'public', name: 'users' }],
        },
      },
    })
    expect(JSON.stringify(savedMig)).not.toContain('LEAK')
    expect(JSON.stringify(savedMig)).not.toContain('DROP_ME')

    const native = makeTask({
      title: '服务器端迁移数据库 · prod',
      operation: undefined,
      status: 'ok',
      data: { method: 'pg_dump', tables: 8, elapsedMs: 1200, warnings: ['secret_warning'] },
    })
    const savedNative = importHistory(native)
    expect(savedNative).toEqual({ data: { method: 'pg_dump', tables: 8, elapsedMs: 1200 } })
    expect(JSON.stringify(savedNative)).not.toContain('secret_warning')
  })

  it('diagnosticTargets 识别结构化 error 行归属与旧版无 target 字段的多机前缀日志', () => {
    const structured = makeTask({
      targetStates: [{ target: 'node-a', phase: 'ok' }],
      lines: [
        { kind: 'info', target: 'node-a', msg: 'node-a：完成' },
        { kind: 'error', target: 'node-b', msg: 'node-b：上传失败' },
      ],
    })
    expect(diagnosticTargets(structured)).toEqual({ options: ['node-b'], unknown: false, multi: true })

    const legacyMulti = makeTask({
      target: 'web-1,web-2',
      lines: [
        { kind: 'info', msg: 'web-1：已就绪' },
        { kind: 'error', msg: 'web-2：启动超时' },
      ],
    })
    const legacyDiag = diagnosticTargets(legacyMulti)
    expect(legacyDiag.multi).toBe(true)
    expect(legacyDiag.options).toEqual(['web-2'])
  })

  it('总览健康在存在已知降级实例时即使另有未检项目也呈 degraded，且手动断连立即标为已断开', () => {
    const p1 = '/a/ferry.yaml'
    const p2 = '/b/ferry.yaml'
    const inspect = (name: string) => ({ targets: [{ name, host: '1.1.1.1' }], apps: [{ name: 'api' }] } as unknown as Inspect)
    const summary: Record<string, Coverage> = {
      [p1]: configureCoverage(p1, inspect('t1')),
      [p2]: configureCoverage(p2, inspect('t2')),
    }
    // p1 已知有 1/2 降级，p2 尚未探测
    beginSample(p1, 't1', summary)([{ active: 'active' }, { active: 'failed' }] as AppStatus[])
    const h = computeProjectHealth([{ path: p1 }, { path: p2 }], summary)
    expect(h).toMatchObject({ state: 'degraded', partial: true, up: 1, total: 2 })

    // 手动断开 t1 后立即标为已断开
    markTargetDisconnected(p1, 't1', summary)
    expect(isTargetDisconnected(p1, 't1')).toBe(true)
    expect(summary[p1].disconnected).toBe(1)
  })
})
