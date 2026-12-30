import { describe, expect, it } from 'vitest'
import {
  connEndpointSignature,
  dbTabVNodeKey,
  edgeScrollSpeed,
  isQueryTabDirty,
  isQueryTabUnsavedDraft,
  migrateDbTabKey,
  moveTab,
  objItemMatchesWhat,
  reconcileSavedConnTabs,
  renameDbTabs,
  resolveTabDropIndex,
  type RenameableDbTab,
  type TabSpan,
} from './dbTabs'

function layout(widths: readonly number[]): TabSpan[] {
  let left = 0
  return widths.map((width) => {
    const span = { left, width }
    left += width
    return span
  })
}

describe('moveTab', () => {
  it('reorders items both left and right without mutating the source array', () => {
    const orig = ['objects', 'query-1', 'gen_table', 'users']
    expect(moveTab(orig, 2, 0)).toEqual(['gen_table', 'objects', 'query-1', 'users'])
    expect(moveTab(orig, 0, 3)).toEqual(['query-1', 'gen_table', 'users', 'objects'])
    expect(moveTab(orig, 1, 2)).toEqual(['objects', 'gen_table', 'query-1', 'users'])
    expect(orig).toEqual(['objects', 'query-1', 'gen_table', 'users'])
  })

  it('keeps order unchanged when indices are equal or out of bounds', () => {
    const orig = ['a', 'b', 'c']
    expect(moveTab(orig, 1, 1)).toEqual(['a', 'b', 'c'])
    expect(moveTab(orig, -1, 1)).toEqual(['a', 'b', 'c'])
    expect(moveTab(orig, 0, 5)).toEqual(['a', 'b', 'c'])
  })
})

describe('resolveTabDropIndex', () => {
  it('swaps across neighboring tabs when crossing midpoint', () => {
    const spans = layout([120, 120, 120])
    expect(resolveTabDropIndex(spans, 0, 59, 120)).toBe(0)
    expect(resolveTabDropIndex(spans, 0, 61, 120)).toBe(1)
    expect(resolveTabDropIndex(spans, 0, 181, 120)).toBe(2)

    expect(resolveTabDropIndex(spans, 2, 181, 120)).toBe(2)
    expect(resolveTabDropIndex(spans, 2, 179, 120)).toBe(1)
    expect(resolveTabDropIndex(spans, 2, 59, 120)).toBe(0)
  })

  it('never oscillates when dragging a wide tab past narrow tabs or vice versa', () => {
    // 宽标签(220)向右跨过窄标签(80)和中等标签(110)
    const widths = [220, 80, 110]
    const before = layout(widths)
    // 拖到 draggedLeft = 41 -> draggedRight = 261 > B 中点(260) -> 换到 index 1
    const target1 = resolveTabDropIndex(before, 0, 41, 220)
    expect(target1).toBe(1)
    const after1 = layout(moveTab(widths, 0, target1))
    // 同一指针位置(draggedLeft = 41)不能触发回退抖动
    expect(resolveTabDropIndex(after1, target1, 41, 220)).toBe(1)

    // 一步快拖跨过多个窄标签：draggedLeft = 136 -> draggedRight = 356 > C 中点(355) -> 换到 index 2
    const target2 = resolveTabDropIndex(before, 0, 136, 220)
    expect(target2).toBe(2)
    const after2 = layout(moveTab(widths, 0, target2))
    expect(resolveTabDropIndex(after2, target2, 136, 220)).toBe(2)

    // 窄标签(80)向左跨过宽标签(220)
    const narrowLeftWidths = [220, 80]
    const nlBefore = layout(narrowLeftWidths)
    const nlTarget = resolveTabDropIndex(nlBefore, 1, 109, 80)
    expect(nlTarget).toBe(0)
    const nlAfter = layout(moveTab(narrowLeftWidths, 1, nlTarget))
    expect(resolveTabDropIndex(nlAfter, nlTarget, 109, 80)).toBe(0)
  })
})

describe('edgeScrollSpeed', () => {
  it('returns negative near left edge, positive near right edge, and zero inside', () => {
    expect(edgeScrollSpeed(100, 100, 500, 36, 12)).toBe(-12)
    expect(edgeScrollSpeed(118, 100, 500, 36, 12)).toBe(-6)
    expect(edgeScrollSpeed(300, 100, 500, 36, 12)).toBe(0)
    expect(edgeScrollSpeed(482, 100, 500, 36, 12)).toBe(6)
    expect(edgeScrollSpeed(500, 100, 500, 36, 12)).toBe(12)
  })
})

