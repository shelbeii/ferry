import { afterEach, describe, expect, it, vi } from 'vitest'
import { createSSRApp } from 'vue'
import { renderToString } from 'vue/server-renderer'
import { readCall } from '../readRequests'
import ServerClock from './ServerClock.vue'

vi.mock('../readRequests', async (importOriginal) => ({
  ...await importOriginal<typeof import('../readRequests')>(),
  readCall: vi.fn(),
}))
vi.mock('../state', () => ({ secretRequest: { value: null }, trustRequest: { value: null } }))

function renderClock(active?: boolean) {
  vi.mocked(readCall).mockResolvedValue({ unixMillis: 1_796_000_000_000, clientUnixMillis: Date.now(), utcOffsetMinutes: 480 })
  const app = createSSRApp(ServerClock, {
    config: 'ferry.yaml', target: 'prod', connected: true, sampleAt: Date.now(),
    ...(active === undefined ? {} : { active }),
  })
  app.component('el-button', { render: () => null })
  return renderToString(app)
}

afterEach(() => vi.resetAllMocks())

describe('服务器时间采样', () => {
  it('在项目工具栏中省略 active 时会读取时间', async () => {
    await renderClock()
    expect(readCall).toHaveBeenCalledWith(['server-time', 'prod', '-c', 'ferry.yaml', '--background'], expect.any(AbortSignal))
  })

  it('独立连接的面板隐藏时暂停读取', async () => {
    await renderClock(false)
    expect(readCall).not.toHaveBeenCalled()
  })
})
