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

export interface MigrateDbTabKeyResult<T extends { key: string; mountId?: string; rev?: number }> {
  changed: boolean
  tabs: T[]
  active: string
  evictedKeys: string[]
  migrated: boolean
}

/**
 * 计算标签页与面板的 Vue :key：
 * - 分配了稳定 mountId 的标签在迁移逻辑 key 时保持同一组件实例不卸载重挂载；
 * - 仅在 rev 递增（强制重挂载：如表改名刷新或连接端点变更）时才改变 VNode key。
 */
export function dbTabVNodeKey(t: { key: string; mountId?: string; rev?: number }): string {
  const base = t.mountId || t.key
  return t.rev ? `${base}#${t.rev}` : base
}

/**
 * 迁移单个标签页（如新建或改名保存后的函数、存储过程、触发器）到新的规范 key：
 * - 若 newKey === oldKey：原地 patch，不触发重挂载；
 * - 若 newKey !== oldKey：先淘汰任何已存在的同名冲突标签，再将目标标签迁移至 newKey，同步更新 active 与 loadedTabs；
 *   若目标标签拥有稳定 mountId（且不与被淘汰标签冲突），保持其 VNode 挂载键不变（不递增 rev），保留编辑器实例与撤销栈；
 *   仅在未分配 mountId 且淘汰了同名旧标签时递增 rev，避免与被淘汰旧标签撞车。
 */
export function migrateDbTabKey<T extends { key: string; mountId?: string; rev?: number }>(
  tabs: readonly T[],
  active: string,
  loadedTabs: Set<string>,
  opts: {
    oldKey: string
    newKey: string
    patch: (t: T) => T
    nextRev?: () => number
  },
): MigrateDbTabKeyResult<T> {
  const { oldKey, newKey, patch, nextRev } = opts
  if (!tabs.some((t) => t.key === oldKey)) {
    return { changed: false, tabs: tabs.slice(), active, evictedKeys: [], migrated: false }
  }
  if (oldKey === newKey) {
    return {
      changed: true,
      tabs: tabs.map((t) => (t.key === oldKey ? patch(t) : t)),
      active,
      evictedKeys: [],
      migrated: false,
    }
  }
  const evictedKeys: string[] = []
  const evictedMountIds = new Set<string>()
  const kept: T[] = []
  for (const t of tabs) {
    if (t.key === newKey) {
      evictedKeys.push(t.key)
      if (t.mountId) evictedMountIds.add(t.mountId)
      loadedTabs.delete(t.key)
      continue
    }
    kept.push(t)
  }
  const nextActive = active === oldKey || active === newKey ? newKey : active
  const nextTabs = kept.map((t) => {
    if (t.key !== oldKey) return t
    const updated = patch(t)
    if (loadedTabs.has(oldKey) || nextActive === newKey) {
      loadedTabs.delete(oldKey)
      loadedTabs.add(newKey)
    }
    const needsRemount = (!updated.mountId || evictedMountIds.has(updated.mountId)) && evictedKeys.length > 0
    return needsRemount && nextRev ? { ...updated, key: newKey, rev: nextRev() } : { ...updated, key: newKey }
  })
  if (nextActive) loadedTabs.add(nextActive)
  return { changed: true, tabs: nextTabs, active: nextActive, evictedKeys, migrated: true }
}

export interface ConnEndpointLike {
  id?: string
  kind?: string
  host?: string
  port?: number
  file?: string
  via?: { config?: string; target?: string } | null
  container?: string
  software?: string
  database?: string
  authSource?: string
  direct?: boolean
}

