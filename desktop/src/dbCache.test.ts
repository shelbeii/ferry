import { describe, expect, it, vi } from 'vitest'
import { createTableCache, type DbConn, type DbTable } from './db'

const connA: DbConn = { id: 'c1', name: 'pg', kind: 'postgres', host: '127.0.0.1', port: 5432, user: 'postgres' }
const connB: DbConn = { id: 'c2', name: 'my', kind: 'mysql', host: '127.0.0.1', port: 3306, user: 'root' }

const basicTables: DbTable[] = [{ schema: 'public', name: 'users', type: 'table', rows: 500000 }]
const detailTables: DbTable[] = [{ schema: 'public', name: 'users', type: 'table', rows: 500000, dataLen: 1024, indexLen: 512 }]

describe('createTableCache', () => {
  it('deduplicates concurrent in-flight requests and shares detail results with basic callers', async () => {
    let resolveFetch!: (v: DbTable[]) => void
    const fetcher = vi.fn(() => new Promise<DbTable[]>((r) => { resolveFetch = r }))
    const cache = createTableCache(fetcher, 30_000, () => 1000)

    const p1 = cache.fetch(connA, 'app', { detail: true })
    const p2 = cache.fetch(connA, 'app', { detail: false })
    const p3 = cache.fetch(connA, 'app', { detail: true })
    expect(fetcher).toHaveBeenCalledTimes(1)

    resolveFetch(detailTables)
    const [r1, r2, r3] = await Promise.all([p1, p2, p3])
    expect(r1).toBe(detailTables)
    expect(r2).toBe(detailTables)
    expect(r3).toBe(detailTables)
    expect(cache.getRows('c1', 'app', 'public', 'users')).toBe(500000)

    // Within TTL, cached result is served without re-fetching
    const r4 = await cache.fetch(connA, 'app', { detail: true })
    expect(r4).toBe(detailTables)
    expect(fetcher).toHaveBeenCalledTimes(1)
  })

  it('upgrades basic cache to detail when requested, expires after TTL, and respects force/invalidate', async () => {
    let now = 1000
    const fetcher = vi.fn(async (_c: DbConn, _db: string, detail: boolean) => (detail ? detailTables : basicTables))
    const cache = createTableCache(fetcher, 30_000, () => now)

    expect(await cache.fetch(connA, 'app', { detail: false })).toBe(basicTables)
    expect(fetcher).toHaveBeenCalledTimes(1)

    // Requesting detail upgrades
    expect(await cache.fetch(connA, 'app', { detail: true })).toBe(detailTables)
    expect(fetcher).toHaveBeenCalledTimes(2)

    // Still cached for both basic and detail
    expect(await cache.fetch(connA, 'app', { detail: false })).toBe(detailTables)
    expect(fetcher).toHaveBeenCalledTimes(2)

    // TTL expires
    now += 31_000
    expect(await cache.fetch(connA, 'app', { detail: true })).toBe(detailTables)
    expect(fetcher).toHaveBeenCalledTimes(3)

    // Force bypasses cache
    expect(await cache.fetch(connA, 'app', { detail: true, force: true })).toBe(detailTables)
    expect(fetcher).toHaveBeenCalledTimes(4)

    // Invalidate specific db vs connection
    await cache.fetch(connB, 'shop', { detail: true })
    expect(fetcher).toHaveBeenCalledTimes(5)
    cache.invalidate('c1', 'app')
    await cache.fetch(connB, 'shop', { detail: true })
    expect(fetcher).toHaveBeenCalledTimes(5)
    await cache.fetch(connA, 'app', { detail: true })
    expect(fetcher).toHaveBeenCalledTimes(6)
  })

  it('does not cache rejected fetches', async () => {
    let fail = true
    const fetcher = vi.fn(async () => {
      if (fail) throw new Error('boom')
      return detailTables
    })
    const cache = createTableCache(fetcher)
    await expect(cache.fetch(connA, 'app', { detail: true })).rejects.toThrow('boom')
    fail = false
    expect(await cache.fetch(connA, 'app', { detail: true })).toBe(detailTables)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })
})
