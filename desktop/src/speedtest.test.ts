import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { FerryLine, FerryResult, SpeedTestResult } from './ferry'

let onLine: ((l: FerryLine) => void) | undefined
let finishDone: ((r: FerryResult<SpeedTestResult>) => void) | undefined
const killMock = vi.fn(async () => {
  finishDone?.({ ok: false, error: '已取消' })
})
const capturedArgs: string[][] = []

vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  ferry: (args: string[], cb?: (l: FerryLine) => void) => {
    capturedArgs.push(args)
    onLine = cb
    return {
      done: new Promise<FerryResult<SpeedTestResult>>((r) => (finishDone = r)),
      kill: killMock,
    }
  },
  call: async () => ({ removed: [] }),
}))
vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })

const { trustRequest } = await import('./state')
const { cancelSpeedTest, formatBandwidth, getSpeedTestState, runSpeedTest, speedTestStates } = await import('./speedtest')

beforeEach(() => {
  capturedArgs.length = 0
  killMock.mockClear()
  trustRequest.value = null
  for (const k of Object.keys(speedTestStates)) delete speedTestStates[k]
})

describe('网络测速状态与格式化', () => {
  it('同时格式化传输速率与折算带宽 Mbps', () => {
    expect(formatBandwidth(51_200)).toEqual({ rate: '50 KB/s', mbps: '0.41 Mbps' })
    expect(formatBandwidth(12_582_912)).toEqual({ rate: '12.0 MB/s', mbps: '100.7 Mbps' })
  })

  it('实时推进测速阶段进度并缓存最终测速报告', async () => {
    const p = runSpeedTest('D:/demo/ferry.yaml', 'group-172', 12)
    const st = getSpeedTestState('D:/demo/ferry.yaml', 'group-172')
    expect(st.running).toBe(true)
    expect(capturedArgs[0]).toEqual(['speedtest', 'group-172', '-c', 'D:/demo/ferry.yaml', '--streams', '12'])

    onLine!({ kind: 'step', msg: '测试单路上传速度…' })
    onLine!({ kind: 'progress', label: '测试单路上传速度…', done: 25, total: 100 })
    expect(st.step).toBe('测试单路上传速度…')
    expect(st.percent).toBe(25)

    const mockRes: SpeedTestResult = {
      target: 'group-172',
      host: '172.22.18.28',
      rttMinMs: 32.1,
      rttAvgMs: 35.4,
      rttMaxMs: 41.2,
      jitterMs: 3.1,
      uploadSingleBps: 52_000,
      uploadMultiBps: 410_000,
      streams: 12,
      configuredStreams: 12,
      multiGain: 7.88,
      downloadBps: 2_400_000,
      durationMs: 5800,
      advice: '检测到单连接限速',
    }
    finishDone!({ ok: true, data: mockRes })
    const got = await p
    expect(got).toEqual(mockRes)
    expect(st.running).toBe(false)
    expect(st.percent).toBe(100)
    expect(st.result?.multiGain).toBe(7.88)
    expect(st.error).toBeUndefined()
  })

  it('手动停止测速时立即取消且不残留错误提示', async () => {
    const p = runSpeedTest('D:/demo/ferry.yaml', 'node-1')
    const st = getSpeedTestState('D:/demo/ferry.yaml', 'node-1')
    onLine!({ kind: 'progress', label: '测试下载速度…', done: 75, total: 100 })

    await cancelSpeedTest('D:/demo/ferry.yaml', 'node-1')
    await p
    expect(killMock).toHaveBeenCalledTimes(1)
    expect(st.running).toBe(false)
    expect(st.canceling).toBe(false)
    expect(st.error).toBeUndefined()
  })

  it('遇到未知主机公钥时弹出主机核对请求并挂载重试回调', async () => {
    const p = runSpeedTest('D:/demo/ferry.yaml', 'new-srv')
    finishDone!({ ok: false, error: '未知主机', detail: { kind: 'unknown-host', target: 'new-srv' } })
    await p
    const st = getSpeedTestState('D:/demo/ferry.yaml', 'new-srv')
    expect(st.unknownHost).toBe(true)
    expect(trustRequest.value?.target).toBe('new-srv')
    expect(trustRequest.value?.retry).toBeTypeOf('function')
  })
})
