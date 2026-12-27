import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { ForwardInfo, SavedTunnel } from './ferry'

const mocks = vi.hoisted(() => ({
  call: vi.fn(),
  success: vi.fn(),
  warning: vi.fn(),
  error: vi.fn(),
}))

vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  call: mocks.call,
}))

vi.mock('element-plus', () => ({
  ElMessage: {
    success: mocks.success,
    warning: mocks.warning,
    error: mocks.error,
  },
}))

const { FerryError } = await import('./ferry')
const { secretRequest, trustRequest } = await import('./state')
const {
  __resetTunnelStateForTest,
  activeTunnels,
  buildForwardArgs,
  canSaveActiveAsPreset,
  closeAllTunnels,
  openAdhocTunnel,
  isAdhocTunnel,
  initTunnels,
  startGroupedTunnels,
  refreshTunnelState,
  refreshActiveTunnels,
  saveTunnelPreset,
  deleteTunnelPreset,
  matchActiveTunnel,
  resetAutoStartForServer,
  sameConfigPath,
  saveActiveAsPreset,
  savedTunnels,
  savedTunnelsLoaded,
  startServerTunnels,
  startSavedTunnel,
  stopTunnel,
  drainTunnel,
  triggerAutoStartTunnels,
  tunnelRuleErrors,
} = await import('./tunnels')

beforeEach(() => {
  __resetTunnelStateForTest()
  mocks.call.mockReset()
  mocks.success.mockReset()
  mocks.warning.mockReset()
  mocks.error.mockReset()
  secretRequest.value = null
  trustRequest.value = null
})

afterEach(() => {
  __resetTunnelStateForTest()
})

const mkRule = (over: Partial<SavedTunnel> = {}): SavedTunnel => ({
  id: 'st-1',
  name: '测试库 MySQL',
  config: 'D:\\work\\demo\\ferry.yaml',
  target: 'staging',
  kind: 'local',
  host: '127.0.0.1',
  port: 3306,
  localPort: 13306,
  autoStart: false,
  ...over,
})

const mkInfo = (over: Partial<ForwardInfo> = {}): ForwardInfo => ({
  id: 'tun-1',
  kind: 'local',
  local: 13306,
  host: '127.0.0.1',
  port: 3306,
  target: 'staging',
  to: '127.0.0.1:3306',
  server: 'staging',
  config: 'd:/work/demo/ferry.yaml',
  since: '2026-12-25T00:00:00Z',
  active: 0,
  persistent: true,
  ...over,
})

