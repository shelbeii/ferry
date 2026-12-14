import { describe, expect, it, vi } from 'vitest'
import { formatFileOwner, sortFileEntries } from './fileSort'
import type { FileEntry } from './ferry'

const mk = (overrides: Partial<FileEntry> & Pick<FileEntry, 'name'>): FileEntry => ({
  size: 0,
  mode: '-rw-r--r--',
  dir: false,
  mtime: '2026-12-01T10:00:00Z',
  ...overrides,
})

describe('文件列表排序与属主格式', () => {
  it('目录始终排在文件前面，名称支持自然数字排序与升降序', () => {
    const entries = [
      mk({ name: 'log10.txt' }),
      mk({ name: 'log2.txt' }),
      mk({ name: 'dirB', dir: true }),
      mk({ name: 'dirA', dir: true }),
    ]
    expect(sortFileEntries(entries, 'name', 'asc').map((e) => e.name)).toEqual(['dirA', 'dirB', 'log2.txt', 'log10.txt'])
    expect(sortFileEntries(entries, 'name', 'desc').map((e) => e.name)).toEqual(['dirB', 'dirA', 'log10.txt', 'log2.txt'])
  })

  it('按修改时间倒序可把最新日志排在最前', () => {
    const entries = [
      mk({ name: 'old.log', mtime: '2026-11-25T23:59:00Z' }),
      mk({ name: 'new.log', mtime: '2026-12-01T14:24:00Z' }),
      mk({ name: 'mid.log', mtime: '2026-11-30T16:26:00Z' }),
      mk({ name: 'sub', dir: true, mtime: '2026-11-01T00:00:00Z' }),
    ]
    expect(sortFileEntries(entries, 'mtime', 'desc').map((e) => e.name)).toEqual(['sub', 'new.log', 'mid.log', 'old.log'])
  })

  it('按大小排序支持文件大小和已统计的目录大小', () => {
    const entries = [
      mk({ name: 'small.log', size: 100 }),
      mk({ name: 'big.log', size: 50000 }),
      mk({ name: 'd1', dir: true }),
      mk({ name: 'd2', dir: true }),
      mk({ name: 'd3', dir: true }),
    ]
    const measured: Record<string, number> = { d1: 200, d2: 5000 }
    expect(sortFileEntries(entries, 'size', 'desc', (e) => measured[e.name]).map((e) => e.name)).toEqual(['d2', 'd1', 'd3', 'big.log', 'small.log'])
    expect(sortFileEntries(entries, 'size', 'asc', (e) => measured[e.name]).map((e) => e.name)).toEqual(['d1', 'd2', 'd3', 'small.log', 'big.log'])
  })

  it('格式化属主与属组名称，同名合并，缺失用户名时退回 root 或数字 ID', () => {
    expect(formatFileOwner({ owner: 'suidao3', group: 'suidao3', uid: 1002, gid: 1002 })).toBe('suidao3')
    expect(formatFileOwner({ owner: 'nginx', group: 'adm', uid: 998, gid: 4 })).toBe('nginx:adm')
    expect(formatFileOwner({ uid: 0, gid: 0 })).toBe('root')
    expect(formatFileOwner({ uid: 1001, gid: 1002 })).toBe('#1001:#1002')
    expect(formatFileOwner({})).toBe('')
  })
})

it('5 万项排序不在比较器里重复解析日期', () => {
  const rows = Array.from({ length: 50000 }, (_, i) => mk({ name: '文件' + (50000 - i) }))
  const parse = vi.spyOn(Date, 'parse')
  try {
    const sorted = sortFileEntries(rows, 'mtime', 'asc')
    expect(parse).toHaveBeenCalledTimes(rows.length)
    expect(sorted[1].name).toBe('文件2')
    expect(sorted[49999]).toBe(rows[0])
  } finally {
    parse.mockRestore()
  }
})
