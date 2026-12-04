import { reactive, ref } from 'vue'
import { bytes, ferry, isSecretKind, type FerryLine, type Running, type SpeedTestResult } from './ferry'
import { secretRequest, trustRequest } from './state'

export interface SpeedTestState {
  running: boolean
  canceling: boolean
  step: string
  percent: number
  result?: SpeedTestResult
  at?: number
  error?: string
  unknownHost?: boolean
}

export const speedTestStates = reactive<Record<string, SpeedTestState>>({})

/** 全局独立测速弹窗请求（供命令面板 Ctrl+K、连接右键菜单等任意位置呼出）。 */
export const speedTestDialog = ref<{ config: string; target: string; title?: string } | null>(null)

/** 当前视图激活的目标服务器（供 Ctrl+K 命令面板一键发起当前服务器测速）。 */
export const activeSpeedTarget = ref<{ config: string; target: string; title?: string } | null>(null)

const activeRuns = new Map<string, Running<SpeedTestResult>>()

export function speedTestKey(config: string, target: string): string {
  return `${config}|${target}`
}

export function getSpeedTestState(config: string, target: string): SpeedTestState {
  const k = speedTestKey(config, target)
  if (!speedTestStates[k]) {
    speedTestStates[k] = { running: false, canceling: false, step: '', percent: 0 }
  }
  return speedTestStates[k]
}

/** 将字节/秒格式化为人类可读速率与折算带宽（Mbps），便于对照云服务器带宽规格。 */
export function formatBandwidth(bps: number): { rate: string; mbps: string } {
  const safe = Math.max(0, Math.round(bps || 0))
  const rate = `${bytes(safe)}/s`
  const mbpsVal = (safe * 8) / 1_000_000
  const mbps = mbpsVal >= 10 ? `${mbpsVal.toFixed(1)} Mbps` : `${mbpsVal.toFixed(2)} Mbps`
  return { rate, mbps }
}

export async function runSpeedTest(config: string, target: string, streams?: number): Promise<SpeedTestResult | undefined> {
  if (!target) return undefined
  const k = speedTestKey(config, target)
  const st = getSpeedTestState(config, target)
  if (st.running) return undefined

  st.running = true
  st.canceling = false
  st.step = '正在连接服务器…'
  st.percent = 0
  st.error = undefined
  st.unknownHost = false

  const args = ['speedtest', target]
  if (config) args.push('-c', config)
  if (streams && streams >= 1) args.push('--streams', String(streams))

  const run = ferry<SpeedTestResult>(args, (l: FerryLine) => {
    if (st.canceling) return
    if (l.kind === 'step' && l.msg) {
      st.step = l.msg
    } else if (l.kind === 'progress') {
      if (l.label) st.step = l.label
      if (typeof l.done === 'number' && typeof l.total === 'number' && l.total > 0) {
        st.percent = Math.min(100, Math.max(st.percent, Math.round((l.done * 100) / l.total)))
      }
    }
  })
  activeRuns.set(k, run)

  try {
    const res = await run.done
    if (st.canceling) {
      st.error = undefined
      return undefined
    }
    if (res.ok && res.data) {
      st.result = res.data
      st.at = Date.now()
      st.percent = 100
      st.error = undefined
      st.unknownHost = false
      return res.data
    }
    const d = res.detail
    const unknownHost = d?.kind === 'unknown-host' || (!d && !!res.error?.includes('未知主机'))
    st.error = res.error || '网络测速失败'
    st.unknownHost = unknownHost
    if (unknownHost) {
      trustRequest.value = { target: d?.target || target, config: config || undefined, retry: () => void runSpeedTest(config, target, streams) }
    } else if (d && isSecretKind(d.kind)) {
      secretRequest.value = { detail: d, config, retry: () => void runSpeedTest(config, target, streams) }
    }
    return undefined
  } finally {
    if (activeRuns.get(k) === run) {
      activeRuns.delete(k)
      st.running = false
      st.canceling = false
    }
  }
}

export async function cancelSpeedTest(config: string, target: string): Promise<void> {
  const k = speedTestKey(config, target)
  const run = activeRuns.get(k)
  const st = speedTestStates[k]
  if (!run || !st || st.canceling) return
  st.canceling = true
  st.step = '正在停止测速…'
  await run.kill()
}
