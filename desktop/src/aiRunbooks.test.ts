import { describe, expect, it, beforeEach } from 'vitest'
import { buildLogAiPrompt, filterLogLines, loadAiRunbooks, saveAiRunbooks } from './aiRunbooks'

describe('aiRunbooks & log helpers', () => {
  const store = new Map<string, string>()

  beforeEach(() => {
    store.clear()
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => { store.set(k, v) },
        removeItem: (k: string) => { store.delete(k) },
      },
    })
  })

  it('saves and loads valid runbooks while filtering corrupted entries', () => {
    saveAiRunbooks([
      { id: '1', title: '巡检', prompt: '检查磁盘和内存' },
      { id: '2', title: '查 502', prompt: '查看 nginx 与后端日志' },
    ])
    expect(loadAiRunbooks()).toHaveLength(2)
    store.set('ferry.ai.runbooks.v1', JSON.stringify([{ id: '1', title: 'ok', prompt: 'p' }, { bad: true }]))
    expect(loadAiRunbooks()).toEqual([{ id: '1', title: 'ok', prompt: 'p' }])
  })

  it('filters log lines by level and quick keyword', () => {
    const lines = [
      '2026-12-01 INFO server started',
      '2026-12-01 WARN slow query 800ms',
      '2026-12-01 ERROR connection refused to db',
      'java.lang.OutOfMemoryError: heap space',
    ]
    expect(filterLogLines(lines, 'all', '')).toHaveLength(4)
    expect(filterLogLines(lines, 'warn', '')).toHaveLength(2)
    expect(filterLogLines(lines, 'error', '')).toHaveLength(2)
    expect(filterLogLines(lines, 'error', 'REFUSED')).toEqual(['2026-12-01 ERROR connection refused to db'])
  })

  it('builds AI log prompt with compose service and bounded size', () => {
    const big = Array.from({ length: 200 }, (_, i) => `line-${i}-${'x'.repeat(80)}`)
    const prompt = buildLogAiPrompt('shop', 'worker', '服务输出', big)
    expect(prompt).toContain('应用 shop（Compose 服务 worker）')
    expect(prompt).toContain('line-199')
    expect(prompt).not.toContain('line-0-')
    expect(prompt.length).toBeLessThan(11000)
  })
})
