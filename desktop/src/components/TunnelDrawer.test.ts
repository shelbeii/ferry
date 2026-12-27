// @vitest-environment vue-client
import { expect, it, vi } from 'vitest'
import { node, renderer } from './db/testRenderer'
import TunnelDrawer from './TunnelDrawer.vue'
import { connections, connectionsPath } from '../state'
import { __resetTunnelStateForTest } from '../tunnels'

const call = vi.hoisted(() => vi.fn())
vi.mock('../ferry', async orig => ({ ...await orig<typeof import('../ferry')>(), call }))
vi.mock('element-plus', () => ({ ElMessage: { error: vi.fn(), warning: vi.fn(), success: vi.fn() }, ElMessageBox: {} }))

it('保存成功但开启失败后，原表单重试更新已保存的规则', async () => {
  __resetTunnelStateForTest()
  const rule = { id: 'saved-1', config: '/demo.yaml', target: 'demo', kind: 'socks', localPort: 12345 }
  connectionsPath.value = rule.config
  connections.value = [{ name: rule.target, title: 'demo', host: 'demo', user: 'user', port: 22, auth: 'key', identityFile: '', hostKey: '' }]
  const app = renderer.createApp({ ...TunnelDrawer, render: () => null }, { modelValue: false })
  const vm = app.mount(node('root'))
  try {
    const { setupState: drawer } = vm.$ as unknown as { setupState: {
      openCreateForm(): void
      form: { kind: string, localPort: string }
      submitSave(mode: 'save-and-start' | 'save-only'): Promise<void>
      showForm: boolean
      editingId: string | null
    } }
    drawer.openCreateForm()
    drawer.form.kind = 'socks'
    drawer.form.localPort = '12345'
    call.mockResolvedValueOnce(rule).mockResolvedValueOnce([rule]).mockRejectedValueOnce(new Error('address in use'))
    await drawer.submitSave('save-and-start')
    expect(drawer.showForm).toBe(true)
    expect(drawer.editingId).toBe(rule.id)
    drawer.form.localPort = '12346'
    const edited = { ...rule, localPort: 12346 }
    call.mockResolvedValueOnce(edited).mockResolvedValueOnce([edited])
    await drawer.submitSave('save-only')
    const saves = call.mock.calls.filter(([args]) => args[2] === 'save').map(([, env]) => JSON.parse(env.FERRY_TUNNEL_REQ))
    expect(saves).toHaveLength(2)
    expect(saves[0].id).toBeUndefined()
    expect(saves[1].id).toBe(rule.id)
    expect(drawer.showForm).toBe(false)

    // 保存返回之前用户已经打开另一个新建表单，旧请求不能覆盖它的 ID。
    drawer.openCreateForm()
    call.mockResolvedValueOnce(rule).mockResolvedValueOnce([rule]).mockRejectedValueOnce(new Error('occupied'))
    const pending = drawer.submitSave('save-and-start')
    drawer.openCreateForm()
    await pending
    expect(drawer.showForm).toBe(true)
    expect(drawer.editingId).toBeNull()
  } finally {
    app.unmount()
    connectionsPath.value = ''
    connections.value = []
    __resetTunnelStateForTest()
  }
})
