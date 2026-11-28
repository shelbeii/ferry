import { describe, expect, it, vi } from 'vitest'
import {
  AI_STREAM_EFFECTS,
  DEFAULT_AI_STREAM_EFFECT,
  computePacerStep,
  createStreamPacer,
  effectUsesCanvas,
  normalizeAiStreamEffect,
  tokenizeStreamUnits,
} from './aiStreamEffect'

describe('AI 流式动效目录与规范化', () => {
  it('默认使用激光蚀刻，仅放行 4 套成品动效与关闭项', () => {
    expect(DEFAULT_AI_STREAM_EFFECT).toBe('laser')
    expect(AI_STREAM_EFFECTS.map((e) => e.id)).toEqual(['laser', 'arc', 'ink-float', 'decode', 'none'])
    expect(normalizeAiStreamEffect(undefined)).toBe('laser')
    expect(normalizeAiStreamEffect('')).toBe('laser')
    expect(normalizeAiStreamEffect('unknown')).toBe('laser')
    expect(normalizeAiStreamEffect('arc')).toBe('arc')
    expect(normalizeAiStreamEffect('ink-float')).toBe('ink-float')
    expect(normalizeAiStreamEffect('decode')).toBe('decode')
    expect(normalizeAiStreamEffect('none')).toBe('none')
    expect(effectUsesCanvas('laser')).toBe(true)
    expect(effectUsesCanvas('arc')).toBe(true)
    expect(effectUsesCanvas('ink-float')).toBe(false)
    expect(effectUsesCanvas('decode')).toBe(false)
    expect(effectUsesCanvas('none')).toBe(false)
  })
})

describe('流式切分与自适应变速缓冲', () => {
  it('中文逐字切分、短英文词不断裂、超长路径分段、保留换行和 Emoji', () => {
    expect(tokenizeStreamUnits('检查 api 状态\n42%')).toEqual(['检', '查', ' ', 'api', ' ', '状', '态', '\n', '42', '%'])
    const longPath = tokenizeStreamUnits('/var/log/ferry-service.log')
    expect(longPath.every((u) => u.length <= 6)).toBe(true)
    expect(longPath.join('')).toBe('/var/log/ferry-service.log')
    expect(tokenizeStreamUnits('🔥ok')).toEqual(['🔥', 'ok'])
  })

  it('按积压量自适应提速并在单帧多字时给出微错峰延迟', () => {
    const slow = computePacerStep(2, 1 / 60, false, 0)
    expect(slow.emitCount).toBe(1)
    expect(slow.staggerStepMs).toBe(0)

    const burst = computePacerStep(40, 1 / 60, false, 0)
    expect(burst.emitCount).toBeGreaterThanOrEqual(4)
    expect(burst.staggerStepMs).toBeGreaterThan(0)
    expect(burst.staggerStepMs).toBeLessThanOrEqual(16)

    const huge = computePacerStep(400, 1 / 60, false, 0)
    expect(huge.emitCount).toBeGreaterThan(burst.emitCount)
  })

  it('中转攒包输入时按帧平滑吐出，支持 finish 加速收尾与 flush 立即清空', () => {
    let now = 0
    const frames: Array<(ts: number) => void> = []
    const clock = {
      now: () => now,
      request: (cb: (ts: number) => void) => {
        frames.push(cb)
        return frames.length
      },
      cancel: () => {
        frames.length = 0
      },
    }
    const emitted: string[] = []
    const drained = vi.fn()
    const pacer = createStreamPacer((d) => emitted.push(d), drained, clock)

    const burstText = '所有核心服务运行状态正常没有发现异常重启或端口冲突情况'
    pacer.push(burstText)
    expect(pacer.pending).toBe(burstText.length)
    expect(frames.length).toBe(1)

    // 前 3 帧不会一次性把 25 字全蹦出来，而是逐帧平滑释放
    for (let i = 0; i < 3; i++) {
      now += 16.7
      frames.shift()!(now)
    }
    expect(emitted.join('').length).toBeGreaterThan(0)
    expect(emitted.join('').length).toBeLessThan(burstText.length)

    // finish 后继续跑帧，平滑收尾并回调 onDrained
    pacer.finish()
    let guard = 0
    while (frames.length && guard++ < 60) {
      now += 16.7
      frames.shift()!(now)
    }
    expect(emitted.join('')).toBe(burstText)
    expect(pacer.pending).toBe(0)
    expect(drained).toHaveBeenCalledOnce()

    // flush 立即吐出所有待发内容
    emitted.length = 0
    pacer.push('尾部补发')
    pacer.flush()
    expect(emitted.join('')).toBe('尾部补发')
    expect(pacer.pending).toBe(0)
  })
})
