import { describe, expect, it, vi } from 'vitest'
import { createAiStreamSession, type StreamableAiItem } from './aiStreamSession'

function makeFakeClock() {
  let now = 0
  const frames: Array<(ts: number) => void> = []
  return {
    clock: {
      now: () => now,
      request: (cb: (ts: number) => void) => {
        frames.push(cb)
        return frames.length
      },
      cancel: () => {
        frames.length = 0
      },
    },
    step(ms = 16.7) {
      now += ms
      const fn = frames.shift()
      fn?.(now)
    },
    drain(maxSteps = 80) {
      let guard = 0
      while (frames.length && guard++ < maxSteps) {
        this.step()
      }
    },
    get pendingFrames() {
      return frames.length
    },
  }
}

describe('AI 流式会话调度器（aiStreamSession）', () => {
  it('思考结束后首包输出多字中文词（如“统计”）时，不会因重入 flush 把第二字拆成独立气泡', () => {
    const fake = makeFakeClock()
    let wall = 1000
    let items: StreamableAiItem[] = []
    const session = createAiStreamSession({
      getItems: () => items,
      setItems: (next) => { items = next },
      usePacer: () => true,
      createItem: (kind, text, streaming, startedAt) => ({ kind, text, streaming, startedAt, fresh: true }),
      now: () => wall,
      clock: fake.clock,
    })

    // 1. 模型先流式输出思考过程
    session.enqueue('thinking', '正在核实 nginx 多 worker 共享内存情况')
    fake.step()
    fake.step()

    // 2. 5.6 秒后思考结束，模型首个回答分片送来 2 字词「统计」
    wall += 5600
    session.enqueue('text', '统计')
    // 思考条目此时已经完整冲刷并收尾
    expect(items).toHaveLength(1)
    expect(items[0].kind).toBe('thinking')
    expect(items[0].streaming).toBe(false)
    expect(items[0].text).toBe('正在核实 nginx 多 worker 共享内存情况')
    expect(items[0].durationMs).toBe(5600)

    // 3. pacer 第一帧只吐出首字「统」，队列里还剩「计」——绝不能触发重入把「计」单独冻结成一条消息
    fake.step()
    expect(items).toHaveLength(2)
    expect(items[1]).toMatchObject({ kind: 'text', text: '统', streaming: true })

    // 4. 后续继续送入正文分片并吐完
    session.enqueue('text', '完成。内存汇总如下。')
    fake.drain()
    expect(items).toHaveLength(2)
    expect(items[1]).toMatchObject({ kind: 'text', text: '统计完成。内存汇总如下。', streaming: true })

    // 5. 最终完整 text 事件到达：原地替换并结束，不会留下孤立单字「计」卡片
    session.commitText('统计完成。内存汇总如下。')
    expect(items).toHaveLength(2)
    expect(items[0].kind).toBe('thinking')
    expect(items[1]).toMatchObject({ kind: 'text', text: '统计完成。内存汇总如下。', streaming: false })
  })

  it('即使 thinking 队列早已自然吐完、最后一条仍是 streaming 态，进入 text 首帧也不会拆分字符', () => {
    const fake = makeFakeClock()
    let items: StreamableAiItem[] = []
    const session = createAiStreamSession({
      getItems: () => items,
      setItems: (next) => { items = next },
      usePacer: () => true,
      createItem: (kind, text, streaming, startedAt) => ({ kind, text, streaming, startedAt, fresh: true }),
      now: () => 2000,
      clock: fake.clock,
    })

    session.enqueue('thinking', '先看一下进程')
    fake.drain()
    expect(items).toHaveLength(1)
    expect(items[0].streaming).toBe(true)

    // 直接切到正文
    session.enqueue('text', '统计完成')
    fake.step()
    fake.step()
    expect(items).toHaveLength(2)
    expect(items[0].streaming).toBe(false)
    expect(items[1].kind).toBe('text')
    expect(items[1].text).toBe('统计')

    session.commitText('统计完成')
    expect(items).toHaveLength(2)
    expect(items[1]).toMatchObject({ kind: 'text', text: '统计完成', streaming: false })
  })

  it('首包 delta 尚未跑完第一帧就收到完整 text 时，仍只生成一条完整回复', () => {
    const fake = makeFakeClock()
    let items: StreamableAiItem[] = []
    const session = createAiStreamSession({
      getItems: () => items,
      setItems: (next) => { items = next },
      usePacer: () => true,
      createItem: (kind, text, streaming, startedAt) => ({ kind, text, streaming, startedAt, fresh: true }),
      now: () => 3000,
      clock: fake.clock,
    })

    session.enqueue('thinking', '快速推理')
    session.enqueue('text', '统计')
    // 未等 RAF 触发即收到最终 text
    session.commitText('统计完成。')

    expect(items).toHaveLength(2)
    expect(items[0]).toMatchObject({ kind: 'thinking', text: '快速推理', streaming: false })
    expect(items[1]).toMatchObject({ kind: 'text', text: '统计完成。', streaming: false })
  })

  it('只有空白字符的流式正文在调用工具收尾时会被自动丢弃', () => {
    const fake = makeFakeClock()
    let items: StreamableAiItem[] = []
    const session = createAiStreamSession({
      getItems: () => items,
      setItems: (next) => { items = next },
      usePacer: () => true,
      createItem: (kind, text, streaming, startedAt) => ({ kind, text, streaming, startedAt, fresh: true }),
      now: () => 4000,
      clock: fake.clock,
    })

    session.enqueue('text', '  \n  ')
    fake.drain()
    expect(items).toHaveLength(1)
    session.finish()
    expect(items).toHaveLength(0)
  })

  it('无动画模式与动效模式中途切换时保持严格 FIFO 顺序', () => {
    vi.useFakeTimers()
    try {
      const fake = makeFakeClock()
      let animated = false
      let items: StreamableAiItem[] = []
      const session = createAiStreamSession({
        getItems: () => items,
        setItems: (next) => { items = next },
        usePacer: () => animated,
        createItem: (kind, text, streaming, startedAt) => ({ kind, text, streaming, startedAt, fresh: true }),
        now: () => 5000,
        clock: fake.clock,
      })

      session.enqueue('text', '第一段')
      animated = true
      session.enqueue('text', '第二段')
      fake.step()
      animated = false
      session.enqueue('text', '第三段')
      session.finish()

      expect(items).toHaveLength(1)
      expect(items[0]).toMatchObject({ kind: 'text', text: '第一段第二段第三段', streaming: false })
    } finally {
      vi.useRealTimers()
    }
  })
})
