// @vitest-environment vue-client
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { h, nextTick, ref, type Slots } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import type { Inspect } from '../ferry'

const mocks = vi.hoisted(() => ({
  call: vi.fn(), read: vi.fn(), startTask: vi.fn(() => ({ id: 1 })), warning: vi.fn(),
  trustRequest: { value: null as { retry: () => void } | null },
  secretRequest: { value: null as { retry: () => void } | null },
}))
vi.mock('../state', () => ({ ...mocks, appSettings: { value: null } }))
vi.mock('../ferry', async orig => ({ ...(await orig<typeof import('../ferry')>()), call: mocks.call,
  ferry: (args: string[]) => ({ done: mocks.read(args), kill: async () => {} }) }))
vi.mock('element-plus', () => ({ ElMessage: { warning: mocks.warning, error: mocks.warning } }))
vi.mock('./KeepPicker.vue', () => ({ default: {} }))
const { default: DeployDialog } = await import('./DeployDialog.vue')
const settle = async () => { await new Promise(resolve => setTimeout(resolve, 0)); await nextTick() }
const config = (runtime: string) => ({ project: 'test', targets: [{ name: 'dev', apps: ['api'] }], apps: [{ name: 'api', runtime }] }) as unknown as Inspect
let unmount: (() => void) | undefined
beforeEach(() => {
  mocks.call.mockReset()
  mocks.read.mockReset().mockResolvedValue({ ok: true, data: [] })
  mocks.startTask.mockClear()
  mocks.warning.mockClear()
  mocks.trustRequest.value = mocks.secretRequest.value = null
})
afterEach(() => { unmount?.(); unmount = undefined })

async function mountReview() {
  const info = ref(config('a'))
  const runtimeReview = ref<Inspect>()
  const root = node('root')
  const app = renderer.createApp({ render: () => h(DeployDialog, {
    config: '/test.yaml', apps: ['api'], target: 'dev', info: info.value, runtimeReview: runtimeReview.value,
  }) })
  app.component('el-dialog', { setup: (_: unknown, { slots }: { slots: Slots }) => () => h('section', slots.footer?.()) })
  app.config.warnHandler = () => {}
  app.mount(root)
  unmount = () => app.unmount()
  await settle()
  const submit = () => all(root).find(n => n.tag === 'el-button' && text(n).includes('部署到'))!.props
  return { info, runtimeReview, submit, start: () => (submit().onClick as () => Promise<void>)() }
}

