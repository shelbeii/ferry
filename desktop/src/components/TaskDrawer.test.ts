// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, reactive, ref, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import type { Task } from '../state'

const mocks = vi.hoisted(() => ({
  confirm: vi.fn(),
  warning: vi.fn(),
  info: vi.fn(),
  error: vi.fn(),
  success: vi.fn(),
  selectProject: vi.fn(),
}))

const stateMock = vi.hoisted(() => ({
  tasks: [] as Task[],
  projects: [] as Array<{ path: string; name: string }>,
  connections: [] as Array<{ name: string; title: string }>,
  connectionsPath: '',
}))

vi.mock('element-plus', () => ({
  ElMessage: {
    warning: (...a: unknown[]) => mocks.warning(...a),
    info: (...a: unknown[]) => mocks.info(...a),
    error: (...a: unknown[]) => mocks.error(...a),
    success: (...a: unknown[]) => mocks.success(...a),
  },
  ElMessageBox: { confirm: (...a: unknown[]) => mocks.confirm(...a) },
  ElRadio: { render: () => null },
  ElRadioGroup: { render: () => null },
}))

vi.mock('../state', async (orig) => {
  const actual = await orig<typeof import('../state')>()
  return {
    ...actual,
    tasks: reactive(stateMock.tasks),
    taskHistoryWarning: ref(''),
    drawerOpen: ref(true),
    selectedTaskId: ref<number | null>(null),
    aiAskRequest: ref(null),
    currentPath: ref('/proj/ferry.yaml'),
    projects: ref(stateMock.projects),
    connections: ref(stateMock.connections),
    connectionsPath: ref(stateMock.connectionsPath),
    selectProject: async (p: string) => {
      mocks.selectProject(p)
      ;(await import('../state')).currentPath.value = p
    },
    loadTaskDetail: vi.fn(async () => true),
    reconcileInstallTask: vi.fn(),
    removeTasks: vi.fn(),
    askFixParents: vi.fn(),
    askPkgChanges: vi.fn(),
  }
})

const state = await import('../state')
const { default: TaskDrawer } = await import('./TaskDrawer.vue')

beforeEach(() => {
  state.tasks.splice(0)
  state.projects.value = [{ path: 'D:/work/mall/ferry.yaml', name: 'mall' }]
  state.connections.value = [{ name: 'srv-conn-1', title: '独立服务器 1' } as never]
  state.connectionsPath.value = 'C:/Users/me/.ferry/connections.yaml'
  state.currentPath.value = 'D:/work/mall/ferry.yaml'
  state.aiAskRequest.value = null
  state.drawerOpen.value = true
  state.selectedTaskId.value = null
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => { cb(0); return 1 })
  vi.stubGlobal('cancelAnimationFrame', vi.fn())
  vi.stubGlobal('document', { hidden: false })
  vi.stubGlobal('window', {
    setInterval: vi.fn(() => 0),
    clearInterval: vi.fn(),
  })
})

afterEach(() => {
  vi.clearAllMocks()
  vi.unstubAllGlobals()
})

