// @vitest-environment vue-client
import { afterEach, expect, it, vi } from 'vitest'
import { h, nextTick, type Component, type Slots } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const mock = vi.hoisted(() => ({ read: vi.fn(), change: vi.fn(), confirm: vi.fn(), production: vi.fn(), success: vi.fn(), warning: vi.fn() }))
vi.mock('../state', () => ({
  appSettings: { value: { notify: { channels: [{ name: 'team', kind: 'webhook', id: 'local' }] } } },
  settingsRequest: { value: null },
}))
vi.mock('../ferry', () => ({
  NOTIFY_KINDS: {}, call: mock.change,
  ferry: (args: string[]) => ({ done: mock.read(args), kill: async () => {} }),
}))
vi.mock('../ui', () => ({ confirmProduction: mock.production }))
vi.mock('element-plus', () => ({ ElMessageBox: { confirm: mock.confirm }, ElMessage: { success: mock.success, warning: mock.warning } }))
vi.mock('./glass/GlassSwitch.vue', () => ({ default: { render: () => h('switch') } }))
vi.mock('./glass/GlassToggle.vue', () => ({ default: { render: () => null } }))
const { default: BackupDialog } = await import('./BackupDialog.vue')
const { default: MonitorDialog } = await import('./MonitorDialog.vue')
const choice = { item: 'docs', file: 'docs-test.gz', token: 'approval' }
const initial = { on: false, items: [{ name: 'docs', kind: 'paths', paths: ['/test'], next: 'Mon 2026-12-21 15:00:00 +08' }], problems: [],
  pendingUploads: 1, policyChanges: ['old → new'], localChoices: [choice] }
let unmount: () => void
afterEach(() => { unmount?.(); vi.resetAllMocks() })

async function mount(component: Component) {
  const root = node('root')
  const app = renderer.createApp(component, { target: 'prod', config: '/demo.yaml', production: true })
  app.component('ElDialog', {
    setup: (_: unknown, { slots }: { slots: Slots }) => () => h('dialog', [slots.default?.(), slots.footer?.()]),
  })
  app.component('ElTableColumn', {
    props: { label: String, width: String },
    setup: (props: { label?: string; width?: string }, { slots }: { slots: Slots }) => () =>
      props.label === '什么时候' || (component === BackupDialog && !props.label && props.width === '96')
        ? h('cell', slots.default?.({ row: initial.items[0] })) : null,
  })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve') && !msg.includes('HOVER_DELAY')) throw Error(msg) }
  app.mount(root)
  unmount = () => app.unmount()
  await new Promise(resolve => setTimeout(resolve, 0))
  await nextTick()
  return {
    root,
    click: async (label: string) => {
      const button = all(root).find(n => n.tag === 'el-button' && text(n).trim() === label)
      expect(button, text(root)).toBeDefined()
      await (button!.props.onClick as () => Promise<void>)()
      await nextTick()
    },
  }
}

it.each([false, true])('放弃补传需要明确确认并通过生产核对 · %s', async confirmed => {
  mock.read.mockResolvedValue({ ok: true, data: initial })
  const view = await mount(BackupDialog)
  expect(text(view.root)).toContain('old → new')
  mock.confirm.mockRejectedValueOnce(new Error('取消'))
  await view.click('仅保留本地')
  expect(mock.read).toHaveBeenCalledTimes(1)
  mock.confirm.mockResolvedValue(true)
  mock.production.mockResolvedValue(confirmed)
  await view.click('仅保留本地')
  expect(mock.production).toHaveBeenCalledTimes(1)
  if (confirmed) {
    expect(mock.read.mock.calls[1][0]).toEqual(['backup', 'prod', 'keep-local', 'docs', choice.file, '--confirm-local', choice.token, '--yes', '-c', '/demo.yaml'])
    expect(mock.read.mock.calls[2][0][2]).toBe('status')
  } else expect(mock.read).toHaveBeenCalledTimes(1)
})

