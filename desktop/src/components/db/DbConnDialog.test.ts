// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, nextTick, shallowRef } from 'vue'
import type { DbConn } from '../../db'
import type { Inspect, SoftwareReport } from '../../ferry'
import DbConnDialog from './DbConnDialog.vue'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  call: vi.fn(),
  saveDbConn: vi.fn(),
  testDbConnRun: vi.fn(),
  projects: { value: [{ name: 'P1', path: 'D:/p1/ferry.yaml' }] },
  connections: { value: [] as unknown[] },
  connectionsPath: { value: '' },
}))

vi.mock('../../ferry', async (orig) => ({
  ...(await orig<typeof import('../../ferry')>()),
  call: mock.call,
}))
vi.mock('../../state', () => ({
  projects: mock.projects,
  connections: mock.connections,
  connectionsPath: mock.connectionsPath,
  secretRequest: { value: null },
}))
vi.mock('../../platform', () => ({ pickFile: vi.fn() }))
vi.mock('../../db', async (orig) => ({
  ...(await orig<typeof import('../../db')>()),
  saveDbConn: mock.saveDbConn,
  testDbConnRun: mock.testDbConnRun,
}))
vi.mock('../glass/GlassToggle.vue', () => ({
  default: defineComponent({
    props: ['modelValue', 'disabled'],
    emits: ['update:modelValue'],
    setup(props, { slots }) {
      return () => h('glass-toggle', { modelValue: props.modelValue, disabled: props.disabled }, slots.default?.())
    },
  }),
}))
vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), warning: vi.fn() },
}))

function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

const flush = async () => {
  await Promise.resolve()
  await nextTick()
  await new Promise((r) => setTimeout(r, 0))
  await nextTick()
}

let unmount: (() => void) | undefined
beforeEach(() => {
  mock.saveDbConn.mockImplementation(async (c: Partial<DbConn>) => ({ saved: { id: c.id || 'new-1', ...c }, warning: '' }))
  mock.testDbConnRun.mockReturnValue({ done: Promise.resolve({ version: '8.0', databases: [], encrypted: false, viaSSH: false }), cancel: vi.fn() })
})
afterEach(() => {
  unmount?.()
  unmount = undefined
  vi.clearAllMocks()
})

function mountDialog(initial: Partial<DbConn> | null) {
  const root = node('root')
  const conn = shallowRef<Partial<DbConn> | null>(initial)
  const app = renderer.createApp({
    render: () => h(DbConnDialog, { conn: conn.value }),
  })
  app.component('ElDialog', defineComponent({
    props: ['modelValue', 'title'],
    emits: ['update:modelValue', 'closed'],
    setup(props, { slots }) {
      return () => (props.modelValue ? h('dialog', [slots.default?.(), slots.footer?.()]) : null)
    },
  }))
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve component')) throw Error(msg)
  }
  app.mount(root)
  unmount = () => app.unmount()
  const btn = (label: string) => all(root).find((n) => n.tag === 'el-button' && text(n).includes(label))!
  const radioGroup = () => all(root).find((n) => n.tag === 'el-radio-group')!
  return { root, conn, btn, radioGroup }
}

