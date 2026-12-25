export interface TabSpan {
  left: number
  width: number
}

/** 将数组中的一项从 from 移到 to，返回新数组；索引无效或位置未变时返回原数组浅拷贝。 */
export function moveTab<T>(items: readonly T[], from: number, to: number): T[] {
  const next = items.slice()
  if (from < 0 || from >= next.length || to < 0 || to >= next.length || from === to) return next
  const [moved] = next.splice(from, 1)
  next.splice(to, 0, moved)
  return next
}

/**
 * 根据被拖动标签在滚动内容坐标系中的左边界与宽度，计算应落入的新索引。
 *
 * - 向右拖动：当被拖标签右边界（draggedLeft + draggedWidth）越过右侧邻居的水平中点时换位；
 * - 向左拖动：当被拖标签左边界（draggedLeft）越过左侧邻居的水平中点时换位。
 *
 * 换位前后的双向临界点均为同一坐标，对任意宽窄标签组合都不产生来回抖动。
 */
export function resolveTabDropIndex(
  spans: readonly TabSpan[],
  fromIndex: number,
  draggedLeft: number,
  draggedWidth: number,
): number {
  const n = spans.length
  if (n <= 1 || fromIndex < 0 || fromIndex >= n) return fromIndex

  const draggedRight = draggedLeft + draggedWidth
  let target = fromIndex

  // 检查是否越过右侧邻居的中点
  for (let i = fromIndex + 1; i < n; i++) {
    const mid = spans[i].left + spans[i].width / 2
    if (draggedRight > mid) target = i
    else break
  }
  if (target !== fromIndex) return target

  // 检查是否越过左侧邻居的中点
  for (let i = fromIndex - 1; i >= 0; i--) {
    const mid = spans[i].left + spans[i].width / 2
    if (draggedLeft < mid) target = i
    else break
  }
  return target
}

/** 拖动到可滚动标签栏左右边缘时，计算单帧自动滚动步长（px）。 */
export function edgeScrollSpeed(
  pointerX: number,
  containerLeft: number,
  containerRight: number,
  edge = 36,
  maxSpeed = 12,
): number {
  if (edge <= 0 || maxSpeed <= 0 || containerRight <= containerLeft) return 0
  if (pointerX < containerLeft + edge) {
    const ratio = Math.min(1, Math.max(0, (containerLeft + edge - pointerX) / edge))
    return -Math.ceil(ratio * maxSpeed)
  }
  if (pointerX > containerRight - edge) {
    const ratio = Math.min(1, Math.max(0, (pointerX - (containerRight - edge)) / edge))
    return Math.ceil(ratio * maxSpeed)
  }
  return 0
}

export interface RenameableDbTab {
  key: string
  rev?: number
  kind: string
  conn: { id: string }
  db: string
  schema?: string
  table?: string
  title: string
  view?: boolean
}

export interface RenameDbTabsResult<T extends RenameableDbTab> {
  changed: boolean
  tabs: T[]
  active: string
  evictedKeys: string[]
  refreshedKeys: string[]
  migrated: Array<{ oldKey: string; newKey: string }>
}

/**
 * 两阶段迁移改名后的表/设计标签：
 * Pass 1 先剔除所有会被旧表标签取代的目标 key 冲突标签；
 * Pass 2 使用调用方提供的单调递增 nextRev 迁入匹配旧表标签，并对未被迁移取代的同名陈旧目标标签（如设计器改名或原旧表未打开时遗留的 t:...:new / g:...:new）原地递增 rev 强制重挂载。
 */
export function renameDbTabs<T extends RenameableDbTab>(
  tabs: readonly T[],
  active: string,
  loadedTabs: Set<string>,
  opts: {
    connId: string
    db: string
    schema?: string
    oldTable: string
    newTable: string
    excludeKey?: string
    view?: boolean
    nextRev: () => number
  },
): RenameDbTabsResult<T> {
  const normSchema = opts.schema ?? ''
  const targetTableKey = `t:${opts.connId}:${opts.db}:${normSchema}:${opts.newTable}`
  const targetDesignKey = `g:${opts.connId}:${opts.db}:${normSchema}:${opts.newTable}`
  const matching = new Set(
    tabs.filter(
      (t) =>
        t.key !== opts.excludeKey &&
        t.conn.id === opts.connId &&
        t.db === opts.db &&
        (t.schema ?? '') === normSchema &&
        t.table === opts.oldTable &&
        (t.kind === 'table' || t.kind === 'design'),
    ),
  )
  const matchingTargetKeys = new Set<string>()
  for (const t of matching) {
    matchingTargetKeys.add(t.kind === 'table' ? targetTableKey : targetDesignKey)
  }
  const evictedKeys: string[] = []
  const kept: T[] = []
  for (const t of tabs) {
    if (!matching.has(t) && matchingTargetKeys.has(t.key)) {
      evictedKeys.push(t.key)
      loadedTabs.delete(t.key)
      continue
    }
    kept.push(t)
  }
  let nextActive = active
  const refreshedKeys: string[] = []
  const migrated: Array<{ oldKey: string; newKey: string }> = []
  const nextTabs = kept.map((t) => {
    if (matching.has(t)) {
      const oldKey = t.key
      const newKey = t.kind === 'table' ? targetTableKey : targetDesignKey
      const replaced: T = {
        ...t,
        key: newKey,
        rev: opts.nextRev(),
        table: opts.newTable,
        title: t.kind === 'design' ? `设计 ${opts.newTable}` : opts.newTable,
        ...(t.kind === 'table' && opts.view !== undefined ? { view: opts.view } : {}),
      }
      if (nextActive === oldKey) nextActive = newKey
      if (loadedTabs.has(oldKey) || nextActive === newKey) {
        loadedTabs.delete(oldKey)
        loadedTabs.add(newKey)
      }
      migrated.push({ oldKey, newKey })
      return replaced
    }
    // 同名目标标签已存在但对应旧表标签未打开或被 excludeKey 排除（如 DbDesign 保存改名）：原地递增 rev 强制销毁重建，防止沿用已删旧表数据或错误 view 标记
    if (t.key !== opts.excludeKey && (t.key === targetTableKey || t.key === targetDesignKey)) {
      refreshedKeys.push(t.key)
      return {
        ...t,
        rev: opts.nextRev(),
        ...(t.kind === 'table' && opts.view !== undefined ? { view: opts.view } : {}),
      }
    }
    return t
  })
  if (!migrated.length && !refreshedKeys.length) {
    return { changed: false, tabs: tabs.slice(), active, evictedKeys: [], refreshedKeys: [], migrated: [] }
  }
  if (nextActive) loadedTabs.add(nextActive)
  return { changed: true, tabs: nextTabs, active: nextActive, evictedKeys, refreshedKeys, migrated }
}

export interface QueryTabLike {
  kind: string
  sql?: string
  saved?: string
  savedSql?: string
  initialSql?: string
}

/** 未保存的查询标签在用户输入或修改了非空草稿时视为未保存草稿，关闭前需要二次确认。 */
export function isQueryTabUnsavedDraft(t: QueryTabLike): boolean {
  return t.kind === 'query' && !t.saved && !!(t.sql ?? '').trim() && (t.sql ?? '') !== (t.initialSql ?? '')
}

/** 查询标签是否存在未保存内容（已保存查询被修改，或未保存查询存在非空草稿）。 */
export function isQueryTabDirty(t: QueryTabLike): boolean {
  if (t.kind !== 'query') return false
  return t.saved ? (t.sql ?? '') !== (t.savedSql ?? '') : isQueryTabUnsavedDraft(t)
}