describe('隧道命令与异步刷新', () => {
  it('临时监听的原始端口模式也必须匹配，不能同时归到自动和固定规则', () => {
    for (const kind of ['local', 'socks'] as const) {
      const auto = mkRule({ kind, localPort: 0 })
      const fixed = mkRule({ kind })
      const assigned = mkInfo({ kind, requestedLocalPort: 0 })
      const bound = mkInfo({ kind, requestedLocalPort: fixed.localPort })
      expect(matchActiveTunnel(auto, [bound, assigned])).toBe(assigned)
      expect(matchActiveTunnel(fixed, [assigned, bound])).toBe(bound)
    }
  })

  it('批量开启期间旧列表迟到且最后刷新失败时，保留已经确认的结果', async () => {
    const first = mkRule()
    const second = mkRule({ id: 'st-2', localPort: 15555 })
    let release!: (value: ForwardInfo[]) => void
    let finish!: (info: ForwardInfo) => void
    mocks.call.mockReturnValueOnce(new Promise(resolve => { release = resolve }))
      .mockResolvedValueOnce(mkInfo())
      .mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
      .mockRejectedValueOnce(Error('列表不可用'))
    const stale = refreshActiveTunnels()
    const batch = startServerTunnels([first, second])
    await vi.waitFor(() => expect(mocks.call).toHaveBeenCalledTimes(3))
    release([])
    await stale
    finish(mkInfo({ id: 'second', local: second.localPort }))
    expect(await batch).toMatchObject({ started: 2 })
    expect(activeTunnels.value.map(t => t.id)).toEqual(['tun-1', 'second'])
  })

  it('自动开启命令还在执行时断开并重连，等待旧命令结束后重新核对', async () => {
    const rule = mkRule({ autoStart: true })
    savedTunnelsLoaded.value = true
    savedTunnels.value = [rule]
    let finish!: (info: ForwardInfo) => void
    let starts = 0
    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[1] === 'list') return starts === 2 ? [mkInfo({ id: 'new' })] : []
      if (++starts === 1) return new Promise(resolve => { finish = resolve })
      return mkInfo({ id: 'new' })
    })
    const first = triggerAutoStartTunnels(rule.config, rule.target)
    await vi.waitFor(() => expect(starts).toBe(1))
    resetAutoStartForServer(rule.config, rule.target)
    const second = triggerAutoStartTunnels(rule.config, rule.target)
    await Promise.resolve()
    await Promise.resolve()
    finish(mkInfo({ id: 'stale' }))
    expect(await first).toBeNull()
    expect(await second).toMatchObject({ started: 1, failed: 0 })
    expect(activeTunnels.value.map(t => t.id)).toEqual(['new'])
  })

  it('改路由后可将旧监听另存，同一条连接只匹配新规则', async () => {
    const old = mkRule({ id: 'old', localPort: 19000 })
    const rule = mkRule({ id: 'new' })
    const info = mkInfo({ presetId: old.id, requestedLocalPort: rule.localPort })
    mocks.call.mockResolvedValueOnce(rule).mockResolvedValueOnce([old, rule])
      .mockResolvedValueOnce(info).mockResolvedValueOnce([info])
    const saved = await saveActiveAsPreset(info)
    expect((await startSavedTunnel(saved)).ok).toBe(true)
    expect(matchActiveTunnel(saved)?.id).toBe(info.id)
    expect(matchActiveTunnel(old)).toBeUndefined()
    expect(isAdhocTunnel(info)).toBe(false)
  })

  it('临时开启和全部关闭成功后保留实际结果，读取失败单独警告', async () => {
    mocks.call.mockResolvedValueOnce(mkInfo()).mockRejectedValueOnce(Error('无法刷新'))
      .mockResolvedValueOnce(undefined).mockRejectedValueOnce(Error('无法刷新'))
    await openAdhocTunnel(['forward', 'staging', '3306'])
    expect(activeTunnels.value.map(t => t.id)).toEqual(['tun-1'])
    await closeAllTunnels()
    expect(activeTunnels.value).toEqual([])
    expect(mocks.warning).toHaveBeenCalledTimes(2)
    expect(mocks.error).not.toHaveBeenCalled()
  })

  it('仅刷新失败时，保存、启停、排空及批量操作仍按命令结果结算', async () => {
    const rule = mkRule()
    const info = mkInfo()
    mocks.call.mockImplementation(async (args: string[]) => {
      if (args.includes('list')) throw Error('无法刷新')
      return args.includes('save') ? rule : info
    })
    expect((await saveTunnelPreset(rule)).id).toBe(rule.id)
    expect((await startSavedTunnel(rule)).ok).toBe(true)
    expect(tunnelRuleErrors[rule.id]).toBeUndefined()
    expect(await drainTunnel(info)).toBe(true)
    expect(activeTunnels.value.some(t => !t.draining)).toBe(false)
    expect(await stopTunnel(info)).toBe(true)
    expect(await startServerTunnels([rule])).toMatchObject({ started: 1, failed: 0 })
    expect(mocks.error).not.toHaveBeenCalled()
    expect(mocks.warning).toHaveBeenCalled()
  })

  it('连接已断开时丢弃旧列表，允许下一次连接重新自动开启', async () => {
    const rule = mkRule({ autoStart: true })
    savedTunnelsLoaded.value = true
    savedTunnels.value = [rule]
    let release!: (value: ForwardInfo[]) => void
    mocks.call.mockReturnValueOnce(new Promise(resolve => { release = resolve }))
      .mockImplementation(async (args: string[]) => args[1] === 'list' ? [] : mkInfo())
    const first = triggerAutoStartTunnels(rule.config, rule.target)
    resetAutoStartForServer(rule.config, rule.target)
    const second = triggerAutoStartTunnels(rule.config, rule.target)
    release([])
    expect(await first).toBeNull()
    expect(await second).toMatchObject({ started: 1 })
    expect(mocks.call.mock.calls.filter(([args]) => args[1] !== 'list')).toHaveLength(1)
  })
})

