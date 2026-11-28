import { describe, expect, it } from 'vitest'
import {
  CHUNK_ATTR,
  CHUNK_CLASS,
  CHUNK_EXP_ATTR,
  CHUNK_FINAL_ATTR,
  CHUNK_LIFETIME_MS,
  CHUNK_LOCKED_CLASS,
  CHUNK_SCRAMBLE_CLASS,
  REVEAL_BLOCK_CLASS,
  REVEAL_ROW_CLASS,
  patchStreamingElement,
  patchStreamingPlainText,
  unwrapStreamingChunks,
} from './aiStreamDom'

// 轻量 DOM 桩：模拟 patchStreamingElement / patchStreamingPlainText 依赖的节点操作，无需引入 jsdom
class MockNode {
  nodeType: number
  parentNode: MockNode | null = null
  childNodes: MockNode[] = []
  ownerDocument: MockDocument
  private _text = ''

  constructor(nodeType: number, doc: MockDocument, text = '') {
    this.nodeType = nodeType
    this.ownerDocument = doc
    this._text = text
  }

  get firstChild(): MockNode | null {
    return this.childNodes[0] ?? null
  }
  get nextSibling(): MockNode | null {
    if (!this.parentNode) return null
    const i = this.parentNode.childNodes.indexOf(this)
    return i >= 0 ? (this.parentNode.childNodes[i + 1] ?? null) : null
  }
  get previousSibling(): MockNode | null {
    if (!this.parentNode) return null
    const i = this.parentNode.childNodes.indexOf(this)
    return i > 0 ? this.parentNode.childNodes[i - 1] : null
  }
  get textContent(): string {
    if (this.nodeType === 3) return this._text
    return this.childNodes.map((c) => c.textContent).join('')
  }
  set textContent(v: string) {
    if (this.nodeType === 3) {
      this._text = v
    } else {
      this.childNodes = v ? [new MockNode(3, this.ownerDocument, v)] : []
      for (const c of this.childNodes) c.parentNode = this
    }
  }
  appendChild(child: MockNode): MockNode {
    if (child.parentNode) child.parentNode.removeChild(child)
    child.parentNode = this
    this.childNodes.push(child)
    return child
  }
  insertBefore(child: MockNode, ref: MockNode | null): MockNode {
    if (!ref) return this.appendChild(child)
    if (child.parentNode) child.parentNode.removeChild(child)
    const idx = this.childNodes.indexOf(ref)
    child.parentNode = this
    if (idx < 0) this.childNodes.push(child)
    else this.childNodes.splice(idx, 0, child)
    return child
  }
  removeChild(child: MockNode): MockNode {
    const idx = this.childNodes.indexOf(child)
    if (idx >= 0) {
      this.childNodes.splice(idx, 1)
      child.parentNode = null
    }
    return child
  }
  replaceChild(next: MockNode, prev: MockNode): MockNode {
    const idx = this.childNodes.indexOf(prev)
    if (idx >= 0) {
      if (next.parentNode) next.parentNode.removeChild(next)
      prev.parentNode = null
      next.parentNode = this
      this.childNodes[idx] = next
    }
    return prev
  }
  cloneNode(deep = false): MockNode {
    const copy = new MockNode(this.nodeType, this.ownerDocument, this._text)
    if (deep) {
      for (const c of this.childNodes) copy.appendChild(c.cloneNode(true))
    }
    return copy
  }
}

class MockElement extends MockNode {
  tagName: string
  style: Record<string, string> = {}
  private attrs = new Map<string, string>()

  constructor(tag: string, doc: MockDocument, attrs: Record<string, string> = {}) {
    super(1, doc)
    this.tagName = tag.toUpperCase()
    for (const [k, v] of Object.entries(attrs)) this.attrs.set(k, v)
  }

