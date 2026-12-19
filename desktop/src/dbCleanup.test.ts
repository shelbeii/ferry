import { beforeEach, expect, it, vi } from 'vitest'
const call = vi.hoisted(() => vi.fn())
const removeHistory = vi.hoisted(() => vi.fn())
vi.mock('./ferry', async orig => ({ ...(await orig<typeof import('./ferry')>()), call }))
vi.mock('./dbQueryHistory', () => ({ removeQueryHistory: removeHistory }))
const { dbConns, dbOpened, passwordEnv, loadDbConns, saveDbConn, removeDbConn, pendingCredentials, retryCredentialCleanup } = await import('./db')
const { sessionEnv } = await import('./ferry')
const saved = { id: 'new', name: 'new', savePassword: false }
const pending = { pendingCount: 1, cleanupWarning: '凭据待清理' }
beforeEach(() => {
  call.mockReset()
  removeHistory.mockReset()
  dbConns.value = []
  pendingCredentials.value = 0
  delete sessionEnv[passwordEnv(saved.id)]
})

it('旧凭据清理失败不影响新连接提交，列表刷新失败也不重复创建', async () => {
  call.mockResolvedValueOnce({ ...saved, ...pending }).mockRejectedValueOnce(new Error('offline'))
  const result = await saveDbConn({ name: 'new' }, 'session')
  expect(result.saved).toEqual(saved)
  expect(result.warning).toContain('凭据待清理')
  expect(result.warning).toContain('刷新失败')
  expect(dbConns.value).toEqual([saved])
  expect(sessionEnv[passwordEnv(saved.id)]).toBe('session')
  expect(call.mock.calls.map(c => c[0][1])).toEqual(['save', 'list'])
})
it('删除提交后丢弃会话、历史和打开状态，列表为空时仍可单独重试', async () => {
  dbOpened.new = true
  sessionEnv[passwordEnv('new')] = 'session'
  call.mockResolvedValueOnce(pending).mockResolvedValue({ connections: [], opened: [], pendingCount: 1 })
  expect(await removeDbConn('new')).toContain('凭据待清理')
  expect(dbOpened.new).toBeUndefined()
  expect(sessionEnv[passwordEnv('new')]).toBeUndefined()
  expect(removeHistory).toHaveBeenCalledWith('new')
  pendingCredentials.value = 0
  await loadDbConns()
  expect(pendingCredentials.value).toBe(1)
  call.mockResolvedValueOnce(pending).mockResolvedValueOnce({ pendingCount: 0 })
  expect(await retryCredentialCleanup()).toBe('凭据待清理')
  expect(pendingCredentials.value).toBe(1)
  expect(await retryCredentialCleanup()).toBeUndefined()
  expect(pendingCredentials.value).toBe(0)
  expect(call).toHaveBeenLastCalledWith(['db', 'cleanup-credentials'])
})
it('提交失败不删除本地数据', async () => {
  sessionEnv[passwordEnv('new')] = 'session'
  call.mockRejectedValueOnce(new Error('disk'))
  await expect(removeDbConn('new')).rejects.toThrow('disk')
  expect(sessionEnv[passwordEnv('new')]).toBe('session')
  expect(removeHistory).not.toHaveBeenCalled()
})
