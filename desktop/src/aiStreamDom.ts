// 流式内容增量 DOM 补丁：支持 4 套流式动效（激光蚀刻 / 神经电弧 / 墨韵磁浮 / 量子解码），
// 对新增块级节点与新增逐字/逐词单元分别施加动画，不销毁已有节点，严格按过期时间回收 span。

import { tokenizeStreamUnits, type AiStreamEffect } from './aiStreamEffect'

export const CHUNK_ATTR = 'data-ai-chunk'
export const CHUNK_EXP_ATTR = 'data-ai-exp'
export const CHUNK_FINAL_ATTR = 'data-ai-final'
export const CHUNK_CLASS = 'ai-ch'
export const CHUNK_SCRAMBLE_CLASS = 'ai-ch-scrambling'
export const CHUNK_LOCKED_CLASS = 'ai-ch-locked'
export const REVEAL_BLOCK_CLASS = 'ai-reveal-block'
export const REVEAL_ROW_CLASS = 'ai-reveal-row'
export const CHUNK_LIFETIME_MS = 460

const TRANSIENT_CLASSES = new Set([
  CHUNK_CLASS,
  CHUNK_SCRAMBLE_CLASS,
  CHUNK_LOCKED_CLASS,
  REVEAL_BLOCK_CLASS,
  REVEAL_ROW_CLASS,
  'copied',
])
const BLOCK_TAGS = new Set(['P', 'H1', 'H2', 'H3', 'H4', 'H5', 'H6', 'UL', 'OL', 'LI', 'BLOCKQUOTE', 'HR', 'PRE', 'DIV'])
const NON_PHRASING_CONTAINERS = new Set(['TABLE', 'THEAD', 'TBODY', 'TFOOT', 'TR', 'UL', 'OL', 'DL', 'COLGROUP'])

// 量子解码等宽乱码字池：中文全角几何符、英文 ASCII 符，破译过程不晃动行宽
const GLYPHS_WIDE = ['░', '▒', '▓', '◇', '◈', '▣', '▤', '▥', '▦', '◰', '◳', '▚', '▞']
const GLYPHS_ASCII = ['#', '$', '%', '&', '*', '+', '/', '=', '?', '@', '~', '0', '1', 'X']

const ELEMENT_NODE = 1
const TEXT_NODE = 3

export interface PatchOptions {
  animate?: boolean
  effect?: AiStreamEffect
  now?: number
  staggerStepMs?: number
  parseHtml?: (html: string, doc: Document) => ParentNode
  schedule?: (fn: () => void, ms: number) => void
}

export interface PatchResult {
  lastEl: Element | null
}

function defaultParseHtml(html: string, doc: Document): ParentNode {
  const tpl = doc.createElement('template')
  tpl.innerHTML = html
  return tpl.content
}

function defaultSchedule(fn: () => void, ms: number) {
  setTimeout(fn, ms)
}

function scrambleText(real: string): string {
  let out = ''
  for (const ch of Array.from(real)) {
    if (/^\s$/.test(ch)) {
      out += ch
      continue
    }
    const pool = ch.charCodeAt(0) > 255 ? GLYPHS_WIDE : GLYPHS_ASCII
    out += pool[Math.floor(Math.random() * pool.length)]
  }
  return out
}

function isChunkSpan(node: Node): node is HTMLElement {
  return node.nodeType === ELEMENT_NODE && (node as Element).tagName === 'SPAN' && (node as Element).hasAttribute(CHUNK_ATTR)
}

function chunkFinalText(node: Node): string {
  if (isChunkSpan(node)) {
    return node.getAttribute(CHUNK_FINAL_ATTR) ?? node.textContent ?? ''
  }
  return node.textContent ?? ''
}

function canWrapInlineChunk(parent: Node): boolean {
  if (parent.nodeType !== ELEMENT_NODE) return true
  return !NON_PHRASING_CONTAINERS.has((parent as Element).tagName)
}

function normalizeClassValue(raw: string): string {
  return raw
    .split(/\s+/)
    .filter((c) => c && !TRANSIENT_CLASSES.has(c))
    .sort()
    .join(' ')
}

