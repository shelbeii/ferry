// MCP 改数据库确认辅助逻辑：
// - 方案 1（批量多库）：单条请求带 dbTargets 列表，支持勾选子集执行
// - 方案 2a（同批队列合并）：同一 MCP 会话里队列中相同 SQL/命令的多个单库请求一键合并同意
// - 方案 2b（短时相同 SQL 免重复确认）：仅限非高危 SQL/Redis，5 分钟内同会话相同 SQL 自动放行

export const SAME_SQL_GRANT_TTL_MS = 5 * 60 * 1000

export interface McpDBTarget {
  db: string
  dbName?: string
  dbKind?: string
  dbCheck?: string
  dbEstimate?: string
  dbEstimateMax?: number
  database?: string
  project?: string
  config?: string
  target?: string
  host?: string
}

export interface McpDbApprovalLike {
  id: string
  action: string
  session?: string
  danger?: string
  db?: string
  dbName?: string
  dbKind?: string
  database?: string
  target?: string
  host?: string
  project?: string
  config?: string
  stmts?: string[]
  dbTargets?: McpDBTarget[]
  onFailure?: string
}

/** 规范化 SQL / 命令文本（仅去首尾空白与 SQL 末尾分号，严格保留字面量与表名）。 */
export function normalizeDbStmts(dbKind: string | undefined, stmts: readonly string[] | undefined): string {
  if (!stmts || stmts.length === 0) return ''
  const isRedis = dbKind === 'redis'
  const lines: string[] = []
  for (const raw of stmts) {
    let s = raw.trim()
    if (!isRedis) s = s.replace(/;+\s*$/, '').trim()
    if (s) lines.push(s)
  }
  return lines.join('\n')
}

/** 计算 MCP 会话内某条 db-exec 请求的精确 SQL/命令指纹。 */
export function dbSqlSignature(r: McpDbApprovalLike): string {
  if (r.action !== 'db-exec' || !r.session || !r.dbKind) return ''
  const norm = normalizeDbStmts(r.dbKind, r.stmts)
  if (!norm) return ''
  return `${r.session}\0${r.dbKind}\0${norm}`
}

/** 提取单库或多库请求的规范化目标列表，用于把自动放行严格绑定到具体数据库目标。 */
export function dbGrantTargets(r: McpDbApprovalLike): Array<{ db: string; database: string }> {
  if (r.dbTargets !== undefined) {
    if (r.dbTargets.length === 0) return []
    const out: Array<{ db: string; database: string }> = []
    for (const t of r.dbTargets) {
      const db = (t.db ?? '').trim()
      if (!db) return []
      out.push({ db, database: (t.database ?? '').trim().toLowerCase() })
    }
    return out
  }
  const db = (r.db ?? '').trim()
  if (!db) return []
  return [{ db, database: (r.database ?? '').trim().toLowerCase() }]
}

/** 计算 5 分钟自动放行的目标绑定授权键：严格绑定 (session, dbKind, db, database, normSQL)。 */
export function dbSqlGrantKeys(r: McpDbApprovalLike): string[] {
  if (r.action !== 'db-exec' || !r.session || !r.dbKind) return []
  const norm = normalizeDbStmts(r.dbKind, r.stmts)
  if (!norm) return []
  const targets = dbGrantTargets(r)
  if (targets.length === 0) return []
  return targets.map((t) => `${r.session}\0${r.dbKind}\0${t.db}\0${t.database}\0${norm}`)
}

/** 是否允许参与「5 分钟内同连接相同 SQL 自动放行」（高危语句永远禁止，且必须绑定明确目标库）。 */
export function canAutoApproveSameSql(r: McpDbApprovalLike): boolean {
  if (r.action !== 'db-exec') return false
  if (r.danger) return false
  return dbSqlGrantKeys(r).length > 0
}

/** 单目标或多目标操作的服务器展示文案（多目标 deploy 完整列出全部目标）。 */
export function targetDisplayOf(r: { target?: string; targets?: readonly string[] }): string {
  if (r.targets && r.targets.length > 1) return r.targets.join('、')
  return r.targets?.[0] || r.target || ''
}

/** 是否是带多库目标清单的批量改库请求。 */
export function isMultiTargetDbReq(r: McpDbApprovalLike): boolean {
  return r.action === 'db-exec' && (r.dbTargets?.length ?? 0) > 1
}

/**
 * 方案 2a：在当前待审批队列里找出与当前请求同会话、同数据库类型、相同 SQL/命令且风险等级一致的单库请求。
 * 若没有其他匹配的排队请求，返回仅含 current（或空数组）。
 */
