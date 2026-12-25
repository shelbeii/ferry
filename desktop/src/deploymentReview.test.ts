import { describe, expect, it } from 'vitest'
import type { Inspect, ReleaseInfo } from './ferry'
import { chosenKeepItems, configuredKeepRows, deploymentTargets, previousRelease, updateKeepRows } from './deploymentReview'
import { createDeploymentSubmission, rolloutArgs, rolloutDefaults, rolloutPreview } from './deploymentReview'

describe('继承发布策略', () => {
  it.each([[2, 20], [3, 90], [2, 0.5]])('改变目标数量不改写灰度 %i 台和观察 %s 秒', (canary, observeSec) => {
    const base = rolloutDefaults({ batch: 2, canary, observeSec }, { parallel: true })
    const current = { ...base }
    const targets = ['b', 'a', 'c', 'd', 'e']
    expect(rolloutPreview(current, targets.slice(0, 2))).toContain('无灰度暂停')
    expect(rolloutPreview(current, targets)).toBe(`首批 ${targets.slice(0, canary).join('、')}，观察 ${observeSec} 秒，确认后其余节点每批最多 2 台`)
    expect(rolloutArgs(base, current)).toEqual([])
    expect(rolloutArgs(base, { ...current, observeSec: 12 })).toEqual(['--observe', '12s'])
    expect(rolloutArgs(base, { ...current, canary: 0, observeSec: 12 })).toEqual(['--canary', '0'])
  })
  it('只覆盖改动的字段', () => {
    const base = rolloutDefaults(undefined, { parallel: true, onFailure: 'rollback' })
    expect(base.mode).toBe('parallel')
    expect(rolloutArgs(base, { ...base, mode: 'serial' })).toEqual(['--batch', '1'])
    expect(rolloutArgs(base, { ...base, onFailure: 'continue' })).toEqual(['--on-failure', 'continue'])
  })
})

describe('部署提交', () => {
  it.each(['check', 'save'])('在 %s 等待期间取消，后续步骤不再执行', async (stage) => {
    const submission = createDeploymentSubmission()
    let resolve!: () => void
    const pending = new Promise<void>((done) => { resolve = done })
    const calls: string[] = []
    const run = submission.run(async () => {
      if (stage === 'check') await pending
      return true
    }, async () => { calls.push('save'); await pending }, () => calls.push('launch'))
    await Promise.resolve()
    submission.cancel()
    resolve()
    await run
    expect(calls).toEqual(stage === 'check' ? [] : ['save'])
  })
  it('检查或保存失败不启动，重试时连续点击只启动一次', async () => {
    const submission = createDeploymentSubmission()
    let launched = 0
    const launch = () => { launched++ }
    await submission.run(async () => false, undefined, launch)
    await expect(submission.run(async () => true, async () => { throw Error('失败') }, launch)).rejects.toThrow('失败')
    expect(launched).toBe(0)
    const submit = () => submission.run(async () => true, undefined, launch)
    await Promise.all([submit(), submit()])
    expect(launched).toBe(1)
  })
})

const info = { apps: [{ name: 'api' }, { name: 'web' }], targets: [{ name: 'prod', apps: ['api'] }, { name: 'stage', apps: ['api', 'web'] }] } as Inspect

describe('部署目标审阅', () => {
  it('未指定应用时按各目标实际允许的应用展示，保留目标执行顺序', () => {
    expect(deploymentTargets(info, ['stage', 'prod'], []).map((p) => [p.target.name, p.apps])).toEqual([['stage', ['api', 'web']], ['prod', ['api']]])
  })
  it('显式选择不允许的应用时列出冲突，不能把它静默排除后上线', () => {
    expect(deploymentTargets(info, ['prod'], ['api', 'web'])[0]).toMatchObject({ apps: ['api'], unavailable: ['web'] })
  })
  it('空选择不回退到最初目标', () => {
    expect(deploymentTargets(info, [], ['api'])).toEqual([])
  })
})

describe('上一个可用版本', () => {
  const release = (id: string, current = false, failed = false, deployedAt?: string) => ({ id, current, failed, deployedAt }) as ReleaseInfo
  it('跨时区时用服务端部署时间，收到真实切换前驱时以其为准', () => {
    const first = release('20261224-090000-000aaaa', false, false, '2026-12-24T01:00:00Z')
    const current = release('20261224-010100-000bbbb', true, false, '2026-12-24T01:01:00Z')
    const older = release('20261224-005900-000cccc', false, false, '2026-12-24T00:59:00Z')
    expect(previousRelease([current, first])).toBe(first)
    const all = [current, first, older]
    expect(previousRelease(all)).toBe(first)
    expect(previousRelease(all, older.id)).toBe(older)
    expect(previousRelease(all, '')).toBeUndefined()
    expect(previousRelease(all, current.id)).toBeUndefined()
    expect(previousRelease(all, 'missing')).toBeUndefined()
    expect(previousRelease([current, { ...older, failed: true }], older.id)).toBeUndefined()
  })
  it('跳过失败版本和当前版本之后的记录', () => {
    expect(previousRelease([release('004'), release('003', true), release('002', false, true), release('001')])?.id).toBe('001')
  })
  it('没有当前版本时选最新的可用版本', () => {
    expect(previousRelease([release('001'), release('003', false, true), release('002')])?.id).toBe('002')
  })
  it('没有可用版本时不提供错误的回滚目标', () => {
    expect(previousRelease([release('002', true), release('001', false, true)])).toBeUndefined()
  })
  it('同一秒内部署且随机后缀倒挂时按 deployedAt 选出正确的上一版本', () => {
    const r1 = release('20261223-054153-bxgj', false, false, '2026-12-23T05:41:53.100Z')
    const r2 = release('20261223-054153-29ps', true, false, '2026-12-23T05:41:53.800Z')
    expect(previousRelease([r1, r2])?.id).toBe('20261223-054153-bxgj')
  })
})

describe('部署保留项', () => {
  it('用重新读取的配置回显勾选项和共用状态', () => {
    const rows = configuredKeepRows([{ path: 'config.js' }, { path: 'assets/uploads', shared: true }])
    expect(rows.every((row) => row.on)).toBe(true)
    expect(chosenKeepItems(rows)).toEqual([{ path: 'config.js' }, { path: 'assets/uploads', shared: true }])
  })

  it('从文件树取消或添加时，保留未展开的路径和通配符', () => {
    const rows = configuredKeepRows([{ path: 'config.js' }, { path: 'assets/uploads', shared: true }, { path: 'conf/*.json' }])
    const updated = updateKeepRows(rows, [{ path: 'logo.png' }], ['config.js'])
    expect(chosenKeepItems(updated)).toEqual([{ path: 'assets/uploads', shared: true }, { path: 'conf/*.json' }, { path: 'logo.png' }])
    expect(chosenKeepItems(rows)).toHaveLength(3)
  })

  it('重新选择已有路径时沿用原来的共用方式', () => {
    const rows = [{ path: 'config', on: false }]
    expect(chosenKeepItems(updateKeepRows(rows, [{ path: 'config', shared: true }], []))).toEqual([{ path: 'config' }])
  })
})
