// 零外部依赖、单遍线性复杂度 O(L) 的轻量运维代码语法高亮器（无回溯正则，支持流式未闭合代码块实时安全着色）。
// 覆盖运维与开发高频语言：YAML、Shell/Bash、SQL、JSON、Nginx/Conf、Dockerfile 及通用编程语言（JS/TS/Go/Java/Python/Rust）。

function esc(raw: string): string {
  let out = ''
  let last = 0
  for (let i = 0; i < raw.length; i++) {
    const c = raw.charCodeAt(i)
    let rep = ''
    if (c === 38) rep = '&amp;'
    else if (c === 60) rep = '&lt;'
    else if (c === 62) rep = '&gt;'
    else if (c === 34) rep = '&quot;'
    if (rep) {
      if (i > last) out += raw.slice(last, i)
      out += rep
      last = i + 1
    }
  }
  return last === 0 ? raw : out + raw.slice(last)
}

const wrap = (cls: string, raw: string) => `<span class="${cls}">${esc(raw)}</span>`

const SQL_KW = new Set([
  'select', 'from', 'where', 'insert', 'into', 'values', 'update', 'set', 'delete', 'create', 'alter', 'drop',
  'table', 'index', 'view', 'database', 'schema', 'join', 'inner', 'left', 'right', 'full', 'outer', 'on', 'as',
  'and', 'or', 'not', 'in', 'is', 'null', 'like', 'ilike', 'between', 'exists', 'group', 'by', 'order', 'asc',
  'desc', 'having', 'limit', 'offset', 'union', 'all', 'distinct', 'case', 'when', 'then', 'else', 'end',
  'primary', 'key', 'foreign', 'references', 'unique', 'default', 'constraint', 'check', 'auto_increment',
  'serial', 'bigserial', 'int', 'integer', 'bigint', 'varchar', 'text', 'boolean', 'timestamp', 'datetime',
  'decimal', 'numeric', 'json', 'jsonb', 'begin', 'commit', 'rollback', 'transaction', 'explain', 'analyze',
  'with', 'returning', 'conflict', 'do', 'nothing', 'truncate', 'grant', 'revoke', 'count', 'sum', 'avg', 'min', 'max',
])

const SH_KW = new Set([
  'if', 'then', 'else', 'elif', 'fi', 'for', 'while', 'in', 'do', 'done', 'case', 'esac', 'function',
  'return', 'exit', 'export', 'local', 'readonly', 'set', 'unset', 'shift', 'source', 'sudo', 'echo',
  'cd', 'pwd', 'ls', 'cp', 'mv', 'rm', 'mkdir', 'chmod', 'chown', 'cat', 'grep', 'awk', 'sed', 'find',
  'curl', 'wget', 'tar', 'systemctl', 'journalctl', 'docker', 'ferry', 'nginx', 'git', 'npm', 'npx', 'go',
])

const CODE_KW = new Set([
  'import', 'from', 'export', 'default', 'function', 'func', 'def', 'class', 'interface', 'type', 'struct',
  'enum', 'const', 'let', 'var', 'val', 'mut', 'fn', 'pub', 'public', 'private', 'protected', 'static',
  'async', 'await', 'return', 'if', 'else', 'elif', 'switch', 'case', 'match', 'for', 'while', 'loop',
  'break', 'continue', 'try', 'catch', 'finally', 'throw', 'raise', 'defer', 'go', 'package', 'new',
  'true', 'false', 'null', 'nil', 'None', 'True', 'False', 'undefined', 'void', 'self', 'this',
])

const NGINX_KW = new Set([
  'user', 'worker_processes', 'error_log', 'pid', 'events', 'worker_connections', 'http', 'include',
  'default_type', 'sendfile', 'keepalive_timeout', 'gzip', 'upstream', 'server', 'listen', 'server_name',
  'root', 'index', 'location', 'proxy_pass', 'proxy_set_header', 'proxy_http_version', 'proxy_read_timeout',
  'ssl_certificate', 'ssl_certificate_key', 'ssl_protocols', 'return', 'rewrite', 'try_files', 'add_header',
  'client_max_body_size', 'access_log',
])

const DOCKER_KW = new Set([
  'from', 'run', 'cmd', 'label', 'expose', 'env', 'add', 'copy', 'entrypoint', 'volume', 'user',
  'workdir', 'arg', 'onbuild', 'stopsignal', 'healthcheck', 'shell', 'as',
])

const YAML_ATOM = new Set(['true', 'false', 'null', 'yes', 'no', 'on', 'off', '~'])

type LangFamily = 'yaml' | 'json' | 'shell' | 'sql' | 'nginx' | 'docker' | 'code' | 'plain'

