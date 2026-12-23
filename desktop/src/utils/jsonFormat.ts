// Token-level JSON formatter & minifier that preserves exact numeric and string literals
// (e.g., 64-bit Snowflake IDs like 9007199254740993 or trailing decimals like 1.00)
// without routing values through IEEE-754 Number serialization.

type JsonTokenKind = 'punct' | 'string' | 'primitive'

interface JsonToken {
  kind: JsonTokenKind
  raw: string
}

function tokenizeValidJson(src: string): JsonToken[] | null {
  const tokens: JsonToken[] = []
  const n = src.length
  let i = 0
  while (i < n) {
    const ch = src[i]
    if (ch === ' ' || ch === '\t' || ch === '\r' || ch === '\n') {
      i++
      continue
    }
    if (ch === '{' || ch === '}' || ch === '[' || ch === ']' || ch === ':' || ch === ',') {
      tokens.push({ kind: 'punct', raw: ch })
      i++
      continue
    }
    if (ch === '"') {
      const start = i
      i++
      let escaped = false
      while (i < n) {
        const c = src[i]
        if (escaped) {
          escaped = false
        } else if (c === '\\') {
          escaped = true
        } else if (c === '"') {
          i++
          break
        }
        i++
      }
      tokens.push({ kind: 'string', raw: src.slice(start, i) })
      continue
    }
    // Number, true, false, null (already syntax-validated by JSON.parse)
    const start = i
    while (i < n) {
      const c = src[i]
      if (
        c === ' ' || c === '\t' || c === '\r' || c === '\n' ||
        c === ',' || c === '}' || c === ']' || c === ':'
      ) {
        break
      }
      i++
    }
    if (i === start) return null
    tokens.push({ kind: 'primitive', raw: src.slice(start, i) })
  }
  return tokens
}

function parseValidatedTokens(raw: string, containerOnly: boolean): JsonToken[] | null {
  const trimmed = raw.trim()
  if (!trimmed) return null
  if (containerOnly && trimmed[0] !== '{' && trimmed[0] !== '[') return null
  try {
    JSON.parse(trimmed)
  } catch {
    return null
  }
  return tokenizeValidJson(trimmed)
}

/**
 * Pretty-print a JSON object/array string while preserving all numeric/string tokens verbatim.
 * Returns null if the input is not valid JSON (or not an object/array when containerOnly is true).
 */
export function formatJsonPreserve(raw: string, indent = 2, containerOnly = true): string | null {
  const tokens = parseValidatedTokens(raw, containerOnly)
  if (!tokens) return null
  const padUnit = ' '.repeat(Math.max(0, indent))
  let out = ''
  let depth = 0
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i]
    const next = tokens[i + 1]
    if (tok.kind === 'punct') {
      switch (tok.raw) {
        case '{':
        case '[':
          out += tok.raw
          if (next && next.kind === 'punct' && (next.raw === '}' || next.raw === ']')) {
            out += next.raw
            i++
          } else {
            depth++
            out += '\n' + padUnit.repeat(depth)
          }
          break
        case '}':
        case ']':
          depth = Math.max(0, depth - 1)
          out += '\n' + padUnit.repeat(depth) + tok.raw
          break
        case ':':
          out += ': '
          break
        case ',':
          out += ',\n' + padUnit.repeat(depth)
          break
      }
    } else {
      out += tok.raw
    }
  }
  return out
}

/**
 * Minify a JSON string to a single line while preserving all numeric/string tokens verbatim.
 * Returns null if the input is not valid JSON.
 */
export function minifyJsonPreserve(raw: string, containerOnly = false): string | null {
  const tokens = parseValidatedTokens(raw, containerOnly)
  if (!tokens) return null
  return tokens.map((t) => t.raw).join('')
}
