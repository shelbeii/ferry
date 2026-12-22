import { expect, it, vi } from 'vitest'
import { ferry } from './ferry'
import { activeFileJobs, trackTransfer, downloadFeedback } from './fileTransfer'

it('开发桥接未送达取消请求时允许重试，后续退出保留真实原因', async () => {
  let id = ''
  let stream!: ReadableStreamDefaultController<Uint8Array>
  const body = new ReadableStream<Uint8Array>({ start(controller) { stream = controller } })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url.endsWith('/events')) return new Response(body)
    const frame = JSON.parse(init.body as string)
    if (frame.op === 'run') id = frame.id
    if (frame.op === 'cancel') return new Response('模拟发送失败', { status: 503 })
    return new Response()
  })
  try {
    const run = ferry(['files', 'download', 'demo'])
    const error = vi.fn()
    const job = trackTransfer('download', 'test', run, error)
    await job.kill()
    expect(id).toBeTruthy()
    expect(job.canceling).toBe(false)
    expect(error).toHaveBeenCalledWith(expect.stringContaining('模拟发送失败'))
    const exit = JSON.stringify({ id, err: '模拟传输错误', exit: 1 })
    stream.enqueue(new TextEncoder().encode(exit + '\n'))
    expect(await run.done).toMatchObject({ ok: false, error: '模拟传输错误' })
    expect(activeFileJobs()).toEqual([])
  } finally {
    stream.close()
    vi.unstubAllGlobals()
  }
})

it('下载通知按实际映射打开首个已保存项，并区分全部跳过与旧版响应', () => {
  const a = { remote: '/one/a.txt', local: '/tmp/a.txt', skipped: true }
  const b = { remote: '/two/a.txt', local: '/tmp/a (2).txt', renamed: true }
  const result = downloadFeedback({ mappings: [a, b] }, '2 项', '/tmp', '/tmp/a.txt')
  expect(result.first).toBe(b.local)
  expect(result.message).toContain('跳过 1 项')
  expect(result.message).toContain('/two/a.txt → /tmp/a (2).txt')
  expect(downloadFeedback({ mappings: [a] }, '1 项', '/tmp', 'fallback')).toMatchObject({ first: '/tmp', title: '已跳过全部已有项' })
  expect(downloadFeedback(undefined, '1 项', '/tmp', 'fallback').first).toBe('fallback')
})
