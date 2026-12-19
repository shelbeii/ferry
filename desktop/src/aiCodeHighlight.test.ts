import { describe, expect, it } from 'vitest'
import { highlightCode } from './aiCodeHighlight'

describe('AI 轻量代码语法着色器', () => {
  it('准确着色 YAML 键名、布尔/数值字面量与行尾注释，且纯文本提取无损', () => {
    const src = 'version: 1\ntargets:\n  prod:\n    host: "10.0.0.11" # 主生产机\n    production: true'
    const html = highlightCode(src, 'yaml')
    expect(html).toContain('<span class="hl-key">version</span>')
    expect(html).toContain('<span class="hl-num">1</span>')
    expect(html).toContain('<span class="hl-str">&quot;10.0.0.11&quot;</span>')
    expect(html).toContain('<span class="hl-cmt"># 主生产机</span>')
    expect(html).toContain('<span class="hl-kw">true</span>')
    const stripped = html.replace(/<[^>]+>/g, '').replace(/&quot;/g, '"')
    expect(stripped).toBe(src)
  })

  it('准确着色 SQL、Shell 与 JSON，并严格转义未闭合流式代码中的危险 HTML', () => {
    const sql = "SELECT id, total_amount FROM orders WHERE status = 'PAID' -- 仅已支付\nLIMIT 50;"
    const sqlHtml = highlightCode(sql, 'sql')
    expect(sqlHtml).toContain('<span class="hl-kw">SELECT</span>')
    expect(sqlHtml).toContain('<span class="hl-str">\'PAID\'</span>')
    expect(sqlHtml).toContain('<span class="hl-cmt">-- 仅已支付</span>')
    expect(sqlHtml).toContain('<span class="hl-num">50</span>')

    const sh = 'sudo ferry deploy prod --full "$APP_NAME" <img onerror=alert(1)>'
    const shHtml = highlightCode(sh, 'bash')
    expect(shHtml).toContain('<span class="hl-kw">sudo</span>')
    expect(shHtml).toContain('<span class="hl-kw">ferry</span>')
    expect(shHtml).toContain('<span class="hl-var">--full</span>')
    expect(shHtml).not.toContain('<img')
    expect(shHtml).toContain('&lt;img')

    // 流式输出中途尚未闭合的引号与注释不会死循环或抛错
    const partial = '{\n  "endpoint": "https://api.example.com/v1'
    const jsonHtml = highlightCode(partial, 'json')
    expect(jsonHtml).toContain('<span class="hl-key">&quot;endpoint&quot;</span>')
    expect(jsonHtml).toContain('<span class="hl-str">&quot;https://api.example.com/v1</span>')
  })
})
