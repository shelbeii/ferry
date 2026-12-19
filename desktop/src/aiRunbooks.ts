/** AI 助手自定义运维 Runbook 快捷指令与日志辅助过滤/问 AI 拼装。 */

export interface AiRunbook {
  id: string
  title: string
  prompt: string
}

const RUNBOOK_KEY = 'ferry.ai.runbooks.v1'

export function loadAiRunbooks(): AiRunbook[] {
  try {
    const raw = localStorage.getItem(RUNBOOK_KEY)
    if (!raw) return []
    const arr = JSON.parse(raw)
    if (!Array.isArray(arr)) return []
    return arr.filter((x): x is AiRunbook => !!x && typeof x.id === 'string' && typeof x.title === 'string' && typeof x.prompt === 'string')
  } catch {
    return []
  }
}

export function saveAiRunbooks(list: AiRunbook[]): void {
  try {
    localStorage.setItem(RUNBOOK_KEY, JSON.stringify(list.slice(0, 30)))
  } catch {
    /* ignore storage quota */
  }
}

export type LogLevelFilter = 'all' | 'error' | 'warn'

const RE_ERROR = /\b(ERROR|FATAL|PANIC|EXCEPTION|SEVERE|CRIT|CRITICAL|Traceback|OOM|OutOfMemoryError)\b/i
const RE_WARN = /\b(WARN|WARNING|ERROR|FATAL|PANIC|EXCEPTION|SEVERE|CRIT|CRITICAL)\b/i

export function createLogLineMatcher(level: LogLevelFilter, quickText: string): ((line: string) => boolean) | null {
  const kw = quickText.trim().toLowerCase()
  if (level === 'all' && !kw) return null
  return (line: string) => {
    if (level === 'error' && !RE_ERROR.test(line)) return false
    if (level === 'warn' && !RE_WARN.test(line)) return false
    if (kw && !line.toLowerCase().includes(kw)) return false
    return true
  }
}

export function filterLogLines(lines: string[], level: LogLevelFilter, quickText: string): string[] {
  const match = createLogLineMatcher(level, quickText)
  return match ? lines.filter(match) : lines
}

export function buildLogAiPrompt(app: string, service: string, sourceLabel: string, visibleLines: string[]): string {
  const tail = visibleLines.slice(-120).join('\n').slice(-10000)
  const svc = service ? `（Compose 服务 ${service}）` : ''
  return `请帮我分析应用 ${app}${svc} 最近的${sourceLabel}日志，找出可能的异常原因和排查建议：\n\n\`\`\`\n${tail}\n\`\`\``
}
