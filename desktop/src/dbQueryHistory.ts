import { reactive } from 'vue'

export interface Hist { sql: string; db: string; at: number; ok: boolean; ms: number }
export type HistoryPolicy = 'off' | 'session' | '1' | '7' | '30'
export const queryTabsKey = 'ferry.db.queries'
const historyPrefix = 'ferry.db.history.'
const policyPrefix = 'ferry.db.retention.'
const draftsPrefix = 'ferry.db.drafts.'
export const legacyRedisHistoryKey = 'ferry.db.redis.history'
const day = 86400000

interface RedisHistoryState {
  id: string
  entries: string[]
  generation: number
}
const redisHistories = new Map<string, RedisHistoryState>()

function purgeLegacyRedisHistory() {
  try { localStorage.removeItem(legacyRedisHistoryKey) } catch { /* 忽略不可用的本地存储 */ }
}

function tokenizeRedisLine(line: string): string[] {
  const out: string[] = []
  let i = 0
  const n = line.length
  while (i < n) {
    while (i < n && /\s/.test(line[i])) i++
    if (i >= n) break
    const q = line[i]
    if (q === '"' || q === "'") {
      i++
      let tok = ''
      while (i < n && line[i] !== q) {
        if (line[i] === '\\' && i + 1 < n) {
          tok += line[i + 1]
          i += 2
          continue
        }
        tok += line[i++]
      }
      if (i < n && line[i] === q) i++
      out.push(tok)
    } else {
      let tok = ''
      while (i < n && !/\s/.test(line[i])) tok += line[i++]
      out.push(tok)
    }
  }
  return out
}

const SENSITIVE_REDIS_CONFIG_KEYS = new Set([
  'requirepass',
  'masterauth',
  'masteruser',
  'tls-key-file-pass',
  'tls-client-key-file-pass',
])

/** 判定 Redis 命令是否包含认证口令/敏感凭据（默认不记入命令历史，界面回显也脱敏）。 */
export function isSensitiveRedisCommand(line: string): boolean {
  const tokens = tokenizeRedisLine(line)
  if (!tokens.length) return false
  const cmd = tokens[0].toUpperCase()
  const sub = (tokens[1] ?? '').toUpperCase()
  if (cmd === 'AUTH') return true
  if (cmd === 'ACL' && sub === 'SETUSER') return true
  if (cmd === 'CONFIG' && sub === 'SET') {
    for (let i = 2; i < tokens.length; i += 2) {
      const key = tokens[i].toLowerCase()
      if (SENSITIVE_REDIS_CONFIG_KEYS.has(key) || /(?:^|[-_])pass(?:word|phrase)?$/i.test(key)) return true
    }
    return false
  }
  if (cmd === 'HELLO') {
    for (let i = 2; i < tokens.length; i++) {
      if (tokens[i].toUpperCase() === 'AUTH') return true
    }
    return false
  }
  if (cmd === 'MIGRATE') {
    for (let i = 1; i < tokens.length; i++) {
      const t = tokens[i].toUpperCase()
      if (t === 'AUTH' || t === 'AUTH2') return true
    }
    return false
  }
  return false
}

/** 命令行终端回显时对含口令的 Redis 命令脱敏，避免密码明文留在滚动记录里。 */
export function redactRedisCommand(line: string): string {
  const tokens = tokenizeRedisLine(line)
  if (!tokens.length) return line
  const cmd = tokens[0].toUpperCase()
  const sub = (tokens[1] ?? '').toUpperCase()
  if (cmd === 'AUTH') return tokens.length > 2 ? `${tokens[0]} ${tokens[1]} ******` : `${tokens[0]} ******`
  if (cmd === 'ACL' && sub === 'SETUSER') return tokens.length > 2 ? `${tokens[0]} ${tokens[1]} ${tokens[2]} ******` : `${tokens[0]} ${tokens[1]} ******`
  if (cmd === 'CONFIG' && sub === 'SET') return `${tokens[0]} ${tokens[1]} ******`
  if (cmd === 'HELLO' || cmd === 'MIGRATE') return `${tokens[0]} ******`
  return line
}

/** 按连接 ID 隔离的 Redis 命令行历史（仅保留在本次会话内存，不写入 localStorage）。 */
export function redisHistory(id: string): RedisHistoryState {
  purgeLegacyRedisHistory()
  const existing = redisHistories.get(id)
  if (existing) return existing
  const state = reactive<RedisHistoryState>({ id, entries: [], generation: 0 })
  redisHistories.set(id, state)
  return state
}

export function recordRedisCommand(id: string, line: string): boolean {
  const trimmed = line.trim()
  if (!trimmed || isSensitiveRedisCommand(trimmed)) return false
  const s = redisHistory(id)
  if (s.entries[s.entries.length - 1] !== line) {
    s.entries = [...s.entries, line].slice(-200)
  }
  return true
}

export function clearRedisHistory(id: string) {
  const s = redisHistories.get(id)
  if (!s) return
  s.entries = []
  s.generation++
}

