// 平台与引擎特性检测（macOS / WebKit 适配），所有判断函数都支持入参以便单测覆盖。

interface NavigatorLike {
  platform?: string
  userAgent?: string
  userAgentData?: { platform?: string }
}

function defaultNavigator(): NavigatorLike | undefined {
  return typeof navigator !== 'undefined' ? (navigator as NavigatorLike) : undefined
}

export function detectMac(nav: NavigatorLike | undefined = defaultNavigator()): boolean {
  if (!nav) return false
  const raw = `${nav.userAgentData?.platform ?? ''} ${nav.platform ?? ''} ${nav.userAgent ?? ''}`
  return /\b(mac|macos|macintel|macintosh|darwin)\b/i.test(raw)
}

/** 是否为 Safari / macOS WKWebView（AppleWebKit 且非 Chromium 派生引擎）。 */
export function detectWebKit(nav: NavigatorLike | undefined = defaultNavigator()): boolean {
  const ua = nav?.userAgent ?? ''
  if (!ua || !/AppleWebKit/i.test(ua)) return false
  return !/(Chrome|Chromium|Edg|EdgA|EdgiOS|CriOS|OPR|Android)/i.test(ua)
}

/** WebKit / WKWebView 不支持在 backdrop-filter 中使用 SVG url(#...) 位移滤镜。 */
export function supportsSvgBackdropFilter(nav: NavigatorLike | undefined = defaultNavigator()): boolean {
  return !detectWebKit(nav)
}

export const isMac = detectMac()
export const isWebKit = detectWebKit()

export function modLabel(winKey: string, macKey: string, macOS = isMac): string {
  return macOS ? macKey : winKey
}

export interface KeyEventLike {
  type: string
  key: string
  ctrlKey: boolean
  altKey: boolean
  metaKey: boolean
  shiftKey: boolean
}

/**
 * 终端（xterm.js）快捷键分流：
 * - macOS：⌘C 复制、⌘V 粘贴；Ctrl+C 始终交给终端发送 SIGINT（即使当前有选中文本）。
 * - Windows / Linux：有选区时 Ctrl+C 复制（无选区仍发 SIGINT）、Ctrl+Shift+C 复制、Ctrl+V / Ctrl+Shift+V 粘贴。
 */
export function terminalKeyAction(e: KeyEventLike, hasSelection: boolean, macOS = isMac): 'copy' | 'paste' | 'passthrough' {
  if (e.type !== 'keydown' || e.altKey) return 'passthrough'
  const k = e.key.toLowerCase()
  if (macOS) {
    if (!e.metaKey || e.ctrlKey) return 'passthrough'
    if (k === 'c' && (e.shiftKey || hasSelection)) return 'copy'
    if (k === 'v') return 'paste'
    return 'passthrough'
  }
  if (!e.ctrlKey || e.metaKey) return 'passthrough'
  if (k === 'c' && (e.shiftKey || hasSelection)) return 'copy'
  if (k === 'v') return 'paste'
  return 'passthrough'
}
