// 「数据库」：调用 ferry db …（internal/dbx）。连接、库、表、查询结果的类型和调用都在这里。
import { reactive, ref, type Ref } from 'vue'
import { call, clearSessionCredential, ferry, FerryError, isLocalOnlyCommand, isSecretKind, sessionEnv, setSessionCredential, type ErrorDetail, type Inspect, type Software } from './ferry'
import { queuedRequest } from './requestQueue'
import { secretRequest, trustRequest, startTask } from './state'
import { dbEndpoint, tcpListens, type Endpoint } from './softwareWeb'
import { closeQueryHistory, removeQueryHistory } from './dbQueryHistory'

export type DbKind = 'mysql' | 'postgres' | 'redis' | 'sqlserver' | 'mongodb' | 'sqlite' | 'clickhouse' | 'dm' | 'kingbase'

export interface DbVia {
  config: string
  target: string
  title?: string
}

export interface DbConn {
  id: string
  name: string
  kind: DbKind
  file?: string
  host: string
  port: number
  user: string
  database?: string
  authSource?: string
  direct?: boolean
  via?: DbVia | null
  container?: string
  software?: string
  readOnly?: boolean
  /** 允许 AI 查询（编程软件经 MCP、Ferry 的 AI 助手）：只读 */
  ai?: boolean
  /** 也允许 AI 修改（插入、修改、删除数据，建表改表）：每次都要用户看过 SQL 同意 */
  aiWrite?: boolean
  /** AI 用这个账号连（建议是只读账号）；空 = 和上面的账号一样 */
  aiUser?: string
  /** 加密：空 = 自动 | off | require（不验证证书）| verify（验证证书） */
  tls?: '' | 'off' | 'require' | 'verify'
  savePassword?: boolean
  color?: string
  created?: string
}

export interface DbDatabase { name: string; system?: boolean; /** Redis：键的个数 */ keys?: number }
export interface DbMigrationTable { schema?: string; name: string }
export interface DbMigrationOptions {
  targetConn: string
  targetDb: string
  whole: boolean
  dataOnly: boolean
  createTargetDb?: boolean
  concurrency?: number
  ifExists?: 'fail' | 'skip' | 'replace'
  tables?: DbMigrationTable[]
}
export function migrationTargetHelp(runner: 'server' | 'direct', mode: 'whole' | 'tables', policy: DbMigrationOptions['ifExists']) {
  if (runner === 'direct') {
    if (policy === 'skip') return '跳过非空目标表，不校验已有数据是否完整，也不补齐缺行。空表仍会迁移。'
    if (policy === 'replace') return '将清空并覆盖本次迁移涉及的非空目标表，请先备份目标数据。'
    if (mode === 'tables') return '已有目标表必须为空，遇到非空表会停止迁移。'
  }
  return mode === 'whole' ? '整库迁移需要空目标库（或新建目标库）。' : '指定表要求目标库没有同名表。'
}

export interface DbMigrationPlan {
  method: string
  tables: (DbMigrationTable & { create: boolean; skip?: boolean; replace?: boolean })[]
  objects?: string[]
  warnings?: string[]
}
export interface DbNativeMigrationOptions {
  worker: DbVia
  relay?: boolean
  allowLocalInfile?: boolean
  allowDumpFallback?: boolean
  createTargetDb?: boolean
  scope: 'tables' | 'database' | 'instance'
  targetConn?: string
  targetDb?: string
  tables?: DbMigrationTable[]
  threads: number
  directory?: string
  tempDir?: string
  sourceSsh?: string
}
export interface DbNativeMigrationPlan {
  method: string
  sourceVersion: string
  targetVersion?: string
  tables: number
  directory?: string
  warnings?: string[]
}
export interface DbTable {
  schema?: string
  name: string
  type: 'table' | 'view'
  rows?: number
  size?: number
  comment?: string
  engine?: string
  // 下面这些只有「对象」列表（tables 带 detail）才有
  autoInc?: number
  dataLen?: number
  indexLen?: number
  created?: string
  updated?: string
  collation?: string
  owner?: string
}
/** 函数或存储过程 */
export interface DbRoutine {
  schema?: string
  name: string
  type: 'function' | 'procedure'
  /** 参数：MySQL「IN a INT, OUT b VARCHAR(10)」；PostgreSQL 是区分重载用的参数表 */
  args?: string
  returns?: string
  language?: string
  created?: string
  updated?: string
  comment?: string
  oid?: number
}
/** 表（或视图）上的触发器 */
export interface DbTrigger {
  schema?: string
  table: string
  name: string
  timing?: string
  event?: string
  orientation?: string
  /** PostgreSQL：true 启用 / false 禁用 */
  enabled?: boolean
  created?: string
  statement?: string
  def?: string
}
export interface DbTriggerRef {
  schema?: string
  table?: string
  name: string
}
/** 这台电脑上保存的查询或备份文件 */
export interface DbFileItem { name: string; path: string; size: number; modified: string; preview?: string }

/** 「对象」列表显示什么：all = 库（模式）里的表和视图 */
export type DbObjWhat = 'all' | 'table' | 'view' | 'func' | 'trigger' | 'query' | 'backup'
/** 「对象」列表里的一行 */
export interface DbObjItem {
  kind: 'table' | 'view' | 'func' | 'trigger' | 'query' | 'backup'
  key: string
  name: string
  t?: DbTable
  r?: DbRoutine
  tr?: DbTrigger
  f?: DbFileItem
}

/** 运行函数、存储过程的语句（在查询窗口里打开，参数让用户填） */
export function routineCallSql(kind: string, r: DbRoutine): string {
  const q = (s: string) => (kind === 'mysql' ? '`' + s.replace(/`/g, '``') + '`' : '"' + s.replace(/"/g, '""') + '"')
  const name = kind === 'postgres' && r.schema && r.schema !== 'public' ? `${q(r.schema)}.${q(r.name)}` : q(r.name)
  const hint = r.args ? `/* ${r.args.replace(/\*\//g, '* /')} */` : ''
  if (r.type === 'procedure') return `CALL ${name}(${hint});\n`
  const ret = (r.returns ?? '').toUpperCase()
  if (kind === 'postgres' && (ret.startsWith('SETOF ') || ret.startsWith('TABLE('))) return `SELECT * FROM ${name}(${hint});\n`
  return `SELECT ${name}(${hint});\n`
}

/** 跳过 SQL 空白与注释（-- 单行注释与 /* *\/ 块注释，支持 PostgreSQL 嵌套块注释） */
function skipSqlTrivia(sql: string, pos: number): number {
  const n = sql.length
  while (pos < n) {
    const ch = sql[pos]
    if (ch === ' ' || ch === '\t' || ch === '\r' || ch === '\n' || ch === '\f') {
      pos++
      continue
    }
    if (ch === '-' && sql[pos + 1] === '-') {
      const nl = sql.indexOf('\n', pos + 2)
      pos = nl < 0 ? n : nl + 1
      continue
    }
    if (ch === '/' && sql[pos + 1] === '*') {
      pos += 2
      let depth = 1
      while (pos < n && depth > 0) {
        if (sql[pos] === '/' && sql[pos + 1] === '*') {
          depth++
          pos += 2
        } else if (sql[pos] === '*' && sql[pos + 1] === '/') {
          depth--
          pos += 2
        } else {
          pos++
        }
      }
      if (depth > 0) return n
      continue
    }
    break
  }
  return pos
}

/** 读取一个 SQL 标识符（支持反引号/双引号、双写转义引号及引号内点号；PostgreSQL 未加引号时按规则折叠为小写） */
function scanSqlIdent(sql: string, pos: number, foldPg: boolean): { value: string; quoted: boolean; end: number } | null {
  pos = skipSqlTrivia(sql, pos)
  if (pos >= sql.length) return null
  const q = sql[pos]
  if (q === '`' || q === '"') {
    let i = pos + 1
    let out = ''
    while (i < sql.length) {
      if (sql[i] === q) {
        if (sql[i + 1] === q) {
          out += q
          i += 2
          continue
        }
        return out ? { value: out, quoted: true, end: i + 1 } : null
      }
      out += sql[i++]
    }
    return null
  }
  const rest = sql.slice(pos)
  const m = /^[\w$\u0080-\uFFFF]+/.exec(rest)
  if (!m) return null
  const raw = m[0]
  return {
    value: foldPg ? raw.replace(/[A-Z]/g, (c) => c.toLowerCase()) : raw,
    quoted: false,
    end: pos + raw.length,
  }
}

/** 读取可选模式限定的 SQL 标识符（schema.name 或 name） */
function scanQualifiedSqlIdent(sql: string, pos: number, foldPg: boolean): { schema?: string; name: string; end: number } | null {
  const first = scanSqlIdent(sql, pos, foldPg)
  if (!first) return null
  const afterFirst = skipSqlTrivia(sql, first.end)
  if (sql[afterFirst] === '.') {
    const second = scanSqlIdent(sql, afterFirst + 1, foldPg)
    if (!second) return null
    return { schema: first.value, name: second.value, end: second.end }
  }
  return { name: first.value, end: first.end }
}

/** 消费一个 SQL 关键字（大小写不敏感，要求词边界），失败返回 -1 */
function consumeSqlWord(sql: string, pos: number, word: string): number {
  pos = skipSqlTrivia(sql, pos)
  const slice = sql.slice(pos, pos + word.length)
  if (slice.toUpperCase() !== word.toUpperCase()) return -1
  const next = sql[pos + word.length]
  if (next && /[\w$\u0080-\uFFFF]/.test(next)) return -1
  return pos + word.length
}

/** 跳过可选的 MySQL DEFINER = user@host 子句 */
function skipSqlDefiner(sql: string, pos: number): number {
  const afterDefiner = consumeSqlWord(sql, pos, 'DEFINER')
  if (afterDefiner < 0) return pos
  let p = skipSqlTrivia(sql, afterDefiner)
  if (sql[p] !== '=') return pos
  p = skipSqlTrivia(sql, p + 1)
  const scanDefinerPart = (start: number): number => {
    const q = sql[start]
    if (q === '`' || q === "'" || q === '"') {
      let i = start + 1
      while (i < sql.length) {
        if (sql[i] === q) {
          if (sql[i + 1] === q) { i += 2; continue }
          return i + 1
        }
        i++
      }
      return -1
    }
    let i = start
    while (i < sql.length && !/[\s@]/.test(sql[i])) i++
    return i > start ? i : -1
  }
  p = scanDefinerPart(p)
  if (p < 0) return pos
  const afterUser = skipSqlTrivia(sql, p)
  if (sql[afterUser] === '@') {
    const hostStart = skipSqlTrivia(sql, afterUser + 1)
    const afterHost = scanDefinerPart(hostStart)
    if (afterHost < 0) return pos
    return afterHost
  }
  return p
}

