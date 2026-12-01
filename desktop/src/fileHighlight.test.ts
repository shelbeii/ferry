import { describe, expect, it } from 'vitest'
import { detectPreviewLanguage, fileHighlightExtensions } from './fileHighlight'

describe('文件预览语法高亮识别', () => {
  it('按常见运维文件后缀正确识别语言', () => {
    expect(detectPreviewLanguage('/opt/app/ferry.yaml')).toBe('yaml')
    expect(detectPreviewLanguage('/opt/app/docker-compose.yml')).toBe('yaml')
    expect(detectPreviewLanguage('/opt/app/init.sql')).toBe('sql')
    expect(detectPreviewLanguage('/opt/app/package.json')).toBe('json')
    expect(detectPreviewLanguage('/var/log/app/20261127.log')).toBe('log')
    expect(detectPreviewLanguage('/var/log/app/error.log.2026-12-01')).toBe('log')
    expect(detectPreviewLanguage('/opt/app/start.sh')).toBe('shell')
    expect(detectPreviewLanguage('/etc/nginx/nginx.conf')).toBe('config')
    expect(detectPreviewLanguage('/opt/app/.env.production')).toBe('config')
    expect(detectPreviewLanguage('/etc/systemd/system/app.service')).toBe('config')
    expect(detectPreviewLanguage('/opt/app/Dockerfile')).toBe('config')
    expect(detectPreviewLanguage('/opt/app/README.txt')).toBe('plain')
  })

  it('明暗主题均可生成高亮扩展，纯文本不附加多余扩展', () => {
    expect(fileHighlightExtensions('/opt/app/ferry.yaml', false)).toHaveLength(2)
    expect(fileHighlightExtensions('/opt/app/ferry.yaml', true)).toHaveLength(2)
    expect(fileHighlightExtensions('/opt/app/app.log', false)).toHaveLength(2)
    expect(fileHighlightExtensions('/opt/app/README.txt', false)).toEqual([])
  })
})
