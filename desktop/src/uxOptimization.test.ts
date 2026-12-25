import { describe, expect, it, vi } from 'vitest'
import { inOrder } from './platform'
import { formatTransferEta, trackTransfer } from './fileTransfer'
import { createTableViewLoader } from './dbTableLoad'

describe('inOrder 双优先级串行 IPC 队列', () => {
  it('高优 cancel/input 帧在串行排空时优先于排队的普通大帧，且同优先级严格 FIFO', async () => {
    const sent: string[] = []
    let releaseFirst!: () => void
    const firstGate = new Promise<void>((r) => { releaseFirst = r })

    const send = inOrder(async (raw) => {
      sent.push(JSON.parse(raw).op ?? JSON.parse(raw).tag)
      if (sent.length === 1) await firstGate
    })

    const p1 = send({ id: '1', tag: 'big-1' })
    const p2 = send({ id: '2', tag: 'big-2' })
    const p3 = send({ id: '3', op: 'cancel' })
    const p4 = send({ id: '4', op: 'input' })
    const p5 = send({ id: '5', tag: 'big-3' })

    releaseFirst()
    await Promise.all([p1, p2, p3, p4, p5])

    expect(sent).toEqual(['big-1', 'cancel', 'input', 'big-2', 'big-3'])
  })
})

describe('fileTransfer 速度与剩余时间计算', () => {
  it('按采样间隔平滑计算实时速度与 ETA，并在取消后冻结进度', async () => {
    vi.useFakeTimers()
    try {
      vi.setSystemTime(new Date('2026-12-25T10:00:00.000Z'))
      let resolveDone!: () => void
      const done = new Promise<{ ok: boolean }>((r) => { resolveDone = () => r({ ok: true }) })
      const job = trackTransfer('download', 'app.tar.gz', { done, kill: vi.fn().mockResolvedValue(undefined) }, vi.fn(), true)

      job.update('app.tar.gz', 1024 * 1024, 11 * 1024 * 1024)
      expect(job.speed).toBe(0)

      vi.advanceTimersByTime(1000)
      job.update('app.tar.gz', 3 * 1024 * 1024, 11 * 1024 * 1024)
      expect(job.speed).toBeGreaterThan(1_900_000)
      expect(job.eta).toContain('剩余约')

      expect(formatTransferEta(45)).toBe('剩余约 45 秒')
      expect(formatTransferEta(125)).toBe('剩余约 2 分 5 秒')

      void job.kill()
      job.update('app.tar.gz', 11 * 1024 * 1024, 11 * 1024 * 1024)
      expect(job.done).toBe(3 * 1024 * 1024)

      resolveDone()
      await done
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('createTableViewLoader 显式取消', () => {
  it('调用 cancel() 后立即中止在途 rows/info 请求并清除加载态', async () => {
    const cancelRows = vi.fn()
    const cancelInfo = vi.fn()
    const onRowsLoading = vi.fn()
    const onInfoLoading = vi.fn()
    const onRows = vi.fn()

    let resolveRows!: (v: never) => void
    const rowsPromise = new Promise<never>((r) => { resolveRows = r })
    const infoPromise = new Promise<never>(() => {})

    const loader = createTableViewLoader({
      fetchRows: () => ({ done: rowsPromise, cancel: cancelRows }),
      fetchInfo: () => ({ done: infoPromise, cancel: cancelInfo }),
      getInfo: () => null,
      onRows,
      onRowsError: vi.fn(),
      onRowsLoading,
      onInfo: vi.fn(),
      onInfoError: vi.fn(),
      onInfoLoading,
    })

    const loadP = loader.loadRows()
    loader.cancel()

    expect(cancelRows).toHaveBeenCalledTimes(1)
    expect(cancelInfo).toHaveBeenCalledTimes(1)
    expect(onRowsLoading).toHaveBeenLastCalledWith(false)
    expect(onInfoLoading).toHaveBeenLastCalledWith(false)

    // 过期响应到达时不得污染界面
    resolveRows({ columns: [], rows: [], ms: 1, sql: '' } as never)
    expect(await loadP).toBe(false)
    expect(onRows).not.toHaveBeenCalled()
  })
})