describe('SSH 隧道规则匹配与命令构造', () => {
  it('Windows 路径大小写与斜杠差异能正确匹配同一配置文件，Unix 路径保持大小写敏感', () => {
    expect(sameConfigPath('D:\\Work\\App\\ferry.yaml', 'd:/work/app/ferry.yaml')).toBe(true)
    expect(sameConfigPath('/srv/App/ferry.yaml', '/srv/app/ferry.yaml')).toBe(false)
    expect(sameConfigPath('/srv/app/ferry.yaml/', '/srv/app/ferry.yaml')).toBe(true)
  })

  it('matchActiveTunnel 优先匹配 presetId，其次按路由匹配且正确区分临时隧道', () => {
    const rule = mkRule({ id: 'st-mysql', localPort: 0 })
    const liveByPreset = mkInfo({ id: 'tun-a', local: 25123, presetId: 'st-mysql' })
    const adhocWeb = mkInfo({ id: 'tun-web', local: 28080, port: 80, vhost: 'admin.example.com' })

    expect(matchActiveTunnel(rule, [adhocWeb, liveByPreset])?.id).toBe('tun-a')
    expect(isAdhocTunnel(liveByPreset, [rule])).toBe(false)
    expect(isAdhocTunnel(adhocWeb, [rule])).toBe(true)
    expect(canSaveActiveAsPreset(adhocWeb)).toBe(false)
    expect(canSaveActiveAsPreset(liveByPreset)).toBe(true)
  })

  it('保存新路由后旧连接可单独停止，且不妨碍开启新规则', async () => {
    const rule = mkRule({ id: 'st-1', target: 'new', localPort: 15432, port: 5432 })
    const old = mkInfo({ presetId: rule.id, target: 'old' })
    activeTunnels.value = [old]
    expect(matchActiveTunnel(rule)).toBeUndefined()
    expect(isAdhocTunnel(old, [rule])).toBe(true)
    mocks.call.mockImplementation(async (args: string[]) => args[1] === 'list' ? [] : mkInfo({ target: 'new' }))
    expect(await startServerTunnels([rule])).toMatchObject({ started: 1, skipped: 0 })
  })

  it('自动端口不能认领另一条固定端口规则的连接', () => {
    const fixed = mkInfo({ presetId: 'fixed' })
    expect(matchActiveTunnel(mkRule({ id: 'auto', localPort: 0 }), [fixed])).toBeUndefined()
    expect(matchActiveTunnel(mkRule({ id: 'fixed', port: 5432 }), [fixed])).toBeUndefined()
    for (const kind of ['socks', 'local'] as const) {
      const old = { ...fixed, kind, requestedLocalPort: fixed.local }
      expect(matchActiveTunnel(mkRule({ id: 'fixed', kind, localPort: 0 }), [old])).toBeUndefined()
      expect(matchActiveTunnel(mkRule({ id: 'fixed', kind }), [old])).toBe(old)
    }
  })

  it('buildForwardArgs 始终附加 --persistent 和 --preset-id', () => {
    expect(buildForwardArgs(mkRule({ id: 'st-1', host: '10.0.0.2', port: 3306, localPort: 13306 }))).toEqual([
      'forward', 'staging', '3306', '-c', 'D:\\work\\demo\\ferry.yaml',
      '--host', '10.0.0.2', '--local-port', '13306', '--persistent', '--preset-id', 'st-1',
    ])
    expect(buildForwardArgs(mkRule({ id: 'st-c', host: '', container: 'redis', port: 6379, localPort: 0 }))).toEqual([
      'forward', 'staging', '6379', '-c', 'D:\\work\\demo\\ferry.yaml',
      '--container', 'redis', '--persistent', '--preset-id', 'st-c',
    ])
    expect(buildForwardArgs(mkRule({ id: 'st-r', kind: 'reverse', host: '127.0.0.1', port: 9000, localAddr: '127.0.0.1:3000' }))).toEqual([
      'forward', 'reverse', 'staging', '9000', '127.0.0.1:3000', '-c', 'D:\\work\\demo\\ferry.yaml',
      '--host', '127.0.0.1', '--persistent', '--preset-id', 'st-r',
    ])
    expect(buildForwardArgs(mkRule({ id: 'st-s', kind: 'socks', localPort: 1080 }))).toEqual([
      'forward', 'socks', 'staging', '-c', 'D:\\work\\demo\\ferry.yaml',
      '--local-port', '1080', '--persistent', '--preset-id', 'st-s',
    ])
  })
})

