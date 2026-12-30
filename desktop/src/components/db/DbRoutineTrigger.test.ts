// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, ref } from 'vue'
import type { DbConn, DbRoutine, DbTrigger } from '../../db'
import { dbTabVNodeKey, migrateDbTabKey } from '../../dbTabs'
import DbRoutineEditor from './DbRoutine.vue'
import DbTriggerEditor from './DbTrigger.vue'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  change: (_sql: string) => {},
  createCount: 0,
  destroyCount: 0,
  setDoc: vi.fn(),
  dbCall: vi.fn(),
  confirmSql: vi.fn(),
  alert: vi.fn(),
  success: vi.fn(),
}))

vi.mock('../../editor/sqlEditor', () => ({
  createSqlEditor: (opts: { doc?: string; onChange: (sql: string) => void }) => {
    mock.createCount++
    mock.change = opts.onChange
    return {
      focus: vi.fn(),
      setDoc: mock.setDoc,
      view: {
        destroy: vi.fn(() => {
          mock.destroyCount++
        }),
      },
    }
  },
}))
vi.mock('../../db', async (orig) => ({
  ...(await orig<typeof import('../../db')>()),
  dbCall: mock.dbCall,
  confirmSql: mock.confirmSql,
}))
vi.mock('element-plus', () => ({
  ElMessage: { success: mock.success },
  ElMessageBox: { alert: mock.alert, confirm: vi.fn().mockResolvedValue('confirm') },
}))

const flush = async () => {
  await Promise.resolve()
  await nextTick()
  await new Promise((r) => setTimeout(r, 0))
  await nextTick()
}

let unmount: (() => void) | undefined
beforeEach(() => {
  mock.createCount = 0
  mock.destroyCount = 0
  vi.stubGlobal('document', { documentElement: { classList: { contains: () => false } } })
  vi.stubGlobal('MutationObserver', class { observe() {} disconnect() {} })
  mock.confirmSql.mockResolvedValue(true)
  mock.alert.mockResolvedValue('ok')
})
afterEach(() => {
  unmount?.()
  unmount = undefined
  vi.clearAllMocks()
  vi.unstubAllGlobals()
})

const pgConn: DbConn = { id: 'pg', name: 'PG', kind: 'postgres', host: '127.0.0.1', port: 5432, user: 'postgres' }