describe('B217 / B218 / B219: DbConnDialog 引擎锁定、loadSoftware 防竞态与容器切直连/via.title 保留', () => {
  it('B217: 编辑已有连接时禁用数据库引擎选择，新建/复制时保持可选', async () => {
    mock.call.mockResolvedValue({ project: 'P1', targets: [] } as unknown as Inspect)
    const dlg = mountDialog({ id: 'c1', name: 'MySQL', kind: 'mysql', host: '127.0.0.1', port: 3306, user: 'root' })
    await flush()
    const kindSelect = all(dlg.root).filter((n) => n.tag === 'el-select')[0]
    expect(kindSelect.props.disabled).toBe(true)

    dlg.conn.value = { id: '', name: '副本', kind: 'mysql', host: '127.0.0.1', port: 3306, user: 'root' }
    await flush()
    const copyKindSelect = all(dlg.root).filter((n) => n.tag === 'el-select')[0]
    expect(copyKindSelect.props.disabled).toBe(false)
  })

  it('B218: 切换服务器后旧服务器慢返回的软件列表被丢弃，绝不覆盖新服务器界面或错配隧道', async () => {
    const swA = deferred<SoftwareReport>()
    const swB = deferred<SoftwareReport>()
    mock.call.mockImplementation((args: string[]) => {
      if (args[0] === 'inspect') {
        return Promise.resolve({
          project: 'P1',
          targets: [
            { name: 'srv-a', user: 'root', host: '10.0.0.1' },
            { name: 'srv-b', user: 'root', host: '10.0.0.2' },
          ],
        })
      }
      if (args[0] === 'software' && args[1] === 'srv-a') return swA.promise
      if (args[0] === 'software' && args[1] === 'srv-b') return swB.promise
      return Promise.resolve({})
    })

    const dlg = mountDialog({ kind: 'mysql', via: { config: 'D:/p1/ferry.yaml', target: 'srv-a', title: 'srv-a' }, host: '127.0.0.1', port: 3306, user: 'root' })
    await flush()

    // 在 srv-a 发起软件扫描（不 await，保留在途状态以模拟慢返回）
    const scanA = (dlg.btn('从服务器的软件里选').props.onClick as () => Promise<void>)()
    await nextTick()
    expect(mock.call).toHaveBeenCalledWith(['software', 'srv-a', '-c', 'D:/p1/ferry.yaml'])

    // 回包前切到 srv-b
    const serverSelect = all(dlg.root).find((n) => n.tag === 'el-select' && n.props.placeholder === '选项目里的服务器或「新建连接」')!
    ;(serverSelect.props['onUpdate:modelValue'] as (v: string) => void)('D:/p1/ferry.yaml\nsrv-b')
    await nextTick()

    // srv-a 的慢回包到达 -> 必须被丢弃，不能渲染出来
    swA.resolve({
      items: [{ kind: 'mysql', name: 'MySQL-A', state: 'running', via: 'docker', container: 'mysql-on-a', inner: ['*:3306'] }],
    } as SoftwareReport)
    await scanA
    await flush()
    expect(text(dlg.root)).not.toContain('mysql-on-a')

    // srv-b 发起扫描并返回 -> 正确渲染 srv-b 的数据库
    const scanB = (dlg.btn('从服务器的软件里选').props.onClick as () => Promise<void>)()
    swB.resolve({
      items: [{ kind: 'mysql', name: 'MySQL-B', state: 'running', via: 'docker', container: 'mysql-on-b', inner: ['*:3307'] }],
    } as SoftwareReport)
    await scanB
    await flush()
    expect(text(dlg.root)).toContain('mysql-on-b')
  })

  it('B219: SSH 容器连接切为直连时正常显示地址框、校验非空并提交 host（清空 container），且快速保存不丢失 via.title', async () => {
    const inspectDeferred = deferred<Inspect>()
    mock.call.mockReturnValueOnce(inspectDeferred.promise)

    const dlg = mountDialog({
      id: 'c-mongo',
      name: '线上 Mongo',
      kind: 'mongodb',
      host: '',
      port: 27017,
      user: '',
      container: 'mongo-prod',
      via: { config: 'D:/p1/ferry.yaml', target: 'prod', title: '生产主节点' },
    })
    await nextTick()

    // 1) 在 loadServers() 完成前直接点「保存」：必须保留原有 via.title
    await (dlg.btn('保存').props.onClick as () => Promise<void>)()
    await flush()
    expect(mock.saveDbConn).toHaveBeenCalledTimes(1)
    expect(mock.saveDbConn.mock.calls[0][0].via).toEqual({
      config: 'D:/p1/ferry.yaml',
      target: 'prod',
      title: '生产主节点',
    })

    // 2) 重新打开，把「怎么连」从经服务器切为直连
    mock.saveDbConn.mockClear()
    dlg.conn.value = null
    await nextTick()
    dlg.conn.value = {
      id: 'c-mongo',
      name: '线上 Mongo',
      kind: 'mongodb',
      host: '',
      port: 27017,
      user: '',
      container: 'mongo-prod',
      via: { config: 'D:/p1/ferry.yaml', target: 'prod', title: '生产主节点' },
    }
    await nextTick()

    // 容器模式下显示容器提示且副本集开关锁定
    expect(text(dlg.root)).toContain('mongo-prod')
    const mongoToggleBefore = all(dlg.root).find((n) => n.tag === 'glass-toggle' && text(n).includes('只连填写的节点'))!
    expect(mongoToggleBefore.props.disabled).toBe(true)

    // 切换为「这台电脑直接连」
    ;(dlg.radioGroup().props['onUpdate:modelValue'] as (v: boolean) => void)(false)
    await nextTick()

    // 隐藏容器提示，展示 IP/域名地址输入框，解锁副本集开关
    expect(text(dlg.root)).not.toContain('端口没映射到服务器上')
    const hostInput = all(dlg.root).find((n) => n.tag === 'el-input' && n.props.placeholder === 'IP 或域名')!
    expect(hostInput).toBeTruthy()
    const mongoToggleAfter = all(dlg.root).find((n) => n.tag === 'glass-toggle' && text(n).includes('只连填写的节点'))!
    expect(mongoToggleAfter.props.disabled).toBe(false)

    // 未填地址点保存应被前端拦下并提示「请填地址」
    await (dlg.btn('保存').props.onClick as () => Promise<void>)()
    await nextTick()
    expect(mock.saveDbConn).not.toHaveBeenCalled()
    expect(all(dlg.root).some((n) => n.tag === 'el-alert' && String(n.props.title).includes('请填地址'))).toBe(true)

    // 填入直连地址后保存 -> 提交 host 且 container 为 undefined、via 为 null
    ;(hostInput.props['onUpdate:modelValue'] as (v: string) => void)('10.20.30.40')
    await nextTick()
    await (dlg.btn('保存').props.onClick as () => Promise<void>)()
    await flush()
    expect(mock.saveDbConn).toHaveBeenCalledTimes(1)
    expect(mock.saveDbConn.mock.calls[0][0]).toMatchObject({
      host: '10.20.30.40',
      container: undefined,
      via: null,
    })
  })

  it('编辑已有连接时「从服务器的软件里选」仅展示同引擎实例、无匹配时提示，且 pickSoftware 绝不跨引擎覆盖 f.kind', async () => {
    const swList = [
      { kind: 'mysql', name: 'MySQL', version: '8.0', state: 'running', via: 'docker', container: 'mysql-main', inner: ['*:3306'] },
      { kind: 'mariadb', name: 'MariaDB', version: '11.4', state: 'running', via: 'systemd', unit: 'mariadb', listen: ['127.0.0.1:3307'] },
      { kind: 'postgresql', name: 'PostgreSQL', version: '16', state: 'running', via: 'systemd', unit: 'postgresql', listen: ['127.0.0.1:5432'] },
      { kind: 'redis', name: 'Redis', version: '7.2', state: 'running', via: 'systemd', unit: 'redis', listen: ['127.0.0.1:6379'] },
    ]
    let serverSoftware = swList
    mock.call.mockImplementation((args: string[]) => {
      if (args[0] === 'inspect') {
        return Promise.resolve({
          project: 'P1',
          targets: [{ name: 'srv-a', user: 'root', host: '10.0.0.1' }],
        })
      }
      if (args[0] === 'software' && args[1] === 'srv-a') {
        return Promise.resolve({ items: serverSoftware } as SoftwareReport)
      }
      return Promise.resolve({})
    })

    const dlg = mountDialog({
      id: 'c-edit-mysql',
      name: '线上订单库',
      kind: 'mysql',
      host: '127.0.0.1',
      port: 3306,
      user: 'root',
      database: 'orders',
      ai: true,
      via: { config: 'D:/p1/ferry.yaml', target: 'srv-a', title: 'srv-a' },
    })
    await flush()

    // 1) 混合软件列表：编辑 mysql 连接时只列出 mysql / mariadb，过滤掉 postgresql / redis
    await (dlg.btn('从服务器的软件里选').props.onClick as () => Promise<void>)()
    await flush()
    const renderedSw = all(dlg.root).filter((n) => n.props.class === 'sw-item')
    expect(renderedSw).toHaveLength(2)
    expect(text(dlg.root)).toContain('mysql-main')
    expect(text(dlg.root)).toContain('MariaDB')
    expect(text(dlg.root)).not.toContain('PostgreSQL')
    expect(text(dlg.root)).not.toContain('Redis')

    // 2) 防御性检验：即使某软件项在点击时解析出非当前引擎（postgresql），pickSoftware 也必须拒绝覆盖 f.kind 且不触发 f.kind watcher 清空 database/ai
    swList[0].kind = 'postgresql'
    ;(renderedSw[0].props.onClick as () => void)()
    await nextTick()
    expect(text(dlg.root)).toContain('编辑已有连接时不能切换数据库类型')

    await (dlg.btn('保存').props.onClick as () => Promise<void>)()
    await flush()
    expect(mock.saveDbConn).toHaveBeenCalledTimes(1)
    expect(mock.saveDbConn.mock.calls[0][0]).toMatchObject({
      id: 'c-edit-mysql',
      kind: 'mysql',
      database: 'orders',
      ai: true,
    })

    // 3) 服务器上只有其他引擎（无 mysql/mariadb）时：给出清晰提示，不展示可选项
    mock.saveDbConn.mockClear()
    dlg.conn.value = null
    await nextTick()
    serverSoftware = [
      { kind: 'postgresql', name: 'PostgreSQL', version: '16', state: 'running', via: 'systemd', unit: 'postgresql', listen: ['127.0.0.1:5432'] },
      { kind: 'redis', name: 'Redis', version: '7.2', state: 'running', via: 'systemd', unit: 'redis', listen: ['127.0.0.1:6379'] },
    ]
    dlg.conn.value = {
      id: 'c-edit-mysql',
      name: '线上订单库',
      kind: 'mysql',
      host: '127.0.0.1',
      port: 3306,
      user: 'root',
      via: { config: 'D:/p1/ferry.yaml', target: 'srv-a', title: 'srv-a' },
    }
    await flush()
    await (dlg.btn('从服务器的软件里选').props.onClick as () => Promise<void>)()
    await flush()
    expect(all(dlg.root).filter((n) => n.props.class === 'sw-item')).toHaveLength(0)
    expect(text(dlg.root)).toContain('没找到可用的 MySQL / MariaDB 数据库')

    // 4) 新建连接（非编辑模式）照常展示全部数据库引擎，选中 PostgreSQL 可切换 f.kind
    dlg.conn.value = {
      kind: 'mysql',
      host: '127.0.0.1',
      port: 3306,
      user: 'root',
      via: { config: 'D:/p1/ferry.yaml', target: 'srv-a', title: 'srv-a' },
    }
    await flush()
    await (dlg.btn('从服务器的软件里选').props.onClick as () => Promise<void>)()
    await flush()
    const createSw = all(dlg.root).filter((n) => n.props.class === 'sw-item')
    expect(createSw).toHaveLength(2)
    ;(createSw[0].props.onClick as () => void)()
    await nextTick()
    await (dlg.btn('保存').props.onClick as () => Promise<void>)()
    await flush()
    expect(mock.saveDbConn).toHaveBeenCalledTimes(1)
    expect(mock.saveDbConn.mock.calls[0][0]).toMatchObject({
      kind: 'postgres',
      port: 5432,
    })
  })
})
