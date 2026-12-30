// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createRenderer, h, nextTick, ref, type SetupContext } from 'vue'
import { all, text } from './db/testRenderer'

const {
  ferryMock,
  callMock,
  openUrlMock,
  msgWarnMock,
  msgErrorMock,
  appSettingsRef,
} = vi.hoisted(() => ({
  ferryMock: vi.fn(),
  callMock: vi.fn(),
  openUrlMock: vi.fn(async (_url: string) => {}),
  msgWarnMock: vi.fn(),
  msgErrorMock: vi.fn(),
  appSettingsRef: { value: null as unknown },
}))

vi.mock('element-plus', () => ({
  ElImage: { render: () => h('img') },
  ElMessage: {
    warning: (...a: unknown[]) => msgWarnMock(...a),
    error: (...a: unknown[]) => msgErrorMock(...a),
    success: vi.fn(),
    info: vi.fn(),
  },
  ElPopconfirm: {
    inheritAttrs: false,
    setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.reference?.()),
  },
}))
vi.mock('element-plus/es/components/image/style/css', () => ({}))
vi.mock('element-plus/es/components/image-viewer/style/css', () => ({}))
vi.mock('element-plus/es/components/popconfirm/style/css', () => ({}))
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  ferry: (...a: unknown[]) => ferryMock(...a),
  call: (...a: unknown[]) => callMock(...a),
}))
vi.mock('../platform', () => ({
  onFileDrop: vi.fn(async () => () => {}),
  openUrl: (url: string) => openUrlMock(url),
  pickSaveFile: vi.fn(async () => ''),
}))
vi.mock('../state', async () => {
  const { ref: rf } = await import('vue')
  const settings = rf<unknown>({
    ai: {
      default: 'm1',
      models: [{ id: 'm1', name: 'TestModel', provider: 'openai', model: 'gpt-4o', images: true }],
    },
    ui: { aiStreamEffect: 'none' },
  })
  appSettingsRef.value = settings
  return {
    appSettings: settings,
    secretRequest: rf(null),
    trustRequest: rf(null),
    settingsRequest: rf(null),
    noteConfigWritten: vi.fn(),
  }
})
vi.mock('../glass/runtime', () => ({
  glass: { enabled: false },
  reducedMotion: () => true,
  setVar: vi.fn(),
}))
vi.mock('../aiStreamFx', () => ({
  AiStreamFx: class {
    triggerAtElement() {}
    resetAnchor() {}
    clear() {}
    destroy() {}
  },
}))
vi.mock('./glass/GlassPane.vue', () => ({ default: { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) } }))
vi.mock('./glass/GlassSwitch.vue', () => ({ default: { render: () => h('div') } }))
vi.mock('./glass/GlassButton.vue', () => ({ default: { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('button', null, slots.default?.()) } }))
vi.mock('./SecretForm.vue', () => ({ default: { render: () => h('div') } }))
vi.mock('./AiThinkingView.vue', () => ({ default: { render: () => h('div') } }))
vi.mock('./AiMarkdownView.vue', () => ({
  default: {
    props: ['html', 'animate', 'streaming', 'effect', 'staggerStepMs', 'onEmitElement'],
    setup(p: { html: string }, { attrs }: SetupContext) {
      return () => h('div', { class: 'ai-md-stub', 'data-html': p.html, ...attrs })
    },
  },
}))

const aiDrawerMod = await import('./AiDrawer.vue')
const { default: AiDrawer, formatAiCallTitle, aiCallPurpose } = aiDrawerMod

const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => {
  vi.clearAllMocks()
  vi.unstubAllGlobals()
  const settings = appSettingsRef.value as ReturnType<typeof ref<Record<string, unknown>>>
  settings.value = {
    ai: {
      default: 'm1',
      models: [{ id: 'm1', name: 'TestModel', provider: 'openai', model: 'gpt-4o', images: true }],
    },
    ui: { aiStreamEffect: 'none' },
  }
})