describe('renameDbTabs', () => {
  it('keeps renamed active tab loaded when [old, new] order evicts conflicting target tab', () => {
    let rev = 1
    const oldKey = 't:c1:app::old_tbl'
    const newKey = 't:c1:app::new_tbl'
    const tabs: RenameableDbTab[] = [
      { key: oldKey, kind: 'table', conn: { id: 'c1' }, db: 'app', table: 'old_tbl', title: 'old_tbl' },
      // 模拟冲突标签之前曾改名过（rev === 1）
      { key: newKey, rev: 1, kind: 'table', conn: { id: 'c1' }, db: 'app', table: 'new_tbl', title: 'new_tbl' },
    ]
    const loaded = new Set<string>([oldKey, newKey])
    const res = renameDbTabs(tabs, oldKey, loaded, {
      connId: 'c1',
      db: 'app',
      oldTable: 'old_tbl',
      newTable: 'new_tbl',
      nextRev: () => ++rev,
    })
    expect(res.changed).toBe(true)
    expect(res.tabs).toHaveLength(1)
    expect(res.tabs[0].key).toBe(newKey)
    expect(res.tabs[0].table).toBe('new_tbl')
    // 单调递增 rev 绝不与被淘汰标签的 rev=1 撞车
    expect(res.tabs[0].rev).toBe(2)
    expect(res.active).toBe(newKey)
    expect(loaded.has(newKey)).toBe(true)
    expect(loaded.has(oldKey)).toBe(false)
    expect(res.evictedKeys).toEqual([newKey])
    expect(res.migrated).toEqual([{ oldKey, newKey }])
  })

  it('refreshes stale pre-existing target tabs in place when oldTable tab is absent or excluded', () => {
    let rev = 10
    const oldDesignKey = 'g:c1:app::a'
    const staleTableKey = 't:c1:app::b'
    const staleDesignKey = 'g:c1:app::b'
    const tabs: RenameableDbTab[] = [
      { key: oldDesignKey, kind: 'design', conn: { id: 'c1' }, db: 'app', table: 'a', title: '设计 a' },
      { key: staleTableKey, rev: 1, kind: 'table', conn: { id: 'c1' }, db: 'app', table: 'b', title: 'b', view: false },
      { key: staleDesignKey, rev: 2, kind: 'design', conn: { id: 'c1' }, db: 'app', table: 'b', title: '设计 b' },
    ]
    const loaded = new Set<string>([oldDesignKey, staleTableKey])
    // 模拟 DbDesign 保存改名（excludeKey 排除 g:...:a，且 t:...:a 未打开）
    const res = renameDbTabs(tabs, oldDesignKey, loaded, {
      connId: 'c1',
      db: 'app',
      oldTable: 'a',
      newTable: 'b',
      excludeKey: oldDesignKey,
      view: false,
      nextRev: () => ++rev,
    })
    expect(res.changed).toBe(true)
    expect(res.refreshedKeys).toEqual([staleTableKey, staleDesignKey])
    expect(res.tabs.find((t) => t.key === staleTableKey)?.rev).toBe(11)
    expect(res.tabs.find((t) => t.key === staleDesignKey)?.rev).toBe(12)

    // 模拟树上把视图 v1 重命名覆盖原普通表 b（更新 view: true 并递增 rev）
    const resView = renameDbTabs(
      [{ key: staleTableKey, rev: 11, kind: 'table', conn: { id: 'c1' }, db: 'app', table: 'b', title: 'b', view: false }],
      staleTableKey,
      new Set([staleTableKey]),
      { connId: 'c1', db: 'app', oldTable: 'v1', newTable: 'b', view: true, nextRev: () => ++rev },
    )
    expect(resView.changed).toBe(true)
    expect(resView.tabs[0].view).toBe(true)
    expect(resView.tabs[0].rev).toBe(13)
  })
})

