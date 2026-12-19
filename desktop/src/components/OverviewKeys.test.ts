// @vitest-environment vue-client
import { afterEach, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const select = vi.hoisted(() => vi.fn())
vi.mock('../state', async () => {
  const { ref } = await import('vue')
  return {
    projects: ref([{ path: '/test.yaml', name: '测试项目' }]), projectTraits: {}, projectSummary: {},
    connections: ref([{ name: 'dev', host: '127.0.0.1', port: 22, user: 'sample' }]),
    connectionsPath: ref('/test-connections.yaml'), CONN_PREFIX: 'conn:', uiPref: () => '',
    terminals: [], pageTerminals: [], selectProject: select, drawerOpen: ref(false), selectedTaskId: ref(null),
    tasks: ['ok', 'failed', 'interrupted'].map((status, i) => ({ id: 9 + i, title: '保护性备份', operation: 'db backup',
      config: '/test.yaml', status, startedAt: 1, endedAt: 2, lines: [], retry: vi.fn() })),
  }
})
vi.mock('../ferry', () => ({ call: async () => [] }))
vi.mock('../speedtest', () => ({ speedTestDialog: {} }))
vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
vi.stubGlobal('window', { setInterval: () => 1, clearInterval: () => {} })
const { default: OverviewView } = await import('./OverviewView.vue')
const { drawerOpen, selectedTaskId } = await import('../state')
afterEach(() => { vi.unstubAllGlobals() })

it('子按钮的 Enter 和空格不触发卡片，任务行按键定位到对应任务', async () => {
  const root = node('root')
  const app = renderer.createApp(OverviewView)
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.mount(root)
  try {
    await nextTick()
    const find = (name: string) => all(root).find(n => String(n.props.class).split(' ').includes(name))!
    const key = (el: typeof root, target: typeof root, key: string) => {
      const listeners = [el.props.onKeydown].flat() as ((event: object) => void)[]
      listeners.forEach(fn => fn({ key, target, currentTarget: el, preventDefault() {} }))
    }
    for (const name of ['ov-proj-card', 'ov-conn-row']) {
      const card = find(name)
      expect(card).toBeDefined()
      const child = all(card).find(n => n.tag === 'button')!
      expect(child).toBeDefined()
      for (const k of ['Enter', ' ']) {
        select.mockClear()
        key(card, child, k)
        expect(select).not.toHaveBeenCalled()
        key(card, card, k)
        expect(select).toHaveBeenCalledTimes(1)
      }
    }
    const row = find('ov-task-item')
    const retry = all(root).filter(n => n.props.class === 'ov-retry-btn')
    expect(retry.map(text)).toEqual(['仅重做备份，不还原', '仅重做备份，不还原'])
    expect(text(row)).not.toContain('重试')
    key(row, row, 'Enter')
    expect(drawerOpen.value).toBe(true)
    expect(selectedTaskId.value).toBe(9)
  } finally {
    app.unmount()
  }
})
