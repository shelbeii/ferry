// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, ref, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import type { Task } from '../state'

const { readCallMock, callMock, startTaskMock, msgSuccessMock } = vi.hoisted(() => ({
  readCallMock: vi.fn(),
  callMock: vi.fn(),
  startTaskMock: vi.fn(),
  msgSuccessMock: vi.fn(),
}))

vi.mock('element-plus', () => ({
  ElMessage: {
    success: (...a: unknown[]) => msgSuccessMock(...a),
    warning: vi.fn(),
    error: vi.fn(),
  },
  ElMessageBox: { confirm: vi.fn() },
}))
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  call: (...a: unknown[]) => callMock(...a),
}))
vi.mock('../readRequests', async (orig) => ({
  ...(await orig<typeof import('../readRequests')>()),
  readCall: (...a: unknown[]) => readCallMock(...a),
}))
vi.mock('../state', async () => {
  const { ref: rf } = await import('vue')
  return {
    customInstallRequest: rf(null),
    secretRequest: rf(null),
    selinuxTick: rf(0),
    startTask: (...a: unknown[]) => startTaskMock(...a),
    trustRequest: rf(null),
    trustedTick: rf(0),
  }
})
vi.mock('../glass/runtime', () => ({ glass: { enabled: false } }))
vi.mock('../cascade', () => ({ useCascade: () => ({ play: vi.fn() }) }))
vi.mock('../hoverTip', () => ({ useTextHoverTip: () => ({ tip: ref(null), over: vi.fn(), hide: vi.fn() }) }))
vi.mock('./glass/GlassPane.vue', () => ({ default: { render: () => null } }))
vi.mock('./LoadingBlock.vue', () => ({ default: { render: () => h('div') } }))
vi.mock('./InstallSoftwareDialog.vue', () => ({ default: { render: () => null } }))
vi.mock('./SoftwareLogsDialog.vue', () => ({ default: { render: () => null } }))
vi.mock('./SoftwareConfigDialog.vue', () => ({ default: { render: () => null } }))
vi.mock('./FilesDrawer.vue', () => ({ default: { render: () => null } }))
vi.mock('./SoftwareWebDialog.vue', () => ({ default: { render: () => null } }))
vi.mock('./RowActions.vue', () => ({
  default: {
    props: ['actions'],
    setup(p: { actions: Array<{ id: string; label: string; run: () => void }> }) {
      return () =>
        h(
          'div',
          { class: 'row-actions-stub' },
          p.actions.map((a) => h('button', { type: 'button', 'data-action': a.id, onClick: a.run }, a.label)),
        )
    },
  },
}))

const { default: SoftwarePanel } = await import('./SoftwarePanel.vue')

const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => {
  vi.clearAllMocks()
})

function mountSoftwarePanel(initialTarget = 't1', config = '/p/ferry.yaml') {
  const targetRef = ref(initialTarget)
  const root = node('root')
  const dialogClosedHandlers = new Map<string, () => void>()
  const app = renderer.createApp({
    setup() {
      return () =>
        h(SoftwarePanel, {
          config,
          target: targetRef.value,
          host: '10.0.0.1',
          connected: true,
        })
    },
  })
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.config.globalProperties.HOVER_DELAY = 300
  app.component('ElDialog', {
    props: ['modelValue', 'title'],
    emits: ['update:modelValue', 'closed'],
    setup(p: { modelValue?: boolean; title?: string }, { slots, emit }: SetupContext) {
      return () => {
        if (p.title) dialogClosedHandlers.set(p.title, () => emit('closed'))
        if (!p.modelValue) return null
        return h('div', { class: 'el-dialog', 'data-title': p.title }, [slots.default?.(), slots.footer?.()])
      }
    },
  })
  app.component('ElAlert', {
    props: ['title'],
    setup(p: { title?: string }, { slots }: SetupContext) {
      return () => h('div', { class: 'el-alert' }, [p.title ?? '', slots.title?.(), slots.default?.()])
    },
  })
  app.component('ElForm', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('form', null, slots.default?.()) })
  app.component('ElFormItem', {
    props: ['label'],
    setup(p: { label?: string }, { slots }: SetupContext) {
      return () => h('div', { class: 'form-item', 'data-label': p.label }, slots.default?.())
    },
  })
  app.component('ElInput', {
    props: ['modelValue', 'placeholder'],
    emits: ['update:modelValue'],
    setup(p: Record<string, unknown>, { emit }: SetupContext) {
      return () => h('input', { value: p.modelValue, placeholder: p.placeholder, onInput: (v: string) => emit('update:modelValue', v) })
    },
  })
  app.component('ElInputNumber', {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    setup(p: Record<string, unknown>, { emit }: SetupContext) {
      return () => h('input', { type: 'number', value: p.modelValue, onInput: (v: number) => emit('update:modelValue', v) })
    },
  })
  app.component('ElSelect', {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    setup(p: Record<string, unknown>, { slots, emit }: SetupContext) {
      return () => h('select', { value: p.modelValue, onChange: (v: string) => emit('update:modelValue', v) }, slots.default?.())
    },
  })
  app.component('ElOption', {
    props: ['value', 'label'],
    setup(p: Record<string, unknown>) {
      return () => h('option', { value: p.value }, String(p.label ?? ''))
    },
  })
  app.component('ElCheckbox', {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    setup(p: Record<string, unknown>, { slots, emit }: SetupContext) {
      return () =>
        h(
          'label',
          { class: 'el-checkbox', 'data-checked': String(!!p.modelValue), onClick: () => emit('update:modelValue', !p.modelValue) },
          slots.default?.(),
        )
    },
  })
  app.component('ElRadioGroup', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
  app.component('ElRadio', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElRadioButton', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElTooltip', { inheritAttrs: false, setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => slots.default?.() })
  app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElEmpty', { setup: () => () => h('div') })
  app.component('ElButton', {
    props: ['disabled', 'loading'],
    emits: ['click'],
    setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
      return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
    },
  })
  app.mount(root)
  return { root, app, targetRef, dialogClosedHandlers }
}

