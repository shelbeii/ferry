import type { Extension } from '@codemirror/state'
import { StreamLanguage, defaultHighlightStyle, syntaxHighlighting, type StreamParser } from '@codemirror/language'
import { yaml } from '@codemirror/lang-yaml'
import { sql } from '@codemirror/lang-sql'
import { oneDarkHighlightStyle } from '@codemirror/theme-one-dark'

export type PreviewLang =
  | 'yaml'
  | 'sql'
  | 'json'
  | 'config'
  | 'shell'
  | 'log'
  | 'go'
  | 'js'
  | 'python'
  | 'java'
  | 'markup'
  | 'css'
  | 'nginx'
  | 'markdown'
  | 'plain'

export function detectPreviewLanguage(filePath: string): PreviewLang {
  const norm = filePath.replace(/\\/g, '/').toLowerCase()
  const base = norm.split('/').pop() || ''
  if (!base) return 'plain'
  if (base.endsWith('.yaml') || base.endsWith('.yml')) return 'yaml'
  if (base.endsWith('.sql')) return 'sql'
  if (base.endsWith('.json') || base.endsWith('.jsonc')) return 'json'
  if (base.endsWith('.log') || /\.log\.\d{4}/.test(base) || /\.log\.\d+$/.test(base)) return 'log'
  if (base.endsWith('.sh') || base.endsWith('.bash') || base.endsWith('.zsh') || base === '.bashrc' || base === '.profile') return 'shell'
  if (base.endsWith('.go')) return 'go'
  if (/\.(?:js|mjs|cjs|ts|mts|cts|jsx|tsx)$/.test(base)) return 'js'
  if (/\.(?:py|pyw|pyi)$/.test(base)) return 'python'
  if (/\.(?:java|kt|kts|cs|rs|c|h|cc|cpp|hpp|php)$/.test(base)) return 'java'
  if (/\.(?:html|htm|xml|svg|vue|xhtml|plist)$/.test(base)) return 'markup'
  if (/\.(?:css|scss|sass|less)$/.test(base)) return 'css'
  if (/\.(?:md|markdown|mdx)$/.test(base)) return 'markdown'
  if (base === 'nginx.conf' || norm.includes('/nginx/') && base.endsWith('.conf')) return 'nginx'
  if (
    base === '.env' ||
    base.startsWith('.env.') ||
    base === 'dockerfile' ||
    base.startsWith('dockerfile.') ||
    base === 'makefile' ||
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

const nginxParser: StreamParser<null> = {
  token(stream) {
    if (stream.eatSpace()) return null
    if (stream.peek() === '#') { stream.skipToEnd(); return 'comment' }
    if (stream.match(/^"(?:[^"\\]|\\.)*"/) || stream.match(/^'(?:[^'\\]|\\.)*'/)) return 'string'
    if (stream.match(/^\$[A-Za-z_]\w*/)) return 'variableName'
    if (stream.match(/^(?:http|server|location|upstream|events|stream|map|geo|if|set|return|rewrite|proxy_pass|proxy_set_header|listen|server_name|root|index|try_files|include|ssl_certificate|ssl_certificate_key|access_log|error_log|gzip|add_header|worker_processes|worker_connections)\b/)) {
      return 'keyword'
    }
    if (stream.match(/^(?:on|off|default_server|ssl|http2|permanent|redirect|break|last)\b/)) return 'atom'
    if (stream.match(/^\d+(?:\.\d+)?[kKmMgGsSmMhHdD]?\b/)) return 'number'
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

function makeCStyleParser(keywords: RegExp, atoms: RegExp, allowBacktick = false): StreamParser<{ inComment: boolean }> {
  return {
    startState: () => ({ inComment: false }),
    token(stream, state) {
      if (state.inComment) {
        if (stream.skipTo('*/')) {
          stream.match('*/')
          state.inComment = false
        } else {
          stream.skipToEnd()
        }
        return 'comment'
      }
      if (stream.eatSpace()) return null
      if (stream.match('//')) { stream.skipToEnd(); return 'comment' }
      if (stream.match('/*')) {
        state.inComment = true
        if (stream.skipTo('*/')) {
          stream.match('*/')
          state.inComment = false
        } else {
          stream.skipToEnd()
        }
        return 'comment'
      }
      if (stream.match(/^"(?:[^"\\]|\\.)*"/) || stream.match(/^'(?:[^'\\]|\\.)*'/)) return 'string'
      if (allowBacktick && stream.match(/^`(?:[^`\\]|\\.)*`/)) return 'string'
      if (stream.match(keywords)) return 'keyword'
      if (stream.match(atoms)) return 'atom'
      if (stream.match(/^(?:0x[0-9a-fA-F_]+|\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)/)) return 'number'
      stream.next()
      return null
    },
  }
}

const goParser = makeCStyleParser(
  /^(?:break|case|chan|const|continue|default|defer|else|fallthrough|for|func|go|goto|if|import|interface|map|package|range|return|select|struct|switch|type|var)\b/,
  /^(?:true|false|nil|iota|string|int|int8|int16|int32|int64|uint|uint8|uint16|uint32|uint64|byte|rune|bool|float32|float64|error|any)\b/,
  true,
)

const jsParser = makeCStyleParser(
  /^(?:async|await|break|case|catch|class|const|continue|debugger|default|delete|do|else|enum|export|extends|finally|for|from|function|if|implements|import|in|instanceof|interface|let|new|of|private|protected|public|readonly|return|static|super|switch|this|throw|try|type|typeof|var|void|while|yield|as|satisfies)\b/,
  /^(?:true|false|null|undefined|NaN|Infinity|console|window|document|Promise|Array|Object|Map|Set|string|number|boolean|unknown|never)\b/,
  true,
)

const javaParser = makeCStyleParser(
  /^(?:abstract|as|async|await|break|case|catch|class|const|continue|default|do|else|enum|extends|extern|final|finally|fn|for|if|impl|implements|import|in|interface|let|loop|match|mod|mut|namespace|new|override|package|private|protected|pub|public|record|ref|return|sealed|static|struct|super|switch|synchronized|this|throw|throws|trait|try|type|unsafe|use|using|val|var|virtual|void|volatile|where|while)\b/,
  /^(?:true|false|null|nullptr|None|Some|Ok|Err|String|Integer|Long|Boolean|Double|Float|List|Map|Set|Option|Result|Vec)\b/,
)

const pythonParser: StreamParser<null> = {
  token(stream) {
    if (stream.eatSpace()) return null
    if (stream.peek() === '#') { stream.skipToEnd(); return 'comment' }
    if (stream.match(/^"""[\s\S]*?"""/) || stream.match(/^'''[\s\S]*?'''/)) return 'string'
    if (stream.match(/^[furbFURB]?"(?:[^"\\]|\\.)*"/) || stream.match(/^[furbFURB]?'(?:[^'\\]|\\.)*'/)) return 'string'
    if (stream.sol() && stream.match(/^@[A-Za-z_][\w.]*/)) return 'meta'
    if (stream.match(/^(?:and|as|assert|async|await|break|class|continue|def|del|elif|else|except|finally|for|from|global|if|import|in|is|lambda|nonlocal|not|or|pass|raise|return|try|while|with|yield|match|case)\b/)) return 'keyword'
    if (stream.match(/^(?:True|False|None|self|cls)\b/)) return 'atom'
    if (stream.match(/^\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/)) return 'number'
    stream.next()
    return null
  },
}

const markupParser: StreamParser<{ inComment: boolean; inTag: boolean }> = {
  startState: () => ({ inComment: false, inTag: false }),
  token(stream, state) {
    if (state.inComment) {
      if (stream.skipTo('-->')) {
        stream.match('-->')
        state.inComment = false
      } else {
        stream.skipToEnd()
      }
      return 'comment'
    }
    if (stream.match('<!--')) {
      state.inComment = true
      if (stream.skipTo('-->')) {
        stream.match('-->')
        state.inComment = false
      } else {
        stream.skipToEnd()
      }
      return 'comment'
    }
    if (stream.match(/^<\/?[A-Za-z][\w:-]*/)) {
      state.inTag = true
      return 'tagName'
    }
    if (state.inTag) {
      if (stream.eatSpace()) return null
      if (stream.match(/^\/?>/)) {
        state.inTag = false
        return 'tagName'
      }
      if (stream.match(/^"(?:[^"\\]|\\.)*"/) || stream.match(/^'(?:[^'\\]|\\.)*'/)) return 'string'
      if (stream.match(/^[:@#]?[A-Za-z_][\w.:-]*/)) return 'attributeName'
      stream.next()
      return null
    }
    if (stream.match(/^&[A-Za-z0-9#]+;/)) return 'atom'
    stream.next()
    return null
  },
}

const cssParser: StreamParser<{ inComment: boolean }> = {
  startState: () => ({ inComment: false }),
  token(stream, state) {
    if (state.inComment) {
      if (stream.skipTo('*/')) {
        stream.match('*/')
        state.inComment = false
      } else {
        stream.skipToEnd()
      }
      return 'comment'
    }
    if (stream.eatSpace()) return null
    if (stream.match('/*')) {
      state.inComment = true
      if (stream.skipTo('*/')) {
        stream.match('*/')
        state.inComment = false
      } else {
        stream.skipToEnd()
      }
      return 'comment'
    }
    if (stream.match(/^@[A-Za-z-]+/)) return 'keyword'
    if (stream.match(/^"(?:[^"\\]|\\.)*"/) || stream.match(/^'(?:[^'\\]|\\.)*'/)) return 'string'
    if (stream.match(/^#[0-9a-fA-F]{3,8}\b/)) return 'atom'
    if (stream.match(/^[A-Za-z-]+(?=\s*:)/)) return 'propertyName'
    if (stream.match(/^-?\d+(?:\.\d+)?(?:px|em|rem|vh|vw|%|s|ms|deg|fr)?\b/)) return 'number'
    stream.next()
    return null
  },
}

const markdownParser: StreamParser<null> = {
  token(stream) {
    if (stream.sol()) {
      if (stream.match(/^#{1,6}\s.*/)) return 'heading'
      if (stream.match(/^```.*/)) return 'meta'
      if (stream.match(/^>\s.*/)) return 'comment'
      if (stream.match(/^\s*[-*+]\s+/)) return 'keyword'
      if (stream.match(/^\s*\d+\.\s+/)) return 'keyword'
    }
    if (stream.match(/^`[^`]+`/)) return 'string'
    if (stream.match(/^\*\*[^*]+\*\*/)) return 'strong'
    if (stream.match(/^\[[^\]]+\]\([^)]+\)/)) return 'link'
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
    case 'nginx': return StreamLanguage.define(nginxParser)
    case 'shell': return StreamLanguage.define(shellParser)
    case 'log': return StreamLanguage.define(logParser)
    case 'go': return StreamLanguage.define(goParser)
    case 'js': return StreamLanguage.define(jsParser)
    case 'python': return StreamLanguage.define(pythonParser)
    case 'java': return StreamLanguage.define(javaParser)
    case 'markup': return StreamLanguage.define(markupParser)
    case 'css': return StreamLanguage.define(cssParser)
    case 'markdown': return StreamLanguage.define(markdownParser)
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