interface HistoryState {
  id: string
  policy: HistoryPolicy
  entries: Hist[]
  drafts: boolean
  revision: number
  generation: number
  storageError: boolean
}
const histories = new Map<string, HistoryState>()

function validEntry(h: Hist) {
  return h && typeof h.sql === 'string' && typeof h.db === 'string' && Number.isFinite(h.at) &&
    Number.isFinite(h.ms) && typeof h.ok === 'boolean'
}

export function queryHistory(id: string): HistoryState {
  const existing = histories.get(id)
  if (existing) return existing
  const state = reactive<HistoryState>({
    id, policy: 'session', entries: [], drafts: false, revision: 0, generation: 0, storageError: false,
  })
  histories.set(id, state)
  try {
    const p = localStorage.getItem(policyPrefix + id)
    if (p === 'off' || p === '1' || p === '7' || p === '30') state.policy = p
    state.drafts = localStorage.getItem(draftsPrefix + id) === '1'
    const raw = localStorage.getItem(historyPrefix + id)
    if (raw) {
      // 旧版本没有留存设置。原历史只在升级后的本次会话中可见。
      const entries: Hist[] = JSON.parse(raw)
      if (Array.isArray(entries) && (p === null || Number(state.policy) > 0)) {
        state.entries = entries.filter(validEntry).slice(0, 200)
      }
    }
  } catch { state.storageError = true }
  persist(state)
  return state
}

function expire(s: HistoryState) {
  if (s.policy === 'off') s.entries = []
  if (s.policy === 'off' || s.policy === 'session') return
  const now = Date.now()
  const cutoff = now - Number(s.policy) * day
  const valid = (h: Hist) => h.at > cutoff && h.at <= now
  if (!s.entries.every(valid)) s.entries = s.entries.filter(valid)
}

function persist(s: HistoryState) {
  expire(s)
  try {
    if (s.entries.length && s.policy !== 'session') {
      localStorage.setItem(historyPrefix + s.id, JSON.stringify(s.entries))
    } else {
      localStorage.removeItem(historyPrefix + s.id)
    }
  } catch {
    s.storageError = true
    // 写入超配额也不要继续保留旧的过期副本。
    try { localStorage.removeItem(historyPrefix + s.id) } catch { /* UI 提示 */ }
  }
}

export function setHistoryPolicy(s: HistoryState, policy: HistoryPolicy) {
  s.revision++
  s.storageError = false
  s.policy = policy
  try {
    localStorage.setItem(policyPrefix + s.id, policy)
  } catch {
    s.storageError = true
    if (policy !== 'off') s.policy = 'session'
  }
  persist(s)
}

export function recordQuery(s: HistoryState, revision: number, h: Hist) {
  if (s.revision !== revision || s.policy === 'off' || s !== histories.get(s.id)) return
  s.entries = [h, ...s.entries.filter(x => x.sql !== h.sql || x.db !== h.db)].slice(0, 200)
  persist(s)
}

export function clearQueryHistory(s: HistoryState) {
  s.revision++
  s.entries = []
  persist(s)
}

export function closeQueryHistory(id: string) {
  clearRedisHistory(id)
  const s = histories.get(id)
  if (!s) return
  s.generation++
  if (s.policy === 'session') clearQueryHistory(s)
}

export function setDrafts(s: HistoryState, enabled: boolean) {
  s.drafts = enabled
  try {
    if (enabled) {
      localStorage.setItem(draftsPrefix + s.id, '1')
    } else {
      localStorage.removeItem(draftsPrefix + s.id)
      const tabs = JSON.parse(localStorage.getItem(queryTabsKey) || '[]') as { conn: string }[]
      const keep = tabs.filter(t => t.conn !== s.id)
      if (keep.length !== tabs.length) localStorage.setItem(queryTabsKey, JSON.stringify(keep))
    }
  } catch { s.storageError = true }
}

export function removeQueryHistory(id: string) {
  clearRedisHistory(id)
  redisHistories.delete(id)
  purgeLegacyRedisHistory()
  const s = queryHistory(id)
  s.generation++
  clearQueryHistory(s)
  setDrafts(s, false)
  histories.delete(id)
  localStorage.removeItem(policyPrefix + id)
}

export function sweepQueryHistory() {
  purgeLegacyRedisHistory()
  // 未打开查询标签的连接也要处理，避免过期或旧版历史一直留在磁盘上。
  try {
    for (let i = localStorage.length - 1; i >= 0; i--) {
      const key = localStorage.key(i)
      if (key?.startsWith(historyPrefix)) queryHistory(key.slice(historyPrefix.length))
    }
  } catch { /* 存储被禁用时仍清理内存里的过期历史 */ }
  for (const s of histories.values()) {
    if (s.policy === 'session' || s.policy === 'off') continue
    const before = s.entries.length
    expire(s)
    if (s.entries.length !== before) persist(s)
  }
}