function sameElementHeader(a: Element, b: Element): boolean {
  if (a.tagName !== b.tagName) return false
  const aAttrs = new Map<string, string>()
  for (let i = 0; i < a.attributes.length; i++) {
    const attr = a.attributes[i]
    if (attr.name === CHUNK_ATTR || attr.name === CHUNK_EXP_ATTR || attr.name === CHUNK_FINAL_ATTR) continue
    if (attr.name === 'class') {
      const norm = normalizeClassValue(attr.value)
      if (norm) aAttrs.set('class', norm)
      continue
    }
    aAttrs.set(attr.name, attr.value)
  }
  const bAttrs = new Map<string, string>()
  for (let i = 0; i < b.attributes.length; i++) {
    const attr = b.attributes[i]
    if (attr.name === CHUNK_ATTR || attr.name === CHUNK_EXP_ATTR || attr.name === CHUNK_FINAL_ATTR) continue
    if (attr.name === 'class') {
      const norm = normalizeClassValue(attr.value)
      if (norm) bAttrs.set('class', norm)
      continue
    }
    bAttrs.set(attr.name, attr.value)
  }
  if (aAttrs.size !== bAttrs.size) return false
  for (const [k, v] of aAttrs) {
    if (bAttrs.get(k) !== v) return false
  }
  return true
}

interface EmitCtx {
  doc: Document
  animate: boolean
  effect: AiStreamEffect
  now: number
  staggerStepMs: number
  schedule: (fn: () => void, ms: number) => void
  lastEl: Element | null
}

function createUnitSpan(unit: string, delayMs: number, ctx: EmitCtx): HTMLElement {
  const span = ctx.doc.createElement('span')
  span.setAttribute(CHUNK_ATTR, '1')
  span.setAttribute(CHUNK_EXP_ATTR, String(ctx.now + delayMs + CHUNK_LIFETIME_MS))

  if (ctx.effect === 'decode') {
    span.className = CHUNK_SCRAMBLE_CLASS
    span.setAttribute(CHUNK_FINAL_ATTR, unit)
    span.textContent = scrambleText(unit)
    ctx.schedule(() => {
      if (!span.parentNode || !span.hasAttribute(CHUNK_ATTR)) return
      if (span.className === CHUNK_SCRAMBLE_CLASS) span.textContent = scrambleText(unit)
    }, delayMs + 48)
    ctx.schedule(() => {
      if (!span.parentNode || !span.hasAttribute(CHUNK_ATTR)) return
      span.textContent = unit
      span.className = CHUNK_LOCKED_CLASS
    }, delayMs + 108)
  } else {
    span.className = CHUNK_CLASS
    if (delayMs > 0 && span.style) {
      span.style.animationDelay = `${delayMs}ms`
    }
    span.textContent = unit
  }
  ctx.lastEl = span
  return span
}

/** 将增量文本切分为逐字/逐词微单元并插入到锚点之前，超大突增时按小分组避免单帧创建过多节点。 */
function insertAnimatedDelta(parent: Node, anchor: Node | null, text: string, ctx: EmitCtx) {
  if (!ctx.animate || ctx.effect === 'none' || !/\S/.test(text) || !canWrapInlineChunk(parent)) {
    parent.insertBefore(ctx.doc.createTextNode(text), anchor)
    return
  }
  const units = tokenizeStreamUnits(text)
  // 超大一次性文本（如 120+ 单元的整块粘贴或非流式回包）按组节流，防止瞬间创建数百 span
  const grouped = units.length > 48 ? groupUnits(units, Math.ceil(units.length / 24)) : units
  const step = grouped.length > 1 ? (ctx.staggerStepMs || Math.min(14, Math.round(48 / grouped.length))) : 0
  let delayIndex = 0
  for (const u of grouped) {
    if (!/\S/.test(u)) {
      parent.insertBefore(ctx.doc.createTextNode(u), anchor)
      continue
    }
    const span = createUnitSpan(u, delayIndex * step, ctx)
    delayIndex++
    parent.insertBefore(span, anchor)
  }
}

function groupUnits(units: string[], groupSize: number): string[] {
  const out: string[] = []
  for (let i = 0; i < units.length; i += groupSize) {
    out.push(units.slice(i, i + groupSize).join(''))
  }
  return out
}

function markNewElement(el: Element, ctx: EmitCtx) {
  const tag = el.tagName
  if (tag === 'TR') el.classList.add(REVEAL_ROW_CLASS)
  else if (BLOCK_TAGS.has(tag)) el.classList.add(REVEAL_BLOCK_CLASS)
  else if (tag !== 'BR') el.classList.add(CHUNK_CLASS)
  ctx.lastEl = el
}

