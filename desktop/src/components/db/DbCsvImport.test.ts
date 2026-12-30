// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, nextTick, shallowRef } from 'vue'
import type { DbConn } from '../../db'
import DbCsvImport from './DbCsvImport.vue'
import { ElMessage } from 'element-plus'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  dbRun: vi.fn(), pickFile: vi.fn(), ferry: vi.fn(), startTask: vi.fn(),
}))
vi.mock('../../db', () => ({ dbRun: mock.dbRun }))
vi.mock('../../platform', () => ({ pickFile: mock.pickFile }))
vi.mock('../../state', () => ({ startTask: mock.startTask }))
vi.mock('../../ferry', async orig => ({ ...await orig<typeof import('../../ferry')>(), ferry: mock.ferry }))
vi.mock('element-plus', () => ({ ElMessage: { success: vi.fn() } }))

function pending() {
  let resolve!: (data: unknown) => void
  const done = new Promise(r => { resolve = r })
  return { done, resolve, cancel: vi.fn(), kill: vi.fn().mockResolvedValue(undefined) }
}
const info = { columns: [{ name: 'id' }, { name: 'name' }, { name: 'computed', generated: true }] }
const preview = (previewId: string, row: string[], delimiter = ',', encoding = 'utf-8') =>
  ({ ok: true, data: { previewId, delimiter, encoding, rows: [row] } })
const flush = async () => { await new Promise(r => setTimeout(r, 0)); await nextTick() }
let unmount: () => void
async function mount(kind: DbConn['kind'] = 'mysql') {
  const root = node('root')
  const t = { conn: { id: 'test', name: '测试', kind } as DbConn, db: 'shop', table: 'people' }
  const target = shallowRef<typeof t | null>(t)
  const app = renderer.createApp({ render: () => h(DbCsvImport, { target: target.value }) })
  app.component('ElDialog', defineComponent({
    setup: (_, { slots }) => () => h('dialog', [slots.default?.(), slots.footer?.()]),
  }))
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve component')) throw Error(msg) }
  app.mount(root)
  unmount = () => app.unmount()
  await flush()
  const button = (label: string) => all(root).find(n => n.tag === 'el-button' && text(n) === label)!.props
  async function choose(file: string | Promise<unknown>) {
    mock.pickFile.mockReturnValueOnce(Promise.resolve(file))
    await (button('选择文件').onClick as () => Promise<void>)()
    await flush()
  }
  function change(index: number, value: string) {
    const select = all(root).filter(n => n.tag === 'el-select')[index]
    const update = select.props['onUpdate:modelValue'] as (v: string) => void
    update(value)
  }
  return {
    choose, change, target, t, root,
    check(label: string) {
      const box = all(root).find(n => n.tag === 'el-checkbox' && text(n).includes(label))!
      const update = box.props['onUpdate:modelValue'] as (v: boolean) => void
      update(true)
    },
    submit: () => (button('导入').onClick as () => void)(),
    disabled: () => button('导入').disabled,
    csv: () => JSON.parse(mock.startTask.mock.calls[0][3].FERRY_DB_REQ).csv,
  }
}
beforeEach(() => {
  mock.dbRun.mockImplementation(() => ({ done: Promise.resolve(info), cancel: vi.fn() }))
})
afterEach(() => { unmount?.(); vi.resetAllMocks() })

