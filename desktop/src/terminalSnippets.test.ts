import { beforeEach, describe, expect, it } from 'vitest'
import {
  addTerminalSnippet,
  clampTermFontSize,
  findUrlsInLine,
  removeTerminalSnippet,
  resetTerminalSnippets,
  searchTerminalLines,
  stringRangeToCellCols,
  terminalSnippets,
  updateTerminalSnippet,
  type TermGridCell,
} from './terminalSnippets'

describe('terminalSnippets and terminal helpers', () => {
  beforeEach(() => {
    resetTerminalSnippets()
  })

  it('supports CRUD operations on snippets', () => {
    const initialCount = terminalSnippets.value.length
    expect(initialCount).toBeGreaterThan(0)

    const created = addTerminalSnippet({ name: '查日志', command: 'journalctl -u app -n 50', category: '排障' })
    expect(terminalSnippets.value).toHaveLength(initialCount + 1)
    expect(created.newline).toBe(true)

    expect(updateTerminalSnippet(created.id, { name: '查应用日志', newline: false })).toBe(true)
    const updated = terminalSnippets.value.find((s) => s.id === created.id)
    expect(updated?.name).toBe('查应用日志')
    expect(updated?.newline).toBe(false)

    expect(removeTerminalSnippet(created.id)).toBe(true)
    expect(terminalSnippets.value).toHaveLength(initialCount)
  })

  it('searches terminal lines with plain text, case sensitivity, and safe regex', () => {
    const lines = [
      '2026-01-01 INFO server listening on :8080',
      '2026-01-01 ERROR failed to connect 10.0.0.1:5432',
      'error retry 10.0.0.2:5432',
    ]

    expect(searchTerminalLines(lines, 'error')).toEqual([
      { row: 1, col: 11, length: 5 },
      { row: 2, col: 0, length: 5 },
    ])

    expect(searchTerminalLines(lines, 'ERROR', { caseSensitive: true })).toEqual([
      { row: 1, col: 11, length: 5 },
    ])

    expect(searchTerminalLines(lines, '10\\.0\\.0\\.\\d+:5432', { regex: true })).toEqual([
      { row: 1, col: 35, length: 13 },
      { row: 2, col: 12, length: 13 },
    ])

    // Invalid regex must not throw
    expect(searchTerminalLines(lines, '[unclosed', { regex: true })).toEqual([])
  })

  it('extracts URLs from terminal lines and strips trailing punctuation', () => {
    const hits = findUrlsInLine('Visit https://example.com/docs/v1, or (http://127.0.0.1:8080/health).')
    expect(hits.map((h) => h.url)).toEqual([
      'https://example.com/docs/v1',
      'http://127.0.0.1:8080/health',
    ])
  })

  it('clamps terminal font size safely', () => {
    expect(clampTermFontSize(6)).toBe(10)
    expect(clampTermFontSize(16)).toBe(16)
    expect(clampTermFontSize(40)).toBe(24)
    expect(clampTermFontSize(Number.NaN)).toBe(14)
  })

  it('maps UTF-16 string offsets to xterm grid cell columns across CJK, emoji, and empty cells', () => {
    function toXtermCells(text: string): TermGridCell[] {
      const out: TermGridCell[] = []
      for (const ch of text) {
        const cp = ch.codePointAt(0) ?? 0
        const wide = cp >= 0x2e80
        if (ch === ' ') {
          // 模拟 xterm 空白格（chars === '', width === 1）
          out.push({ chars: '', width: 1 })
        } else if (wide) {
          out.push({ chars: ch, width: 2 }, { chars: '', width: 0 })
        } else {
          out.push({ chars: ch, width: 1 })
        }
      }
      return out
    }

    const line = '错误：访问 https://ferry.example.com:8443 失败 🚀 ok'
    const cells = toXtermCells(line)

    // URL 前有 5 个双宽汉字/全角冒号（占 10 列）+ 1 个空格（占 1 列）= 起始列 11
    const [urlHit] = findUrlsInLine(line)
    expect(stringRangeToCellCols(cells, urlHit.start, urlHit.end)).toEqual({
      col: 11,
      span: 'https://ferry.example.com:8443'.length,
    })

    // 搜索宽字符「失败」（2 个汉字 = 4 个终端网格列）
    const [failHit] = searchTerminalLines([line], '失败')
    expect(stringRangeToCellCols(cells, failHit.col, failHit.col + failHit.length)).toEqual({
      col: 11 + 30 + 1,
      span: 4,
    })

    // Emoji 代理对（UTF-16 长度 2，终端宽度 2 列）之后的 ASCII 词「ok」不偏移
    const [okHit] = searchTerminalLines([line], 'ok')
    expect(stringRangeToCellCols(cells, okHit.col, okHit.col + okHit.length)).toEqual({
      col: 11 + 30 + 1 + 4 + 1 + 2 + 1,
      span: 2,
    })
  })
})