/** 从 CREATE FUNCTION / PROCEDURE 语句里取出类型、模式、名称（自动忽略前导注释，PostgreSQL 下对未加引号标识符折叠为小写） */
export function parseRoutineHead(sql: string, kind?: DbKind): { type: 'function' | 'procedure'; schema?: string; name: string } | null {
  const foldPg = kind === 'postgres'
  let pos = consumeSqlWord(sql, 0, 'CREATE')
  if (pos < 0) return null
  const afterOr = consumeSqlWord(sql, pos, 'OR')
  if (afterOr >= 0) {
    const afterReplace = consumeSqlWord(sql, afterOr, 'REPLACE')
    if (afterReplace < 0) return null
    pos = afterReplace
  }
  pos = skipSqlDefiner(sql, pos)
  let type: 'function' | 'procedure'
  const afterFn = consumeSqlWord(sql, pos, 'FUNCTION')
  if (afterFn >= 0) {
    type = 'function'
    pos = afterFn
  } else {
    const afterProc = consumeSqlWord(sql, pos, 'PROCEDURE')
    if (afterProc < 0) return null
    type = 'procedure'
    pos = afterProc
  }
  const ident = scanQualifiedSqlIdent(sql, pos, foldPg)
  if (!ident) return null
  return { type, schema: ident.schema, name: ident.name }
}

/** 在触发器语句剩余部分中跳过注释与字符串字面量，查找顶层 ON 关键字 */
function findSqlKeywordPos(sql: string, start: number, keyword: string): number {
  const upper = keyword.toUpperCase()
  let pos = start
  const n = sql.length
  while (pos < n) {
    pos = skipSqlTrivia(sql, pos)
    if (pos >= n) return -1
    const ch = sql[pos]
    if (ch === "'" || ch === '"' || ch === '`') {
      pos++
      while (pos < n) {
        if (sql[pos] === ch) {
          if (sql[pos + 1] === ch) { pos += 2; continue }
          pos++
          break
        }
        if (ch === "'" && sql[pos] === '\\') { pos += 2; continue }
        pos++
      }
      continue
    }
    if (/[\w$\u0080-\uFFFF]/.test(ch)) {
      let end = pos + 1
      while (end < n && /[\w$\u0080-\uFFFF]/.test(sql[end])) end++
      if (sql.slice(pos, end).toUpperCase() === upper) return end
      pos = end
      continue
    }
    pos++
  }
  return -1
}

/** 从 CREATE TRIGGER 语句里取出触发器名、所属表及可选模式（自动忽略注释、支持引号内点号与 PostgreSQL 非引号小写折叠） */
export function parseTriggerHead(sql: string, kind?: DbKind): { name: string; schema?: string; table?: string } | null {
  const foldPg = kind === 'postgres'
  let pos = consumeSqlWord(sql, 0, 'CREATE')
  if (pos < 0) return null
  const afterOr = consumeSqlWord(sql, pos, 'OR')
  if (afterOr >= 0) {
    const afterReplace = consumeSqlWord(sql, afterOr, 'REPLACE')
    if (afterReplace < 0) return null
    pos = afterReplace
  }
  pos = skipSqlDefiner(sql, pos)
  const afterConstraint = consumeSqlWord(sql, pos, 'CONSTRAINT')
  if (afterConstraint >= 0) pos = afterConstraint
  pos = consumeSqlWord(sql, pos, 'TRIGGER')
  if (pos < 0) return null
  const trigIdent = scanQualifiedSqlIdent(sql, pos, foldPg)
  if (!trigIdent) return null
  const afterOn = findSqlKeywordPos(sql, trigIdent.end, 'ON')
  if (afterOn < 0) return { name: trigIdent.name }
  const tblIdent = scanQualifiedSqlIdent(sql, afterOn, foldPg)
  if (!tblIdent) return { name: trigIdent.name }
  return {
    name: trigIdent.name,
    schema: tblIdent.schema,
    table: tblIdent.name,
  }
}

/** 保存函数/存储过程后，从最新列表精准匹配刚保存的对象（PostgreSQL 下优先识别新增重载 OID，其次保留原地更新的 old.oid）。 */
export function matchSavedRoutine(
  routines: readonly DbRoutine[],
  opts: {
    kind: DbKind
    head: { type: 'function' | 'procedure'; schema?: string; name: string }
    old?: DbRoutine
    preOids?: ReadonlySet<number> | null
  },
): DbRoutine | undefined {
  const mysql = opts.kind === 'mysql'
  const { head, old, preOids } = opts
  const nameEq = (a: string, b: string, ci: boolean) => (ci ? a.toLowerCase() === b.toLowerCase() : a === b)
  const filterBy = (ci: boolean) =>
    routines.filter(
      (x) =>
        nameEq(x.name, head.name, ci) &&
        x.type === head.type &&
        (head.schema
          ? nameEq(x.schema ?? '', head.schema, ci)
          : mysql || !old || x.schema === old.schema || x.schema === 'public'),
    )
  let same = filterBy(false)
  if (!same.length && mysql) same = filterBy(true)
  if (!same.length) return undefined
  if (!mysql) {
    // 1) 新建、改名或改参数签名产生的新重载：优先从保存前 OID 差集中选择新增 OID
    if (preOids) {
      const created = same.filter((x) => typeof x.oid === 'number' && !preOids.has(x.oid))
      if (created.length) return [...created].sort((a, b) => (b.oid ?? 0) - (a.oid ?? 0))[0]
    }
    // 2) 原地 CREATE OR REPLACE 更新已有重载：保持原 OID 不变，必须优先命中 old.oid
    if (old?.oid !== undefined) {
      const byOid = same.find((x) => x.oid === old.oid)
      if (byOid) return byOid
    }
    if (!head.schema && old?.schema) {
      const inOldSchema = same.filter((x) => x.schema === old.schema)
      if (inOldSchema.length) return [...inOldSchema].sort((a, b) => (b.oid ?? 0) - (a.oid ?? 0))[0]
    }
  }
  return [...same].sort((a, b) => (b.oid ?? 0) - (a.oid ?? 0))[0]
}

/** 保存触发器后，从最新列表精准匹配刚保存的触发器。 */
export function matchSavedTrigger(
  triggers: readonly DbTrigger[],
  opts: {
    kind: DbKind
    head: { name: string; schema?: string; table?: string }
    targetSchema?: string
    targetTable?: string
  },
): DbTrigger | undefined {
  const mysql = opts.kind === 'mysql'
  const { head, targetSchema, targetTable } = opts
  const eq = (a: string | undefined, b: string | undefined, ci: boolean) =>
    ci ? (a ?? '').toLowerCase() === (b ?? '').toLowerCase() : (a ?? '') === (b ?? '')
  const findBy = (ci: boolean) =>
    triggers.find(
      (x) =>
        eq(x.name, head.name, ci) &&
        (!targetTable || eq(x.table, targetTable, ci)) &&
        (mysql || !targetSchema || eq(x.schema, targetSchema, ci)),
    )
  return findBy(false) ?? (mysql ? findBy(true) : undefined)
}

function skipJsonWs(s: string, pos: number): number {
  while (pos < s.length) {
    const c = s.charCodeAt(pos)
    if (c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) pos++
    else break
  }
  return pos
}

function scanJsonString(s: string, pos: number): number {
  if (s[pos] !== '"') return -1
  let i = pos + 1
  while (i < s.length) {
    const c = s[i]
    if (c === '\\') {
      i += 2
      continue
    }
    if (c === '"') return i + 1
    i++
  }
  return -1
}

const JSON_PRIM_RE = /(?:true|false|null|-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?)/y

function scanJsonValue(s: string, pos: number): number {
  pos = skipJsonWs(s, pos)
  if (pos >= s.length) return -1
  const ch = s[pos]
  if (ch === '"') return scanJsonString(s, pos)
  if (ch === '{') {
    let i = skipJsonWs(s, pos + 1)
    if (s[i] === '}') return i + 1
    while (i < s.length) {
      i = scanJsonString(s, i)
      if (i < 0) return -1
      i = skipJsonWs(s, i)
      if (s[i] !== ':') return -1
      i = scanJsonValue(s, i + 1)
      if (i < 0) return -1
      i = skipJsonWs(s, i)
      if (s[i] === '}') return i + 1
      if (s[i] !== ',') return -1
      i = skipJsonWs(s, i + 1)
    }
    return -1
  }
  if (ch === '[') {
    let i = skipJsonWs(s, pos + 1)
    if (s[i] === ']') return i + 1
    while (i < s.length) {
      i = scanJsonValue(s, i)
      if (i < 0) return -1
      i = skipJsonWs(s, i)
      if (s[i] === ']') return i + 1
      if (s[i] !== ',') return -1
      i = skipJsonWs(s, i + 1)
    }
    return -1
  }
  JSON_PRIM_RE.lastIndex = pos
  const m = JSON_PRIM_RE.exec(s)
  return m ? pos + m[0].length : -1
}

/** 仅去除 JSON 字符串字面量之外的多余空白，严格保留所有对象键的原始顺序。 */
function compactJsonPreserveOrder(raw: string): string {
  let out = ''
  let i = 0
  while (i < raw.length) {
    const ch = raw[i]
    if (ch === '"') {
      const end = scanJsonString(raw, i)
      if (end < 0) return raw
      out += raw.slice(i, end)
      i = end
      continue
    }
    if (ch === ' ' || ch === '\t' || ch === '\n' || ch === '\r') {
      i++
      continue
    }
    out += ch
    i++
  }
  return out
}

