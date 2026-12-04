export type PaletteKind = 'action' | 'project' | 'connection'

export interface PaletteItem {
  id: string
  kind: PaletteKind
  title: string
  subtitle?: string
  keywords?: string
  shortcut?: string
  run: () => void
}

/** 计算单个候选字符串对查询串的匹配分值；-1 表示不匹配。分值越高越靠前。 */
export function matchPaletteScore(text: string, query: string): number {
  const q = query.trim().toLowerCase()
  if (!q) return 0
  const hay = text.toLowerCase()
  if (hay === q) return 1000
  if (hay.startsWith(q)) return 800 - Math.min(200, hay.length - q.length)
  const idx = hay.indexOf(q)
  if (idx >= 0) {
    // 词首匹配加权
    const boundary = idx === 0 || /[\s/_.:@-]/.test(hay[idx - 1])
    return (boundary ? 650 : 500) - Math.min(200, idx)
  }
  // 有序模糊子序列匹配（如 "pdl" 匹配 "prod-deploy-linux"）
  let qi = 0
  let score = 200
  let last = -1
  for (let i = 0; i < hay.length && qi < q.length; i++) {
    if (hay[i] === q[qi]) {
      if (last >= 0 && i === last + 1) score += 15
      else if (i === 0 || /[\s/_.:@-]/.test(hay[i - 1])) score += 10
      else score -= Math.min(5, i - last - 1)
      last = i
      qi++
    }
  }
  return qi === q.length ? Math.max(1, score) : -1
}

/** 过滤并按相关度排序命令面板候选项。 */
export function filterPaletteItems(items: PaletteItem[], query: string): PaletteItem[] {
  const q = query.trim()
  if (!q) return items
  const scored: { item: PaletteItem; score: number; order: number }[] = []
  items.forEach((item, order) => {
    const titleScore = matchPaletteScore(item.title, q)
    const subScore = item.subtitle ? matchPaletteScore(item.subtitle, q) : -1
    const kwScore = item.keywords ? matchPaletteScore(item.keywords, q) : -1
    const combined = matchPaletteScore(`${item.title} ${item.subtitle ?? ''} ${item.keywords ?? ''}`, q)
    const best = Math.max(
      titleScore >= 0 ? titleScore + 120 : -1,
      subScore >= 0 ? subScore + 40 : -1,
      kwScore >= 0 ? kwScore + 20 : -1,
      combined,
    )
    if (best >= 0) scored.push({ item, score: best, order })
  })
  scored.sort((a, b) => (b.score !== a.score ? b.score - a.score : a.order - b.order))
  return scored.map((s) => s.item)
}

export const PALETTE_KIND_LABEL: Record<PaletteKind, string> = {
  action: '操作',
  project: '项目',
  connection: '连接',
}
