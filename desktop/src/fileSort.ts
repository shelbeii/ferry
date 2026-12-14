import type { FileEntry } from './ferry'

export type FileSortKey = 'name' | 'size' | 'mtime'
export type FileSortDir = 'asc' | 'desc'

const nameOrder = new Intl.Collator('zh-CN', { numeric: true })

export function sortFileEntries(
  entries: FileEntry[],
  key: FileSortKey,
  dir: FileSortDir,
  measuredSize?: (entry: FileEntry) => number | undefined,
): FileEntry[] {
  const sizes = key === 'size' ? entries.map(e => e.dir ? measuredSize?.(e) ?? -1 : e.size) : []
  return Array.from(fileOrder(entries, key, dir, sizes), i => entries[i])
}

export interface FileOrderRequest {
  entries: Pick<FileEntry, 'name' | 'dir' | 'mtime'>[]
  key: FileSortKey
  dir: FileSortDir
  sizes: number[]
}

// 只返回排列下标，保留面板里原始对象、勾选状态与目录大小缓存。
export function fileOrder(entries: FileOrderRequest['entries'], key: FileSortKey, dir: FileSortDir, sizes: number[]) {
  const factor = dir === 'asc' ? 1 : -1
  const values = key === 'mtime' ? entries.map(e => Date.parse(e.mtime) || 0) : sizes
  const compareName = nameOrder.compare
  const order = Uint32Array.from(entries, (_, i) => i)
  return order.sort((i, j) => {
    const a = entries[i], b = entries[j]
    if (a.dir !== b.dir) return a.dir ? -1 : 1
    if (key !== 'name' && values[i] !== values[j]) {
      if (key === 'size' && a.dir && (values[i] < 0 || values[j] < 0)) return values[i] < 0 ? 1 : -1
      return (values[i] - values[j]) * factor
    }
    return compareName(a.name, b.name) * (key === 'name' ? factor : 1)
  })
}

export function formatFileOwner(entry: Pick<FileEntry, 'owner' | 'group' | 'uid' | 'gid'>): string {
  const user = entry.owner || (entry.uid === 0 ? 'root' : entry.uid !== undefined ? `#${entry.uid}` : '')
  if (!user) return ''
  const grp = entry.group || (entry.gid === 0 ? 'root' : entry.gid !== undefined ? `#${entry.gid}` : '')
  return grp && grp !== user ? `${user}:${grp}` : user
}
