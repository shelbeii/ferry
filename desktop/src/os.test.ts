import { describe, expect, it } from 'vitest'
import { detectMac, detectWebKit, modLabel, supportsSvgBackdropFilter, terminalKeyAction } from './os'

describe('os 与 WebKit 特性检测', () => {
  const macWKWebView = {
    platform: 'MacIntel',
    userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)',
  }
  const winWebView2 = {
    platform: 'Win32',
    userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 Edg/134.0.0.0',
  }

  it('准确区分 macOS WKWebView 与 Windows WebView2', () => {
    expect(detectMac(macWKWebView)).toBe(true)
    expect(detectWebKit(macWKWebView)).toBe(true)
    expect(supportsSvgBackdropFilter(macWKWebView)).toBe(false)

    expect(detectMac(winWebView2)).toBe(false)
    expect(detectWebKit(winWebView2)).toBe(false)
    expect(supportsSvgBackdropFilter(winWebView2)).toBe(true)
  })

  it('按系统选择快捷键提示文本', () => {
    expect(modLabel('Ctrl+S', '⌘S', true)).toBe('⌘S')
    expect(modLabel('Ctrl+S', '⌘S', false)).toBe('Ctrl+S')
  })

  it('macOS 终端 Ctrl+C 始终透传 SIGINT，⌘C/⌘V 负责复制粘贴', () => {
    const key = (over: Partial<Parameters<typeof terminalKeyAction>[0]>) => ({
      type: 'keydown', key: 'c', ctrlKey: false, altKey: false, metaKey: false, shiftKey: false, ...over,
    })
    // macOS：即使有选区，Ctrl+C 也不拦成复制
    expect(terminalKeyAction(key({ ctrlKey: true, key: 'c' }), true, true)).toBe('passthrough')
    expect(terminalKeyAction(key({ metaKey: true, key: 'c' }), true, true)).toBe('copy')
    expect(terminalKeyAction(key({ metaKey: true, key: 'c' }), false, true)).toBe('passthrough')
    expect(terminalKeyAction(key({ metaKey: true, key: 'v' }), false, true)).toBe('paste')

    // Windows：有选区时 Ctrl+C 复制，无选区透传 SIGINT
    expect(terminalKeyAction(key({ ctrlKey: true, key: 'c' }), true, false)).toBe('copy')
    expect(terminalKeyAction(key({ ctrlKey: true, key: 'c' }), false, false)).toBe('passthrough')
    expect(terminalKeyAction(key({ ctrlKey: true, shiftKey: true, key: 'c' }), false, false)).toBe('copy')
    expect(terminalKeyAction(key({ ctrlKey: true, key: 'v' }), false, false)).toBe('paste')
  })
})
