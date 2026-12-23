// 「数据库」查询窗口、DDL 显示用的 SQL 编辑器（CodeMirror）。
import { Compartment, EditorState, type Extension } from '@codemirror/state'
import {
  EditorView, keymap, lineNumbers, highlightActiveLine, highlightActiveLineGutter, highlightSpecialChars, drawSelection, tooltips,
} from '@codemirror/view'
import { defaultKeymap, history, historyKeymap, indentWithTab } from '@codemirror/commands'
import { bracketMatching, indentOnInput, syntaxHighlighting, defaultHighlightStyle } from '@codemirror/language'
import { autocompletion, closeBrackets, closeBracketsKeymap, completionKeymap } from '@codemirror/autocomplete'
import { highlightSelectionMatches, searchKeymap } from '@codemirror/search'
import { sql, MySQL, PostgreSQL, MSSQL, SQLite, type SQLNamespace } from '@codemirror/lang-sql'
import { oneDark } from '@codemirror/theme-one-dark'
import { ferrySearch } from './searchPanel'

export type SqlEditorKind = 'mysql' | 'postgres' | 'sqlserver' | 'sqlite' | 'clickhouse' | 'dm' | 'kingbase'

export interface SqlEditorOptions {
  parent: HTMLElement
  doc: string
  kind: SqlEditorKind
  dark: boolean
  readOnly?: boolean
  /** 补全用的表、列：{ 表: [列…] } 或 { 模式: { 表: [列…] } } */
  schema?: SQLNamespace
  defaultTable?: string
  onChange?: (text: string) => void
  /** Ctrl+Enter：执行（选中了就执行选中的，否则执行光标所在的那一条） */
  onRun?: (text: string, all: boolean) => void
}

export interface SqlEditor {
  view: EditorView
  setDark(dark: boolean): void
  setSchema(schema: SQLNamespace | undefined): void
  setDoc(text: string): void
  /** 选中的文字；没选中时为空 */
  selection(): string
  /** 光标所在的那条语句（词法感知切分） */
  current(): string
  focus(): void
}

export interface SqlStatementRange {
  sql: string
  /** 原始文本中的起始偏移（含前导空白/注释之后的起始点，保留尾随分号） */
  from: number
  /** 原始文本中的结束偏移（含末尾分号，不含后继语句） */
  to: number
  hasSemicolon: boolean
}

const lightTheme = EditorView.theme({
  '.cm-gutters': { backgroundColor: 'var(--el-fill-color-lighter)', borderRight: '1px solid var(--el-border-color-lighter)' },
})

const commonTheme = EditorView.theme({
  '&': { height: '100%', fontSize: '13px' },
  '&.cm-focused': { outline: 'none' },
  '.cm-scroller': { fontFamily: "'SF Mono', Menlo, Monaco, 'Cascadia Mono', Consolas, 'Courier New', monospace", lineHeight: '1.55' },
  '.cm-tooltip.cm-tooltip-autocomplete > ul': { fontFamily: "'SF Mono', Menlo, Monaco, 'Cascadia Mono', Consolas, 'Courier New', monospace" },
})
const dialects = { mysql: MySQL, postgres: PostgreSQL, sqlserver: MSSQL, sqlite: SQLite, clickhouse: MySQL, dm: PostgreSQL, kingbase: PostgreSQL }

function isIdentChar(ch: string): boolean {
  return ch === '_' || ch === '$' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch.charCodeAt(0) >= 0x80
}

function matchDollarTag(text: string, i: number): string | null {
  if (text[i] !== '$') return null
  // PostgreSQL dollar-quote 不能紧跟在标识符字符后面（如 a$b$c 中的 $b$ 是标识符而非 dollar-quote）
  if (i > 0 && isIdentChar(text[i - 1])) return null
  for (let j = i + 1; j < text.length; j++) {
    const ch = text[j]
    if (ch === '$') return text.slice(i, j + 1)
    if (!(ch === '_' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (j > i + 1 && ch >= '0' && ch <= '9'))) {
      return null
    }
  }
  return null
}

/**
 * 词法感知 SQL 语句切分器：
 * 正确跳过单引号/双引号/反引号/方括号字面量与标识符、-- / # / /* *\/ 注释、
 * 以及 PostgreSQL / Kingbase / ClickHouse 的 $$...$$ 与 $tag$...$tag$ 块，
 * 避免在字符串或函数体内的分号处误截断。
 */