it.each(['backup', 'monitor'])('开启失败后重新读取定时器，同时保留操作报错 · %s', async kind => {
  const fault = { ...initial, on: true, timerError: '定时器异常', next: 'Mon 2026-12-21 15:00:00 +08' }
  mock.read.mockResolvedValueOnce({ ok: true, data: initial })
  if (kind === 'backup') mock.read.mockResolvedValueOnce({ ok: false, error: '启动失败' })
  else mock.change.mockRejectedValueOnce(new Error('启动失败'))
  mock.read.mockResolvedValue({ ok: true, data: fault })
  const view = await mount(kind === 'backup' ? BackupDialog : MonitorDialog)
  if (kind === 'backup') {
    const toggle = all(view.root).find(n => n.tag === 'switch')!
    await (toggle.props.onChange as (value: boolean) => Promise<void>)(true)
    await nextTick()
  } else {
    await view.click('打开告警')
  }
  expect(text(view.root)).toContain(fault.next)
  expect(mock.read.mock.calls.at(-1)![0][2]).toBe('status')
  expect(text(view.root)).toContain('定时器异常')
  expect(all(view.root).some(n => n.props.title === '启动失败')).toBe(true)
  expect(mock.success).not.toHaveBeenCalled()
})

it.each([
  { run: { ok: true }, expected: '本地备份已完成' },
  { run: { ok: true, uploaded: 's3://dest/docs' }, expected: '本次已上传异地 1 份' },
])('单项手动备份不受其他项的失败和历史队列影响 · $expected', async ({ run, expected }) => {
  const history = { ...initial, pendingUploads: 9, queueError: '旧队列异常' }
  mock.read.mockResolvedValue({ ok: true, data: history })
  const view = await mount(BackupDialog)
  mock.read.mockResolvedValueOnce({ ok: true, data: { ...history, manualRuns: { docs: run, other: { ok: true, uploadError: 'old' } } } })
  await view.click('现在备份')
  expect(mock.read.mock.calls[1][0]).toEqual(['backup', 'prod', 'run', 'docs', '-c', '/demo.yaml'])
  expect(mock.success).toHaveBeenCalledWith(expect.stringContaining(expected))
  expect(mock.warning).not.toHaveBeenCalled()
  const titles = all(view.root).map(n => n.props.title)
  expect(titles).toContain('旧队列异常')
  expect(titles).toContain('有 9 份异地备份未确认送达')
})

it.each([
  { manualRuns: undefined, expected: '结果不完整' },
  { manualRuns: { other: { ok: true } }, expected: '结果不完整' },
  { manualRuns: { docs: { ok: false } }, expected: '结果不完整' },
  { manualRuns: { docs: { ok: true } }, expected: '异地结果待核对' },
  { manualRuns: { docs: { ok: true, uploadError: 'offline' } }, expected: '异地结果待核对' },
  { manualRuns: { docs: { ok: true, uploaded: 's3://dest/docs', uploadError: '未确认' } }, expected: '异地结果待核对' },
])('本次结果缺失或异地状态异常时不能误报成功 · $expected', async ({ manualRuns, expected }) => {
  mock.read.mockResolvedValue({ ok: true, data: initial })
  const view = await mount(BackupDialog)
  mock.read.mockResolvedValueOnce({ ok: true, data: { items: [{ name: 'docs', upload: {} }], manualRuns } })
  await view.click('现在备份')
  expect(mock.warning).toHaveBeenCalledWith(expect.stringContaining(expected))
  expect(mock.success).not.toHaveBeenCalled()
})

it('全部手动备份显示本次混合结果的计数，后续局部失败保留错误并刷新', async () => {
  mock.read.mockResolvedValue({ ok: true, data: initial })
  const view = await mount(BackupDialog)
  const data = { ...initial, pendingUploads: 15, manualRuns: {
    docs: { ok: true, uploaded: 's3://dest/docs' }, db: { ok: true, uploadError: 'offline' }, local: { ok: true },
  } }
  mock.read.mockResolvedValueOnce({ ok: true, data })
  await view.click('全部现在备份')
  expect(mock.warning).toHaveBeenCalledWith('本地备份已完成，本次已上传异地 1 份，本次有 1 份异地结果待核对')
  mock.read.mockResolvedValueOnce({ ok: false, error: '部分备份失败', data })
  await view.click('全部现在备份')
  expect(mock.read.mock.calls.at(-1)![0][2]).toBe('status')
  expect(all(view.root).some(n => n.props.title === '部分备份失败')).toBe(true)
  expect(mock.success).not.toHaveBeenCalled()
})
