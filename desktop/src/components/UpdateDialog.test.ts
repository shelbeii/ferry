// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const mocks = vi.hoisted(() => ({
  checkUpdate: vi.fn(),
  installUpdate: vi.fn(),
  cancelUpdate: vi.fn(),
  exitApp: vi.fn(),
  openUrl: vi.fn(),
}))

vi.mock('../platform', () => ({
  isTauri: true,
  exitApp: () => mocks.exitApp(),
  openUrl: (u: string) => mocks.openUrl(u),
}))
vi.mock('../state', async () => {
  const { reactive, ref } = await import('vue')
  return { tasks: reactive([]), terminals: reactive([]), pageTerminals: reactive([]), appSettings: ref(null), resolvedTheme: ref('light') }
})
vi.mock('../update', async (orig) => {
  const actual = await orig<typeof import('../update')>()
  return {
    ...actual,
    checkUpdate: (...a: unknown[]) => mocks.checkUpdate(...a),
    installUpdate: (...a: unknown[]) => mocks.installUpdate(...a),
    cancelUpdate: (...a: unknown[]) => mocks.cancelUpdate(...a),
  }
})
vi.mock('element-plus', () => ({
  ElMessage: { error: vi.fn() },
  ElNotification: vi.fn(),
}))

const { updater } = await import('../update')
const { default: UpdateDialog } = await import('./UpdateDialog.vue')

function resetUpdater() {
  Object.assign(updater, {
    info: undefined,
    checking: false,
    checkError: '',
    checkedAt: 0,
    mismatch: undefined,
    staleBinaries: 0,
    dialog: false,
    phase: '',
    done: 0,
    total: 0,
    error: '',
    message: '',
  })
}

afterEach(() => {
  resetUpdater()
  vi.clearAllMocks()
})

function mountUpdateDialog() {
  const root = node('root')
  const app = renderer.createApp(UpdateDialog as never)
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.component('ElDialog', {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    setup(p: { modelValue?: boolean }, { slots }: SetupContext) {
      return () => h('div', { class: 'el-dialog', 'data-open': String(!!p.modelValue) }, [slots.default?.(), slots.footer?.()])
    },
  })
  app.component('ElButton', {
    emits: ['click'],
    setup(_p: Record<string, unknown>, { slots, emit }: SetupContext) {
      return () => h('button', { type: 'button', onClick: (e: unknown) => emit('click', e) }, slots.default?.())
    },
  })
  app.component('ElAlert', {
    props: ['title'],
    setup(p: { title?: string }, { slots }: SetupContext) {
      return () => h('div', { class: 'el-alert' }, [p.title ?? '', slots.default?.()])
    },
  })
  app.component('ElProgress', { setup: () => () => h('div', { class: 'el-progress' }) })
  app.mount(root)
  const findBtn = (label: string) => all(root).find((n) => n.tag === 'button' && text(n).trim() === label)
  return { root, app, findBtn }
}

describe('B204: UpdateDialog 关闭 opened 重置状态并区分 Linux replace 与 macOS dmg 文案', () => {
  it('Linux replace 进入 opened 时展示 updater.message 与重启提示，不展示 macOS 拖拽文案；点「稍后」复位 phase', async () => {
    updater.dialog = true
    updater.phase = 'opened'
    updater.message = '已更新 /usr/local/bin/ferry'
    updater.info = {
      current: '0.18.8',
      latest: '0.18.9',
      newer: true,
      page: 'https://github.com/shelbeii/ferry/releases/tag/v0.18.9',
      notes: 'Fix bugs',
      install: 'replace',
    }

    const { root, app, findBtn } = mountUpdateDialog()
    try {
      await nextTick()
      const rendered = text(root)
      expect(rendered).toContain('新版本已更新完成')
      expect(rendered).toContain('已更新 /usr/local/bin/ferry')
      expect(rendered).toContain('退出并重新打开 Ferry 后生效')
      expect(rendered).not.toContain('应用程序')

      const laterBtn = findBtn('稍后')
      expect(laterBtn).toBeDefined()
      ;(laterBtn!.props.onClick as () => void)()
      await nextTick()

      expect(updater.dialog).toBe(false)
      expect(updater.phase).toBe('')
      expect(updater.message).toBe('')
    } finally {
      app.unmount()
    }
  })

  it('macOS dmg 进入 opened 时展示拖拽指引，点击「稍后」复位后再次打开可重新安装', async () => {
    updater.dialog = true
    updater.phase = 'opened'
    updater.info = {
      current: '0.18.8',
      latest: '0.18.9',
      newer: true,
      page: 'https://github.com/shelbeii/ferry/releases/tag/v0.18.9',
      notes: 'Fix bugs',
      install: 'dmg',
    }

    const { root, app, findBtn } = mountUpdateDialog()
    try {
      await nextTick()
      expect(text(root)).toContain('拖到「应用程序」')
      ;(findBtn('稍后')!.props.onClick as () => void)()
      await nextTick()
      expect(updater.phase).toBe('')
      expect(updater.dialog).toBe(false)

      updater.dialog = true
      await nextTick()
      const reopenBtn = findBtn('下载并打开安装包')
      expect(reopenBtn).toBeDefined()
    } finally {
      app.unmount()
    }
  })
})
