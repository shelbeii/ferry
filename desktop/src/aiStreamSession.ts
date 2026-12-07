// AI 助手流式内容会话调度器：统一管理思考过程（thinking）与正文回复（text）的缓冲、切段与收尾，
// 严格分离「只改条目状态（closeStreamingItems）」与「冲刷缓冲队列（flush）」，避免在 streamPacer 逐字吐出时
// 发生重入 flush 导致首字之后被提前截断成独立回复卡片。

import { createStreamPacer, type StreamPacerClock } from './aiStreamEffect'

export type AiStreamKind = 'text' | 'thinking'

export interface StreamableAiItem {
  kind: string
  text?: string
  streaming?: boolean
  startedAt?: number
  durationMs?: number
  fresh?: boolean
}

export interface AiStreamSessionOptions<T extends StreamableAiItem> {
  getItems: () => T[]
  setItems: (next: T[]) => void
  usePacer: () => boolean
  onStagger?: (ms: number) => void
  onResetAnchor?: () => void
  onUpdated?: () => void
  createItem: (kind: AiStreamKind, text: string, streaming: boolean, startedAt: number) => T
  now?: () => number
  clock?: StreamPacerClock
  batchMs?: number
}

export interface AiStreamSession {
  enqueue: (kind: AiStreamKind, chunk: string) => void
  flush: () => void
  finish: () => void
  commitText: (fullText: string) => void
  reset: () => void
}

export function createAiStreamSession<T extends StreamableAiItem>(options: AiStreamSessionOptions<T>): AiStreamSession {
  const now = options.now ?? (() => Date.now())
  const batchMs = options.batchMs ?? 50
  let streamKind: AiStreamKind | '' = ''
  let streamBuf = ''
  let streamTimer: ReturnType<typeof setTimeout> | undefined

  function cancelBatchTimer() {
    if (streamTimer !== undefined) {
      clearTimeout(streamTimer)
      streamTimer = undefined
    }
  }

  /** 只收敛当前仍标记为 streaming 的条目状态，绝不反调 flush()，彻底消除重入拆段。 */
  function closeStreamingItems() {
    const items = options.getItems()
    const ts = now()
    let hasEmptyText = false
    for (const it of items) {
      if (it.streaming) {
        it.streaming = false
        if (it.kind === 'thinking' && it.startedAt) it.durationMs = Math.max(0, ts - it.startedAt)
        // 只剩空白的半段回答不留
        if (it.kind === 'text' && !it.text?.trim()) {
          it.text = ''
          hasEmptyText = true
        }
      }
    }
    if (hasEmptyText) {
      options.setItems(items.filter((it) => !(it.kind === 'text' && !it.text)))
    }
  }

  function applyDelta(kind: AiStreamKind, chunk: string, staggerMs: number) {
    if (!chunk) return
    options.onStagger?.(staggerMs)
    const items = options.getItems()
    const last = items[items.length - 1]
    if (last?.kind === kind && last.streaming) {
      last.text = (last.text ?? '') + chunk
    } else {
      closeStreamingItems()
      options.onResetAnchor?.()
      options.getItems().push(options.createItem(kind, chunk, true, now()))
    }
    options.onUpdated?.()
  }

  const pacer = createStreamPacer(
    (delta, staggerMs) => {
      if (!streamKind) return
      applyDelta(streamKind, delta, staggerMs)
    },
    undefined,
    options.clock,
  )

  function flush() {
    cancelBatchTimer()
    if (pacer.pending > 0) {
      pacer.flush()
    }
    const kind = streamKind
    const chunk = streamBuf
    streamKind = ''
    streamBuf = ''
    if (chunk && kind) {
      applyDelta(kind, chunk, 0)
    }
  }

  function finish() {
    flush()
    closeStreamingItems()
  }

  function enqueue(kind: AiStreamKind, chunk: string) {
    if (!chunk) return
    if (streamKind && streamKind !== kind) {
      finish()
      options.onResetAnchor?.()
    }
    streamKind = kind
    if (!options.usePacer()) {
      // 运行中若从动效切回无动效，先按原顺序释放 pacer 里残留的单元
      if (pacer.pending > 0) pacer.flush()
      streamBuf += chunk
      if (streamTimer === undefined) {
        streamTimer = setTimeout(flush, batchMs)
      }
      return
    }
    // 运行中若从无动效切回动效，先释放已有批量缓冲，保持内容严格有序
    if (streamBuf) {
      cancelBatchTimer()
      const buffered = streamBuf
      streamBuf = ''
      applyDelta(kind, buffered, 0)
    }
    pacer.push(chunk)
  }

  function commitText(fullText: string) {
    flush()
    const items = options.getItems()
    const last = items[items.length - 1]
    if (last?.kind === 'text' && last.streaming) {
      last.text = fullText
      last.streaming = false
    } else {
      closeStreamingItems()
      options.getItems().push(options.createItem('text', fullText, false, now()))
    }
    finish()
  }

  function reset() {
    cancelBatchTimer()
    pacer.reset()
    streamKind = ''
    streamBuf = ''
    options.onStagger?.(0)
  }

  return { enqueue, flush, finish, commitText, reset }
}
