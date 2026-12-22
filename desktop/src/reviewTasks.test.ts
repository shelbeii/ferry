import { expect, it, vi } from 'vitest'
import { effectScope, nextTick, reactive } from 'vue'
import type { Task } from './state'
import type { AppStatus, Inspect } from './ferry'
import { sqlImportSummary, progressPercent, cancelEffect, diagnosticTargets, diagnosticText, importHistory, taskFailureMessage, taskOperation } from './taskPolicy'
import { authorizedTargets, beginSample, complete, configureCoverage, coverageLabel, useCoverageClock, type Coverage } from './projectCoverage'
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

it.each(['interrupted', 'cancelled'])('多机 %s 可选失败与未决目标，历史前缀兼容且不会混入其他目标', mode => {
  const t = { status: mode === 'interrupted' ? mode : 'failed', cancelled: mode === 'cancelled', target: 'a',
    targetStates: [{ target: 'a', phase: 'ok' }, { target: 'b', phase: 'failed' }, { target: 'b2', phase: 'switching' }],
    lines: [
      ...['step', 'warn', 'info', 'error'].map(kind => ({ kind, msg: 'b：历史' + kind })),
      { kind: 'event', target: 'b', msg: '本机事件' }, { kind: 'error', msg: 'b2：别台' },
      { kind: 'error', target: 'a', msg: 'b：结构归属优先' }, { kind: 'info', msg: '跨机 b：汇总' },
    ],
  } as Task
  expect(diagnosticTargets(t)).toEqual({ options: ['b', 'b2'], unknown: true, multi: true })
  const msg = diagnosticText(t, 'b', line => line.msg!)
  for (const kind of ['step', 'warn', 'info', 'error']) expect(msg).toContain('历史' + kind)
  expect(msg).toContain('本机事件')
  expect(msg).not.toMatch(/别台|结构归属优先|汇总/)
})

it('缺少阶段和报告的历史部署可从事件识别多机并隔离未归属的行', () => {
  const t = { operation: 'deploy', status: 'interrupted', target: 'a', lines: [
    { kind: 'event', target: 'b', msg: '其他节点事件' },
    { kind: 'error', msg: 'b：其他节点错误' }, { kind: 'info', msg: '全局信息' },
    { kind: 'step', msg: 'a：预检' },
  ] } as Task
  expect(diagnosticTargets(t)).toEqual({ options: ['a', 'b'], unknown: true, multi: true })
  const text = diagnosticText(t, 'a', line => line.msg!)
  expect(text).toContain('a：预检')
  expect(text).not.toMatch(/其他节点|全局信息/)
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

it('窄侧栏优先显示过期和断连，按最早过期时间更新且清理旧计时器', async () => {
  vi.useFakeTimers()
  const scope = effectScope()
  try {
    const data = reactive<Record<string, Coverage>>({})
    const now = scope.run(() => useCoverageClock(data))!
    expect(vi.getTimerCount()).toBe(0)
    data.a = { checked: 1, expected: 1, total: 3, up: 3, failed: 0, at: Date.now() }
    data.b = { ...data.a, at: data.a.at - 60_000 }
    await nextTick()
    expect(vi.getTimerCount()).toBe(1)
    await vi.advanceTimersByTimeAsync(240_001)
    expect(coverageLabel(data.b, now.value)).toMatch(/^已过期/)
    expect(complete(data.a, now.value)).toBe(true)
    data.b = { ...data.a, at: Date.now(), disconnected: 1 }
    await nextTick()
    expect(coverageLabel(data.b, now.value)).toMatch(/^1 台已断开/)
    expect(complete(data.b, now.value)).toBe(false)
    await vi.advanceTimersByTimeAsync(60_000)
    expect(complete(data.a, now.value)).toBe(false)
    expect(vi.getTimerCount()).toBe(1)
    scope.stop()
    expect(vi.getTimerCount()).toBe(0)
  } finally {
    scope.stop()
    vi.useRealTimers()
  }
})

it('只刷新已读目标，局部、失败、已过期、换机或清空都不能判定全量正常', () => {
  const path = '/sample'
  const inspect = (hosts: string[]) => ({ targets: hosts.map((host, i) => ({ name: String(i), host })), apps: [] } as unknown as Inspect)
  const summary: Record<string, Coverage> = { [path]: configureCoverage(path, inspect(['a', 'b'])) }
  const rows = [{ active: 'active' }] as AppStatus[]
  const health = (now?: number) => computeProjectHealth([{ path }], summary, now).state
  expect(computeProjectHealth([{ path }], summary).detected).toBe(0)
  beginSample(path, '0', summary)()
  expect(computeProjectHealth([{ path }], summary)).toMatchObject({ detected: 1, state: 'unknown' })
  beginSample(path, '0', summary)(rows)
  expect(authorizedTargets(path)).toEqual(['0'])
  expect(health()).toBe('unknown')
  beginSample(path, '1', summary)()
  expect(summary[path].failed).toBe(1)
  expect(health()).toBe('unknown')
  beginSample(path, '1', summary)(rows)
  expect(health()).toBe('healthy')
  expect(health(Date.now() + 310_000)).toBe('unknown')
  expect(coverageLabel(summary[path], Date.now() + 310_000)).toContain('已过期')
  expect(complete(summary[path], Date.now() + 310_000)).toBe(false)
  beginSample(path, '1', summary)(null)
  expect(coverageLabel(summary[path])).toContain('1 台已断开')
  expect(health()).toBe('unknown')
  beginSample(path, '1', summary)(rows)
  expect(health()).toBe('healthy')
  const stale = beginSample(path, '0', summary)
  summary[path] = configureCoverage(path, inspect(['new']))
  expect(stale(rows)).toBe(false)
  expect(complete(summary[path], Date.now())).toBe(false)
  expect(authorizedTargets(path)).toEqual([])
  summary[path] = configureCoverage(path, inspect([]))
  expect(health()).toBe('unknown')
})

it('SQL 任务区分最后成功返回与实际提交，历史仅保留安全分类和有效编号', () => {
  const sql = (detail: unknown, data?: unknown) => ({ operation: 'db import-sql', status: 'failed', detail, data } as Task)
  const t = sql({ stopReason: 'copy-end', attempted: 5, failed: 1, lastSuccessfulStatement: 4, raw: 'PRIVATE' })
  const saved = importHistory(t)!
  expect(JSON.stringify(saved)).not.toContain('PRIVATE')
  expect(sqlImportSummary(sql(saved.detail))).toContain('COPY 数据缺少结束标记 \\.')
  expect(sqlImportSummary(sql(saved.detail))).toContain('第 4 条语句')
  expect(sqlImportSummary(sql(undefined, { lastSuccessfulStatement: 6 }))).toContain('第 6 条语句')
  for (const stopReason of ['PRIVATE', 'constructor', '__proto__']) {
    const invalid = sql({ stopReason, lastSuccessfulStatement: 'PRIVATE' })
    expect(sqlImportSummary(invalid)).toBe('')
    expect(JSON.stringify(importHistory(invalid))).not.toContain(stopReason)
  }
  expect(sqlImportSummary(sql({ lastSuccessfulStatement: 0 }))).toBe('')
})

it('压缩 SQL 的旧进度和异常帧保持在合法百分比范围', () => {
  expect(progressPercent(10000, 74)).toBe(100)
  expect(progressPercent(10000, 0)).toBe(0)
  expect(progressPercent(-2, 74)).toBe(0)
  expect(progressPercent(13, 50)).toBe(26)
})
