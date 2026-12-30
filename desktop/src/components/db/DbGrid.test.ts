// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, h, nextTick, reactive } from 'vue'
import type { DbCell, DbColumn } from '../../db'
import DbGrid from './DbGrid.vue'

vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), warning: vi.fn() },
}))

interface GridNode {
  tag: string
  text: string
  props: Record<string, unknown>
  children: GridNode[]
  parent?: GridNode
  style: Record<string, string>
  scrollTop: number
  scrollLeft: number
  clientHeight: number
  clientWidth: number
  focus: () => void
  select: () => void
  addEventListener: () => void
  removeEventListener: () => void
  value: string
  querySelector: () => null
  getBoundingClientRect: () => { top: number; bottom: number; left: number; right: number; width: number; height: number }
}

function makeNode(tag: string, text = ''): GridNode {
  return {
    tag,
    text,
    props: {},
    children: [],
    style: {},
    scrollTop: 0,
    scrollLeft: 0,
    clientHeight: 600,
    clientWidth: 800,
    focus: vi.fn(),
    select: vi.fn(),
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    value: '',
    querySelector: () => null,
    getBoundingClientRect: () => ({ top: 0, bottom: 600, left: 0, right: 800, width: 800, height: 600 }),
  }
}

function allNodes(n: GridNode): GridNode[] {
  return [n, ...n.children.flatMap(allNodes)]
}

function createGridRenderer() {
  const bodyNode = makeNode('body')
  const insert = (n: GridNode, p: GridNode, before?: GridNode | null) => {
    if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n)
    n.parent = p
    p.children.splice(before ? p.children.indexOf(before) : p.children.length, 0, n)
  }
  const r = createRenderer<GridNode, GridNode>({
    createElement: (tag) => makeNode(tag),
    createText: (t) => makeNode('text', t),
    createComment: () => makeNode('comment'),
    setText(n, t) { n.text = t },
    setElementText(n, t) { n.text = t; n.children = [] },
    patchProp(n, k, _old, value) { n.props[k] = value },
    insert,
    insertStaticContent(content, parent, anchor) {
      const n = makeNode('static', content)
      insert(n, parent, anchor)
      return [n, n]
    },
    remove(n) {
      if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n)
    },
    parentNode: (n) => n.parent ?? null,
    nextSibling: (n) => n.parent?.children[n.parent.children.indexOf(n) + 1] ?? null,
    querySelector: () => bodyNode,
  })
  return { renderer: r, bodyNode }
}

let unmount: (() => void) | undefined
beforeEach(() => {
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('window', {
    innerWidth: 1200,
    innerHeight: 800,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
  })
  vi.stubGlobal('document', {
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    body: { style: { cursor: '' } },
  })
})
afterEach(() => {
  unmount?.()
  unmount = undefined
  vi.unstubAllGlobals()
  vi.clearAllMocks()
})

