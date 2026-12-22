"""用 Playwright Chromium 实测总览的 Enter、空格和焦点框。需要 desktop 依赖及 Python Playwright。"""

import json
import subprocess
from pathlib import Path

from playwright.sync_api import sync_playwright

# 只替换业务状态、远程命令和非被测弹窗。保留真实 Element Plus 提示框的键盘处理。
DESKTOP = Path(__file__).resolve().parents[2] / "desktop"
BUILD = r"""
import { build } from 'vite'
import vue from '@vitejs/plugin-vue'
import { resolve } from 'node:path'

const mocks = {
  ui: 'export const HOVER_DELAY = 300',
  speedtest: 'export const speedTestDialog = {}',
  ferry: `export const call = async () => [
    { id: 't', kind: 'local', target: 'dev', local: '8081', remote: 'localhost:8080', active: 1 }
  ]`,
  'FilesDrawer.vue': 'export default {}',
  state: `
    import { ref, watch } from 'vue'
    export const projects = ref([{ name: 'Demo', path: '/demo' }]), projectSummary = {}, projectTraits = {}
    export const CONN_PREFIX = 'conn:', connectionsPath = ref('/sample')
    export const connections = ref([{ name: 'dev', title: 'Server', host: 'localhost', port: 22, user: 'test' }])
    export const terminalShown = ref(false), terminals = [], pageTerminals = []
    export const drawerOpen = ref(false), selectedTaskId = ref(null)
    export const tasks = [{ title: 'Test task', id: 1, config: '/demo', status: 'failed',
      startedAt: 100, endedAt: 200, lines: [], retry: () => events.push('retry') }]
    export const selectProject = p => events.push(p), addTerminal = () => events.push('terminal')
    export const uiPref = () => '', setUiPref = () => {}, loadConnections = () => {}, loadTaskHistory = () => {}
    watch(drawerOpen, open => { if (open) { events.push('drawer'); drawerOpen.value = false } })
  `,
}
const entry = resolve('keyboard-demo.js')
const fixture = {
  name: 'overview-keyboard', enforce: 'pre',
  resolveId(id, from) {
    if (id === entry) return id
    const name = id.replace(/^.*[\\/]/, '').replace(/\.ts$/, '')
    if (from?.includes('OverviewView.vue') && Object.hasOwn(mocks, name)) return resolve('demo-' + name + '.js')
  },
  load(id) {
    if (id === entry) return `
      import { createApp, h } from 'vue'
      import ElementPlus from 'element-plus'
      import 'element-plus/dist/index.css'
      import './src/style.css'
      import Overview from './src/components/OverviewView.vue'
      window.events = []
      createApp({ render: () => h(Overview, { onOpenTunnels: () => events.push('tunnel') }) })
        .use(ElementPlus).mount('#app')
    `
    for (const [key, source] of Object.entries(mocks)) {
      if (id === resolve('demo-' + key + '.js')) return source
    }
  },
}
const { output } = await build({
  configFile: false, plugins: [fixture, vue()], logLevel: 'silent',
  build: { write: false, cssCodeSplit: false, rollupOptions: { input: entry, output: { format: 'iife' } } },
})
console.log(JSON.stringify({
  script: output.find(f => f.isEntry).code,
  css: output.filter(f => f.fileName.endsWith('.css')).map(f => f.source).join('\n'),
}))
"""


def check_keys(page, selector, event):
    button = page.locator(selector).first
    button.wait_for()
    for key in ("Enter", "Space"):
        page.keyboard.press("Tab")
        button.focus()
        assert button.evaluate("e => e.matches(':focus-visible')"), selector
        outline = button.evaluate("""e => {
          const card = e.closest('.ov-proj-card,.ov-tunnel-item,.ov-conn-row,.ov-conn-tile,.ov-task-item')
          const style = getComputedStyle(e.classList.contains('ov-open') ? card : e)
          return [style.outlineStyle, style.outlineOffset]
        }""")
        assert outline == ["solid", "-2px"], (selector, outline)
        page.evaluate("events.length = 0")
        page.keyboard.press(key)
        actual = page.evaluate("events.slice()")
        assert actual == [event], (selector, key, actual)
    print(selector, "PASS")


def main():
    result = subprocess.run(
        ["node", "--input-type=module"], input=BUILD, cwd=DESKTOP,
        encoding="utf8", stdout=subprocess.PIPE, check=True,
    )
    bundle = json.loads(result.stdout)
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(headless=True)
        page = browser.new_page(viewport={"width": 1350, "height": 810}, reduced_motion="reduce", offline=True)
        page.set_default_timeout(4000)
        page.set_content('<!doctype html><html><body><div id="app"></div></body></html>')
        page.add_style_tag(content=bundle["css"])
        page.add_script_tag(content=bundle["script"])
        assert page.locator('[role=button] button,button button').count() == 0
        check_keys(page, ".ov-proj-card .ov-open", "/demo")
        check_keys(page, ".ov-proj-card .ov-mini-btn", "drawer")
        check_keys(page, ".ov-conn-row .ov-open", "conn:dev")
        check_keys(page, ".ov-conn-row .ov-op-btn", "terminal")
        check_keys(page, ".ov-tunnel-item .ov-open", "tunnel")
        check_keys(page, ".ov-task-item .ov-open", "drawer")
        check_keys(page, ".ov-retry-btn", "retry")
        page.get_by_role("button", name="紧凑卡片视图").focus()
        page.keyboard.press("Space")
        check_keys(page, ".ov-conn-tile .ov-open", "conn:dev")
        check_keys(page, ".ov-conn-tile .ov-mini-btn", "terminal")
        browser.close()


if __name__ == "__main__":
    main()