describe('F18 未保存查询草稿关闭保护', () => {
  it('未保存的新建查询输入非空 SQL 后必须标记为脏，避免关闭标签无确认丢失草稿', () => {
    expect(isQueryTabDirty({ kind: 'query', sql: '', initialSql: '' })).toBe(false)
    expect(isQueryTabDirty({ kind: 'query', sql: '   \n  ', initialSql: '' })).toBe(false)
    expect(isQueryTabDirty({ kind: 'query', sql: 'SELECT * FROM orders;', initialSql: '' })).toBe(true)
    expect(isQueryTabUnsavedDraft({ kind: 'query', sql: 'SELECT * FROM orders;', initialSql: '' })).toBe(true)
  })

  it('带预设模板的查询未修改时不误报脏，修改后标记为脏', () => {
    const preset = 'SELECT * FROM users LIMIT 100;\n'
    expect(isQueryTabDirty({ kind: 'query', sql: preset, initialSql: preset })).toBe(false)
    expect(isQueryTabDirty({ kind: 'query', sql: preset + 'WHERE id = 1;', initialSql: preset })).toBe(true)
  })

  it('从 localStorage 恢复的未保存非空草稿（无 initialSql）关闭时受保护，已保存查询仅在改动后为脏', () => {
    expect(isQueryTabDirty({ kind: 'query', sql: 'SELECT 1;' })).toBe(true)
    expect(isQueryTabDirty({ kind: 'query', saved: '日报', savedSql: 'SELECT 1;', sql: 'SELECT 1;' })).toBe(false)
    expect(isQueryTabDirty({ kind: 'query', saved: '日报', savedSql: 'SELECT 1;', sql: 'SELECT 2;' })).toBe(true)
  })
})

describe('B214 & R56: migrateDbTabKey 迁移新建/改名函数与触发器标签键且保持编辑器挂载键稳定', () => {
  it('R56: 带稳定 mountId 的新建/改名标签迁移逻辑 key 并淘汰冲突旧标签时，VNode 挂载键保持不变（不卸载重挂载）', () => {
    let rev = 1
    const oldKey = 'trg:new:abc-1'
    const newKey = 'trg:c1:shop:public:orders:trg_audit'
    const tabs = [
      { key: oldKey, mountId: 'm1', title: '新建触发器 trg_audit', trigger: undefined as { name: string } | undefined },
      { key: newKey, mountId: 'm2', rev: 1, title: '旧 trg_audit', trigger: { name: 'trg_audit' } },
    ]
    const beforeVNodeKey = dbTabVNodeKey(tabs[0])
    const loaded = new Set<string>([oldKey, newKey])
    const res = migrateDbTabKey(tabs, oldKey, loaded, {
      oldKey,
      newKey,
      patch: (t) => ({ ...t, title: 'trg_audit', trigger: { name: 'trg_audit' } }),
      nextRev: () => ++rev,
    })
    expect(res.changed).toBe(true)
    expect(res.migrated).toBe(true)
    expect(res.evictedKeys).toEqual([newKey])
    expect(res.tabs).toHaveLength(1)
    expect(res.tabs[0]).toMatchObject({ key: newKey, mountId: 'm1', title: 'trg_audit' })
    // R56: VNode 挂载键与迁移前完全一致，rev 未递增
    expect(dbTabVNodeKey(res.tabs[0])).toBe(beforeVNodeKey)
    expect(rev).toBe(1)
    expect(res.active).toBe(newKey)
    expect(loaded.has(newKey)).toBe(true)
    expect(loaded.has(oldKey)).toBe(false)
  })

  it('无 mountId 的旧对象在淘汰同名冲突标签时仍递增 rev 防 VNode key 撞车', () => {
    let rev = 1
    const oldKey = 'trg:new:abc-1'
    const newKey = 'trg:c1:shop:public:orders:trg_audit'
    const tabs = [
      { key: oldKey, title: '新建触发器 trg_audit', trigger: undefined as { name: string } | undefined },
      { key: newKey, rev: 1, title: '旧 trg_audit', trigger: { name: 'trg_audit' } },
    ]
    const loaded = new Set<string>([oldKey, newKey])
    const res = migrateDbTabKey(tabs, oldKey, loaded, {
      oldKey,
      newKey,
      patch: (t) => ({ ...t, title: 'trg_audit', trigger: { name: 'trg_audit' } }),
      nextRev: () => ++rev,
    })
    expect(res.tabs[0]).toMatchObject({ key: newKey, rev: 2, title: 'trg_audit' })
    expect(dbTabVNodeKey(res.tabs[0])).toBe(`${newKey}#2`)
  })

  it('规范键未变化时原地 patch 而不重挂载', () => {
    let rev = 5
    const key = 'rt:c1:shop:public:calc:function:16401'
    const loaded = new Set<string>([key])
    const res = migrateDbTabKey<{ key: string; mountId?: string; rev?: number; title: string }>([{ key, mountId: 'm9', title: 'calc' }], key, loaded, {
      oldKey: key,
      newKey: key,
      patch: (t) => ({ ...t, title: 'calc' }),
      nextRev: () => ++rev,
    })
    expect(res.migrated).toBe(false)
    expect(rev).toBe(5)
    expect(dbTabVNodeKey(res.tabs[0])).toBe('m9')
  })
})

