import { describe, expect, it, vi } from 'vitest'
import { createBackupReview, verificationState, type RestoreFailure } from './backupReview'

const a = { item: 'db', name: 'a.sql.gz', sha256: '1'.repeat(64) }
const b = { ...a, name: 'b.sql.gz' }
const failure: RestoreFailure = { target: 'prod', item: a.item, file: a.name, sha256: a.sha256, restoreId: 'a'.repeat(64), code: 'snapshot_failed' }
const current = () => true
const yes = async () => true
const no = async () => false

describe('备份操作确认', () => {
  it('A 快照失败，选择 B 又取消，不能对 A 或 B 继续强制恢复', async () => {
    const review = createBackupReview()
    const request = await review.prepare('restore', 'prod', a, true, current, yes, yes)
    request!.failed(failure)
    expect(review.retry.value).toEqual(failure)
    expect(await review.prepare('restore', 'prod', b, true, current, no, yes)).toBeUndefined()
    request!.failed(failure)
    expect(review.retry.value).toBeUndefined()
    expect(await review.prepare('force', 'prod', b, true, current, yes, yes)).toBeUndefined()
    expect(await review.prepare('force', 'prod', a, true, current, yes, yes)).toBeUndefined()
  })
  it.each(['delete', 'restore', 'force'] as const)('%s 必须通过生产目标确认', async (action) => {
    const review = createBackupReview()
    const prod = vi.fn(no)
    const normal = vi.fn(yes)
    const request = await review.prepare('restore', 'prod', a, true, current, yes, yes)
    request!.failed(failure)
    expect(await review.prepare(action, 'prod', a, true, current, normal, prod)).toBeUndefined()
    expect(normal).toHaveBeenCalledWith(expect.stringContaining('prod / db / a.sql.gz'), expect.any(String))
    expect(prod).toHaveBeenCalledWith(expect.stringContaining('a.sql.gz'), 'prod')
    expect(review.retry.value).toBeUndefined()
  })
  it('仅绑定明确的同一文件失败回执，刷新后失效', async () => {
    const review = createBackupReview()
    const request = await review.prepare('restore', 'prod', a, true, current, yes, yes)
    for (const change of [{ target: 'test' }, { item: 'other' }, { file: b.name }, { sha256: '2'.repeat(64) }, { code: 'failed' }, { restoreId: '' }]) {
      request!.failed({ ...failure, ...change })
      expect(review.retry.value).toBeUndefined()
    }
    request!.failed(failure)
    const force = await review.prepare('force', 'prod', a, true, current, yes, yes)
    expect(force?.args).toEqual(['backup', 'prod', 'restore', 'db', a.name, '--yes', '--force', '--expect', a.sha256, '--restore-id', failure.restoreId])
    review.invalidate()
    expect(force?.valid()).toBe(false)
    expect(await review.prepare('force', 'prod', a, true, current, yes, yes)).toBeUndefined()
  })
  it('等待确认期间切换目标或刷新会阻止发出命令', async () => {
    const review = createBackupReview()
    const result = review.prepare('delete', 'prod', a, true, current, yes, yes)
    review.invalidate()
    expect(await result).toBeUndefined()
  })
})

it('混合校验分别展示匹配、缺少基线和异常，兼容旧版响应', () => {
  const r = { item: 'db', file: 'a', gzipOk: true, ok: true, actualSha: a.sha256, expectedSha: a.sha256 }
  expect(verificationState(r)).toBe('matched')
  expect(verificationState({ ...r, expectedSha: undefined })).toBe('readable')
  expect(verificationState({ ...r, expectedSha: '0'.repeat(64) })).toBe('failed')
  expect(verificationState({ ...r, gzipOk: false })).toBe('failed')
})