describe('批量开启防认证风暴与失败策略', () => {
  it('同服务器多条规则先串行启动首条完成认证，再并发拉起剩余规则', async () => {
    const r1 = mkRule({ id: 'st-1', port: 3306, localPort: 13306 })
    const r2 = mkRule({ id: 'st-2', port: 6379, localPort: 16379 })
    const r3 = mkRule({ id: 'st-3', port: 9200, localPort: 19200 })

    let releaseFirst!: () => void
    const firstGate = new Promise<void>((r) => { releaseFirst = r })
    const startedPorts: string[] = []

    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[0] === 'forward' && args[1] === 'list') return []
      startedPorts.push(args[2])
      if (args[2] === '3306') await firstGate
      return mkInfo({ id: 'tun-' + args[2], port: Number(args[2]), local: Number(args[args.indexOf('--local-port') + 1]), presetId: args[args.indexOf('--preset-id') + 1] })
    })

    const run = startServerTunnels([r1, r2, r3])
    await Promise.resolve()
    // 首条未完成前绝不并发触发第 2/3 条（防止连弹多个密码/公钥核对框）
    expect(startedPorts).toEqual(['3306'])

    releaseFirst()
    const res = await run
    expect(res.started).toBe(3)
    expect(res.failed).toBe(0)
    expect(startedPorts).toEqual(['3306', '6379', '9200'])
  })

  it('首条触发密码认证弹窗时暂停本批，且在 retry 回调里自动续跑整批', async () => {
    const r1 = mkRule({ id: 'st-1', port: 3306, localPort: 13306 })
    const r2 = mkRule({ id: 'st-2', port: 6379, localPort: 16379 })

    let authed = false
    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[0] === 'forward' && args[1] === 'list') return []
      if (!authed) {
        throw new FerryError('需要 SSH 密码', { kind: 'password-required', target: 'staging', account: 'dev@10.0.0.1' } as never)
      }
      return mkInfo({ id: 'tun-' + args[2], port: Number(args[2]), presetId: args[args.indexOf('--preset-id') + 1] })
    })

    const firstAttempt = await startServerTunnels([r1, r2])
    expect(firstAttempt.authPaused).toBe(true)
    expect(secretRequest.value).not.toBeNull()
    expect(mocks.call.mock.calls.filter(([a]) => a[0] === 'forward' && a[1] !== 'list')).toHaveLength(1)

    // 用户输入密码后触发 retry，整批自动继续完成
    authed = true
    secretRequest.value!.retry()
    await vi.waitFor(() => {
      expect(mocks.call.mock.calls.filter(([a]) => a[0] === 'forward' && a[1] !== 'list')).toHaveLength(3)
    })
  })

  it('首条仅因本机端口被占用失败时，继续尝试启动同服务器其余规则', async () => {
    const r1 = mkRule({ id: 'st-1', port: 3306, localPort: 3306 })
    const r2 = mkRule({ id: 'st-2', port: 6379, localPort: 16379 })

    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[0] === 'forward' && args[1] === 'list') return []
      if (args[2] === '3306') throw new Error('本机端口 127.0.0.1:3306 监听失败：address already in use')
      return mkInfo({ id: 'tun-6379', port: 6379, local: 16379, presetId: 'st-2' })
    })

    const res = await startServerTunnels([r1, r2])
    expect(res.started).toBe(1)
    expect(res.failed).toBe(1)
    expect(tunnelRuleErrors['st-1']).toContain('监听失败')
    expect(tunnelRuleErrors['st-2']).toBeUndefined()
  })
})

