import { ref, watch } from 'vue'
import type { AppStatus, Inspect } from './ferry'

export interface Coverage {
  up: number
  total: number
  checked: number
  expected: number
  failed: number
  disconnected?: number
  at: number
}
type Sample = { key: string; up: number; total: number; at: number; failed: boolean; disconnected?: boolean; authorized: boolean; request: number }
const samples = new Map<string, Map<string, Sample>>()
const freshness = 5 * 60_000
export const expired = (s: Pick<Coverage, 'at'>, now: number) => !!s.at && now - s.at > freshness

// 侧栏不轮询。收到新摘要时，最多安排一次最近过期时间的更新。
export function useCoverageClock(summaries: Record<string, Coverage>) {
  const now = ref(Date.now())
  watch(() => Object.values(summaries).map(s => s.at), (times, _, cleanup) => {
    let timer: ReturnType<typeof setTimeout> | undefined
    const update = () => {
      const current = Date.now()
      now.value = current
      let next = Infinity
      for (const at of times) {
        if (at && at + freshness >= current) next = Math.min(next, at + freshness + 1)
      }
      if (Number.isFinite(next)) timer = setTimeout(update, next - current)
    }
    update()
    cleanup(() => clearTimeout(timer))
  }, { immediate: true })
  return now
}
export const complete = (s: Coverage, now: number) => s.checked > 0 && s.checked === s.expected && !s.failed && !s.disconnected && !expired(s, now)
export const detected = (s?: Pick<Coverage, 'checked' | 'failed'>) => !!s && (s.checked > 0 || s.failed > 0)

// 只有成功读过服务器，应用数量才有含义。
export function coverageLabel(s: Coverage, now = Date.now()) {
  if (!s.expected) return '尚未配置服务器'
  if (!s.checked) return s.failed ? `${s.failed}/${s.expected} 台读取失败` : `共 ${s.expected} 台 · 尚未取得状态`
  const progress = `已查 ${s.checked}/${s.expected} 台`
  const state = s.total ? `${s.up}/${s.total} 运行中` : '已查服务器无应用'
  // 窄侧栏会省略尾部，异常和时效必须放在应用数量之前。
  return [expired(s, now) && '已过期', s.disconnected && `${s.disconnected} 台已断开`,
    s.failed && `${s.failed} 台失败`, progress, state].filter(Boolean).join(' · ')
}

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
    disconnected: list.filter(s => s.disconnected).length,
    up: valid.reduce((n, s) => n + s.up, 0), total: valid.reduce((n, s) => n + s.total, 0),
    at: valid.length ? Math.min(...valid.map(s => s.at)) : 0,
  }
}

export function authorizedTargets(path: string) {
  return [...(samples.get(path)?.entries() ?? [])].filter(([, s]) => s.authorized).map(([target]) => target)
}

export function isTargetDisconnected(path: string, target: string) {
  return !!samples.get(path)?.get(target)?.disconnected
}

export function markTargetDisconnected(path: string, target: string, summaries: Record<string, Coverage>) {
  const s = samples.get(path)?.get(target)
  if (!s) return
  s.disconnected = true
  s.authorized = false
  summaries[path] = summarize(path)
}

export function isAppHealthy(row: AppStatus) {
  if (row.healthy === false) return false
  const hasProblem = !!row.problem && (!!row.current || (row.problem !== '未部署' && row.problem !== '单元不存在'))
  if (hasProblem) return false
  if (row.https?.problem) return false
  if (row.type === 'static' && !row.unit) {
    if (!row.current) return false
    if (row.serving) return false
    return true
  }
  if (row.job) return row.job.running || (row.job.last?.ok !== false && row.job.timerActive)
  if (row.sub === 'auto-restart') return false
  return row.active === 'active'
}

function running(row: AppStatus) {
  return isAppHealthy(row)
}

export function beginSample(path: string, target: string, summaries: Record<string, Coverage>) {
  const s = samples.get(path)?.get(target)
  const request = s && ++s.request
  // null 表示仅复用连接时发现已断开，保留上次结果并撤销完整状态。
  return (rows?: AppStatus[] | null) => {
    if (!s || samples.get(path)?.get(target) !== s || s.request !== request) return false
    s.disconnected = rows === null
    if (rows !== null) s.failed = !rows
    if (rows) Object.assign(s, { at: Date.now(), up: rows.filter(running).length, total: rows.length, authorized: true })
    summaries[path] = summarize(path)
    return true
  }
}
