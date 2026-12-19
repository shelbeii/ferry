import { afterEach, describe, expect, it, vi } from 'vitest'
import { contentShapes } from './contentShapes'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

class FakeDOMRect {
  left: number
  top: number
  width: number
  height: number
  right: number
  bottom: number
  constructor(left = 0, top = 0, width = 0, height = 0) {
    this.left = left
    this.top = top
    this.width = width
    this.height = height
    this.right = left + width
    this.bottom = top + height
  }
}

class FakeNode {
  parentElement: FakeElement | null = null
  nodeValue: string | null = null
}

class FakeElement extends FakeNode {
  tagName: string
  type = ''
  value = ''
  placeholder = ''
  styleMap: Record<string, string>
  rect: FakeDOMRect
  children: FakeNode[] = []

  constructor(
    tagName: string,
    rect: FakeDOMRect,
    styleMap: Record<string, string> = {},
  ) {
    super()
    this.tagName = tagName.toUpperCase()
    this.rect = rect
    this.styleMap = {
      visibility: 'visible',
      opacity: '1',
      overflowX: 'visible',
      overflowY: 'visible',
      fontStyle: 'normal',
      fontWeight: '400',
      fontSize: '14px',
      fontFamily: 'sans-serif',
      paddingLeft: '8px',
      paddingRight: '8px',
      paddingTop: '4px',
      lineHeight: '20px',
      textAlign: 'left',
      borderTopLeftRadius: '4px',
      fill: 'currentColor',
      stroke: 'none',
      ...styleMap,
    }
  }

  append(node: FakeNode) {
    node.parentElement = this
    this.children.push(node)
    return node
  }

  contains(target: FakeNode | null): boolean {
    let cur: FakeNode | null = target
    while (cur) {
      if (cur === this) return true
      cur = cur.parentElement
    }
    return false
  }

  getBoundingClientRect() {
    return this.rect
  }

  querySelectorAll(selector: string): FakeElement[] {
    const out: FakeElement[] = []
    const walk = (el: FakeElement) => {
      for (const ch of el.children) {
        if (!(ch instanceof FakeElement)) continue
        if (selector.includes('input') && (ch.tagName === 'INPUT' || ch.tagName === 'TEXTAREA')) out.push(ch)
        else if (selector === 'svg' && ch.tagName === 'SVG') out.push(ch)
        walk(ch)
      }
    }
    walk(this)
    return out
  }
}

class FakeInput extends FakeElement {
  constructor(type: string, value: string, placeholder: string, rect: FakeDOMRect, styleMap?: Record<string, string>) {
    super('input', rect, styleMap)
    this.type = type
    this.value = value
    this.placeholder = placeholder
  }
}

function stubDom(root: FakeElement, textNodes: FakeNode[] = []) {
  vi.stubGlobal('DOMRect', FakeDOMRect)
  vi.stubGlobal('HTMLInputElement', FakeInput)
  vi.stubGlobal('HTMLTextAreaElement', class FakeTextArea extends FakeElement {})
  vi.stubGlobal('NodeFilter', { SHOW_TEXT: 4 })
  vi.stubGlobal('getComputedStyle', (el: FakeElement) => el.styleMap)
  let idx = 0
  vi.stubGlobal('document', {
    createTreeWalker: () => ({
      nextNode: () => textNodes[idx++] ?? null,
    }),
    createRange: () => ({
      selectNodeContents: () => {},
      setStart: () => {},
      setEnd: () => {},
      getClientRects: () => [new FakeDOMRect(120, 120, 80, 20)],
      getBoundingClientRect: () => new FakeDOMRect(120, 120, 80, 20),
      detach: () => {},
    }),
  })
  return root
}

