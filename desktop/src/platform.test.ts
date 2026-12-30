import { afterEach, describe, expect, it, vi } from 'vitest'

const invokeMock = vi.hoisted(() => vi.fn())
const clipboardWriteMock = vi.hoisted(() => vi.fn())

vi.mock('@tauri-apps/api/core', () => ({
  invoke: (...args: unknown[]) => invokeMock(...args),
}))
vi.mock('@tauri-apps/plugin-shell', () => ({ Command: {} }))
vi.mock('@tauri-apps/plugin-dialog', () => ({ open: vi.fn(), save: vi.fn() }))
vi.mock('@tauri-apps/plugin-store', () => ({ LazyStore: class {} }))

afterEach(() => {
  vi.clearAllMocks()
  vi.unstubAllGlobals()
})

async function loadPlatform(tauriMode: boolean) {
  vi.resetModules()
  if (tauriMode) {
    vi.stubGlobal('window', { __TAURI_INTERNALS__: {} })
  } else {
    vi.stubGlobal('window', {})
  }
  vi.stubGlobal('navigator', { clipboard: { writeText: clipboardWriteMock } })
  return import('./platform')
}

describe('B195: copySecret fail-closed behavior', () => {
  it('Tauri 模式下原生安全剪贴板成功时返回 true 且不调用普通剪贴板', async () => {
    invokeMock.mockResolvedValueOnce(undefined)
    const { copySecret } = await loadPlatform(true)
    await expect(copySecret('s3cr3t')).resolves.toBe(true)
    expect(invokeMock).toHaveBeenCalledWith('copy_secret', { text: 's3cr3t' })
    expect(clipboardWriteMock).not.toHaveBeenCalled()
  })

  it('Tauri 模式下 Windows/macOS 安全剪贴板报错时绝不降级到 navigator.clipboard.writeText', async () => {
    invokeMock.mockRejectedValueOnce('剪贴板被别的程序占着，复制失败')
    const { copySecret } = await loadPlatform(true)
    await expect(copySecret('top-secret')).rejects.toThrow('剪贴板被别的程序占着，复制失败')
    expect(clipboardWriteMock).not.toHaveBeenCalled()

    invokeMock.mockRejectedValueOnce(new Error('注册剪贴板隐私保护标记失败'))
    await expect(copySecret('top-secret-2')).rejects.toThrow('注册剪贴板隐私保护标记失败')
    expect(clipboardWriteMock).not.toHaveBeenCalled()
  })

  it('Tauri 模式下仅当后端明确返回 unsupported（如 Linux）才回退普通剪贴板', async () => {
    invokeMock.mockRejectedValueOnce('unsupported')
    clipboardWriteMock.mockResolvedValueOnce(undefined)
    const { copySecret } = await loadPlatform(true)
    await expect(copySecret('linux-pass')).resolves.toBe(false)
    expect(clipboardWriteMock).toHaveBeenCalledWith('linux-pass')
  })

  it('非 Tauri 浏览器调试模式下直接使用普通剪贴板并返回 false', async () => {
    clipboardWriteMock.mockResolvedValueOnce(undefined)
    const { copySecret } = await loadPlatform(false)
    await expect(copySecret('dev-pass')).resolves.toBe(false)
    expect(invokeMock).not.toHaveBeenCalled()
    expect(clipboardWriteMock).toHaveBeenCalledWith('dev-pass')
  })
})

describe('R42/B233: saveLogFile Tauri IPC 包装', () => {
  it('Tauri 模式下调用 save_log_file 写入日志，非 Tauri 模式不调用 invoke', async () => {
    invokeMock.mockResolvedValueOnce(undefined)
    const { saveLogFile: saveTauri } = await loadPlatform(true)
    await saveTauri('/tmp/api-prod.log', 'line1\nline2')
    expect(invokeMock).toHaveBeenCalledWith('save_log_file', { path: '/tmp/api-prod.log', content: 'line1\nline2' })

    invokeMock.mockClear()
    const { saveLogFile: saveDev } = await loadPlatform(false)
    await saveDev('/tmp/api-prod.log', 'line1')
    expect(invokeMock).not.toHaveBeenCalled()
  })
})

describe('B196: inOrder per-ID ordering under dual-priority queue', () => {
  it('前序帧在途时，同 id 的 cancel/resize/input/flow 绝不能越过尚未发出的 run 帧，同时其他 id 高优帧仍可插队', async () => {
    const { inOrder } = await loadPlatform(false)
    const sent: Array<{ id?: string; op?: string }> = []
    let releaseFirst!: () => void
    let callIdx = 0

    const send = inOrder(async (raw: string) => {
      const parsed = JSON.parse(raw) as { id?: string; op?: string }
      sent.push({ id: parsed.id, op: parsed.op })
      if (callIdx++ === 0) {
        await new Promise<void>((r) => { releaseFirst = r })
      }
    })

    // 帧 0（大体积历史保存）正在异步发送中
    const p0 = send({ id: 'big', op: 'run', args: ['task-history', 'save'] })
    // 新请求 X 的 run 入普通队列，紧接着同 id 的 resize / input / cancel 入高优队列
    const pXRun = send({ id: 'X', op: 'run', args: ['deploy', 'prod'] })
    const pXResize = send({ id: 'X', op: 'resize', cols: 120, rows: 30 })
    const pXInput = send({ id: 'X', op: 'input', data: 'ls\n' })
    const pXCancel = send({ id: 'X', op: 'cancel' })
    // 已在运行的另一请求 Y 的按键输入入高优队列，以及后续请求 Z 的 run 入普通队列
    const pYInput = send({ id: 'Y', op: 'input', data: 'a' })
    const pZRun = send({ id: 'Z', op: 'run', args: ['status', 'prod'] })

    releaseFirst()
    await Promise.all([p0, pXRun, pXResize, pXInput, pXCancel, pYInput, pZRun])

    expect(sent).toEqual([
      { id: 'big', op: 'run' },
      // Y 没有未发出的同 id normal 帧，依然第一时间插队
      { id: 'Y', op: 'input' },
      // X 的 run 必须先于 X 的所有高优控制帧发出
      { id: 'X', op: 'run' },
      // X 的控制帧按原入队顺序紧跟其后，且仍先于后面的普通帧 Z
      { id: 'X', op: 'resize' },
      { id: 'X', op: 'input' },
      { id: 'X', op: 'cancel' },
      { id: 'Z', op: 'run' },
    ])
  })

  it('同 id 只有 run + cancel 且排在另一 normal 帧之后时，仍保证 X.run 先于 X.cancel', async () => {
    const { inOrder } = await loadPlatform(false)
    const sent: string[] = []
    let releaseFirst!: () => void
    let first = true
    const send = inOrder(async (raw: string) => {
      const m = JSON.parse(raw) as { id: string; op: string }
      sent.push(`${m.id}:${m.op}`)
      if (first) {
        first = false
        await new Promise<void>((r) => { releaseFirst = r })
      }
    })

    const tasks = [
      send({ id: 'H0', op: 'run' }),
      send({ id: 'H1', op: 'run' }),
      send({ id: 'X', op: 'run' }),
      send({ id: 'X', op: 'cancel' }),
      send({ id: 'Q', op: 'quit' }),
    ]
    releaseFirst()
    await Promise.all(tasks)

    expect(sent.indexOf('Q:quit')).toBe(1)
    expect(sent.indexOf('X:run')).toBeLessThan(sent.indexOf('X:cancel'))
    expect(sent).toEqual(['H0:run', 'Q:quit', 'H1:run', 'X:run', 'X:cancel'])
  })
})
