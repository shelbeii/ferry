// @vitest-environment vue-client
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { h, KeepAlive, nextTick, ref } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import { coverageLabel, forgetCoverage } from '../projectCoverage'

// 保留真实的 KeepAlive、模板、读取去重及项目统计，仅替代命令行和无关的子面板。
const bridge = vi.hoisted(() => ({ read: vi.fn(), kill: vi.fn(), success: vi.fn() }))
vi.mock('../ferry', async orig => ({
  ...await orig<typeof import('../ferry')>(),
  ferry: (args: string[]) => ({ done: bridge.read(args), kill: async () => { bridge.kill(args) } }),
}))
vi.mock('../state', async () => {
  const { ref, reactive } = await import('vue')
  return {
    projectSummary: reactive({}), projectTraits: {}, tasks: [], trustedTick: ref(0), configWritten: ref(),
    aiAskRequest: ref(), deployReviewRequest: ref(), secretRequest: ref(), localRequest: ref(),
    appSettings: ref({ connect: { statusMinutes: 1 } }),
  }
})
vi.mock('../platform', () => ({ readConfig: async () => '' }))
vi.mock('../speedtest', async () => ({ activeSpeedTarget: (await import('vue')).ref() }))
vi.mock('../glass/runtime', () => ({ glass: { enabled: false } }))
vi.mock('../ui', () => ({}))
vi.mock('element-plus', () => ({ ElMessage: { success: bridge.success, error: vi.fn() } }))
vi.mock('./glass/GlassButton.vue', () => ({ default: { render: () => h('button') } }))
vi.mock('./glass/GlassPane.vue', () => ({ default: { render: () => null } }))
vi.mock('./glass/GlassTabs.vue', () => ({ default: { render: () => null } }))
vi.mock('./RowActions.vue', () => ({ default: { render: () => null } }))
vi.mock('./SpeedTestCard.vue', () => ({ __esModule: true, default: { render: () => null } }))

