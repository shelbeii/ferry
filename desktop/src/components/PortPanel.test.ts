// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, ref, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import type { Task } from '../state'

const { readCallMock, startTaskMock } = vi.hoisted(() => ({
  readCallMock: vi.fn(),
  startTaskMock: vi.fn(),
}))

vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), info: vi.fn(), warning: vi.fn(), error: vi.fn() },
  ElMessageBox: { confirm: vi.fn() },
}))
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  call: vi.fn(),
}))
vi.mock('../readRequests', async (orig) => ({
  ...(await orig<typeof import('../readRequests')>()),
  readCall: (...a: unknown[]) => readCallMock(...a),
}))
vi.mock('../state', async () => {
  const { ref: rf } = await import('vue')
  return {
    secretRequest: rf(null),
    trustRequest: rf(null),
    trustedTick: rf(0),
    startTask: (...a: unknown[]) => startTaskMock(...a),
  }
})
vi.mock('../glass/runtime', () => ({ glass: { enabled: false } }))
vi.mock('../cascade', () => ({ useCascade: () => ({ play: vi.fn() }) }))
vi.mock('../hoverTip', () => ({ useTextHoverTip: () => ({ tip: ref(null), over: vi.fn(), hide: vi.fn() }) }))
vi.mock('./glass/GlassPane.vue', () => ({ default: { render: () => null } }))
vi.mock('./LoadingBlock.vue', () => ({ default: { render: () => h('div') } }))

const { default: PortPanel } = await import('./PortPanel.vue')
const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => {
  vi.clearAllMocks()
})

function makePortReport(active: boolean) {
  return {
    firewall: { kind: 'ufw', active, manage: true, enable: true, disable: true },
    ports: [{ port: 8080, proto: 'tcp', listen: ['*'], firewall: active ? 'blocked' : '' }],
  }
}

describe('B238: PortPanel doEnable/doDisable 使用 captureContext 守卫且 doEnable 清理过期 probes[k]', () => {
  it('开启防火墙后清理旧探测结果，切走目标后任务失败不误刷目标 B 并失效原目标缓存', async () => {
    readCallMock.mockImplementation(async (args: string[]) => {
      if (args[0] === 'port' && args[1] === 'check') {
        return [{ port: 8080, ok: true, ms: 12 }]
      }
      if (args[0] === 'port' && args[1] === 'srv-a') return makePortReport(false)
      return makePortReport(true)
    })

    const targetRef = ref('srv-a')
    const root = node('root')
    const app = renderer.createApp({
      setup() {
        return () => h(PortPanel, { config: '/cfg/b238.yaml', target: targetRef.value, connected: true })
      },
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.config.globalProperties.HOVER_DELAY = 300
    app.component('ElDialog', {
      props: ['modelValue', 'title'],
      emits: ['update:modelValue'],
      setup(p: { modelValue?: boolean; title?: string }, { slots }: SetupContext) {
        return () => (p.modelValue ? h('div', { class: 'el-dialog', 'data-title': p.title }, [slots.default?.(), slots.footer?.()]) : null)
      },
    })
    app.component('ElAlert', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
    app.component('ElInput', { setup: () => () => h('input') })
    app.component('ElCheckboxGroup', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
    app.component('ElCheckbox', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('label', null, slots.default?.()) })
    app.component('ElRadioGroup', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
    app.component('ElRadioButton', { setup: () => () => null })
    app.component('ElTooltip', { inheritAttrs: false, setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => slots.default?.() })
    app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElTable', {
      props: ['data'],
      setup: (p: { data?: unknown[] }, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table' }, (p.data ?? []).map((row) => slots.default?.({ row }))),
    })
    app.component('ElTableColumn', {
      inheritAttrs: false,
      setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table-col' }, slots.default?.({ row: { port: 8080, proto: 'tcp', listen: ['*'], firewall: '' } })),
    })
    app.component('ElButton', {
      props: ['disabled', 'loading'],
      emits: ['click'],
      setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
        return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
      },
    })
    app.mount(root)

    try {
      await flush()
      await nextTick()

      // 1. 先执行「从本机测试」，表格出现「能连上」
      const testBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '从本机测试')!
      ;(testBtn.props.onClick as () => void)()
      await flush()
      await nextTick()
      expect(text(root)).toContain('能连上')

      // 2. 点击「打开防火墙」并在弹窗内确认（doEnable）
      const openEnableBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '打开防火墙')!
      ;(openEnableBtn.props.onClick as () => void)()
      await nextTick()
      const enableDlg = all(root).find((n) => n.props.class === 'el-dialog' && String(n.props['data-title']).includes('的防火墙'))!
      const confirmEnableBtn = all(enableDlg).find((n) => n.tag === 'button' && text(n).trim() === '打开防火墙')!
      ;(confirmEnableBtn.props.onClick as () => void)()
      await nextTick()

      expect(startTaskMock).toHaveBeenCalledTimes(1)
      const onEnableDone = startTaskMock.mock.calls[0][2] as (t: Task) => void
      onEnableDone({ status: 'ok', data: makePortReport(true) } as Task)
      await nextTick()

      // 过期本机探测结果「能连上」已被清理
      expect(text(root)).not.toContain('能连上')

      // 3. 发起「关闭防火墙」（doDisable），期间切换到 srv-b，然后任务失败
      startTaskMock.mockClear()
      const openDisableBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '关闭防火墙')!
      ;(openDisableBtn.props.onClick as () => void)()
      await nextTick()
      const disableDlg = all(root).find((n) => n.props.class === 'el-dialog' && String(n.props['data-title']).includes('的防火墙'))!
      const confirmDisableBtn = all(disableDlg).find((n) => n.tag === 'button' && text(n).trim() === '关闭防火墙')!
      ;(confirmDisableBtn.props.onClick as () => void)()
      await nextTick()
      const onDisableDone = startTaskMock.mock.calls[0][2] as (t: Task) => void

      targetRef.value = 'srv-b'
      await flush()
      await nextTick()
      const readsBeforeFail = readCallMock.mock.calls.length

      // 任务失败时绝不误刷当前目标 srv-b，并删除 srv-a 过期缓存
      onDisableDone({ status: 'error' } as unknown as Task)
      await flush()
      expect(readCallMock.mock.calls.length).toBe(readsBeforeFail)

      // 切回 srv-a 时因缓存已失效，必须重新发起查询
      targetRef.value = 'srv-a'
      await flush()
      expect(readCallMock.mock.calls.length).toBe(readsBeforeFail + 1)
      expect(readCallMock.mock.calls.at(-1)?.[0]).toEqual(['port', 'srv-a', '-c', '/cfg/b238.yaml'])
    } finally {
      app.unmount()
    }
  })
})
