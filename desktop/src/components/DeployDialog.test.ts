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
