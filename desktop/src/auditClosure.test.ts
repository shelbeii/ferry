import { describe, expect, it } from 'vitest'
import { dbGrantTargets, dbSqlGrantKeys, SameSqlGrantStore } from './mcpApprovals'
import { clearSessionCredential, consumeRunEnv, isLocalOnlyCommand, setOneShotCredential } from './ferry'
import { mergeRetries } from './requestQueue'
import { defaultSchemaOf } from './db'
import { commandTarget } from './commandContext'

describe('Re-audit closure regressions', () => {
  it('P0-15: dbGrantTargets fails closed on empty dbTargets or any blank db target', () => {
    const emptyTargets = {
      id: 'req-1',
      action: 'db-exec',
      session: 's1',
      db: 'fallback-db',
      dbKind: 'mysql',
      database: 'app',
      stmts: ['UPDATE t SET x = 1 WHERE id = 1'],
      dbTargets: [],
    }
    expect(dbGrantTargets(emptyTargets)).toEqual([])
    expect(dbSqlGrantKeys(emptyTargets)).toEqual([])

    const partialBlank = {
      ...emptyTargets,
      id: 'req-2',
      dbTargets: [
        { db: 'db1', database: 'app' },
        { db: '   ', database: 'app2' },
      ],
    }
    expect(dbGrantTargets(partialBlank)).toEqual([])
    const store = new SameSqlGrantStore()
    expect(store.grant(partialBlank)).toBe(false)
    expect(store.hasValid(partialBlank)).toBe(false)
  })

  it('P1-32: local-only commands do not steal oneShotEnv; SSH/terminal commands consume it once', async () => {
    const key = 'FERRY_MFA_TEST_CODE'
    clearSessionCredential(key)
    setOneShotCredential(key, '654321')

    expect(isLocalOnlyCommand(['task-history', 'list'])).toBe(true)
    expect(isLocalOnlyCommand(['db', 'list'])).toBe(true)
    expect(isLocalOnlyCommand(['db', 'remove', 'c1'])).toBe(true)
    expect(isLocalOnlyCommand(['inspect', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['-c', 'ferry.yaml', 'inspect'])).toBe(true)
    expect(isLocalOnlyCommand(['pool'])).toBe(true)
    expect(isLocalOnlyCommand(['forward', 'list', '--include-failed'])).toBe(true)
    expect(isLocalOnlyCommand(['forward', 'reach', 'prod'])).toBe(true)
    expect(isLocalOnlyCommand(['forward', 'save-account', 'prod'])).toBe(true)
    expect(isLocalOnlyCommand(['forward', 'forget-account', 'prod'])).toBe(true)
    expect(isLocalOnlyCommand(['update', 'check'])).toBe(true)
    expect(isLocalOnlyCommand(['secret', 'forget-session'])).toBe(true)
    expect(isLocalOnlyCommand(['software', 'templates'])).toBe(true)
    expect(isLocalOnlyCommand(['detect', '/tmp/proj'])).toBe(true)
    expect(isLocalOnlyCommand(['create', '/tmp/proj'])).toBe(true)
    expect(isLocalOnlyCommand(['disconnect', 'prod'])).toBe(true)
    expect(isLocalOnlyCommand(['probe', 'prepare', 'prod'])).toBe(true)
    expect(isLocalOnlyCommand(['runtime', 'use', 'jdk-21'])).toBe(true)
    expect(isLocalOnlyCommand(['terminal', 'prod'])).toBe(false)
    expect(isLocalOnlyCommand(['forward', 'prod', '8080'])).toBe(false)
    expect(isLocalOnlyCommand(['secret', 'set', '--sudo', '--verify', 'prod'])).toBe(false)

    // Local-only background calls must NOT attach or consume oneShotEnv
    for (const args of [
      ['task-history', 'list'],
      ['db', 'saved', 'list'],
      ['inspect', '-c', 'ferry.yaml'],
      ['pool'],
      ['forward', 'list'],
      ['forward', 'reach', 'prod'],
      ['update', 'check'],
      ['detect', '/tmp/proj'],
      ['disconnect', 'prod'],
      ['probe', 'prepare'],
      ['runtime', 'use', 'jdk-21'],
    ]) {
      expect(consumeRunEnv(args)[key]).toBeUndefined()
    }

    // Terminal retry consumes the one-shot MFA code exactly once
    const termEnv = consumeRunEnv(['terminal', 'prod'])
    expect(termEnv[key]).toBe('654321')

    // Subsequent SSH call sees empty oneShotEnv
    const nextEnv = consumeRunEnv(['status', 'prod'])
    expect(nextEnv[key]).toBeUndefined()

    // Merged concurrent retries (both sync and microtask-async db.ts:ask style) share MFA code, then clear after microtasks
    setOneShotCredential(key, '998877')
    const seen: (string | undefined)[] = []
    const r1 = { retry: () => { seen.push(consumeRunEnv(['status', 'prod'])[key]) } }
    const r2 = { retry: () => { void Promise.resolve().then(() => { seen.push(consumeRunEnv(['db', 'query', 'c1'])[key]) }) } }
    mergeRetries(r1, r2)
    r1.retry()
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
    expect(seen).toEqual(['998877', '998877'])
    expect(consumeRunEnv(['status', 'prod'])[key]).toBeUndefined()
    clearSessionCredential(key)
  })

  it('P2-50 & Batch 7: defaultSchemaOf handles lone/empty quotes and commandTarget handles port persist', () => {
    expect(defaultSchemaOf({ kind: 'dm', user: 'app_user' })).toBe('APP_USER')
    expect(defaultSchemaOf({ kind: 'dm', user: '"MixedUser"' })).toBe('MixedUser')
    expect(defaultSchemaOf({ kind: 'dm', user: '"' })).toBe('"')
    expect(defaultSchemaOf({ kind: 'dm', user: '""' })).toBe('""')
    expect(defaultSchemaOf({ kind: 'dm', user: '   ' })).toBe('SYSDBA')
    expect(defaultSchemaOf({ kind: 'dm', user: '' })).toBe('SYSDBA')
    expect(defaultSchemaOf({ kind: 'sqlserver', user: 'sa' })).toBe('dbo')
    expect(defaultSchemaOf({ kind: 'postgres', user: 'pg' })).toBe('public')
    expect(commandTarget(['port', 'persist', 'prod', '-c', 'ferry.yaml'])).toBe('prod')
  })
})
