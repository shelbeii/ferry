// 全局工作台总览（OverviewView）的纯展示与筛选辅助逻辑。
import { complete, detected as hasSample, expired, type Coverage } from './projectCoverage'
import type { Connection } from './ferry'
import type { Project, Task } from './state'

export const PROJECT_AVATAR_COLORS = [
  '#4f46e5',
  '#0891b2',
  '#059669',
  '#d97706',
  '#db2777',
  '#7c3aed',
  '#2563eb',
  '#dc2626',
] as const

/** 与侧栏项目列表保持完全一致的头像配色算法。 */
export function projectAvatarColor(name: string): string {
  let h = 0
  for (const ch of name) h = (h * 31 + ch.charCodeAt(0)) >>> 0
  return PROJECT_AVATAR_COLORS[h % PROJECT_AVATAR_COLORS.length]
}

export function projectInitial(name: string): string {
  return (name.trim()[0] ?? '?').toUpperCase()
}

export function folderOfPath(path: string): string {
  const parts = path.split(/[\\/]/).filter(Boolean)
  if (parts.length >= 2) return parts[parts.length - 2]
  return parts[0] ?? path
}

export interface StackBadge {
  key: string
  label: string
  count: number
  color: string
}

const STACK_META: Record<string, { label: string; color: string }> = {
  java: { label: 'Java', color: '#d97706' },
  static: { label: 'Static', color: '#0d9488' },
  python: { label: 'Python', color: '#2563eb' },
  binary: { label: 'Binary', color: '#7c3aed' },
  node: { label: 'Node', color: '#16a34a' },
  go: { label: 'Go', color: '#0891b2' },
  docker: { label: 'Docker', color: '#0284c7' },
  php: { label: 'PHP', color: '#6366f1' },
  dotnet: { label: '.NET', color: '#7e22ce' },
}

/** 聚合去重应用技术栈（避免 `java / java / java ...` 刷屏），按出现次数降序排列。 */
export function aggregateStackTypes(rawTypes: readonly string[] | undefined): StackBadge[] {
  if (!rawTypes?.length) return []
  const counts = new Map<string, number>()
  const order: string[] = []
  for (const raw of rawTypes) {
    const key = raw.trim().toLowerCase()
    if (!key) continue
    if (!counts.has(key)) order.push(key)
    counts.set(key, (counts.get(key) ?? 0) + 1)
  }
  return order
    .map((key) => {
      const meta = STACK_META[key]
      const label = meta?.label ?? key.charAt(0).toUpperCase() + key.slice(1)
      return {
        key,
        label,
        count: counts.get(key) ?? 1,
        color: meta?.color ?? '#64748b',
      }
    })
    .sort((a, b) => b.count - a.count)
}

export interface ProjectHealthSummary {
  up: number
  total: number
  detected: number
  projectCount: number
  partial?: boolean
  state: 'healthy' | 'degraded' | 'unknown'
}

export function computeProjectHealth(
  projects: readonly Pick<Project, 'path'>[],
  summary: Record<string, (Pick<Coverage, 'up' | 'total'> & Partial<Coverage>) | undefined>,
  now = Date.now(),
): ProjectHealthSummary {
  let up = 0
  let total = 0
  let detected = 0
  let partial = false
  let knownDegraded = false
  for (const p of projects) {
    const s = summary[p.path]
    // 兼容旧版本仅提供 up/total 的摘要。新摘要配置完成时尚未探测。
    if (!s) { partial = true; continue }
    let fresh = true
    if (s.checked !== undefined || s.expected !== undefined || s.failed !== undefined) {
      const coverage = { checked: 0, failed: 0, expected: 0, at: 0, ...s }
      if (!complete(coverage, now)) partial = true
      fresh = !coverage.at || !expired(coverage, now)
      if (!hasSample(coverage)) continue
    }
    if (!s.total) partial = true
    if (fresh && s.total > 0 && s.up < s.total) knownDegraded = true
    detected++
    up += s.up
    total += s.total
  }
  const state: ProjectHealthSummary['state'] =
    knownDegraded
      ? 'degraded'
      : partial || detected === 0 || total === 0
        ? 'unknown'
        : up === total
          ? 'healthy'
          : 'degraded'
  return { up, total, detected, projectCount: projects.length, partial, state }
}

export type ConnFilterMode = 'all' | 'online' | 'jump' | 'key'

export interface ConnLiveState {
  open: number
  connecting: number
}

export function filterOverviewConnections<T extends Pick<Connection, 'name' | 'title' | 'user' | 'host' | 'port' | 'auth' | 'jump' | 'proxy'>>(
  list: readonly T[],
  opts: {
    query: string
    filter: ConnFilterMode
    activeMap: Record<string, ConnLiveState | undefined>
  },
): T[] {
  const q = opts.query.trim().toLowerCase()
  return list.filter((c) => {
    const live = opts.activeMap[c.name]
    if (opts.filter === 'online' && !(live && (live.open > 0 || live.connecting > 0))) return false
    if (opts.filter === 'jump' && !c.jump && !c.proxy) return false
    if (opts.filter === 'key' && c.auth !== 'key') return false
    if (q) {
      const hay = `${c.title} ${c.name} ${c.user}@${c.host}:${c.port}`.toLowerCase()
      if (!hay.includes(q)) return false
    }
    return true
  })
}