describe('B213 & B215: DbRoutine & DbTrigger 重载保持与 PG 标识符折叠', () => {
  it('B213: 保存 PostgreSQL 较早重载 calc(integer) 时保持 oid=16401，不被更大 oid=16402 覆盖编辑器', async () => {
    const intFn: DbRoutine = { schema: 'public', name: 'calc', type: 'function', args: 'integer', oid: 16401 }
    const textFn: DbRoutine = { schema: 'public', name: 'calc', type: 'function', args: 'text', oid: 16402 }
    const savedEvents: (DbRoutine | null)[] = []

    mock.dbCall.mockImplementation(async (_conn, sub: string, _db: string, req: { routine?: DbRoutine }) => {
      if (sub === 'routine') {
        return {
          sql:
            req.routine?.oid === 16401
              ? 'CREATE OR REPLACE FUNCTION public.calc(x integer) RETURNS integer AS $$ SELECT x + 2 $$ LANGUAGE sql'
              : 'CREATE OR REPLACE FUNCTION public.calc(x text) RETURNS text AS $$ SELECT x $$ LANGUAGE sql',
        }
      }
      if (sub === 'routines') return { routines: [intFn, textFn] }
      if (sub === 'routine-save') return {}
      return {}
    })

    const root = node('root')
    const app = renderer.createApp({
      render: () =>
        h(DbRoutineEditor, {
          conn: pgConn,
          db: 'app',
          routine: intFn,
          onSaved: (r: DbRoutine | null) => savedEvents.push(r),
        }),
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve component')) throw Error(msg)
    }
    app.mount(root)
    unmount = () => app.unmount()
    await flush()

    mock.setDoc.mockClear()
    const edited = '-- CREATE FUNCTION fake()\nCREATE OR REPLACE FUNCTION public.Calc(x integer) RETURNS integer AS $$ SELECT x + 2 $$ LANGUAGE sql'
    mock.change(edited)
    await nextTick()

    const saveBtn = all(root).find((n) => n.tag === 'el-button' && text(n) === '保存')!
    await (saveBtn.props.onClick as () => Promise<void>)()
    await flush()

    expect(savedEvents).toHaveLength(1)
    expect(savedEvents[0]?.oid).toBe(16401)
    expect(savedEvents[0]?.args).toBe('integer')
    // 重新加载的是 oid=16401 的源码，绝不是 oid=16402
    expect(mock.setDoc).toHaveBeenCalledWith(expect.stringContaining('x integer'))
    expect(mock.setDoc).not.toHaveBeenCalledWith(expect.stringContaining('x text'))
  })

  it('B215: PostgreSQL 触发器使用未加引号的大写触发器名与表名重命名保存后，按小写折叠查询并加载成功', async () => {
    const oldTrg: DbTrigger = { schema: 'public', table: 'orders', name: 'trg_a', timing: 'BEFORE', event: 'INSERT', enabled: true }
    const newTrg: DbTrigger = { schema: 'public', table: 'orders', name: 'trg_b', timing: 'BEFORE', event: 'INSERT', enabled: true }
    const savedEvents: (DbTrigger | null)[] = []
    const triggerQueries: Record<string, unknown>[] = []

    mock.dbCall.mockImplementation(async (_conn, sub: string, _db: string, req: Record<string, unknown>) => {
      if (sub === 'trigger') {
        const ref = req.trigger as { name: string }
        if (ref.name === 'trg_b') return { sql: 'CREATE TRIGGER trg_b BEFORE INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fn()' }
        return { sql: 'CREATE TRIGGER trg_a BEFORE INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fn()' }
      }
      if (sub === 'trigger-save') return {}
      if (sub === 'triggers') {
        triggerQueries.push(req)
        return { triggers: req.table === 'orders' ? [newTrg] : [] }
      }
      return {}
    })

    const root = node('root')
    const app = renderer.createApp({
      render: () =>
        h(DbTriggerEditor, {
          conn: pgConn,
          db: 'app',
          schema: 'public',
          table: 'orders',
          trigger: oldTrg,
          onSaved: (tr: DbTrigger | null) => savedEvents.push(tr),
        }),
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve component')) throw Error(msg)
    }
    app.mount(root)
    unmount = () => app.unmount()
    await flush()

    mock.change('CREATE TRIGGER Trg_B BEFORE INSERT ON Orders FOR EACH ROW EXECUTE FUNCTION fn()')
    await nextTick()

    const saveBtn = all(root).find((n) => n.tag === 'el-button' && text(n) === '保存')!
    await (saveBtn.props.onClick as () => Promise<void>)()
    await flush()

    expect(triggerQueries).toEqual([{ schema: 'public', table: 'orders' }])
    expect(savedEvents).toEqual([newTrg])
    expect(mock.alert).not.toHaveBeenCalled()
  })

  it('R56/B214: 新建函数保存迁移逻辑 tab key 时保持 VNode 挂载键稳定，不重挂载编辑器、不重复拉取定义且保留保存窗口期在途输入', async () => {
    const savedFn: DbRoutine = { schema: 'public', name: 'calc_new', type: 'function', args: 'integer', oid: 17001 }
    let routineFetchCount = 0
    let resolveSave!: () => void
    mock.dbCall.mockImplementation(async (_conn, sub: string) => {
      if (sub === 'routine-save') {
        await new Promise<void>((r) => { resolveSave = r })
        return {}
      }
      if (sub === 'routines') return { routines: [savedFn] }
      if (sub === 'routine') {
        routineFetchCount++
        return { sql: 'CREATE OR REPLACE FUNCTION public.calc_new(x integer) RETURNS integer AS $$ SELECT x + 1 $$ LANGUAGE sql' }
      }
      return {}
    })

    const initialTemplate = 'CREATE OR REPLACE FUNCTION public.calc_new(x integer) RETURNS integer AS $$ SELECT x + 1 $$ LANGUAGE sql'
    const tabs = ref([
      {
        key: 'rt:new:temp-1',
        mountId: 'm10',
        title: '新建函数 calc_new',
        routine: undefined as DbRoutine | undefined,
        template: initialTemplate as string | undefined,
      },
    ])
    const active = ref('rt:new:temp-1')
    const loaded = new Set<string>(['rt:new:temp-1'])

    const root = node('root')
    const app = renderer.createApp({
      setup() {
        const onSaved = (t: (typeof tabs.value)[number], r: DbRoutine | null) => {
          if (!r) return
          const newKey = `rt:pg:app:${r.schema ?? ''}:${r.name}:${r.type}:${r.oid ?? ''}`
          const res = migrateDbTabKey(tabs.value, active.value, loaded, {
            oldKey: t.key,
            newKey,
            patch: (item) => ({ ...item, routine: r, title: r.name, template: undefined }),
          })
          tabs.value = res.tabs
          active.value = res.active
        }
        return () =>
          h(
            'div',
            tabs.value.map((t) =>
              h(DbRoutineEditor, {
                key: dbTabVNodeKey(t),
                conn: pgConn,
                db: 'app',
                routine: t.routine,
                template: t.template,
                onSaved: (r: DbRoutine | null) => onSaved(t, r),
              }),
            ),
          )
      },
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve component')) throw Error(msg)
    }
    app.mount(root)
    unmount = () => app.unmount()
    await flush()

    expect(mock.createCount).toBe(1)
    expect(routineFetchCount).toBe(0)

    // 点击保存；在保存返回前模拟用户在编辑器里继续键入新内容
    const saveBtn = all(root).find((n) => n.tag === 'el-button' && text(n) === '保存')!
    const savePromise = (saveBtn.props.onClick as () => Promise<void>)()
    await flush()
    mock.change(initialTemplate + '\n-- 用户保存期间新输入的注释')
    resolveSave()
    await savePromise
    await flush()

    // 逻辑 key 已迁移到规范键，但 VNode 挂载键仍是 m10，编辑器实例未销毁重挂载
    expect(tabs.value[0].key).toBe('rt:pg:app:public:calc_new:function:17001')
    expect(dbTabVNodeKey(tabs.value[0])).toBe('m10')
    expect(mock.createCount).toBe(1)
    expect(mock.destroyCount).toBe(0)
    // 因为用户在保存期间继续编辑，没有强行覆写编辑器也没有触发重复 load
    expect(routineFetchCount).toBe(0)
    expect(mock.setDoc).not.toHaveBeenCalled()
  })

  it('R56/B214: 触发器改名保存迁移逻辑 tab key 时仅拉取一次定义且不销毁重挂载编辑器', async () => {
    const oldTrg: DbTrigger = { schema: 'public', table: 'orders', name: 'trg_old', timing: 'BEFORE', event: 'INSERT', enabled: true }
    const newTrg: DbTrigger = { schema: 'public', table: 'orders', name: 'trg_new', timing: 'BEFORE', event: 'INSERT', enabled: true }
    let triggerLoadAfterSave = 0
    let saved = false
    mock.dbCall.mockImplementation(async (_conn, sub: string) => {
      if (sub === 'trigger') {
        if (saved) triggerLoadAfterSave++
        return { sql: saved ? 'CREATE TRIGGER trg_new BEFORE INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fn()' : 'CREATE TRIGGER trg_old BEFORE INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fn()' }
      }
      if (sub === 'trigger-save') {
        saved = true
        return {}
      }
      if (sub === 'triggers') return { triggers: [newTrg] }
      return {}
    })

    const tabs = ref([
      { key: 'trg:pg:app:public:orders:trg_old', mountId: 'm20', title: 'trg_old', trigger: oldTrg as DbTrigger | undefined },
    ])
    const active = ref('trg:pg:app:public:orders:trg_old')
    const loaded = new Set<string>(['trg:pg:app:public:orders:trg_old'])

    const root = node('root')
    const app = renderer.createApp({
      setup() {
        const onSaved = (t: (typeof tabs.value)[number], tr: DbTrigger | null) => {
          if (!tr) return
          const newKey = `trg:pg:app:${tr.schema ?? ''}:${tr.table}:${tr.name}`
          const res = migrateDbTabKey(tabs.value, active.value, loaded, {
            oldKey: t.key,
            newKey,
            patch: (item) => ({ ...item, trigger: tr, title: tr.name }),
          })
          tabs.value = res.tabs
          active.value = res.active
        }
        return () =>
          h(
            'div',
            tabs.value.map((t) =>
              h(DbTriggerEditor, {
                key: dbTabVNodeKey(t),
                conn: pgConn,
                db: 'app',
                schema: 'public',
                table: 'orders',
                trigger: t.trigger,
                onSaved: (tr: DbTrigger | null) => onSaved(t, tr),
              }),
            ),
          )
      },
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve component')) throw Error(msg)
    }
    app.mount(root)
    unmount = () => app.unmount()
    await flush()

    expect(mock.createCount).toBe(1)
    mock.change('CREATE TRIGGER trg_new BEFORE INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION fn()')
    await nextTick()

    const saveBtn = all(root).find((n) => n.tag === 'el-button' && text(n) === '保存')!
    await (saveBtn.props.onClick as () => Promise<void>)()
    await flush()

    expect(tabs.value[0].key).toBe('trg:pg:app:public:orders:trg_new')
    expect(dbTabVNodeKey(tabs.value[0])).toBe('m20')
    // 编辑器只挂载一次、从未销毁重挂载，且保存后只拉取了 1 次定义而非 2 次
    expect(mock.createCount).toBe(1)
    expect(mock.destroyCount).toBe(0)
    expect(triggerLoadAfterSave).toBe(1)
  })
})
