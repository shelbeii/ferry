// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, ref } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const { ferryMock, confirmMock, readCallMock } = vi.hoisted(() => ({
  ferryMock: vi.fn(),
  confirmMock: vi.fn(),
  readCallMock: vi.fn(),
}))

vi.mock('../state', async () => ({ trustedTick: (await import('vue')).ref(0) }))
vi.mock('../glass/runtime', () => ({ glass: {} }))
vi.mock('../platform', () => ({ pickDir: async () => '/out', onFileDrop: vi.fn(), reveal: vi.fn() }))
vi.mock('../ferry', async (orig) => ({ ...(await orig<typeof import('../ferry')>()), ferry: ferryMock }))
vi.mock('../readRequests', async (orig) => ({ ...(await orig<typeof import('../readRequests')>()), readCall: readCallMock }))
vi.mock('element-plus', () => ({
  ElMessage: { error: vi.fn(), info: vi.fn(), warning: vi.fn() },
  ElMessageBox: { confirm: confirmMock },
  ElNotification: vi.fn(),
  ElRadio: {},
  ElRadioGroup: {},
}))
vi.mock('./FilePreviewDialog.vue', () => ({ default: {} }))
vi.mock('./FileChmodDialog.vue', () => ({ default: {} }))

const { default: FilePanel } = await import('./FilePanel.vue')
const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => {
  vi.unstubAllGlobals()
  vi.clearAllMocks()
})

describe('B234: FilePanel 抽屉收起期间 sudo 传输冲突取消后立即降权', () => {
  it('抽屉在 sudo 下载期间收起、随后冲突弹窗点取消，重开抽屉恢复普通身份而非残留 root', async () => {
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
    vi.stubGlobal('window', { removeEventListener: vi.fn() })

    readCallMock.mockResolvedValue({
      path: '/etc/app',
      home: '/home/ops',
      identity: 'root (sudo)',
      canSudo: true,
      entries: [{ name: 'secret.conf', size: 12, mode: 384, mtime: '' }],
    })

    let resolveTransfer!: (res: unknown) => void
    ferryMock.mockReturnValueOnce({
      done: new Promise((resolve) => { resolveTransfer = resolve }),
      kill: vi.fn(),
    })
    confirmMock.mockRejectedValueOnce(new Error('cancel'))

    const active = ref(true)
    const root = node('root')
    const app = renderer.createApp({
      setup() {
        return () => h(FilePanel, { config: 'demo', target: 'srv', active: active.value, initialElevated: true })
      },
    })
    app.config.globalProperties.HOVER_DELAY = 300
    app.component('el-dropdown', { methods: { handleClose() {} }, render: () => null })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve')) throw Error(msg)
    }
    app.mount(root)

    try {
      await flush()
      await nextTick()
      // 初始为 sudo 身份
      expect(text(root)).toContain('退出 sudo 操作')

      // 勾选文件并开始下载（此时处于 sudo 模式）
      const toggle = all(root).find((n) => n.props.class === 'file-check' && n.props.role === 'columnheader')!
      ;(toggle.props.onClick as (e: object) => void)({ stopPropagation() {} })
      await nextTick()
      const dlBtn = all(root).find((n) => n.tag === 'el-button' && text(n).trim() === '下载')!
      ;(dlBtn.props.onClick as () => void)()
      await flush()
      expect(ferryMock).toHaveBeenCalledTimes(1)
      expect(ferryMock.mock.calls[0][0]).toContain('--as-sudo')

      // 下载进行中收起文件抽屉：设置 pendingDropSudo=true，此时不立即杀传输
      active.value = false
      await nextTick()
      expect(text(root)).toContain('退出 sudo 操作')

      // 传输返回同名冲突，用户在冲突弹窗点击「取消」
      resolveTransfer({ ok: false, detail: { kind: 'files-exist', names: ['secret.conf'] } })
      await flush()
      await nextTick()

      // settlePendingSudo 必须已被调用，立刻降回普通身份
      expect(text(root)).toContain('以 sudo 操作')
      expect(text(root)).not.toContain('退出 sudo 操作')

      // 重新打开抽屉：以普通身份重新读取目录（不带 --as-sudo）
      readCallMock.mockClear()
      readCallMock.mockResolvedValueOnce({
        path: '/etc/app',
        home: '/home/ops',
        identity: 'ops',
        canSudo: true,
        entries: [],
      })
      active.value = true
      await flush()
      await nextTick()
      expect(readCallMock).toHaveBeenCalledTimes(1)
      expect(readCallMock.mock.calls[0][0]).not.toContain('--as-sudo')
      expect(text(root)).not.toContain('退出 sudo 操作')
    } finally {
      app.unmount()
    }
  })
})
