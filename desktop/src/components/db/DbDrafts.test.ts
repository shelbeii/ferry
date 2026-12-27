// @vitest-environment vue-client
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { h, nextTick, shallowRef, type Component } from 'vue'
import { all, node, renderer } from './testRenderer'
import DbRoutine from './DbRoutine.vue'
import DbTrigger from './DbTrigger.vue'
import DbDesign from './DbDesign.vue'

const editor = vi.hoisted(() => ({
  change: (_sql: string) => {},
  setDoc: vi.fn(),
  confirm: vi.fn(),
  read: vi.fn(),
}))

vi.mock('../../editor/sqlEditor', () => ({
  createSqlEditor: (opts: { onChange: (sql: string) => void }) => {
    editor.change = opts.onChange
    return { focus: vi.fn(), setDoc: editor.setDoc, view: { destroy: vi.fn() } }
  },
}))
vi.mock('../../db', async orig => ({ ...await orig<typeof import('../../db')>(), dbCall: editor.read }))
vi.mock('element-plus', () => ({
  ElMessageBox: { confirm: editor.confirm }, ElMessage: {}, ElAutocomplete: 'el-autocomplete',
}))

let unmount: () => void
beforeEach(() => {
  vi.stubGlobal('document', { documentElement: { classList: { contains: () => false } } })
  vi.stubGlobal('MutationObserver', class { observe() {} disconnect() {} })
  editor.read.mockResolvedValue({ sql: 'original' })
})

afterEach(() => {
  unmount?.()
  vi.unstubAllGlobals()
  vi.clearAllMocks()
})

async function mount(component: Component, props = {}) {
  const root = node('root')
  const ref = shallowRef<{ hasChanges: () => boolean; reload: () => Promise<void> }>()
  const app = renderer.createApp({
    render: () => h(component, { ref, conn: { id: 'local', kind: 'postgres' }, db: 'shop', ...props }),
  })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.mount(root)
  unmount = () => app.unmount()
  await nextTick()
  return { root, pane: ref.value! }
}

it.each([['函数', DbRoutine], ['触发器', DbTrigger]] as const)('新建%s只在编辑后提示关闭', async (_, component) => {
  const { pane } = await mount(component)
  expect(pane.hasChanges()).toBe(false)
  editor.change('draft')
  expect(pane.hasChanges()).toBe(true)
  editor.change('')
  expect(pane.hasChanges()).toBe(false)
})

it('表设计修改和还原后同步关闭保护', async () => {
  const { pane, root } = await mount(DbDesign)
  const input = all(root).find(n => n.props?.placeholder === '表名')!
  const change = input.props['onUpdate:modelValue'] as (v: string) => void
  expect(pane.hasChanges()).toBe(false)
  change('draft_table')
  expect(pane.hasChanges()).toBe(true)
  change('')
  expect(pane.hasChanges()).toBe(false)
})

const existing = { trigger: { name: 'tr', table: 'orders', schema: 'public' } }

it('外部刷新触发器也需确认，取消保留草稿', async () => {
  const { pane } = await mount(DbTrigger, existing)
  editor.change('draft')
  editor.setDoc.mockClear()
  editor.confirm.mockRejectedValueOnce('cancel')
  await pane.reload()
  expect(editor.confirm).toHaveBeenCalledOnce()
  expect(editor.setDoc).not.toHaveBeenCalled()
  expect(pane.hasChanges()).toBe(true)
  editor.confirm.mockResolvedValueOnce('confirm')
  await pane.reload()
  expect(editor.setDoc).toHaveBeenCalledWith('original')
  expect(pane.hasChanges()).toBe(false)
})

it('迟到的触发器定义不会覆盖新输入', async () => {
  let resolve!: (value: { sql: string }) => void
  editor.read.mockReturnValueOnce(new Promise(r => { resolve = r }))
  const { pane } = await mount(DbTrigger, existing)
  editor.change('draft')
  resolve({ sql: 'late' })
  await nextTick()
  expect(editor.setDoc).not.toHaveBeenCalled()
  expect(pane.hasChanges()).toBe(true)
})
