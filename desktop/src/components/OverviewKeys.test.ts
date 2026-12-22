// @vitest-environment vue-client
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import { beginSample, configureCoverage, forgetCoverage } from '../projectCoverage'
import type { Inspect } from '../ferry'

const select = vi.hoisted(() => vi.fn())
const call = vi.hoisted(() => vi.fn(async (_args: string[]): Promise<unknown> => []))
vi.mock('../state', async () => {
  const { ref } = await import('vue')
  return {
    projects: ref([{ path: '/test.yaml', name: '测试项目' }]), projectTraits: {}, projectSummary: {},
    loadConnections: async () => true, loadTaskHistory: async () => true,
    connections: ref([{ name: 'dev', host: '127.0.0.1', port: 22, user: 'sample' }]),
    connectionsPath: ref('/test-connections.yaml'), CONN_PREFIX: 'conn:', uiPref: () => '', setUiPref: vi.fn(),
    terminals: [], pageTerminals: [], selectProject: select, drawerOpen: ref(false), selectedTaskId: ref(null),
    tasks: ['ok', 'failed', 'interrupted'].map((status, i) => ({ id: 9 + i, title: '保护性备份', operation: 'db backup',
      config: '/test.yaml', status, startedAt: 1, endedAt: 2, lines: [], retry: vi.fn() })),
  }
})
vi.mock('../ferry', () => ({ call }))
vi.mock('element-plus', () => ({ ElMessage: { success: vi.fn(), warning: vi.fn(), info: vi.fn() } }))
vi.mock('../speedtest', () => ({ speedTestDialog: {} }))
beforeEach(() => {
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('window', { setInterval: () => 1, clearInterval: () => {} })
})
const { default: OverviewView } = await import('./OverviewView.vue')
const { drawerOpen, selectedTaskId, projectSummary } = await import('../state')
afterEach(() => {
  vi.unstubAllGlobals()
  call.mockReset()
  forgetCoverage('/test.yaml')
  delete projectSummary['/test.yaml']
})

it('项目、隧道、连接和任务使用独立原生按钮，重试不会打开任务', async () => {
  call.mockResolvedValue([{ kind: 'local', target: 'dev', local: 'localhost:8080', remote: 'localhost:80', active: 1 }])
  const tunnels = vi.fn()
  const root = node('root')
  const app = renderer.createApp(OverviewView, { onOpenTunnels: tunnels })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.mount(root)
  try {
    await nextTick()
    const find = (name: string) => all(root).find(n => String(n.props.class).split(' ').includes(name))!
    await new Promise(resolve => setTimeout(resolve, 0))
    // Element Plus 的默认 triggerKeys 会 preventDefault 并吞掉原生按钮的 Enter 和空格。
    const tips = all(root).filter(n => n.tag === 'el-tooltip' && all(n).some(child => child.tag === 'button'))
    expect(tips.length).toBeGreaterThan(0)
    for (const tip of tips) expect(tip.props['trigger-keys']).toEqual([])
    const activate = (item: typeof root) => (item.props.onClick as (event: object) => void)({ stopPropagation() {} })
    const open = (name: string) => {
      const card = find(name)
      expect(card, name).toBeDefined()
      expect(card.props.role).not.toBe('button')
      expect(card.props.onKeydown).toBeUndefined()
      const button = all(card).find(n => String(n.props.class).split(' ').includes('ov-open'))!
      expect(button.tag).toBe('button')
      expect(button.props.type).toBe('button')
      expect(button.props['aria-label']).toBeTruthy()
      expect(all(button).filter(n => n !== button && n.tag === 'button')).toHaveLength(0)
      activate(button)
    }
    select.mockClear()
    open('ov-proj-card')
    open('ov-conn-row')
    open('ov-tunnel-item')
    expect(tunnels).toHaveBeenCalledTimes(1)
    activate(all(root).find(n => n.props['aria-label'] === '紧凑卡片视图')!)
    await nextTick()
    open('ov-conn-tile')
    expect(select.mock.calls.map(args => args[0])).toEqual(['/test.yaml', 'conn:dev', 'conn:dev'])
    const row = find('ov-task-item')
    const retry = all(root).filter(n => n.props.class === 'ov-retry-btn')
    expect(retry.map(text)).toEqual(['仅重做备份，不还原', '仅重做备份，不还原'])
    expect(text(row)).not.toContain('重试')
    drawerOpen.value = false
    activate(retry[0])
    expect(drawerOpen.value).toBe(false)
    open('ov-task-item')
    expect(drawerOpen.value).toBe(true)
    expect(selectedTaskId.value).toBe(9)
  } finally {
    app.unmount()
  }
})

