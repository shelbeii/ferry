// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, reactive } from 'vue'
import type { DbConn, DbObjWhat, DbRoutine, DbTable } from '../../db'
import DbObjects from './DbObjects.vue'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  fetchDbTables: vi.fn(),
  dbCall: vi.fn(),
}))

vi.mock('../../db', async (orig) => ({
  ...(await orig<typeof import('../../db')>()),
  fetchDbTables: mock.fetchDbTables,
  dbCall: mock.dbCall,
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

describe('B209: DbObjects 切换库/分类立即清空旧列表并保持加载遮罩', () => {
  it('切换库或对象分类后在慢回包窗口期内立刻清空旧列表、开启 loading 遮罩并禁用操作', async () => {
    const stagingTables: DbTable[] = [{ name: 'users', type: 'table', rows: 0 }]
    const prodLoad = deferred<DbTable[]>()
    mock.fetchDbTables
      .mockResolvedValueOnce(stagingTables)
      .mockReturnValueOnce(prodLoad.promise)

    const root = node('root')
    const emittedActions: unknown[][] = []
    const emittedContext: unknown[][] = []
    const loadingStates: boolean[] = []
    const props = reactive<{ conn: DbConn; db: string; schema?: string; what: DbObjWhat }>({
      conn: { id: 'c1', name: 'mysql', kind: 'mysql', host: '127.0.0.1', port: 3306, user: 'root' },
      db: 'staging_db',
      what: 'table',
    })

    const app = renderer.createApp({
      render: () =>
        h(DbObjects, {
          ...props,
          onAction: (...args: unknown[]) => emittedActions.push(args),
          onContext: (...args: unknown[]) => emittedContext.push(args),
        }),
    })
    app.directive('loading', {
      mounted: (el, binding) => {
        el.props['data-loading'] = binding.value
        loadingStates.push(!!binding.value)
      },
      updated: (el, binding) => {
        el.props['data-loading'] = binding.value
        loadingStates.push(!!binding.value)
      },
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve component')) throw Error(msg)
    }
    app.mount(root)
    unmount = () => app.unmount()

    await flush()
    expect(all(root).filter((n) => n.tag === 'tr' && n.parent?.tag === 'tbody')).toHaveLength(1)
    expect(text(root)).toContain('users')

    // 切换到加载较慢的 prod_db：旧列表必须立即清空且遮罩为 true
    props.db = 'prod_db'
    await nextTick()
    const box = all(root).find((n) => n.props.class === 'box')!
    expect(box.props['data-loading']).toBe(true)
    expect(all(root).filter((n) => n.tag === 'tr' && n.parent?.tag === 'tbody')).toHaveLength(0)
    const dropBtn = all(root).find((n) => n.tag === 'el-button' && text(n).includes('删除表'))!
    expect(dropBtn.props.disabled).toBe(true)

    // 切到「函数」分类：旧 prodLoad 即使后续返回也因序号失效被丢弃
    const funcLoad = deferred<{ routines: DbRoutine[] }>()
    mock.dbCall.mockReturnValueOnce(funcLoad.promise)
    props.what = 'func'
    await nextTick()
    expect(box.props['data-loading']).toBe(true)

    prodLoad.resolve([{ name: 'prod_users', type: 'table', rows: 99999 }])
    await flush()
    expect(all(root).filter((n) => n.tag === 'tr' && n.parent?.tag === 'tbody')).toHaveLength(0)
    expect(box.props['data-loading']).toBe(true)

    // 函数列表真正到达后正常渲染并关闭遮罩
    funcLoad.resolve({ routines: [{ name: 'calc_total', type: 'function', schema: 'public' }] })
    await flush()
    expect(box.props['data-loading']).toBe(false)
    expect(text(root)).toContain('calc_total')
    expect(emittedActions).toHaveLength(0)
    expect(emittedContext).toHaveLength(0)
  })
})
