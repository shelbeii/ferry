// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, reactive } from 'vue'
import { all, node, renderer, text } from './testRenderer'
import { call, ferry, type FerryResult } from '../../ferry'
import { closeDbConn, exportTo, sqlConfirm, type DbConn } from '../../db'
import { queryHistory } from '../../dbQueryHistory'
import { startTask } from '../../state'
import { pickSaveFile } from '../../platform'
import DbQuery from './DbQuery.vue'

const editor = vi.hoisted(() => ({ run: (_text: string) => {}, sql: 'UPDATE items SET value=1' }))
vi.mock('../../editor/sqlEditor', () => ({
  createSqlEditor: (o: { onRun: (sql: string) => void }) => {
    editor.run = o.onRun
    return { selection: () => '', current: () => editor.sql, focus() {}, setSchema() {}, view: { destroy() {}, state: { doc: editor.sql } } }
  },
}))
vi.mock('../../state', () => ({ secretRequest: { value: null }, trustRequest: { value: null }, startTask: vi.fn() }))
vi.mock('../../platform', () => ({ pickSaveFile: vi.fn(), reveal: vi.fn() }))
vi.mock('../../ferry', async (orig) => ({ ...await orig<typeof import('../../ferry')>(), call: vi.fn(), ferry: vi.fn() }))
vi.mock('./DbGrid.vue', () => ({ default: { render: () => null } }))
vi.mock('element-plus', () => ({
  ElMessage: { warning: vi.fn() },
  ElTabs: (p: Record<string, unknown>, { slots }: { slots: { default?: () => unknown } }) => h('el-tabs', p, slots.default?.() as never),
  ElTabPane: (p: Record<string, unknown>, { slots }: { slots: { default?: () => unknown; label?: () => unknown } }) =>
    h('el-tab-pane', p, [slots.label?.(), slots.default?.()] as never),
}))

let unmount: (() => void) | undefined
let serial = 0
function mount() {
  const root = node('root')
  const props = reactive({ conn: { id: 'query' + ++serial, name: '测试库', kind: 'mysql' } as DbConn, db: 'A', sid: 's1', sql: editor.sql })
  const app = renderer.createApp({ render: () => h(DbQuery, { ...props }) })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve component') && !msg.includes('HOVER_DELAY')) throw Error(msg) }
  app.mount(root)
  unmount = () => { app.unmount(); unmount = undefined }
  function find(tag: string, label = '') {
    const target = all(root).find(n => n.tag === tag && text(n).includes(label))
    if (!target) throw Error('找不到 ' + tag + label + ' ' + text(root))
    return target.props
  }
  return {
    props, find, text: () => text(root),
    click: (label: string) => (find('el-button', label).onClick as () => void)(),
    history: queryHistory(props.conn.id),
  }
}
function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>(r => { resolve = r })
  return { promise, resolve }
}
const ok = { ok: true, data: { results: [{ sql: editor.sql, state: 'success', affected: 1, ms: 1 }] } }
let check = vi.fn()
beforeEach(() => {
  vi.stubGlobal('localStorage', { getItem: () => null, removeItem: () => {} })
  vi.stubGlobal('document', { documentElement: { classList: { contains: () => false } } })
  vi.stubGlobal('MutationObserver', class { observe() {} disconnect() {} })
  check = vi.fn().mockResolvedValue({ dangers: [], count: 1 })
  vi.mocked(call).mockImplementation(async ([, sub]) => sub === 'danger' ? check() : { databases: [], tables: [] })
  vi.mocked(ferry).mockReturnValue({ done: Promise.resolve(ok), kill: vi.fn() })
})
afterEach(() => {
  unmount?.()
  sqlConfirm.value = null
  vi.unstubAllGlobals()
  vi.resetAllMocks()
})