function mountAiDrawer(historyItems: unknown[] = []) {
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('window', {
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    setInterval: globalThis.setInterval.bind(globalThis),
    clearInterval: globalThis.clearInterval.bind(globalThis),
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis),
  })
  vi.stubGlobal('localStorage', {
    getItem: () => null,
    setItem: () => {},
  })
  callMock.mockImplementation(async (args: string[]) => {
    if (args[0] === 'ai-history' && args[1] === 'list') {
      return { items: historyItems.length ? [{ id: 'conv-1', title: 'test', updated: '2026-01-01T00:00:00Z', messages: 1 }] : [] }
    }
    if (args[0] === 'ai-history' && args[1] === 'show') {
      return { id: 'conv-1', items: historyItems }
    }
    return {}
  })

  const open = ref(true)
  interface DomNode {
    tag: string
    text: string
    props: Record<string, unknown>
    children: DomNode[]
    parent?: DomNode
    style: Record<string, string>
    querySelector: () => null
    closest: () => null
    scrollIntoView: () => void
    scrollTop: number
    scrollHeight: number
    clientHeight: number
    addEventListener: () => void
    removeEventListener: () => void
  }
  const makeNode = (tag: string, t = ''): DomNode => ({
    tag,
    text: t,
    props: {},
    children: [],
    style: {},
    querySelector: () => null,
    closest: () => null,
    scrollIntoView: () => {},
    scrollTop: 0,
    scrollHeight: 0,
    clientHeight: 0,
    addEventListener: () => {},
    removeEventListener: () => {},
  })
  const insertNode = (n: DomNode, p: DomNode, before?: DomNode | null) => {
    if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n)
    n.parent = p
    p.children.splice(before ? p.children.indexOf(before) : p.children.length, 0, n)
  }
  const domRenderer = createRenderer<DomNode, DomNode>({
    createElement: (tag) => makeNode(tag),
    createText: (t) => makeNode('text', t),
    createComment: () => makeNode('comment'),
    setText(n, t) { n.text = t },
    setElementText(n, t) { n.text = t; n.children = [] },
    patchProp(n, k, _old, value) { n.props[k] = value },
    insert: insertNode,
    insertStaticContent(content, parent, anchor) {
      const n = makeNode('static', content)
      insertNode(n, parent, anchor)
      return [n, n]
    },
    remove(n) { if (n.parent) n.parent.children = n.parent.children.filter((c) => c !== n) },
    parentNode: (n) => n.parent ?? null,
    nextSibling: (n) => n.parent?.children[n.parent.children.indexOf(n) + 1] ?? null,
  })
  const root = makeNode('root')
  let emitOpened!: () => void
  const app = domRenderer.createApp({
    setup() {
      return () =>
        h(AiDrawer, {
          modelValue: open.value,
          'onUpdate:modelValue': (v: boolean) => (open.value = v),
          config: '/p/ferry.yaml',
          target: 'prod',
          title: 'prod',
        })
    },
  })
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.config.globalProperties.HOVER_DELAY = 300
  app.component('ElDrawer', {
    props: ['modelValue'],
    emits: ['update:modelValue', 'open', 'opened', 'close'],
    setup(_p: Record<string, unknown>, { slots, emit }: SetupContext) {
      emitOpened = () => emit('opened')
      return () => h('div', { class: 'el-drawer' }, [slots.header?.({ titleId: 't', titleClass: 'tc' }), slots.default?.()])
    },
  })
  app.component('ElDialog', { setup: () => () => null })
  app.component('ElPopover', {
    setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, [slots.reference?.(), slots.default?.()]),
  })
  app.component('ElTooltip', {
    inheritAttrs: false,
    setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => slots.default?.(),
  })
  app.component('ElDropdown', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
  app.component('ElDropdownMenu', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
  app.component('ElDropdownItem', { setup: () => () => null })
  app.component('ElCheckbox', { setup: () => () => null })
  app.component('ElCheckboxGroup', { setup: () => () => null })
  app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
  app.component('ElButton', {
    props: ['disabled', 'loading', 'ariaLabel'],
    emits: ['click'],
    setup(p: Record<string, unknown>, { slots, emit, attrs }: SetupContext) {
      return () =>
        h(
          'button',
          {
            type: 'button',
            disabled: p.disabled,
            'aria-label': p.ariaLabel ?? attrs['aria-label'],
            class: attrs.class,
            onClick: (e: unknown) => emit('click', e),
          },
          slots.default?.(),
        )
    },
  })
  app.component('ElInput', {
    props: ['modelValue', 'disabled', 'placeholder', 'ariaLabel'],
    emits: ['update:modelValue', 'keydown', 'paste'],
    setup(p: Record<string, unknown>, { emit, attrs }: SetupContext) {
      return () =>
        h('input', {
          value: p.modelValue,
          disabled: p.disabled,
          placeholder: p.placeholder,
          'aria-label': p.ariaLabel ?? attrs['aria-label'],
          class: attrs.class,
          onInput: (v: string) => emit('update:modelValue', v),
          onKeydown: (e: unknown) => emit('keydown', e),
        })
    },
  })
  app.mount(root)
  emitOpened()
  return { root, app }
}

describe('B229: AiDrawer formatAiCallTitle 对畸形工具入参类型安全不崩溃', () => {
  it('面对 null、原始标量、数组或缺失嵌套字段时均安全返回字符串而不抛 TypeError', () => {
    const cases = [
      { name: 'app_control', input: { action: 'restart', apps: 'api' } },
      { name: 'app_control', input: null },
      { name: 'files_download', input: { paths: '/etc/nginx/nginx.conf' } },
      { name: 'files_download', input: { paths: [123, null, { a: 1 }] } },
      { name: 'files_upload', input: { locals: '/tmp/a.jar', dir: '/opt' } },
      { name: 'port_check', input: { ports: 8080 } },
      { name: 'ssh_disconnect', input: { pids: '1234' } },
      { name: 'deploy', input: { apps: 'web' } },
      { name: 'ask_secret', input: { fields: [null, { label: '密码' }, 'bad'] } },
      { name: 'ask_secret', input: { fields: 'not-array' } },
      { name: 'db_execute', input: { connections: 'main', database: 'shop' } },
      { name: 'redis_execute', input: { connections: 'cache', commands: 123 } },
      { name: 'config_edit', input: { edits: [null, { path: 'targets.prod' }] } },
      { name: 'config_edit', input: 'bad-string' },
      { name: 'software_config_edit', input: ['unexpected-array'] },
      { name: 'backup_status', input: null },
    ]
    for (const c of cases) {
      expect(() => formatAiCallTitle(c)).not.toThrow()
      expect(typeof formatAiCallTitle(c)).toBe('string')
    }
    expect(formatAiCallTitle({ name: 'app_control', input: { action: 'restart', apps: 'api' } })).toBe('重启应用 api')
    expect(formatAiCallTitle({ name: 'files_download', input: { paths: '/etc/nginx/nginx.conf' } })).toBe('下载 nginx.conf')
    expect(formatAiCallTitle({ name: 'files_upload', input: { locals: '/tmp/a.jar', dir: '/opt' } })).toBe('上传 1 个文件到 /opt')
    expect(aiCallPurpose({ input: null })).toBe('')
    expect(aiCallPurpose({ input: { purpose: '检查端口' } })).toBe('检查端口')
  })
})

describe('B021: AiDrawer 拒绝理由输入框 Enter 快捷键在 IME 组合态下不触发拒绝', () => {
  it('isComposing=true 或 keyCode=229 时按 Enter 不提交拒绝，仅正常 Enter 提交', async () => {
    ferryMock.mockReturnValue({ done: Promise.resolve({ ok: true, data: {} }), kill: vi.fn() })
    const { app, root } = mountAiDrawer([
      {
        kind: 'tool',
        call: { id: 'c1', name: 'run_command', input: { command: 'systemctl restart nginx' } },
        waiting: true,
        approval: { id: 'apr-ime', kind: 'cmd', title: '重启 nginx' },
      },
    ])
    try {
      await flush()
      await nextTick()
      const btn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '提意见并拒绝')!
      ;(btn.props.onClick as () => void)()
      await nextTick()

      const reasonInput = all(root).find((n) => n.tag === 'input' && String(n.props.placeholder ?? '').includes('告诉 AI 如何调整方案'))!
      ;(reasonInput.props.onInput as (v: string) => void)('把 nginx 端口改成 16379')
      await nextTick()

      // IME 组合态（isComposing: true）按 Enter 不得触发拒绝
      const prevent1 = vi.fn()
      ;(reasonInput.props.onKeydown as (e: object) => void)({ key: 'Enter', isComposing: true, keyCode: 13, preventDefault: prevent1 })
      expect(prevent1).not.toHaveBeenCalled()
      expect(ferryMock).not.toHaveBeenCalled()

      // 兼容 keyCode === 229（部分 WebView IME 上屏事件）同样不得触发拒绝
      const prevent2 = vi.fn()
      ;(reasonInput.props.onKeydown as (e: object) => void)({ key: 'Enter', isComposing: false, keyCode: 229, preventDefault: prevent2 })
      expect(prevent2).not.toHaveBeenCalled()
      expect(ferryMock).not.toHaveBeenCalled()

      // 非组合态正常按 Enter 才提交拒绝
      const prevent3 = vi.fn()
      ;(reasonInput.props.onKeydown as (e: object) => void)({ key: 'Enter', isComposing: false, keyCode: 13, preventDefault: prevent3 })
      await flush()
      expect(prevent3).toHaveBeenCalledTimes(1)
      expect(ferryMock).toHaveBeenCalledTimes(1)
      expect(ferryMock.mock.calls[0][0]).toContain('--decide')
      expect(ferryMock.mock.calls[0][0]).toContain('reject')
    } finally {
      app.unmount()
    }
  })
})