function mountTaskDrawer() {
  const root = node('root')
  const app = renderer.createApp(TaskDrawer as never)
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.config.globalProperties.HOVER_DELAY = 300
  app.component('ElDrawer', {
    props: ['modelValue'],
    setup(_p: Record<string, unknown>, { slots }: SetupContext) {
      return () => h('div', { class: 'el-drawer' }, slots.default?.())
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
    setup(p: { title?: string }, { slots }: SetupContext) {
      return () => h('div', { class: 'el-alert' }, [p.title ?? '', slots.default?.()])
    },
  })
  app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElInput', { setup: () => () => h('input') })
  app.component('ElSelect', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
  app.component('ElOption', { setup: () => () => null })
  app.component('ElEmpty', { setup: () => () => h('div') })
  app.component('ElTooltip', { inheritAttrs: false, setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => slots.default?.() })
  app.component('ElProgress', { setup: () => () => h('div', { class: 'el-progress' }) })
  app.component('ElTable', { setup: () => () => h('table') })
  app.component('ElTableColumn', { setup: () => () => null })
  app.mount(root)
  const findBtn = (label: string) => all(root).find((n) => n.tag === 'button' && text(n).trim() === label)
  return { root, app, findBtn }
}

describe('TaskDrawer B201 / B202 / B203 regressions', () => {
  it('B201: 独立连接失败任务点「让 AI 看看」切换到 conn:<name>；已移除项目警告中止且绝不污染 currentPath', async () => {
    mocks.confirm.mockResolvedValue('confirm')
    state.tasks.push(
      reactive<Task>({
        id: 1,
        hid: 't-conn-1',
        title: '在 srv-conn-1 上安装 redis',
        status: 'failed',
        error: '启动失败',
        config: 'C:/Users/me/.ferry/connections.yaml',
        target: 'srv-conn-1',
        lines: [{ kind: 'error', msg: 'systemd start failed' }],
        startedAt: Date.now(),
        endedAt: Date.now(),
        lastAt: Date.now(),
      }) as Task,
      reactive<Task>({
        id: 2,
        hid: 't-removed-1',
        title: '部署已删项目',
        status: 'failed',
        error: '部署失败',
        config: 'D:/deleted-proj/ferry.yaml',
        target: 'prod',
        lines: [{ kind: 'error', msg: 'failed' }],
        startedAt: Date.now() - 1000,
        endedAt: Date.now() - 1000,
        lastAt: Date.now() - 1000,
      }) as Task,
    )
    state.selectedTaskId.value = 1

    const { app, findBtn } = mountTaskDrawer()
    try {
      await nextTick()
      ;(findBtn('让 AI 看看为什么失败')!.props.onClick as () => void)()
      await vi.waitFor(() => expect(mocks.selectProject).toHaveBeenCalledWith('conn:srv-conn-1'))
      expect(state.currentPath.value).toBe('conn:srv-conn-1')
      expect(state.aiAskRequest.value).toMatchObject({
        config: 'C:/Users/me/.ferry/connections.yaml',
        target: 'srv-conn-1',
      })
      expect(state.drawerOpen.value).toBe(false)

      // 切换到已移除项目的历史失败任务：应弹出 warning 并中止，不改变 currentPath 也不写入 aiAskRequest
      mocks.selectProject.mockClear()
      state.aiAskRequest.value = null
      state.drawerOpen.value = true
      state.selectedTaskId.value = 2
      await nextTick()
      ;(findBtn('让 AI 看看为什么失败')!.props.onClick as () => void)()
      await nextTick()

      expect(mocks.warning).toHaveBeenCalledWith(expect.stringContaining('已从工作台列表移除'))
      expect(mocks.selectProject).not.toHaveBeenCalled()
      expect(state.currentPath.value).toBe('conn:srv-conn-1')
      expect(state.aiAskRequest.value).toBeNull()
    } finally {
      app.unmount()
    }
  })

  it('B202: 进行中的 db native-run 百分比进度渲染为 63% 而非 63 B / 100 B', async () => {
    state.tasks.push(
      reactive<Task>({
        id: 10,
        hid: 't-native-1',
        title: '服务器端迁移数据库 · src / orders → dst / orders',
        operation: 'db native-run',
        status: 'running',
        progress: { label: 'pg_basebackup', done: 63, total: 100, speed: 4, eta: 9 },
        lines: [],
        startedAt: Date.now(),
        lastAt: Date.now(),
      }) as Task,
    )
    state.selectedTaskId.value = 10

    const { root, app } = mountTaskDrawer()
    try {
      await nextTick()
      const rendered = text(root)
      expect(rendered).toContain('pg_basebackup · 63%')
      expect(rendered).not.toContain('63 B / 100 B')
    } finally {
      app.unmount()
    }
  })

  it('B203: >160 行折行日志向上滚动时渲染非空行，且容器收缩截断 scrollTop 时不会弹回 followOutput=true', async () => {
    const lines = Array.from({ length: 200 }, (_, i) => ({
      kind: 'build',
      msg: `line-${i} ${'x'.repeat(120)}`,
    }))
    state.tasks.push(
      reactive<Task>({
        id: 20,
        hid: 't-log-200',
        title: '构建大日志',
        status: 'ok',
        lines,
        received: lines.length,
        startedAt: Date.now(),
        endedAt: Date.now(),
        lastAt: Date.now(),
      }) as Task,
    )
    state.selectedTaskId.value = 20

    const { root, app } = mountTaskDrawer()
    try {
      await nextTick()
      const logEl = all(root).find((n) => String(n.props.class ?? '').includes('log mono'))! as unknown as {
        scrollHeight: number
        clientHeight: number
        clientWidth: number
        scrollTop: number
        querySelectorAll: () => unknown[]
        props: Record<string, unknown>
      }
      logEl.clientHeight = 360
      logEl.clientWidth = 600
      logEl.scrollHeight = 6026
      logEl.scrollTop = 5606 // 向上滚动 60px（距底 60 >= 48）
      logEl.querySelectorAll = () => []

      const triggerScroll = () => (logEl.props.onScrollPassive as () => void)()

      triggerScroll()
      await nextTick()

      // 此时已暂停跟随且日志区绝不空屏
      expect(text(root)).toContain('已暂停滚动 · 回到最新')
      const renderedRows = all(root).filter((n) => n.props['data-log-uid'] !== undefined)
      expect(renderedRows.length).toBeGreaterThan(20)

      // 模拟容器高度收缩导致浏览器把 scrollTop 截断到新底部（scrollTop 变小而非用户向下滚）
      logEl.scrollHeight = 4992
      logEl.scrollTop = 4632
      triggerScroll()
      await nextTick()

      // 必须仍保持暂停滚动，绝不弹回「跟随最新输出」
      expect(text(root)).toContain('已暂停滚动 · 回到最新')

      // 用户真正主动向下滚到底部时，才恢复跟尾模式
      logEl.scrollTop = 4632
      logEl.scrollHeight = 4992
      logEl.scrollTop = 4635
      triggerScroll()
      await nextTick()
      expect(text(root)).toContain('跟随最新输出')
    } finally {
      app.unmount()
    }
  })

  it('流式日志高频刷新且 rAF 延迟未触发时，用户首次向上滚动立即暂停跟尾且后续新日志不会拉回底部', async () => {
    // 模拟真实浏览器的异步 deferred rAF（而非同步立即执行）
    let rafId = 0
    const pendingRaf = new Map<number, FrameRequestCallback>()
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
      const id = ++rafId
      pendingRaf.set(id, cb)
      return id
    })
    vi.stubGlobal('cancelAnimationFrame', (id: number) => {
      pendingRaf.delete(id)
    })
    const flushRafs = () => {
      const cbs = [...pendingRaf.values()]
      pendingRaf.clear()
      for (const cb of cbs) cb(16)
    }

    const task = reactive<Task>({
      id: 30,
      hid: 't-stream-scroll',
      title: '流式部署日志',
      status: 'running',
      lines: Array.from({ length: 40 }, (_, i) => ({ kind: 'info', msg: `init-${i}` })),
      received: 40,
      startedAt: Date.now(),
      lastAt: Date.now(),
    }) as Task
    state.tasks.push(task)
    state.selectedTaskId.value = 30

    const { root, app } = mountTaskDrawer()
    try {
      await nextTick()
      await nextTick()
      const logEl = all(root).find((n) => String(n.props.class ?? '').includes('log mono'))! as unknown as {
        scrollHeight: number
        clientHeight: number
        clientWidth: number
        scrollTop: number
        querySelectorAll: () => unknown[]
        props: Record<string, unknown>
      }
      logEl.clientHeight = 360
      logEl.clientWidth = 600
      logEl.scrollHeight = 1200
      logEl.querySelectorAll = () => []
      // 模拟真实浏览器对 scrollTop 的 [0, scrollHeight - clientHeight] 钳位行为
      let rawScrollTop = 0
      Object.defineProperty(logEl, 'scrollTop', {
        configurable: true,
        get: () => rawScrollTop,
        set: (v: number) => {
          const maxTop = Math.max(0, logEl.scrollHeight - logEl.clientHeight)
          rawScrollTop = Math.max(0, Math.min(v, maxTop))
        },
      })
      const triggerScroll = () => (logEl.props.onScrollPassive as () => void)()
      const flushWatch = async () => {
        await nextTick()
        await nextTick()
      }

      // 1) 新日志批次到达 -> setLogScrollTop 将 scrollTop 推到新底部 860，并挂起 deferred rAF
      logEl.scrollHeight = 1220
      task.lines.push({ kind: 'info', msg: 'batch-1' })
      task.received = task.lines.length
      await flushWatch()
      expect(logEl.scrollTop).toBe(860)
      expect(pendingRaf.size).toBe(1)

      // 2) 在 deferred rAF 尚未触发前，浏览器若先回发本次程序滚动事件（±2px 内）应被吞掉且清除守卫
      triggerScroll()
      await nextTick()
      expect(text(root)).toContain('跟随最新输出')
      expect(pendingRaf.size).toBe(0)

      // 3) 下一批流式日志立刻到来，scrollTop 推到 940，deferred rAF 仍未触发
      logEl.scrollHeight = 1300
      task.lines.push({ kind: 'step', msg: 'batch-2' })
      task.received = task.lines.length
      await flushWatch()
      expect(logEl.scrollTop).toBe(940)
      expect(pendingRaf.size).toBe(1)

      // 4) 就在这个 rAF 窗口内，用户首次向上滚轮 140px（scrollTop -> 800，距底 140 >= 48）
      logEl.scrollTop = 800
      triggerScroll()
      await nextTick()

      // 首次上滚必须立刻翻转 followOutput=false，绝不被 adjustingLogScroll 吞掉
      expect(text(root)).toContain('已暂停滚动 · 回到最新')

      // 5) 随后新日志持续刷入，绝不能把用户视角强行拉回底部
      logEl.scrollHeight = 1500
      task.lines.push({ kind: 'info', msg: 'batch-3' })
      task.received = task.lines.length
      await flushWatch()
      expect(logEl.scrollTop).toBe(800)
      expect(text(root)).toContain('已暂停滚动 · 回到最新')

      // 6) 若当前 scrollTop 未变化（例如短日志或高度未变），setLogScrollTop 不应误挂 rAF 守卫
      flushRafs()
      expect(pendingRaf.size).toBe(0)
      logEl.scrollHeight = 1500
      logEl.scrollTop = 1140 // 用户主动滑回底部恢复跟尾
      triggerScroll()
      await nextTick()
      flushRafs()
      expect(text(root)).toContain('跟随最新输出')
      expect(pendingRaf.size).toBe(0)

      // 高度未增（scrollTop 仍为 1140 不变）时收到事件不应重挂 adjustClearRaf
      task.lines.push({ kind: 'info', msg: 'batch-same-height' })
      task.received = task.lines.length
      await flushWatch()
      expect(logEl.scrollTop).toBe(1140)
      expect(pendingRaf.size).toBe(0)
    } finally {
      app.unmount()
    }
  })
})