describe('查询窗口', () => {
  it('从对象树导出带点号的表时传递模式和未经拆分的原名', async () => {
    vi.mocked(pickSaveFile).mockResolvedValue('copy.sql')
    const conn = { id: 'db1', name: '测试库', kind: 'postgres' } as DbConn
    await exportTo(conn, 'A', { schema: 'public', table: 'public.items' }, 'dump')
    const [, args, , env] = vi.mocked(startTask).mock.calls[0]
    expect(args).toEqual(['db', 'dump', 'db1', 'A'])
    expect(JSON.parse(env!.FERRY_DB_REQ)).toMatchObject({
      schema: 'public', tables: ['public.items'], literalTables: true, data: true,
    })
  })
  it.each(['csv', 'csv-null'] as const)('从表导出 %s 时保留当前筛选和 NULL 选项', async kind => {
    vi.mocked(pickSaveFile).mockResolvedValue('items.csv')
    const conn = { id: 'db1', name: '测试库', kind: 'sqlite' } as DbConn
    await exportTo(conn, 'A', { table: 'items' }, kind, { where: 'id > 1' })
    expect(pickSaveFile).toHaveBeenCalledWith('导出 items', 'items.csv', 'CSV 表格', ['csv'])
    const [, args, , env] = vi.mocked(startTask).mock.calls[0]
    expect(args).toEqual(['db', 'export', 'db1', 'A'])
    expect(JSON.parse(env!.FERRY_DB_REQ)).toMatchObject({
      table: 'items', out: 'items.csv', where: 'id > 1', format: 'csv', nullMarker: kind === 'csv-null',
    })
  })
  it.each(['csv', 'csv-null'])('重新执行查询导出 %s 时保留 CSV 扩展名、session 与 sessionRev', async kind => {
    const page = mount()
    const sql = 'SELECT 1'
    vi.mocked(ferry).mockReturnValue({ kill: vi.fn(), done: Promise.resolve({ ok: true, data: { results: [
      { sql, state: 'success', canExport: true, sessionRev: 7, columns: [{}], rows: [[1]], ms: 1 },
    ] } }) })
    vi.mocked(pickSaveFile).mockResolvedValue('example.csv')
    editor.run(sql)
    await vi.waitFor(() => expect(page.text()).toContain('导出全部'))
    const exportResult = page.find('el-dropdown', '导出全部').onCommand as (f: string) => Promise<void>
    await exportResult(kind)
    expect(pickSaveFile).toHaveBeenCalledWith('导出查询结果', '查询结果.csv', 'CSV 表格', ['csv'])
    const env = vi.mocked(startTask).mock.calls[0][3]!
    expect(JSON.parse(env.FERRY_DB_REQ)).toMatchObject({ sql, session: 's1', sessionRev: 7, format: 'csv', nullMarker: kind === 'csv-null' })
  })
  it('预检期间双击、全部执行和快捷键连按只提交一次，使用初始目标和 SQL', async () => {
    const pending = deferred<unknown>()
    check.mockReturnValue(pending.promise)
    const page = mount()
    page.click('执行当前句')
    page.click('执行当前句')
    page.click('全部执行')
    editor.run('DELETE FROM items')
    await nextTick()
    expect(page.find('el-select').disabled).toBe(true)
    expect(check).toHaveBeenCalledTimes(1)
    pending.resolve({ dangers: [], count: 1 })
    await vi.waitFor(() => expect(page.history.entries).toHaveLength(1))
    expect(ferry).toHaveBeenCalledTimes(1)
    const [args, , env] = vi.mocked(ferry).mock.calls[0]
    expect(args).toEqual(['db', 'query', page.props.conn.id, 'A'])
    expect(JSON.parse(env!.FERRY_DB_REQ)).toMatchObject({ sql: editor.sql, session: 's1', stop: true, continueOnError: false })
  })

  it.each(['切库', '停止', '关闭窗口', '换会话', '断开连接'])('%s 后过期的预检不得提交', async action => {
    const pending = deferred<unknown>()
    check.mockReturnValue(pending.promise)
    const page = mount()
    editor.run(editor.sql)
    if (action === '切库') page.props.db = 'B'
    if (action === '换会话') page.props.sid = 's2'
    if (action === '关闭窗口') unmount?.()
    if (action === '断开连接') await closeDbConn(page.props.conn.id)
    await nextTick()
    if (action === '停止') page.click('停止')
    pending.resolve({ dangers: [], count: 1 })
    await new Promise(r => setTimeout(r, 0))
    expect(ferry).not.toHaveBeenCalled()
  })

  it('确认框给出库名，切库撤销旧确认，旧同意不能放行', async () => {
    check.mockResolvedValue({ dangers: ['全表更新'], count: 1 })
    const page = mount()
    editor.run(editor.sql)
    await vi.waitFor(() => expect(sqlConfirm.value?.title).toContain('A'))
    const old = sqlConfirm.value!
    page.props.db = 'B'
    await nextTick()
    expect(sqlConfirm.value).toBeNull()
    old.resolve(true)
    await nextTick()
    expect(ferry).not.toHaveBeenCalled()
  })

  it('预检报错后释放锁，取消确认后也能重新提交', async () => {
    check.mockRejectedValueOnce(new Error('预检未完成')).mockResolvedValueOnce({ dangers: ['全表更新'], count: 1 })
    const page = mount()
    editor.run(editor.sql)
    await vi.waitFor(() => expect(page.find('el-alert').title).toBe('预检未完成'))
    expect(page.find('el-select').disabled).toBe(false)
    editor.run(editor.sql)
    await vi.waitFor(() => expect(sqlConfirm.value).not.toBeNull())
    const request = sqlConfirm.value!
    sqlConfirm.value = null
    request.resolve(false)
    await vi.waitFor(() => expect(page.find('el-select').disabled).toBe(false))
    expect(ferry).not.toHaveBeenCalled()
    editor.run(editor.sql)
    await vi.waitFor(() => expect(page.history.entries).toHaveLength(1))
    expect(ferry).toHaveBeenCalledTimes(1)
  })

  it('显式回滚展示事务结果，不为已回滚的返回行提供重放导出', async () => {
    const page = mount()
    vi.mocked(ferry).mockReturnValue({ kill: vi.fn(), done: Promise.resolve({ ok: true, data: { results: [
      { sql: 'BEGIN', state: 'success', transaction: 'rolled_back', ms: 1 },
      { sql: 'SELECT 1', state: 'success', transaction: 'rolled_back', columns: [{}], ms: 1 },
      { sql: 'ROLLBACK', state: 'success', transaction: 'rolled_back', ms: 1 },
    ] } }) })
    editor.run('BEGIN; SELECT 1; ROLLBACK')
    await vi.waitFor(() => expect(page.text()).toContain('已回滚'))
    expect(page.text()).toContain('成功 3，失败 0，跳过 0')
    expect(page.text()).not.toContain('导出全部')
  })

  it('选择遇错继续时再次确认风险，后端失败仍展示逐句结果、禁用重放导出', async () => {
    check.mockResolvedValue({ dangers: [], count: 3 })
    const page = mount()
    const toggle = page.find('el-checkbox')['onUpdate:modelValue'] as (v: boolean) => void
    toggle(true)
    editor.run('SELECT 1; UPDATE items SET value=2; DELETE FROM items')
    await vi.waitFor(() => expect(sqlConfirm.value?.note).toContain('部分改动可能生效'))
    expect(ferry).not.toHaveBeenCalled()
    vi.mocked(ferry).mockReturnValue({ kill: vi.fn(), done: Promise.resolve({ ok: false, error: '批次失败', data: { results: [
      { sql: 'SELECT 1', state: 'success', columns: [{}], canExport: true, ms: 1 },
      { sql: 'UPDATE items SET value=2', state: 'failed', error: '冲突', ms: 2 },
      { sql: 'DELETE FROM items', state: 'skipped', ms: 0 },
    ] } }) })
    sqlConfirm.value!.resolve(true)
    await vi.waitFor(() => expect(page.text()).toContain('成功 1，失败 1，跳过 1'))
    expect(page.text()).toContain('已跳过，未执行')
    expect(page.text()).not.toContain('导出全部')
    expect(page.history.entries[0].ok).toBe(false)
    expect(ferry).toHaveBeenCalledTimes(1)
    expect(JSON.parse(vi.mocked(ferry).mock.calls[0][2]!.FERRY_DB_REQ)).toMatchObject({ stop: false, continueOnError: true })
  })

  it('旧响应晚于新请求时，不写历史、不提前解锁、不覆盖新结果', async () => {
    const old = deferred<FerryResult<unknown>>()
    const current = deferred<FerryResult<unknown>>()
    const kill = vi.fn()
    vi.mocked(ferry).mockReturnValueOnce({ done: old.promise, kill }).mockReturnValueOnce({ done: current.promise, kill: vi.fn() })
    const page = mount()
    editor.run('SELECT 1')
    await vi.waitFor(() => expect(ferry).toHaveBeenCalledTimes(1))
    page.props.db = 'B'
    await nextTick()
    expect(kill).toHaveBeenCalledTimes(1)
    editor.run(editor.sql)
    await vi.waitFor(() => expect(ferry).toHaveBeenCalledTimes(2))
    old.resolve(ok)
    await new Promise(r => setTimeout(r, 0))
    expect(page.history.entries).toHaveLength(0)
    expect(page.find('el-select').disabled).toBe(true)
    current.resolve(ok)
    await vi.waitFor(() => expect(page.history.entries).toHaveLength(1))
    expect(page.history.entries[0].db).toBe('B')
  })

  it('F08 导出查询结果时透传当前查询标签的 session ID', async () => {
    const page = mount()
    const sql = 'SELECT * FROM items'
    vi.mocked(ferry).mockReturnValue({
      kill: vi.fn(),
      done: Promise.resolve({
        ok: true,
        data: { results: [{ sql, state: 'success', canExport: true, columns: [{ name: 'id' }], rows: [['1']], ms: 1 }] },
      }),
    })
    vi.mocked(pickSaveFile).mockResolvedValue('out.csv')
    editor.run(sql)
    await vi.waitFor(() => expect(page.text()).toContain('导出全部'))
    const exportResult = page.find('el-dropdown', '导出全部').onCommand as (f: string) => Promise<void>
    await exportResult('csv')
    await vi.waitFor(() => expect(startTask).toHaveBeenCalled())
    const [, args, , env] = vi.mocked(startTask).mock.calls[0]
    expect(args).toEqual(['db', 'export', page.props.conn.id, 'A'])
    expect(JSON.parse(env!.FERRY_DB_REQ)).toMatchObject({ sql, session: 's1', format: 'csv', out: 'out.csv' })
  })
})
