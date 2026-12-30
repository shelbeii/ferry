// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, ref, reactive, type SetupContext } from 'vue'
import { all, node, renderer } from './db/testRenderer'
import type { AiQuestion } from '../ai'

const aiDrawerState = vi.hoisted(() => ({
  lastProps: null as Record<string, unknown> | null,
  emitHandled: null as ((q: AiQuestion) => void) | null,
}))

vi.mock('element-plus', () => ({
  ElMessageBox: { confirm: vi.fn() },
}))
vi.mock('./TerminalView.vue', () => ({ __esModule: true, default: { render: () => h('div', { class: 'term-stub' }) } }))
vi.mock('./FilesDrawer.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./SoftwarePanel.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./SshPanel.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./ServerInfoPanel.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./RuntimePanel.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./glass/GlassButton.vue', () => ({ __esModule: true, default: { render: () => h('button') } }))
vi.mock('./AiDrawer.vue', () => ({
  __esModule: true,
  default: {
    props: ['modelValue', 'config', 'target', 'question', 'plain'],
    emits: ['update:modelValue', 'question-handled', 'status-change'],
    setup(props: Record<string, unknown>, { emit }: SetupContext) {
      aiDrawerState.emitHandled = (q: AiQuestion) => emit('question-handled', q)
      return () => {
        aiDrawerState.lastProps = { ...props }
        return h('div', {
          class: 'ai-drawer-stub',
          'data-open': String(!!props.modelValue),
          'data-question': (props.question as AiQuestion | undefined)?.text ?? '',
        })
      }
    },
  },
}))
vi.mock('../state', async () => {
  const { reactive: r, ref: rf } = await import('vue')
  return {
    aiAskRequest: rf(null),
    connGen: r({}),
    freeNumber: () => 1,
    hangupConnection: vi.fn(),
    newTermTab: (config: string, target: string, title: string, num?: number) => r({ id: 1, config, target, title, state: 'connecting', files: false, num }),
    pageTerminals: r([]),
    resolvedTheme: rf('light'),
  }
})
vi.mock('../tunnels', async (orig) => ({
  ...(await orig<typeof import('../tunnels')>()),
  countServerTunnels: () => ({ saved: 0, active: 0, autoStart: 0 }),
  openTunnelDrawer: vi.fn(),
  resetAutoStartForServer: vi.fn(),
  triggerAutoStartTunnels: vi.fn(),
}))

const { aiAskRequest } = await import('../state')
const { default: ConnectionView } = await import('./ConnectionView.vue')

afterEach(() => {
  aiAskRequest.value = null
  aiDrawerState.lastProps = null
  aiDrawerState.emitHandled = null
  vi.clearAllMocks()
})

describe('B201: ConnectionView 响应 aiAskRequest 打开 AiDrawer 并传递诊断问题', () => {
  it('命中本连接 config + target 时消费 aiAskRequest、展开 AiDrawer 并传给 :question', async () => {
    const conn = reactive({
      name: 'srv-1',
      title: '独立服务器 1',
      host: '10.0.0.9',
      port: 22,
      user: 'root',
      auth: 'key' as const,
      identityFile: '',
      hostKey: '',
    })
    const root = node('root')
    const app = renderer.createApp(ConnectionView as never, {
      conn,
      config: 'C:/Users/me/.ferry/connections.yaml',
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.config.globalProperties.HOVER_DELAY = 300
    app.component('ElTooltip', { inheritAttrs: false, setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => slots.default?.() })
    app.component('ElButton', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('button', null, slots.default?.()) })
    app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElDrawer', { setup: () => () => null })
    app.mount(root)

    try {
      await nextTick()
      // 不匹配其他目标的请求不应消费
      aiAskRequest.value = { config: 'C:/Users/me/.ferry/connections.yaml', target: 'other-srv', text: 'skip' }
      await nextTick()
      expect(aiAskRequest.value).not.toBeNull()

      // 命中本连接的请求（含大小写与反斜杠规范化）
      aiAskRequest.value = { config: 'c:\\Users\\me\\.ferry\\connections.yaml', target: 'srv-1', text: '请排查 redis 失败原因' }
      await nextTick()
      await vi.waitFor(() => {
        const stub = all(root).find((n) => n.props.class === 'ai-drawer-stub')
        expect(stub?.props['data-open']).toBe('true')
        expect(stub?.props['data-question']).toBe('请排查 redis 失败原因')
      })
      expect(aiAskRequest.value).toBeNull()

      // AiDrawer 发出 question-handled 后清空暂存问题
      const q = aiDrawerState.lastProps?.question as AiQuestion
      aiDrawerState.emitHandled?.(q)
      await nextTick()
      const stubAfter = all(root).find((n) => n.props.class === 'ai-drawer-stub')
      expect(stubAfter?.props['data-question']).toBe('')
    } finally {
      app.unmount()
    }
  })
})
