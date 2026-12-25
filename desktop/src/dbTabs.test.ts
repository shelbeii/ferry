import { describe, expect, it } from 'vitest'
import { edgeScrollSpeed, isQueryTabDirty, isQueryTabUnsavedDraft, moveTab, renameDbTabs, resolveTabDropIndex, type RenameableDbTab, type TabSpan } from './dbTabs'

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