describe('B231: AiDrawer 排队续发、重新生成与示例问题不清空草稿，且重新生成早退不卡住 editing', () => {
  it('排队消息自动续发与重新生成均保留输入框草稿；无模型时点重新生成不卡住 editing 状态', async () => {
    let finishTurn1!: (r: { ok: boolean; data?: Record<string, unknown> }) => void
    ferryMock
      .mockReturnValueOnce({
        done: new Promise((resolve) => { finishTurn1 = resolve }),
        kill: vi.fn(),
      })
      .mockReturnValueOnce({
        done: Promise.resolve({ ok: true, data: { conv: 'conv-1' } }),
        kill: vi.fn(),
      })
      .mockReturnValueOnce({
        done: Promise.resolve({ ok: true, data: { conv: 'conv-1' } }),
        kill: vi.fn(),
      })

    const { app, root } = mountAiDrawer([
      { kind: 'user', text: '第一问' },
      { kind: 'text', text: '第一答' },
    ])
    try {
      await flush()
      await nextTick()

      const composer = () => all(root).find((n) => n.tag === 'input' && String(n.props.class ?? '').includes('composer-text'))!

      // 1. 先发送第二问进入运行态
      ;(composer().props.onInput as (v: string) => void)('第二问')
      await nextTick()
      const sendBtn = () => all(root).find((n) => n.tag === 'button' && n.props['aria-label'] === '发送消息')!
      ;(sendBtn().props.onClick as () => void)()
      await nextTick()
      expect(ferryMock).toHaveBeenCalledTimes(1)

      // 2. 运行中排队一句，再在输入框里写草稿
      ;(composer().props.onInput as (v: string) => void)('排队的第三问')
      await nextTick()
      const queueBtn = all(root).find((n) => n.tag === 'button' && n.props['aria-label'] === '加入排队')!
      ;(queueBtn.props.onClick as () => void)()
      await nextTick()
      expect(composer().props.value).toBe('')

      ;(composer().props.onInput as (v: string) => void)('正在撰写的第四问草稿')
      await nextTick()

      // 3. 第 1 轮结束自动发送排队消息：第四问草稿必须完整保留
      finishTurn1({ ok: true, data: { conv: 'conv-1' } })
      await flush()
      await nextTick()
      await flush()
      expect(ferryMock).toHaveBeenCalledTimes(2)
      expect(composer().props.value).toBe('正在撰写的第四问草稿')

      // 4. 点重新生成：草稿仍保留
      const regenBtn = () => all(root).find((n) => n.tag === 'button' && text(n).trim() === '重新生成')!
      ;(regenBtn().props.onClick as () => void)()
      await flush()
      await nextTick()
      expect(ferryMock).toHaveBeenCalledTimes(3)
      expect(composer().props.value).toBe('正在撰写的第四问草稿')

      // 5. 清空模型后点重新生成（早退）：绝不显示卡死的“正在改第 N 句”编辑栏
      const settings = appSettingsRef.value as ReturnType<typeof ref<Record<string, unknown>>>
      settings.value = { ai: { default: '', models: [] }, ui: { aiStreamEffect: 'none' } }
      await nextTick()
      ;(regenBtn().props.onClick as () => void)()
      await nextTick()
      expect(msgWarnMock).toHaveBeenCalled()
      expect(all(root).find((n) => String(n.props.class ?? '').includes('edit-bar'))).toBeUndefined()
      expect(composer().props.value).toBe('正在撰写的第四问草稿')
    } finally {
      app.unmount()
    }
  })
})

