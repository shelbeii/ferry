import { beforeEach, describe, expect, it } from 'vitest'
import {
  addTerminalSnippet,
  clampTermFontSize,
  findUrlsInLine,
  removeTerminalSnippet,
  resetTerminalSnippets,
  searchTerminalLines,
  terminalSnippets,
  updateTerminalSnippet,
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
})