describe('B226: SoftwarePanel 本机包升级不透传线上 latest 且支持跨大版本确认', () => {
  it('同大版本本机包留空不传 --version，跨大版本本机包弹出确认并携带 --major', async () => {
    readCallMock.mockImplementation(async (args: string[]) => {
      if (args[0] === 'software' && args[1] === 'latest') return { version: '7.4.1' }
      if (args[0] === 'software' && args[1] === 'lib') {
        return [
          { id: 'p1', file: 'redis-6.2.15.tar.gz', version: '6.2.15', size: 100, sha256: 'aaa' },
          { id: 'p2', file: 'redis-7.2.4.tar.gz', version: '7.2.4', size: 100, sha256: 'bbb' },
          { id: 'p3', file: 'redis-custom.tar.gz', size: 100, sha256: 'ccc' },
        ]
      }
      return {
        docker: 'ok',
        items: [
          {
            name: 'Redis',
            instance: 'redis-main',
            kind: 'redis',
            version: '6.2.14',
            state: 'running',
            via: 'systemd',
            unit: 'ferry-redis-main.service',
            upgradable: true,
          },
        ],
      }
    })

    const { app, root } = mountSoftwarePanel('t-b226', '/cfg/b226.yaml')
    try {
      await flush()
      await nextTick()

      // 打开升级弹窗
      const upAction = all(root).find((n) => n.tag === 'button' && n.props['data-action'] === 'upgrade')!
      ;(upAction.props.onClick as () => void)()
      await flush()
      await nextTick()

      const dlg = () => all(root).find((n) => n.props.class === 'el-dialog' && String(n.props['data-title']).includes('升级'))!
      const pkgSelect = () => all(dlg()).find((n) => n.tag === 'select')!
      const verInput = () => all(dlg()).find((n) => n.tag === 'input')!
      const runBtn = () => all(dlg()).find((n) => n.tag === 'button' && text(n).trim() === '升级')!

      // 场景 1：选择同大版本补丁包 6.2.15（线上 latest 是 7.4.1），留空版本框
      ;(pkgSelect().props.onChange as (v: string) => void)('redis-6.2.15.tar.gz')
      await nextTick()
      expect(text(dlg())).not.toContain('跨大版本升级')
      expect(runBtn().props.disabled).toBe(false)

      // 场景 2：选择无版本号元数据的本机包，绝不回退到线上 7.4.1
      ;(pkgSelect().props.onChange as (v: string) => void)('redis-custom.tar.gz')
      await nextTick()
      expect(text(dlg())).not.toContain('跨大版本升级')
      expect(runBtn().props.disabled).toBe(false)

      // 场景 3：选择跨大版本本机包 7.2.4，必须展示跨大版本确认并要求勾选
      ;(pkgSelect().props.onChange as (v: string) => void)('redis-7.2.4.tar.gz')
      await nextTick()
      expect(text(dlg())).toContain('从 6.2.14 升到 7.2.4 是跨大版本升级')
      expect(runBtn().props.disabled).toBe(true)

      const majorCheck = all(dlg()).find((n) => n.props.class === 'el-checkbox')!
      ;(majorCheck.props.onClick as () => void)()
      await nextTick()
      expect(runBtn().props.disabled).toBe(false)
      ;(runBtn().props.onClick as () => void)()
      await nextTick()

      expect(startTaskMock).toHaveBeenCalledTimes(1)
      const args1 = startTaskMock.mock.calls[0][1] as string[]
      expect(args1).toEqual(['software', 'upgrade', 't-b226', 'redis-main', '--package', 'redis-7.2.4.tar.gz', '--major', '-c', '/cfg/b226.yaml'])
      expect(args1).not.toContain('--version')

      // 场景 4：同大版本本机包提交，不传 --version 也不传 --major
      startTaskMock.mockClear()
      ;(upAction.props.onClick as () => void)()
      await flush()
      await nextTick()
      ;(pkgSelect().props.onChange as (v: string) => void)('redis-6.2.15.tar.gz')
      await nextTick()
      ;(runBtn().props.onClick as () => void)()
      await nextTick()
      expect(startTaskMock.mock.calls[0][1]).toEqual(['software', 'upgrade', 't-b226', 'redis-main', '--package', 'redis-6.2.15.tar.gz', '-c', '/cfg/b226.yaml'])

      // 场景 5：本机包 + 手填版本号：正常透传手填的 --version（且跨大版本携带 --major）
      startTaskMock.mockClear()
      ;(upAction.props.onClick as () => void)()
      await flush()
      await nextTick()
      ;(pkgSelect().props.onChange as (v: string) => void)('redis-custom.tar.gz')
      ;(verInput().props.onInput as (v: string) => void)('7.2.4')
      await nextTick()
      const majorCheck2 = all(dlg()).find((n) => n.props.class === 'el-checkbox')!
      ;(majorCheck2.props.onClick as () => void)()
      await nextTick()
      ;(runBtn().props.onClick as () => void)()
      await nextTick()
      expect(startTaskMock.mock.calls[0][1]).toEqual([
        'software',
        'upgrade',
        't-b226',
        'redis-main',
        '--version',
        '7.2.4',
        '--package',
        'redis-custom.tar.gz',
        '--major',
        '-c',
        '/cfg/b226.yaml',
      ])
    } finally {
      app.unmount()
    }
  })
})

