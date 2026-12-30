// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, h, nextTick, ref, type SetupContext } from 'vue'
import { all } from './db/testRenderer'
import type { PaletteItem } from '../commandPalette'

vi.mock('../glass/runtime', () => ({ glass: { enabled: false }, reducedMotion: () => true }))

const { default: CommandPalette } = await import('./CommandPalette.vue')

afterEach(() => {
  vi.unstubAllGlobals()
  vi.clearAllMocks()
})

describe('B239: CommandPalette onKeydown 拦截 IME 组合态，中文输入上屏不误执行高亮项', () => {
  it('isComposing=true 或 keyCode=229 时忽略 Enter/ArrowDown/Escape，正常按键才响应', async () => {
    vi.stubGlobal('window', {
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })

    const runFirst = vi.fn()
    const runSecond = vi.fn()
    const items: PaletteItem[] = [
      { id: '1', kind: 'project', title: 'shop', run: runFirst },
      { id: '2', kind: 'action', title: '设置', run: runSecond },
    ]
    const open = ref(true)
    interface DomNode {
      tag: string
      text: string
      props: Record<string, unknown>
      children: DomNode[]
      parent?: DomNode
      style: Record<string, string>
      querySelector: () => null
      classList: { add(): void; remove(): void }
      scrollIntoView(): void
    }
    const makeNode = (tag: string, t = ''): DomNode => ({
      tag,
      text: t,
      props: {},
      children: [],
      style: {},
      querySelector: () => null,
      classList: { add() {}, remove() {} },
      scrollIntoView() {},
    })
    const insertNode = (n: DomNode, p: DomNode, before?: DomNode | null) => {
      if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n)
      n.parent = p
      p.children.splice(before ? p.children.indexOf(before) : p.children.length, 0, n)
    }
    const domRenderer = createRenderer<DomNode, DomNode>({
      createElement: (tag) => makeNode(tag),
      createText: (t) => makeNode('text', t),
      createComment: () => makeNode('comment'),
      setText(n, t) { n.text = t },
      setElementText(n, t) { n.text = t; n.children = [] },
      patchProp(n, k, _old, value) { n.props[k] = value },
      insert: insertNode,
      insertStaticContent(content, parent, anchor) {
        const n = makeNode('static', content)
        insertNode(n, parent, anchor)
        return [n, n]
      },
      remove(n) { if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n) },
      parentNode: (n) => n.parent ?? null,
      nextSibling: (n) => n.parent?.children[n.parent.children.indexOf(n) + 1] ?? null,
    })
    const root = makeNode('root')
    const app = domRenderer.createApp({
      setup() {
        return () =>
          h(CommandPalette, {
            modelValue: open.value,
            'onUpdate:modelValue': (v: boolean) => (open.value = v),
            items,
          })
      },
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElDialog', {
      props: ['modelValue'],
      setup(p: { modelValue?: boolean }, { slots }: SetupContext) {
        return () => (p.modelValue ? h('div', { class: 'el-dialog' }, slots.default?.()) : null)
      },
    })
    app.component('ElInput', {
      props: ['modelValue'],
      setup(_p: Record<string, unknown>, { expose }: SetupContext) {
        expose({ focus: vi.fn() })
        return () => h('input')
      },
    })
    app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.mount(root)

    try {
      await nextTick()
      const wrap = all(root).find((n) => n.props.class === 'palette-wrap')!
      const onKeydown = wrap.props.onKeydown as (e: object) => void

      // 组合态按 Enter / ArrowDown / Escape 均不触发执行、切换或关闭
      const p1 = vi.fn()
      onKeydown({ key: 'Enter', isComposing: true, keyCode: 13, preventDefault: p1 })
      expect(p1).not.toHaveBeenCalled()
      expect(runFirst).not.toHaveBeenCalled()
      expect(open.value).toBe(true)

      const p2 = vi.fn()
      onKeydown({ key: 'Enter', isComposing: false, keyCode: 229, preventDefault: p2 })
      expect(p2).not.toHaveBeenCalled()
      expect(runFirst).not.toHaveBeenCalled()
      expect(open.value).toBe(true)

      const p3 = vi.fn()
      onKeydown({ key: 'ArrowDown', isComposing: true, keyCode: 40, preventDefault: p3 })
      expect(p3).not.toHaveBeenCalled()

      const p4 = vi.fn()
      onKeydown({ key: 'Escape', isComposing: true, keyCode: 27, preventDefault: p4 })
      expect(p4).not.toHaveBeenCalled()
      expect(open.value).toBe(true)

      // 正常 ArrowDown + Enter：切换到第二项并执行
      const pDown = vi.fn()
      onKeydown({ key: 'ArrowDown', isComposing: false, keyCode: 40, preventDefault: pDown })
      await nextTick()
      expect(pDown).toHaveBeenCalledTimes(1)

      const pEnter = vi.fn()
      onKeydown({ key: 'Enter', isComposing: false, keyCode: 13, preventDefault: pEnter })
      expect(pEnter).toHaveBeenCalledTimes(1)
      expect(runSecond).toHaveBeenCalledTimes(1)
      expect(runFirst).not.toHaveBeenCalled()
      expect(open.value).toBe(false)
    } finally {
      app.unmount()
    }
  })
})