export function sameSqlPeers<T extends McpDbApprovalLike>(current: T | undefined, queue: readonly T[]): T[] {
  if (!current) return []
  if (current.action !== 'db-exec' || isMultiTargetDbReq(current)) return [current]
  const sig = dbSqlSignature(current)
  if (!sig) return [current]
  const danger = current.danger ?? ''
  return queue.filter(
    (item) =>
      item.id === current.id ||
      (!isMultiTargetDbReq(item) && dbSqlSignature(item) === sig && (item.danger ?? '') === danger),
  )
}

/** 方案 2b：仅保存在当前运行期内存中的 5 分钟精确 SQL 授权表（按 MCP session 隔离）。 */
export class SameSqlGrantStore {
  private readonly ttlMs: number
  private readonly grants = new Map<string, { session: string; expiresAt: number }>()

  constructor(ttlMs = SAME_SQL_GRANT_TTL_MS) {
    this.ttlMs = ttlMs
  }

  prune(now = Date.now()): void {
    for (const [key, entry] of this.grants) {
      if (entry.expiresAt <= now) this.grants.delete(key)
    }
  }

  /** 为非高危 db-exec 请求的已批准目标库登记 5 分钟内相同 SQL 自动放行；高危或无效请求直接返回 false。 */
  grant(r: McpDbApprovalLike, now = Date.now()): boolean {
    if (!canAutoApproveSameSql(r) || !r.session) return false
    const keys = dbSqlGrantKeys(r)
    if (keys.length === 0) return false
    this.prune(now)
    const expiresAt = now + this.ttlMs
    for (const key of keys) {
      this.grants.set(key, { session: r.session, expiresAt })
    }
    return true
  }

  /** 检查请求涉及的全部目标库是否均命中有效授权（高危请求或任何未授权目标库均返回 false）。 */
  hasValid(r: McpDbApprovalLike, now = Date.now()): boolean {
    this.prune(now)
    if (!canAutoApproveSameSql(r)) return false
    const keys = dbSqlGrantKeys(r)
    if (keys.length === 0) return false
    return keys.every((key) => {
      const entry = this.grants.get(key)
      return !!entry && entry.expiresAt > now
    })
  }

  /** 吊销某个 MCP 会话下的全部短时授权（拉黑或解封/断开时调用）。 */
  revokeSession(session: string): void {
    if (!session) return
    for (const [key, entry] of this.grants) {
      if (entry.session === session) this.grants.delete(key)
    }
  }

  clear(): void {
    this.grants.clear()
  }

  activeCount(now = Date.now()): number {
    this.prune(now)
    return this.grants.size
  }
}

/** 批量目标去重键（与 Go 端 cn.ID + "\x00" + strings.ToLower(db) 一致）。 */
export function dbTargetKey(t: Pick<McpDBTarget, 'db' | 'database'>): string {
  return `${t.db}\0${(t.database ?? '').trim().toLowerCase()}`
}

/** 单个数据库目标的简洁展示文本。 */
export function dbTargetLabel(t: Pick<McpDBTarget, 'db' | 'dbName' | 'dbKind' | 'database' | 'target'>): string {
  const name = t.dbName || t.db
  const dbPart = t.dbKind === 'redis' ? `db${t.database || '0'}` : t.database || '默认库'
  const where = t.target ? `（${t.target}）` : '（本机直连）'
  return `${name} / ${dbPart}${where}`
}

/** 排队单库请求的简洁展示文本（用于 2a 合并列表）。 */
export function peerTargetLabel(r: McpDbApprovalLike): string {
  return dbTargetLabel({
    db: r.db ?? '',
    dbName: r.dbName,
    dbKind: r.dbKind,
    database: r.database,
    target: r.target,
  })
}

/** 当用户在多库确认弹窗中取消勾选了部分库时，按勾选子集构造实际执行的请求体。 */
export function filterBatchRequest<T extends McpDbApprovalLike>(r: T, selectedKeys: ReadonlySet<string>): T {
  if (!r.dbTargets || r.dbTargets.length === 0) return r
  const kept = r.dbTargets.filter((t) => selectedKeys.has(dbTargetKey(t)))
  if (kept.length === r.dbTargets.length) return r
  const first = kept[0]
  return {
    ...r,
    dbTargets: kept,
    ...(first
      ? {
          db: first.db,
          dbName: first.dbName,
          dbKind: first.dbKind ?? r.dbKind,
          database: first.database,
          project: first.project ?? r.project,
          config: first.config ?? r.config,
          target: first.target ?? '',
          host: first.host ?? '',
        }
      : {}),
  }
}
