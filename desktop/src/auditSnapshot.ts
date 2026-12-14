import { AUDIT_GROUPS, type AuditEntry } from './ferry'

export interface AuditPage { items: AuditEntry[]; start: string; next?: string; total: number }
export interface AuditSnapshot { args: string[]; start: string; next?: string; total: number }

interface Filter {
  config: string
  target: string
  range: string
  who: string
  kind: string
  query: string
  where: 'local' | 'server'
}

// 首次加载时就把相对时间变成绝对时间，后续翻页和导出始终使用同一组筛选。
export function auditArgs(filter: Filter, now = Date.now()): string[] {
  const { config, target, range, who, kind, query, where } = filter
  const a = ['audit', target, '-c', config, '--page']
  if (range) {
    const ms = range.endsWith('d') ? 86400000 : 3600000
    a.push('--since', new Date(now - Number.parseInt(range) * ms).toISOString())
  }
  if (who) a.push('--exact-actor', who)
  if (kind.startsWith('group:')) {
    const group = AUDIT_GROUPS.find(g => g.label === kind.slice(6))
    if (!group) throw new Error('操作类型组已变更，请重新选择')
    a.push('--kinds', Object.keys(group.kinds).join(','))
  } else if (kind) a.push('--kind', kind)
  if (query.trim()) a.push('--q', query.trim())
  if (where === 'local') a.push('--local')
  return a
}

export function auditExportArgs(snapshot: AuditSnapshot, out: string, loaded: number, all: boolean) {
  const cmd = [...snapshot.args, '--cursor', snapshot.start, '--limit', String(all ? 500 : loaded), '--out', out]
  if (all) cmd.push('--all')
  return cmd
}