export function formatSshCommand(c: Pick<Connection, 'user' | 'host' | 'port'>): string {
  const port = c.port && c.port !== 22 ? ` -p ${c.port}` : ''
  return `ssh ${c.user}@${c.host}${port}`
}

export interface ParsedTaskTitle {
  /** 如「部署」「重启」「停止」「回滚」等动作词，无法解析时为空 */
  verb: string
  /** 核心对象（如应用名），无法解析时回退为完整标题 */
  primary: string
  /** 压缩后的多节点摘要（如 `branch-41.68.17.218 等 4 台节点`） */
  targetSummary: string
  /** 拆分出的全部目标节点列表 */
  targets: string[]
}

const TASK_TITLE_RE = /^(\S+)\s+(.+?)[：:]\s*(.+)$/

/**
 * 解析 Ferry 常见任务标题（如 `部署 node-a, node-b, node-c: web`），
 * 避免多节点长标题在总览时间轴里直接截断丢失应用名。
 */
export function parseTaskDisplay(title: string): ParsedTaskTitle {
  const trimmed = title.trim()
  const match = TASK_TITLE_RE.exec(trimmed)
  if (!match) {
    return { verb: '', primary: trimmed, targetSummary: '', targets: [] }
  }
  const verb = match[1].trim()
  const rawTargets = match[2].trim()
  const primary = match[3].trim()
  const targets = rawTargets
    .split(/[,，、]\s*/)
    .map((x) => x.trim())
    .filter(Boolean)
  const targetSummary =
    targets.length <= 1
      ? (targets[0] ?? rawTargets)
      : `${targets[0]} 等 ${targets.length} 台节点`
  return { verb, primary, targetSummary, targets }
}

function normPath(p: string | undefined): string {
  return (p ?? '').replace(/\\/g, '/').toLowerCase()
}

/** 根据任务的配置文件路径反查所属项目名。 */
export function matchProjectForTask(
  task: Pick<Task, 'config'>,
  projects: readonly Pick<Project, 'path' | 'name'>[],
): string | undefined {
  if (!task.config) return undefined
  const key = normPath(task.config)
  return projects.find((p) => normPath(p.path) === key)?.name
}

/** 收集每个项目的最近一条任务，用于项目卡底部显示上次部署动态。 */
export function latestTaskByProject(
  tasks: readonly Task[],
  projects: readonly Pick<Project, 'path'>[],
): Record<string, Task | undefined> {
  const index = new Map<string, string>()
  for (const p of projects) index.set(normPath(p.path), p.path)
  const out: Record<string, Task | undefined> = {}
  for (const tk of tasks) {
    if (!tk.config) continue
    const path = index.get(normPath(tk.config))
    if (path && !out[path]) out[path] = tk
  }
  return out
}

function pad2(n: number): string {
  return n < 10 ? `0${n}` : String(n)
}

export function formatRelativeTime(ts: number, now = Date.now()): string {
  if (!ts || !Number.isFinite(ts)) return ''
  const diffSec = Math.max(0, Math.floor((now - ts) / 1000))
  if (diffSec < 60) return '刚刚'
  const diffMin = Math.floor(diffSec / 60)
  if (diffMin < 60) return `${diffMin} 分钟前`
  const d = new Date(ts)
  const cur = new Date(now)
  const startOfToday = new Date(cur.getFullYear(), cur.getMonth(), cur.getDate()).getTime()
  const hhmm = `${pad2(d.getHours())}:${pad2(d.getMinutes())}`
  if (ts >= startOfToday) {
    const diffHr = Math.floor(diffMin / 60)
    return diffHr < 6 ? `${diffHr} 小时前` : `今天 ${hhmm}`
  }
  if (ts >= startOfToday - 86_400_000) return `昨天 ${hhmm}`
  return `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${hhmm}`
}

export function formatDurationMs(startedAt: number, endedAt?: number, now = Date.now()): string {
  const end = endedAt && endedAt >= startedAt ? endedAt : now
  const ms = Math.max(0, end - startedAt)
  if (ms < 1000) return '<1s'
  const sec = ms / 1000
  if (sec < 60) return `${sec < 10 ? sec.toFixed(1) : Math.round(sec)}s`
  const m = Math.floor(sec / 60)
  const rem = Math.round(sec % 60)
  if (m < 60) return rem > 0 ? `${m}m ${rem}s` : `${m}m`
  const h = Math.floor(m / 60)
  const rm = m % 60
  return rm > 0 ? `${h}h ${rm}m` : `${h}h`
}