export function detectLangFamily(rawLang: string): LangFamily {
  const l = (rawLang || '').trim().toLowerCase()
  if (!l || l === 'text' || l === 'txt' || l === 'plain') return 'plain'
  if (l === 'yaml' || l === 'yml') return 'yaml'
  if (l === 'json' || l === 'jsonc' || l === 'json5') return 'json'
  if (l === 'sh' || l === 'bash' || l === 'shell' || l === 'zsh' || l === 'console') return 'shell'
  if (l === 'sql' || l === 'mysql' || l === 'pgsql' || l === 'postgres' || l === 'postgresql' || l === 'sqlite') return 'sql'
  if (l === 'nginx' || l === 'conf' || l === 'ini' || l === 'toml') return 'nginx'
  if (l === 'dockerfile' || l === 'docker') return 'docker'
  if (
    l === 'js' || l === 'javascript' || l === 'ts' || l === 'typescript' || l === 'vue' ||
    l === 'go' || l === 'golang' || l === 'java' || l === 'kt' || l === 'kotlin' ||
    l === 'py' || l === 'python' || l === 'rs' || l === 'rust' || l === 'c' || l === 'cpp' ||
    l === 'cs' || l === 'csharp' || l === 'php' || l === 'rb' || l === 'ruby'
  ) {
    return 'code'
  }
  return 'plain'
}

function isIdentStart(ch: number): boolean {
  return (ch >= 65 && ch <= 90) || (ch >= 97 && ch <= 122) || ch === 95
}

function isIdentPart(ch: number): boolean {
  return isIdentStart(ch) || (ch >= 48 && ch <= 57) || ch === 45
}

function isDigit(ch: number): boolean {
  return ch >= 48 && ch <= 57
}

function scanQuoted(src: string, start: number, quote: number, allowBackslash = true): number {
  let i = start + 1
  while (i < src.length) {
    const c = src.charCodeAt(i)
    if (allowBackslash && c === 92) {
      i += 2
      continue
    }
    if (c === quote) return i + 1
    if (c === 10 && quote !== 96) return i
    i++
  }
  return src.length
}

function highlightYamlLine(line: string): string {
  // 纯注释行
  const trimmedStart = line.search(/\S/)
  if (trimmedStart < 0) return line
  if (line.charCodeAt(trimmedStart) === 35) {
    return line.slice(0, trimmedStart) + wrap('hl-cmt', line.slice(trimmedStart))
  }
  let out = ''
  let i = trimmedStart
  out += line.slice(0, i)
  // 列表引导符 "- "
  if (line.charCodeAt(i) === 45 && (i + 1 === line.length || line.charCodeAt(i + 1) === 32)) {
    out += wrap('hl-op', '-')
    i++
    while (i < line.length && line.charCodeAt(i) === 32) { out += ' '; i++ }
  }
  // 探测 key:（不在引号内且冒号后为空白或行尾）
  let colonIdx = -1
  if (i < line.length && line.charCodeAt(i) !== 34 && line.charCodeAt(i) !== 39) {
    for (let k = i; k < line.length; k++) {
      const c = line.charCodeAt(k)
      if (c === 35 && k > i && line.charCodeAt(k - 1) === 32) break
      if (c === 58 && (k + 1 === line.length || line.charCodeAt(k + 1) === 32)) {
        colonIdx = k
        break
      }
    }
  }
  if (colonIdx > i) {
    out += wrap('hl-key', line.slice(i, colonIdx)) + wrap('hl-op', ':')
    i = colonIdx + 1
  }
  // 值部分与行尾注释
  while (i < line.length) {
    const c = line.charCodeAt(i)
    if (c === 32 || c === 9) { out += line[i++]; continue }
    if (c === 35 && (i === 0 || line.charCodeAt(i - 1) === 32 || line.charCodeAt(i - 1) === 9)) {
      out += wrap('hl-cmt', line.slice(i))
      break
    }
    if (c === 34 || c === 39) {
      const end = scanQuoted(line, i, c, c === 34)
      out += wrap('hl-str', line.slice(i, end))
      i = end
      continue
    }
    // 读取到下一个空白或内联符号
    let j = i
    while (j < line.length) {
      const cj = line.charCodeAt(j)
      if (cj === 32 || cj === 9 || cj === 44 || cj === 91 || cj === 93 || cj === 123 || cj === 125) break
      j++
    }
    if (j === i) {
      out += esc(line[i++])
      continue
    }
    const tok = line.slice(i, j)
    const lower = tok.toLowerCase()
    if (YAML_ATOM.has(lower)) out += wrap('hl-kw', tok)
    else if (/^-?\d+(?:\.\d+)?$/.test(tok)) out += wrap('hl-num', tok)
    else if (tok.startsWith('$') || tok.startsWith('${')) out += wrap('hl-var', tok)
    else out += esc(tok)
    i = j
  }
  return out
}