describe('B235: SoftwareServiceDialog 保存即卸载后仍正确刷新当前目标或失效原目标缓存', () => {
  it('弹窗保存关闭卸载后，后台任务完成仍触发 refreshTarget；切目标或卸载后失效原缓存不误刷', async () => {
    const swList = {
      docker: 'ok',
      items: [
        {
          name: 'AppSvc',
          instance: 'svc-a',
          kind: 'custom',
          version: '1.0',
          state: 'running',
          via: 'systemd',
          unit: 'ferry-svc-a.service',
        },
      ],
    }
    readCallMock.mockResolvedValue(swList)
    callMock.mockResolvedValue({
      unit: 'ferry-svc-a.service',
      user: 'ferry',
      dir: '/opt/svc-a',
      exec: '/opt/svc-a/bin',
      serviceType: 'simple',
      readyMode: 'tcp',
      readyPort: 8080,
    })

    const { app, root, targetRef, dialogClosedHandlers } = mountSoftwarePanel('srv-a', '/cfg/b235.yaml')
    try {
      await flush()
      await nextTick()
      expect(readCallMock).toHaveBeenCalledTimes(1)

      // 1. 打开服务设置并点保存：弹窗立即关闭并卸载，随后任务完成应刷新 srv-a
      const svcAction = all(root).find((n) => n.tag === 'button' && n.props['data-action'] === 'service')!
      ;(svcAction.props.onClick as () => void)()
      await flush()
      await nextTick()

      const saveBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '保存并重启验证')!
      ;(saveBtn.props.onClick as () => void)()
      await nextTick()
      // 模拟 ElDialog 关闭动画结束触发 @closed 卸载 SoftwareServiceDialog
      dialogClosedHandlers.get('服务设置 · svc-a')?.()
      await nextTick()
      expect(all(root).find((n) => n.props['data-title'] === '服务设置 · svc-a')).toBeUndefined()

      // 后台任务在弹窗卸载后完成
      expect(startTaskMock).toHaveBeenCalledTimes(1)
      const onDone1 = startTaskMock.mock.calls[0][2] as (t: Task) => void
      onDone1({ status: 'ok' } as Task)
      await flush()
      expect(readCallMock).toHaveBeenCalledTimes(2)
      expect(readCallMock).toHaveBeenLastCalledWith(['software', 'srv-a', '-c', '/cfg/b235.yaml'], expect.anything(), {}, expect.anything())

      // 2. 再次保存后趁任务执行切到 srv-b：任务完成时不误刷 srv-b，而是失效 srv-a 缓存，切回 srv-a 时重新加载
      startTaskMock.mockClear()
      ;(svcAction.props.onClick as () => void)()
      await flush()
      await nextTick()
      const saveBtn2 = all(root).find((n) => n.tag === 'button' && text(n).trim() === '保存并重启验证')!
      ;(saveBtn2.props.onClick as () => void)()
      await nextTick()

      targetRef.value = 'srv-b'
      await flush()
      await nextTick()
      const countBeforeDone = readCallMock.mock.calls.length
      const onDone2 = startTaskMock.mock.calls[0][2] as (t: Task) => void
      onDone2({ status: 'ok' } as Task)
      await flush()
      // 绝不误刷当前目标 srv-b
      expect(readCallMock.mock.calls.length).toBe(countBeforeDone)

      // 切回 srv-a 时因缓存已失效，自动重新拉取
      targetRef.value = 'srv-a'
      await flush()
      expect(readCallMock.mock.calls.length).toBe(countBeforeDone + 1)
      expect(readCallMock).toHaveBeenLastCalledWith(['software', 'srv-a', '-c', '/cfg/b235.yaml'], expect.anything(), {}, expect.anything())
    } finally {
      app.unmount()
    }
  })
})
