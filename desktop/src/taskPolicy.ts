import type { Task } from './state'
import type { DeployReport } from './ferry'

export function taskOperation(args: string[]) {
  return ['db', 'files', 'software'].includes(args[0]) ? args.slice(0, 2).join(' ') : args[0]
}

export function cancelEffect(t: Pick<Task, 'operation' | 'targetStates' | 'canceling' | 'cancelled' | 'status'>): string {
  const op = t.operation ?? ''
  const pending = t.targetStates?.length && t.targetStates.every(s => s.phase === 'pending')
  const prefix = t.canceling ? '正在中止本地工作。' : t.cancelled || t.status === 'interrupted' ? '结果待核对。' : '取消会中止本地工作。'
  if (op === 'deploy') return prefix + (pending ? '尚未收到开始切换的消息。' : '') + '已发起的服务器切换可能继续，请按版本号逐台核对部署历史。'
  if (op === 'db import-csv') return prefix + '已清空的表和已提交的批次不会自动恢复，请核对行数和主键后再导入。'
  if (op === 'db import-sql') return prefix + '已提交的 SQL 可能已经生效，请检查事务与执行记录，避免重复执行。'
  if (op.startsWith('files ')) return prefix + '已完成的文件操作可能保留，请核对两端文件清单和内容。'
  if (op === 'software install') return prefix + '远端安装可能仍在运行，请查询服务器安装状态。'
  if (op.startsWith('db ')) return prefix + '已提交的数据和已生成的文件可能保留，请核对数据库与备份记录。'
  if (['status', 'server-info', 'logs', 'changes'].includes(op)) return '只停止本次读取。'
  return prefix + '请检查目标端是否已完成部分操作。'
}

function reports(t: Task): DeployReport[] {
  return Array.isArray(t.data) ? t.data.filter(r => r && typeof r.target === 'string' && 'release' in r) : []
}

export function importKind(t: Task) {
  if (t.operation === 'db import-csv' || t.operation === 'import-csv' || t.title?.startsWith('导入 CSV 到 ')) return 'CSV'
  if (t.sqlFile || t.operation === 'db import-sql' || t.title?.startsWith('执行 SQL 文件') || t.title?.startsWith('还原备份：')) return 'SQL'
}

// 驱动报错会回显键值和整行数据。发送给历史进程时只复制安全字段，
// 原对象仍供当前会话展示和处理认证请求。
export function importHistory(t: Task) {
  const kind = importKind(t)
  if (!kind) return
  const count = (n: unknown) => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0 ? n : undefined
  const d = (t.detail ?? {}) as Record<string, unknown>
  const r = (t.data ?? {}) as Record<string, unknown>
  if (kind === 'SQL') {
    const counts = (v: Record<string, unknown>) => ({ attempted: count(v.attempted), stmts: count(v.stmts),
      failed: count(v.failed), lastSuccessfulStatement: count(v.lastSuccessfulStatement) })
    return { detail: counts(d), data: counts(r) }
  }
  const detail = d.kind === 'csv-format' || d.kind === 'csv-write'
    ? { kind: d.kind, firstRow: count(d.firstRow), lastRow: count(d.lastRow), committedRows: count(d.committedRows) } : undefined
  const data = t.status === 'ok' && t.data ? { rows: count(r.rows), readRows: count(r.readRows), skipped: count(r.skipped),
    mixed: r.mixed === true, unknown: r.unknown === true } : undefined
  return { detail, data }
}

export function taskFailureMessage(t: Task) {
  if (t.cancelled) return cancelEffect(t)
  const kind = importKind(t)
  if (kind) return `${kind} 导入失败，请在本次任务中查看原因并核对已提交的数据。`
  return t.error?.split('\n')[0] || '打开 Ferry 的任务面板看原因'
}
export function diagnosticTargets(t: Task) {
  const all = new Set<string>()
  const failed = new Set<string>()
  for (const s of t.targetStates ?? []) {
    all.add(s.target)
    if (s.phase === 'failed') failed.add(s.target)
  }
  for (const r of reports(t)) {
    all.add(r.target)
    if (r.error || r.recoveryIssues?.length || r.apps?.some(a => a.result?.includes('FAILED'))) failed.add(r.target)
  }
  if (t.target) all.add(t.target)
  const unknown = t.status === 'interrupted' || t.cancelled || (all.size > 1 && !failed.size)
  return { options: [...(failed.size ? failed : all)], unknown, multi: all.size > 1 }
}

export function diagnosticText(t: Task, target: string, format: (l: Task['lines'][number]) => string) {
  const kind = importKind(t)
  if (kind) return `请排查服务器 ${target} 上的 ${kind} 导入任务。已隐藏原始报错和导入内容。请先只读核对数据库状态与提交情况，不要重试导入或修改数据。`
  const { multi } = diagnosticTargets(t)
  const report = reports(t).find(r => r.target === target)
  const phase = t.targetStates?.find(s => s.target === target)
  const lines = t.lines.filter(l => l.target === target || (!multi && !l.target)).slice(-40).map(format)
  const details = [report?.error, ...(report?.recoveryIssues ?? []), phase?.msg, !multi && t.error, ...lines].filter(Boolean).join('\n').slice(-6000)
  return [`请排查服务器 ${target} 上的任务${t.release ? ' ' + t.release : ''}。`, details || '没有该目标独立的日志，结果待核对。', '请先只查看应用状态、日志、端口和磁盘，说明原因与修复方法，不要改动。'].join('\n')
}