/** 严格按过期时间戳回收已彻底完成动画的 span，绝不在高速输出时中途打断淡入/解码。 */
function pruneExpiredChunks(node: Node, now: number, doc: Document) {
  let child = node.firstChild
  while (child) {
    const next = child.nextSibling
    if (isChunkSpan(child)) {
      const exp = Number(child.getAttribute(CHUNK_EXP_ATTR) || '0')
      if (now >= exp) {
        const text = chunkFinalText(child)
        const prev = child.previousSibling
        if (prev && prev.nodeType === TEXT_NODE) {
          prev.textContent = (prev.textContent ?? '') + text
          node.removeChild(child)
        } else {
          node.replaceChild(doc.createTextNode(text), child)
        }
      }
    } else if (child.nodeType === ELEMENT_NODE) {
      pruneExpiredChunks(child, now, doc)
    }
    child = next
  }
}

type Segment =
  | { kind: 'text'; nodes: Node[]; text: string }
  | { kind: 'node'; node: Node }

function collectSegments(parent: Node): Segment[] {
  const segs: Segment[] = []
  let child = parent.firstChild
  while (child) {
    if (child.nodeType === TEXT_NODE || isChunkSpan(child)) {
      const nodes: Node[] = []
      let text = ''
      while (child && (child.nodeType === TEXT_NODE || isChunkSpan(child))) {
        nodes.push(child)
        text += chunkFinalText(child)
        child = child.nextSibling
      }
      segs.push({ kind: 'text', nodes, text })
    } else {
      segs.push({ kind: 'node', node: child })
      child = child.nextSibling
    }
  }
  return segs
}

function replaceTextRun(parent: Node, nodes: Node[], replacement: Node) {
  parent.insertBefore(replacement, nodes[0])
  for (const n of nodes) parent.removeChild(n)
}

function appendNode(parent: Node, nextNode: Node, ctx: EmitCtx) {
  if (nextNode.nodeType === TEXT_NODE) {
    insertAnimatedDelta(parent, null, nextNode.textContent ?? '', ctx)
    return
  }
  const cloned = nextNode.cloneNode(true)
  if (ctx.animate && ctx.effect !== 'none' && cloned.nodeType === ELEMENT_NODE) {
    const el = cloned as Element
    markNewElement(el, ctx)
    // 如果新出现的纯内联节点或短段落只含单个短文本，也让内部首字获得逐字特效
    if (el.tagName === 'P' && el.childNodes.length === 1 && el.firstChild?.nodeType === TEXT_NODE) {
      const raw = el.firstChild.textContent ?? ''
      if (raw.length > 0 && raw.length <= 24) {
        el.removeChild(el.firstChild)
        insertAnimatedDelta(el, null, raw, ctx)
      }
    }
  }
  parent.appendChild(cloned)
}

function patchChildren(current: Node, next: Node, ctx: EmitCtx) {
  const curSegs = collectSegments(current)
  const nextChildren = Array.from(next.childNodes)
  const common = Math.min(curSegs.length, nextChildren.length)

  for (let i = 0; i < common; i++) {
    const curSeg = curSegs[i]
    const nextNode = nextChildren[i]

    if (curSeg.kind === 'text' && nextNode.nodeType === TEXT_NODE) {
      const nextText = nextNode.textContent ?? ''
      if (nextText === curSeg.text) continue
      if (nextText.startsWith(curSeg.text)) {
        const delta = nextText.slice(curSeg.text.length)
        const anchor = curSeg.nodes[curSeg.nodes.length - 1].nextSibling
        insertAnimatedDelta(current, anchor, delta, ctx)
      } else {
        replaceTextRun(current, curSeg.nodes, ctx.doc.createTextNode(nextText))
      }
      continue
    }

    if (curSeg.kind === 'node' && curSeg.node.nodeType === ELEMENT_NODE && nextNode.nodeType === ELEMENT_NODE) {
      const curEl = curSeg.node as Element
      const nextEl = nextNode as Element
      if (sameElementHeader(curEl, nextEl)) {
        // 保留代码块复制按钮的「已复制」临时状态
        if (curEl.hasAttribute('data-copy-code')) continue
        patchChildren(curEl, nextEl, ctx)
        continue
      }
    }

    if (nextNode.nodeType === TEXT_NODE) {
      const anchor = curSeg.kind === 'text' ? curSeg.nodes[0] : curSeg.node
      insertAnimatedDelta(current, anchor, nextNode.textContent ?? '', ctx)
      if (curSeg.kind === 'text') {
        for (const n of curSeg.nodes) current.removeChild(n)
      } else {
        current.removeChild(curSeg.node)
      }
      continue
    }

    const replacement = nextNode.cloneNode(true)
    if (ctx.animate && ctx.effect !== 'none' && replacement.nodeType === ELEMENT_NODE) {
      markNewElement(replacement as Element, ctx)
    }
    if (curSeg.kind === 'text') {
      replaceTextRun(current, curSeg.nodes, replacement)
    } else {
      current.replaceChild(replacement, curSeg.node)
    }
  }

  for (let i = curSegs.length - 1; i >= nextChildren.length; i--) {
    const seg = curSegs[i]
    if (seg.kind === 'text') {
      for (const n of seg.nodes) current.removeChild(n)
    } else {
      current.removeChild(seg.node)
    }
  }

  for (let i = curSegs.length; i < nextChildren.length; i++) {
    appendNode(current, nextChildren[i], ctx)
  }
}