describe('B232: AiDrawer 审批已被消费后后续模型失败不展示失效的 --decide 重试按钮', () => {
  it('approvalId 已清空时错误卡无重试按钮；approvalId 仍匹配时恢复等待并保留重试按钮', async () => {
    ferryMock
      // 第一次：审批已消费，随后模型汇总 429 失败（data.approvalId 为空）
      .mockReturnValueOnce({
        done: Promise.resolve({ ok: false, error: '模型接口返回 429', data: { pending: false, approvalId: '' } }),
        kill: vi.fn(),
      })
      // 第二次：审批未消费即失败（如网络/密钥失败，data.approvalId 仍为原 ID）
      .mockReturnValueOnce({
        done: Promise.resolve({ ok: false, error: '连接服务器失败', data: { pending: true, approvalId: 'apr-keep' } }),
        kill: vi.fn(),
      })

    const { app, root } = mountAiDrawer([
      {
        kind: 'tool',
        call: { id: 'c1', name: 'run_command', input: { command: 'echo 1' } },
        waiting: true,
        approval: { id: 'apr-consumed', kind: 'cmd', title: '执行改动' },
      },
    ])
    try {
      await flush()
      await nextTick()
      const rejectBtn = () => all(root).find((n) => n.tag === 'button' && text(n).trim() === '不执行')!
      ;(rejectBtn().props.onClick as () => void)()
      await flush()
      await nextTick()

      // 已消费后报错：错误卡片存在，但不提供 --decide 重试按钮
      expect(text(root)).toContain('模型接口返回 429')
      expect(all(root).find((n) => n.tag === 'button' && text(n).trim() === '重试')).toBeUndefined()
    } finally {
      app.unmount()
    }

    // 验证未消费审批失败时仍保留重试按钮
    const { app: app2, root: root2 } = mountAiDrawer([
      {
        kind: 'tool',
        call: { id: 'c2', name: 'run_command', input: { command: 'echo 2' } },
        waiting: true,
        approval: { id: 'apr-keep', kind: 'cmd', title: '执行改动2' },
      },
    ])
    try {
      await flush()
      await nextTick()
      const rejectBtn = all(root2).find((n) => n.tag === 'button' && text(n).trim() === '不执行')!
      ;(rejectBtn.props.onClick as () => void)()
      await flush()
      await nextTick()

      expect(text(root2)).toContain('连接服务器失败')
      expect(all(root2).find((n) => n.tag === 'button' && text(n).trim() === '重试')).toBeDefined()
    } finally {
      app2.unmount()
    }
  })
})