/**
 * 纯词法抽取 MongoDB 文档顶层 `_id` 并构造成 `{"_id":...}` 过滤条件。
 * 不经 JS 对象 JSON.parse/stringify 往返，避免 ECMA-262 将数字字符串键提前而破坏复合 _id 的 BSON 字段顺序。
 */
export function extractMongoIdFilter(rawJson: string): string | null {
  let i = skipJsonWs(rawJson, 0)
  if (rawJson[i] !== '{') return null
  i = skipJsonWs(rawJson, i + 1)
  if (rawJson[i] === '}') return null
  while (i < rawJson.length) {
    const keyEnd = scanJsonString(rawJson, i)
    if (keyEnd < 0) return null
    let key: string
    try {
      key = JSON.parse(rawJson.slice(i, keyEnd)) as string
    } catch {
      return null
    }
    i = skipJsonWs(rawJson, keyEnd)
    if (rawJson[i] !== ':') return null
    const valStart = skipJsonWs(rawJson, i + 1)
    const valEnd = scanJsonValue(rawJson, valStart)
    if (valEnd < 0) return null
    if (key === '_id') {
      const next = rawJson[skipJsonWs(rawJson, valEnd)]
      if (next !== ',' && next !== '}') return null
      const rawVal = rawJson.slice(valStart, valEnd)
      try {
        JSON.parse(rawVal)
      } catch {
        return null
      }
      return `{"_id":${compactJsonPreserveOrder(rawVal)}}`
    }
    i = skipJsonWs(rawJson, valEnd)
    if (rawJson[i] === '}') return null
    if (rawJson[i] !== ',') return null
    i = skipJsonWs(rawJson, i + 1)
  }
  return null
}

