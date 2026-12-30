// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, nextTick } from 'vue'
import type { DbConn, RedisCmdResult } from '../../db'
import { clearRedisHistory, legacyRedisHistoryKey, redisHistory } from '../../dbQueryHistory'
import DbRedisConsole from './DbRedisConsole.vue'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  dbRun: vi.fn(),
  closeDbSession: vi.fn(),
  confirm: vi.fn(),
}))

vi.mock('../../db', async (orig) => ({
  ...(await orig<typeof import('../../db')>()),
  dbRun: mock.dbRun,
  closeDbSession: mock.closeDbSession,
}))
vi.mock('element-plus', () => ({
  ElMessageBox: { confirm: mock.confirm },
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

const storage = new Map<string, string>()
let unmounts: (() => void)[] = []

beforeEach(() => {
  storage.clear()
  vi.stubGlobal('localStorage', {
    get length() { return storage.size },
    key: (i: number) => [...storage.keys()][i] ?? null,
    getItem: (k: string) => storage.get(k) ?? null,
    setItem: (k: string, v: string) => storage.set(k, v),
    removeItem: (k: string) => storage.delete(k),
  })
})

afterEach(() => {
  for (const fn of unmounts) fn()
  unmounts = []
  clearRedisHistory('r1')
  clearRedisHistory('r2')
  vi.clearAllMocks()
  vi.unstubAllGlobals()
})

function mountConsole(conn: DbConn, sid = 's1') {
  const root = node('root')
  const app = renderer.createApp({
    render: () => h(DbRedisConsole, { conn, db: '0', sid }),
  })
  app.component('ElInput', defineComponent({
    props: ['modelValue'],
    emits: ['update:modelValue', 'keydown'],
    setup(props, { emit, expose }) {
      expose({ focus: vi.fn() })
      return () =>
        h('el-input', {
          modelValue: props.modelValue,
          'onUpdate:modelValue': (v: string) => emit('update:modelValue', v),
          onKeydown: (e: unknown) => emit('keydown', e),
        })
    },
  }))
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve component')) throw Error(msg)
  }
  app.mount(root)
  const unmount = () => app.unmount()
  unmounts.push(unmount)
  const inputNode = () => all(root).find((n) => n.tag === 'el-input')!
  const setInput = (v: string) => (inputNode().props['onUpdate:modelValue'] as (x: string) => void)(v)
  const pressKey = (key: string) =>
    (inputNode().props.onKeydown as (e: Partial<KeyboardEvent>) => void)({
      key,
      shiftKey: false,
      preventDefault: vi.fn(),
    })
  const button = (label: string) => all(root).find((n) => n.tag === 'el-button' && text(n).includes(label))
  return { root, unmount, inputNode, setInput, pressKey, button }
}

const r1: DbConn = { id: 'r1', name: 'Redis A', kind: 'redis', host: '127.0.0.1', port: 6379, user: '' }
const r2: DbConn = { id: 'r2', name: 'Redis B', kind: 'redis', host: '127.0.0.2', port: 6379, user: '' }

describe('B211 & B216: DbRedisConsole 批量取消/卸载中止与按连接隔离的内存历史', () => {
  it('B211: 多行批量执行点击「取消」后立即终止循环，绝不发送后续写命令', async () => {
    const first = deferred<RedisCmdResult>()
    const cancelSpy = vi.fn(() => first.reject(new Error('已取消')))
    mock.dbRun.mockReturnValueOnce({ done: first.promise, cancel: cancelSpy })

    const view = mountConsole(r1, 'sid-cancel')
    view.setInput('BLPOP k 30\nDEL user:1\nSET k v')
    view.pressKey('Enter')
    await nextTick()

    expect(mock.dbRun).toHaveBeenCalledTimes(1)
    expect(mock.dbRun.mock.calls[0][3].line).toBe('BLPOP k 30')

    // 点击「取消」
    const stopBtn = view.button('取消')!
    ;(stopBtn.props.onClick as () => void)()
    await flush()

    expect(cancelSpy).toHaveBeenCalledOnce()
    // 绝不能继续发送 DEL user:1 和 SET k v
    expect(mock.dbRun).toHaveBeenCalledTimes(1)
  })

  it('B211: 关闭标签卸载时立即终止后续命令并关闭后端会话，不因后续命令重建泄漏会话', async () => {
    const first = deferred<RedisCmdResult>()
    const cancelSpy = vi.fn(() => first.reject(new Error('已取消')))
    mock.dbRun.mockReturnValueOnce({ done: first.promise, cancel: cancelSpy })

    const view = mountConsole(r1, 'sid-unmount')
    view.setInput('BLPOP k 30\nDEL user:1\nFLUSHDB')
    view.pressKey('Enter')
    await nextTick()

    expect(mock.dbRun).toHaveBeenCalledTimes(1)
    view.unmount()
    await flush()

    expect(cancelSpy).toHaveBeenCalledOnce()
    expect(mock.closeDbSession).toHaveBeenCalledWith('r1', 'sid-unmount')
    // 卸载后不再发起任何后续 redis-cmd
    expect(mock.dbRun).toHaveBeenCalledTimes(1)
  })

  it('B211: 危险命令确认弹窗等待期间标签卸载后，即使确认返回也不再执行命令', async () => {
    const confirmDeferred = deferred<string>()
    mock.confirm.mockReturnValueOnce(confirmDeferred.promise)
    mock.dbRun.mockReturnValueOnce({
      done: Promise.resolve({ confirm: '清空整个库', db: 0, ms: 1 }),
      cancel: vi.fn(),
    })

    const view = mountConsole(r1, 'sid-confirm')
    view.setInput('FLUSHDB\nSET a 1')
    view.pressKey('Enter')
    await flush()

    expect(mock.dbRun).toHaveBeenCalledTimes(1)
    view.unmount()
    confirmDeferred.resolve('confirm')
    await flush()

    // confirm=true 重试与第二行 SET a 1 均不得发出
    expect(mock.dbRun).toHaveBeenCalledTimes(1)
  })

  it('B216: 命令历史按连接隔离、纯内存不落盘、AUTH 命令脱敏且不入历史，支持同连接双标签共享与清空', async () => {
    storage.set(legacyRedisHistoryKey, JSON.stringify(['AUTH oldSecret']))
    mock.dbRun.mockImplementation(() => ({
      done: Promise.resolve({ reply: { t: 'str', v: 'OK' }, db: 0, ms: 1 }),
      cancel: vi.fn(),
    }))

    const tabA1 = mountConsole(r1, 'sa1')
    const tabA2 = mountConsole(r1, 'sa2')
    const tabB = mountConsole(r2, 'sb1')

    // 旧版全局历史键被立即清理，新命令绝不写入 localStorage
    expect(storage.has(legacyRedisHistoryKey)).toBe(false)

    tabA1.setInput('AUTH superSecret\nSET k1 v1')
    tabA1.pressKey('Enter')
    await flush()

    // 终端回显对 AUTH 脱敏，历史不包含 AUTH，localStorage 保持为空
    expect(text(tabA1.root)).toContain('AUTH ******')
    expect(text(tabA1.root)).not.toContain('superSecret')
    expect(storage.size).toBe(0)
    expect(redisHistory('r1').entries).toEqual(['SET k1 v1'])
    expect(redisHistory('r2').entries).toEqual([])

    // 同连接第二个标签按 ↑ 能翻出 SET k1 v1
    tabA2.pressKey('ArrowUp')
    await nextTick()
    expect(tabA2.inputNode().props.modelValue).toBe('SET k1 v1')

    // 其他连接 B 按 ↑ 翻不出连接 A 的任何命令
    tabB.pressKey('ArrowUp')
    await nextTick()
    expect(tabB.inputNode().props.modelValue).toBe('')

    // 点击「清空历史」清空连接 A 历史
    ;(tabA1.button('清空历史')!.props.onClick as () => void)()
    await nextTick()
    expect(redisHistory('r1').entries).toEqual([])
  })
})
