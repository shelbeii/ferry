// 把连续的已完成无报错只读工具调用归并为紧凑的过程摘要组，避免多步排查淹没回答正文。

export interface ToolLikeItem {
  kind: string
  call?: { id: string; name: string }
  done?: boolean
  isError?: boolean
  approval?: unknown
  waiting?: boolean
  decision?: string
  durationMs?: number
}

export type DisplayEntry<T extends ToolLikeItem> =
  | { kind: 'item'; item: T; index: number; key: string }
  | { kind: 'tool-group'; items: T[]; indices: number[]; key: string; totalMs: number }

export function isCollapsibleReadOnlyTool(item: ToolLikeItem): boolean {
  return item.kind === 'tool' && item.done === true && !item.isError && !item.approval && !item.waiting && !item.decision
}

export function buildDisplayEntries<T extends ToolLikeItem>(items: T[]): DisplayEntry<T>[] {
  const out: DisplayEntry<T>[] = []
  let i = 0
  while (i < items.length) {
    if (isCollapsibleReadOnlyTool(items[i])) {
      let j = i
      let totalMs = 0
      const run: T[] = []
      const indices: number[] = []
      while (j < items.length && isCollapsibleReadOnlyTool(items[j])) {
        run.push(items[j])
        indices.push(j)
        totalMs += items[j].durationMs ?? 0
        j++
      }
      if (run.length >= 2) {
        out.push({
          kind: 'tool-group',
          items: run,
          indices,
          key: `tg-${run[0].call?.id ?? i}`,
          totalMs,
        })
        i = j
        continue
      }
    }
    const it = items[i]
    out.push({
      kind: 'item',
      item: it,
      index: i,
      key: it.kind === 'tool' && it.call?.id ? `t-${it.call.id}` : `i-${i}-${it.kind}`,
    })
    i++
  }
  return out
}

export function formatDuration(ms?: number): string {
  if (ms === undefined || ms === null || ms < 0) return ''
  if (ms < 1000) return `${Math.max(1, Math.round(ms))}ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`
  const mins = Math.floor(ms / 60_000)
  const secs = Math.round((ms % 60_000) / 1000)
  return secs > 0 ? `${mins}m ${secs}s` : `${mins}m`
}
