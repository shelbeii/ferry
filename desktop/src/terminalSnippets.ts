import { ref } from 'vue'

export interface TerminalSnippet {
  id: string
  name: string
  command: string
  category?: string
  /** 是否自动附加回车执行（默认 true） */
  newline?: boolean
}

export interface TerminalMatch {
  row: number
  col: number
  length: number
}

const STORAGE_KEY = 'ferry.terminalSnippets'

export const DEFAULT_SNIPPETS: TerminalSnippet[] = [
  { id: 'builtin-disk', name: '磁盘空间', command: 'df -hT', category: '系统', newline: true },
  { id: 'builtin-mem', name: '内存占用', command: 'free -h', category: '系统', newline: true },
  { id: 'builtin-ports', name: '监听端口', command: 'ss -tulnp', category: '网络', newline: true },
  { id: 'builtin-systemd', name: '异常服务', command: 'systemctl --failed', category: '服务', newline: true },
  { id: 'builtin-docker', name: '运行中容器', command: 'docker ps --format "table {{.Names}}\\t{{.Status}}\\t{{.Ports}}"', category: '容器', newline: true },
  { id: 'builtin-top', name: '进程负载 (CPU前10)', command: 'ps aux --sort=-%cpu | head -n 11', category: '系统', newline: true },
]

function loadSavedSnippets(): TerminalSnippet[] {
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    if (!raw) return DEFAULT_SNIPPETS.map((s) => ({ ...s }))
    const parsed = JSON.parse(raw)
    if (!Array.isArray(parsed)) return DEFAULT_SNIPPETS.map((s) => ({ ...s }))
    return parsed.filter((x) => x && typeof x.id === 'string' && typeof x.name === 'string' && typeof x.command === 'string')
  } catch {
    return DEFAULT_SNIPPETS.map((s) => ({ ...s }))
  }
}

function persistSnippets(list: TerminalSnippet[]) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(list))
  } catch {
    // 忽略本地存储写入失败
  }
}

export const terminalSnippets = ref<TerminalSnippet[]>(loadSavedSnippets())

export function addTerminalSnippet(input: Omit<TerminalSnippet, 'id'>): TerminalSnippet {
  const item: TerminalSnippet = {
    id: 'snip-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 6),
    name: input.name.trim(),
    command: input.command,
    category: input.category?.trim() || '自定义',
    newline: input.newline !== false,
  }
  terminalSnippets.value = [...terminalSnippets.value, item]
  persistSnippets(terminalSnippets.value)
  return item
}

export function updateTerminalSnippet(id: string, patch: Partial<Omit<TerminalSnippet, 'id'>>): boolean {
  const idx = terminalSnippets.value.findIndex((s) => s.id === id)
  if (idx < 0) return false
  const next = [...terminalSnippets.value]
  next[idx] = { ...next[idx], ...patch }
  terminalSnippets.value = next
  persistSnippets(next)
  return true
}

export function removeTerminalSnippet(id: string): boolean {
  const next = terminalSnippets.value.filter((s) => s.id !== id)
  if (next.length === terminalSnippets.value.length) return false
  terminalSnippets.value = next
  persistSnippets(next)
  return true
}

export function resetTerminalSnippets() {
  terminalSnippets.value = DEFAULT_SNIPPETS.map((s) => ({ ...s }))
  persistSnippets(terminalSnippets.value)
}

/** 在终端缓冲行中搜索所有匹配位置（上限 2000 条），非法正则时安全返回空数组。 */
export function searchTerminalLines(
  lines: string[],
  query: string,
  opts: { caseSensitive?: boolean; regex?: boolean; limit?: number } = {},
): TerminalMatch[] {
  if (!query) return []
  const limit = opts.limit ?? 2000
  const matches: TerminalMatch[] = []
  if (opts.regex) {
    let re: RegExp
    try {
      re = new RegExp(query, opts.caseSensitive ? 'g' : 'gi')
    } catch {
      return []
    }
    for (let row = 0; row < lines.length && matches.length < limit; row++) {
      const line = lines[row]
      re.lastIndex = 0
      let m: RegExpExecArray | null
      while ((m = re.exec(line)) !== null) {
        if (m[0].length === 0) {
          re.lastIndex++
          continue
        }
        matches.push({ row, col: m.index, length: m[0].length })
        if (matches.length >= limit) break
      }
    }
    return matches
  }
  const needle = opts.caseSensitive ? query : query.toLowerCase()
  for (let row = 0; row < lines.length && matches.length < limit; row++) {
    const hay = opts.caseSensitive ? lines[row] : lines[row].toLowerCase()
    let from = 0
    while (from <= hay.length - needle.length) {
      const idx = hay.indexOf(needle, from)
      if (idx < 0) break
      matches.push({ row, col: idx, length: needle.length })
      from = idx + Math.max(1, needle.length)
      if (matches.length >= limit) break
    }
  }
  return matches
}

const URL_RE = /https?:\/\/[^\s<>"'`\u3000-\u303f\uff00-\uffef]+/g

/** 从单行终端文本中提取所有可点击的 HTTP(S) 链接（自动剥离末尾常见标点）。 */
export function findUrlsInLine(text: string): { start: number; end: number; url: string }[] {
  const out: { start: number; end: number; url: string }[] = []
  URL_RE.lastIndex = 0
  let m: RegExpExecArray | null
  while ((m = URL_RE.exec(text)) !== null) {
    let url = m[0]
    while (url.length > 8 && /[.,;:!?)'"\]]$/.test(url)) {
      // 保留平衡括号，如 https://en.wikipedia.org/wiki/Foo_(bar)
      if (url.endsWith(')') && (url.match(/\(/g)?.length ?? 0) >= (url.match(/\)/g)?.length ?? 0)) break
      url = url.slice(0, -1)
    }
    out.push({ start: m.index, end: m.index + url.length, url })
  }
  return out
}

export function clampTermFontSize(n: number): number {
  if (!Number.isFinite(n)) return 14
  return Math.max(10, Math.min(24, Math.round(n)))
}

export interface TermGridCell {
  chars: string
  width: number
}

/**
 * 将 translateToString(true) 上的 UTF-16 字符区间 [start, end) 换算为 xterm 终端 0-based 网格列坐标与列跨度：
 * - 宽字符（汉字 width=2, chars.length=1；代理对 Emoji width=2, chars.length=2）后紧跟一个 width=0 占位格；
 * - 空白单元格（width=1, chars=''）在 translateToString 中对应 1 个空格字符。
 */
export function stringRangeToCellCols(
  cells: Iterable<TermGridCell>,
  start: number,
  end: number,
): { col: number; span: number } {
  const s = Math.max(0, start)
  const e = Math.max(s, end)
  let x = 0
  let strPos = 0
  let startCol = -1
  let endCol = -1
  for (const cell of cells) {
    const w = cell.width
    if (w === 0) {
      x++
      continue
    }
    const chLen = cell.chars.length || 1
    if (startCol < 0 && s < strPos + chLen) startCol = x
    strPos += chLen
    if (endCol < 0 && strPos >= e) {
      endCol = e === s ? startCol : x + w
      break
    }
    x += w > 1 ? 1 : w
  }
  if (startCol < 0) startCol = x
  if (endCol < 0) endCol = Math.max(startCol, x)
  return { col: startCol, span: Math.max(0, endCol - startCol) }
}
