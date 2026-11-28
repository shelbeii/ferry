// AI 助手流式动效目录、规范化与自适应变速缓冲算法（Adaptive Stream Pacer）。
// 适配慢速推理、标准流式、极速 Flash（200+ 字/s）以及中转攒包等不同模型输出特征。

export type AiStreamEffect = 'laser' | 'arc' | 'ink-float' | 'decode' | 'none'

export const DEFAULT_AI_STREAM_EFFECT: AiStreamEffect = 'laser'

export interface AiStreamEffectDef {
  id: AiStreamEffect
  label: string
  summary: string
  badge?: string
  usesCanvas?: boolean
}

export const AI_STREAM_EFFECTS: readonly AiStreamEffectDef[] = [
  {
    id: 'laser',
    label: '激光蚀刻',
    summary: '灼热焦点逐字刻写，落点迸出微火星粒子并冷却定型',
    badge: '默认',
    usesCanvas: true,
  },
  {
    id: 'arc',
    label: '神经电弧',
    summary: '字间实时跃迁微电弧 + 瞬态充能光晕，科幻感拉满',
    usesCanvas: true,
  },
  {
    id: 'ink-float',
    label: '墨韵磁浮',
    summary: '柔焦墨雾渐显尾迹 + 轻盈微弹上浮，长文阅读最护眼',
  },
  {
    id: 'decode',
    label: '量子解码',
    summary: '中英等宽乱码高速破译定格，运维极客终端风格',
  },
  {
    id: 'none',
    label: '关闭动画',
    summary: '文字直接即时显示，零额外动效开销',
  },
] as const

const VALID_EFFECTS = new Set<string>(AI_STREAM_EFFECTS.map((e) => e.id))

export function isAiStreamEffect(value: unknown): value is AiStreamEffect {
  return typeof value === 'string' && VALID_EFFECTS.has(value)
}

export function normalizeAiStreamEffect(value: unknown): AiStreamEffect {
  return isAiStreamEffect(value) ? value : DEFAULT_AI_STREAM_EFFECT
}

export function effectUsesCanvas(effect: AiStreamEffect): boolean {
  return effect === 'laser' || effect === 'arc'
}

/**
 * 将文本切分为流式最小视觉单元：
 * - 中文/全角字符逐字切分；
 * - 英文/数字/路径保持短词不断裂（防止 inline-block 动效把单词拆散）；超长无空格串按 6 字符切分避免整行突现；
 * - 保留换行与空白，兼容代理对 / Emoji。
 */
export function tokenizeStreamUnits(text: string): string[] {
  if (!text) return []
  const raw = text.match(/\n|\s+|[A-Za-z0-9._:/#-]+|./gu)
  if (!raw) return []
  const out: string[] = []
  for (const part of raw) {
    if (part.length > 8 && /^[A-Za-z0-9._:/#-]+$/.test(part)) {
      for (let i = 0; i < part.length; i += 6) out.push(part.slice(i, i + 6))
    } else {
      out.push(part)
    }
  }
  return out
}

export interface PacerStep {
  emitCount: number
  nextCarry: number
  staggerStepMs: number
  targetRate: number
}

/**
 * 自适应流速步进计算：
 * - 慢速模型（低积压）：按保底流速 26 单元/s 匀速吐出，抹平网络抖动停顿；
 * - 中转攒包 / 极速 Flash（高积压）：按 backlog * gain 比例追赶，不落后模型；
 * - 同帧吐出多单元时计算极短微错峰 staggerStepMs，保持连续逐字波浪感；
 * - 超大一次性输出（>260 单元）：进一步提高追赶系数，确保 300ms 内顺畅消化。
 */
export function computePacerStep(backlog: number, dtSec: number, draining: boolean, carry: number): PacerStep {
  if (backlog <= 0) return { emitCount: 0, nextCarry: 0, staggerStepMs: 0, targetRate: 0 }
  const dt = Math.min(0.05, Math.max(0.004, dtSec))
  const gain = backlog > 260 ? 14 : draining ? 12.5 : 7.0
  const targetRate = 26 + backlog * gain
  const total = carry + targetRate * dt
  const emitCount = Math.min(backlog, Math.max(1, Math.floor(total)))
  const nextCarry = Math.max(0, total - emitCount)
  const staggerStepMs = emitCount > 1 ? Math.min(16, Math.round(48 / emitCount)) : 0
  return { emitCount, nextCarry, staggerStepMs, targetRate }
}

export interface StreamPacerClock {
  now: () => number
  request: (cb: (ts: number) => void) => number
  cancel: (id: number) => void
}

const defaultClock: StreamPacerClock = {
  now: () => (typeof performance !== 'undefined' ? performance.now() : Date.now()),
  request: (cb) => requestAnimationFrame(cb),
  cancel: (id) => cancelAnimationFrame(id),
}

export interface StreamPacer {
  push: (chunk: string) => void
  /** 立即释放全部缓冲内容（用于工具调用切换、停止或非动画模式） */
  flush: () => void
  /** 标记上游结束，加速平滑收尾 */
  finish: () => void
  /** 丢弃缓冲并停止帧循环 */
  reset: () => void
  readonly pending: number
}

export function createStreamPacer(
  onEmit: (delta: string, staggerStepMs: number) => void,
  onDrained?: () => void,
  clock: StreamPacerClock = defaultClock,
): StreamPacer {
  let queue: string[] = []
  let rafId: number | undefined
  let lastTs = 0
  let carry = 0
  let draining = false

  function stopFrame() {
    if (rafId !== undefined) {
      clock.cancel(rafId)
      rafId = undefined
    }
  }

  function tick(ts: number) {
    rafId = undefined
    const dtSec = lastTs > 0 ? (ts - lastTs) / 1000 : 1 / 60
    lastTs = ts
    if (queue.length > 0) {
      const step = computePacerStep(queue.length, dtSec, draining, carry)
      carry = step.nextCarry
      if (step.emitCount > 0) {
        const delta = queue.splice(0, step.emitCount).join('')
        onEmit(delta, step.staggerStepMs)
      }
    }
    if (queue.length > 0) {
      rafId = clock.request(tick)
    } else {
      carry = 0
      lastTs = 0
      if (draining) {
        draining = false
        onDrained?.()
      }
    }
  }

  function wake() {
    if (rafId === undefined) {
      lastTs = clock.now()
      rafId = clock.request(tick)
    }
  }

  return {
    push(chunk: string) {
      if (!chunk) return
      draining = false
      const units = tokenizeStreamUnits(chunk)
      for (const u of units) queue.push(u)
      wake()
    },
    flush() {
      stopFrame()
      carry = 0
      lastTs = 0
      draining = false
      if (queue.length > 0) {
        const all = queue.join('')
        queue = []
        onEmit(all, 0)
      }
    },
    finish() {
      draining = true
      if (queue.length > 0) wake()
      else {
        draining = false
        onDrained?.()
      }
    },
    reset() {
      stopFrame()
      queue = []
      carry = 0
      lastTs = 0
      draining = false
    },
    get pending() {
      return queue.length
    },
  }
}
