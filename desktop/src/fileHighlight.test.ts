import { describe, expect, it } from 'vitest'
import { detectPreviewLanguage, fileHighlightExtensions } from './fileHighlight'

describe('fileHighlight language detection and extensions', () => {
  it('detects newly added and existing preview languages', () => {
    expect(detectPreviewLanguage('/app/ferry.yaml')).toBe('yaml')
    expect(detectPreviewLanguage('/app/schema.sql')).toBe('sql')
    expect(detectPreviewLanguage('/app/package.json')).toBe('json')
    expect(detectPreviewLanguage('/var/log/app.log.2026-01-01')).toBe('log')
    expect(detectPreviewLanguage('/usr/local/bin/deploy.sh')).toBe('shell')
    expect(detectPreviewLanguage('/src/main.go')).toBe('go')
    expect(detectPreviewLanguage('/web/app.tsx')).toBe('js')
    expect(detectPreviewLanguage('/scripts/run.py')).toBe('python')
    expect(detectPreviewLanguage('/src/Main.java')).toBe('java')
    expect(detectPreviewLanguage('/src/lib.rs')).toBe('java')
    expect(detectPreviewLanguage('/web/index.html')).toBe('markup')
    expect(detectPreviewLanguage('/web/App.vue')).toBe('markup')
    expect(detectPreviewLanguage('/web/logo.svg')).toBe('markup')
    expect(detectPreviewLanguage('/web/style.scss')).toBe('css')
    expect(detectPreviewLanguage('/etc/nginx/nginx.conf')).toBe('nginx')
    expect(detectPreviewLanguage('/etc/nginx/conf.d/site.conf')).toBe('nginx')
    expect(detectPreviewLanguage('/docs/README.md')).toBe('markdown')
    expect(detectPreviewLanguage('/etc/app/.env.prod')).toBe('config')
    expect(detectPreviewLanguage('/app/README.txt')).toBe('plain')
  })

  it('builds CodeMirror extensions for all highlighted languages in light and dark mode', () => {
    for (const file of ['a.go', 'a.ts', 'a.py', 'a.java', 'a.html', 'a.css', '/etc/nginx/nginx.conf', 'README.md']) {
      expect(fileHighlightExtensions(file, false)).toHaveLength(2)
      expect(fileHighlightExtensions(file, true)).toHaveLength(2)
    }
    expect(fileHighlightExtensions('notes.txt', false)).toHaveLength(0)
  })
})
