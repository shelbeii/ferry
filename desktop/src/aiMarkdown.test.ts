import { describe, expect, it } from 'vitest'
import { classifyAiError, renderMarkdown, renderMarkdownIncremental, type IncrementalMarkdownState } from './aiMarkdown'

describe('AI Markdown 渲染与代码块复制头', () => {
  it('围栏代码块输出语言标签和复制按钮，并转义代码与裸 HTML', () => {
    const html = renderMarkdown('```bash\necho "<script>alert(1)</script>"\n```')
    expect(html).toContain('class="code-block"')
    expect(html).toContain('<span class="code-lang">bash</span>')
    expect(html).toContain('data-copy-code="1"')
    expect(html).not.toContain('<script>alert(1)</script>')
    expect(html).toContain('&lt;script&gt;alert(1)&lt;/script&gt;')
  })

  it('B233: 未标注语言的代码块回退为 text，禁止 javascript: 链接，外部链接去除原生 href 改用 data-external-href 与 draggable=false，表格套横向滚动容器', () => {
    const html = renderMarkdown(
      '```\nplain\n```\n\n[xss](javascript:alert(1)) [ok](https://example.com) https://ops.example.com/health\n\n| A | B |\n| - | - |\n| 1 | 2 |',
    )
    expect(html).toContain('<span class="code-lang">text</span>')
    expect(html).not.toMatch(/\shref=/)
    expect(html).not.toContain('href="javascript:')
    expect(html).not.toContain('data-external-href="javascript:')
    expect(html).toContain('data-external-href="https://example.com"')
    expect(html).toContain('data-external-href="https://ops.example.com/health"')
    expect(html).toContain('draggable="false"')
    expect(html).toContain('role="link"')
    expect(html).toContain('<div class="table-wrap"><table>')
  })

  it('块级封存增量流式渲染与全量 renderMarkdown 输出 100% 字节一致且自动冻结已闭合前序块', () => {
    const fullDoc = [
      '已对 **shop / prod** 服务器完成全链路巡检，整体运行稳定，发现一处慢查询可优化。\n',
      '```yaml\nversion: 1\nproject: shop\ntargets:\n  prod:\n    host: 10.0.0.11\n    user: deployer\n    root: /srv/shop\n```\n',
      '### 1. 排查明细列表\n\n- `api` 服务：端口 `8080` 健康检查 `200 OK`\n\n- `web` 服务：Nginx TLS 证书剩余 `68 天`\n',
      '```sql\nSELECT id, order_no, total_amount\nFROM orders\nWHERE status = \'PAID\'\nORDER BY created_at DESC\nLIMIT 20;\n```\n',
      '### 2. 索引调优建议\n\n建议在业务低峰期添加联合索引以消除全表扫描，预计延迟可从 `180ms` 降至 `4ms` 以内。',
    ].join('\n')

    let st: IncrementalMarkdownState | undefined
    for (let end = 12; end <= fullDoc.length; end += 17) {
      const slice = fullDoc.slice(0, end)
      const res = renderMarkdownIncremental(slice, st)
      st = res.state
      expect(res.html).toBe(renderMarkdown(slice))
    }
    const finalRes = renderMarkdownIncremental(fullDoc, st)
    expect(finalRes.state.frozenLen).toBeGreaterThan(220)
    expect(finalRes.html).toBe(renderMarkdown(fullDoc))
  })
})

describe('AI 错误分类', () => {
  it('区分主动停止、鉴权配置错误、临时限流/超时和普通错误', () => {
    expect(classifyAiError('已停止')).toBe('cancelled')
    expect(classifyAiError('模型接口返回 401：invalid api key')).toBe('auth')
    expect(classifyAiError('还没有设置 AI 模型的 API Key')).toBe('auth')
    expect(classifyAiError('模型接口返回 429：rate limit exceeded')).toBe('transient')
    expect(classifyAiError('读取模型的回复中断了：EOF')).toBe('transient')
    expect(classifyAiError('目标服务器不存在')).toBe('generic')
  })
})
