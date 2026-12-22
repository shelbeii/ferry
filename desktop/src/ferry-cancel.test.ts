import { describe, expect, it, vi } from 'vitest'

type SpawnStub = {
  done: Promise<number | null>
  resolve: (code: number | null) => void
  onErr: (line: string) => void
  kill: ReturnType<typeof vi.fn>
}

const stubs: SpawnStub[] = []

vi.mock('./platform', () => ({
  spawnFerry: (_args: string[], _onOut: (l: string) => void, onErr: (l: string) => void) => {
    let resolve!: (c: number | null) => void
    const done = new Promise<number | null>(r => { resolve = r })
    const kill = vi.fn()
    const stub: SpawnStub = { done, resolve, onErr, kill }
    stubs.push(stub)
    return { done, kill, post: vi.fn() }
  },
}))

const { ferry, ferryRaw } = await import('./ferry')

describe('ferry() and ferryRaw() cancel race hardening', () => {
  it('latches killState so a second failing kill() does not downgrade a prior delivered cancel', async () => {
    const run = ferry(['status'])
    const stub = stubs[stubs.length - 1]
    stub.kill
      .mockResolvedValueOnce(true)
      .mockRejectedValueOnce(new Error('bridge busy'))

    await run.kill('report-failure')
    await expect(run.kill('report-failure')).rejects.toThrow('bridge busy')
    stub.onErr('terminated')
    stub.resolve(-1)
    await expect(run.done).resolves.toEqual({ ok: false, error: '已取消' })
  })

  it('does not mask real crash stderr when proc.kill returns false (already exited / serve lost)', async () => {
    const run = ferry(['deploy'])
    const stub = stubs[stubs.length - 1]
    stub.kill.mockResolvedValueOnce(false)

    await run.kill()
    stub.onErr('ferry serve crashed unexpectedly')
    stub.resolve(-1)
    await expect(run.done).resolves.toEqual({ ok: false, error: 'ferry serve crashed unexpectedly' })
  })

  it('forwards report-failure mode in ferryRaw().kill() and preserves crash stderr when cancel not delivered', async () => {
    const run = ferryRaw(['logs'], () => {})
    const stub = stubs[stubs.length - 1]
    stub.kill.mockRejectedValueOnce(new Error('cancel transport failed'))

    await expect(run.kill('report-failure')).rejects.toThrow('cancel transport failed')
    expect(stub.kill).toHaveBeenCalledWith('report-failure')

    stub.onErr('ssh broken pipe')
    stub.resolve(1)
    await expect(run.done).resolves.toEqual({ ok: false, error: 'ssh broken pipe' })
  })
})
