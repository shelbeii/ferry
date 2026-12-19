import { describe, expect, it, vi } from 'vitest'
import type { FerryLine, FerryResult, SELinuxBlock } from './ferry'

// 任务执行因 SELinux 拦截失败（errorDetail.kind === 'selinux-blocked'）时：
// 自动入队 selinuxRequest，完整保留 block/status/retry/editRetry，且同目标并发合并回调不丢失。
const launched: { args: string[]; env?: Record<string, string>; resolve: (r: FerryResult<unknown>) => void }[] = []

vi.mock('./ferry', async (orig) => ({
  ...(await orig<typeof import('./ferry')>()),
  ferry: (args: string[], _cb: (l: FerryLine) => void, env?: Record<string, string>) => {
    let resolve!: (r: FerryResult<unknown>) => void
    const done = new Promise<FerryResult<unknown>>((r) => {
      resolve = r
    })
    launched.push({ args, env, resolve })
    return {
      done,
      kill: async () => {},
      answer: () => {},
    }
  },
  call: async () => ({ removed: [] }),
}))

vi.stubGlobal('window', { setInterval: () => 0, clearInterval: () => {} })

const { selinuxRequest, startTask } = await import('./state')
const settle = () => new Promise((r) => setTimeout(r, 0))

describe('startTask 遇到 selinux-blocked 自动弹出快捷修复请求', () => {
  it('收到 errorDetail.kind === selinux-blocked 时自动入队并保留 retry / editRetry', async () => {
    launched.length = 0
    while (selinuxRequest.value) selinuxRequest.value = null

    const block: SELinuxBlock = {
      operation: 'swinstall',
      subject: 'sentinel',
      unit: 'ferry-sentinel.service',
      dir: '/home/ferry-software/sentinel',
      cause: 'env-file-denied',
      summary: 'systemd 读取环境变量文件被 SELinux 拦截',
      status: {
        runtime: 'Enforcing',
        config: 'enforcing',
        configPath: '/etc/selinux/config',
        lsmActive: true,
        strictInit: true,
      },
      fix: { envPaths: ['/home/ferry-software/sentinel/ferry.env'] },
      recommend: 'permissive',
    }

    const editRetry = vi.fn()
    const task = startTask(
      '在 prod 上安装 sentinel',
      ['software', 'install', 'prod', 'sentinel', '-c', 'D:/p/ferry.yaml'],
      undefined,
      { FERRY_SOFTWARE_TEMPLATE: 'id: sentinel' },
    )
    task.editRetry = editRetry

    expect(launched).toHaveLength(1)
    launched[0].resolve({
      ok: false,
      error: '启动失败：SELinux 拦截',
      detail: { kind: 'selinux-blocked', target: 'prod', selinux: block },
    })
    await settle()

    const req = selinuxRequest.value as import('./state').SELinuxRequest | null
    expect(req).not.toBeNull()
    expect(req?.config).toBe('D:/p/ferry.yaml')
    expect(req?.target).toBe('prod')
    expect(req?.block).toEqual(block)
    expect(req?.status).toEqual(block.status)
    expect(req?.editRetry).toBe(editRetry)
    expect(typeof req?.retry).toBe('function')

    // 点击「执行并重试原任务」应按原参数与环境变量重新拉起任务
    req!.retry!()
    expect(launched).toHaveLength(2)
    expect(launched[1].args).toEqual(['software', 'install', 'prod', 'sentinel', '-c', 'D:/p/ferry.yaml'])
    expect(launched[1].env?.FERRY_SOFTWARE_TEMPLATE).toBe('id: sentinel')

    // 同目标并发失败合并：retry 与 onUpdated 均不丢失
    const onUpdated1 = vi.fn()
    const onUpdated2 = vi.fn()
    selinuxRequest.value = {
      config: 'D:/p/ferry.yaml',
      target: 'prod',
      onUpdated: onUpdated1,
    }
    selinuxRequest.value = {
      config: 'D:/p/ferry.yaml',
      target: 'prod',
      onUpdated: onUpdated2,
    }
    selinuxRequest.value?.onUpdated?.({ runtime: 'Permissive', config: 'permissive' })
    expect(onUpdated1).toHaveBeenCalledTimes(1)
    expect(onUpdated2).toHaveBeenCalledTimes(1)

    // 清理队列
    launched[1].resolve({ ok: true })
    await settle()
    selinuxRequest.value = null
    expect(selinuxRequest.value).toBeNull()
  })
})
