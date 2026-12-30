// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick } from 'vue'
import type { DbConn, DbFilter, DbResult, DbSort } from '../../db'
import DbBrowseTable from './DbBrowseTable.vue'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  dbCall: vi.fn(),
  dbRun: vi.fn(),
  success: vi.fn(),
  error: vi.fn(),
  filterBarProps: {} as Record<string, unknown>,
  emitApply: null as ((f: DbFilter[], s: DbSort[], w: string) => void) | null,
}))

vi.mock('../../db', async (orig) => ({
  ...(await orig<typeof import('../../db')>()),
  dbCall: mock.dbCall,
  dbRun: mock.dbRun,
}))
vi.mock('./DbGrid.vue', () => ({
  default: {
    props: ['columns', 'rows', 'sorts'],
    render: () => h('db-grid'),
  },
}))
vi.mock('./DbFilterBar.vue', () => ({
  default: {
    props: ['panel', 'columns', 'filters', 'sorts', 'where', 'disabled'],
    emits: ['update:panel', 'apply'],
    setup(props: Record<string, unknown>, { emit }: { emit: (e: string, ...a: unknown[]) => void }) {
      mock.filterBarProps = props
      mock.emitApply = (f, s, w) => emit('apply', f, s, w)
      return () => h('db-filter-bar', { disabled: props.disabled })
    },
  },
}))
vi.mock('element-plus', () => ({
  ElMessage: { success: mock.success, error: mock.error },
}))

function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

const flush = async () => {
  await Promise.resolve()
  await nextTick()
  await new Promise((r) => setTimeout(r, 0))
  await nextTick()
}

let unmount: (() => void) | undefined
afterEach(() => {
  unmount?.()
  unmount = undefined
  vi.clearAllMocks()
})

function mountBrowse(conn: DbConn) {
  const root = node('root')
  const app = renderer.createApp({
    render: () => h(DbBrowseTable, { conn, db: 'app', table: 'orders' }),
  })
  app.directive('loading', {})
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve component')) throw Error(msg)
  }
  app.mount(root)
  unmount = () => app.unmount()
  const btn = (label: string) => all(root).find((n) => n.tag === 'el-button' && text(n).includes(label))!
  return { root, btn }
}

describe('B221: DbBrowseTable 筛选/翻页取消在途 countRows 与忙态禁用及远端 SQLite 刷新', () => {
  it('人大金仓在途 countRows 在切换筛选时立即取消，旧全表行数绝不覆盖新筛选结果', async () => {
    const kbConn: DbConn = { id: 'kb1', name: 'Kingbase', kind: 'kingbase', host: '127.0.0.1', port: 54321, user: 'system' }
    const countDef = deferred<{ count: number }>()
    const countCancel = vi.fn()
    const filteredRowsDef = deferred<DbResult>()

    let rowsCall = 0
    mock.dbRun.mockImplementation((_conn, sub: string) => {
      if (sub === 'rows') {
        rowsCall++
        if (rowsCall === 1) {
          return {
            done: Promise.resolve<DbResult>({ columns: [{ name: 'id', type: 'int' }], rows: [['1'], ['2']], more: true, ms: 2, sql: 'SELECT * FROM orders' }),
            cancel: vi.fn(),
          }
        }
        return { done: filteredRowsDef.promise, cancel: vi.fn() }
      }
      if (sub === 'count') {
        return { done: countDef.promise, cancel: countCancel }
      }
      return { done: Promise.resolve({}), cancel: vi.fn() }
    })

    const view = mountBrowse(kbConn)
    await flush()

    // 发起统计总行数（仍在途）
    ;(view.btn('统计总行数').props.onClick as () => void)()
    await nextTick()

    // 应用新筛选条件：应立即取消旧 countRows，且加载期间 DbFilterBar 处于 disabled=true
    mock.emitApply!([{ col: 'id', op: '=', value: '1' }], [], '')
    await nextTick()
    expect(countCancel).toHaveBeenCalledOnce()
    expect(all(view.root).find((n) => n.tag === 'db-filter-bar')!.props.disabled).toBe(true)

    // 筛选结果先到达，随后旧全表 countRows 迟到返回 999999 -> 必须被忽略
    filteredRowsDef.resolve({ columns: [{ name: 'id', type: 'int' }], rows: [['1']], more: false, ms: 2, sql: 'SELECT * FROM orders WHERE id = 1' })
    await flush()
    countDef.resolve({ count: 999999 })
    await flush()

    expect(text(view.root)).not.toContain('999,999')
    expect(all(view.root).find((n) => n.tag === 'db-filter-bar')!.props.disabled).toBe(false)
  })

  it('远程 SQLite 忙态下禁用「刷新远端快照」按钮，且刷新快照会先取消在途旧查询并可靠重载新数据', async () => {
    const sqliteConn: DbConn = {
      id: 'sq1',
      name: 'Remote SQLite',
      kind: 'sqlite',
      host: '',
      port: 0,
      user: '',
      file: '/opt/app.db',
      via: { config: 'D:/p/ferry.yaml', target: 'prod' },
    }
    const firstRows = deferred<DbResult>()
    const firstCancel = vi.fn()
    const freshRows: DbResult = { columns: [{ name: 'id', type: 'int' }], rows: [['42']], more: false, ms: 1, sql: 'SELECT * FROM orders' }

    let rowsCalls = 0
    mock.dbRun.mockImplementation((_conn, sub: string) => {
      if (sub === 'rows') {
        rowsCalls++
        if (rowsCalls === 1) return { done: firstRows.promise, cancel: firstCancel }
        return { done: Promise.resolve(freshRows), cancel: vi.fn() }
      }
      return { done: Promise.resolve({}), cancel: vi.fn() }
    })
    mock.dbCall.mockResolvedValueOnce({})

    const view = mountBrowse(sqliteConn)
    await nextTick()

    // 初始加载在途期间，刷新远端快照按钮被禁用
    const snapBtn = view.btn('刷新远端快照')
    expect(snapBtn.props.disabled).toBe(true)

    // 即使在途期间触发 refreshRemoteSnapshot，也会在拉取快照后先 stopLoad 再加载新快照数据
    await (snapBtn.props.onClick as () => Promise<void>)()
    await flush()
    expect(firstCancel).toHaveBeenCalledOnce()
    expect(rowsCalls).toBe(2)
    expect(mock.success).toHaveBeenCalledWith('已从服务器拉取最新 SQLite 快照')
    expect(text(view.root)).toContain('1 行')
  })
})
