// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, reactive } from 'vue'
import { all, node, renderer, text } from './testRenderer'
import { call, ferry, type FerryResult } from '../../ferry'
import { sqlConfirm, type DbConn } from '../../db'
import { ElMessage, ElMessageBox } from 'element-plus'
import DbTableView from './DbTableView.vue'

vi.mock('../../state', () => ({ secretRequest: { value: null }, trustRequest: { value: null }, startTask: vi.fn() }))
vi.mock('../../platform', () => ({ pickSaveFile: vi.fn(), reveal: vi.fn() }))
vi.mock('../../ferry', async (orig) => ({ ...await orig<typeof import('../../ferry')>(), call: vi.fn(), ferry: vi.fn() }))

const gridSpy = vi.hoisted(() => ({
  props: {} as Record<string, unknown>,
  emitSort: null as ((col: string) => void) | null,
  emitEdit: null as ((r: number, c: number, v: string | null) => void) | null,
  emitEditAdded: null as ((r: number, c: number, v: string | null | undefined) => void) | null,
  clearCalls: 0,
  selected: [] as number[],
}))

vi.mock('./DbGrid.vue', () => ({
  default: {
    props: ['columns', 'rows', 'editable', 'readOnlyCols', 'edits', 'deleted', 'added', 'sorts', 'offset'],
    emits: ['sort', 'edit', 'edit-added', 'remove', 'remove-added'],
    setup(props: Record<string, unknown>, { emit, expose }: { emit: (e: string, ...a: unknown[]) => void; expose: (v: unknown) => void }) {
      gridSpy.props = props
      gridSpy.emitSort = (col: string) => emit('sort', col)
      gridSpy.emitEdit = (r: number, c: number, v: string | null) => emit('edit', r, c, v)
      gridSpy.emitEditAdded = (r: number, c: number, v: string | null | undefined) => emit('edit-added', r, c, v)
      expose({ clearSelection: () => { gridSpy.clearCalls++; gridSpy.selected = [] }, selectedRows: () => gridSpy.selected })
      return () => h('db-grid', { editable: props.editable, offset: props.offset })
    },
  },
}))

const filterBarSpy = vi.hoisted(() => ({
  props: {} as Record<string, unknown>,
  emitApply: null as ((f: unknown[], s: unknown[], w: string) => void) | null,
}))

vi.mock('./DbFilterBar.vue', () => ({
  default: {
    props: ['panel', 'columns', 'filters', 'sorts', 'where', 'disabled'],
    emits: ['update:panel', 'apply'],
    setup(props: Record<string, unknown>, { emit, slots }: { emit: (e: string, ...a: unknown[]) => void; slots: { default?: () => unknown } }) {
      filterBarSpy.props = props
      filterBarSpy.emitApply = (f, s, w) => emit('apply', f, s, w)
      return () => h('db-filter-bar', { filters: props.filters, sorts: props.sorts, where: props.where, disabled: props.disabled }, slots.default?.() as never)
    },
  },
}))

vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), warning: vi.fn(), info: vi.fn(), error: vi.fn() },
  ElMessageBox: { confirm: vi.fn().mockResolvedValue('confirm'), alert: vi.fn().mockResolvedValue('ok') },
}))

let unmount: (() => void) | undefined
let seq = 0

function mountTable(connOverrides: Partial<DbConn> = {}) {
  const root = node('root')
  const props = reactive({
    conn: { id: 'tv' + ++seq, name: '测试库', kind: 'mysql', ...connOverrides } as DbConn,
    db: 'app',
    table: 'users',
  })
  const app = renderer.createApp({ render: () => h(DbTableView, { ...props }) })
  app.directive('loading', {})
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve component') && !msg.includes('HOVER_DELAY')) throw Error(msg)
  }
  app.mount(root)
  unmount = () => { app.unmount(); unmount = undefined }
  function findButton(label: string) {
    const target = all(root).find((n) => n.tag === 'el-button' && text(n).includes(label))
    if (!target) throw Error('找不到按钮 ' + label + ' in ' + text(root))
    return target.props
  }
  return {
    root,
    props,
    text: () => text(root),
    findButton,
    click: (label: string) => {
      const btn = findButton(label)
      if (!btn.disabled) (btn.onClick as () => void)()
    },
  }
}