export function splitStatements(text: string, kind: SqlEditorKind = 'postgres'): SqlStatementRange[] {
  const n = text.length
  const out: SqlStatementRange[] = []
  const allowBackslash = kind === 'mysql' || kind === 'clickhouse'
  const allowPGEscape = kind === 'postgres' || kind === 'kingbase'
  const allowBacktick = kind === 'mysql' || kind === 'sqlite' || kind === 'clickhouse'
  const allowHashComment = kind === 'mysql' || kind === 'clickhouse'
  const allowBracketIdent = kind === 'sqlserver' || kind === 'sqlite'
  const allowDollar = kind === 'postgres' || kind === 'kingbase' || kind === 'clickhouse'
  const nestedBlockComment = kind === 'postgres' || kind === 'kingbase' || kind === 'sqlserver'

  let segStart = 0
  let hasCode = false

  const pushSegment = (end: number, hasSemi: boolean) => {
    const raw = text.slice(segStart, end)
    const trimmed = raw.trim()
    if (hasCode && trimmed) {
      const lead = raw.indexOf(trimmed)
      out.push({
        sql: trimmed,
        from: segStart + (lead >= 0 ? lead : 0),
        to: end,
        hasSemicolon: hasSemi,
      })
    }
    segStart = end
    hasCode = false
  }

  let i = 0
  while (i < n) {
    const c = text[i]
    // 单行注释 --
    if (c === '-' && i + 1 < n && text[i + 1] === '-') {
      const nl = text.indexOf('\n', i + 2)
      i = nl < 0 ? n : nl + 1
      continue
    }
    // MySQL / ClickHouse # 单行注释
    if (allowHashComment && c === '#') {
      const nl = text.indexOf('\n', i + 1)
      i = nl < 0 ? n : nl + 1
      continue
    }
    // 块注释 /* ... */
    if (c === '/' && i + 1 < n && text[i + 1] === '*') {
      let depth = 1
      i += 2
      while (i < n && depth > 0) {
        if (nestedBlockComment && text[i] === '/' && i + 1 < n && text[i + 1] === '*') {
          depth++
          i += 2
        } else if (text[i] === '*' && i + 1 < n && text[i + 1] === '/') {
          depth--
          i += 2
        } else {
          i++
        }
      }
      continue
    }
    // PostgreSQL / Kingbase E'...' / e'...' 反斜杠转义字符串
    if (allowPGEscape && (c === 'e' || c === 'E') && i + 1 < n && text[i + 1] === '\'' && (i === 0 || !isIdentChar(text[i - 1]))) {
      hasCode = true
      i += 2
      while (i < n) {
        if (text[i] === '\\' && i + 1 < n) {
          i += 2
          continue
        }
        if (text[i] === '\'') {
          if (i + 1 < n && text[i + 1] === '\'') {
            i += 2
            continue
          }
          i++
          break
        }
        i++
      }
      continue
    }
    // 引号字面量 / 标识符
    if (c === '\'' || c === '"' || (allowBacktick && c === '`')) {
      hasCode = true
      const q = c
      i++
      while (i < n) {
        if (allowBackslash && q !== '`' && text[i] === '\\' && i + 1 < n) {
          i += 2
          continue
        }
        if (text[i] === q) {
          if (i + 1 < n && text[i + 1] === q) {
            i += 2
            continue
          }
          i++
          break
        }
        i++
      }
      continue
    }
    // 方括号标识符 [name]
    if (allowBracketIdent && c === '[') {
      hasCode = true
      i++
      while (i < n) {
        if (text[i] === ']') {
          if (i + 1 < n && text[i + 1] === ']') {
            i += 2
            continue
          }
          i++
          break
        }
        i++
      }
      continue
    }
    // PostgreSQL / Kingbase / ClickHouse dollar-quoting $$...$$ / $tag$...$tag$
    if (allowDollar && c === '$') {
      const tag = matchDollarTag(text, i)
      if (tag) {
        hasCode = true
        const close = text.indexOf(tag, i + tag.length)
        i = close < 0 ? n : close + tag.length
        continue
      }
    }
    // 语句分隔分号
    if (c === ';') {
      pushSegment(i + 1, true)
      i++
      continue
    }
    if (!/\s/.test(c)) hasCode = true
    i++
  }
  pushSegment(n, false)
  return out
}