  get attributes(): { length: number; [i: number]: { name: string; value: string } } {
    const list = [...this.attrs.entries()].map(([name, value]) => ({ name, value }))
    return Object.assign(list, { length: list.length })
  }
  get className(): string {
    return this.attrs.get('class') ?? ''
  }
  set className(v: string) {
    if (v) this.attrs.set('class', v)
    else this.attrs.delete('class')
  }
  get classList() {
    const read = () => (this.attrs.get('class') ?? '').split(/\s+/).filter(Boolean)
    const write = (arr: string[]) => {
      if (arr.length) this.attrs.set('class', arr.join(' '))
      else this.attrs.delete('class')
    }
    return {
      add: (...cls: string[]) => {
        const set = new Set(read())
        for (const c of cls) set.add(c)
        write([...set])
      },
      remove: (...cls: string[]) => {
        const drop = new Set(cls)
        write(read().filter((c) => !drop.has(c)))
      },
      contains: (c: string) => read().includes(c),
    }
  }
  hasAttribute(name: string): boolean {
    return this.attrs.has(name)
  }
  getAttribute(name: string): string | null {
    return this.attrs.get(name) ?? null
  }
  setAttribute(name: string, value: string) {
    this.attrs.set(name, value)
  }
  removeAttribute(name: string) {
    this.attrs.delete(name)
  }
  get innerHTML(): string {
    return this.textContent
  }
  set innerHTML(html: string) {
    this.childNodes = []
    const frag = parseTinyHtml(html, this.ownerDocument)
    for (const c of [...frag.childNodes]) this.appendChild(c)
  }
  override cloneNode(deep = false): MockElement {
    const copy = new MockElement(this.tagName, this.ownerDocument, Object.fromEntries(this.attrs))
    if (deep) {
      for (const c of this.childNodes) copy.appendChild(c.cloneNode(true))
    }
    return copy
  }
}

class MockDocument {
  createElement(tag: string): MockElement {
    return new MockElement(tag, this)
  }
  createTextNode(text: string): MockNode {
    return new MockNode(3, this, text)
  }
}

function parseTinyHtml(html: string, doc: MockDocument): MockNode {
  const root = new MockNode(11, doc)
  const stack: MockNode[] = [root]
  const re = /(<\/?[a-zA-Z0-9]+(?:\s+[^<>]*)?\/?>)|([^<]+)/g
  let m: RegExpExecArray | null
  while ((m = re.exec(html))) {
    const parent = stack[stack.length - 1]
    if (m[2] !== undefined) {
      parent.appendChild(doc.createTextNode(m[2]))
      continue
    }
    const tagToken = m[1]
    if (tagToken.startsWith('</')) {
      if (stack.length > 1) stack.pop()
      continue
    }
    const selfClosing = tagToken.endsWith('/>') || /^<(br|hr)\b/i.test(tagToken)
    const inner = tagToken.slice(1, selfClosing && tagToken.endsWith('/>') ? -2 : -1).trim()
    const [tagName, ...rest] = inner.split(/\s+/)
    const attrs: Record<string, string> = {}
    const attrStr = rest.join(' ')
    const attrRe = /([a-zA-Z0-9-]+)="([^"]*)"/g
    let am: RegExpExecArray | null
    while ((am = attrRe.exec(attrStr))) attrs[am[1]] = am[2]
    const el = new MockElement(tagName, doc, attrs)
    parent.appendChild(el)
    if (!selfClosing) stack.push(el)
  }
  return root
}

function makeHost() {
  const doc = new MockDocument()
  const host = new MockElement('div', doc)
  const parseHtml = (html: string, d: Document) => parseTinyHtml(html, d as unknown as MockDocument) as unknown as ParentNode
  return { doc, host, parseHtml }
}

