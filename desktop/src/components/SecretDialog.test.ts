// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import { clearDockPrompts } from '../pendingPrompts'
import { clearSessionCredential, sessionEnv } from '../ferry'

const callMock = vi.hoisted(() => vi.fn())
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  call: (...args: unknown[]) => callMock(...args),
}))
vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), info: vi.fn(), error: vi.fn() },
}))

const { default: SecretDialog } = await import('./SecretDialog.vue')

afterEach(() => {
  clearDockPrompts()
  clearSessionCredential('FERRY_PASSWORD_DB_TUNNEL')
  vi.clearAllMocks()
})

function mountSecret(props: Record<string, unknown>) {
  const root = node('root')
  const app = renderer.createApp(SecretDialog as never, props)
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.component('ElDialog', {
    props: ['modelValue'],
    setup(p: { modelValue?: boolean }, { slots }: SetupContext) {
      return () => h('div', { class: 'el-dialog', 'data-open': String(!!p.modelValue) }, [slots.default?.(), slots.footer?.()])
    },
  })
  app.component('ElInput', {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    setup(p: { modelValue?: string }, { emit }: SetupContext) {
      return () => h('input', { class: 'el-input', value: p.modelValue ?? '', onInput: (v: string) => emit('update:modelValue', v) })
    },
  })
  app.component('ElCheckbox', {
    props: ['modelValue'],
    setup(_p: Record<string, unknown>, { slots }: SetupContext) {
      return () => h('label', { class: 'el-checkbox' }, slots.default?.())
    },
  })
  app.component('ElButton', {
    props: ['disabled'],
    emits: ['click'],
    setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
      return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
    },
  })
  app.component('ElAlert', {
    props: ['title'],
    setup(p: { title?: string }) {
      return () => h('div', { class: 'el-alert' }, p.title ?? '')
    },
  })
  app.mount(root)
  return { root, app }
}

describe('B199: SecretDialog 缺失 config 时隐藏记住凭据库并安全走会话级密码', () => {
  it('config 为空时不渲染「记住到系统凭据库」，提交仅写入 sessionEnv 而绝不执行 secret set -c ""', async () => {
    const onDone = vi.fn()
    const { root, app } = mountSecret({
      detail: { kind: 'password-required', target: 'db-tunnel', env: 'FERRY_PASSWORD_DB_TUNNEL', prompt: '输入密码' },
      config: '',
      onDone,
    })
    try {
      await nextTick()
      expect(all(root).find((n) => String(n.props.class ?? '').includes('el-checkbox'))).toBeUndefined()
      expect(text(root)).toContain('当前任务未关联配置文件')

      const input = all(root).find((n) => String(n.props.class ?? '').includes('el-input'))!
      ;(input.props.onInput as (v: string) => void)('pw-123')
      await nextTick()

      const submitBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '确定并重试')!
      ;(submitBtn.props.onClick as () => void)()
      await nextTick()

      expect(callMock).not.toHaveBeenCalled()
      expect(sessionEnv.FERRY_PASSWORD_DB_TUNNEL).toBe('pw-123')
      expect(onDone).toHaveBeenCalledTimes(1)
    } finally {
      app.unmount()
    }
  })
})
