import type { AppStatus, Inspect } from './ferry'

export interface Coverage {
  up: number
  total: number
  checked: number
  expected: number
  failed: number
  at: number
}
type Sample = { key: string; up: number; total: number; at: number; failed: boolean; authorized: boolean; request: number }
const samples = new Map<string, Map<string, Sample>>()
export const expired = (s: Pick<Coverage, 'at'>, now: number) => !!s.at && now - s.at > 5 * 60_000
export const complete = (s: Coverage, now: number) => s.checked > 0 && s.checked === s.expected && !s.failed && !expired(s, now)

export function configureCoverage(path: string, info: Inspect) {
  const previous = samples.get(path)
  const next = new Map<string, Sample>()
  for (const target of info.targets) {
    const key = JSON.stringify([target, info.apps.map(a => a.name)])
    const old = previous?.get(target.name)
    next.set(target.name, old?.key === key ? old : { key, up: 0, total: 0, at: 0, failed: false, authorized: false, request: 0 })
  }
  samples.set(path, next)
  return summarize(path)
}

export function forgetCoverage(path: string) { samples.delete(path) }

function summarize(path: string): Coverage {
  const list = [...(samples.get(path)?.values() ?? [])]
  const valid = list.filter(s => s.at && !s.failed)
  return {
    checked: valid.length, expected: list.length, failed: list.filter(s => s.failed).length,
    up: valid.reduce((n, s) => n + s.up, 0), total: valid.reduce((n, s) => n + s.total, 0),
    at: valid.length ? Math.min(...valid.map(s => s.at)) : 0,
  }
}

export function authorizedTargets(path: string) {
  return [...(samples.get(path)?.entries() ?? [])].filter(([, s]) => s.authorized).map(([target]) => target)
}

function running(row: AppStatus) {
  if (row.type === 'static' && !row.unit) return !!row.current
  if (row.job) return row.job.running || (row.job.last?.ok !== false && row.job.timerActive)
  return row.active === 'active' && row.healthy !== false
}

export function beginSample(path: string, target: string, summaries: Record<string, Coverage>) {
  const s = samples.get(path)?.get(target)
  const request = s && ++s.request
  return (rows?: AppStatus[]) => {
    if (!s || samples.get(path)?.get(target) !== s || s.request !== request) return false
    s.failed = !rows
    if (rows) Object.assign(s, { at: Date.now(), up: rows.filter(running).length, total: rows.length, authorized: true })
    summaries[path] = summarize(path)
    return true
  }
}
