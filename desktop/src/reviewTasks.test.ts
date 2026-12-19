import { expect, it } from 'vitest'
import type { Task } from './state'
import type { AppStatus, Inspect } from './ferry'
import { cancelEffect, diagnosticTargets, diagnosticText, importHistory, taskFailureMessage, taskOperation } from './taskPolicy'
import { authorizedTargets, beginSample, complete, configureCoverage, type Coverage } from './projectCoverage'
import { computeProjectHealth } from './overview'

it.each(['db import-csv', 'db import-sql', ''])('导入任务 %s 的排障预览隔离当前会话中的业务数据', operation => {
  const task = { title: operation ? '导入任务' : '导入 CSV 到 demo', operation, status: 'failed', error: 'SYNTHETIC_VALUE',
    lines: [{ kind: 'error', target: 'db', msg: 'COPY line 12: SYNTHETIC_VALUE' }],
    targetStates: [{ target: 'db', phase: 'failed', msg: 'SYNTHETIC_VALUE' }] } as Task
  const text = diagnosticText(task, 'db', l => l.msg ?? '')
  expect(text).not.toContain('SYNTHETIC_VALUE')
  expect(text).toContain('导入')
  expect(taskFailureMessage(task)).not.toContain('SYNTHETIC_VALUE')
  expect(JSON.stringify(importHistory(task))).not.toContain('SYNTHETIC_VALUE')
})

it('持久化保留 SQL 计数和 CSV 成功计数，不采纳伪装成计数的文本', () => {
  const sql = { operation: 'db import-sql', detail: { attempted: 8, failed: 2, lastSuccessfulStatement: 6 } } as unknown as Task
  expect(importHistory(sql)?.detail).toMatchObject(sql.detail!)
  const csv = { operation: 'db import-csv', status: 'ok', data: { readRows: 7, rows: 6, skipped: 1, mixed: true, raw: 'PRIVATE' },
    detail: { kind: 'csv-write', firstRow: 'PRIVATE', prompt: 'PRIVATE' } } as unknown as Task
  expect(importHistory(csv)?.data).toMatchObject({ readRows: 7, rows: 6, skipped: 1, mixed: true })
  expect(JSON.stringify(importHistory(csv))).not.toContain('PRIVATE')
})

it('按失败节点预览日志，灰度观察失败及中断时不猜第一台', () => {
  const t = { status: 'failed', target: 'a', lines: [
    { target: 'a', msg: 'node-a' }, { msg: 'mixed' }, { target: 'b', msg: 'node-b' },
  ], data: [{ target: 'a', release: '1' }, { target: 'b', release: '1', error: '灰度观察超时' }] } as Task
  expect(diagnosticTargets(t).options).toEqual(['b'])
  const text = diagnosticText(t, 'b', l => l.msg!)
  expect(text).toContain('灰度观察超时')
  expect(text).toContain('node-b')
  expect(text).not.toMatch(/node-a|mixed/)
  t.targetStates = [{ target: 'c', phase: 'failed' }]
  expect(diagnosticTargets(t).options).toEqual(['c', 'b'])
  t.status = 'interrupted'
  expect(diagnosticTargets(t).unknown).toBe(true)
})

it.each([['db import-sql', '事务'], ['db import-csv', '批次'], ['files download', '文件清单'], ['deploy', '部署历史']])('取消 %s 后明确核对内容', (op, message) => {
  const operation = taskOperation(op.split(' '))
  expect(cancelEffect({ operation, status: 'failed', cancelled: true })).toContain(message)
  expect(cancelEffect({ operation, status: 'running', canceling: true })).toContain('正在中止')
})

it('只刷新已读目标，局部、失败、已过期、换机或清空都不能判定全量正常', () => {
  const path = '/sample'
  const inspect = (hosts: string[]) => ({ targets: hosts.map((host, i) => ({ name: String(i), host })), apps: [] } as unknown as Inspect)
  const summary: Record<string, Coverage> = { [path]: configureCoverage(path, inspect(['a', 'b'])) }
  const rows = [{ active: 'active' }] as AppStatus[]
  const health = (now?: number) => computeProjectHealth([{ path }], summary, now).state
  beginSample(path, '0', summary)(rows)
  expect(authorizedTargets(path)).toEqual(['0'])
  expect(health()).toBe('unknown')
  beginSample(path, '1', summary)()
  expect(summary[path].failed).toBe(1)
  expect(health()).toBe('unknown')
  beginSample(path, '1', summary)(rows)
  expect(health()).toBe('healthy')
  expect(health(Date.now() + 310_000)).toBe('unknown')
  const stale = beginSample(path, '0', summary)
  summary[path] = configureCoverage(path, inspect(['new']))
  expect(stale(rows)).toBe(false)
  expect(complete(summary[path], Date.now())).toBe(false)
  expect(authorizedTargets(path)).toEqual([])
  summary[path] = configureCoverage(path, inspect([]))
  expect(health()).toBe('unknown')
})
