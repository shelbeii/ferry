import { describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import * as ferryMod from './ferry'
import { drawerOpen, formatConnectionTip, installPollDelay, loadTaskDetail, maxTaskLines, pushLine, reconcileInstallTask, selectedTaskId, startTask, tasks, type Task } from './state'

vi.mock('./ferry', async (orig) => {
  const mod = await orig<typeof import('./ferry')>()
  return { ...mod, ferry: vi.fn((...args: Parameters<typeof mod.ferry>) => mod.ferry(...args)), call: vi.fn(async () => ({ removed: [] })) }
})

const newTask = () => reactive<Task>({ id: 1, hid: 'abcdef-1', title: 't', status: 'running', lines: [], startedAt: 0, lastAt: 0 }) as Task

describe('中断安装任务的重查间隔', () => {
  it('连续查询按 5 → 15 → 30 秒退避，之后保持 30 秒', () => {
    expect([1, 2, 3, 4, 10].map(installPollDelay)).toEqual([5000, 15000, 30000, 30000, 30000])
  })
})

describe('任务输出限量', () => {
  it('超过上限时先删较早的普通输出，步骤和错误留着，开头注明省略了几行', () => {
    const t = newTask()
    pushLine(t, { kind: 'step', msg: '构建' })
    pushLine(t, { kind: 'error', msg: '早先的错误' })
    for (let i = 0; i < maxTaskLines + 1000; i++) pushLine(t, { kind: 'info', msg: `第 ${i} 行` })
    expect(t.received).toBe(maxTaskLines + 1002)
    expect(t.lines.length).toBeLessThanOrEqual(maxTaskLines + 201)
    expect(t.lines[0].msg).toMatch(/^（前面省略了 \d+ 行较早的输出，没有保留）$/)
    expect(t.lines.some((l) => l.msg === '构建')).toBe(true)
    expect(t.lines.some((l) => l.msg === '早先的错误')).toBe(true)
    expect(t.lines[t.lines.length - 1].msg).toBe(`第 ${maxTaskLines + 999} 行`)
    // 省略的行数 + 留下的行数 = 收到的行数（开头那行说明不算）
    const omitted = Number(/省略了 (\d+) 行/.exec(t.lines[0].msg!)![1])
    expect(omitted + t.lines.length - 1).toBe(t.received)
  })

  it('全是要留的行时按先后删', () => {
    const t = newTask()
    for (let i = 0; i < maxTaskLines + 300; i++) pushLine(t, { kind: 'warn', msg: `提示 ${i}` })
    const omitted = Number(/省略了 (\d+) 行/.exec(t.lines[0].msg!)![1])
    expect(omitted + t.lines.length - 1).toBe(maxTaskLines + 300)
    expect(t.lines[1].msg).toBe(`提示 ${omitted}`)
  })
})

describe('侧栏连接悬停提示', () => {
  const conn = { name: 'c-162', title: '162.168.1.10-中原-郑-分-站-临时', user: 'root', host: '162.168.1.10', port: 3451 }

  it('首行返回完整连接名称，次行保留地址与连接状态', () => {
    expect(formatConnectionTip(conn)).toEqual({
      title: '162.168.1.10-中原-郑-分-站-临时',
      detail: 'root@162.168.1.10:3451 · 没有连接',
    })
    expect(formatConnectionTip(conn, { open: 2, connecting: 0 })).toEqual({
      title: '162.168.1.10-中原-郑-分-站-临时',
      detail: 'root@162.168.1.10:3451 · 已连接（2 个终端）',
    })
    expect(formatConnectionTip(conn, { open: 0, connecting: 1 })).toEqual({
      title: '162.168.1.10-中原-郑-分-站-临时',
      detail: 'root@162.168.1.10:3451 · 正在连接…',
    })
  })

  it('缺少显示名时回退到连接标识', () => {
    expect(formatConnectionTip({ ...conn, title: '' }).title).toBe('c-162')
  })
})

describe('静默后台任务不强弹任务抽屉', () => {
  it('openDrawer: false 时不主动打开抽屉，也不覆盖已选中的当前任务', () => {
    vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })
    try {
      vi.mocked(ferryMod.ferry).mockReturnValue({
        done: new Promise(() => {}),
        kill: async () => {},
      })
      drawerOpen.value = false
      selectedTaskId.value = 999
      const silent = startTask('MCP 静默执行', ['mcp-exec'], undefined, {}, { openDrawer: false })
      expect(drawerOpen.value).toBe(false)
      expect(selectedTaskId.value).toBe(999)
      expect(tasks[0]?.id).toBe(silent.id)

      const normal = startTask('普通部署', ['deploy', 'prod'])
      expect(drawerOpen.value).toBe(true)
      expect(selectedTaskId.value).toBe(normal.id)
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('startTask 对高频 info/build 输出执行 32ms 微批合并，并在里程碑事件或结束时立即保序冲刷', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })
    try {
      let emitLine!: (l: ferryMod.FerryLine) => void
      let finishRun!: (r: ferryMod.FerryResult<unknown>) => void
      vi.mocked(ferryMod.ferry).mockImplementation((_args, onLine) => {
        emitLine = onLine!
        return {
          done: new Promise((resolve) => { finishRun = resolve }),
          kill: async () => {},
        }
      })

      const t = startTask('微批构建测试', ['deploy', 'prod'], undefined, {}, { openDrawer: false })
      for (let i = 0; i < 50; i++) emitLine({ kind: 'build', msg: `build line ${i}` })
      // 尚未到 32ms 时暂存于微批缓冲，不逐行触发响应式数组变更
      expect(t.lines.length).toBe(0)

      // 遇到 step 里程碑时立即保序冲刷前序缓冲与当前 step
      emitLine({ kind: 'step', msg: '上传产物' })
      expect(t.lines.length).toBe(51)
      expect(t.lines[50].msg).toBe('上传产物')
      expect(t.recentSteps?.map((s) => s.msg)).toEqual(['上传产物'])

      // 再灌入 20 行 info，任务结束时无需等待 32ms 立即完整落盘
      for (let i = 0; i < 20; i++) emitLine({ kind: 'info', msg: `tail ${i}` })
      expect(t.lines.length).toBe(51)
      finishRun({ ok: true })
      await Promise.resolve()
      expect(t.lines.length).toBe(71)
      expect(t.status).toBe('ok')
    } finally {
      vi.useRealTimers()
      vi.unstubAllGlobals()
    }
  })
})

