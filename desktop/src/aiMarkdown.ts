// AI 回答的 Markdown 渲染（带代码块语言标签与复制按钮）和错误分类。
import MarkdownIt from 'markdown-it'

const markdown = new MarkdownIt({ html: false, linkify: true, breaks: true })
markdown.validateLink = (url) => /^https?:\/\//i.test(url.trim())

// 表格放进可横向滚动的框里，宽表格不撑破抽屉
markdown.renderer.rules.table_open = () => '<div class="table-wrap"><table>'
markdown.renderer.rules.table_close = () => '</table></div>'

// 代码块头部增加语言标签与独立复制按钮（通过事件委托处理，避免内联脚本）
markdown.renderer.rules.fence = (tokens, idx) => {
  const token = tokens[idx]
  const rawLang = (token.info || '').trim().split(/\s+/)[0] || ''
  const safeLang = markdown.utils.escapeHtml(rawLang)
  const label = safeLang || 'text'
  const langAttr = safeLang ? ` class="language-${safeLang}"` : ''
  const code = markdown.utils.escapeHtml(token.content)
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
