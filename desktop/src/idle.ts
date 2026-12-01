// requestIdleCallback 兼容封装：macOS 11–15.3 的 WKWebView（Safari < 18.4）未实现该接口，
// 不支持时自动降级到 setTimeout，避免按钮按压、面板缩放与模块预加载抛出 ReferenceError。

export type IdleHandle =
  | { kind: 'idle'; id: number }
  | { kind: 'timeout'; id: number }

export function scheduleIdle(cb: () => void, timeout = 300): IdleHandle {
  if (typeof globalThis.requestIdleCallback === 'function') {
    return { kind: 'idle', id: globalThis.requestIdleCallback(cb, { timeout }) }
  }
  return { kind: 'timeout', id: globalThis.setTimeout(cb, 0) as unknown as number }
}

export function cancelIdle(handle: IdleHandle | undefined): void {
  if (!handle) return
  if (handle.kind === 'idle' && typeof globalThis.cancelIdleCallback === 'function') {
    globalThis.cancelIdleCallback(handle.id)
    return
  }
  globalThis.clearTimeout(handle.id)
}
