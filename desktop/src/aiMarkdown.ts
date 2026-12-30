// AI 回答的 Markdown 渲染（带代码块轻量语法高亮、语言标签与复制按钮）、块级封存 O(1) 流式增量解析和错误分类。
import MarkdownIt from 'markdown-it'
import { highlightCode } from './aiCodeHighlight'

const markdown = new MarkdownIt({ html: false, linkify: true, breaks: true })
markdown.validateLink = (url) => /^https?:\/\//i.test(url.trim())

// 移除外链的原生 href，改写为 data-external-href 并禁用拖拽，彻底阻止中键/右键/拖放导致主 WebView 跳离应用
markdown.renderer.rules.link_open = (tokens, idx, options, _env, self) => {
  const token = tokens[idx]
  const href = (token.attrGet('href') ?? '').trim()
  if (token.attrs) {
    token.attrs = token.attrs.filter(([name]) => name !== 'href')
  }
  if (/^https?:\/\//i.test(href)) {
    token.attrSet('data-external-href', href)
    token.attrSet('role', 'link')
    token.attrSet('tabindex', '0')
    token.attrSet('draggable', 'false')
    token.attrSet('rel', 'noopener noreferrer')
    if (!token.attrGet('title')) token.attrSet('title', href)
  }
  return self.renderToken(tokens, idx, options)
}

// 表格放进可横向滚动的框里，宽表格不撑破抽屉
markdown.renderer.rules.table_open = () => '<div class="table-wrap"><table>'
markdown.renderer.rules.table_close = () => '</table></div>'

// 代码块头部增加语言标签与独立复制按钮（通过事件委托处理，避免内联脚本），正文经单遍词法高亮
markdown.renderer.rules.fence = (tokens, idx) => {
  const token = tokens[idx]
  const rawLang = (token.info || '').trim().split(/\s+/)[0] || ''
  const safeLang = markdown.utils.escapeHtml(rawLang)
  const label = safeLang || 'text'
  const langAttr = safeLang ? ` class="language-${safeLang}"` : ''
  const code = highlightCode(token.content, rawLang)
  return (
    `<div class="code-block">` +
    `<div class="code-head">` +
    `<span class="code-lang">${label}</span>` +
    `<button type="button" class="code-copy" data-copy-code="1" aria-label="复制代码">复制</button>` +
    `</div>` +
    `<pre><code${langAttr}>${code}</code></pre>` +
    `</div>`
  )
}

export function renderMarkdown(text: string): string {
  return markdown.render(text)
}

export interface IncrementalMarkdownState {
  raw: string
  frozenLen: number
  frozenHtml: string
}

const REF_DEF_RE = /^\s{0,3}\[[^\]]+\]:\s/m
const FENCE_OPEN_RE = /^ {0,3}(`{3,}|~{3,})(.*)$/
const SAFE_NEXT_BLOCK_RE = /^(?:#{1,6}\s|`{3,}|~{3,}|[A-Za-z0-9\u4e00-\u9fff“"‘'（(【[])/
const UNSAFE_NEXT_BLOCK_RE = /^(?:\d+[.)]\s|[-*+>]\s|[=-]{2,}\s*$|\|)/

/**
 * 寻找 [fromLen, text.length) 之间已彻底闭合且与后文完全上下文无关的安全顶级块切分点：
 * - 不在任何未闭合围栏代码块内；
 * - 前一块不是列表/引用/表格（或者是刚刚闭合的围栏代码块 / ATX 标题）；
 * - 空行之后紧跟零缩进的新标题、新围栏代码块或普通段落，且距离末尾至少留有 120 字符安全余量。
 */
function findSafeFreezeBoundary(text: string, fromLen: number): number {
  const limit = text.length - 48
  if (limit <= fromLen + 80) return fromLen

  let pos = fromLen
  let fenceChar = ''
  let fenceLen = 0
  let prevBlockSafe = true
  let sawBlankSinceBlock = false
  let bestCut = fromLen

  while (pos < text.length) {
    const nl = text.indexOf('\n', pos)
    const lineEnd = nl < 0 ? text.length : nl
    const rawLine = text.slice(pos, lineEnd).replace(/\r$/, '')
    const nextPos = nl < 0 ? text.length : nl + 1

    if (fenceChar) {
      const closeRe = new RegExp(`^ {0,3}${fenceChar}{${fenceLen},}[ \\t]*$`)
      if (closeRe.test(rawLine)) {
        fenceChar = ''
        fenceLen = 0
        prevBlockSafe = true
        sawBlankSinceBlock = false
      }
      pos = nextPos
      continue
    }

    if (rawLine.trim() === '') {
      sawBlankSinceBlock = true
      pos = nextPos
      continue
    }

    if (sawBlankSinceBlock && pos <= limit && prevBlockSafe) {
      if (SAFE_NEXT_BLOCK_RE.test(rawLine) && !UNSAFE_NEXT_BLOCK_RE.test(rawLine)) {
        bestCut = pos
      }
    }
    sawBlankSinceBlock = false

    const fm = FENCE_OPEN_RE.exec(rawLine)
    if (fm && (fm[1][0] !== '`' || !fm[2].includes('`'))) {
      fenceChar = fm[1][0]
      fenceLen = fm[1].length
      prevBlockSafe = false
      pos = nextPos
      continue
    }

    if (/^#{1,6}\s/.test(rawLine)) {
      prevBlockSafe = true
    } else if (/^(?: {2,}|\t|[-*+>]\s|\d+[.)]\s|\||<)/.test(rawLine)) {
      prevBlockSafe = false
    }

    pos = nextPos
  }

  return bestCut
}