it('首次连接先信任再认证，空比较允许部署，仍须提交时重读', async () => {
  mocks.read.mockResolvedValueOnce({ ok: false, error: '未知主机', detail: { kind: 'unknown-host' } })
    .mockResolvedValueOnce({ ok: false, error: '密码', detail: { kind: 'password-required' } })
  const r = await mountReview()
  expect(r.submit().disabled).toBe(true)
  mocks.trustRequest.value!.retry()
  await settle()
  expect(r.submit().disabled).toBe(true)
  mocks.secretRequest.value!.retry()
  await settle()
  expect(r.submit().disabled).toBe(false)
  mocks.call.mockResolvedValue(r.info.value)
  await r.start()
  expect(mocks.read).toHaveBeenCalledTimes(4)
  expect(mocks.startTask).toHaveBeenCalledTimes(1)
})
it.each(['runtime', 'external', 'after-save', 'offline'])('运行环境切换和提交复核 %s', async mode => {
  const r = await mountReview()
  r.info.value = config('b')
  await settle()
  if (mode !== 'external') r.runtimeReview.value = r.info.value
  await nextTick()
  mocks.call.mockResolvedValue(mode === 'after-save' ? config('c') : r.info.value)
  if (mode === 'offline') mocks.read.mockResolvedValue({ ok: false, error: 'offline' })
  await r.start()
  expect(mocks.startTask).toHaveBeenCalledTimes(mode === 'runtime' ? 1 : 0)
  if (mode !== 'runtime') expect(mocks.warning).toHaveBeenCalled()
})
it('关闭审阅后旧的认证回调失效', async () => {
  mocks.read.mockResolvedValueOnce({ ok: false, error: '未知主机' })
  await mountReview()
  unmount?.()
  unmount = undefined
  mocks.trustRequest.value!.retry()
  await settle()
  expect(mocks.read).toHaveBeenCalledTimes(1)
})
it('提交审阅部署时附带 reviewDigest，后端配置变化后拒绝继续', async () => {
  const r = await mountReview()
  r.info.value = { ...config('a'), reviewDigest: 'digest-v1' } as unknown as Inspect
  r.runtimeReview.value = r.info.value
  await settle()
  mocks.call.mockResolvedValueOnce({ ...config('a'), reviewDigest: 'digest-v1' })
  await r.start()
  expect(mocks.startTask).toHaveBeenCalledTimes(1)
  const sentArgs = (mocks.startTask.mock.calls[0] as unknown as [string, string[]])[1]
  expect(sentArgs).toContain('--review-digest')
  expect(sentArgs).toContain('digest-v1')

  // 若 inspect 返回的 reviewDigest 发生变化（例如修改了 build.command / hooks / drain），拒绝启动
  mocks.startTask.mockClear()
  mocks.warning.mockClear()
  const r2 = await mountReview()
  r2.info.value = { ...config('a'), reviewDigest: 'digest-v1' } as unknown as Inspect
  r2.runtimeReview.value = r2.info.value
  await settle()
  mocks.call.mockResolvedValueOnce({ ...config('a'), reviewDigest: 'digest-v2' })
  await r2.start()
  expect(mocks.startTask).toHaveBeenCalledTimes(0)
  expect(mocks.warning).toHaveBeenCalled()
})
it('勾选记到 ferry.yaml 时，keep set-many 必须携带原 reviewDigest 并使用其返回的新摘要', async () => {
  const info = ref({
    project: 'test',
    reviewDigest: 'digest-v1',
    targets: [{ name: 'dev', apps: ['api'] }],
    apps: [{ name: 'api', runtime: 'a', keep: [{ path: 'uploads' }] }],
  } as unknown as Inspect)
  const root = node('root')
  const app = renderer.createApp({
    render: () => h(DeployDialog, {
      config: '/test.yaml', apps: ['api'], target: 'dev', info: info.value,
    }),
  })
  app.component('el-dialog', {
    setup: (_: unknown, { slots }: { slots: Slots }) => () => h('section', [slots.default?.(), slots.footer?.()]),
  })
  app.config.warnHandler = () => {}
  app.mount(root)
  unmount = () => app.unmount()
  await settle()

  // 取消勾选 uploads（产生 editedApps），然后勾选“记到 ferry.yaml”
  const checkboxes = all(root).filter(n => n.tag === 'el-checkbox')
  const keepBox = checkboxes.find(n => text(n).includes('uploads'))
  expect(keepBox).toBeTruthy()
  ;(keepBox!.props['onUpdate:modelValue'] as (v: boolean) => void)(false)
  await settle()

  const saveBox = all(root).filter(n => n.tag === 'el-checkbox').find(n => text(n).includes('记到 ferry.yaml'))
  expect(saveBox).toBeTruthy()
  ;(saveBox!.props['onUpdate:modelValue'] as (v: boolean) => void)(true)
  await settle()

  mocks.call
    .mockResolvedValueOnce(info.value) // inspect 复核
    .mockResolvedValueOnce({ updated: 1, reviewDigest: 'digest-after-keep' }) // keep set-many 返回新摘要

  const submit = all(root).find(n => n.tag === 'el-button' && text(n).includes('部署到'))!
  await (submit.props.onClick as () => Promise<void>)()

  expect(mocks.call).toHaveBeenCalledTimes(2)
  const keepCallArgs = (mocks.call.mock.calls[1] as unknown as [string[]])[0]
  expect(keepCallArgs[0]).toBe('keep')
  expect(keepCallArgs[1]).toBe('set-many')
  expect(keepCallArgs).toContain('--review-digest')
  expect(keepCallArgs).toContain('digest-v1')

  expect(mocks.startTask).toHaveBeenCalledTimes(1)
  const deployArgs = (mocks.startTask.mock.calls[0] as unknown as [string, string[]])[1]
  expect(deployArgs).toContain('--review-digest')
  expect(deployArgs).toContain('digest-after-keep')
})