describe('AI 流式内容逐字增量 DOM 补丁', () => {
  it('增量文本保留原有段落节点、逐字包入动效 span，严格按过期时间回收并返回最新落点元素', () => {
    const { host, parseHtml } = makeHost()
    const r1 = patchStreamingElement(host as unknown as HTMLElement, '<p>服务</p>', { now: 1000, effect: 'laser', parseHtml })
    const p = host.childNodes[0] as MockElement
    expect(p.classList.contains(REVEAL_BLOCK_CLASS)).toBe(true)
    expect(p.textContent).toBe('服务')
    expect(r1.lastEl).not.toBeNull()

    const r2 = patchStreamingElement(host as unknown as HTMLElement, '<p>服务正常</p>', {
      now: 1050,
      effect: 'laser',
      staggerStepMs: 14,
      parseHtml,
    })
    expect(host.childNodes[0]).toBe(p)
    const spans = p.childNodes.filter((n) => n.nodeType === 1 && (n as MockElement).hasAttribute(CHUNK_ATTR)) as MockElement[]
    expect(spans.map((s) => s.textContent)).toEqual(['服', '务', '正', '常'])
    expect(spans[3].style.animationDelay).toBe('14ms')
    expect(spans[3].getAttribute(CHUNK_EXP_ATTR)).toBe(String(1050 + 14 + CHUNK_LIFETIME_MS))
    expect(r2.lastEl).toBe(spans[3])

    // 超过 CHUNK_LIFETIME_MS 后自动把旧 span 合并回纯文本，不堆积过多节点
    patchStreamingElement(host as unknown as HTMLElement, '<p>服务正常无告警</p>', {
      now: 1050 + CHUNK_LIFETIME_MS + 30,
      effect: 'laser',
      parseHtml,
    })
    expect(p.childNodes[0].nodeType).toBe(3)
    expect(p.childNodes[0].textContent).toBe('服务正常')
    expect(p.textContent).toBe('服务正常无告警')
  })

  it('量子解码模式先渲染乱码并在调度后定格为真实字符，提前清理也能准确还原原文', () => {
    const { host, parseHtml } = makeHost()
    const scheduled: Array<{ fn: () => void; ms: number }> = []
    patchStreamingElement(host as unknown as HTMLElement, '<p>正常</p>', {
      now: 1000,
      effect: 'decode',
      parseHtml,
      schedule: (fn, ms) => scheduled.push({ fn, ms }),
    })
    const p = host.childNodes[0] as MockElement
    const first = p.childNodes[0] as MockElement
    expect(first.className).toBe(CHUNK_SCRAMBLE_CLASS)
    expect(first.getAttribute(CHUNK_FINAL_ATTR)).toBe('正')

    // 跑完调度后定格为真实文字
    for (const task of scheduled.sort((a, b) => a.ms - b.ms)) task.fn()
    expect(first.className).toBe(CHUNK_LOCKED_CLASS)
    expect(p.textContent).toBe('正常')

    // 即使在乱码中途调用 unwrapStreamingChunks，也必须还原为准确原文
    patchStreamingElement(host as unknown as HTMLElement, '<p>正常运行</p>', {
      now: 1100,
      effect: 'decode',
      parseHtml,
      schedule: () => {},
    })
    unwrapStreamingChunks(host as unknown as Node)
    expect(p.textContent).toBe('正常运行')
  })

  it('思考过程纯文本补丁支持逐字动效、换行 <br> 与流式结束后清理', () => {
    const { host } = makeHost()
    patchStreamingPlainText(host as unknown as HTMLElement, '核对状态', { now: 1000, effect: 'ink-float' })
    const res = patchStreamingPlainText(host as unknown as HTMLElement, '核对状态\n检查内存', { now: 1060, effect: 'ink-float' })
    expect(res.lastEl).not.toBeNull()
    expect(host.childNodes.some((n) => n.nodeType === 1 && (n as MockElement).tagName === 'BR')).toBe(true)

    unwrapStreamingChunks(host as unknown as Node)
    expect(host.childNodes.every((n) => !(n.nodeType === 1 && (n as MockElement).hasAttribute(CHUNK_ATTR)))).toBe(true)
    const parts = host.childNodes.map((n) => (n.nodeType === 1 && (n as MockElement).tagName === 'BR' ? '\n' : n.textContent)).join('')
    expect(parts).toBe('核对状态\n检查内存')
  })

  it('新块出现不影响前面已完成的段落和代码块复制按钮状态', () => {
    const { host, parseHtml } = makeHost()
    const firstBlock = '<p>检查完成。</p><div class="code-block"><div class="code-head"><span class="code-lang">bash</span><button type="button" class="code-copy" data-copy-code="1">复制</button></div><pre><code>echo ok</code></pre></div>'
    patchStreamingElement(host as unknown as HTMLElement, firstBlock, { now: 1000, effect: 'arc', parseHtml })
    const p1 = host.childNodes[0] as MockElement
    const codeBlock = host.childNodes[1] as MockElement
    const copyBtn = ((codeBlock.childNodes[0] as MockElement).childNodes[1]) as MockElement
    copyBtn.classList.add('copied')
    copyBtn.textContent = '已复制'

    patchStreamingElement(host as unknown as HTMLElement, firstBlock + '<p>下一步建议</p>', { now: 1100, effect: 'arc', parseHtml })
    expect(host.childNodes[0]).toBe(p1)
    expect(host.childNodes[1]).toBe(codeBlock)
    expect(copyBtn.classList.contains('copied')).toBe(true)
    expect(copyBtn.textContent).toBe('已复制')
    const p2 = host.childNodes[2] as MockElement
    expect(p2.classList.contains(REVEAL_BLOCK_CLASS)).toBe(true)
    expect(p2.textContent).toBe('下一步建议')
  })

  it('表格新增行使用行级淡入且不在 table/tbody 内插入非法 span', () => {
    const { host, parseHtml } = makeHost()
    const t1 = '<div class="table-wrap"><table>\n<tbody><tr><td>System</td><td>active</td></tr></tbody></table></div>'
    patchStreamingElement(host as unknown as HTMLElement, t1, { now: 1000, effect: 'ink-float', parseHtml })
    const tbody = ((host.childNodes[0] as MockElement).childNodes[0] as MockElement).childNodes[1] as MockElement
    const row1 = tbody.childNodes[0] as MockElement

    const t2 = '<div class="table-wrap"><table>\n<tbody><tr><td>System</td><td>active</td></tr>\n<tr><td>File</td><td>active</td></tr></tbody></table></div>'
    patchStreamingElement(host as unknown as HTMLElement, t2, { now: 1060, effect: 'ink-float', parseHtml })
    expect(tbody.childNodes[0]).toBe(row1)
    expect(tbody.childNodes[1].nodeType).toBe(3)
    const row2 = tbody.childNodes[2] as MockElement
    expect(row2.tagName).toBe('TR')
    expect(row2.classList.contains(REVEAL_ROW_CLASS)).toBe(true)
  })

  it('行内 Markdown 语法闭合与关闭动画静态渲染均输出准确文本', () => {
    const { host, parseHtml } = makeHost()
    patchStreamingElement(host as unknown as HTMLElement, '<p>状态：**健康</p>', { now: 1000, effect: 'laser', parseHtml })
    patchStreamingElement(host as unknown as HTMLElement, '<p>状态：<strong>健康</strong>，无告警</p>', { now: 1050, effect: 'laser', parseHtml })
    const p = host.childNodes[0] as MockElement
    expect(p.textContent).toBe('状态：健康，无告警')
    expect((p.childNodes[1] as MockElement).tagName).toBe('STRONG')

    unwrapStreamingChunks(host as unknown as Node)
    expect(p.classList.contains(REVEAL_BLOCK_CLASS)).toBe(false)
    expect((p.childNodes[1] as MockElement).classList.contains(CHUNK_CLASS)).toBe(false)
    expect(p.textContent).toBe('状态：健康，无告警')

    const { host: staticHost, parseHtml: parseStatic } = makeHost()
    patchStreamingElement(staticHost as unknown as HTMLElement, '<p>历史消息</p>', { effect: 'none', parseHtml: parseStatic })
    expect((staticHost.childNodes[0] as MockElement).classList.contains(REVEAL_BLOCK_CLASS)).toBe(false)
    expect(staticHost.textContent).toBe('历史消息')
  })
})