const { default: ProjectView } = await import('./ProjectView.vue')
const { projectSummary, appSettings, trustedTick, configWritten } = await import('../state')
const project = { name: 'demo', path: '/demo/ferry.yaml' }
const rows = (host: string) => Array.from({ length: 6 }, (_, i) => ({
  name: host + '-app' + i, type: 'java', active: 'active', unit: 'app' + i + '.service', releases: 1,
}))
const ok = (data: unknown) => ({ ok: true, data })
const fail = { ok: false, error: '模拟读取失败' }
type Reply = ReturnType<typeof ok> | typeof fail
const scenario = () => ({
  poolMs: 20, statusMs: 400, inspectMs: 1, inspectError: false,
  targets: Array.from({ length: 8 }, (_, i) => ({ name: 'h' + i, host: 'server' + i, user: 'demo', port: 22 })),
  status: (host: string): Reply => ok(rows(host)),
})
let plan: ReturnType<typeof scenario>
let unmount: () => void
const advance = async (ms: number) => { await vi.advanceTimersByTimeAsync(ms); await nextTick() }
const summary = () => projectSummary[project.path]
const reads = () => bridge.read.mock.calls.map(([args]) => args as string[]).filter(a => a[0] === 'status')
beforeEach(() => {
  vi.useFakeTimers()
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('document', { hidden: false, addEventListener() {}, removeEventListener() {} })
  plan = scenario()
  appSettings.value!.connect.statusMinutes = 1
  bridge.read.mockImplementation(([cmd, host]: string[]) => {
    const reply = cmd === 'inspect' ? (plan.inspectError ? fail : ok({ project: project.name, targets: plan.targets, apps: rows('h0') }))
      : cmd === 'pool' ? ok(plan.targets.map(t => ({ target: t.name, connected: true, agentReady: true })))
      : plan.status(host)
    const ms = cmd === 'inspect' ? plan.inspectMs : cmd === 'pool' ? plan.poolMs : plan.statusMs
    return new Promise(resolve => setTimeout(() => resolve(reply), ms))
  })
})
afterEach(() => {
  unmount?.()
  forgetCoverage(project.path)
  delete projectSummary[project.path]
  vi.clearAllMocks()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

function mountProject() {
  const root = node('root')
  const visible = ref(true)
  const app = renderer.createApp({ render: () => h(KeepAlive, null, {
    default: () => visible.value ? h(ProjectView, { project }) : null,
  }) })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.config.globalProperties.HOVER_DELAY = 300
  app.component('el-table', {
    methods: { clearSelection() {}, toggleRowSelection() {} },
    render: () => h('table'),
  })
  app.mount(root)
  unmount = () => app.unmount()
  const find = (key: string, value: string) => all(root).find(n => n.props[key] === value)
  const click = (label: string) => { (find('aria-label', label)!.props.onClick as () => void)() }
  return {
    root, visible, find, click,
    cards: () => all(root).filter(n => n.tag === 'article').map(text),
    empty: () => all(root).find(n => n.tag === 'el-empty')?.props.description,
    table: () => all(root).find(n => n.tag === 'table'),
    error: () => find('class', 'status-err'),
    select: (host: string) => (find('class', 'target-pick')!.props.onCommand as (name: string) => void)(host),
    list: () => (find('aria-label', '显示方式')!.props['onUpdate:modelValue'] as (v: string) => void)('list'),
  }
}

it.each([
  ['连接信息先到', 20, 400, 1],
  ['应用状态先到', 250, 40, 1],
  ['自动刷新关闭', 20, 400, -1],
  ['连接探测超过 800 毫秒', 1200, 920, 1],
  ['状态跨过首个轮询周期', 20, 12_000, 1],
] as const)('冷启动只读一次，首轮显示 6 个应用和 1/8 台统计 · %s', async (_, poolMs, statusMs, minutes) => {
  Object.assign(plan, { poolMs, statusMs })
  appSettings.value!.connect.statusMinutes = minutes
  const view = mountProject()
  await advance(30)
  expect(view.find('class', 'loading-block status-loading')).toBeDefined()
  expect(view.empty()).toBeUndefined()
  expect(coverageLabel(summary())).toBe('共 8 台 · 尚未取得状态')
  await advance(Math.max(poolMs, statusMs))
  expect(view.cards()).toHaveLength(6)
  expect(text(view.root)).toContain('状态刚刚读取')
  expect(summary()).toMatchObject({ checked: 1, expected: 8, up: 6, total: 6, failed: 0 })
  expect(coverageLabel(summary())).toBe('已查 1/8 台 · 6/6 运行中')
  await advance(minutes === -1 ? 120_000 : 11_000)
  expect(reads()).toEqual([['status', 'h0', '-c', project.path]])
})

it.each(['inspect', 'status', 'leave'])('整页刷新超时登记失败，离开页面取消不计入失败 · %s', async stage => {
  appSettings.value!.connect.statusMinutes = -1
  const view = mountProject()
  await advance(800)
  expect(summary()).toMatchObject({ checked: 1, failed: 0 })
  if (stage === 'inspect') plan.inspectMs = 80_000
  else plan.statusMs = 80_000
  view.click('刷新')
  await advance(200)
  if (stage === 'leave') view.visible.value = false
  await advance(81_000)
  expect(summary()).toMatchObject(stage === 'leave' ? { checked: 1, failed: 0 } : { checked: 0, failed: 1 })
  if (stage === 'leave') return
  plan.inspectMs = plan.statusMs = 10
  view.click('刷新')
  await advance(800)
  expect(summary()).toMatchObject({ checked: 1, failed: 0, up: 6 })
})

it('并发触发同一目标读取，复用请求且接受唯一的返回结果', async () => {
  const view = mountProject()
  await advance(100)
  trustedTick.value++
  await advance(400)
  expect(reads()).toHaveLength(1)
  expect(view.cards()).toHaveLength(6)
  expect(summary().checked).toBe(1)
})

it('配置临时不可读后恢复，保留的卡片不能阻止重新获取统计', async () => {
  const view = mountProject()
  await advance(500)
  plan.inspectError = true
  configWritten.value = { config: project.path, at: Date.now() }
  await advance(50)
  expect(text(view.root)).toContain('模拟读取失败')
  expect(view.cards()).toHaveLength(6)
  expect(summary()).toBeUndefined()
  plan.inspectError = false
  plan.status = () => ok(rows('restored'))
  configWritten.value = { config: project.path, at: Date.now() }
  await advance(500)
  expect(view.cards()[0]).toContain('restored-app0')
  expect(summary()).toMatchObject({ checked: 1, total: 6 })
  expect(reads()).toHaveLength(2)
})

it('首次配置读取失败后允许直接重试，恢复后只读一次应用状态', async () => {
  plan.inspectError = true
  const view = mountProject()
  await advance(20)
  expect(text(view.root)).toContain('模拟读取失败')
  expect(view.empty()).toBeUndefined()
  expect(reads()).toHaveLength(0)
  plan.inspectError = false
  view.click('刷新')
  await advance(500)
  expect(view.cards()).toHaveLength(6)
  expect(reads()).toHaveLength(1)
})

it('尚未收到有效结果时不显示空应用，也不为失效的刷新提示成功', async () => {
  const view = mountProject()
  await advance(100)
  view.click('刷新应用状态')
  await advance(100)
  forgetCoverage(project.path)
  await advance(500)
  expect(view.empty()).toBe('尚未读取应用状态')
  expect(view.cards()).toHaveLength(0)
  expect(bridge.success).not.toHaveBeenCalled()
  view.click('读取应用状态')
  await advance(600)
  expect(view.cards()).toHaveLength(6)
  expect(summary().checked).toBe(1)
})

it('首轮超时后可以刷新，迟到结果不影响重试结果', async () => {
  plan.statusMs = 62_000
  const view = mountProject()
  await advance(60_100)
  expect(text(view.root)).toContain('应用状态超时')
  expect(view.empty()).toBeUndefined()
  plan.statusMs = 10
  plan.status = () => ok(rows('retry'))
  view.click('刷新应用状态')
  await advance(2500)
  expect(view.error()).toBeUndefined()
  expect(view.cards()[0]).toContain('retry-app0')
  expect(reads()).toHaveLength(2)
})

it('手动刷新可替换未完成的请求，迟到结果不能覆盖新数据', async () => {
  plan.status = () => ok(rows('old'))
  const view = mountProject()
  await advance(100)
  plan.statusMs = 20
  plan.status = () => ok(rows('new'))
  view.click('刷新应用状态')
  await advance(30)
  expect(view.cards()[0]).toContain('new-app0')
  await advance(500)
  expect(view.cards()[0]).toContain('new-app0')
  expect(reads()).toHaveLength(2)
  expect(bridge.success).toHaveBeenCalledTimes(1)
})

it('快速切换目标后只显示当前服务器，切回已取消的目标重新读取', async () => {
  const view = mountProject()
  await advance(60)
  view.select('h1')
  await advance(450)
  expect(view.cards()[0]).toContain('h1-app0')
  expect(summary().checked).toBe(1)
  view.select('h0')
  await advance(450)
  expect(view.cards()[0]).toContain('h0-app0')
  expect(reads().map(a => a[1])).toEqual(['h0', 'h1', 'h0'])
  expect(summary()).toMatchObject({ checked: 2, total: 12 })
})

it('没有目标时先显示读取配置，再说明尚未配置服务器', async () => {
  plan.targets = []
  const view = mountProject()
  expect(text(view.root)).toContain('正在读取项目配置')
  await advance(100)
  expect(view.empty()).toBe('项目尚未配置服务器')
  expect(coverageLabel(summary())).toBe('尚未配置服务器')
  expect(reads()).toHaveLength(0)
})

it('只有服务器明确返回空数组才能显示没有应用，卡片、列表和统计一致', async () => {
  plan.status = () => ok([])
  const view = mountProject()
  await advance(500)
  expect(view.empty()).toBe('这台服务器上没有应用')
  expect(coverageLabel(summary())).toBe('已查 1/8 台 · 已查服务器无应用')
  expect(summary()).toMatchObject({ checked: 1, expected: 8, up: 0, total: 0, failed: 0 })
  view.list()
  await nextTick()
  expect(view.table()?.props['empty-text']).toBe('这台服务器上没有应用')
  await advance(10_000)
  expect(reads()).toHaveLength(1)
})

it.each(['card', 'list'])('读取失败、重试中和重试成功不会显示空列表 · %s', async mode => {
  plan.status = () => fail
  const view = mountProject()
  await advance(80)
  if (mode === 'list') view.list()
  trustedTick.value++
  await advance(400)
  expect(reads()).toHaveLength(1)
  expect(view.error()).toBeDefined()
  expect(summary()).toMatchObject({ failed: 1, checked: 0 })
  expect(coverageLabel(summary())).toBe('1/8 台读取失败')
  expect(view.empty()).toBeUndefined()
  expect(view.table()).toBeUndefined()
  plan.status = host => ok(rows(host))
  view.click('刷新应用状态')
  await advance(40)
  expect(view.error()).toBeUndefined()
  expect(view.find('class', 'loading-block status-loading')).toBeDefined()
  await advance(400)
  expect(view.error()).toBeUndefined()
  expect(summary()).toMatchObject({ failed: 0, checked: 1, up: 6 })
  expect(mode === 'list' ? view.table()?.props.data : view.cards()).toHaveLength(6)
  expect(bridge.success).toHaveBeenCalledTimes(1)
})

it('异常响应不记为成功或零应用，手动刷新失败后显示错误并保留最近的有效列表', async () => {
  const view = mountProject()
  await advance(500)
  plan.status = () => ok(null)
  view.click('刷新应用状态')
  await advance(500)
  expect(view.error()).toBeDefined()
  expect(view.cards()).toHaveLength(6)
  expect(summary().failed).toBe(1)
  expect(bridge.success).not.toHaveBeenCalled()
})

it('关闭自动刷新时手动刷新仍生效，整页刷新与应用刷新各读取一次', async () => {
  appSettings.value!.connect.statusMinutes = -1
  const view = mountProject()
  await advance(500)
  plan.status = () => ok(rows('manual'))
  view.click('刷新应用状态')
  await advance(500)
  expect(view.cards()[0]).toContain('manual-app0')
  plan.status = () => ok(rows('page'))
  view.click('刷新')
  await advance(600)
  expect(view.cards()[0]).toContain('page-app0')
  expect(reads()).toHaveLength(3)
  expect(bridge.success).toHaveBeenCalledTimes(2)
})

it.each([0, 40])('首次读取中离开后再进入，不复用已取消的请求 · %i ms', async pause => {
  const view = mountProject()
  await advance(pause)
  view.visible.value = false
  await advance(10)
  plan.status = () => ok(rows('back'))
  view.visible.value = true
  await advance(500)
  expect(view.cards()).toHaveLength(6)
  expect(view.cards()[0]).toContain('back-app0')
  expect(reads()).toHaveLength(pause === 0 ? 1 : 2)
  expect(summary().checked).toBe(1)
})

it('切回保留新鲜缓存，超过 30 秒只刷新一次，刷新时仍有卡片', async () => {
  const view = mountProject()
  await advance(500)
  view.visible.value = false
  await advance(500)
  view.visible.value = true
  await advance(500)
  expect(view.cards()).toHaveLength(6)
  expect(reads()).toHaveLength(1)
  view.visible.value = false
  await advance(31_000)
  plan.status = () => ok(rows('new'))
  view.visible.value = true
  await advance(50)
  expect(view.cards()[0]).toContain('h0-app0')
  await advance(500)
  expect(view.cards()[0]).toContain('new-app0')
  expect(reads()).toHaveLength(2)
})

it('同名目标换机时取消旧读取，新机器不受原响应影响', async () => {
  const view = mountProject()
  await advance(50)
  plan.targets = plan.targets.map(t => ({ ...t, host: 'other-' + t.host }))
  plan.status = () => ok(rows('new'))
  plan.statusMs = 20
  configWritten.value = { config: project.path, at: Date.now() }
  await advance(500)
  expect(reads()).toHaveLength(2)
  expect(bridge.kill).toHaveBeenCalledWith(['status', 'h0', '-c', project.path])
  expect(view.cards()[0]).toContain('new-app0')
  expect(summary().checked).toBe(1)
})

it('后台读取遵守刷新间隔，失败时保留数据且不弹前台错误', async () => {
  const view = mountProject()
  await advance(500)
  plan.status = () => fail
  await advance(60_000)
  expect(reads()).toHaveLength(1)
  await advance(10_000)
  expect(reads()).toHaveLength(2)
  expect(reads()[1]).toContain('--background')
  expect(view.error()).toBeUndefined()
  expect(view.cards()).toHaveLength(6)
  expect(summary().checked).toBe(1)
})
