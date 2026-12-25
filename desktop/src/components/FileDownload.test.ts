// @vitest-environment vue-client
import { afterEach, expect, it, vi } from 'vitest'
import { nextTick, type VNode } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const { ferry, confirm, notify, reveal, msgInfo, msgWarn, readCallMock } = vi.hoisted(() => ({
  ferry: vi.fn(), confirm: vi.fn(), notify: vi.fn(), reveal: vi.fn(),
  msgInfo: vi.fn(), msgWarn: vi.fn(),
  readCallMock: vi.fn(async () => ({ path: '/src', home: '/', entries: [{ name: 'a.txt', size: 1, mode: 420, mtime: '' }] })),
}))
vi.mock('../state', async () => ({ trustedTick: (await import('vue')).ref(0) }))
vi.mock('../glass/runtime', () => ({ glass: {} }))
vi.mock('../platform', () => ({ pickDir: async () => '/out', onFileDrop: vi.fn(), reveal }))
vi.mock('../ferry', async importOriginal => ({ ...await importOriginal<typeof import('../ferry')>(), ferry }))
vi.mock('../readRequests', async importOriginal => ({
  ...await importOriginal<typeof import('../readRequests')>(),
  readCall: readCallMock,
}))
vi.mock('element-plus', () => ({
  ElMessage: { error: vi.fn(), info: msgInfo, warning: msgWarn }, ElMessageBox: { confirm }, ElNotification: notify,
  ElRadio: {}, ElRadioGroup: {},
}))
vi.mock('./FilePreviewDialog.vue', () => ({ default: {} }))
vi.mock('./FileChmodDialog.vue', () => ({ default: {} }))
const { default: FilePanel } = await import('./FilePanel.vue')
const flush = () => new Promise(resolve => setTimeout(resolve, 0))
afterEach(() => {
  vi.unstubAllGlobals()
  vi.resetAllMocks()
})

it.each(['skip', 'overwrite', 'cancel', 'unmount'])('下载遇到同名项时选择 %s', async action => {
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('window', { removeEventListener: vi.fn() })
  const root = node('root')
  const app = renderer.createApp(FilePanel, { config: 'demo', target: 'one' })
  app.config.globalProperties.HOVER_DELAY = 300
  app.component('el-dropdown', { methods: { handleClose() {} }, render: () => null })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  const mapping = { remote: '/src/a.txt', local: '/out/a (2).txt', renamed: true, skipped: action === 'skip' }
  ferry.mockReturnValueOnce({ done: Promise.resolve({ ok: false, detail: { kind: 'files-exist', names: ['a (2).txt'] } }) })
    .mockReturnValueOnce({ done: Promise.resolve({ ok: true, data: { mappings: [mapping] } }) })
  let initial: string | undefined
  let unmounted = false
  confirm.mockImplementation(async (render: () => VNode) => {
    const group = (render().children as VNode[])[1]
    initial = group.props?.modelValue
    if (action === 'cancel') throw Error('cancel')
    if (action === 'overwrite') group.props?.['onUpdate:modelValue']('overwrite')
    if (action === 'unmount') { app.unmount(); unmounted = true }
  })
  app.mount(root)
  try {
    await flush()
    const toggle = all(root).find(n => n.props.class === 'file-check' && n.props.role === 'columnheader')!
    ;(toggle.props.onClick as (e: object) => void)({ stopPropagation() {} })
    await nextTick()
    const button = all(root).find(n => n.tag === 'el-button' && text(n) === '下载')!
    ;(button.props.onClick as () => void)()
    await flush()
    expect(initial).toBe('skip')
    expect(ferry.mock.calls[0][0]).toEqual(['files', 'download', 'one', '--to', '/out', '/src/a.txt', '-c', 'demo'])
    if (action === 'cancel' || action === 'unmount') {
      expect(ferry).toHaveBeenCalledTimes(1)
      expect(notify).not.toHaveBeenCalled()
      return
    }
    expect(ferry).toHaveBeenCalledTimes(2)
    expect(ferry.mock.calls[1][0]).toEqual([...ferry.mock.calls[0][0], action === 'overwrite' ? '--overwrite' : '--skip-existing'])
    notify.mock.calls[0][0].onClick()
    expect(reveal).toHaveBeenCalledWith(action === 'overwrite' ? mapping.local : '/out')
  } finally {
    if (!unmounted) app.unmount()
  }
})

it.each([
  { label: '单文件', entries: [{ name: 'server', size: 45_000_000, dir: false, mode: '-rwxr-x---', mtime: '' }], expectInfo: true },
  { label: '目录', entries: [{ name: 'logs', size: 0, dir: true, mode: 'drwxr-x---', mtime: '' }], expectInfo: false },
])('下载%s中途取消展示对应的轻量或核对提示', async ({ entries, expectInfo }) => {
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('window', { removeEventListener: vi.fn() })
  readCallMock.mockResolvedValueOnce({ path: '/src', home: '/', entries: entries as never })
  let finish!: (res: { ok: boolean; error?: string }) => void
  const done = new Promise<{ ok: boolean; error?: string }>(resolve => { finish = resolve })
  ferry.mockReturnValueOnce({
    done,
    wasCancelDelivered: () => true,
    kill: vi.fn(async () => { finish({ ok: false, error: '已取消' }) }),
  })
  const root = node('root')
  const app = renderer.createApp(FilePanel, { config: 'demo', target: 'one' })
  app.config.globalProperties.HOVER_DELAY = 300
  app.component('el-dropdown', { methods: { handleClose() {} }, render: () => null })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve')) throw Error(msg) }
  app.mount(root)
  try {
    await flush()
    const toggle = all(root).find(n => n.props.class === 'file-check' && n.props.role === 'columnheader')!
    ;(toggle.props.onClick as (e: object) => void)({ stopPropagation() {} })
    await nextTick()
    const dlBtn = all(root).find(n => n.tag === 'el-button' && text(n) === '下载')!
    ;(dlBtn.props.onClick as () => void)()
    await flush()
    const cancelBtn = all(root).find(n => n.tag === 'el-button' && text(n) === '取消')!
    ;(cancelBtn.props.onClick as () => void)()
    await flush()
    if (expectInfo) {
      expect(msgInfo).toHaveBeenCalledWith(expect.objectContaining({ message: expect.stringContaining('未完成的临时文件已清理') }))
      expect(msgWarn).not.toHaveBeenCalled()
    } else {
      expect(msgWarn).toHaveBeenCalledWith(expect.objectContaining({ message: expect.stringContaining('核对两端文件清单') }))
      expect(msgInfo).not.toHaveBeenCalled()
    }
  } finally {
    app.unmount()
  }
})
