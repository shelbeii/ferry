// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer } from './components/db/testRenderer'

const mocks = vi.hoisted(() => ({
  warning: vi.fn(),
  loadProjects: vi.fn(),
  loadConnections: vi.fn(),
  selectProject: vi.fn(),
}))

vi.mock('element-plus', () => ({
  ElMessage: { warning: (...a: unknown[]) => mocks.warning(...a), success: vi.fn(), error: vi.fn() },
  ElMessageBox: { confirm: vi.fn(), alert: vi.fn() },
}))
vi.mock('@tauri-apps/plugin-dialog', () => ({ ask: vi.fn() }))
vi.mock('@tauri-apps/api/window', () => ({ getCurrentWindow: vi.fn() }))
vi.mock('./platform', () => ({ isTauri: false, pickConfig: vi.fn(), pickSaveFile: vi.fn() }))
vi.mock('./ferry', async (orig) => ({ ...(await orig<typeof import('./ferry')>()), call: vi.fn() }))
vi.mock('./db', async () => {
  const { ref } = await import('vue')
  return { dbOpen: ref(false), dbRequest: ref(null) }
})
vi.mock('./dbQueryHistory', () => ({ sweepQueryHistory: vi.fn() }))
vi.mock('./speedtest', async () => {
  const { ref } = await import('vue')
  return { activeSpeedTarget: ref(null), speedTestDialog: ref(null) }
})
vi.mock('./tunnels', async () => {
  const { ref } = await import('vue')
  return {
    initTunnels: vi.fn(),
    openTunnelDrawer: vi.fn(),
    refreshSavedTunnels: vi.fn(),
    resetAutoStartForServer: vi.fn(),
    runningTunnelCount: ref(0),
    tunnelDrawerOpen: ref(false),
  }
})
vi.mock('./update', async () => {
  const { reactive } = await import('vue')
  return { openUpdateDialog: vi.fn(), startAutoCheck: vi.fn(), updater: reactive({ info: undefined, mismatch: undefined, dialog: false }) }
})
vi.mock('./glass/runtime', () => ({ notifyLayoutChanged: vi.fn() }))
vi.mock('./components/ProjectScene.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/FerryLogo.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/PendingPromptDock.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/ContinueDialog.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/McpApprovals.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/TunnelDrawer.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/CommandPalette.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/OverviewView.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/ProjectView.vue', () => ({ __esModule: true, default: { render: () => null } }))
vi.mock('./components/TrustDialog.vue', () => ({
  __esModule: true,
  default: {
    props: ['config', 'target'],
    setup(p: { config: string; target: string }) {
      return () => h('div', { class: 'trust-dialog-stub', 'data-config': p.config, 'data-target': p.target })
    },
  },
}))
vi.mock('./components/SELinuxDialog.vue', () => ({
  __esModule: true,
  default: {
    props: ['config', 'target'],
    setup(p: { config: string; target: string }) {
      return () => h('div', { class: 'selinux-dialog-stub', 'data-config': p.config, 'data-target': p.target })
    },
  },
}))
vi.mock('./state', async (orig) => {
  const actual = await orig<typeof import('./state')>()
  return {
    ...actual,
    loadProjects: () => mocks.loadProjects(),
    loadConnections: () => mocks.loadConnections(),
    loadTaskHistory: vi.fn(async () => {}),
    selectProject: async (p: string) => {
      mocks.selectProject(p)
      actual.currentPath.value = p
    },
  }
})

const state = await import('./state')
const { default: App } = await import('./App.vue')

beforeEach(() => {
  state.projects.value = []
  state.connections.value = []
  state.currentPath.value = '__overview__'
  while (state.trustRequest.value) state.trustRequest.value = null
  while (state.selinuxRequest.value) state.selinuxRequest.value = null
  mocks.loadProjects.mockResolvedValue(undefined)
  mocks.loadConnections.mockResolvedValue(undefined)
  vi.stubGlobal('window', {
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    setInterval: vi.fn(() => 0),
    clearInterval: vi.fn(),
  })
})

afterEach(() => {
  while (state.trustRequest.value) state.trustRequest.value = null
  while (state.selinuxRequest.value) state.selinuxRequest.value = null
  vi.clearAllMocks()
  vi.unstubAllGlobals()
})

function mountApp() {
  const root = node('root')
  const app = renderer.createApp(App as never)
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.config.globalProperties.HOVER_DELAY = 300
  const passthrough = { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) }
  for (const name of ['ElContainer', 'ElMain', 'ElTooltip', 'ElDropdown', 'ElDropdownMenu', 'ElDropdownItem', 'ElBadge', 'ElIcon', 'ElInput', 'ElEmpty', 'ElButton', 'ElDialog', 'ElAlert']) {
    app.component(name, passthrough)
  }
  app.mount(root)
  return { root, app }
}

describe('App.vue B199 防队列死锁 & B201 启动坏路径自愈', () => {
  it('B199: current 为空时无 config/target 的 trustRequest 与 selinuxRequest 自动出队，不阻塞后续有效请求', async () => {
    const cancelBroken = vi.fn()
    const { root, app } = mountApp()
    try {
      await nextTick()
      // 先压入一条缺失 config 与 target 的损坏 trustRequest，再压入一条有效请求
      state.trustRequest.value = { target: '', config: undefined, cancel: cancelBroken }
      state.trustRequest.value = { target: 'valid-host', config: '/valid/ferry.yaml' }
      await nextTick()
      await nextTick()

      // 损坏队首被自动清理并触发 cancel，后续有效请求立即挂载
      expect(cancelBroken).toHaveBeenCalledTimes(1)
      expect(state.trustRequest.value).toMatchObject({ target: 'valid-host', config: '/valid/ferry.yaml' })
      await vi.waitFor(() => {
        const stub = all(root).find((n) => n.props.class === 'trust-dialog-stub')
        expect(stub?.props['data-target']).toBe('valid-host')
        expect(stub?.props['data-config']).toBe('/valid/ferry.yaml')
      })

      // 同理验证 selinuxRequest
      state.selinuxRequest.value = { target: '', config: '' }
      state.selinuxRequest.value = { target: 'prod-se', config: '/valid/ferry.yaml' }
      await nextTick()
      await nextTick()
      expect(state.selinuxRequest.value).toMatchObject({ target: 'prod-se', config: '/valid/ferry.yaml' })
      await vi.waitFor(() => {
        const stub = all(root).find((n) => n.props.class === 'selinux-dialog-stub')
        expect(stub?.props['data-target']).toBe('prod-se')
      })
    } finally {
      app.unmount()
    }
  })

  it('B201: 启动时若 settings 持久化了损坏的 currentPath（如 connections.yaml），自动回退到有效项目', async () => {
    mocks.loadProjects.mockImplementation(async () => {
      state.projects.value = [{ path: 'D:/work/mall/ferry.yaml', name: 'mall' }]
      state.currentPath.value = 'C:/Users/me/.ferry/connections.yaml'
    })
    const { app } = mountApp()
    try {
      await vi.waitFor(() => expect(mocks.selectProject).toHaveBeenCalledWith('D:/work/mall/ferry.yaml'))
      expect(state.currentPath.value).toBe('D:/work/mall/ferry.yaml')
    } finally {
      app.unmount()
    }
  })
})
