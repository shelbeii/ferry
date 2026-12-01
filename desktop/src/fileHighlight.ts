import type { Extension } from '@codemirror/state'
import { StreamLanguage, defaultHighlightStyle, syntaxHighlighting, type StreamParser } from '@codemirror/language'
import { yaml } from '@codemirror/lang-yaml'
import { sql } from '@codemirror/lang-sql'
import { oneDarkHighlightStyle } from '@codemirror/theme-one-dark'

export type PreviewLang = 'yaml' | 'sql' | 'json' | 'config' | 'shell' | 'log' | 'plain'

export function detectPreviewLanguage(filePath: string): PreviewLang {
  const base = (filePath.split('/').pop() || '').toLowerCase()
  if (!base) return 'plain'
  if (base.endsWith('.yaml') || base.endsWith('.yml')) return 'yaml'
  if (base.endsWith('.sql')) return 'sql'
  if (base.endsWith('.json') || base.endsWith('.jsonc')) return 'json'
  if (base.endsWith('.log') || /\.log\.\d{4}/.test(base) || /\.log\.\d+$/.test(base)) return 'log'
  if (base.endsWith('.sh') || base.endsWith('.bash') || base.endsWith('.zsh') || base === '.bashrc' || base === '.profile') return 'shell'
  if (
    base === '.env' ||
    base.startsWith('.env.') ||
    base === 'dockerfile' ||
    /\.(conf|cnf|cfg|ini|properties|toml|service|timer|socket|env)$/.test(base)
  ) {
    return 'config'
  }
  return 'plain'
}

const jsonParser: StreamParser<null> = {
  token(stream) {
    if (stream.eatSpace()) return null
    if (stream.match('//')) { stream.skipToEnd(); return 'comment' }
    if (stream.match(/^"(?:[^"\\]|\\.)*"(?=\s*:)/)) return 'propertyName'
    if (stream.match(/^"(?:[^"\\]|\\.)*"/)) return 'string'
    if (stream.match(/^-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/)) return 'number'
    if (stream.match(/^(?:true|false|null)\b/)) return 'atom'
    stream.next()
    return null
  },
}

const configParser: StreamParser<null> = {
  token(stream) {
    if (stream.eatSpace()) return null
    if (stream.sol() && (stream.peek() === '#' || stream.peek() === ';')) {
      stream.skipToEnd()
      return 'comment'
    }
    if (stream.sol() && stream.match(/^\[[^\]]+\]/)) return 'heading'
    if (stream.sol() && stream.match(/^[A-Za-z_][\w.-]*(?=\s*[=:])/)) return 'propertyName'
    if (stream.match(/^"(?:[^"\\]|\\.)*"/) || stream.match(/^'(?:[^'\\]|\\.)*'/)) return 'string'
    if (stream.match(/^(?:true|false|on|off|yes|no)\b/i)) return 'atom'
    if (stream.match(/^\d+(?:\.\d+)?[kKmMgGsSmMhHdD]?\b/)) return 'number'
    if (stream.peek() === '#') { stream.skipToEnd(); return 'comment' }
    stream.next()
    return null
  },
}

const shellParser: StreamParser<null> = {
  token(stream) {
    if (stream.eatSpace()) return null
    if (stream.peek() === '#') { stream.skipToEnd(); return 'comment' }
    if (stream.match(/^"(?:[^"\\]|\\.)*"/) || stream.match(/^'[^']*'/)) return 'string'
    if (stream.match(/^\$\{[^}]+\}/) || stream.match(/^\$[A-Za-z_]\w*/)) return 'variableName'
    if (stream.match(/^(?:if|then|else|elif|fi|for|in|do|done|while|case|esac|function|export|local|return|exit|set|unset)\b/)) return 'keyword'
    if (stream.match(/^\d+\b/)) return 'number'
    stream.next()
    return null
  },
}

const logParser: StreamParser<null> = {
  token(stream) {
    if (stream.eatSpace()) return null
    if (stream.match(/^\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?/)) return 'number'
    if (stream.match(/^\[(?:E|ERR|ERROR|FATAL|CRIT)\]|\b(?:ERROR|FATAL|CRITICAL|PANIC)\b/)) return 'invalid'
    if (stream.match(/^\[(?:W|WARN|WARNING)\]|\b(?:WARN|WARNING)\b/)) return 'keyword'
    if (stream.match(/^\[(?:I|INFO)\]|\bINFO\b/)) return 'atom'
    if (stream.match(/^\[(?:D|DEBUG|T|TRACE)\]|\b(?:DEBUG|TRACE)\b/)) return 'comment'
    if (stream.match(/^\[[^\]]+\]/)) return 'propertyName'
    if (stream.match(/^"(?:[^"\\]|\\.)*"/)) return 'string'
    stream.next()
    return null
  },
}

function languageExtension(lang: PreviewLang): Extension | null {
  switch (lang) {
    case 'yaml': return yaml()
    case 'sql': return sql()
    case 'json': return StreamLanguage.define(jsonParser)
    case 'config': return StreamLanguage.define(configParser)
    case 'shell': return StreamLanguage.define(shellParser)
    case 'log': return StreamLanguage.define(logParser)
    default: return null
  }
}

export function fileHighlightExtensions(filePath: string, dark: boolean): Extension[] {
  const lang = languageExtension(detectPreviewLanguage(filePath))
  if (!lang) return []
  return [
    lang,
    syntaxHighlighting(dark ? oneDarkHighlightStyle : defaultHighlightStyle, { fallback: true }),
  ]
}