/** 生成新建触发器模板（MySQL / PostgreSQL） */
export function buildTriggerTemplate(
  kind: 'mysql' | 'postgres',
  opts: { name: string; schema?: string; table: string; timing?: string; event?: string; orientation?: string; funcName?: string },
): string {
  const timing = (opts.timing || 'BEFORE').toUpperCase()
  const event = (opts.event || 'INSERT').toUpperCase()
  const orientation = (opts.orientation || 'ROW').toUpperCase()
  const name = opts.name.trim() || `trg_${opts.table || 'table'}_${event.split(/\s+/)[0].toLowerCase()}`
  const table = opts.table.trim() || 'your_table'
  if (kind === 'mysql') {
    const q = (s: string) => '`' + s.replace(/`/g, '``') + '`'
    let body = '  -- 在这里写触发逻辑（可用 NEW.col / OLD.col）\n  SET @last_id = NEW.id;'
    if (event.includes('DELETE')) {
      body = '  -- 在这里写触发逻辑（DELETE 触发器可用 OLD.col）\n  SET @deleted_id = OLD.id;'
    } else if (timing === 'BEFORE') {
      body = '  -- 在这里写触发逻辑（BEFORE 触发器可直接修改 NEW.col）\n  SET NEW.updated_at = NOW();'
    }
    return `CREATE TRIGGER ${q(name)}\n${timing} ${event} ON ${q(table)}\nFOR EACH ROW\nBEGIN\n${body}\nEND`
  }
  const q = (s: string) => '"' + s.replace(/"/g, '""') + '"'
  const sch = opts.schema || 'public'
  const tblRef = `${q(sch)}.${q(table)}`
  const fnName = opts.funcName?.trim() || `${name}_fn`
  return `-- PostgreSQL 触发器调用返回 TRIGGER 类型的函数（如尚未建函数，可先在「函数」里创建）\nCREATE TRIGGER ${q(name)}\n${timing} ${event} ON ${tblRef}\nFOR EACH ${orientation}\nEXECUTE FUNCTION ${q(sch)}.${q(fnName)}()`
}

export interface DbColumnInfo {
  name: string
  type: string
  nullable: boolean
  default: string | null
  auto?: boolean
  extra?: string
  generated?: boolean
  collation?: string
  comment?: string
  key?: boolean
}
export interface DbIndexInfo { name: string; columns: string[]; unique?: boolean; primary?: boolean; method?: string; def?: string }
export interface DbTableInfo {
  schema?: string
  name: string
  type: 'table' | 'view'
  columns: DbColumnInfo[]
  indexes: DbIndexInfo[]
  foreign: { name: string; def: string }[]
  primaryKey: string[]
  key: string[]
  triggers?: DbTrigger[]
  comment?: string
  engine?: string
  collation?: string
  charset?: string
  pkName?: string
  ddl: string
}

/** 单元格：null、文本、二进制、被截断的长文本 */
export type DbCell = string | null | { bin: number; hex: string } | { cut: string; size: number }
export interface DbColumn { name: string; type: string }
export interface DbResult {
  sql: string
  state?: 'success' | 'failed' | 'skipped'
  transaction?: 'pending' | 'rolled_back' | 'committed' | 'unknown'
  canExport?: boolean
  sessionRev?: number
  columns?: DbColumn[]
  rows?: DbCell[][]
  more?: boolean
  affected?: number
  lastId?: number
  ms: number
  error?: string
  code?: string
}

export interface DbChange {
  op: 'update' | 'insert' | 'delete'
  key?: Record<string, string | null>
  values?: Record<string, string | null>
}

export interface DbColumnDef {
  name: string
  orig?: string
  type: string
  nullable: boolean
  default: string | null
  auto?: boolean
  extra?: string
  collation?: string
  comment?: string
}
export interface DbIndexDef { name: string; orig?: string; columns: string[]; unique?: boolean; method?: string; def?: string }
export interface DbDesign {
  schema?: string
  name: string
  orig?: string
  columns: DbColumnDef[]
  primaryKey: string[]
  indexes: DbIndexDef[]
  comment?: string
  engine?: string
  charset?: string
  collation?: string
}

/** 筛选条件（dbx.Filter） */
export interface DbFilter {
  col: string
  op: string
  value?: string
  value2?: string
  /** 和前一个条件是「或」 */
  or?: boolean
  /** 暂时不用 */
  off?: boolean
}
export interface DbSort { col: string; desc?: boolean }

/** 筛选运算：值、label；noValue 不用填值，two 要填两个值 */
export const filterOps: { value: string; label: string; noValue?: boolean; two?: boolean; hint?: string }[] = [
  { value: '=', label: '等于' },
  { value: '<>', label: '不等于' },
  { value: '<', label: '小于' },
  { value: '<=', label: '小于等于' },
  { value: '>', label: '大于' },
  { value: '>=', label: '大于等于' },
  { value: 'contains', label: '包含' },
  { value: 'not-contains', label: '不包含' },
  { value: 'starts', label: '开头是' },
  { value: 'ends', label: '结尾是' },
  { value: 'null', label: '是 NULL', noValue: true },
  { value: 'not-null', label: '不是 NULL', noValue: true },
  { value: 'empty', label: '是空的（NULL 或空字符串）', noValue: true },
  { value: 'not-empty', label: '不是空的', noValue: true },
  { value: 'in', label: '在列表中', hint: '多个值用逗号隔开' },
  { value: 'not-in', label: '不在列表中', hint: '多个值用逗号隔开' },
  { value: 'between', label: '介于', two: true },
  { value: 'not-between', label: '不介于', two: true },
]

export interface DbExplainStep {
  id?: string
  node: string
  relation?: string
  access?: string
  index?: string
  rows?: number
  cost?: string
  detail?: string
  warning?: string
}

export interface DbExplainResult {
  sql: string
  dialect: string
  format: 'json' | 'table'
  steps: DbExplainStep[]
  warnings?: string[]
  raw?: string
  columns?: DbColumn[]
  rows?: DbCell[][]
  ms: number
}

export interface MongoIndexInfo {
  name: string
  keys: string
  unique?: boolean
  sparse?: boolean
  ttl?: number
}

export interface MongoWriteReq {
  op: 'insert' | 'replace' | 'update' | 'delete' | 'create-index' | 'drop-index'
  document?: string
  filter?: string
  update?: string
  indexKeys?: string
  indexName?: string
  unique?: boolean
}

export interface MongoWriteResult {
  op: string
  matched?: number
  modified?: number
  deleted?: number
  insertedId?: string
  indexName?: string
}

export interface RedisSlowLogEntry {
  id: number
  time: string
  durationUs: number
  command: string[]
  clientAddr?: string
  clientName?: string
}

export interface RedisClientInfo {
  id: string
  addr: string
  name?: string
  db: string
  age: number
  idle: number
  flags?: string
  cmd?: string
}

export interface RedisServerStats {
  version: string
  mode: string
  uptimeSec: number
  connectedClients: number
  blockedClients: number
  usedMemory: number
  usedMemoryHuman: string
  usedMemoryPeakHuman: string
  maxMemory: number
  maxMemoryHuman: string
  memFragmentation: number
  opsPerSec: number
  totalCommands: number
  keyspaceHits: number
  keyspaceMisses: number
  hitRate: number
  evictedKeys: number
  expiredKeys: number
  role: string
  connectedSlaves: number
  keyspace?: Record<string, string>
  sections?: Record<string, Record<string, string>>
  slowLog: RedisSlowLogEntry[]
  clients: RedisClientInfo[]
  slowLogError?: string
  clientsError?: string
}

export interface DbReq {
  migration?: DbMigrationOptions
  nativeMigration?: DbNativeMigrationOptions
  mongo?: { filter?: string; sort?: string; projection?: string; skip?: number; limit?: number }
  mongoWrite?: MongoWriteReq
  schema?: string
  table?: string
  where?: string
  filters?: DbFilter[]
  sorts?: DbSort[]
  tables?: string[]
  literalTables?: boolean
  data?: boolean
  /** tables：多读自增值、修改时间、数据和索引大小（「对象」列表） */
  detail?: boolean
  sessionRev?: number
  allowExternalDeps?: boolean
  /** 函数、存储过程（routine、routine-save；新建时为空） */
  routine?: { schema?: string; name: string; type: string; args?: string; oid?: number } | null
  /** 触发器（trigger、trigger-save；新建时为空） */
  trigger?: DbTriggerRef | null
  /** 保存的查询：名称、原来的名称、覆盖同名的；备份的名称 */
  name?: string
  old?: string
  overwrite?: boolean
  offset?: number
  limit?: number
  session?: string
  sql?: string
  stmts?: string[]
  transactional?: boolean
  changes?: DbChange[]
  design?: DbDesign
  op?: string
  args?: string[]
  format?: string
  nullMarker?: boolean
  out?: string
  file?: string
  preview?: boolean
  max?: number
  stop?: boolean
  continueOnError?: boolean
  // Redis
  scan?: { pattern?: string; type?: string; cursor?: string; count?: number }
  get?: { key: RStr; offset?: number; limit?: number; cursor?: string; match?: string; desc?: boolean }
  edit?: RedisEdit
  line?: string
  confirm?: boolean
}

export interface MongoResult {
  documents: { json: string; cut?: boolean }[]
  more: boolean
}

// ---------------------------------------------------------------- Redis（dbx/redis.go）

/** 界面传给 ferry 的键、字段、成员：文字，二进制时带 base64 */
export interface RStr { t: string; b64?: string }
/** 显示用的值：二进制时 t 是转义过的（bin 为 true）；size 不为 0 时被截断了，原来有 size 字节 */
export interface RedisVal { t: string; b64?: string; bin?: boolean; size?: number }
export interface RedisKey { name: string; b64?: string; type: string }
export interface RedisKeys { keys: RedisKey[]; cursor: string; scanned: number; total: number; ms: number }
/** 值里的一项：列表 i、v；哈希 f、v；集合 f；有序集合 f、s（分数）；流 f（ID）、p（字段、值交替） */
export interface RedisItem { i?: number; f?: RedisVal; v?: RedisVal; s?: string; p?: RedisVal[] }
export interface RedisValue {
  key: RedisKey
  exists: boolean
  type: string
  /** 毫秒；-1 永不过期 */
  ttl: number
  size: number
  memory?: number
  encoding?: string
  value?: RedisVal
  items?: RedisItem[]
  offset?: number
  cursor?: string
  more?: boolean
  ms: number
}
export interface RedisEdit {
  op: string
  key?: RStr
  keys?: RStr[]
  type?: string
  field?: RStr
  orig?: RStr
  value?: string
  index?: number
  score?: string
  pairs?: string[]
  head?: boolean
  ttl?: number
  newKey?: RStr
}
export interface RedisReply { t: 'str' | 'int' | 'nil' | 'err' | 'arr'; v?: string; bin?: boolean; items?: RedisReply[]; more?: number; cut?: boolean }
export interface RedisCmdResult { reply?: RedisReply; db: number; ms: number; confirm?: string }

export const redisTypes: Record<string, string> = { string: '字符串', hash: '哈希', list: '列表', set: '集合', zset: '有序集合', stream: '流' }

/** 键、字段、成员转成传给 ferry 的样子（二进制的带 base64） */
export function rstr(v: { name?: string; t?: string; b64?: string }): RStr {
  const t = v.name ?? v.t ?? ''
  return v.b64 ? { t, b64: v.b64 } : { t }
}

/** 能在界面上改（不是二进制、没被截断） */
export function editable(v?: RedisVal): boolean {
  return !!v && !v.bin && !v.size
}

/** 剩下的过期时间说成人话 */
export function ttlText(ms: number): string {
  if (ms === -1) return '永不过期'
  if (ms < 0) return '已过期'
  const s = Math.round(ms / 1000)
  if (s < 60) return `${s} 秒后过期`
  const d = Math.floor(s / 86400)
  const h = Math.floor((s % 86400) / 3600)
  const m = Math.floor((s % 3600) / 60)
  const parts: string[] = []
  if (d) parts.push(`${d} 天`)
  if (h) parts.push(`${h} 小时`)
  if (m && !d) parts.push(`${m} 分`)
  return `${parts.join(' ')}后过期`
}

/** 像 redis-cli 那样把回复排成几行 */
export function formatReply(r: RedisReply, indent = ''): string[] {
  switch (r.t) {
    case 'nil':
      return ['(nil)']
    case 'int':
      return [`(integer) ${r.v}`]
    case 'err':
      return [`(error) ${r.v}`]
    case 'str': {
      const v = r.v ?? ''
      const cut = r.cut ? ' …（太长，只显示了前面一部分）' : ''
      // 多行的文字（INFO、CLIENT LIST……）原样显示；其余像 redis-cli 一样加引号
      if (!r.bin && v.includes('\n')) return (v.replace(/\r\n/g, '\n').replace(/\n$/, '') + cut).split('\n')
      // 状态回复（OK、PONG……）redis-cli 不加引号；go-redis 分不出状态和字符串，按常见的几个认
      if (!r.bin && (v === 'OK' || v === 'PONG' || v === 'QUEUED')) return [v]
      const q = r.bin ? v : v.replace(/\\/g, '\\\\').replace(/"/g, '\\"').replace(/\t/g, '\\t').replace(/\r/g, '\\r')
      return [`"${q}"${cut}`]
    }
    case 'arr': {
      const items = r.items ?? []
      if (!items.length && !r.more) return ['(empty array)']
      const out: string[] = []
      const w = String(items.length).length
      items.forEach((it, i) => {
        const head = `${String(i + 1).padStart(w)}) `
        const pad = ' '.repeat(head.length)
        formatReply(it, indent + pad).forEach((l, j) => out.push(j === 0 ? head + l : pad + l))
      })
      if (r.more) out.push(`…（还有 ${r.more} 项没显示）`)
      return out
    }
  }
  return []
}

export const kindLabel: Record<DbKind, string> = {
  mysql: 'MySQL / MariaDB', postgres: 'PostgreSQL', redis: 'Redis / Valkey', sqlserver: 'SQL Server', mongodb: 'MongoDB',
  sqlite: 'SQLite', clickhouse: 'ClickHouse', dm: '达梦', kingbase: '人大金仓',
}
export const defaultPort: Record<DbKind, number> = { mysql: 3306, postgres: 5432, redis: 6379, sqlserver: 1433, mongodb: 27017, sqlite: 0, clickhouse: 9000, dm: 5236, kingbase: 54321 }
export const defaultUser: Record<DbKind, string> = { mysql: 'root', postgres: 'postgres', redis: '', sqlserver: 'sa', mongodb: '', sqlite: '', clickhouse: 'default', dm: 'SYSDBA', kingbase: 'system' }
export const dbCapabilities: Record<DbKind, { sql: boolean; limitedDesktop: boolean }> = {
  mysql: { sql: true, limitedDesktop: false },
  postgres: { sql: true, limitedDesktop: false },
  redis: { sql: false, limitedDesktop: false },
  sqlserver: { sql: true, limitedDesktop: true },
  mongodb: { sql: false, limitedDesktop: true },
  sqlite: { sql: true, limitedDesktop: true },
  clickhouse: { sql: true, limitedDesktop: true },
  dm: { sql: true, limitedDesktop: true },
  kingbase: { sql: true, limitedDesktop: true },
}

const softwareDbKind = new Map<string, DbKind>([
  ['mysql', 'mysql'], ['mariadb', 'mysql'], ['postgresql', 'postgres'], ['redis', 'redis'], ['valkey', 'redis'],
  ['sqlserver', 'sqlserver'], ['mongodb', 'mongodb'], ['clickhouse', 'clickhouse'], ['dm', 'dm'], ['kingbase', 'kingbase'],
])

/** ClickHouse 的 8123 是 HTTP。只有看到原生端口发布到主机时才用主机地址。 */
function clickHouseEndpoint(sw: Software): Endpoint {
  const listen = tcpListens(sw).filter(({ port }) => port === 9000 || port === 9440).map(({ host, port }) => host + ':' + port)
  const inner = (sw.inner ?? []).filter((addr) => /:(9000|9440)$/.test(addr))
  const pending = inner.find((addr) => addr.endsWith(':9000')) ?? inner[0]
  return dbEndpoint({ ...sw, listen, inner: pending ? [pending] : sw.container ? ['*:9000'] : [] }, 9000)
}

/** 与 dbx.PasswordEnv 一致 */
export function passwordEnv(id: string): string {
  return 'FERRY_DB_PASSWORD_' + id.toUpperCase().replace(/[^A-Z0-9]/g, '_')
}

/** 数据库连接树节点悬停提示：首行显示完整连接名称，避免侧栏截断后看不到全名。 */
export function formatDbConnTitle(conn: DbConn, opened: boolean): string {
  const status = opened ? '已连接（10 分钟没用自动断开）' : '没有连接：展开时连接'
  if (conn.kind === 'sqlite') {
    const viaText = conn.via ? ` · 经 ${conn.via.title || conn.via.target}` : ''
    const file = conn.file && conn.file !== conn.name ? `\n${kindLabel.sqlite} · ${conn.file}${viaText}` : viaText ? `\n${kindLabel.sqlite}${viaText}` : ''
    return `${conn.name}${file}\n${status}`
  }
  const where = `${kindLabel[conn.kind]} · ${conn.user ? conn.user + '@' : ''}${conn.container ? '容器 ' + conn.container : conn.host + ':' + conn.port}${conn.via ? ' · 经 ' + (conn.via.title || conn.via.target) : ''}`
  return `${conn.name}\n${where}\n${status}`
}

export const dbOpen = ref(false)
export const dbConns = ref<DbConn[]>([])
/** 打开着的连接（已经连上过） */
export const dbOpened = reactive<Record<string, boolean>>({})
/** 从「软件」页连数据库：哪个软件、在哪台服务器上 */
export interface DbFrom {
  sw: Software
  via: DbVia
  /** 服务器地址（直接连时用） */
  host: string
  endpoint: Endpoint
}
/** 从「软件」页点「连接数据库」或从 MCP 审批快捷查看：打开抽屉并新建（或选中已有的）连接 */
export const dbRequest = ref<(Partial<DbConn> & { from?: DbFrom; connId?: string }) | null>(null)

/** 「软件」页的一行 → 新建连接的请求：默认用服务器地址直接连（直接连不上的经服务器连），对话框里可以改 */
export function dbRequestFromSoftware(sw: Software, via: DbVia, host: string): (Partial<DbConn> & { from: DbFrom }) | null {
  const c = connFromSoftware(sw, via, via.title || via.target)
  if (!c?.kind) return null
  const endpoint = c.kind === 'clickhouse' ? clickHouseEndpoint(sw) : dbEndpoint(sw, defaultPort[c.kind])
  return { ...c, from: { sw, via, host, endpoint } }
}

/** 从服务器上读到的数据库账号密码（engine.DBCred） */
/** found：有可以填的密码；verified：经服务器登录试过，能登录 */
export interface DbCred { user?: string; password?: string; found: boolean; verified?: boolean; from?: string; note?: string }

/** 从服务器上读数据库的账号密码（容器的环境变量、redis.conf、~/.my.cnf……；Ferry 装的用安装时保存的） */
export async function dbCreds(from: DbFrom): Promise<DbCred> {
  const { sw, via, endpoint } = from
  // 容器里的端口：试密码时直接连容器（端口映射到主机的也一样）
  let inner = (sw.inner ?? []).map((l) => Number(l.slice(l.lastIndexOf(':') + 1))).filter((p) => p > 0)
  const kind = softwareDbKind.get(sw.kind ?? '')
  const def = kind === 'clickhouse' && endpoint.ssh.port === 9440 ? 9440 : kind ? defaultPort[kind] : 0
  if (kind === 'clickhouse') inner = inner.filter((p) => p === 9000 || p === 9440)
  // 不知道容器里的端口时（只读到了映射到主机的端口）按默认端口试：官方镜像都用默认端口
  const innerPort = sw.via === 'docker' && sw.container ? (inner.includes(def) ? def : inner[0] ?? def) : undefined
  const cred = { kind: sw.kind, container: sw.via === 'docker' ? sw.container : undefined, unit: sw.unit, pid: sw.pid,
    port: endpoint.ssh.container ? undefined : endpoint.ssh.port, innerPort: innerPort ?? (endpoint.ssh.container ? endpoint.ssh.port : undefined),
    instance: sw.instance, account: sw.account }
  return call<DbCred>(['db', 'creds'], { FERRY_DB_REQ: JSON.stringify({ via: { config: via.config, target: via.target }, cred }) })
}

export interface DbPasswordRequest {
  conn: DbConn
  rejected: boolean
  resolve: (ok: boolean) => void
  cancel?: () => void
}

/** 要用户填数据库密码（队列化管理，避免并发覆盖导致前一个 Promise 永久悬起）。 */
export const dbPasswordRequest = queuedRequest<DbPasswordRequest>({
  key: (r) => r.conn.id,
  merge: (first, next) => {
    if (next.rejected) first.rejected = true
    const prevResolve = first.resolve
    const nextResolve = next.resolve
    first.resolve = (ok: boolean) => { prevResolve(ok); nextResolve(ok) }
    const prevCancel = first.cancel
    const nextCancel = next.cancel
    if (nextCancel && prevCancel !== nextCancel) {
      first.cancel = () => { prevCancel?.(); nextCancel() }
    }
  },
})

interface CleanupStatus { pendingCount?: number; cleanupWarning?: string }
export const pendingCredentials = ref(0)
let connGeneration = 0

export async function retryCredentialCleanup() {
  const status = await call<CleanupStatus>(['db', 'cleanup-credentials'])
  connGeneration++
  pendingCredentials.value = status.pendingCount ?? 0
  return status.cleanupWarning
}

export async function loadDbConns() {
  const generation = connGeneration
  const r = await call<{ connections: DbConn[]; opened: string[] } & CleanupStatus>(['db', 'list'])
  if (generation !== connGeneration) return
  dbConns.value = r.connections
  pendingCredentials.value = r.pendingCount ?? 0
  setOpened(r.opened)
}

/** 只更新哪些连接连着（10 分钟没用会自动断开：抽屉开着时隔一会儿看一次） */
export async function refreshDbOpened() {
  const generation = connGeneration
  const r = await call<{ opened: string[] } & CleanupStatus>(['db', 'list'])
  if (generation !== connGeneration) return
  pendingCredentials.value = r.pendingCount ?? 0
  setOpened(r.opened)
}

function setOpened(ids: string[]) {
  const now = new Set(ids)
  for (const k of Object.keys(dbOpened)) if (!now.has(k)) delete dbOpened[k]
  for (const id of ids) dbOpened[id] = true
  for (const k of Object.keys(dbOpenedDbs)) if (!now.has(k.split(DB_SEP)[0])) delete dbOpenedDbs[k]
}

/** 打开过的库（树上展开过）：「连接 ID + 库名」；连接断开时一起清掉 */
export const dbOpenedDbs = reactive<Record<string, boolean>>({})
const DB_SEP = '\u0001'
export function markDbOpened(id: string, db: string, on = true) {
  if (on) dbOpenedDbs[id + DB_SEP + db] = true
  else delete dbOpenedDbs[id + DB_SEP + db]
}
export function isDbOpened(id: string, db: string) {
  return !!dbOpened[id] && !!dbOpenedDbs[id + DB_SEP + db]
}
function forgetDbs(id: string) {
  for (const k of Object.keys(dbOpenedDbs)) if (k.split(DB_SEP)[0] === id) delete dbOpenedDbs[k]
}

function reqEnv(req: DbReq, extra: Record<string, string> = {}): Record<string, string> {
  return { FERRY_DB_REQ: JSON.stringify(req), ...extra }
}

/** 弹出主机公钥核对、SSH 密码框：处理好了（retry 被调用）为 true；未完成被关闭/取消（cancel 被调用）为 false。 */
function ask<T extends { retry?: () => void; cancel?: () => void }>(r: Ref<T | null>, item: T): Promise<boolean> {
  return new Promise((resolve) => {
    let settled = false
    const finish = (ok: boolean) => {
      if (settled) return
      settled = true
      resolve(ok)
    }
    item.retry = () => finish(true)
    item.cancel = () => finish(false)
    r.value = item
  })
}

/** 该 db 子命令是否纯本地执行（不打开远端数据库连接，不应把连接标为已连接）。 */
export function isLocalDbSubcommand(sub: string): boolean {
  return isLocalOnlyCommand(['db', sub])
}

function normConfigPath(p: string): string {
  const norm = p.replace(/\\/g, '/').replace(/\/+/g, '/').replace(/\/$/, '')
  return /^[A-Z]:\//.test(norm) ? norm[0].toLowerCase() + norm.slice(1) : norm
}

function sameVia(a?: DbVia | null, b?: DbVia | null): boolean {
  if (!a || !b) return false
  return normConfigPath(a.config) === normConfigPath(b.config) && a.target === b.target
}

function dedupeVias(list: readonly (DbVia | null | undefined)[]): DbVia[] {
  const out: DbVia[] = []
  for (const v of list) {
    if (!v?.config || !v?.target) continue
    if (!out.some((x) => sameVia(x, v))) out.push(v)
  }
  return out
}

function parseHostPort(raw: string): { host: string; port: number } | null {
  const s = raw.trim()
  if (!s) return null
  if (s.startsWith('[')) {
    const close = s.indexOf(']')
    if (close < 0) return null
    const host = s.slice(1, close).toLowerCase()
    const rest = s.slice(close + 1)
    const port = rest.startsWith(':') ? Number(rest.slice(1)) || 22 : 22
    return { host, port }
  }
  const lastColon = s.lastIndexOf(':')
  if (lastColon > 0 && s.indexOf(':') === lastColon) {
    const port = Number(s.slice(lastColon + 1))
    if (Number.isInteger(port) && port > 0) return { host: s.slice(0, lastColon).toLowerCase(), port }
  }
  return { host: s.toLowerCase(), port: 22 }
}

function parseSecretAccount(account?: string): { user: string; host: string; port: number } | null {
  if (!account) return null
  const kindSep = account.indexOf(':')
  if (kindSep < 0) return null
  const kind = account.slice(0, kindSep).toLowerCase()
  if (kind !== 'password' && kind !== 'sudo' && kind !== 'mfa') return null
  const rest = account.slice(kindSep + 1)
  const at = rest.indexOf('@')
  if (at < 0) return null
  const user = rest.slice(0, at)
  const hostPort = rest.slice(at + 1)
  const lastColon = hostPort.lastIndexOf(':')
  if (lastColon < 0) return null
  const port = Number(hostPort.slice(lastColon + 1))
  if (!Number.isInteger(port) || port <= 0) return null
  const host = hostPort.slice(0, lastColon).replace(/^\[|\]$/g, '').toLowerCase()
  return { user, host, port }
}

function parsePassphraseKey(detail?: ErrorDetail): string | null {
  if (detail?.account) {
    const sep = detail.account.indexOf(':')
    if (sep > 0 && detail.account.slice(0, sep).toLowerCase() === 'passphrase') {
      const rest = detail.account.slice(sep + 1).trim()
      if (rest) return rest
    }
  }
  if (detail?.kind?.startsWith('passphrase-') && detail.key?.trim()) {
    return detail.key.trim()
  }
  return null
}

function normKeyPath(p: string): string {
  const s = p.trim().replace(/\\/g, '/').replace(/\/+/g, '/').replace(/\/$/, '')
  return /^[A-Z]:\//.test(s) ? s[0].toLowerCase() + s.slice(1) : s
}

function keyBaseName(p: string): string {
  const i = p.lastIndexOf('/')
  return i >= 0 ? p.slice(i + 1) : p
}

function matchIdentityFile(identityFile: string, configDir: string, wantKey: string): 'exact' | 'tilde' | 'basename' | null {
  const cand = normKeyPath(identityFile)
  const want = normKeyPath(wantKey)
  if (!cand || !want) return null
  if (cand === want) return 'exact'
  if (cand.startsWith('~/')) {
    const suffix = cand.slice(2)
    if (suffix && want.endsWith('/' + suffix)) return 'tilde'
  }
  if (!cand.startsWith('/') && !/^[a-z]:\//.test(cand) && configDir) {
    const joined = normKeyPath(configDir + '/' + cand.replace(/^\.\//, ''))
    if (joined === want) return 'exact'
  }
  const candBase = keyBaseName(cand)
  const wantBase = keyBaseName(want)
  if (candBase && candBase === wantBase) return 'basename'
  return null
}

function jumpMatchesAddr(
  jump: NonNullable<Inspect['targets'][number]['local']>['jump'] | undefined,
  wantAddr: { host: string; port: number },
  allTargets?: Inspect['targets'],
): boolean {
  if (!jump) return false
  if (typeof jump === 'string') {
    const trimmed = jump.trim()
    if (!trimmed) return false
    const at = trimmed.indexOf('@')
    const hp = parseHostPort(at >= 0 ? trimmed.slice(at + 1) : trimmed)
    if (hp && hp.host === wantAddr.host && hp.port === wantAddr.port) return true
    const refTarget = allTargets?.find((t) => t.name === trimmed)
    if (refTarget) {
      const h = refTarget.host.replace(/^\[|\]$/g, '').toLowerCase()
      return h === wantAddr.host && (refTarget.port || 22) === wantAddr.port
    }
    return false
  }
  if (jump.host) {
    const h = jump.host.replace(/^\[|\]$/g, '').toLowerCase()
    if (h === wantAddr.host && (jump.port || 22) === wantAddr.port) return true
  }
  if (jump.ref) {
    const refTarget = allTargets?.find((t) => t.name === jump.ref)
    if (refTarget) {
      const h = refTarget.host.replace(/^\[|\]$/g, '').toLowerCase()
      return h === wantAddr.host && (refTarget.port || 22) === wantAddr.port
    }
  }
  return false
}

/** 收集单次 dbCall / dbRun 涉及的全部候选 SSH 隧道（含 migrate-plan 目标端）。 */
export function collectCallVias(conn: DbConn | undefined, req?: DbReq): DbVia[] {
  const list: (DbVia | null | undefined)[] = [conn?.via]
  if (req?.migration?.targetConn) {
    const targetConn = dbConns.value.find((c) => c.id === req.migration!.targetConn)
    if (targetConn?.via) list.push(targetConn.via)
  }
  return dedupeVias(list)
}

/** 收集 dbNativePlan 涉及的全部候选 SSH 隧道（按后端打开顺序：中转/容器源端、目标端、执行服务器）。 */
export function collectNativePlanVias(conn: DbConn, request: DbNativeMigrationOptions): DbVia[] {
  const worker = request.worker
  const list: (DbVia | null | undefined)[] = []
  const addEndpointVia = (c?: DbConn) => {
    if (!c?.via) return
    const needsTunnel = (!sameVia(c.via, worker) && !!request.relay) || !!c.container
    if (needsTunnel) list.push(c.via)
  }
  addEndpointVia(conn)
  const targetConn = request.targetConn ? dbConns.value.find((c) => c.id === request.targetConn) : undefined
  addEndpointVia(targetConn)
  list.push(worker)
  return dedupeVias(list)
}

/** 根据后端错误详情从候选 SSH 隧道列表中精准定位应弹窗认证/信任的服务器配置。 */
export async function resolveRetryVia(
  candidates: readonly DbVia[],
  detail?: ErrorDetail,
  inspectConfig: (config: string) => Promise<Inspect | null> = (config) =>
    call<Inspect>(['inspect', '-c', config]).catch(() => null),
  opts?: { fallbackToFirst?: boolean },
): Promise<DbVia | undefined> {
  const fallbackToFirst = opts?.fallbackToFirst ?? true
  // 1) 后端若直接带回权威 config（及 target），优先精确匹配（包括跳板机未知主机、同名目标私钥口令与跨隧道场景）
  if (detail?.config) {
    const wantCfg = normConfigPath(detail.config)
    const byCfg = candidates.filter((v) => normConfigPath(v.config) === wantCfg && (!detail.target || v.target === detail.target))
    if (byCfg.length === 1) return byCfg[0]
    if (detail.target && byCfg.length === 0) {
      return { config: detail.config, target: detail.target }
    }
  }
  if (!candidates.length) return undefined
  if (candidates.length === 1) return candidates[0]
  let pool = [...candidates]
  if (detail?.config) {
    const wantCfg = normConfigPath(detail.config)
    const byCfg = pool.filter((v) => normConfigPath(v.config) === wantCfg && (!detail.target || v.target === detail.target))
    if (byCfg.length === 1) return byCfg[0]
    if (byCfg.length > 1) pool = byCfg
  }
  // 2) NeedError / UnknownHostError 携带 target：不同 target 名可直接唯一命中，无需本地 inspect
  if (detail?.target) {
    const byTarget = pool.filter((v) => v.target === detail.target)
    if (byTarget.length === 1) return byTarget[0]
    if (byTarget.length > 1) pool = byTarget
  }
  // 3) 多个候选（如 UnknownHostError 或跨项目同名 target）：通过纯本地 inspect 核对 host:port / user / identityFile / jump
  const wantAddr = detail?.addr ? parseHostPort(detail.addr) : null
  const wantAccount = parseSecretAccount(detail?.account)
  const wantKey = parsePassphraseKey(detail)
  if (wantAddr || wantAccount || wantKey) {
    const cache = new Map<string, Inspect | null>()
    const matches: { via: DbVia; untrusted: boolean; rank: number }[] = []
    for (const v of pool) {
      const cfgKey = normConfigPath(v.config)
      let ins = cache.get(cfgKey)
      if (ins === undefined) {
        ins = await inspectConfig(v.config)
        cache.set(cfgKey, ins)
      }
      const target = ins?.targets?.find((t) => t.name === v.target)
      if (!target) continue
      const host = target.host.replace(/^\[|\]$/g, '').toLowerCase()
      const port = target.port || 22
      if (wantAddr && host === wantAddr.host && port === wantAddr.port) {
        matches.push({ via: v, untrusted: !detail?.fingerprint || target.hostKey !== detail.fingerprint, rank: 3 })
      } else if (wantAddr && detail?.jump && jumpMatchesAddr(target.local?.jump, wantAddr, ins?.targets)) {
        matches.push({ via: v, untrusted: true, rank: 2 })
      } else if (wantAccount && host === wantAccount.host && port === wantAccount.port && (!wantAccount.user || target.user === wantAccount.user)) {
        matches.push({ via: v, untrusted: true, rank: 3 })
      } else if (wantKey) {
        const idFile = target.identityFile || target.local?.identityFile || ''
        const tier = matchIdentityFile(idFile, ins?.dir ?? '', wantKey)
        if (tier) {
          matches.push({ via: v, untrusted: true, rank: tier === 'exact' ? 3 : tier === 'tilde' ? 2 : 1 })
        }
      }
    }
    if (matches.length) {
      const bestRank = Math.max(...matches.map((m) => m.rank))
      const top = matches.filter((m) => m.rank === bestRank)
      if (top.length === 1) return top[0].via
      // basename 兜底仅在唯一命中时采用；精确/波浪号级别多匹配时优先选未信任项
      if (bestRank >= 2) {
        if (fallbackToFirst) return top.find((m) => m.untrusted)?.via ?? top[0].via
        const untrusted = top.filter((m) => m.untrusted)
        if (untrusted.length === 1) return untrusted[0].via
      }
    }
  }
  return fallbackToFirst ? pool[0] : undefined
}

/** 连接问题（主机公钥、SSH 密码、数据库密码）先请用户处理，处理好了再试一次。 */
async function withRetry<T>(
  conn: DbConn | undefined,
  run: () => Promise<T>,
  tries = 3,
  vias?: readonly DbVia[],
): Promise<T> {
  const candidates = dedupeVias(vias ?? (conn?.via ? [conn.via] : []))
  const maxTries = Math.max(tries, candidates.length > 1 ? candidates.length * 2 + 2 : tries)
  for (let i = 0; ; i++) {
    try {
      return await run()
    } catch (e) {
      if (!(e instanceof FerryError) || i >= maxTries) throw e
      const d = e.detail
      if (conn && (d?.kind === 'db-password-required' || d?.kind === 'db-password-rejected')) {
        const passwordConn = dbConns.value.find(c => c.id === d.id) ?? conn
        const ok = await new Promise<boolean>((resolve) => {
          let settled = false
          const finish = (v: boolean) => { if (!settled) { settled = true; resolve(v) } }
          dbPasswordRequest.value = { conn: passwordConn, rejected: d.kind === 'db-password-rejected', resolve: finish, cancel: () => finish(false) }
        })
        if (!ok) throw new FerryError('没有填密码', d)
        continue
      }
      if (candidates.length && e.unknownHost) {
        const via = await resolveRetryVia(candidates, d)
        if (!via) throw e
        const ok = await ask(trustRequest, { target: via.target, config: via.config })
        if (!ok) throw e
        continue
      }
      if (candidates.length && d && isSecretKind(d.kind)) {
        const via = await resolveRetryVia(candidates, d)
        if (!via) throw e
        const ok = await ask(secretRequest as Ref<{ detail: ErrorDetail; config: string; retry?: () => void; cancel?: () => void } | null>, { detail: d as ErrorDetail, config: via.config })
        if (!ok) throw e
        continue
      }
      throw e
    }
  }
}

/** 调用 ferry db <sub> <连接> [库]，自动处理要密码、核对主机公钥的情况。 */
export async function dbCall<T>(conn: DbConn, sub: string, db: string | undefined, req: DbReq = {}): Promise<T> {
  const r = await withRetry(
    conn,
    () => call<T>(['db', sub, conn.id, ...(db !== undefined ? [db] : [])], reqEnv(req)),
    3,
    collectCallVias(conn, req),
  )
  if (!isLocalDbSubcommand(sub)) dbOpened[conn.id] = true
  return r
}

export function dbNativePlan(conn: DbConn, db: string, request: DbNativeMigrationOptions): Promise<DbNativeMigrationPlan> {
  return withRetry(
    conn,
    () => call<DbNativeMigrationPlan>(['db', 'native-plan', conn.id, db], reqEnv({ nativeMigration: request })),
    3,
    collectNativePlanVias(conn, request),
  )
}

// 批次错误可能包含已生效的写入。保留逐句结果，不进入凭证重试。
export class QueryBatchError extends Error {
  constructor(message: string, public results: DbResult[]) { super(message) }
}

/** 能取消的调用（查询、导出、SQL 预检、表加载）。 */
export function dbRun<T>(
  conn: DbConn,
  sub: string,
  db: string | undefined,
  req: DbReq,
  onInfo?: (msg: string) => void,
  onProgress?: (p: { label: string; done: number; total: number }) => void,
): { done: Promise<T>; cancel: () => void } {
  let current: { kill: () => Promise<void> } | null = null
  let canceled = false
  const done = withRetry(conn, async () => {
    if (canceled) throw new FerryError('已取消')
    const p = ferry<T>(
      ['db', sub, conn.id, ...(db !== undefined ? [db] : [])],
      (l) => {
        if (l.kind === 'info' && l.msg) onInfo?.(l.msg)
        else if (l.kind === 'progress' && l.done !== undefined && l.total !== undefined) {
          onProgress?.({ label: l.label ?? '', done: l.done, total: l.total })
        }
      },
      reqEnv(req),
    )
    current = p
    const r = await p.done
    if (canceled) throw new FerryError('已取消')
    if (!r.ok && sub === 'query') {
      const results = (r.data as { results?: DbResult[] } | undefined)?.results
      if (results?.length) throw new QueryBatchError(r.error ?? 'SQL 批次未全部成功', results)
    }
    if (!r.ok) throw new FerryError(r.error ?? '未知错误', r.detail)
    return r.data as T
  }, 3, collectCallVias(conn, req)).then((r) => {
    if (!isLocalDbSubcommand(sub)) dbOpened[conn.id] = true
    return r
  })
  return { done, cancel: () => { canceled = true; void current?.kill() } }
}

/** 表列表共享缓存（按连接 ID + 库名）：解决左侧树展开与右侧「对象」面板同时触发重复全库 tables 查询的问题。 */
export interface DbTablesCache {
  fetch(conn: DbConn, db: string, opts?: { detail?: boolean; force?: boolean }): Promise<DbTable[]>
  invalidate(connId?: string, db?: string): void
  getRows(connId: string, db: string, schema: string | undefined, table: string): number | undefined
}

export function createTableCache(
  fetcher: (conn: DbConn, db: string, detail: boolean) => Promise<DbTable[]>,
  ttlMs = 30_000,
  now: () => number = () => Date.now(),
): DbTablesCache {
  type Entry = { tables: DbTable[]; detail: boolean; at: number }
  type Flight = { promise: Promise<DbTable[]>; detail: boolean; gen: number }
  const cache = new Map<string, Entry>()
  const inflight = new Map<string, Flight>()
  let gen = 0
  const keyOf = (connId: string, db: string) => `${connId}${DB_SEP}${db}`

  function invalidate(connId?: string, db?: string) {
    gen++
    if (!connId) {
      cache.clear()
      inflight.clear()
      return
    }
    if (db !== undefined) {
      const k = keyOf(connId, db)
      cache.delete(k)
      inflight.delete(k)
      return
    }
    const prefix = connId + DB_SEP
    for (const k of cache.keys()) if (k.startsWith(prefix)) cache.delete(k)
    for (const k of inflight.keys()) if (k.startsWith(prefix)) inflight.delete(k)
  }

  async function fetch(conn: DbConn, db: string, opts: { detail?: boolean; force?: boolean } = {}): Promise<DbTable[]> {
    const wantDetail = !!opts.detail
    const k = keyOf(conn.id, db)
    if (!opts.force) {
      const hit = cache.get(k)
      if (hit && now() - hit.at <= ttlMs && (!wantDetail || hit.detail)) {
        return hit.tables
      }
      const cur = inflight.get(k)
      if (cur && (!wantDetail || cur.detail)) {
        return cur.promise
      }
    }
    const myGen = gen
    const p = fetcher(conn, db, wantDetail).then(
      (tables) => {
        if (inflight.get(k)?.promise === p) inflight.delete(k)
        if (gen === myGen) {
          const prev = cache.get(k)
          // 保留更完整的 detail 缓存不被低信息量结果降级覆盖（除非强制刷新）
          if (opts.force || !prev || wantDetail || !prev.detail || now() - prev.at > ttlMs) {
            cache.set(k, { tables, detail: wantDetail, at: now() })
          }
        }
        return tables
      },
      (err) => {
        if (inflight.get(k)?.promise === p) inflight.delete(k)
        throw err
      },
    )
    inflight.set(k, { promise: p, detail: wantDetail, gen: myGen })
    return p
  }

  function getRows(connId: string, db: string, schema: string | undefined, table: string): number | undefined {
    const hit = cache.get(keyOf(connId, db))
    if (!hit) return undefined
    const found = hit.tables.find((t) => t.name === table && (!schema || !t.schema || t.schema === schema))
    return typeof found?.rows === 'number' ? found.rows : undefined
  }

  return { fetch, invalidate, getRows }
}

const tableCache = createTableCache(async (conn, db, detail) => {
  const r = await dbCall<{ tables: DbTable[] }>(conn, 'tables', db, detail ? { detail: true } : {})
  return r.tables
})

export function fetchDbTables(conn: DbConn, db: string, opts?: { detail?: boolean; force?: boolean }): Promise<DbTable[]> {
  return tableCache.fetch(conn, db, opts)
}

const schemaColsCache = new Map<string, { columns: Record<string, string[]>; at: number }>()
const schemaColsInflight = new Map<string, Promise<Record<string, string[]>>>()
const SCHEMA_COLS_TTL_MS = 60_000

/** 单次往返批量拉取库中全部表/视图列名（供 SQL 补全共享复用，替代逐表 30+ 次 N+1 查询）。 */
export function fetchDbSchemaColumns(conn: DbConn, db: string, force = false): Promise<Record<string, string[]>> {
  const k = `${conn.id}${DB_SEP}${db}`
  if (!force) {
    const hit = schemaColsCache.get(k)
    if (hit && Date.now() - hit.at <= SCHEMA_COLS_TTL_MS) return Promise.resolve(hit.columns)
    const cur = schemaColsInflight.get(k)
    if (cur) return cur
  }
  const p = dbCall<{ columns?: Record<string, string[]> }>(conn, 'columns', db)
    .then((r) => {
      if (schemaColsInflight.get(k) === p) schemaColsInflight.delete(k)
      const cols = r?.columns ?? {}
      schemaColsCache.set(k, { columns: cols, at: Date.now() })
      return cols
    })
    .catch((err) => {
      if (schemaColsInflight.get(k) === p) schemaColsInflight.delete(k)
      throw err
    })
  schemaColsInflight.set(k, p)
  return p
}

export function invalidateDbTables(connId?: string, db?: string) {
  tableCache.invalidate(connId, db)
  if (!connId) {
    schemaColsCache.clear()
    schemaColsInflight.clear()
    return
  }
  if (db !== undefined) {
    const k = `${connId}${DB_SEP}${db}`
    schemaColsCache.delete(k)
    schemaColsInflight.delete(k)
    return
  }
  const prefix = connId + DB_SEP
  for (const k of schemaColsCache.keys()) if (k.startsWith(prefix)) schemaColsCache.delete(k)
  for (const k of schemaColsInflight.keys()) if (k.startsWith(prefix)) schemaColsInflight.delete(k)
}

export function getCachedTableRows(connId: string, db: string, schema: string | undefined, table: string): number | undefined {
  return tableCache.getRows(connId, db, schema, table)
}

/** 保存连接（新建时 id 为空）。password 为 undefined 表示不改密码。 */
export async function saveDbConn(c: Partial<DbConn>, password?: string, aiPassword?: string) {
  const env: Record<string, string> = { FERRY_DB_CONN: JSON.stringify(c) }
  if (password) env.FERRY_DB_NEW_PASSWORD = password
  if (aiPassword) env.FERRY_DB_NEW_AI_PASSWORD = aiPassword
  const { pendingCount, cleanupWarning, ...saved } = await withRetry(undefined, () => call<DbConn & CleanupStatus>(['db', 'save'], env))
  connGeneration++
  pendingCredentials.value = pendingCount ?? 0
  dbConns.value = [...dbConns.value.filter(item => item.id !== saved.id), saved]
  if (password !== undefined) {
    if (password && !saved.savePassword) setSessionCredential(passwordEnv(saved.id), password)
    else clearSessionCredential(passwordEnv(saved.id))
  } else if (saved.savePassword) {
    clearSessionCredential(passwordEnv(saved.id))
  }
  delete dbOpened[saved.id]
  forgetDbs(saved.id)
  invalidateDbTables(saved.id)
  return { saved, warning: await refreshAfterCommit(cleanupWarning) }
}

// 已提交的变更先同步到本地。即使刷新失败，也不能让用户再次提交表单。
async function refreshAfterCommit(...warnings: (string | undefined)[]) {
  try { await loadDbConns() } catch { warnings.push('列表刷新失败，请稍后刷新') }
  return warnings.filter(Boolean).join('。')
}

/** 测试连接（不保存），返回版本和库。 */
export async function testDbConn(c: Partial<DbConn>, password?: string, aiPassword?: string): Promise<{ version: string; databases: DbDatabase[]; encrypted?: boolean; viaSSH?: boolean }> {
  const env: Record<string, string> = { FERRY_DB_CONN: JSON.stringify(c) }
  if (aiPassword) env.FERRY_DB_NEW_AI_PASSWORD = aiPassword
  if (password) env.FERRY_DB_NEW_PASSWORD = password
  else if (c.id && sessionEnv[passwordEnv(c.id)]) env.FERRY_DB_NEW_PASSWORD = sessionEnv[passwordEnv(c.id)]
  return withRetry({ ...(c as DbConn) }, () => call(['db', 'test'], env), 2)
}

/** 可取消的连接测试（测试慢连/错误端口/休眠隧道时可随时中止）。 */
export function testDbConnRun(
  c: Partial<DbConn>,
  password?: string,
  aiPassword?: string,
): { done: Promise<{ version: string; databases: DbDatabase[]; encrypted: boolean; viaSSH: boolean }>; cancel: () => void } {
  const env: Record<string, string> = { FERRY_DB_CONN: JSON.stringify(c) }
  if (aiPassword) env.FERRY_DB_NEW_AI_PASSWORD = aiPassword
  if (password) env.FERRY_DB_NEW_PASSWORD = password
  else if (c.id && sessionEnv[passwordEnv(c.id)]) env.FERRY_DB_NEW_PASSWORD = sessionEnv[passwordEnv(c.id)]
  let current: { kill: () => Promise<void> } | null = null
  let canceled = false
  const done = withRetry({ ...(c as DbConn) }, async () => {
    if (canceled) throw new FerryError('已取消')
    const p = ferry<{ version: string; databases: DbDatabase[]; encrypted: boolean; viaSSH: boolean }>(['db', 'test'], undefined, env)
    current = p
    const r = await p.done
    if (canceled) throw new FerryError('已取消')
    if (!r.ok) throw new FerryError(r.error ?? '未知错误', r.detail)
    return r.data as { version: string; databases: DbDatabase[]; encrypted: boolean; viaSSH: boolean }
  }, 2)
  return { done, cancel: () => { canceled = true; void current?.kill() } }
}

export async function removeDbConn(id: string) {
  const status = await call<CleanupStatus>(['db', 'remove', id])
  connGeneration++
  pendingCredentials.value = status.pendingCount ?? 0
  dbConns.value = dbConns.value.filter(item => item.id !== id)
  delete dbOpened[id]
  forgetDbs(id)
  clearSessionCredential(passwordEnv(id))
  invalidateDbTables(id)
  let warning: string | undefined
  try { removeQueryHistory(id) } catch { warning = '查询历史或草稿未完全清除，请检查本地存储' }
  return refreshAfterCommit(status.cleanupWarning, warning)
}

export async function closeDbConn(id: string) {
  await call(['db', 'close', id])
  closeQueryHistory(id)
  delete dbOpened[id]
  forgetDbs(id)
  invalidateDbTables(id)
}

export function closeDbSession(id: string, session: string) {
  void call(['db', 'close', id], reqEnv({ session })).catch(() => {})
}

/** 软件页的一项 → 新连接的默认值（经这台服务器连）。 */
export function connFromSoftware(sw: Software, via: DbVia, server: string): Partial<DbConn> | null {
  const kind = softwareDbKind.get(sw.kind ?? '')
  if (!kind) return null
  const c: Partial<DbConn> = { kind, via, user: defaultUser[kind], name: `${sw.name} · ${server}`, savePassword: true }
  const l = sw.listen?.[0]
  if (kind === 'clickhouse') {
    const { ssh } = clickHouseEndpoint(sw)
    Object.assign(c, ssh)
    if (ssh.port === 9440) c.tls = 'verify'
  } else if (l) {
    const i = l.lastIndexOf(':')
    const host = l.slice(0, i).replace(/^\[|\]$/g, '')
    c.port = Number(l.slice(i + 1)) || defaultPort[kind]
    c.host = !host || host === '0.0.0.0' || host === '::' || host === '*' ? '127.0.0.1' : host
  } else if (sw.container && sw.inner?.length) {
    const l2 = sw.inner[0]
    c.container = sw.container
    c.port = Number(l2.slice(l2.lastIndexOf(':') + 1)) || defaultPort[kind]
    c.host = ''
  } else {
    c.host = '127.0.0.1'
    c.port = defaultPort[kind]
  }
  if (sw.instance) {
    c.software = sw.instance
    if (sw.account && kind !== 'redis') c.user = sw.account
  }
  if (dbCapabilities[kind].limitedDesktop) c.readOnly = true
  return c
}

export function isDbSoftware(sw: Software): boolean {
  return softwareDbKind.has(sw.kind ?? '')
}

/** 单元格的文字（显示、复制用） */
export function cellText(v: DbCell): string {
  if (v === null) return 'NULL'
  if (typeof v === 'string') return v
  if ('bin' in v) return `(二进制 ${v.bin} 字节) 0x${v.hex}${v.bin > v.hex.length / 2 ? '…' : ''}`
  return v.cut + '…'
}

export function humanSize(n?: number): string {
  if (n === undefined || n === null) return ''
  if (n < 1024) return `${n} B`
  if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KB`
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(1)} MB`
  return `${(n / 1024 ** 3).toFixed(2)} GB`
}

/** 粗看一条语句有没有危险（不带 WHERE 的 UPDATE / DELETE、DROP、TRUNCATE）：执行前多问一句 */
/** 这些语句危险在哪（删表、清空、不带 WHERE 的删改、删列）：交给 ferry 按数据库的语法拆语句、判断，和 AI 改动的确认框同一套规则。 */
export async function sqlDangers(conn: DbConn, what: { sql?: string; stmts?: string[] }): Promise<string[]> {
  return (await sqlCheck(conn, what)).dangers
}

/** 危险在哪，和按语法拆开后一共几条语句。 */
export async function sqlCheck(conn: DbConn, what: { sql?: string; stmts?: string[] }): Promise<{ dangers: string[]; count: number }> {
  const r = await call<{ dangers: string[]; count: number }>(['db', 'danger', conn.id], reqEnv(what))
  return { dangers: r.dangers ?? [], count: r.count }
}

/** 执行改动前给用户看要执行的语句 */
export const sqlConfirm = ref<{ title: string; conn: DbConn; stmts: string[]; note?: string; okText?: string; whole?: boolean; resolve: (ok: boolean) => void } | null>(null)

/** whole：每条都是完整的一条（建函数、存储过程，里面有分号），不再按分号拆开数、也不标危险 */
export function confirmSql(conn: DbConn, title: string, stmts: string[], opts: { note?: string; okText?: string; whole?: boolean; signal?: AbortSignal } = {}): Promise<boolean> {
  const { signal, ...display } = opts
  if (signal?.aborted || sqlConfirm.value) return Promise.resolve(false)
  return new Promise((resolve) => {
    const finish = (ok: boolean) => {
      signal?.removeEventListener('abort', abort)
      resolve(ok)
    }
    const abort = () => {
      if (sqlConfirm.value?.resolve === finish) sqlConfirm.value = null
      finish(false)
    }
    signal?.addEventListener('abort', abort, { once: true })
    sqlConfirm.value = { title, conn, stmts, ...display, resolve: finish }
  })
}

/**
 * 右键菜单：在菜单外按下鼠标（含右键另一处）、按 Esc、滚动、切到别的窗口时关闭。
 * 用捕获阶段监听：抽屉、对话框会拦住冒泡的 click，冒泡阶段收不到。返回取消监听的函数。
 */
export function closeOnOutside(inside: (t: Node) => boolean, close: () => void): () => void {
  const done = () => { off(); close() }
  const down = (e: Event) => { if (!inside(e.target as Node)) done() }
  const key = (e: KeyboardEvent) => { if (e.key === 'Escape') { e.stopPropagation(); done() } }
  const wheel = (e: Event) => { if (!inside(e.target as Node)) done() }
  function off() {
    document.removeEventListener('pointerdown', down, true)
    document.removeEventListener('keydown', key, true)
    document.removeEventListener('wheel', wheel, true)
    window.removeEventListener('blur', done)
    window.removeEventListener('resize', done)
  }
  document.addEventListener('pointerdown', down, true)
  document.addEventListener('keydown', key, true)
  document.addEventListener('wheel', wheel, true)
  window.addEventListener('blur', done)
  window.addEventListener('resize', done)
  return off
}

/** 导出一张表（或整个库 / 模式：table 为空）：csv、insert 只导出数据（按当前的筛选、排序），struct 只导出结构，dump 导出结构和数据 */
export type ExportKind = 'csv' | 'insert' | 'struct' | 'dump' | 'csv-null'
export const exportLabels: Record<ExportKind, string> = {
  csv: '导出数据为 CSV（Excel 能打开）',
  'csv-null': '导出 CSV（用 \\N 表示 NULL，保留空串）',
  insert: '导出数据为 SQL（INSERT 语句）',
  struct: '导出结构（建表语句）',
  dump: '导出结构和数据',
}
/** 各引擎默认模式名（SQL Server 为 dbo，达梦为当前登录用户大写形式，PostgreSQL / 金仓为 public）。 */
export function defaultSchemaOf(conn: Pick<DbConn, 'kind' | 'user'>): string {
  if (conn.kind === 'sqlserver') return 'dbo'
  if (conn.kind === 'dm') {
    const u = conn.user?.trim() || 'SYSDBA'
    return u.length > 2 && u.startsWith('"') && u.endsWith('"') ? u.slice(1, -1) : u.toUpperCase()
  }
  return 'public'
}

export async function exportTo(conn: DbConn, db: string, what: { schema?: string; table?: string }, kind: ExportKind, browse: Pick<DbReq, 'where' | 'filters' | 'sorts'> = {}) {
  const { pickSaveFile, reveal } = await import('./platform')
  const { ElMessage } = await import('element-plus')
  const base = what.table || (what.schema && what.schema !== defaultSchemaOf(conn) ? `${db}.${what.schema}` : db) || conn.name
  const ext = kind === 'csv' || kind === 'csv-null' ? 'csv' : 'sql'
  const suffix = kind === 'struct' ? '_结构' : kind === 'dump' ? '_结构和数据' : ''
  const out = await pickSaveFile(`导出 ${base}`, `${base}${suffix}.${ext}`, ext === 'csv' ? 'CSV 表格' : 'SQL 文件', [ext])
  if (!out) return
  const sub = kind === 'struct' || kind === 'dump' ? 'dump' : 'export'
  const req: DbReq = sub === 'dump'
    ? { schema: what.schema, tables: what.table ? [what.table] : [], literalTables: true, data: kind === 'dump', out }
    : { schema: what.schema, table: what.table, format: ext, nullMarker: kind === 'csv-null', out, ...browse }
  const title = `${kind === 'struct' ? '导出结构' : kind === 'dump' ? '导出结构和数据' : '导出数据'}：${conn.name} / ${db ? db + ' / ' : ''}${what.table ?? what.schema ?? ''}`
  startTask(title, ['db', sub, conn.id, db], (t) => {
    if (t.status === 'ok') {
      const omissions = (t.data as { omissions?: string[] } | undefined)?.omissions
      if (omissions?.length) ElMessage.warning(`已导出，但有 ${omissions.length} 项遗漏，请查看任务详情`)
      else ElMessage.success({ message: `已导出到 ${out}`, duration: 4000 })
      void reveal(out)
    }
  }, { FERRY_DB_REQ: JSON.stringify(req) })
}

/** 新建查询的标签名：「查询 1」「查询 2」……取开着的标签里没用到的最小编号（关掉「查询 1」再新建，还是「查询 1」）。 */
export function nextQueryTitle(openTitles: readonly string[]): string {
  const used = new Set<number>()
  for (const title of openTitles) {
    const m = /^查询 (\d+)$/.exec(title)
    if (m) used.add(Number(m[1]))
  }
  let n = 1
  while (used.has(n)) n++
  return `查询 ${n}`
}