describe('CSV 导入预览', () => {
  it.each([['Code', 'code'], ['code', 'Code']])('精确匹配列名，保留大小写 %s / %s', async (a, b) => {
    mock.dbRun.mockReturnValueOnce({ done: Promise.resolve({ columns: [{ name: 'id' }, { name: a }, { name: b }] }) })
    const response = pending()
    mock.ferry.mockReturnValueOnce(response)
    const page = await mount()
    response.resolve(preview('case', ['id', 'Code']))
    await page.choose('case.csv')
    page.submit()
    expect(page.csv().columns).toEqual(['id', 'Code'])
  })

  it('同名列大小写模糊时禁止自动提交', async () => {
    mock.dbRun.mockReturnValueOnce({ done: Promise.resolve({ columns: [{ name: 'id' }, { name: 'Code' }, { name: 'code' }] }) })
    const response = pending()
    mock.ferry.mockReturnValueOnce(response)
    const page = await mount()
    response.resolve(preview('case', ['id', 'CODE']))
    await page.choose('case.csv')
    expect(page.disabled()).toBe(true)
    page.submit()
    expect(mock.startTask).not.toHaveBeenCalled()
    page.change(4, 'Code')
    await flush()
    page.submit()
    expect(page.csv().columns).toEqual(['id', 'Code'])
  })

  it('B212: 大小写歧义列可显式选择不导入（跳过），且多列歧义不会陷入死锁', async () => {
    mock.dbRun.mockReturnValueOnce({ done: Promise.resolve({ columns: [{ name: 'id' }, { name: 'Code' }, { name: 'code' }] }) })
    const response = pending()
    mock.ferry.mockReturnValueOnce(response)
    const page = await mount()
    response.resolve(preview('ambig-skip', ['id', 'CODE', 'CoDe', 'cOdE']))
    await page.choose('ambig.csv')
    expect(page.disabled()).toBe(true)
    // 3 个歧义表头对应 2 个目标列：映射 2 列，第 3 列显式选不导入（跳过）
    page.change(4, 'Code')
    page.change(5, 'code')
    page.change(6, '\0skip')
    await flush()
    expect(page.disabled()).toBe(false)
    page.submit()
    expect(page.csv().columns).toEqual(['id', 'Code', 'code', ''])
  })

  it('B212: 歧义列先选定目标列后再清空为不导入时不会重新锁死提交按钮', async () => {
    mock.dbRun.mockReturnValueOnce({ done: Promise.resolve({ columns: [{ name: 'id' }, { name: 'Code' }, { name: 'code' }] }) })
    const response = pending()
    mock.ferry.mockReturnValueOnce(response)
    const page = await mount()
    response.resolve(preview('ambig-clear', ['id', 'CODE']))
    await page.choose('ambig2.csv')
    expect(page.disabled()).toBe(true)
    page.change(4, 'Code')
    await flush()
    expect(page.disabled()).toBe(false)
    page.change(4, '')
    await flush()
    expect(page.disabled()).toBe(false)
    page.submit()
    expect(page.csv().columns).toEqual(['id', ''])
  })

  it('显式映射 PostgreSQL 自增列时提示序列调整和权限', async () => {
    mock.dbRun.mockReturnValueOnce({ done: Promise.resolve({ columns: [{ name: 'id', type: 'integer', auto: true }] }) })
    const response = pending()
    mock.ferry.mockReturnValueOnce(response)
    const page = await mount('postgres')
    response.resolve(preview('serial', ['id']))
    await page.choose('serial.csv')
    expect(all(page.root).some(n => String(n.props.title).includes('推进专属序列'))).toBe(true)
  })

  it.each(['varbinary(8)', 'bit(16)'])('映射 %s 后必须显式选择编码', async type => {
    mock.dbRun.mockReturnValueOnce({ done: Promise.resolve({ columns: [{ name: 'buf', type }] }) })
    const response = pending()
    mock.ferry.mockReturnValueOnce(response)
    const page = await mount()
    response.resolve(preview('binary', ['buf']))
    await page.choose('bytes.csv')
    page.submit()
    expect(mock.startTask).not.toHaveBeenCalled()
    page.change(3, 'hex')
    await flush()
    page.submit()
    expect(page.csv().binaryEncoding).toBe('hex')
  })

  it.each(['mixed', 'unknown'])('导入后区分覆盖和写入数不明 · %s', async field => {
    const result = pending()
    mock.ferry.mockReturnValueOnce(result)
    const page = await mount()
    result.resolve(preview('N', ['id', 'name']))
    await page.choose('n.csv')
    page.submit()
    mock.startTask.mock.calls[0][2]({ status: 'ok', data: { [field]: true, readRows: 9 } })
    const expected = field === 'mixed' ? '处理 9 行，新增与覆盖数量无法分开统计' : '已读取 9 行，数据库未返回可靠写入数'
    expect(ElMessage.success).toHaveBeenCalledWith(expect.objectContaining({ message: expected }))
  })
  it.each([true, false])('旧文件迟到的回包不会覆盖新文件的列或状态，旧请求成功 %s', async ok => {
    const a = pending(), b = pending()
    mock.ferry.mockReturnValueOnce(a).mockReturnValueOnce(b)
    const page = await mount()
    await page.choose('a.csv')
    await page.choose('b.csv')
    expect(a.kill).toHaveBeenCalledOnce()
    expect(page.disabled()).toBe(true)
    page.submit()
    expect(mock.startTask).not.toHaveBeenCalled()
    b.resolve(preview('B', ['name', 'id']))
    await flush()
    a.resolve(ok ? preview('A', ['id', 'name']) : { ok: false, error: '旧文件无法读取' })
    await flush()
    expect(page.disabled()).toBe(false)
    page.submit()
    expect(page.csv()).toMatchObject({ file: 'b.csv', previewId: 'B', columns: ['name', 'id'] })
  })

  it('显式 NULL 标识与空串转 NULL 互斥', async () => {
    const result = pending()
    mock.ferry.mockReturnValueOnce(result)
    const page = await mount()
    result.resolve(preview('N', ['id', 'name']))
    await page.choose('n.csv')
    page.check('保留空串')
    await flush()
    page.submit()
    expect(page.csv()).toMatchObject({ nullMarker: true, emptyNull: false })
  })

  it('改变分隔符和编码会立即让旧映射失效，只提交新预览中可见的列', async () => {
    const a = pending(), b = pending(), c = pending()
    mock.ferry.mockReturnValueOnce(a).mockReturnValueOnce(b).mockReturnValueOnce(c)
    const page = await mount()
    a.resolve(preview('A', ['id', 'name']))
    await page.choose('a.csv')
    page.change(0, ';')
    page.submit()
    expect(mock.startTask).not.toHaveBeenCalled()
    await flush()
    b.resolve(preview('B', ['id'], ';'))
    await flush()
    page.change(1, 'gbk')
    await flush()
    expect(page.disabled()).toBe(true)
    c.resolve(preview('C', ['name'], ';', 'gbk'))
    await flush()
    page.submit()
    expect(page.csv()).toMatchObject({ previewId: 'C', delimiter: ';', encoding: 'gbk', columns: ['name'] })
  })

  it('关闭换表后丢弃迟到的旧表结构', async () => {
    const table = pending(), picker = pending()
    mock.dbRun.mockReturnValueOnce(table)
    const page = await mount()
    page.target.value = null
    await nextTick()
    page.target.value = { ...page.t, table: 'new_people' }
    await flush()
    expect(table.cancel).toHaveBeenCalledOnce()
    table.resolve({ columns: [{ name: 'obsolete' }] })
    await flush()
    mock.ferry.mockReturnValueOnce(picker)
    picker.resolve(preview('new', ['name', 'id']))
    await page.choose('people.csv')
    page.submit()
    expect(page.csv()).toMatchObject({ table: 'new_people', columns: ['name', 'id'] })
  })

  it('丢弃换表前打开的文件选择器回包', async () => {
    const page = await mount()
    const picker = pending()
    const first = page.choose(picker.done)
    page.target.value = { ...page.t, table: 'new_people' }
    await flush()
    picker.resolve('old.csv')
    await first
    expect(mock.ferry).not.toHaveBeenCalled()
    expect(page.disabled()).toBe(true)
  })

  it('预览时关闭并换表，旧预览不能提交到新表', async () => {
    const a = pending(), b = pending()
    mock.ferry.mockReturnValueOnce(a).mockReturnValueOnce(b)
    const page = await mount()
    await page.choose('a.csv')
    page.target.value = null
    await nextTick()
    page.target.value = { ...page.t, table: 'new_people' }
    await flush()
    expect(a.kill).toHaveBeenCalledOnce()
    a.resolve(preview('A', ['id']))
    await flush()
    page.submit()
    expect(mock.startTask).not.toHaveBeenCalled()
    b.resolve(preview('B', ['name']))
    await page.choose('a.csv')
    page.submit()
    expect(page.csv()).toMatchObject({ table: 'new_people', previewId: 'B', columns: ['name'] })
  })
})