it.each(['unread', 'offline', 'error', 'invalid', 'success'])('总览手动刷新只复用已授权连接并准确显示探测结果 · %s', async mode => {
  const path = '/test.yaml'
  const info = { apps: [], targets: [{ name: 'dev' }] } as unknown as Inspect
  projectSummary[path] = configureCoverage(path, info)
  if (mode !== 'unread') beginSample(path, 'dev', projectSummary)([])
  call.mockImplementation(async ([cmd]) => {
    if (cmd === 'inspect') return info
    if (cmd !== 'status') return []
    if (mode === 'offline') throw Error('没有连着服务器，不自动连接')
    if (mode === 'error') throw Error('读取失败')
    if (mode === 'invalid') return null
    return [{ active: 'active' }]
  })
  const root = node('root')
  const app = renderer.createApp(OverviewView)
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.mount(root)
  try {
    await (all(root).find(n => n.props['aria-label'] === '刷新')!.props.onClick as () => Promise<void>)()
    await nextTick()
    const requests = call.mock.calls.filter(([args]) => args[0] === 'status')
    expect(requests).toEqual(mode === 'unread' ? [] : [[['status', 'dev', '-c', path, '--background']]])
    if (mode === 'unread') {
      expect(text(root)).toContain('未检测')
      expect(text(root)).not.toContain('已查 0/1')
    } else if (mode === 'offline') {
      expect(text(root)).toContain('1 已断开')
      expect(projectSummary[path].checked).toBe(1)
    } else if (mode === 'success') expect(projectSummary[path].up).toBe(1)
    else expect(projectSummary[path].failed).toBe(1)
  } finally { app.unmount() }
})

it('离开总览后排队的探测不能抢占刚进入的项目页读取', async () => {
  const path = '/test.yaml'
  const info = { apps: [], targets: ['a', 'b', 'c', 'd'].map(name => ({ name })) } as unknown as Inspect
  projectSummary[path] = configureCoverage(path, info)
  for (const t of info.targets) beginSample(path, t.name, projectSummary)([])
  let resume!: () => void
  const blocked = new Promise<void>(resolve => { resume = resolve })
  const started: string[] = []
  call.mockImplementation(async ([cmd, t]) => {
    if (cmd === 'inspect') return info
    if (cmd === 'status') { started.push(t); await blocked }
    return []
  })
  const root = node('root')
  const app = renderer.createApp(OverviewView)
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.mount(root)
  const refresh = all(root).find(n => n.props['aria-label'] === '刷新')!.props.onClick as () => Promise<void>
  const done = refresh()
  await new Promise(resolve => setTimeout(resolve, 0))
  app.unmount()
  const finish = beginSample(path, 'd', projectSummary)
  resume()
  await done
  expect(started).toEqual(['a', 'b', 'c'])
  expect(finish([])).toBe(true)
})

it('总览区分正常、排空和异常结束的隧道，计数排除已关闭的监听', async () => {
  call.mockResolvedValue([
    { id: '1', local: 7001, kind: 'local', target: 'dev', active: 2 },
    { id: '2', remotePort: 7002, kind: 'reverse', target: 'dev', active: 1, draining: true },
    { id: '3', local: 7003, kind: 'socks', target: 'dev', active: 0, failure: '监听异常' },
  ])
  const root = node('root')
  const app = renderer.createApp(OverviewView)
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.mount(root)
  try {
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(call).toHaveBeenCalledWith(['forward', 'list', '--include-failed'])
    expect(text(root)).toContain('已停止接入，剩余 1 连接')
    expect(text(root)).toContain('监听异常，已关闭')
    expect(text(root)).toContain('2 连接')
    const metric = all(root).find(n => n.tag === 'button' && text(n).includes('SSH 隧道'))!
    expect(text(metric)).toContain('SSH 隧道2')
  } finally {
    app.unmount()
  }
})