/** 将最新渲染好的 Markdown HTML 增量同步到容器，新内容按所选流式风格逐字/逐块呈现。 */
export function patchStreamingElement(container: HTMLElement, html: string, options: PatchOptions = {}): PatchResult {
  const effect = options.effect ?? 'laser'
  const animate = options.animate !== false && effect !== 'none'
  const doc = container.ownerDocument ?? document
  if (!animate) {
    container.innerHTML = html
    return { lastEl: null }
  }
  const now = options.now ?? (typeof performance !== 'undefined' ? performance.now() : Date.now())
  pruneExpiredChunks(container, now, doc)
  const parsed = (options.parseHtml ?? defaultParseHtml)(html, doc)
  const ctx: EmitCtx = {
    doc,
    animate: true,
    effect,
    now,
    staggerStepMs: options.staggerStepMs ?? 0,
    schedule: options.schedule ?? defaultSchedule,
    lastEl: null,
  }
  patchChildren(container, parsed, ctx)
  return { lastEl: ctx.lastEl }
}

/** 纯文本增量流式同步（用于「思考过程」实时流式区与设置页预览条），保留换行并逐字触发动效。 */
export function patchStreamingPlainText(container: HTMLElement, text: string, options: PatchOptions = {}): PatchResult {
  const effect = options.effect ?? 'laser'
  const animate = options.animate !== false && effect !== 'none'
  const doc = container.ownerDocument ?? document
  if (!animate) {
    container.textContent = text
    return { lastEl: null }
  }
  const now = options.now ?? (typeof performance !== 'undefined' ? performance.now() : Date.now())
  pruneExpiredChunks(container, now, doc)

  // 读取容器当前的逻辑纯文本（包含 BR 换行的 \n 与解码中 span 的最终文本）
  let prevText = ''
  let node = container.firstChild
  while (node) {
    if (node.nodeType === ELEMENT_NODE && (node as Element).tagName === 'BR') prevText += '\n'
    else prevText += chunkFinalText(node)
    node = node.nextSibling
  }
  if (text === prevText) return { lastEl: null }

  const ctx: EmitCtx = {
    doc,
    animate: true,
    effect,
    now,
    staggerStepMs: options.staggerStepMs ?? 0,
    schedule: options.schedule ?? defaultSchedule,
    lastEl: null,
  }

  let delta = text
  if (text.startsWith(prevText)) {
    delta = text.slice(prevText.length)
  } else {
    while (container.firstChild) container.removeChild(container.firstChild)
  }

  const parts = delta.split('\n')
  parts.forEach((part, idx) => {
    if (idx > 0) container.appendChild(doc.createElement('br'))
    if (part) insertAnimatedDelta(container, null, part, ctx)
  })
  return { lastEl: ctx.lastEl }
}

/** 流式结束后清理临时动效包装（恢复干净文本节点，保留完整最终内容）。 */
export function unwrapStreamingChunks(container: Node) {
  const doc = container.ownerDocument ?? document
  let child = container.firstChild
  while (child) {
    const next = child.nextSibling
    if (isChunkSpan(child)) {
      const text = chunkFinalText(child)
      const prev = child.previousSibling
      if (prev && prev.nodeType === TEXT_NODE) {
        prev.textContent = (prev.textContent ?? '') + text
        container.removeChild(child)
      } else {
        container.replaceChild(doc.createTextNode(text), child)
      }
    } else if (child.nodeType === ELEMENT_NODE) {
      const el = child as Element
      el.classList.remove(CHUNK_CLASS, CHUNK_SCRAMBLE_CLASS, CHUNK_LOCKED_CLASS, REVEAL_BLOCK_CLASS, REVEAL_ROW_CLASS)
      if (el.getAttribute('class') === '') el.removeAttribute('class')
      unwrapStreamingChunks(el)
    } else if (child.nodeType === TEXT_NODE) {
      const prev = child.previousSibling
      if (prev && prev.nodeType === TEXT_NODE) {
        prev.textContent = (prev.textContent ?? '') + (child.textContent ?? '')
        container.removeChild(child)
      }
    }
    child = next
  }
}
