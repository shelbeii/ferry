import { shallowRef } from 'vue'

export interface BackupSelection {
  item: string
  name: string
  sha256?: string
}

export interface RestoreFailure {
  code: string
  target: string
  item: string
  file: string
  sha256: string
  restoreId: string
}

export interface VerifyResult {
  state?: 'matched' | 'readable' | 'failed'
  item: string
  file: string
  ok: boolean
  expectedSha?: string
  actualSha?: string
  gzipOk: boolean
  error?: string
}

export function verificationState(r: VerifyResult) {
  if (!r.ok || !r.gzipOk || r.state === 'failed') return 'failed'
  if (!r.expectedSha || r.state === 'readable') return 'readable'
  return r.actualSha?.toLowerCase() === r.expectedSha.toLowerCase() ? 'matched' : 'failed'
}

type Action = 'restore' | 'delete' | 'force'
type Confirm = (message: string, title: string) => Promise<boolean>
const digest = /^[a-f0-9]{64}$/i

/** 每次选择、取消或重载都会使先前的快照失败凭据失效。 */
export function createBackupReview() {
  const retry = shallowRef<RestoreFailure>()
  let revision = 0
  function invalidate() {
    revision++
    retry.value = undefined
  }
  async function prepare(action: Action, target: string, selection: BackupSelection, production: boolean,
    current: () => boolean, confirm: Confirm, confirmProduction: Confirm) {
    const previous = retry.value
    invalidate()
    const captured = revision
    const valid = () => current() && revision === captured
    const { item, name, sha256 } = selection
    const sameFile = (f?: RestoreFailure): f is RestoreFailure =>
      !!f && f.code === 'snapshot_failed' && f.target === target && f.item === item && f.file === name &&
      digest.test(f.sha256) && digest.test(f.restoreId) && (!sha256 || f.sha256.toLowerCase() === sha256.toLowerCase())
    const label = action === 'delete' ? '删除备份' : action === 'force' ? '强制恢复' : '恢复备份'
    const message = `${label} · ${target} / ${item} / ${name}`
    const args = ['backup', target, action === 'delete' ? 'delete' : 'restore', item, name, '--yes']
    let warning = '将先备份现有数据，再用这份备份覆盖。请先暂停相关应用写入。'
    if (action === 'force') {
      if (!sameFile(previous)) return
      args.push('--force', '--expect', previous.sha256, '--restore-id', previous.restoreId)
      warning = `恢复前快照失败。若再次失败，仍会覆盖现有数据，可能无法找回。文件 SHA-256 为 ${previous.sha256}。`
    } else {
      if (sha256) args.push('--expect', sha256)
      if (action === 'delete') warning = '服务器上的这份文件将永久删除，尚未补传的副本也会丢失。'
    }
    if (!valid() || !await confirm(`${message}。${warning}`, label) || !valid()) return
    if (production && !await confirmProduction(message, target)) return
    if (!valid()) return
    return {
      args,
      valid,
      failed(f?: RestoreFailure) {
        if (valid() && action === 'restore' && sameFile(f)) retry.value = { ...f }
      },
    }
  }
  return { retry, invalidate, prepare }
}
