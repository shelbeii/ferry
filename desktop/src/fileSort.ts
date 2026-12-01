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
  const factor = dir === 'asc' ? 1 : -1
  return entries.slice().sort((a, b) => {
    if (a.dir !== b.dir) return Number(b.dir) - Number(a.dir)
    if (key === 'mtime') {
      const ta = Date.parse(a.mtime) || 0
      const tb = Date.parse(b.mtime) || 0
      if (ta !== tb) return (ta - tb) * factor
    } else if (key === 'size') {
      const sa = a.dir ? (measuredSize?.(a) ?? -1) : a.size
      const sb = b.dir ? (measuredSize?.(b) ?? -1) : b.size
      if (sa !== sb) {
        // 未统计大小的目录始终排在已统计目录之后，避免升序时挤到顶部
        if (a.dir && (sa < 0 || sb < 0)) return sa < 0 ? 1 : -1
        return (sa - sb) * factor
      }
    }
    return nameOrder.compare(a.name, b.name) * (key === 'name' ? factor : 1)
  })
}

export function formatFileOwner(entry: Pick<FileEntry, 'owner' | 'group' | 'uid' | 'gid'>): string {
  const user = entry.owner || (entry.uid === 0 ? 'root' : entry.uid !== undefined ? `#${entry.uid}` : '')
  if (!user) return ''
  const grp = entry.group || (entry.gid === 0 ? 'root' : entry.gid !== undefined ? `#${entry.gid}` : '')
  return grp && grp !== user ? `${user}:${grp}` : user
}
