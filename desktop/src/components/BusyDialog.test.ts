// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const callMock = vi.hoisted(() => vi.fn())
const confirmMock = vi.hoisted(() => vi.fn())
const msgErrorMock = vi.hoisted(() => vi.fn())

vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  call: (...args: unknown[]) => callMock(...args),
}))
vi.mock('element-plus', () => ({
  ElMessage: { error: (...a: unknown[]) => msgErrorMock(...a) },
  ElMessageBox: { confirm: (...a: unknown[]) => confirmMock(...a) },
  ElResult: { render: () => h('div', { class: 'el-result' }) },
}))
vi.mock('element-plus/es/components/result/style/css', () => ({}))

const { default: BusyDialog } = await import('./BusyDialog.vue')

afterEach(() => {
  vi.clearAllMocks()
})

function mountBusy(items: Array<{ app: string; path: string; holders: Array<{ pid: number; name: string }> }>) {
  const root = node('root')
  const app = renderer.createApp(BusyDialog as never, {
    config: '/p/ferry.yaml',
    target: 'prod',
    items,
  })
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.config.globalProperties.HOVER_DELAY = 300
  app.component('ElDialog', {
    props: ['modelValue', 'closeOnClickModal', 'closeOnPressEscape', 'showClose', 'beforeClose'],
    emits: ['update:modelValue', 'closed'],
    setup(p: Record<string, unknown>, { slots }: SetupContext) {
      return () =>
        h(
          'div',
          {
            class: 'el-dialog',
            'data-open': String(!!p.modelValue),
            'data-close-modal': String(!!p.closeOnClickModal),
            'data-close-esc': String(!!p.closeOnPressEscape),
            'data-show-close': String(!!p.showClose),
          },
          [slots.default?.(), slots.footer?.()],
        )
    },
  })
  app.component('ElButton', {
    props: ['disabled', 'loading'],
    emits: ['click'],
    setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
      return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
    },
  })
  app.component('ElTable', { setup: () => () => h('table') })
  app.component('ElTableColumn', { setup: () => () => null })
  app.component('ElTooltip', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => slots.default?.() })
  app.directive('loading', {})
  app.mount(root)
  const findBtn = (label: string) => all(root).find((n) => n.tag === 'button' && text(n).trim() === label)!
  const findDialog = () => all(root).find((n) => String(n.props.class ?? '').includes('el-dialog'))!
  return { root, app, findBtn, findDialog }
}

describe('B206: BusyDialog killAll 跳过连带退出的 PID 并在卸载后中止循环', () => {
  it('父进程 101 结束后子进程 102 连带退出时，跳过 --kill 102 并继续清理独立进程 103', async () => {
    confirmMock.mockResolvedValueOnce('confirm')
    callMock
      // 结束 101 后，后端返回仅剩 103（子进程 102 已随父进程退出）
      .mockResolvedValueOnce([{ app: 'api', path: 'api.jar', holders: [{ pid: 103, name: 'java.exe' }] }])
      // 结束 103 后，全部释放
      .mockResolvedValueOnce([])

    const { app, findBtn } = mountBusy([
      {
        app: 'api',
        path: 'api.jar',
        holders: [
          { pid: 101, name: 'runner.exe' },
          { pid: 102, name: 'java.exe' },
          { pid: 103, name: 'java.exe' },
        ],
      },
    ])

    try {
      await nextTick()
      ;(findBtn('全部结束').props.onClick as () => void)()
      await vi.waitFor(() => expect(callMock).toHaveBeenCalledTimes(2))

      expect(callMock).toHaveBeenNthCalledWith(1, ['busy', 'prod', 'api', '-c', '/p/ferry.yaml', '--kill', '101'])
      expect(callMock).toHaveBeenNthCalledWith(2, ['busy', 'prod', 'api', '-c', '/p/ferry.yaml', '--kill', '103'])
      expect(msgErrorMock).not.toHaveBeenCalled()
    } finally {
      app.unmount()
    }
  })

  it('正在结束进程期间禁止关闭按钮与弹窗关闭，且组件卸载后立即中止后续 PID 终止循环', async () => {
    confirmMock.mockResolvedValueOnce('confirm')
    let finishFirstKill!: (items: unknown[]) => void
    callMock.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          finishFirstKill = resolve
        }),
    )

    const { app, findBtn, findDialog } = mountBusy([
      {
        app: 'api',
        path: 'api.jar',
        holders: [
          { pid: 201, name: 'java.exe' },
          { pid: 202, name: 'java.exe' },
        ],
      },
    ])

    await nextTick()
    ;(findBtn('全部结束').props.onClick as () => void)()
    await vi.waitFor(() => expect(callMock).toHaveBeenCalledTimes(1))
    await nextTick()

    // 进行中时禁止关闭弹窗与点关闭按钮
    expect(findBtn('关闭').props.disabled).toBe(true)
    expect(findDialog().props['data-close-modal']).toBe('false')
    expect(findDialog().props['data-close-esc']).toBe('false')
    expect(findDialog().props['data-show-close']).toBe('false')

    // 卸载组件后再返回第一次 kill 结果：绝不再发 --kill 202
    app.unmount()
    finishFirstKill([{ app: 'api', path: 'api.jar', holders: [{ pid: 202, name: 'java.exe' }] }])
    await nextTick()
    await Promise.resolve()
    expect(callMock).toHaveBeenCalledTimes(1)
  })
})