/** 计算数据库连接实际指向的目标端点签名（用于判断是否需要重置已打开的数据/结构/对象标签页）。 */
export function connEndpointSignature(c: ConnEndpointLike): string {
  const viaCfg = (c.via?.config ?? '').replace(/\\/g, '/').replace(/\/+/g, '/').replace(/\/$/, '')
  return JSON.stringify([
    c.kind ?? '',
    (c.host ?? '').trim(),
    Number(c.port ?? 0),
    (c.file ?? '').trim(),
    c.via ? [viaCfg, c.via.target ?? ''] : null,
    (c.container ?? '').trim(),
    (c.software ?? '').trim(),
    (c.database ?? '').trim(),
    (c.authSource ?? '').trim(),
    !!c.direct,
  ])
}

export interface ReconcileSavedConnTabsResult<T extends { key: string; rev?: number; kind: string; conn: ConnEndpointLike }> {
  tabs: T[]
  active: string
  closedKeys: string[]
  resetKeys: string[]
}

/**
 * 编辑保存连接后协调该连接下已打开的标签页：
 * - 数据库引擎 kind 变更：关闭该连接的全部标签页，防止跨引擎组件错配；
 * - 实际目标端点变更（host/port/file/via/container/database 等）：保留查询标签（DbQuery 自身响应 conn 变更并保留 SQL 草稿），其余标签页递增 rev 强制重建并重新拉取目标数据，防止把旧库行主键提交到新服务器；
 * - 仅修改连接名/只读/AI 等非端点属性：原地更新 conn 引用。
 */
export function reconcileSavedConnTabs<C extends ConnEndpointLike & { id: string; kind: string }, T extends { key: string; rev?: number; kind: string; conn: C }>(
  tabs: readonly T[],
  active: string,
  loadedTabs: Set<string>,
  savedConn: C,
  nextRev: () => number,
): ReconcileSavedConnTabsResult<T> {
  const nextSig = connEndpointSignature(savedConn)
  const beforeIdx = tabs.findIndex((t) => t.key === active)
  const closedKeys: string[] = []
  const resetKeys: string[] = []
  const nextTabs: T[] = []
  for (const t of tabs) {
    if (t.conn.id !== savedConn.id) {
      nextTabs.push(t)
      continue
    }
    if (t.conn.kind !== savedConn.kind) {
      closedKeys.push(t.key)
      loadedTabs.delete(t.key)
      continue
    }
    if (connEndpointSignature(t.conn) !== nextSig) {
      if (t.kind === 'query') {
        nextTabs.push({ ...t, conn: savedConn })
      } else {
        resetKeys.push(t.key)
        nextTabs.push({ ...t, conn: savedConn, rev: nextRev() })
      }
      continue
    }
    nextTabs.push({ ...t, conn: savedConn })
  }
  let nextActive = active
  if (!nextTabs.some((t) => t.key === nextActive)) {
    nextActive = nextTabs[Math.min(Math.max(beforeIdx, 0), nextTabs.length - 1)]?.key ?? ''
  }
  if (nextActive) loadedTabs.add(nextActive)
  return { tabs: nextTabs, active: nextActive, closedKeys, resetKeys }
}

export interface ObjItemLike {
  kind: 'table' | 'view' | 'func' | 'trigger' | 'query' | 'backup'
  t?: unknown
  r?: unknown
  tr?: unknown
  f?: unknown
}

/** 校验「对象」列表中的行对象与当前对象分类 what 是否一致，防止切换分类加载窗口期跨分类误操作或解引用崩溃。 */
export function objItemMatchesWhat(
  it: ObjItemLike,
  what?: 'all' | 'table' | 'view' | 'func' | 'trigger' | 'query' | 'backup',
): boolean {
  switch (what ?? 'all') {
    case 'all': return (it.kind === 'table' || it.kind === 'view') && !!it.t
    case 'table': return it.kind === 'table' && !!it.t
    case 'view': return it.kind === 'view' && !!it.t
    case 'func': return it.kind === 'func' && !!it.r
    case 'trigger': return it.kind === 'trigger' && !!it.tr
    case 'query': return it.kind === 'query' && !!it.f
    case 'backup': return it.kind === 'backup' && !!it.f
  }
}
