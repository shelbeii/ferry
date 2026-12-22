// @vitest-environment vue-client
import { afterEach, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import type { FerryLine, FerryResult } from '../ferry'
import { all, node, renderer, text } from './db/testRenderer'

const spawn = vi.hoisted(() => vi.fn())
vi.mock('../ferry', async orig => ({ ...await orig<typeof import('../ferry')>(), ferry: spawn }))
vi.mock('element-plus', () => ({ ElMessage: {}, ElPagination: { render: () => null } }))
vi.mock('../cascade', () => ({ useCascade: () => ({ play: vi.fn() }) }))
const { default: AuditDialog } = await import('./AuditDialog.vue')

afterEach(() => { vi.useRealTimers(); vi.resetAllMocks() })

it('本机审计预览只在当前请求等待期间展示，筛选、完成、超时后丢弃迟到帧', async () => {
  vi.useFakeTimers()
  const requests: {
    args: string[]
    emit: (line: FerryLine) => void
    finish: (result: FerryResult<unknown>) => void
    kill: ReturnType<typeof vi.fn>
  }[] = []
  spawn.mockImplementation((args: string[], emit: (line: FerryLine) => void) => {
    const kill = vi.fn(async () => {})
    const done = new Promise<FerryResult<unknown>>(finish => requests.push({ args, emit, finish, kill }))
    return { done, kill }
  })
  const root = node('root')
  const app = renderer.createApp(AuditDialog, { config: 'demo.yaml', target: 'dev' })
  app.config.warnHandler = msg => { if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg) }
  app.component('ElTableColumn', { render: () => null })
  app.mount(root)
  const table = () => all(root).find(n => n.tag === 'el-table')?.props.data
  const set = (tag: string, value: string) => {
    const update = all(root).find(n => n.tag === tag)!.props['onUpdate:modelValue']
    ;(update as (value: string) => void)(value)
  }
  const preview = (idx: number, actor: string) => requests[idx].emit({ kind: 'audit-preview', data: [{ actor }] })
  try {
    await vi.advanceTimersByTimeAsync(0)
    set('el-radio-group', 'local')
    await vi.advanceTimersByTimeAsync(0)
    expect(requests[0].kill).toHaveBeenCalledOnce()
    expect(requests[1].args).toContain('--audit-preview')
    await vi.advanceTimersByTimeAsync(50_000)
    preview(1, 'first')
    await vi.advanceTimersByTimeAsync(20_000)
    expect(text(root)).toContain('最近追加记录预览')
    expect(table()).toEqual([{ actor: 'first' }])
    set('el-input', 'new')
    await vi.advanceTimersByTimeAsync(300)
    expect(requests[1].kill).toHaveBeenCalledOnce()
    preview(1, 'old')
    await nextTick()
    expect(table()).toBeUndefined()
    requests[2].finish({ ok: true, data: { start: 'start', items: [{ actor: 'complete' }], total: 1 } })
    await vi.advanceTimersByTimeAsync(0)
    preview(2, 'late')
    await nextTick()
    expect(table()).toEqual([{ actor: 'complete' }])
    set('el-input', 'last')
    await vi.advanceTimersByTimeAsync(300)
    preview(3, 'preview')
    await vi.advanceTimersByTimeAsync(61_000)
    expect(requests[3].kill).toHaveBeenCalledOnce()
    preview(3, 'expired')
    await nextTick()
    expect(table()).toBeUndefined()
    expect(text(root)).toContain('导出已加载 0 条')
    expect(all(root).some(n => String(n.props.title).includes('读取超时'))).toBe(true)
  } finally {
    app.unmount()
  }
})
