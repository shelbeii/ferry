// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, reactive, ref, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import type { AppSettings } from '../ferry'

const { callMock } = vi.hoisted(() => ({
  callMock: vi.fn(),
}))

vi.mock('element-plus', () => ({
  ElMessage: { warning: vi.fn(), success: vi.fn(), error: vi.fn() },
  ElMessageBox: { confirm: vi.fn() },
}))
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  call: (...a: unknown[]) => callMock(...a),
}))
vi.mock('../state', async () => {
  const { ref: rf } = await import('vue')
  return { projects: rf([]) }
})
vi.mock('./glass/GlassSwitch.vue', () => ({ default: { render: () => h('div') } }))
vi.mock('./glass/GlassToggle.vue', () => ({ default: { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) } }))
vi.mock('./glass/GlassButton.vue', () => ({
  default: {
    props: ['loading'],
    emits: ['click'],
    setup(_p: Record<string, unknown>, { slots, emit }: SetupContext) {
      return () => h('button', { type: 'button', onClick: (e: unknown) => emit('click', e) }, slots.default?.())
    },
  },
}))

const { default: NotifyChannels } = await import('./NotifyChannels.vue')
const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => {
  vi.clearAllMocks()
})

describe('B237: NotifyChannels 隔离编辑弹窗加签密钥删除草稿，点取消不污染 pendingDeletes', () => {
  it('点删除后点取消保留凭据，点删除后点确定才提交删除，填新密钥再确定则提交新值', async () => {
    callMock.mockImplementation(async (args: string[]) => {
      if (args[0] === 'notify' && args[1] === 'list') {
        return {
          channels: [{ id: 'n1', name: '告警群', kind: 'dingtalk', url: true, sign: true }],
          env: 0,
        }
      }
      return {}
    })

    const notify = reactive<AppSettings['notify']>({
      channels: [{ id: 'n1', name: '告警群', kind: 'dingtalk', on: [], scope: [], productionOnly: false, off: false }],
    })
    const compRef = ref<{ getSecretChanges: () => unknown[] }>()
    const root = node('root')
    const app = renderer.createApp({
      setup() {
        return () => h(NotifyChannels, { ref: compRef, notify })
      },
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElDialog', {
      props: ['modelValue'],
      emits: ['update:modelValue'],
      setup(p: { modelValue?: boolean }, { slots }: SetupContext) {
        return () => (p.modelValue ? h('div', { class: 'el-dialog' }, [slots.default?.(), slots.footer?.()]) : null)
      },
    })
    app.component('ElForm', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('form', null, slots.default?.()) })
    app.component('ElFormItem', {
      props: ['label'],
      setup(p: { label?: string }, { slots }: SetupContext) {
        return () => h('div', { class: 'form-item', 'data-label': p.label }, slots.default?.())
      },
    })
    app.component('ElInput', {
      props: ['modelValue', 'placeholder'],
      emits: ['update:modelValue'],
      setup(p: Record<string, unknown>, { emit }: SetupContext) {
        return () => h('input', { value: p.modelValue, placeholder: p.placeholder, onInput: (v: string) => emit('update:modelValue', v) })
      },
    })
    app.component('ElRadioGroup', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
    app.component('ElRadioButton', { setup: () => () => null })
    app.component('ElSelect', { setup: () => () => h('select') })
    app.component('ElOption', { setup: () => () => null })
    app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElButton', {
      emits: ['click'],
      setup(_p: Record<string, unknown>, { slots, emit }: SetupContext) {
        return () => h('button', { type: 'button', onClick: (e: unknown) => emit('click', e) }, slots.default?.())
      },
    })
    app.mount(root)

    try {
      await flush()
      await nextTick()

      const findBtn = (scope: ReturnType<typeof node>, label: string) =>
        all(scope).find((n) => n.tag === 'button' && text(n).trim() === label)
      const dlg = () => all(root).find((n) => n.props.class === 'el-dialog')!
      const signItem = () => all(dlg()).find((n) => n.props['data-label'] === '加签密钥')!

      // 1. 打开编辑，点击加签密钥旁的「删除」
      ;(findBtn(root, '编辑')!.props.onClick as () => void)()
      await nextTick()
      expect(findBtn(signItem(), '删除')).toBeDefined()
      ;(findBtn(signItem(), '删除')!.props.onClick as () => void)()
      await nextTick()

      // 草稿内已隐藏删除按钮，但共享 pendingDeletes 未被修改
      expect(findBtn(signItem(), '删除')).toBeUndefined()
      expect(compRef.value!.getSecretChanges()).toEqual([])

      // 在弹窗里点「发一条测试消息」按无加签密钥测试
      callMock.mockClear()
      ;(findBtn(dlg(), '发一条测试消息')!.props.onClick as () => void)()
      await flush()
      expect(callMock).toHaveBeenCalledWith(['notify', 'test', 'n1'], expect.objectContaining({ FERRY_NOTIFY_TEST_NO_SIGN: '1' }))

      // 2. 点「取消」：凭据完全保留，getSecretChanges 为空
      ;(findBtn(dlg(), '取消')!.props.onClick as () => void)()
      await nextTick()
      expect(compRef.value!.getSecretChanges()).toEqual([])

      // 3. 重新打开编辑：加签密钥仍然显示已保存且存在「删除」按钮
      ;(findBtn(root, '编辑')!.props.onClick as () => void)()
      await nextTick()
      expect(findBtn(signItem(), '删除')).toBeDefined()

      // 4. 删除后点「确定」：才正式提交删除到 pendingDeletes
      ;(findBtn(signItem(), '删除')!.props.onClick as () => void)()
      await nextTick()
      ;(findBtn(dlg(), '确定')!.props.onClick as () => void)()
      await nextTick()
      expect(compRef.value!.getSecretChanges()).toEqual([{ kind: 'notify-sign', id: 'n1', remove: true }])

      // 5. 再次打开并输入新密钥后点「确定」：覆盖为新密钥而非删除
      ;(findBtn(root, '编辑')!.props.onClick as () => void)()
      await nextTick()
      const signInput = all(signItem()).find((n) => n.tag === 'input')!
      ;(signInput.props.onInput as (v: string) => void)('SEC-new-key')
      await nextTick()
      ;(findBtn(dlg(), '确定')!.props.onClick as () => void)()
      await nextTick()
      expect(compRef.value!.getSecretChanges()).toEqual([{ kind: 'notify-sign', id: 'n1', value: 'SEC-new-key' }])
    } finally {
      app.unmount()
    }
  })
})
