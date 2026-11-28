import { describe, expect, it } from 'vitest'
import { buildDisplayEntries, formatDuration, type ToolLikeItem } from './aiGrouping'

describe('AI 只读工具折叠分组', () => {
  const ro = (id: string, durationMs = 200): ToolLikeItem => ({
    kind: 'tool',
    call: { id, name: 'app_status' },
    done: true,
    durationMs,
  })

  it('2 个及以上连续已完成无报错只读工具折叠为过程摘要组并累计耗时', () => {
    const items: ToolLikeItem[] = [
      { kind: 'user' },
      ro('c1', 300),
      ro('c2', 500),
      ro('c3', 200),
      { kind: 'text' },
    ]
    const entries = buildDisplayEntries(items)
    expect(entries).toHaveLength(3)
    expect(entries[0].kind).toBe('item')
    expect(entries[1].kind).toBe('tool-group')
    if (entries[1].kind === 'tool-group') {
      expect(entries[1].items).toHaveLength(3)
      expect(entries[1].totalMs).toBe(1000)
    }
    expect(entries[2].kind).toBe('item')
  })

  it('单个只读工具、执行中、报错或需要确认的改动工具保持独立展示', () => {
    const items: ToolLikeItem[] = [
      ro('single', 100),
      { kind: 'tool', call: { id: 'err', name: 'app_logs' }, done: true, isError: true },
      ro('r1', 100),
      ro('r2', 150),
      { kind: 'tool', call: { id: 'chg', name: 'app_control' }, done: true, approval: { title: '重启' }, decision: 'approve' },
      { kind: 'tool', call: { id: 'run', name: 'server_info' }, done: false },
    ]
    const entries = buildDisplayEntries(items)
    expect(entries.map((e) => e.kind)).toEqual(['item', 'item', 'tool-group', 'item', 'item'])
  })

  it('耗时格式化清晰可读', () => {
    expect(formatDuration(undefined)).toBe('')
    expect(formatDuration(45)).toBe('45ms')
    expect(formatDuration(1850)).toBe('1.9s')
    expect(formatDuration(75_000)).toBe('1m 15s')
    expect(formatDuration(120_000)).toBe('2m')
  })
})