/** 光标所在的语句：按词法切分后定位包含光标（或紧邻光标之前）的语句。 */
export function statementAt(text: string, pos: number, kind: SqlEditorKind = 'postgres'): string {
  const stmts = splitStatements(text, kind)
  if (!stmts.length) return ''
  const clamped = Math.max(0, Math.min(pos, text.length))
  // 1. 光标落在某条语句区间内（含紧贴末尾分号之后）
  for (const s of stmts) {
    if (clamped >= s.from && clamped <= s.to) return s.sql
  }
  // 2. 光标在空白或注释间隙中：若前面语句与光标间只有空白且紧接分号，优先取前一条；否则取下一条或最后一条
  let prev: SqlStatementRange | undefined
  let next: SqlStatementRange | undefined
  for (const s of stmts) {
    if (s.to <= clamped) prev = s
    else if (!next) next = s
  }
  if (prev && text.slice(prev.to, clamped).trim() === '') {
    // 若光标在同一行紧跟分号后，或后面没有语句了，执行前一条；否则若换行后有下一条则执行下一条
    if (!next || !text.slice(prev.to, clamped).includes('\n')) return prev.sql
  }
  return (next ?? prev ?? stmts[0]).sql
}

export function createSqlEditor(o: SqlEditorOptions): SqlEditor {
  const themeSlot = new Compartment()
  const langSlot = new Compartment()
  const themeOf = (dark: boolean): Extension => (dark ? oneDark : [lightTheme, syntaxHighlighting(defaultHighlightStyle, { fallback: true })])
  const langOf = (schema?: SQLNamespace) =>
    sql({ dialect: dialects[o.kind], schema, defaultTable: o.defaultTable, upperCaseKeywords: true })
  let view: EditorView
  const run = (all: boolean) => {
    const sel = view.state.selection.main
    const doc = view.state.doc.toString()
    const text = sel.empty ? (all ? doc : statementAt(doc, sel.head, o.kind)) : view.state.sliceDoc(sel.from, sel.to)
    o.onRun?.(text, all && sel.empty)
    return true
  }
  view = new EditorView({
    parent: o.parent,
    state: EditorState.create({
      doc: o.doc,
      extensions: [
        lineNumbers(),
        highlightActiveLineGutter(),
        highlightSpecialChars(),
        history(),
        drawSelection(),
        EditorState.allowMultipleSelections.of(true),
        indentOnInput(),
        bracketMatching(),
        closeBrackets(),
        highlightActiveLine(),
        highlightSelectionMatches(),
        ferrySearch(),
        langSlot.of(langOf(o.schema)),
        tooltips({ parent: document.body }),
        autocompletion({ icons: true }),
        commonTheme,
        themeSlot.of(themeOf(o.dark)),
        EditorState.readOnly.of(!!o.readOnly),
        EditorView.editable.of(!o.readOnly),
        keymap.of([
          { key: 'Mod-Enter', preventDefault: true, run: () => run(false) },
          { key: 'Shift-Mod-Enter', preventDefault: true, run: () => run(true) },
          { key: 'F9', preventDefault: true, run: () => run(true) },
          ...closeBracketsKeymap,
          ...defaultKeymap,
          ...searchKeymap,
          ...historyKeymap,
          ...completionKeymap,
          indentWithTab,
        ]),
        EditorView.updateListener.of((u) => {
          if (u.docChanged) o.onChange?.(u.state.doc.toString())
        }),
      ],
    }),
  })
  return {
    view,
    setDark(dark) {
      view.dispatch({ effects: themeSlot.reconfigure(themeOf(dark)) })
    },
    setSchema(schema) {
      view.dispatch({ effects: langSlot.reconfigure(langOf(schema)) })
    },
    setDoc(text) {
      if (view.state.doc.toString() !== text) view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: text } })
    },
    selection() {
      const sel = view.state.selection.main
      return sel.empty ? '' : view.state.sliceDoc(sel.from, sel.to)
    },
    current() {
      return statementAt(view.state.doc.toString(), view.state.selection.main.head, o.kind)
    },
    focus() {
      view.focus()
    },
  }
}