describe('分组启动和异步刷新', () => {
  it('第二台服务器认证后继续到第三台，只汇总一次', async () => {
    const rules = ['A', 'B', 'C'].map(target => mkRule({ id: 'st-' + target, target }))
    const calls: string[] = []
    let ready = false
    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[1] === 'list') return []
      calls.push(args[1])
      if (args[1] === 'B' && !ready) {
        throw new FerryError('请提供密码', { kind: 'password-required', target: 'B', account: 'dev@host' } as never)
      }
      return mkInfo({ target: args[1] })
    })
    expect((await startGroupedTunnels(rules)).authPaused).toBe(true)
    expect(calls).toEqual(['A', 'B'])
    ready = true
    secretRequest.value!.retry()
    await vi.waitFor(() => expect(mocks.success).toHaveBeenCalledWith('已开启 3 条 SSH 隧道'))
    expect(mocks.success).toHaveBeenCalledOnce()
    expect(calls).toEqual(['A', 'B', 'B', 'C'])
  })

  it('关闭认证弹窗后只提示未处理数量，不再开启后续服务器', async () => {
    const rules = ['A', 'B', 'C'].map(target => mkRule({ id: 'st-' + target, target }))
    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[1] === 'list') return []
      if (args[1] === 'B') throw new FerryError('需要密码', { kind: 'password-required', target: 'B' } as never)
      return mkInfo({ target: args[1] })
    })
    expect((await startGroupedTunnels(rules)).authPaused).toBe(true)
    const pending = secretRequest.value!
    secretRequest.value = null
    expect(mocks.warning).toHaveBeenCalledWith('认证已取消，已开启 1 条隧道，2 条尚未处理')
    pending.retry()
    expect(mocks.call.mock.calls.map(([args]) => args[1])).not.toContain('C')
    expect(mocks.success).not.toHaveBeenCalled()
  })

  it.each([true, false])('过期的联合刷新不会覆盖单项写入，保存=%s', async saving => {
    const rule = mkRule()
    let finish!: (items: SavedTunnel[]) => void
    const slow = new Promise<SavedTunnel[]>(resolve => { finish = resolve })
    mocks.call.mockReturnValueOnce(slow).mockResolvedValueOnce([])
    const early = refreshTunnelState(true)
    const after = saving ? [rule] : []
    mocks.call.mockResolvedValueOnce(rule).mockResolvedValueOnce(after)
    if (saving) await saveTunnelPreset(rule)
    else await deleteTunnelPreset(rule.id)
    mocks.call.mockResolvedValueOnce([mkInfo()])
    await refreshActiveTunnels()
    finish(saving ? [] : [rule])
    await early
    expect(savedTunnels.value).toEqual(after)
    expect(activeTunnels.value).toHaveLength(1)
  })

  it('持续失败时合并重试并退避，手动刷新仍可立即恢复', async () => {
    const rule = mkRule({ autoStart: true })
    mocks.call.mockRejectedValue(new Error('读取失败'))
    expect(await initTunnels()).toBe(false)
    await Promise.all(['A', 'B'].map(target => triggerAutoStartTunnels(rule.config, target)))
    await triggerAutoStartTunnels(rule.config, 'C')
    expect(mocks.call).toHaveBeenCalledTimes(4)
    expect(mocks.warning).toHaveBeenCalledOnce()
    mocks.call.mockResolvedValueOnce([rule]).mockResolvedValueOnce([])
    expect(await refreshTunnelState()).toBe(true)
    expect(savedTunnels.value).toEqual([rule])
  })

  it('初始化瞬时失败后下次自动启动重新读取', async () => {
    const rule = mkRule({ autoStart: true })
    mocks.call.mockRejectedValueOnce(new Error('transient')).mockResolvedValueOnce([])
    expect(await initTunnels()).toBe(false)
    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[1] === 'saved') return [rule]
      if (args[1] === 'list') return []
      return mkInfo()
    })
    const r = await triggerAutoStartTunnels(rule.config, rule.target)
    expect(r?.started).toBe(1)
    expect(savedTunnelsLoaded.value).toBe(true)
  })
})

