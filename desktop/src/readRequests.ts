import { getCurrentScope, onScopeDispose, ref } from 'vue'
import { bytes, ferry, FerryError, type FerryLine } from './ferry'

export class ReadCanceled extends Error {
  constructor() { super('已取消读取') }
}

/** 只读请求期间的实时阶段说明与上传进度（例如首次连接时上传 agent）。 */
export interface ReadStatus {
  text?: string
  percent?: number
  done?: number
  total?: number
  label?: string
}

export interface ReadControl {
  /** 接收后台 ferry --json 的逐行输出，更新当前阶段文字、上传进度并续期空闲超时。 */
  onLine: (line: FerryLine) => void
  /** 通知当前请求仍有进展，重置空闲超时计时器。 */
  touch: () => void
}

function formatProgressText(label: string | undefined, done: number, total: number, percent?: number): string {
  const prefix = label === 'agent' ? '正在上传服务器组件 agent' : label ? `正在传输 ${label}` : '正在传输'
  if (total > 0) {
    const pct = percent ?? Math.min(100, Math.max(0, Math.round((done * 100) / total)))
    return `${prefix}：${pct}%（${bytes(done)} / ${bytes(total)}）`
  }
  return `${prefix}：${bytes(done)}`
}

/** 只读请求按目标独立等待；取消/超时不依赖后台命令能否及时收尾。 */
export function useReadRequests() {
  const loading = ref<Record<string, boolean>>({})
  const status = ref<Record<string, ReadStatus>>({})
  const entries = new Map<string, { cancel: () => void; promise: Promise<unknown> }>()

  function cancel(key: string) {
    const entry = entries.get(key)
    if (!entry) return
    entries.delete(key)
    delete loading.value[key]
    delete status.value[key]
    entry.cancel()
  }

  function run<T>(key: string, read: (signal: AbortSignal, control: ReadControl) => Promise<T>, options: {
    signal?: AbortSignal
    timeout?: number
    maxTimeout?: number
    timeoutMessage?: string
    onWarn?: (msg: string) => void
    onActivity?: () => void
  } = {}): Promise<T> {
    if (options.signal?.aborted) return Promise.reject(new ReadCanceled())
    const existing = entries.get(key)
    if (existing) return existing.promise as Promise<T>
    const controller = new AbortController()
    const signal = controller.signal
    const abort = () => controller.abort(new ReadCanceled())
    options.signal?.addEventListener('abort', abort, { once: true })
    const timeout = options.timeout ?? 60_000
    const maxTimeout = options.maxTimeout ?? Math.max(timeout * 5, 300_000)
    const onIdleTimeout = () => controller.abort(new Error(options.timeoutMessage ?? `读取超时（${timeout / 1000} 秒），请检查网络后重试`))
    let idleTimer = setTimeout(onIdleTimeout, timeout)
    const maxTimer = maxTimeout > timeout
      ? setTimeout(() => controller.abort(new Error(options.timeoutMessage ?? `读取超时（${Math.round(maxTimeout / 1000)} 秒），请检查网络后重试`)), maxTimeout)
      : undefined
    const aborted = new Promise<never>((_, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true }))
    const entry = { cancel: abort, promise: undefined as unknown as Promise<T> }
    const seenWarns = new Set<string>()
    const touch = () => {
      if (signal.aborted || entries.get(key) !== entry) return
      clearTimeout(idleTimer)
      idleTimer = setTimeout(onIdleTimeout, timeout)
      options.onActivity?.()
    }
    const onLine = (line: FerryLine) => {
      if (signal.aborted || entries.get(key) !== entry) return
      if (line.kind === 'step' || line.kind === 'info') {
        touch()
        if (line.msg) status.value[key] = { text: line.msg }
      } else if (line.kind === 'progress') {
        touch()
        const done = Math.max(0, line.done ?? 0)
        const total = Math.max(0, line.total ?? 0)
        const percent = total > 0 ? Math.min(100, Math.max(0, Math.round((done * 100) / total))) : undefined
        status.value[key] = {
          text: formatProgressText(line.label, done, total, percent),
          percent,
          done,
          total,
          label: line.label,
        }
      } else if (line.kind === 'audit-preview' && Array.isArray(line.data)) {
        touch()
      } else if (line.kind === 'warn') {
        touch()
        if (line.msg && !seenWarns.has(line.msg)) {
          seenWarns.add(line.msg)
          options.onWarn?.(line.msg)
        }
      }
    }
    loading.value[key] = true
    delete status.value[key]
    entry.promise = Promise.race([
      Promise.resolve().then(() => {
        if (signal.aborted) throw signal.reason
        return read(signal, { onLine, touch })
      }),
      aborted,
    ]).finally(() => {
      clearTimeout(idleTimer)
      if (maxTimer !== undefined) clearTimeout(maxTimer)
      options.signal?.removeEventListener('abort', abort)
      if (entries.get(key) === entry) {
        entries.delete(key)
        delete loading.value[key]
        delete status.value[key]
      }
    })
    entries.set(key, entry)
    return entry.promise
  }

  const cancelAll = () => { for (const key of entries.keys()) cancel(key) }
  if (getCurrentScope()) onScopeDispose(cancelAll)
  return { loading, status, run, cancel, cancelAll }
}

/** 取消只结束本次读取，不断开共享 SSH 连接，也不终止部署等其他请求。 */
export async function readCall<T>(args: string[], signal: AbortSignal, env: Record<string, string> = {}, onLine?: (line: FerryLine) => void): Promise<T> {
  if (signal.aborted) throw signal.reason
  const proc = ferry<T>(args, onLine, env)
  let stop!: () => void
  const aborted = new Promise<never>((_, reject) => {
    stop = () => {
      reject(signal.reason)
      void proc.kill().catch(() => undefined)
    }
    signal.addEventListener('abort', stop, { once: true })
  })
  try {
    const result = await Promise.race([proc.done, aborted])
    if (signal.aborted) throw signal.reason
    if (!result.ok) throw new FerryError(result.error ?? '读取失败', result.detail)
    return result.data as T
  } finally {
    signal.removeEventListener('abort', stop)
  }
}