const sampleInfo = {
  name: 'users',
  type: 'table',
  key: ['id'],
  engine: 'InnoDB',
  columns: [
    { name: 'id', type: 'int', nullable: false, default: null },
    { name: 'name', type: 'varchar(64)', nullable: false, default: null },
  ],
  indexes: [],
  foreign: [],
  primaryKey: ['id'],
  ddl: 'CREATE TABLE users (id int primary key, name varchar(64))',
}

const sampleRows = {
  columns: [{ name: 'id', type: 'int' }, { name: 'name', type: 'varchar' }],
  rows: [['1', 'alice'], ['2', 'bob']],
  more: true,
  ms: 3,
  sql: 'SELECT * FROM users',
}

function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: unknown) => void
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

// 与 DbSqlConfirm 一样，先释放弹窗再完成请求，允许后续保存。
function acceptSQL() {
  const req = sqlConfirm.value!
  sqlConfirm.value = null
  req.resolve(true)
}

beforeEach(() => {
  gridSpy.props = {}
  gridSpy.selected = []
})

afterEach(() => {
  unmount?.()
  sqlConfirm.value = null
  vi.resetAllMocks()
})

describe('DbTableView 交互一致性（F15 / F16 / F17 / F07）', () => {
  it('F15 + F07: apply 成功但刷新 rows 失败时立即清空本地改动，不重复提交，且非事务引擎显示准确提示', async () => {
    let rowsAttempt = 0
    vi.mocked(ferry).mockImplementation((args) => {
      if (args[1] === 'table') return { done: Promise.resolve({ ok: true, data: sampleInfo }), kill: vi.fn() }
      if (args[1] === 'rows') {
        rowsAttempt++
        if (rowsAttempt === 1) return { done: Promise.resolve({ ok: true, data: sampleRows }), kill: vi.fn() }
        return { done: Promise.resolve({ ok: false, error: 'network timeout during refresh' }), kill: vi.fn() }
      }
      return { done: Promise.resolve({ ok: true, data: {} }), kill: vi.fn() }
    })
    let applyExecCount = 0
    vi.mocked(call).mockImplementation(async (args, env) => {
      if (args[1] === 'apply') {
        const req = JSON.parse(env!.FERRY_DB_REQ)
        if (req.preview) return { sql: ['INSERT INTO users VALUES (3, "c")'], transactional: false, engine: 'MyISAM' } as never
        applyExecCount++
        return { affected: 1, ms: 2 } as never
      }
      return {} as never
    })

    const page = mountTable()
    await vi.waitFor(() => expect(page.text()).toContain('加一行'))

    page.click('加一行')
    await nextTick()
    expect(page.text()).toContain('1 处改动没保存')

    page.click('保存')
    await vi.waitFor(() => expect(sqlConfirm.value).not.toBeNull())
    // F07: MyISAM 非事务表确认框不得谎称「全部撤销」
    expect(sqlConfirm.value!.note).toContain('MyISAM')
    expect(sqlConfirm.value!.note).toContain('不支持事务回滚')
    acceptSQL()

    await vi.waitFor(() => expect(ElMessage.warning).toHaveBeenCalledWith(expect.stringContaining('改动已保存，但刷新数据失败')))
    expect(applyExecCount).toBe(1)
    // F15: 改动已被清空，进入陈旧态锁定编辑并显示内联「重试读取」，保存按钮禁用，不会重复 INSERT
    expect(page.text()).not.toContain('处改动没保存')
    expect(page.findButton('保存').disabled).toBe(true)
    expect(gridSpy.props.editable).toBe(false)
    expect(page.text()).toContain('重试读取')
    expect(ElMessageBox.alert).not.toHaveBeenCalled()
    // 点击刷新不会触发放弃改动确认框
    page.click('刷新')
    await nextTick()
    expect(ElMessageBox.confirm).not.toHaveBeenCalled()
  })

  it('MyISAM 旧版没有返回执行位置时保留人工核对记录，避免重新提交', async () => {
    let rowsAttempt = 0
    vi.mocked(ferry).mockImplementation((args) => {
      if (args[1] === 'table') return { done: Promise.resolve({ ok: true, data: sampleInfo }), kill: vi.fn() }
      if (args[1] === 'rows') {
        rowsAttempt++
        return { done: Promise.resolve({ ok: true, data: sampleRows }), kill: vi.fn() }
      }
      return { done: Promise.resolve({ ok: true, data: {} }), kill: vi.fn() }
    })
    vi.mocked(call).mockImplementation(async (args, env) => {
      if (args[1] === 'apply') {
        const req = JSON.parse(env!.FERRY_DB_REQ)
        if (req.preview) return { sql: ['INSERT 1', 'INSERT 2'], transactional: false, engine: 'MyISAM' } as never
        throw new Error('第 2 条没执行成功（MyISAM 引擎不支持事务回滚，前 1 条改动可能已生效）')
      }
      return {} as never
    })

    const page = mountTable()
    await vi.waitFor(() => expect(page.text()).toContain('加一行'))

    page.click('加一行')
    await nextTick()
    expect(page.text()).toContain('1 处改动没保存')

    page.click('保存')
    await vi.waitFor(() => expect(sqlConfirm.value).not.toBeNull())
    acceptSQL()

    await vi.waitFor(() => expect(ElMessageBox.alert).toHaveBeenCalledWith(expect.stringContaining('MyISAM'), '保存失败', { type: 'error' }))
    await vi.waitFor(() => expect(rowsAttempt).toBe(2))
    expect(page.text()).not.toContain('处改动没保存')
    expect(page.text()).toContain('1 条改动需要人工核对')
  })

  it('普通刷新期间新增、删除和编辑均被锁住，连旧网格的延迟事件也不会进入草稿', async () => {
    const reply = deferred<FerryResult<unknown>>()
    let reads = 0
    vi.mocked(ferry).mockImplementation(args => {
      if (args[1] === 'table') return { done: Promise.resolve({ ok: true, data: sampleInfo }), kill: vi.fn() }
      return { done: ++reads === 1 ? Promise.resolve({ ok: true, data: sampleRows }) : reply.promise, kill: vi.fn() }
    })
    const page = mountTable()
    await vi.waitFor(() => expect(gridSpy.props.editable).toBe(true))
    page.click('刷新')
    await vi.waitFor(() => expect(reads).toBe(2))
    expect(page.findButton('加一行').disabled).toBe(true)
    expect(page.findButton('删除选中行').disabled).toBe(true)
    expect(gridSpy.props.editable).toBe(false)
    gridSpy.emitEdit!(0, 1, 'late')
    await nextTick()
    expect(gridSpy.props.edits).toEqual({})
    reply.resolve({ ok: true, data: sampleRows })
    await vi.waitFor(() => expect(gridSpy.props.editable).toBe(true))
  })

  it.each([0, 1])('MyISAM 已执行 %i 条，按主键保留尚未生效的草稿且不重发成功语句', async completed => {
    let reads = 0
    vi.mocked(ferry).mockImplementation(args => {
      const data = args[1] === 'table' ? sampleInfo : ++reads === 1 ? sampleRows : { ...sampleRows, rows: [...sampleRows.rows].reverse() }
      return { done: Promise.resolve({ ok: true, data }), kill: vi.fn() }
    })
    const sent: unknown[][] = []
    vi.mocked(call).mockImplementation(async (_args, env) => {
      const req = JSON.parse(env!.FERRY_DB_REQ)
      if (req.preview) return { sql: ['UPDATE', 'UPDATE'], transactional: false, engine: 'MyISAM' } as never
      sent.push(req.changes)
      throw Object.assign(new Error('duplicate'), { detail: { kind: 'non-transactional-apply', completed, outcome: 'not-applied' } })
    })
    const page = mountTable()
    await vi.waitFor(() => expect(gridSpy.props.editable).toBe(true))
    gridSpy.emitEdit!(0, 1, 'first')
    gridSpy.emitEdit!(1, 1, 'draft')
    await nextTick()
    page.click('保存')
    await vi.waitFor(() => expect(sqlConfirm.value).not.toBeNull())
    acceptSQL()
    await vi.waitFor(() => expect(ElMessageBox.alert).toHaveBeenCalled())
    await vi.waitFor(() => expect(gridSpy.props.editable).toBe(true))
    expect(reads).toBe(1 + completed)
    expect(gridSpy.props.edits).toEqual(completed ? { 0: { 1: 'draft' } } : { 0: { 1: 'first' }, 1: { 1: 'draft' } })
    expect(sent).toHaveLength(1)
    if (completed) {
      page.click('保存')
      await vi.waitFor(() => expect(sqlConfirm.value).not.toBeNull())
      acceptSQL()
      await vi.waitFor(() => expect(sent).toHaveLength(2))
      expect(sent[1]).toEqual([{ op: 'update', key: { id: '2' }, values: { name: 'draft' } }])
    }
  })

  it('非事务写入断线后，未知行仅供核对，后续未执行行仍可编辑', async () => {
    vi.mocked(ferry).mockImplementation(args => ({
      done: Promise.resolve({ ok: true, data: args[1] === 'table' ? sampleInfo : sampleRows }), kill: vi.fn(),
    }))
    vi.mocked(call).mockImplementation(async (_args, env) => {
      if (JSON.parse(env!.FERRY_DB_REQ).preview) return { sql: ['update', 'update'], transactional: false, engine: 'MyISAM' } as never
      throw Object.assign(new Error('connection lost'), { detail: { kind: 'non-transactional-apply', completed: 0, outcome: 'unknown' } })
    })
    const page = mountTable()
    await vi.waitFor(() => expect(gridSpy.props.editable).toBe(true))
    gridSpy.emitEdit!(0, 1, 'unknown')
    gridSpy.emitEdit!(1, 1, 'untouched')
    await nextTick()
    page.click('保存')
    await vi.waitFor(() => expect(sqlConfirm.value).not.toBeNull())
    acceptSQL()
    await vi.waitFor(() => expect(page.text()).toContain('1 条改动需要人工核对'))
    expect(page.text()).toContain('unknown')
    expect(gridSpy.props.edits).toEqual({ 1: { 1: 'untouched' } })
  })

  it('F17 Happy Path: 筛选、排序、翻页与改每页行数成功后必须把新条件真正发往后端并提交界面状态', async () => {
    const sentReqs: Record<string, unknown>[] = []
    vi.mocked(ferry).mockImplementation((args, _onLine, env) => {
      if (args[1] === 'table') return { done: Promise.resolve({ ok: true, data: sampleInfo }), kill: vi.fn() }
      if (args[1] === 'rows') {
        sentReqs.push(JSON.parse(env!.FERRY_DB_REQ))
        return { done: Promise.resolve({ ok: true, data: sampleRows }), kill: vi.fn() }
      }
      return { done: Promise.resolve({ ok: true, data: {} }), kill: vi.fn() }
    })

    const page = mountTable()
    await vi.waitFor(() => expect(page.text()).toContain('第 1–2 行'))
    expect(sentReqs).toHaveLength(1)

    // 1. 排序
    gridSpy.emitSort!('name')
    await vi.waitFor(() => expect(sentReqs).toHaveLength(2))
    expect(sentReqs[1].sorts).toEqual([{ col: 'name', desc: false }])
    expect(gridSpy.props.sorts).toEqual([{ col: 'name', desc: false }])

    // 2. 筛选
    filterBarSpy.emitApply!([{ col: 'name', op: '=', value: 'alice' }], [{ col: 'name', desc: false }], '')
    await vi.waitFor(() => expect(sentReqs).toHaveLength(3))
    expect(sentReqs[2].filters).toEqual([{ col: 'name', op: '=', value: 'alice' }])
    expect(filterBarSpy.props.filters).toEqual([{ col: 'name', op: '=', value: 'alice' }])

    // 3. 翻到下一页
    const nextBtn = all(page.root).filter((n) => n.tag === 'el-button' && !text(n).trim())[1]
    ;(nextBtn.props.onClick as () => void)()
    await vi.waitFor(() => expect(sentReqs).toHaveLength(4))
    expect(sentReqs[3].offset).toBe(200)
    expect(gridSpy.props.offset).toBe(200)
    expect(page.text()).toContain('第 201–202 行')

    // 4. 修改每页行数（重置 offset 为 0）
    const psize = all(page.root).find((n) => n.tag === 'el-select')!
    ;(psize.props['onUpdate:modelValue'] as (v: number) => void)(500)
    await vi.waitFor(() => expect(sentReqs).toHaveLength(5))
    expect(sentReqs[4].limit).toBe(500)
    expect(sentReqs[4].offset).toBe(0)
    expect(gridSpy.props.offset).toBe(0)
  })

  it('F16: 保存提交期间锁定网格编辑与操作按钮，禁止写入新改动', async () => {
    vi.mocked(ferry).mockImplementation((args) => {
      if (args[1] === 'table') return { done: Promise.resolve({ ok: true, data: sampleInfo }), kill: vi.fn() }
      return { done: Promise.resolve({ ok: true, data: sampleRows }), kill: vi.fn() }
    })
    const applyHold = deferred<{ affected: number; ms: number }>()
    vi.mocked(call).mockImplementation(async (args, env) => {
      if (args[1] === 'apply') {
        const req = JSON.parse(env!.FERRY_DB_REQ)
        if (req.preview) return { sql: ['UPDATE users SET name="A" WHERE id=1'], transactional: true } as never
        return applyHold.promise as never
      }
      return {} as never
    })

    const page = mountTable()
    await vi.waitFor(() => expect(gridSpy.props.editable).toBe(true))

    gridSpy.emitEdit!(0, 1, 'alice2')
    await nextTick()
    expect(page.text()).toContain('1 处改动没保存')

    page.click('保存')
    await vi.waitFor(() => expect(sqlConfirm.value).not.toBeNull())
    // 预览/确认阶段即进入 saving 锁定态
    expect(gridSpy.props.editable).toBe(false)
    expect(page.findButton('加一行').disabled).toBe(true)
    expect(page.findButton('撤销改动').disabled).toBe(true)

    acceptSQL()
    await nextTick()
    // apply 在途期间尝试编辑或加行应全部被拦截
    gridSpy.emitEdit!(1, 1, 'sneaky-edit')
    page.click('加一行')
    await nextTick()
    expect(page.text()).toContain('1 处改动没保存')

    applyHold.resolve({ affected: 1, ms: 5 })
    await vi.waitFor(() => expect(gridSpy.props.editable).toBe(true))
  })

  it('F17: 翻页或排序请求失败时，不提前篡改 offset 与 sorts，旧数据与界面状态保持一致', async () => {
    let rowsAttempt = 0
    vi.mocked(ferry).mockImplementation((args) => {
      if (args[1] === 'table') return { done: Promise.resolve({ ok: true, data: sampleInfo }), kill: vi.fn() }
      rowsAttempt++
      if (rowsAttempt === 1) return { done: Promise.resolve({ ok: true, data: sampleRows }), kill: vi.fn() }
      return { done: Promise.resolve({ ok: false, error: 'query failed' }) as Promise<FerryResult<unknown>>, kill: vi.fn() }
    })

    const page = mountTable()
    await vi.waitFor(() => expect(page.text()).toContain('第 1–2 行'))
    expect(gridSpy.props.offset).toBe(0)
    expect(gridSpy.props.sorts).toEqual([])

    // 尝试点击列头排序 -> 后端报错 -> sorts 与 offset 必须保持原状
    gridSpy.emitSort!('name')
    await vi.waitFor(() => expect(rowsAttempt).toBe(2))
    await nextTick()
    expect(gridSpy.props.sorts).toEqual([])
    expect(gridSpy.props.offset).toBe(0)
    expect(page.text()).toContain('第 1–2 行')

    // 尝试翻到下一页 -> 后端报错 -> offset 必须仍为 0
    const nextBtn = all(page.root).filter((n) => n.tag === 'el-button' && !text(n).trim())[1]
    ;(nextBtn.props.onClick as () => void)()
    await vi.waitFor(() => expect(rowsAttempt).toBe(3))
    await nextTick()
    expect(gridSpy.props.offset).toBe(0)
    expect(page.text()).toContain('第 1–2 行')
  })

  it('B222: 撤销改动时清理表格选区，越界 editAdded 事件安全忽略不抛异常', async () => {
    vi.mocked(ferry).mockImplementation((args) => {
      if (args[1] === 'table') return { done: Promise.resolve({ ok: true, data: sampleInfo }), kill: vi.fn() }
      return { done: Promise.resolve({ ok: true, data: sampleRows }), kill: vi.fn() }
    })

    const page = mountTable()
    await vi.waitFor(() => expect(page.text()).toContain('第 1–2 行'))

    page.click('加一行')
    await nextTick()
    expect(page.text()).toContain('1 处改动没保存')

    const beforeClears = gridSpy.clearCalls
    page.click('撤销改动')
    await nextTick()
    expect(gridSpy.clearCalls).toBeGreaterThan(beforeClears)

    // 越界索引（-1 与已删除的 0）均安全忽略不抛 TypeError
    expect(() => gridSpy.emitEditAdded!(0, 0, 'x')).not.toThrow()
    expect(() => gridSpy.emitEditAdded!(-1, 0, 'y')).not.toThrow()
  })
})