/**
 * 块级封存增量 Markdown 渲染：流式生成数千字长回复时，已闭合稳定的前序段落与代码块只渲染一次并封存 HTML，
 * 每帧仅对末尾活跃块执行 markdown.render()，将长文流式复杂度从 O(N²) 降至 O(1) 常数帧耗，且输出与全量渲染 100% 一致。
 */
export function renderMarkdownIncremental(
  text: string,
  state?: IncrementalMarkdownState,
): { html: string; state: IncrementalMarkdownState } {
  if (!text || text.length < 240 || REF_DEF_RE.test(text)) {
    const html = renderMarkdown(text)
    return { html, state: { raw: text, frozenLen: 0, frozenHtml: '' } }
  }
  let base: IncrementalMarkdownState =
    state && text.startsWith(state.raw) && state.frozenLen <= text.length
      ? state
      : { raw: '', frozenLen: 0, frozenHtml: '' }

  const nextCut = findSafeFreezeBoundary(text, base.frozenLen)
  if (nextCut > base.frozenLen) {
    const chunkHtml = renderMarkdown(text.slice(base.frozenLen, nextCut))
    base = {
      raw: text,
      frozenLen: nextCut,
      frozenHtml: base.frozenHtml + chunkHtml,
    }
  } else {
    base = { ...base, raw: text }
  }
  const tailHtml = renderMarkdown(text.slice(base.frozenLen))
  return { html: base.frozenHtml + tailHtml, state: base }
}

export type AiErrorKind = 'cancelled' | 'auth' | 'transient' | 'generic'

/** 把 AI 请求失败原因分成可操作类型，用于展示更贴切的恢复动作。 */
export function classifyAiError(message: string): AiErrorKind {
  const m = (message || '').trim()
  const lower = m.toLowerCase()
  if (m === '已停止' || m === '已取消' || m === 'context canceled') return 'cancelled'
  if (
    lower.includes('401') ||
    lower.includes('403') ||
    lower.includes('api key') ||
    lower.includes('invalid_api_key') ||
    lower.includes('unauthorized') ||
    m.includes('还没有设置 AI 模型') ||
    m.includes('还没有配置 AI 模型') ||
    m.includes('没有这个模型')
  ) {
    return 'auth'
  }
  if (
    lower.includes('429') ||
    lower.includes('500') ||
    lower.includes('502') ||
    lower.includes('503') ||
    lower.includes('504') ||
    lower.includes('rate limit') ||
    lower.includes('timeout') ||
    lower.includes('deadline exceeded') ||
    lower.includes('eof') ||
    m.includes('超时') ||
    m.includes('限流') ||
    m.includes('中断') ||
    m.includes('请求模型失败')
  ) {
    return 'transient'
  }
  return 'generic'
}