describe('B217: reconcileSavedConnTabs 引擎/目标地址变更后关闭或重置标签页', () => {
  const baseConn = { id: 'c1', kind: 'mysql', host: '10.0.0.1', port: 3306, database: 'app', via: null as { config: string; target: string } | null }
  const otherConn = { id: 'c2', kind: 'postgres', host: '10.0.0.9', port: 5432, database: 'pg', via: null }

  it('引擎变更时关闭该连接的全部标签页，不影响其他连接', () => {
    let rev = 0
    const loaded = new Set(['t:c1:app::users', 'q:1', 't:c2:pg::items'])
    const tabs = [
      { key: 't:c1:app::users', kind: 'table', conn: baseConn },
      { key: 'q:1', kind: 'query', conn: baseConn },
      { key: 't:c2:pg::items', kind: 'table', conn: otherConn },
    ]
    const saved = { ...baseConn, kind: 'redis', port: 6379 }
    const res = reconcileSavedConnTabs(tabs, 't:c1:app::users', loaded, saved, () => ++rev)
    expect(res.closedKeys).toEqual(['t:c1:app::users', 'q:1'])
    expect(res.tabs.map((t) => t.key)).toEqual(['t:c2:pg::items'])
    expect(res.active).toBe('t:c2:pg::items')
    expect(loaded.has('t:c1:app::users')).toBe(false)
  })

  it('目标地址或隧道变更时重置非查询标签（递增 rev），保留查询标签草稿', () => {
    let rev = 10
    const loaded = new Set(['objects', 't:c1:app::users', 'q:1'])
    const tabs: Array<{ key: string; rev?: number; kind: string; conn: typeof baseConn }> = [
      { key: 'objects', kind: 'objects', conn: baseConn },
      { key: 't:c1:app::users', kind: 'table', conn: baseConn },
      { key: 'q:1', kind: 'query', conn: baseConn },
    ]
    const saved = { ...baseConn, host: '10.0.0.2' }
    expect(connEndpointSignature(baseConn)).not.toBe(connEndpointSignature(saved))
    const res = reconcileSavedConnTabs(tabs, 't:c1:app::users', loaded, saved, () => ++rev)
    expect(res.closedKeys).toEqual([])
    expect(res.resetKeys).toEqual(['objects', 't:c1:app::users'])
    expect(res.tabs.find((t) => t.key === 'objects')?.rev).toBe(11)
    expect(res.tabs.find((t) => t.key === 't:c1:app::users')?.rev).toBe(12)
    expect(res.tabs.find((t) => t.key === 'q:1')?.rev).toBeUndefined()
    expect(res.tabs.find((t) => t.key === 'q:1')?.conn.host).toBe('10.0.0.2')
  })

  it('仅修改名称等非端点属性时原地更新，不重挂载也不关闭', () => {
    let rev = 0
    const tabs = [{ key: 't:c1:app::users', kind: 'table', conn: baseConn }]
    const saved = { ...baseConn }
    const res = reconcileSavedConnTabs(tabs, 't:c1:app::users', new Set(['t:c1:app::users']), saved, () => ++rev)
    expect(res.closedKeys).toEqual([])
    expect(res.resetKeys).toEqual([])
    expect(rev).toBe(0)
  })
})

describe('B209: objItemMatchesWhat 跨分类对象校验', () => {
  it('阻止旧表对象在函数/触发器/查询/备份视图中误用', () => {
    const tbl = { kind: 'table' as const, t: { name: 'users' } }
    const fn = { kind: 'func' as const, r: { name: 'calc' } }
    const trg = { kind: 'trigger' as const, tr: { name: 't1' } }
    expect(objItemMatchesWhat(tbl, 'all')).toBe(true)
    expect(objItemMatchesWhat(tbl, 'table')).toBe(true)
    expect(objItemMatchesWhat(tbl, 'view')).toBe(false)
    expect(objItemMatchesWhat(tbl, 'func')).toBe(false)
    expect(objItemMatchesWhat(tbl, 'trigger')).toBe(false)
    expect(objItemMatchesWhat(fn, 'func')).toBe(true)
    expect(objItemMatchesWhat(fn, 'trigger')).toBe(false)
    expect(objItemMatchesWhat(trg, 'trigger')).toBe(true)
    expect(objItemMatchesWhat({ kind: 'func' }, 'func')).toBe(false)
  })
})