export function highlightCode(code: string, rawLang: string): string {
  const family = detectLangFamily(rawLang)
  if (!code) return ''
  if (family === 'plain') return esc(code)
  if (family === 'yaml') {
    return code.split('\n').map(highlightYamlLine).join('\n')
  }

  const pyLike = /^(py|python|rb|ruby)$/i.test((rawLang || '').trim())
  let out = ''
  let i = 0
  let lineHead = true
  const n = code.length

  while (i < n) {
    const c = code.charCodeAt(i)

    if (c === 10) {
      out += '\n'
      i++
      lineHead = true
      continue
    }
    if (c === 32 || c === 9 || c === 13) {
      out += code[i++]
      continue
    }

    // 注释
    if (
      (c === 35 && (family === 'shell' || family === 'nginx' || family === 'docker' || pyLike)) ||
      (c === 45 && i + 1 < n && code.charCodeAt(i + 1) === 45 && family === 'sql') ||
      (c === 47 && i + 1 < n && code.charCodeAt(i + 1) === 47 && (family === 'code' || family === 'json'))
    ) {
      let end = code.indexOf('\n', i)
      if (end < 0) end = n
      out += wrap('hl-cmt', code.slice(i, end))
      i = end
      continue
    }
    if (c === 47 && i + 1 < n && code.charCodeAt(i + 1) === 42 && (family === 'code' || family === 'sql' || family === 'json')) {
      const close = code.indexOf('*/', i + 2)
      const end = close < 0 ? n : close + 2
      out += wrap('hl-cmt', code.slice(i, end))
      i = end
      lineHead = false
      continue
    }

    // 字符串
    if (c === 34 || c === 39 || (c === 96 && (family === 'code' || family === 'sql' || family === 'shell'))) {
      const end = scanQuoted(code, i, c, !(family === 'sql' && c === 39))
      const rawTok = code.slice(i, end)
      if (family === 'json' && c === 34) {
        let k = end
        while (k < n && (code.charCodeAt(k) === 32 || code.charCodeAt(k) === 9)) k++
        if (k < n && code.charCodeAt(k) === 58) {
          out += wrap('hl-key', rawTok)
          i = end
          lineHead = false
          continue
        }
      }
      out += wrap('hl-str', rawTok)
      i = end
      lineHead = false
      continue
    }

    // Shell / Nginx / SQL 变量 ($VAR, ${VAR}, $host)
    if (c === 36 && (family === 'shell' || family === 'nginx' || family === 'docker' || family === 'sql')) {
      let j = i + 1
      if (j < n && code.charCodeAt(j) === 123) {
        const close = code.indexOf('}', j + 1)
        j = close < 0 ? n : close + 1
      } else {
        while (j < n && (isIdentPart(code.charCodeAt(j)) || code.charCodeAt(j) === 63 || code.charCodeAt(j) === 64)) j++
      }
      if (j > i + 1) {
        out += wrap('hl-var', code.slice(i, j))
        i = j
        lineHead = false
        continue
      }
    }

    // 命令行选项 (-c, --mode)
    if (
      c === 45 &&
      (family === 'shell' || family === 'docker') &&
      (i === 0 || code.charCodeAt(i - 1) === 32 || code.charCodeAt(i - 1) === 9) &&
      i + 1 < n &&
      (code.charCodeAt(i + 1) === 45 || isIdentStart(code.charCodeAt(i + 1)))
    ) {
      let j = i + 1
      while (j < n && (isIdentPart(code.charCodeAt(j)) || code.charCodeAt(j) === 46)) j++
      out += wrap('hl-var', code.slice(i, j))
      i = j
      lineHead = false
      continue
    }

    // 数字字面量
    if (isDigit(c)) {
      let j = i + 1
      while (j < n && (isDigit(code.charCodeAt(j)) || code.charCodeAt(j) === 46 || code.charCodeAt(j) === 95 || code.charCodeAt(j) === 120 || (code.charCodeAt(j) >= 97 && code.charCodeAt(j) <= 102) || (code.charCodeAt(j) >= 65 && code.charCodeAt(j) <= 70))) j++
      out += wrap('hl-num', code.slice(i, j))
      i = j
      lineHead = false
      continue
    }

    // 标识符与关键字
    if (isIdentStart(c)) {
      let j = i + 1
      while (j < n && (family === 'shell' || family === 'nginx' ? isIdentPart(code.charCodeAt(j)) : (isIdentStart(code.charCodeAt(j)) || isDigit(code.charCodeAt(j))))) j++
      const word = code.slice(i, j)
      const lower = word.toLowerCase()
      if (family === 'sql' && SQL_KW.has(lower)) out += wrap('hl-kw', word)
      else if (family === 'shell' && SH_KW.has(word)) out += wrap('hl-kw', word)
      else if (family === 'nginx' && (lineHead || NGINX_KW.has(word))) out += wrap('hl-key', word)
      else if (family === 'docker' && lineHead && DOCKER_KW.has(lower)) out += wrap('hl-kw', word)
      else if (family === 'json' && (word === 'true' || word === 'false' || word === 'null')) out += wrap('hl-kw', word)
      else if (family === 'code' && CODE_KW.has(word)) out += wrap('hl-kw', word)
      else out += esc(word)
      i = j
      lineHead = false
      continue
    }

    out += esc(code[i++])
    lineHead = false
  }

  return out
}
