// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const mocks = vi.hoisted(() => ({
  isTauri: true,
  pickSaveFile: vi.fn(),
  saveLogFile: vi.fn(),
  msgSuccess: vi.fn(),
  msgError: vi.fn(),
  ferryRawOnLine: null as ((l: string) => void) | null,
}))

vi.mock('element-plus', () => ({
  ElMessage: { success: mocks.msgSuccess, error: mocks.msgError, warning: vi.fn(), info: vi.fn() },
}))
vi.mock('../platform', () => ({
  get isTauri() {
    return mocks.isTauri
  },
  pickSaveFile: (...a: unknown[]) => mocks.pickSaveFile(...a),
  saveLogFile: (...a: unknown[]) => mocks.saveLogFile(...a),
}))
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  ferryRaw: (_args: string[], onLine: (l: string) => void) => {
    mocks.ferryRawOnLine = onLine
    return { done: new Promise(() => {}), kill: async () => {} }
  },
}))
vi.mock('../readRequests', async (orig) => ({
  ...(await orig<typeof import('../readRequests')>()),
  readCall: vi.fn(async () => []),
}))

const { default: LogsDialog } = await import('./LogsDialog.vue')

const flush = () => new Promise((r) => setTimeout(r, 120))

function mountLogs() {
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  const root = node('root')
  const app = renderer.createApp(LogsDialog as never, {
    config: '/p/ferry.yaml',
    target: 'prod',
    app: 'api',
  })
  app.config.globalProperties.HOVER_DELAY = 300
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.component('ElDialog', {
    props: ['modelValue'],
    emits: ['update:modelValue', 'closed'],
    setup(_p: Record<string, unknown>, { slots }: SetupContext) {
      return () => h('div', { class: 'el-dialog' }, slots.default?.())
    },
  })
  app.component('ElButton', {
    emits: ['click'],
    setup(_p: Record<string, unknown>, { slots, emit }: SetupContext) {
      return () => h('button', { type: 'button', onClick: (e: unknown) => emit('click', e) }, slots.default?.())
    },
  })
  for (const name of ['ElTooltip', 'ElRadioGroup', 'ElRadioButton', 'ElSelect', 'ElOption', 'ElCheckbox', 'ElInputNumber', 'ElInput', 'ElAlert', 'ElIcon', 'ElTag']) {
    app.component(name, {
      setup(_p: Record<string, unknown>, { slots }: SetupContext) {
        return () => h('span', null, slots.default?.())
      },
    })
  }
  app.mount(root)
  return { root, unmount: () => app.unmount() }
}

afterEach(() => {
  vi.clearAllMocks()
  vi.unstubAllGlobals()
  mocks.ferryRawOnLine = null
  mocks.isTauri = true
})

describe('R42/B233: LogsDialog 日志下载在 Tauri 模式走 pickSaveFile + saveLogFile，非 Tauri 保留 Blob 下载', () => {
  it('Tauri 模式下调用 pickSaveFile 与 saveLogFile 保存日志并提示成功，取消或报错时妥善处理', async () => {
    mocks.isTauri = true
    const createObjectUrlSpy = vi.fn(() => 'blob:unused')
    vi.stubGlobal('URL', { createObjectURL: createObjectUrlSpy, revokeObjectURL: vi.fn() })

    const { root, unmount } = mountLogs()
    try {
      await vi.waitFor(() => expect(mocks.ferryRawOnLine).toBeTypeOf('function'))
      mocks.ferryRawOnLine!('INFO server started')
      mocks.ferryRawOnLine!('INFO listening on :8080')
      await flush()
      await nextTick()

      const dlBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '下载日志')!
      expect(dlBtn).toBeTruthy()

      // 1) 正常选择路径保存
      mocks.pickSaveFile.mockResolvedValueOnce('/tmp/api-prod.log')
      mocks.saveLogFile.mockResolvedValueOnce(undefined)
      ;(dlBtn.props.onClick as () => void)()
      await vi.waitFor(() => expect(mocks.msgSuccess).toHaveBeenCalledWith('日志已保存'))
      expect(mocks.pickSaveFile).toHaveBeenCalledWith('保存日志', 'api-prod.log', '日志文件', ['log', 'txt'])
      expect(mocks.saveLogFile).toHaveBeenCalledWith('/tmp/api-prod.log', 'INFO server started\nINFO listening on :8080')
      expect(createObjectUrlSpy).not.toHaveBeenCalled()

      // 2) 用户取消保存对话框时不写文件也不报错
      mocks.saveLogFile.mockClear()
      mocks.msgError.mockClear()
      mocks.pickSaveFile.mockResolvedValueOnce(null)
      ;(dlBtn.props.onClick as () => void)()
      await vi.waitFor(() => expect(mocks.pickSaveFile).toHaveBeenCalledTimes(2))
      await nextTick()
      expect(mocks.saveLogFile).not.toHaveBeenCalled()
      expect(mocks.msgError).not.toHaveBeenCalled()

      // 3) 写入失败时弹出错误提示
      mocks.pickSaveFile.mockResolvedValueOnce('/tmp/readonly.log')
      mocks.saveLogFile.mockRejectedValueOnce(new Error('权限不足'))
      ;(dlBtn.props.onClick as () => void)()
      await vi.waitFor(() => expect(mocks.msgError).toHaveBeenCalledWith(expect.stringContaining('权限不足')))
    } finally {
      unmount()
    }
  })

  it('非 Tauri 浏览器调试模式下保留 Blob + <a download> 下载流程且不调用 saveLogFile', async () => {
    mocks.isTauri = false
    const clickSpy = vi.fn()
    const createdAnchor = { href: '', download: '', click: clickSpy }
    const createObjectUrlSpy = vi.fn(() => 'blob:mock-log-url')
    const revokeObjectUrlSpy = vi.fn()
    vi.stubGlobal('URL', { createObjectURL: createObjectUrlSpy, revokeObjectURL: revokeObjectUrlSpy })
    vi.stubGlobal('document', { createElement: vi.fn(() => createdAnchor) })

    const { root, unmount } = mountLogs()
    try {
      await vi.waitFor(() => expect(mocks.ferryRawOnLine).toBeTypeOf('function'))
      mocks.ferryRawOnLine!('DEV log line')
      await flush()
      await nextTick()

      const dlBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '下载日志')!
      await (dlBtn.props.onClick as () => Promise<void>)()

      expect(mocks.pickSaveFile).not.toHaveBeenCalled()
      expect(mocks.saveLogFile).not.toHaveBeenCalled()
      expect(createObjectUrlSpy).toHaveBeenCalledTimes(1)
      expect(createdAnchor.href).toBe('blob:mock-log-url')
      expect(createdAnchor.download).toBe('api-prod.log')
      expect(clickSpy).toHaveBeenCalledTimes(1)
      expect(revokeObjectUrlSpy).toHaveBeenCalledWith('blob:mock-log-url')
    } finally {
      unmount()
    }
  })
})
