import type { Connection } from './ferry'

export interface JumpSuggestion {
  /** 选中后写入表单的值（单跳为连接内部名；多跳逗号输入时保留前面已输入的跳并替换最后一段） */
  value: string
  /** 该连接在 connections.yaml 中的内部名 */
  name: string
  /** 备注显示名 */
  title: string
  /** 连接地址摘要：user@host[:port] */
  endpoint: string
  /** 认证方式标签 */
  authLabel: string
}

export function jumpToString(j?: Connection['jump']): string {
  if (!j) return ''
  if (typeof j === 'string') return j
  if (j.ref) return j.ref
  if (j.host) return `${j.user || 'root'}@${j.host}${j.port && j.port !== 22 ? ':' + j.port : ''}`
  return ''
}

export function connectionEndpoint(c: Pick<Connection, 'user' | 'host' | 'port'>): string {
  const user = c.user || 'root'
  const port = c.port && c.port !== 22 ? `:${c.port}` : ''
  return `${user}@${c.host}${port}`
}

/** 构造跳板机下拉候选项：过滤自身与已选跳防止循环，支持多跳逗号末段补全，按备注名/内部名/主机/用户筛选。 */
export function filterJumpSuggestions(
  list: Connection[],
  query: string,
  selfName?: string,
): JumpSuggestion[] {
  const raw = query ?? ''
  const lastComma = raw.lastIndexOf(',')
  const prevParts =
    lastComma >= 0
      ? raw
          .slice(0, lastComma)
          .split(',')
          .map((s) => s.trim())
          .filter(Boolean)
      : []
  const usedNames = new Set(prevParts)
  const trimmedTail = (lastComma >= 0 ? raw.slice(lastComma + 1) : raw).trim()
  // 单跳输入框刚好已填满某个已保存连接的内部名时，聚焦下拉展示全部候选，方便直接改选其他跳板机
  const exactSingleMatch =
    lastComma < 0 && !!trimmedTail && list.some((c) => c.name && c.name !== selfName && c.name === trimmedTail)
  const kw = exactSingleMatch ? '' : trimmedTail.toLowerCase()
  const prefixCompact = prevParts.length > 0 ? prevParts.join(',') + ',' : ''

  const out: JumpSuggestion[] = []
  for (const c of list) {
    if (!c.name || c.name === selfName || usedNames.has(c.name)) continue
    const endpoint = connectionEndpoint(c)
    if (kw) {
      const hay = `${c.title}\n${c.name}\n${c.host}\n${c.user}\n${endpoint}`.toLowerCase()
      if (!hay.includes(kw)) continue
    }
    out.push({
      value: prefixCompact ? `${prefixCompact}${c.name}` : c.name,
      name: c.name,
      title: c.title || c.name,
      endpoint,
      authLabel: c.auth === 'password' ? '密码' : '密钥',
    })
  }
  return out
}

export interface JumpSummary {
  kind: 'empty' | 'saved' | 'mixed' | 'address'
  text: string
}

/** 根据当前跳板机输入文本与已保存连接列表，生成底部说明文案。 */
export function describeJumpInput(raw: string, list: Connection[], selfName?: string): JumpSummary {
  const trimmed = raw.trim()
  if (!trimmed) {
    const hasChoices = list.some((c) => c.name && c.name !== selfName)
    return {
      kind: 'empty',
      text: hasChoices
        ? '点击输入框可直接选择已保存的连接（自动沿用其密码/私钥），或手动填 user@host:port。'
        : '可选：填 user@bastion:22（默认用本机私钥）；若跳板机需密码登录，请先将其保存为连接后再从此选择。',
    }
  }
  const byName = new Map(list.filter((c) => c.name && c.name !== selfName).map((c) => [c.name, c]))
  const parts = trimmed
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
  const matched: string[] = []
  let hasExternal = false
  for (const p of parts) {
    const c = byName.get(p)
    if (c) {
      const auth = c.auth === 'password' ? '密码' : '密钥'
      matched.push(`${c.title || c.name}（${connectionEndpoint(c)} · ${auth}）`)
    } else {
      hasExternal = true
    }
  }
  if (matched.length > 0 && !hasExternal) {
    return { kind: 'saved', text: `将经已保存连接跳转：${matched.join(' → ')}` }
  }
  if (matched.length > 0 && hasExternal) {
    return { kind: 'mixed', text: `包含已保存连接：${matched.join('、')}（其余简写地址默认使用本机私钥）` }
  }
  return {
    kind: 'address',
    text: '简写地址默认使用本机默认私钥；若跳板机需密码登录，请先将其保存为连接后从下拉选择。',
  }
}

/** 构造提交给后端的 jump 字段：若原连接是对象形式跳板机且输入文本未被改写，保留原对象不丢字段。 */
export function resolveJumpPayload(
  input: string,
  origJump?: Connection['jump'],
  origText?: string,
): Connection['jump'] | undefined {
  const trimmed = input.trim()
  if (!trimmed) return undefined
  if (origJump && typeof origJump === 'object' && trimmed === (origText ?? '')) {
    return origJump
  }
  return trimmed
}