describe('连接服务器时自动开启（会话级幂等与断开后重置）', () => {
  it('仅开启勾选了 autoStart 的规则；同一会话手动关闭后不重复拉起，断开重连后可再次触发', async () => {
    const autoRule = mkRule({ id: 'st-auto', port: 3306, localPort: 13306, autoStart: true })
    const manualRule = mkRule({ id: 'st-manual', port: 6379, localPort: 16379, autoStart: false })
    savedTunnels.value = [autoRule, manualRule]
    savedTunnelsLoaded.value = true

    mocks.call.mockImplementation(async (args: string[]) => {
      if (args[0] === 'forward' && args[1] === 'list') return activeTunnels.value
      return mkInfo({ id: 'tun-auto', port: 3306, local: 13306, presetId: 'st-auto' })
    })

    const first = await triggerAutoStartTunnels('d:/work/demo/ferry.yaml', 'staging', '预发服务器')
    expect(first?.started).toBe(1)
    expect(mocks.call.mock.calls.filter(([a]) => a[0] === 'forward' && a[1] === 'staging')).toHaveLength(1)
    expect(mocks.success).toHaveBeenCalledTimes(1)

    // 模拟用户手动关闭后，再次切回页面：不得重复拉起
    activeTunnels.value = []
    const second = await triggerAutoStartTunnels('d:/work/demo/ferry.yaml', 'staging', '预发服务器')
    expect(second).toBeNull()
    expect(mocks.call.mock.calls.filter(([a]) => a[0] === 'forward' && a[1] === 'staging')).toHaveLength(1)

    // 用户显式断开服务器后重置记录，下次重连应再次自动拉起
    resetAutoStartForServer('D:\\work\\demo\\ferry.yaml', 'staging')
    const third = await triggerAutoStartTunnels('d:/work/demo/ferry.yaml', 'staging', '预发服务器')
    expect(third?.started).toBe(1)
  })

  it('saveActiveAsPreset 可将临时活跃隧道无损存为常用规则', async () => {
    const savedReply = mkRule({ id: 'st-promoted', port: 5432, localPort: 15432, host: '10.0.0.5' })
    mocks.call.mockImplementation(async (args: string[], env?: Record<string, string>) => {
      if (args[0] === 'forward' && args[1] === 'saved' && args[2] === 'save') {
        const payload = JSON.parse(env?.FERRY_TUNNEL_REQ || '{}')
        expect(payload).toMatchObject({
          config: 'd:/work/demo/ferry.yaml',
          target: 'staging',
          kind: 'local',
          host: '10.0.0.5',
          port: 5432,
          localPort: 15432,
        })
        return savedReply
      }
      if (args[0] === 'forward' && args[1] === 'saved' && args[2] === 'list') return [savedReply]
      return []
    })

    const res = await saveActiveAsPreset(mkInfo({ host: '10.0.0.5', port: 5432, local: 15432 }))
    expect(res.id).toBe('st-promoted')
    expect(savedTunnels.value).toHaveLength(1)
  })
})
