import { describe, expect, it, vi } from 'vitest'
import { completeRequest, mergeRetries, queuedRequest } from './requestQueue'
import {
  clearSessionCredential,
  sessionCredentialKeys,
  sessionEnv,
  setOneShotCredential,
  setSessionCredential,
} from './ferry'

describe('Batch 5: requestQueue cancel semantics & credential channels', () => {
  it('invokes cancel when an uncompleted queued item is dismissed via set(null), even with another item queued behind it', () => {
    interface Req {
      id: string
      retry?: () => void
      cancel?: () => void
    }
    const q = queuedRequest<Req>({ key: (r) => r.id, merge: mergeRetries })
    const c1 = vi.fn()
    const c2 = vi.fn()
    const r1: Req = { id: 'a', cancel: c1 }
    const r2: Req = { id: 'b', cancel: c2 }
    q.value = r1
    q.value = r2
    expect(q.value).toBe(r1)

    // Dismissing r1 without completing it must fire c1 and advance to r2 (not null)
    q.value = null
    expect(c1).toHaveBeenCalledTimes(1)
    expect(c2).not.toHaveBeenCalled()
    expect(q.value).toBe(r2)

    // Completing r2 before dismissing it must NOT invoke c2
    completeRequest(r2)
    q.value = null
    expect(c2).not.toHaveBeenCalled()
    expect(q.value).toBeNull()
  })

  it('chains cancel callbacks when duplicate requests are merged', () => {
    interface Req {
      id: string
      retry?: () => void
      cancel?: () => void
    }
    const q = queuedRequest<Req>({ key: (r) => r.id, merge: mergeRetries })
    const c1 = vi.fn()
    const c2 = vi.fn()
    q.value = { id: 'same', cancel: c1 }
    q.value = { id: 'same', cancel: c2 }

    q.value = null
    expect(c1).toHaveBeenCalledTimes(1)
    expect(c2).toHaveBeenCalledTimes(1)
  })

  it('tracks session credentials in sessionCredentialKeys and isolates one-shot MFA credentials', () => {
    const key = 'FERRY_TEST_MFA_CODE'
    const dbKey = 'FERRY_DB_PW_TEST1'
    clearSessionCredential(key)
    clearSessionCredential(dbKey)

    setSessionCredential(dbKey, 'secret-db-pass')
    expect(sessionEnv[dbKey]).toBe('secret-db-pass')
    expect(sessionCredentialKeys.has(dbKey)).toBe(true)

    setOneShotCredential(key, '123456')
    expect(sessionEnv[key]).toBeUndefined()
    expect(sessionCredentialKeys.has(key)).toBe(false)

    // Setting one-shot clears any stale session value for the same key
    setSessionCredential(key, 'stale')
    expect(sessionCredentialKeys.has(key)).toBe(true)
    setOneShotCredential(key, '654321')
    expect(sessionEnv[key]).toBeUndefined()
    expect(sessionCredentialKeys.has(key)).toBe(false)

    clearSessionCredential(key)
    clearSessionCredential(dbKey)
    expect(sessionEnv[dbKey]).toBeUndefined()
    expect(sessionCredentialKeys.has(dbKey)).toBe(false)
  })
})