describe('contentShapes 密码脱敏与可见性裁剪', () => {
  it('密码输入框绝不提取明文到粒子形状，仅按掩码圆点采样', () => {
    const dialog = new FakeElement('div', new FakeDOMRect(100, 100, 400, 300), { opacity: '0' })
    const pwd = new FakeInput('password', 'SuperSecret!123', '请输入密码', new FakeDOMRect(120, 150, 200, 32))
    const emptyPwd = new FakeInput('password', '', '请输入密码', new FakeDOMRect(120, 200, 200, 32))
    const normal = new FakeInput('text', 'admin', '', new FakeDOMRect(120, 250, 200, 32))
    dialog.append(pwd)
    dialog.append(emptyPwd)
    dialog.append(normal)
    stubDom(dialog)

    const shapes = contentShapes(dialog as unknown as HTMLElement, { left: 100, top: 100, width: 400, height: 300 })
    const texts = shapes.filter((s): s is Extract<typeof s, { k: 't' }> => s.k === 't').map((s) => s.s)

    expect(texts).not.toContain('SuperSecret!123')
    expect(texts).toContain('•'.repeat('SuperSecret!123'.length))
    expect(texts).toContain('请输入密码')
    expect(texts).toContain('admin')
  })

  it('祖先容器 opacity: 0 时隐藏子树不进入采样，但弹窗根自身 opacity: 0 不影响内部元素', () => {
    const dialog = new FakeElement('div', new FakeDOMRect(100, 100, 400, 300), { opacity: '0' })
    const hiddenWrap = new FakeElement('div', new FakeDOMRect(120, 120, 200, 60), { opacity: '0' })
    const hiddenInput = new FakeInput('text', 'invisible', '', new FakeDOMRect(120, 120, 180, 32))
    hiddenWrap.append(hiddenInput)
    const visibleInput = new FakeInput('text', 'visible', '', new FakeDOMRect(120, 200, 180, 32))
    dialog.append(hiddenWrap)
    dialog.append(visibleInput)
    stubDom(dialog)

    const shapes = contentShapes(dialog as unknown as HTMLElement, { left: 100, top: 100, width: 400, height: 300 })
    const texts = shapes.filter((s): s is Extract<typeof s, { k: 't' }> => s.k === 't').map((s) => s.s)

    expect(texts).not.toContain('invisible')
    expect(texts).toContain('visible')
  })

  it('零高度裁剪容器不会放行跨边界子元素', () => {
    const dialog = new FakeElement('div', new FakeDOMRect(100, 100, 400, 300))
    const collapsed = new FakeElement('div', new FakeDOMRect(120, 150, 200, 0), { overflowY: 'hidden' })
    const childInput = new FakeInput('text', 'collapsed-child', '', new FakeDOMRect(120, 140, 180, 32))
    collapsed.append(childInput)
    dialog.append(collapsed)
    stubDom(dialog)

    const shapes = contentShapes(dialog as unknown as HTMLElement, { left: 100, top: 100, width: 400, height: 300 })
    const texts = shapes.filter((s): s is Extract<typeof s, { k: 't' }> => s.k === 't').map((s) => s.s)

    expect(texts).not.toContain('collapsed-child')
  })

  it('折行长文本使用二分查找切分行断点（测量次数远低于字符数），且视口外父容器文本直接跳过 Range 测量', () => {
    const dialog = new FakeElement('div', new FakeDOMRect(100, 100, 400, 300))
    const scroller = new FakeElement('div', new FakeDOMRect(110, 110, 360, 160), { overflowY: 'auto' })
    dialog.append(scroller)

    const visibleP = new FakeElement('p', new FakeDOMRect(120, 120, 320, 66))
    const tVisible = new FakeNode()
    // 180 个字符分 3 行（0..59 第一行 y=120，60..119 第二行 y=142，120..179 第三行 y=164）
    tVisible.nodeValue = 'A'.repeat(60) + 'B'.repeat(60) + 'C'.repeat(60)
    visibleP.append(tVisible)
    scroller.append(visibleP)

    const offscreenP = new FakeElement('p', new FakeDOMRect(120, 340, 320, 22))
    const tOffscreen = new FakeNode()
    tOffscreen.nodeValue = '滚出裁剪区的隐藏表格行文字'
    offscreenP.append(tOffscreen)
    scroller.append(offscreenP)

    vi.stubGlobal('DOMRect', FakeDOMRect)
    vi.stubGlobal('HTMLInputElement', FakeInput)
    vi.stubGlobal('HTMLTextAreaElement', class FakeTextArea extends FakeElement {})
    vi.stubGlobal('NodeFilter', { SHOW_TEXT: 4 })
    vi.stubGlobal('getComputedStyle', (el: FakeElement) => el.styleMap)

    let rangeRectCalls = 0
    let selectCalls = 0
    let sIdx = 0
    let eIdx = 0
    const nodes = [tVisible, tOffscreen]
    let nCursor = 0
    vi.stubGlobal('document', {
      createTreeWalker: () => ({ nextNode: () => nodes[nCursor++] ?? null }),
      createRange: () => ({
        selectNodeContents: () => { selectCalls++ },
        setStart: (_n: unknown, s: number) => { sIdx = s },
        setEnd: (_n: unknown, e: number) => { eIdx = e },
        getClientRects: () => [
          new FakeDOMRect(120, 120, 300, 20),
          new FakeDOMRect(120, 142, 300, 20),
          new FakeDOMRect(120, 164, 300, 20),
        ],
        getBoundingClientRect: () => {
          rangeRectCalls++
          const line = Math.floor(sIdx / 60)
          const width = Math.max(8, (eIdx - sIdx) * 5)
          return new FakeDOMRect(120, 120 + line * 22, width, 20)
        },
        detach: () => {},
      }),
    })

    const shapes = contentShapes(dialog as unknown as HTMLElement, { left: 100, top: 100, width: 400, height: 300 })
    const texts = shapes.filter((s): s is Extract<typeof s, { k: 't' }> => s.k === 't').map((s) => s.s)

    expect(texts).toEqual(['A'.repeat(60), 'B'.repeat(60), 'C'.repeat(60)])
    // 滚出裁剪区的 offscreenP 连 selectNodeContents 都不会触发
    expect(selectCalls).toBe(1)
    // 180 字符 3 行旧逐字测量需 180 次，二分查找只需不到 30 次
    expect(rangeRectCalls).toBeLessThan(32)
  })
})
