// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, nextTick } from 'vue'
import type { DbConn, MongoResult } from '../../db'
import DbMongoDocuments from './DbMongoDocuments.vue'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  dbCall: vi.fn(),
  dbRun: vi.fn(),
  success: vi.fn(),
  warning: vi.fn(),
  error: vi.fn(),
  confirm: vi.fn(),
}))

vi.mock('../../db', async (orig) => ({
  ...(await orig<typeof import('../../db')>()),
  dbCall: mock.dbCall,
  dbRun: mock.dbRun,
}))
vi.mock('../../platform', () => ({ pickSaveFile: vi.fn(), reveal: vi.fn() }))
vi.mock('../../state', () => ({ startTask: vi.fn() }))
vi.mock('element-plus', () => ({
  ElMessage: { success: mock.success, warning: mock.warning, error: mock.error },
  ElMessageBox: { confirm: mock.confirm },
}))

const flush = async () => {
  await Promise.resolve()
  await nextTick()
  await new Promise((r) => setTimeout(r, 0))
  await nextTick()
}

let unmount: (() => void) | undefined
beforeEach(() => {
  mock.confirm.mockResolvedValue('confirm')
})
afterEach(() => {
  unmount?.()
  unmount = undefined
  vi.clearAllMocks()
})

const mongoConn: DbConn = { id: 'm1', name: 'Mongo', kind: 'mongodb', host: '127.0.0.1', port: 27017, user: '' }

function mountMongo() {
  const root = node('root')
  const app = renderer.createApp({
    render: () => h(DbMongoDocuments, { conn: mongoConn, db: 'app', collection: 'orders' }),
  })
  app.directive('loading', {})
  app.component('ElDialog', defineComponent({
    props: ['modelValue', 'title'],
    emits: ['update:modelValue'],
    setup(props, { slots }) {
      return () => (props.modelValue ? h('dialog', { title: props.title }, [slots.default?.(), slots.footer?.()]) : null)
    },
  }))
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve component')) throw Error(msg)
  }
  app.mount(root)
  unmount = () => app.unmount()
  const btn = (label: string) => all(root).find((n) => n.tag === 'el-button' && text(n).trim() === label)!
  return { root, btn }
}

describe('B220: DbMongoDocuments 复合 _id 键序保留与 0 命中结果错误处理', () => {
  it('编辑含数字键复合 _id 文档时保留原始键序，且 matched=0 时报错并保持编辑框打开不丢弃修改', async () => {
    const rawDoc = '{\n  "_id": {\n    "tenant": "acme",\n    "1": "k"\n  },\n  "v": 1\n}'
    mock.dbRun.mockImplementation(() => ({
      done: Promise.resolve<MongoResult>({ documents: [{ json: rawDoc }], more: false }),
      cancel: vi.fn(),
    }))

    const view = mountMongo()
    await flush()

    // 打开编辑弹窗
    await (view.btn('编辑').props.onClick as (e: { stopPropagation: () => void }) => Promise<void>)({ stopPropagation: vi.fn() })
    await flush()

    const dialog = () => all(view.root).find((n) => n.tag === 'dialog' && n.props.title === '编辑文档')
    expect(dialog()).toBeTruthy()
    expect(text(dialog()!)).toContain('{"_id":{"tenant":"acme","1":"k"}}')

    // 模拟并发删除导致 matched=0：必须报错、不弹窗成功、且编辑弹窗保持打开
    mock.dbCall.mockResolvedValueOnce({ op: 'replace', matched: 0, modified: 0 })
    await (view.btn('保存').props.onClick as () => Promise<void>)()
    await flush()

    expect(mock.dbCall).toHaveBeenCalledWith(mongoConn, 'mongo-write', 'app', {
      table: 'orders',
      mongoWrite: {
        op: 'replace',
        filter: '{"_id":{"tenant":"acme","1":"k"}}',
        document: rawDoc,
      },
    })
    expect(mock.error).toHaveBeenCalledWith(expect.stringContaining('未找到要更新的文档'))
    expect(mock.success).not.toHaveBeenCalled()
    expect(dialog()).toBeTruthy()

    // 当 matched=1 时正常提示成功、关闭弹窗并刷新列表
    mock.dbCall.mockResolvedValueOnce({ op: 'replace', matched: 1, modified: 1 })
    await (view.btn('保存').props.onClick as () => Promise<void>)()
    await flush()

    expect(mock.success).toHaveBeenCalledWith('已更新文档')
    expect(dialog()).toBeUndefined()
    expect(mock.dbRun).toHaveBeenCalledTimes(2)
  })

  it('删除文档命中 0 条时给出未找到提示而非谎报已删除', async () => {
    const rawDoc = '{"_id": {"tenant": "acme", "1": "k"}, "v": 1}'
    mock.dbRun.mockImplementation(() => ({
      done: Promise.resolve<MongoResult>({ documents: [{ json: rawDoc }], more: false }),
      cancel: vi.fn(),
    }))
    mock.dbCall.mockResolvedValueOnce({ op: 'delete', deleted: 0 })

    const view = mountMongo()
    await flush()

    await (view.btn('删除').props.onClick as (e: { stopPropagation: () => void }) => Promise<void>)({ stopPropagation: vi.fn() })
    await flush()

    expect(mock.dbCall).toHaveBeenCalledWith(mongoConn, 'mongo-write', 'app', {
      table: 'orders',
      mongoWrite: { op: 'delete', filter: '{"_id":{"tenant":"acme","1":"k"}}' },
    })
    expect(mock.warning).toHaveBeenCalledWith(expect.stringContaining('未找到要删除的文档'))
    expect(mock.success).not.toHaveBeenCalled()
  })
})
