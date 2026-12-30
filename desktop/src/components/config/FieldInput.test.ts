// @vitest-environment vue-client
import { describe, expect, it, vi } from 'vitest'
import { h, nextTick, ref, type SetupContext } from 'vue'
import { all, node, renderer, text } from '../db/testRenderer'
import FieldInput from './FieldInput.vue'

function mountDurField(initialValue: string, allowMs = false) {
  const val = ref<string | undefined>(initialValue)
  const commits: unknown[] = []
  const root = node('root')
  const app = renderer.createApp({
    setup() {
      return () =>
        h(FieldInput, {
          node: { kind: 'dur', label: '超时', doc: '', ms: allowMs },
          value: val.value,
          onCommit: (v: unknown) => {
            commits.push(v)
            val.value = v as string | undefined
          },
        })
    },
  })
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.component('ElInput', {
    props: ['modelValue', 'disabled'],
    emits: ['update:modelValue', 'change'],
    setup(p: Record<string, unknown>, { emit }: SetupContext) {
      return () =>
        h('input', {
          value: p.modelValue,
          disabled: p.disabled,
          onInput: (v: string) => emit('update:modelValue', v),
          onChange: () => emit('change'),
        })
    },
  })
  app.component('ElSelect', {
    props: ['modelValue', 'disabled'],
    emits: ['update:modelValue'],
    setup(p: Record<string, unknown>, { slots, emit }: SetupContext) {
      return () =>
        h(
          'select',
          {
            value: p.modelValue,
            disabled: p.disabled,
            onChange: (v: string) => emit('update:modelValue', v),
          },
          slots.default?.(),
        )
    },
  })
  app.component('ElOption', {
    props: ['label', 'value', 'disabled'],
    setup(p: Record<string, unknown>) {
      return () => h('option', { value: p.value, disabled: p.disabled }, String(p.label ?? ''))
    },
  })
  app.mount(root)
  const findInput = () => all(root).find((n) => n.tag === 'input')!
  const findSelect = () => all(root).find((n) => n.tag === 'select')!
  return { root, app, commits, findInput, findSelect }
}

describe('B230: FieldInput 非毫秒时长字段编辑亚秒值时不发生 1000 倍静默放大', () => {
  it('1.5s 显示 1500 ms，改为 1000 提交写出 1000ms 而非 1000s', async () => {
    const { app, root, commits, findInput, findSelect } = mountDurField('1.5s', false)
    try {
      await nextTick()
      expect(findInput().props.value).toBe('1500')
      expect(findSelect().props.value).toBe('ms')
      expect(text(root)).toContain('此项不支持毫秒')

      // 未改动直接 change 不触发提交
      ;(findInput().props.onChange as () => void)()
      expect(commits).toEqual([])

      // 修改数字为 1000 并提交：保留 ms 单位（1000ms），绝不放大成 1000s
      ;(findInput().props.onInput as (v: string) => void)('1000')
      await nextTick()
      ;(findInput().props.onChange as () => void)()
      await nextTick()
      expect(commits).toEqual(['1000ms'])
    } finally {
      app.unmount()
    }
  })

  it('500ms 改为 800 提交写出 800ms，显式切换单位到秒后才按秒提交', async () => {
    const { app, commits, findInput, findSelect } = mountDurField('500ms', false)
    try {
      await nextTick()
      ;(findInput().props.onInput as (v: string) => void)('800')
      await nextTick()
      ;(findInput().props.onChange as () => void)()
      await nextTick()
      expect(commits).toEqual(['800ms'])

      // 显式改数字为 2 再切单位为秒
      ;(findInput().props.onInput as (v: string) => void)('2')
      await nextTick()
      ;(findSelect().props.onChange as (v: string) => void)('s')
      await nextTick()
      expect(commits).toEqual(['800ms', '2s'])
    } finally {
      app.unmount()
    }
  })
})
