import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { clearQueryHistory, closeQueryHistory, queryHistory, queryTabsKey, recordQuery, removeQueryHistory, setDrafts, setHistoryPolicy, sweepQueryHistory } from './dbQueryHistory'

const data = new Map<string, string>()
beforeEach(() => {
  data.clear()
  vi.stubGlobal('localStorage', {
    get length() { return data.size },
    key: (i: number) => [...data.keys()][i] ?? null,
    getItem: (key: string) => data.get(key) ?? null,
    setItem: (key: string, value: string) => data.set(key, value),
    removeItem: (key: string) => data.delete(key),
  })
  vi.useFakeTimers()
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

const entry = (sql = "SELECT 'secret'", db = 'A') => ({ sql, db, ok: true, at: Date.now(), ms: 10 })
const day = 86400000

describe('查询历史和标签草稿', () => {
  it('默认只在会话内共享，断开后清除，关闭记录后不写入', () => {
    const a = queryHistory('a')
    const b = queryHistory('b')
    expect(a.drafts).toBe(false)
    recordQuery(a, a.revision, entry())
    expect(queryHistory('a').entries).toHaveLength(1)
    expect(b.entries).toHaveLength(0)
    expect(data.size).toBe(0)
    closeQueryHistory('a')
    expect(a.entries).toEqual([])
    setHistoryPolicy(a, 'off')
    recordQuery(a, a.revision, entry())
    expect(a.entries).toEqual([])
    expect(data.has('ferry.db.history.a')).toBe(false)
  })

  it('按天保留，过期边界、缩短期限与回到仅会话时都删除本机副本', () => {
    const s = queryHistory('ttl')
    setHistoryPolicy(s, '7')
    recordQuery(s, s.revision, entry())
    closeQueryHistory('ttl')
    expect(data.get('ferry.db.history.ttl')).toContain('secret')
    vi.advanceTimersByTime(day * 2)
    recordQuery(s, s.revision, entry('SELECT 2'))
    setHistoryPolicy(s, '1')
    expect(data.get('ferry.db.history.ttl')).not.toContain('secret')
    vi.advanceTimersByTime(day)
    sweepQueryHistory()
    expect(s.entries).toEqual([])
    expect(data.has('ferry.db.history.ttl')).toBe(false)
    recordQuery(s, s.revision, entry())
    setHistoryPolicy(s, 'session')
    expect(data.has('ferry.db.history.ttl')).toBe(false)
    expect(s.entries).toHaveLength(1)
  })

  it('启动时迁移旧版明文，清理过期、损坏和未打开的历史', () => {
    data.set('ferry.db.history.legacy', JSON.stringify([entry()]))
    data.set('ferry.db.history.corrupt', 'broken-secret')
    data.set('ferry.db.retention.expired', '30')
    data.set('ferry.db.history.expired', JSON.stringify([entry()]))
    vi.advanceTimersByTime(day * 30)
    sweepQueryHistory()
    expect(queryHistory('legacy').entries).toHaveLength(1)
    expect(queryHistory('expired').entries).toHaveLength(0)
    expect([...data.keys()]).toEqual(['ferry.db.retention.expired'])
  })

  it('清空、删除连接和关闭草稿不会波及其他连接，旧请求不能补写', () => {
    const s = queryHistory('clean')
    setHistoryPolicy(s, '30')
    setDrafts(s, true)
    data.set(queryTabsKey, JSON.stringify([{ conn: 'clean', sql: 'draft-secret' }, { conn: 'other', sql: 'SELECT 1' }]))
    recordQuery(s, s.revision, entry())
    const old = s.revision
    clearQueryHistory(s)
    recordQuery(s, old, entry())
    expect(s.entries).toEqual([])
    expect(data.get(queryTabsKey)).toContain('draft-secret')
    setDrafts(s, false)
    expect(data.get(queryTabsKey)).not.toContain('draft-secret')
    recordQuery(s, s.revision, entry())
    removeQueryHistory('clean')
    recordQuery(s, s.revision, entry())
    expect([...data.keys()]).toEqual([queryTabsKey])
    expect(data.get(queryTabsKey)).toContain('other')
    expect(queryHistory('clean').policy).toBe('session')
  })

  it('仅在同库内去重，每个连接最多 200 条', () => {
    const s = queryHistory('limit')
    for (let i = 0; i <= 200; i++) recordQuery(s, s.revision, entry('SELECT ' + i))
    recordQuery(s, s.revision, entry('SELECT 200', 'B'))
    recordQuery(s, s.revision, entry('SELECT 200', 'B'))
    expect(s.entries).toHaveLength(200)
    expect(s.entries[0].db).toBe('B')
    expect(s.entries[1].db).toBe('A')
    expect(s.entries.at(-1)?.sql).toBe('SELECT 2')
  })
})
