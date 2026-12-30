// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import { clearDockPrompts, dockPrompts, restoreDockPrompt } from '../pendingPrompts'

const callMock = vi.hoisted(() => vi.fn())
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  call: (...args: unknown[]) => callMock(...args),
}))
vi.mock('../state', () => ({
  startTask: vi.fn(),
}))
vi.mock('../cascade', () => ({
  useCascade: () => ({ play: vi.fn() }),
}))
vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), warning: vi.fn(), error: vi.fn() },
  ElMessageBox: { confirm: vi.fn(), prompt: vi.fn() },
}))

const { default: AppSecretsDialog } = await import('./AppSecretsDialog.vue')

afterEach(() => {
  clearDockPrompts()
  vi.clearAllMocks()
})

function mountDialog(props: Record<string, unknown>) {
  const root = node('root')
  const app = renderer.createApp(AppSecretsDialog as never, props)
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.component('ElDialog', {
    props: ['modelValue'],
    emits: ['update:modelValue', 'closed'],
    setup(p: { modelValue?: boolean }, { slots }: SetupContext) {
      return () =>
        h('div', { class: 'el-dialog', 'data-open': String(!!p.modelValue) }, [
          slots.default?.(),
          slots.footer?.(),
        ])
    },
  })
  app.component('ElButton', {
    props: ['disabled'],
    emits: ['click'],
    setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
      return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
    },
  })
  app.component('ElAlert', { setup: () => () => h('div') })
  app.component('ElTable', { setup: () => () => h('table') })
  app.component('ElTableColumn', { setup: () => () => null })
  app.component('ElCheckbox', { setup: () => () => null })
  app.component('ElForm', { setup: () => () => null })
  app.component('ElFormItem', { setup: () => () => null })
  app.component('ElInput', { setup: () => () => null })
  app.component('ElRadioGroup', { setup: () => () => null })
  app.component('ElRadio', { setup: () => () => null })
  app.component('ElTag', { setup: () => () => null })
  app.directive('loading', {})
  app.mount(root)
  const clickBtn = (label: string) => {
    const btn = all(root).find((n) => n.tag === 'button' && text(n).trim() === label)
    if (!btn) throw new Error(`Button not found: ${label}`)
    ;(btn.props.onClick as () => void)()
  }
  const isOpen = () => all(root).find((n) => String(n.props.class ?? '').includes('el-dialog'))?.props['data-open'] === 'true'
  return { root, app, clickBtn, isOpen }
}

describe('B198: AppSecretsDialog 多实例独立 dockId 不互相覆盖或孤立', () => {
  it('双向场景：关闭或卸载次实例绝不会删除另一实例在托盘中的恢复入口', async () => {
    callMock.mockImplementation(async (args: string[]) => {
      if (args[2] === 'list') return []
      return { path: '', ready: true, exists: false, recipients: [] }
    })

    const instA = mountDialog({ config: '/a/ferry.yaml', target: 'prod-a', apps: ['api'], canRetry: true })
    const instB = mountDialog({ config: '/b/ferry.yaml', target: 'staging-b', apps: ['web'] })

    try {
      await nextTick()
      await nextTick()

      // 场景 1：实例 A（全局提示）先收起到托盘
      instA.clickBtn('暂时收起')
      await nextTick()
      expect(instA.isOpen()).toBe(false)
      expect(dockPrompts.value).toHaveLength(1)
      const dockIdA = dockPrompts.value[0].id

      // 实例 B 打开并收起 -> 生成独立条目，不覆盖实例 A
      instB.clickBtn('暂时收起')
      await nextTick()
      expect(dockPrompts.value).toHaveLength(2)
      const dockIdB = dockPrompts.value[1].id
      expect(dockIdB).not.toBe(dockIdA)

      // 实例 B 点击关闭并卸载 -> 仅移除 B，A 仍留在托盘且可正常恢复
      instB.clickBtn('关闭')
      await nextTick()
      instB.app.unmount()
      await nextTick()

      expect(dockPrompts.value.map((p) => p.id)).toEqual([dockIdA])
      expect(restoreDockPrompt(dockIdA)).toBe(true)
      await nextTick()
      expect(instA.isOpen()).toBe(true)
      expect(dockPrompts.value).toHaveLength(0)

      // 场景 2（反向）：重新挂载 C 并收起，再关闭 A，C 的托盘恢复入口依然完好
      const instC = mountDialog({ config: '/c/ferry.yaml', target: 'qa-c', apps: ['job'] })
      await nextTick()
      instC.clickBtn('暂时收起')
      await nextTick()
      const dockIdC = dockPrompts.value[0].id
      expect(dockIdC).not.toBe(dockIdA)

      instA.clickBtn('关闭')
      await nextTick()
      expect(dockPrompts.value.map((p) => p.id)).toEqual([dockIdC])
      expect(restoreDockPrompt(dockIdC)).toBe(true)
      await nextTick()
      expect(instC.isOpen()).toBe(true)
      instC.app.unmount()
    } finally {
      instA.app.unmount()
    }
  })
})
