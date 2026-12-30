// @vitest-environment vue-client
import { describe, expect, it, vi } from 'vitest'
import { computed, h, markRaw, nextTick, ref, type SetupContext } from 'vue'
import { all, node, renderer, text } from '../db/testRenderer'
import { parse, serialize } from '../../editor/configDoc'
import { schema } from '../../editor/schema'
import { formCtx } from './ctx'

const fieldCommits = vi.hoisted(() => new Map<string, { disabled: boolean; commit: (v: unknown) => void }>())

vi.mock('element-plus', () => ({
  ElMessageBox: { prompt: vi.fn() },
}))
vi.mock('./FieldInput.vue', () => ({
  default: {
    props: ['node', 'value', 'disabled', 'options'],
    emits: ['commit'],
    setup(p: Record<string, unknown>, { emit }: SetupContext) {
      return () => {
        const label = String((p.node as { label?: string })?.label ?? '')
        fieldCommits.set(label, { disabled: !!p.disabled, commit: (v) => emit('commit', v) })
        return h('div', { class: 'field-stub', 'data-disabled': String(!!p.disabled) })
      }
    },
  },
}))

const { default: ConfigFields } = await import('./ConfigFields.vue')

describe('B228: ConfigFields 识别叶字段的 YAML 别名与合并键，阻止表单改写破坏 <<: *anchor', () => {
  it('禁用含 <<: *base_vars、*alias 和含别名列表元素的叶字段，同时保持同级普通字段可编辑', async () => {
    const yamlSrc = [
      'vars: &base_vars',
      '  A: "1"',
      'x_user: &default_user ferry',
      'x_app: &default_app api',
      'targets:',
      '  prod:',
      '    host: 10.0.0.1',
      '    runAs: *default_user',
      '    apps:',
      '      - *default_app',
      '    vars:',
      '      <<: *base_vars',
      '      B: "2"',
      '',
    ].join('\n')

    const textRef = ref(yamlSrc)
    const editSpy = vi.fn((fn: (d: ReturnType<typeof parse>) => void) => {
      const d = parse(textRef.value)
      fn(d)
      textRef.value = serialize(textRef.value, d)
    })

    fieldCommits.clear()
    const root = node('root')
    const app = renderer.createApp({
      setup() {
        return () =>
          h(ConfigFields, {
            path: ['targets', 'prod'],
            node: schema.fields!.targets.map!,
            keep: 2,
          })
      },
    })
    app.provide(formCtx, {
      doc: computed(() => markRaw(parse(textRef.value))),
      edit: editSpy,
      names: computed(() => ({ builds: [], targets: ['prod'], apps: ['api'], appTypes: {} })),
      onlySet: ref(false),
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElAlert', { setup: () => () => h('div', { class: 'el-alert' }) })
    app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElButton', {
      props: ['disabled'],
      emits: ['click'],
      setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
        return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
      },
    })
    app.component('ElRadioGroup', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
    app.component('ElRadioButton', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElSelect', { setup: () => () => h('select') })
    app.component('ElOption', { setup: () => () => null })
    app.mount(root)

    try {
      await nextTick()
      const row = (path: string) => all(root).find((n) => n.props['data-path'] === path)!
      const rowField = (path: string) => all(row(path)).find((n) => n.props.class === 'field-stub')!
      const rowDeleteBtn = (path: string) => all(row(path)).find((n) => n.tag === 'button' && text(n).trim() === '删除')

      // 含合并键的 vars、别名标量 runAs、含别名元素的 apps 均禁用编辑且隐藏删除按钮
      expect(rowField('targets.prod.vars').props['data-disabled']).toBe('true')
      expect(rowDeleteBtn('targets.prod.vars')).toBeUndefined()
      expect(text(row('targets.prod.vars'))).toContain('YAML 别名或合并键')

      expect(rowField('targets.prod.runAs').props['data-disabled']).toBe('true')
      expect(rowDeleteBtn('targets.prod.runAs')).toBeUndefined()

      expect(rowField('targets.prod.apps').props['data-disabled']).toBe('true')
      expect(rowDeleteBtn('targets.prod.apps')).toBeUndefined()

      // 即使强行触发 vars 的 commit，也不得写入破坏 <<: *base_vars
      const varsLabel = schema.fields!.targets.map!.fields!.vars.label ?? ''
      fieldCommits.get(varsLabel)?.commit([['<<', '*base_vars'], ['B', '3']])
      expect(editSpy).not.toHaveBeenCalled()
      expect(textRef.value).toContain('<<: *base_vars')
      expect(textRef.value).not.toContain('"*base_vars"')

      // 同级普通字段 host 仍保持可编辑
      expect(rowField('targets.prod.host').props['data-disabled']).toBe('false')
      const hostLabel = schema.fields!.targets.map!.fields!.host.label ?? ''
      fieldCommits.get(hostLabel)?.commit('10.0.0.2')
      expect(editSpy).toHaveBeenCalledTimes(1)
      expect(textRef.value).toContain('host: 10.0.0.2')
      expect(textRef.value).toContain('<<: *base_vars')
    } finally {
      app.unmount()
    }
  })

  it('R05: 容器级破坏性按钮（删除整段 / objList 项删除 / objMap 删除覆盖 / @jump 模式切换）深度检测别名，同时保留非别名同级项可操作', async () => {
    const yamlSrc = [
      'x_env: &common_env',
      '  NODE_ENV: production',
      'x_hook: &common_hook',
      '  run: ./migrate.sh',
      'apps:',
      '  - name: api',
      '    type: node',
      '    service:',
      '      start: node index.js',
      '      env:',
      '        <<: *common_env',
      '    hooks:',
      '      beforeSwitch:',
      '        - <<: *common_hook',
      '          timeout: 30s',
      '        - run: ./warmup.sh',
      '',
    ].join('\n')

    const textRef = ref(yamlSrc)
    const editSpy = vi.fn((fn: (d: ReturnType<typeof parse>) => void) => {
      const d = parse(textRef.value)
      fn(d)
      textRef.value = serialize(textRef.value, d)
    })

    const root = node('root')
    const app = renderer.createApp({
      setup() {
        return () =>
          h(ConfigFields, {
            path: ['apps', 0],
            node: schema.fields!.apps.item!,
            appType: 'node',
            keep: 2,
          })
      },
    })
    app.provide(formCtx, {
      doc: computed(() => markRaw(parse(textRef.value))),
      edit: editSpy,
      names: computed(() => ({ builds: [], targets: ['prod'], apps: ['api'], appTypes: { api: 'node' } })),
      onlySet: ref(false),
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElAlert', { setup: () => () => h('div', { class: 'el-alert' }) })
    app.component('ElTag', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElIcon', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElButton', {
      props: ['disabled'],
      emits: ['click'],
      setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
        return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
      },
    })
    app.component('ElRadioGroup', {
      props: ['disabled'],
      setup(p: { disabled?: boolean }, { slots }: SetupContext) {
        return () => h('div', { class: 'radio-group', 'data-disabled': String(!!p.disabled) }, slots.default?.())
      },
    })
    app.component('ElRadioButton', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('span', null, slots.default?.()) })
    app.component('ElSelect', { setup: () => () => h('select') })
    app.component('ElOption', { setup: () => () => null })
    app.mount(root)

    try {
      await nextTick()
      const sect = (path: string) => all(root).find((n) => n.props['data-path'] === path)!

      // 1) service 下含嵌套 env: { <<: *common_env }，其「删除整段」按钮必须隐藏
      const serviceSect = sect('apps.0.service')
      const serviceDeleteAll = all(serviceSect).find((n) => n.tag === 'button' && text(n).trim() === '删除整段')
      expect(serviceDeleteAll).toBeUndefined()

      // 2) hooks.beforeSwitch 展开后：第 1 项含 <<: *common_hook 隐藏删除按钮，第 2 项普通 hook 保留删除按钮，列表底部仍可添加新项
      const beforeSwitchSect = sect('apps.0.hooks.beforeSwitch')
      const cards = all(beforeSwitchSect).filter((n) => n.props.class === 'card')
      expect(cards).toHaveLength(2)
      const card0Delete = all(cards[0]).find((n) => n.tag === 'button' && text(n).trim() === '删除')
      const card1Delete = all(cards[1]).find((n) => n.tag === 'button' && text(n).trim() === '删除')
      expect(card0Delete).toBeUndefined()
      expect(card1Delete).toBeDefined()
      const addHookBtn = all(beforeSwitchSect).find((n) => n.tag === 'button' && text(n).includes('添加'))
      expect(addHookBtn).toBeDefined()
    } finally {
      app.unmount()
    }
  })
})
