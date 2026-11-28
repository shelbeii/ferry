import type { PortInfo, Software } from './ferry'

/** 拼出端口条目的可搜索展示文本（不包含 JSON 键名与布尔字面量，避免搜 "port"/"true" 误匹配）。 */
export function portSearchText(p: PortInfo, appName?: string, reachLabel?: string): string {
  const parts: string[] = [
    String(p.port),
    p.proto,
    `${p.port}/${p.proto}`,
    appName ?? '',
    reachLabel ?? '',
    p.process ?? '',
    p.unit ?? '',
    p.container ?? '',
    p.manager ?? '',
    p.composeService ?? '',
    p.iface ?? '',
    p.rule ?? '',
    p.pid ? String(p.pid) : '',
    p.ctrPort ? String(p.ctrPort) : '',
    ...(p.listen ?? []),
  ]
  return parts.filter(Boolean).join('\n').toLowerCase()
}

/** 拼出软件条目的可搜索展示文本（不包含 JSON 键名与布尔字面量）。 */
export function softwareSearchText(s: Software): string {
  const parts: string[] = [
    s.name,
    s.instance ?? '',
    s.kind ?? '',
    s.version ?? '',
    s.unit ?? '',
    s.container ?? '',
    s.image ?? '',
    s.status ?? '',
    s.manager ?? '',
    s.path ?? '',
    s.dir ?? '',
    s.account ?? '',
    s.pid ? String(s.pid) : '',
    ...(s.listen ?? []),
    ...(s.inner ?? []),
    ...(s.web?.map((w) => w.label) ?? []),
  ]
  return parts.filter(Boolean).join('\n').toLowerCase()
}

/** 根据已预计算的索引列表做不区分大小写的关键词过滤（空关键词原样返回）。 */
export function filterIndexed<T>(items: readonly { item: T; text: string }[], query: string): T[] {
  const q = query.trim().toLowerCase()
  if (!q) return items.map((e) => e.item)
  const out: T[] = []
  for (const e of items) {
    if (e.text.includes(q)) out.push(e.item)
  }
  return out
}