describe('F19 历史任务详情并发加载与防覆写保护', () => {
  it('并发 loadTaskDetail 与 reconcileInstallTask 共享同一请求，落盘保留完整历史日志且不回填旧中断错误', async () => {
    let resolveShow!: (v: unknown) => void
    const showPromise = new Promise((r) => { resolveShow = r })
    const savedRecords: Array<Record<string, unknown>> = []
    let showCalls = 0
    vi.mocked(ferryMod.call).mockImplementation(async (args, env) => {
      if (args[0] === 'software' && args[1] === 'status') {
        return { phase: '下载包', status: 'running' } as never
      }
      if (args[0] === 'task-history' && args[1] === 'show') {
        showCalls++
        return (await showPromise) as never
      }
      if (args[0] === 'task-history' && args[1] === 'save') {
        savedRecords.push(JSON.parse(env!.FERRY_TASK_VALUE))
        return { removed: [] } as never
      }
      return { removed: [] } as never
    })
    vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })
    vi.useFakeTimers()
    try {
      const t = reactive<Task>({
        id: 8801,
        hid: 'f19-concurrent-1',
        title: '安装 Nginx',
        status: 'interrupted',
        error: '桌面版关闭，任务已中断',
        lines: [],
        startedAt: 1000,
        endedAt: 2000,
        lastAt: 2000,
        installId: 'inst-1',
        target: 'prod',
        config: 'ferry.yaml',
        loaded: false,
      }) as Task
      tasks.push(t)

      // 1. TaskDrawer 先发起 loadTaskDetail，随后 reconcileInstallTask 并发介入
      const pDrawer = loadTaskDetail(t)
      const pReconcile = reconcileInstallTask(t)
      await Promise.resolve()
      await Promise.resolve()
      expect(showCalls).toBe(1)
      // 未加载完成前绝不允许保存空 lines 覆盖磁盘
      expect(savedRecords).toHaveLength(0)

      resolveShow({
        lines: [{ kind: 'step', msg: '准备安装' }, { kind: 'info', msg: '已下载 50%' }],
        data: { stage: 'dl' },
        error: '桌面版关闭，任务已中断',
      })
      const [ok] = await Promise.all([pDrawer, pReconcile])
      expect(ok).toBe(true)
      expect(t.loaded).toBe(true)
      expect(t.status).toBe('running')
      expect(t.error).toBeUndefined()
      await vi.waitFor(() => expect(savedRecords).toHaveLength(1))
      expect((savedRecords[0].lines as unknown[]).length).toBe(2)
      expect(savedRecords[0].error).toBeUndefined()

      const idx = tasks.indexOf(t)
      if (idx >= 0) tasks.splice(idx, 1)
    } finally {
      vi.clearAllTimers()
      vi.useRealTimers()
      vi.unstubAllGlobals()
    }
  })

  it('task-history show 失败后对账为 ok 时不写空 lines；随后手动重读详情成功时保留 ok 且补写完整历史', async () => {
    const savedRecords: Record<string, unknown>[] = []
    let failShow = true
    vi.mocked(ferryMod.call).mockImplementation(async (args, env) => {
      if (args[0] === 'software' && args[1] === 'status') {
        return { phase: '完成', status: 'ok' } as never
      }
      if (args[0] === 'task-history' && args[1] === 'show') {
        if (failShow) throw new Error('disk io error')
        return {
          lines: [{ kind: 'info', msg: '完整安装日志' }],
          error: '桌面版关闭，任务已中断',
        } as never
      }
      if (args[0] === 'task-history' && args[1] === 'save') {
        savedRecords.push(JSON.parse(env!.FERRY_TASK_VALUE))
        return { removed: [] } as never
      }
      return { removed: [] } as never
    })
    const t = reactive<Task>({
      id: 8802,
      hid: 'f19-fail-show-1',
      title: '安装 Redis',
      status: 'interrupted',
      error: '桌面版关闭，任务已中断',
      lines: [],
      startedAt: 1000,
      endedAt: 2000,
      lastAt: 2000,
      installId: 'inst-2',
      target: 'prod',
      config: 'ferry.yaml',
      loaded: false,
    }) as Task
    tasks.push(t)
    try {
      await reconcileInstallTask(t)
      expect(t.loaded).toBe(false)
      expect(t.status).toBe('ok')
      expect(t.error).toBeUndefined()
      expect(t.detailLoadError).toContain('disk io error')
      expect(savedRecords).toHaveLength(0)

      // 用户点击「重新读取」：不应把旧的「桌面版关闭」错误回填到已 ok 的任务上，且应自动补写完整日志
      failShow = false
      const ok = await loadTaskDetail(t)
      expect(ok).toBe(true)
      expect(t.status).toBe('ok')
      expect(t.error).toBeUndefined()
      expect(t.lines).toHaveLength(1)
      await vi.waitFor(() => expect(savedRecords).toHaveLength(1))
      expect((savedRecords[0].lines as unknown[]).length).toBe(1)
      expect(savedRecords[0].status).toBe('ok')
    } finally {
      const idx = tasks.indexOf(t)
      if (idx >= 0) tasks.splice(idx, 1)
    }
  })

  it('reconcileInstallTask 在加载详情期间若任务已被清除，不再回写复活', async () => {
    const savedRecords: unknown[] = []
    let resolveShow!: (v: unknown) => void
    const showPromise = new Promise((r) => { resolveShow = r })
    vi.mocked(ferryMod.call).mockImplementation(async (args, env) => {
      if (args[0] === 'software' && args[1] === 'status') {
        return { phase: '完成', status: 'ok' } as never
      }
      if (args[0] === 'task-history' && args[1] === 'show') {
        return (await showPromise) as never
      }
      if (args[0] === 'task-history' && args[1] === 'save') {
        savedRecords.push(JSON.parse(env!.FERRY_TASK_VALUE))
        return { removed: [] } as never
      }
      return { removed: [] } as never
    })
    const t = reactive<Task>({
      id: 8803,
      hid: 'f19-deleted-during-reconcile',
      title: '安装 MySQL',
      status: 'interrupted',
      lines: [],
      startedAt: 1000,
      endedAt: 2000,
      lastAt: 2000,
      installId: 'inst-3',
      target: 'prod',
      config: 'ferry.yaml',
      loaded: false,
    }) as Task
    tasks.push(t)
    const p = reconcileInstallTask(t)
    await Promise.resolve()
    await Promise.resolve()
    // 模拟用户在对账期间点击「清除已完成」移除了该任务
    tasks.splice(tasks.indexOf(t), 1)
    resolveShow({ lines: [{ kind: 'info', msg: 'log' }] })
    await p
    expect(savedRecords).toHaveLength(0)
  })
})