describe('B222: DbGrid 删除新增行或撤销改动后清理/钳位选区，避免键盘锁死与 -1 索引', () => {
  it('删除唯一新增行后清理选区，按 Enter/F2 与 ArrowDown 绝不进入幻影编辑态或产生 -1 行索引', async () => {
    const columns: DbColumn[] = [{ name: 'id', type: 'int' }, { name: 'name', type: 'varchar' }]
    const state = reactive<{ rows: DbCell[][]; added: (string | null | undefined)[][] }>({
      rows: [['1', 'alice']],
      added: [[undefined, undefined]],
    })
    const editedAdded: unknown[][] = []

    const { renderer } = createGridRenderer()
    const root = makeNode('root')
    const app = renderer.createApp({
      render: () =>
        h(DbGrid, {
          columns,
          rows: state.rows,
          added: state.added,
          editable: true,
          onEditAdded: (...args: unknown[]) => editedAdded.push(args),
        }),
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve component')) throw Error(msg)
    }
    app.mount(root)
    unmount = () => app.unmount()
    await nextTick()

    // 选中新增行第 0 格
    const addedRow = allNodes(root).find((n) => n.tag === 'tr' && n.props.class === 'added')!
    const addedCell = addedRow.children.filter((n) => n.tag === 'td')[1]
    ;(addedCell.props.onMousedown as (e: unknown) => void)({
      button: 0,
      target: { closest: () => null },
      preventDefault: vi.fn(),
      clientY: 60,
    })
    await nextTick()
    expect(String(addedCell.props.class ?? '').split(/\s+/)).toContain('sel')

    // 删除该新增行（模拟右键删除或点击撤销改动清空 added）
    state.added = []
    await nextTick()

    // 聚焦表格按 Enter、F2、ArrowDown：绝不进入幻影编辑态，也不产生 -1 索引
    const wrap = allNodes(root).find((n) => n.props.class === 'grid-wrap')!
    const key = (k: string) =>
      (wrap.props.onKeydown as (e: Partial<KeyboardEvent>) => void)({
        key: k,
        preventDefault: vi.fn(),
      })

    key('Enter')
    key('F2')
    key('ArrowDown')
    await nextTick()

    // 再次点击「加一行」时绝不会莫名自动进入编辑态
    state.added = [[undefined, undefined]]
    await nextTick()
    expect(allNodes(root).filter((n) => n.tag === 'textarea')).toHaveLength(0)

    // 正常选中已有行第 1 列，方向键和 Enter 仍完全可用（未被锁死）
    const existingRow = allNodes(root).filter((n) => n.tag === 'tr' && n.parent?.tag === 'tbody')[0]
    const existingCell = existingRow.children.filter((n) => n.tag === 'td')[2]
    ;(existingCell.props.onMousedown as (e: unknown) => void)({
      button: 0,
      target: { closest: () => null },
      preventDefault: vi.fn(),
      clientY: 32,
    })
    await nextTick()
    key('Enter')
    await nextTick()
    expect(allNodes(root).filter((n) => n.tag === 'textarea')).toHaveLength(1)
    expect(editedAdded).toHaveLength(0)
  })

  it('存在多条新增行且删掉最后一条时，选区安全钳位到新的最后一条有效新增行', async () => {
    const columns: DbColumn[] = [{ name: 'id', type: 'int' }]
    const state = reactive<{ rows: DbCell[][]; added: (string | null | undefined)[][] }>({
      rows: [],
      added: [['10'], ['20']],
    })

    const { renderer } = createGridRenderer()
    const root = makeNode('root')
    const app = renderer.createApp({
      render: () => h(DbGrid, { columns, rows: state.rows, added: state.added, editable: true }),
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve component')) throw Error(msg)
    }
    app.mount(root)
    unmount = () => app.unmount()
    await nextTick()

    // 选中第 2 条新增行 (index 1)
    const addedRows = allNodes(root).filter((n) => n.tag === 'tr' && n.props.class === 'added')
    const secondCell = addedRows[1].children.filter((n) => n.tag === 'td')[1]
    ;(secondCell.props.onMousedown as (e: unknown) => void)({
      button: 0,
      target: { closest: () => null },
      preventDefault: vi.fn(),
      clientY: 80,
    })
    await nextTick()

    // 删掉第 2 条新增行 -> 仅剩 index 0，选区应安全钳位到 row=0 且 Enter 正常编辑 row=0
    state.added = [['10']]
    await nextTick()
    const remainingCell = allNodes(root).find((n) => n.tag === 'tr' && n.props.class === 'added')!.children.filter((n) => n.tag === 'td')[1]
    expect(String(remainingCell.props.class ?? '').split(/\s+/)).toContain('sel')

    const wrap = allNodes(root).find((n) => n.props.class === 'grid-wrap')!
    ;(wrap.props.onKeydown as (e: Partial<KeyboardEvent>) => void)({ key: 'Enter', preventDefault: vi.fn() })
    await nextTick()
    expect(allNodes(root).filter((n) => n.tag === 'textarea')).toHaveLength(1)
  })
})