describe('B233: AiDrawer 拦截外链的 auxclick / dragstart / click / Enter，避免主窗口跳转', () => {
  it('中键 auxclick 走 openUrl，右键 auxclick 与 dragstart 拦截不跳走', async () => {
    const { app, root } = mountAiDrawer([
      { kind: 'text', text: '查看 [文档](https://example.com/docs)' },
    ])
    try {
      await flush()
      await nextTick()
      const md = all(root).find((n) => n.props.class === 'ai-md-stub')!
      expect(String(md.props['data-html'])).toContain('data-external-href="https://example.com/docs"')
      expect(String(md.props['data-html'])).not.toMatch(/\shref=/)

      const fakeAnchor = {
        getAttribute: (name: string) => (name === 'data-external-href' ? 'https://example.com/docs' : null),
        closest: (sel: string) => (sel.includes('a[data-external-href]') ? fakeAnchor : null),
      }

      // 中键点击：阻止默认与冒泡，改走安全 openUrl
      const pAux1 = vi.fn()
      const sAux1 = vi.fn()
      ;(md.props.onAuxclick as (e: object) => void)({ target: fakeAnchor, button: 1, preventDefault: pAux1, stopPropagation: sAux1 })
      expect(pAux1).toHaveBeenCalledTimes(1)
      expect(sAux1).toHaveBeenCalledTimes(1)
      expect(openUrlMock).toHaveBeenCalledWith('https://example.com/docs')

      // 右键 auxclick：拦截但不打开外链
      openUrlMock.mockClear()
      const pAux2 = vi.fn()
      ;(md.props.onAuxclick as (e: object) => void)({ target: fakeAnchor, button: 2, preventDefault: pAux2, stopPropagation: vi.fn() })
      expect(pAux2).toHaveBeenCalledTimes(1)
      expect(openUrlMock).not.toHaveBeenCalled()

      // 拖拽链接：拦截防止拖放触发主 WebView 导航
      const pDrag = vi.fn()
      const sDrag = vi.fn()
      ;(md.props.onDragstart as (e: object) => void)({ target: fakeAnchor, preventDefault: pDrag, stopPropagation: sDrag })
      expect(pDrag).toHaveBeenCalledTimes(1)
      expect(sDrag).toHaveBeenCalledTimes(1)

      // 左键点击：走 openUrl
      const pClick = vi.fn()
      ;(md.props.onClick as (e: object) => void)({ target: fakeAnchor, preventDefault: pClick })
      expect(pClick).toHaveBeenCalledTimes(1)
      expect(openUrlMock).toHaveBeenCalledWith('https://example.com/docs')
    } finally {
      app.unmount()
    }
  })
})
