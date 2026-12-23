import { describe, expect, it } from 'vitest'
import {
  canAutoApproveSameSql,
  dbGrantTargets,
  dbSqlGrantKeys,
  dbSqlSignature,
  dbTargetKey,
  dbTargetLabel,
  filterBatchRequest,
  isMultiTargetDbReq,
  normalizeDbStmts,
  peerTargetLabel,
  SAME_SQL_GRANT_TTL_MS,
  SameSqlGrantStore,
  sameSqlPeers,
  targetDisplayOf,
  type McpDbApprovalLike,
} from './mcpApprovals'

function dbReq(overrides: Partial<McpDbApprovalLike> = {}): McpDbApprovalLike {
  return {
    id: 'req-1',
    action: 'db-exec',
    session: 'sess-a',
    db: 'db-1',
    dbName: '订单库-1',
    dbKind: 'mysql',
    database: 'orders',
    target: 'srv-1',
    stmts: ['UPDATE orders SET status = 1 WHERE id = 10'],
    ...overrides,
  }
}

describe('MCP 改数据库辅助逻辑（方案 1 + 2a + 2b）', () => {
  it('规范化 SQL 与 Redis 命令时仅去首尾空白/末尾分号，严格区分字面量', () => {
    expect(normalizeDbStmts('mysql', ['  UPDATE t SET a = 1 WHERE id = 1;  '])).toBe('UPDATE t SET a = 1 WHERE id = 1')
    expect(normalizeDbStmts('mysql', ['UPDATE t SET a = 1 WHERE id = 1'])).toBe('UPDATE t SET a = 1 WHERE id = 1')
    expect(normalizeDbStmts('mysql', ['UPDATE t SET a = 1 WHERE id = 2'])).not.toBe(
      normalizeDbStmts('mysql', ['UPDATE t SET a = 1 WHERE id = 1']),
    )
    // Redis 命令保留分号，仅去首尾空白
    expect(normalizeDbStmts('redis', ['  SET k "a;"  ', ''])).toBe('SET k "a;"')
  })

  it('签名严格隔离会话、数据库类型与语句内容', () => {
    const base = dbReq()
    expect(dbSqlSignature(base)).toBe(dbSqlSignature(dbReq({ id: 'req-2', db: 'db-2', stmts: ['  UPDATE orders SET status = 1 WHERE id = 10; '] })))
    expect(dbSqlSignature(base)).not.toBe(dbSqlSignature(dbReq({ session: 'sess-b' })))
    expect(dbSqlSignature(base)).not.toBe(dbSqlSignature(dbReq({ dbKind: 'postgres' })))
    expect(dbSqlSignature(base)).not.toBe(dbSqlSignature(dbReq({ stmts: ['UPDATE orders SET status = 2 WHERE id = 10'] })))
    expect(dbSqlSignature(dbReq({ action: 'deploy' }))).toBe('')
    expect(dbSqlSignature(dbReq({ session: '' }))).toBe('')
  })

  it('方案 2a：合并队列里同会话、同类型、同 SQL 且同风险等级的单库请求', () => {
    const r1 = dbReq({ id: '1', db: 'db-1', dbName: '库1' })
    const r2 = dbReq({ id: '2', db: 'db-2', dbName: '库2', stmts: ['  UPDATE orders SET status = 1 WHERE id = 10;'] })
    const diffSql = dbReq({ id: '3', db: 'db-3', stmts: ['UPDATE orders SET status = 9 WHERE id = 10'] })
    const diffSess = dbReq({ id: '4', db: 'db-4', session: 'sess-other' })
    const diffKind = dbReq({ id: '5', db: 'db-5', dbKind: 'postgres' })
    const dangerReq = dbReq({ id: '6', db: 'db-6', danger: '没写 WHERE' })
    const batchReq = dbReq({
      id: '7',
      dbTargets: [
        { db: 'db-a', dbName: 'A' },
        { db: 'db-b', dbName: 'B' },
      ],
    })
    const deployReq = dbReq({ id: '8', action: 'deploy' })

    const peers = sameSqlPeers(r1, [r1, r2, diffSql, diffSess, diffKind, dangerReq, batchReq, deployReq])
    expect(peers.map((p) => p.id)).toEqual(['1', '2'])

    // 同为同一危险原因时可以显式在弹窗里展示并合并同意（不混入非高危请求）
    const d1 = dbReq({ id: 'd1', db: 'db-1', danger: '没写 WHERE', stmts: ['UPDATE orders SET status = 1'] })
    const d2 = dbReq({ id: 'd2', db: 'db-2', danger: '没写 WHERE', stmts: ['UPDATE orders SET status = 1'] })
    const d3 = dbReq({ id: 'd3', db: 'db-3', danger: 'DROP TABLE', stmts: ['UPDATE orders SET status = 1'] })
    expect(sameSqlPeers(d1, [d1, d2, d3, r1]).map((p) => p.id)).toEqual(['d1', 'd2'])

    // 本身已经是多库批量请求时不再二次合并
    expect(isMultiTargetDbReq(batchReq)).toBe(true)
    expect(sameSqlPeers(batchReq, [batchReq, r1]).map((p) => p.id)).toEqual(['7'])
  })

  it('方案 2b：5 分钟内同会话仅对已批准目标库自动放行，严格拒绝跨库、高危、超时与跨会话', () => {
    const store = new SameSqlGrantStore(SAME_SQL_GRANT_TTL_MS)
    const t0 = 1_700_000_000_000
    const safe1 = dbReq({ id: '1', db: 'db-1', database: 'orders' })
    const safe1SameTarget = dbReq({ id: '2', db: 'db-1', database: 'ORDERS', stmts: ['UPDATE orders SET status = 1 WHERE id = 10;'] })
    const otherConn = dbReq({ id: '2b', db: 'db-prod', database: 'orders', stmts: ['UPDATE orders SET status = 1 WHERE id = 10;'] })
    const otherDatabase = dbReq({ id: '2c', db: 'db-1', database: 'billing', stmts: ['UPDATE orders SET status = 1 WHERE id = 10;'] })
    const dangerous = dbReq({ id: '3', db: 'db-1', danger: 'DELETE 没写 WHERE' })

    // 高危请求与缺少目标库的请求永远不允许授权，也不允许命中放行
    expect(canAutoApproveSameSql(safe1)).toBe(true)
    expect(canAutoApproveSameSql(dangerous)).toBe(false)
    expect(canAutoApproveSameSql(dbReq({ db: '' }))).toBe(false)
    expect(store.grant(dangerous, t0)).toBe(false)
    expect(store.activeCount(t0)).toBe(0)

    // 登记非高危授权（绑定 db-1 / orders）
    expect(dbGrantTargets(safe1)).toEqual([{ db: 'db-1', database: 'orders' }])
    expect(dbSqlGrantKeys(safe1)).toHaveLength(1)
    expect(store.grant(safe1, t0)).toBe(true)
    expect(store.activeCount(t0)).toBe(1)

    // 5 分钟内相同会话、相同目标库、相同 SQL 命中（库名大小写归一）
    expect(store.hasValid(safe1SameTarget, t0 + 60_000)).toBe(true)
    // 跨连接（如测试库 -> 生产库）或跨库绝不自动放行（P0-15）
    expect(store.hasValid(otherConn, t0 + 60_000)).toBe(false)
    expect(store.hasValid(otherDatabase, t0 + 60_000)).toBe(false)
    // 高危请求即便同库同 SQL 也绝不放行
    expect(store.hasValid(dangerous, t0 + 60_000)).toBe(false)
    // 不同 SQL、不同会话、不同类型均不放行
    expect(store.hasValid(dbReq({ stmts: ['UPDATE orders SET status = 2 WHERE id = 10'] }), t0 + 1000)).toBe(false)
    expect(store.hasValid(dbReq({ session: 'sess-b' }), t0 + 1000)).toBe(false)
    expect(store.hasValid(dbReq({ dbKind: 'postgres' }), t0 + 1000)).toBe(false)

    // 批量请求只授权勾选子集，若后续批量包含未授权目标则整体拒绝自动放行
    const batchApproved = dbReq({
      id: 'b1',
      dbTargets: [
        { db: 'c1', database: 'app' },
        { db: 'c2', database: 'app' },
      ],
    })
    const batchSuperset = dbReq({
      id: 'b2',
      dbTargets: [
        { db: 'c1', database: 'app' },
        { db: 'c3', database: 'app' },
      ],
    })
    expect(store.grant(batchApproved, t0)).toBe(true)
    expect(store.hasValid(dbReq({ db: 'c1', database: 'app' }), t0 + 1000)).toBe(true)
    expect(store.hasValid(batchApproved, t0 + 1000)).toBe(true)
    expect(store.hasValid(batchSuperset, t0 + 1000)).toBe(false)

    // 超过 5 分钟自动失效
    expect(store.hasValid(safe1SameTarget, t0 + SAME_SQL_GRANT_TTL_MS - 1)).toBe(true)
    expect(store.hasValid(safe1SameTarget, t0 + SAME_SQL_GRANT_TTL_MS)).toBe(false)
    expect(store.activeCount(t0 + SAME_SQL_GRANT_TTL_MS)).toBe(0)

    // 按会话吊销不影响其他会话
    const sessB = dbReq({ session: 'sess-b' })
    store.grant(safe1, t0)
    store.grant(sessB, t0)
    store.revokeSession('sess-a')
    expect(store.hasValid(safe1, t0 + 1000)).toBe(false)
    expect(store.hasValid(sessB, t0 + 1000)).toBe(true)
    store.clear()
    expect(store.activeCount(t0 + 1000)).toBe(0)

    // P1-35：多目标 deploy 展示全部目标
    expect(targetDisplayOf({ target: 'staging', targets: ['staging', 'prod-a', 'prod-b'] })).toBe('staging、prod-a、prod-b')
    expect(targetDisplayOf({ target: 'staging' })).toBe('staging')
  })

  it('方案 1：批量多库支持取消勾选部分库并同步首目标元信息', () => {
    const t1 = { db: 'c1', dbName: '主库1', dbKind: 'mysql', database: 'app', target: 'srv-1', host: '10.0.0.1' }
    const t2 = { db: 'c2', dbName: '主库2', dbKind: 'mysql', database: 'app', target: 'srv-2', host: '10.0.0.2' }
    const t3 = { db: 'c3', dbName: '主库3', dbKind: 'mysql', database: 'app', target: '', host: '' }
    const req = dbReq({
      db: 'c1',
      dbName: '主库1',
      target: 'srv-1',
      host: '10.0.0.1',
      dbTargets: [t1, t2, t3],
    })

    // 取消勾选 t1，仅保留 t2 和 t3
    const filtered = filterBatchRequest(req, new Set([dbTargetKey(t2), dbTargetKey(t3)]))
    expect(filtered.dbTargets?.map((x) => x.db)).toEqual(['c2', 'c3'])
    expect(filtered.db).toBe('c2')
    expect(filtered.dbName).toBe('主库2')
    expect(filtered.target).toBe('srv-2')
    expect(filtered.host).toBe('10.0.0.2')

    // 展示标签格式
    expect(dbTargetLabel(t2)).toBe('主库2 / app（srv-2）')
    expect(dbTargetLabel(t3)).toBe('主库3 / app（本机直连）')
    expect(peerTargetLabel(dbReq({ dbKind: 'redis', dbName: '缓存1', database: '2', target: '' }))).toBe('缓存1 / db2（本机直连）')
  })
})
