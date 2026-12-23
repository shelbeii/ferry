import type { Inspect, KeepItem, ReleaseInfo } from './ferry'

type FailurePolicy = 'stop' | 'rollback' | 'continue'
interface RolloutStrategy {
  mode: 'serial' | 'parallel' | 'batch'
  batch: number
  canary: number
  observeSec: number
  onFailure: FailurePolicy
}

// 与 engine.rolloutOf 的优先级一致。目标数量只影响预览，不改变策略。
export function rolloutDefaults(ro: Inspect['rollout'], defaults?: { parallel?: boolean; onFailure?: FailurePolicy | '' }): RolloutStrategy {
  return {
    mode: ro?.batch ? (ro.batch > 1 ? 'batch' : 'serial') : (defaults?.parallel ? 'parallel' : 'serial'),
    batch: Math.max(2, ro?.batch ?? 2),
    canary: ro?.canary ?? 0,
    observeSec: ro?.observeSec ?? 0,
    onFailure: ro?.onFailure || defaults?.onFailure || 'stop',
  }
}

export function rolloutArgs(base: RolloutStrategy, current: RolloutStrategy) {
  const args: string[] = []
  if (base.mode !== current.mode || (current.mode === 'batch' && base.batch !== current.batch)) {
    args.push('--batch', current.mode === 'parallel' ? 'all' : current.mode === 'serial' ? '1' : String(current.batch))
  }
  if (base.canary !== current.canary) args.push('--canary', String(current.canary))
  if (current.canary && base.observeSec !== current.observeSec) args.push('--observe', `${current.observeSec}s`)
  if (base.onFailure !== current.onFailure) args.push('--on-failure', current.onFailure)
  return args
}

export function rolloutPreview(strategy: RolloutStrategy, targets: string[]) {
  const { canary, mode, batch, observeSec } = strategy
  const first = canary > 0 && canary < targets.length ? targets.slice(0, canary) : []
  const remaining = targets.length - first.length
  const summary = mode === 'serial' ? '逐台切换' : mode === 'parallel' ? `${remaining} 台并行` : `每批最多 ${batch} 台`
  if (!first.length) return canary ? `目标不超过 ${canary} 台，无灰度暂停，${summary}` : summary
  const observe = observeSec ? `，观察 ${observeSec} 秒` : ''
  return `首批 ${first.join('、')}${observe}，确认后其余节点${summary}`
}

// 每个审阅窗口独占一次提交。关闭窗口使正在等待的检查和保存失效。
export function createDeploymentSubmission() {
  let canceled = false
  let busy = false
  return {
    cancel() { canceled = true },
    async run(check: () => Promise<boolean>, save: (() => Promise<unknown>) | undefined, launch: () => void) {
      if (canceled || busy) return
      busy = true
      try {
        if (!await check() || canceled) return
        if (save) await save()
        if (!canceled) launch()
      } finally {
        busy = false
      }
    },
  }
}

/** 与配置的应用选择规则一致：显式选择不允许的应用时阻止部署，不静默跳过。 */
export function deploymentTargets(info: Inspect, targets: string[], selected: string[]) {
  return targets.flatMap((name) => {
    const target = info.targets.find((t) => t.name === name)
    if (!target) return []
    const wanted = selected.length ? selected : target.apps
    return [{
      target,
      apps: info.apps.filter((a) => wanted.includes(a.name) && target.apps.includes(a.name)).map((a) => a.name),
      unavailable: selected.filter((a) => !target.apps.includes(a) || !info.apps.some((item) => item.name === a)),
    }]
  })
}

function compareReleaseDesc(a: ReleaseInfo, b: ReleaseInfo): number {
  const pa = a.id.slice(0, 15)
  const pb = b.id.slice(0, 15)
  if (pa.length === 15 && pb.length === 15 && pa !== pb) {
    return pb.localeCompare(pa)
  }
  if (a.deployedAt && b.deployedAt) {
    const ta = Date.parse(a.deployedAt)
    const tb = Date.parse(b.deployedAt)
    if (!Number.isNaN(ta) && !Number.isNaN(tb) && ta !== tb) {
      return tb - ta
    }
  }
  return b.id.localeCompare(a.id)
}

/** 默认回滚只会取当前版本之前、没有失败标记的版本，与 agent.previousGood 一致（兼容同秒部署）。 */
export function previousRelease(releases: ReleaseInfo[]) {
  const ordered = [...releases].sort(compareReleaseDesc)
  const curIdx = ordered.findIndex((r) => r.current)
  const candidates = curIdx >= 0 ? ordered.slice(curIdx + 1) : ordered
  return candidates.find((r) => !r.failed && !r.current)
}

export type KeepRow = KeepItem & { on: boolean; added?: boolean }

export function configuredKeepRows(items: KeepItem[] = []): KeepRow[] {
  return items.map((item) => ({ ...item, on: true }))
}

export function chosenKeepItems(rows: KeepRow[]): KeepItem[] {
  return rows.filter((row) => row.on).map(({ path, shared }) => shared ? { path, shared } : { path })
}

/** 文件树按目录加载，只修改用户在树中明确操作过的路径。 */
export function updateKeepRows(rows: KeepRow[], added: KeepItem[], removed: string[]): KeepRow[] {
  const next = rows.map((row) => removed.includes(row.path) ? { ...row, on: false } : { ...row })
  for (const item of added) {
    const row = next.find((r) => r.path === item.path)
    if (row) row.on = true
    else next.push({ ...item, on: true, added: true })
  }
  return next
}
