import type { Task } from './state'
import type { DeployReport } from './ferry'

export function taskOperation(args: string[]) {
  return ['db', 'files', 'software', 'runtime', 'port'].includes(args[0]) ? args.slice(0, 2).join(' ') : args[0]
}

type TaskState = Pick<Task, 'status' | 'cancelled' | 'canceling'>
type Operation = TaskState & Pick<Task, 'operation' | 'targetStates'> & Partial<Pick<Task, 'title' | 'sqlFile'>>

const badges = {
  ok: { label: '完成', type: 'success', state: 'ok' },
  running: { label: '进行中', type: 'primary', state: 'running' },
  failed: { label: '失败', type: 'danger', state: 'failed' },
  interrupted: { label: '已中断', type: 'warning', state: 'interrupted' },
  canceling: { label: '正在取消', type: 'warning', state: 'canceling' },
  cancelled: { label: '取消后待核对', type: 'warning', state: 'cancelled' },
} as const
export function taskBadge(t: TaskState) {
  if (t.status === 'running') return t.canceling ? badges.canceling : badges.running
  return t.status !== 'ok' && t.cancelled ? badges.cancelled : badges[t.status]
}

const phaseLabels: Record<string, string> = {
  pending: '等待中', connecting: '连接中', preflight: '预检中', runtime: '装环境', uploading: '上传中',
  switching: '切换中', ok: '已完成', failed: '失败', reverted: '已回滚', skipped: '未部署',
}
export function taskPhase(t: TaskState, phase: string) {
  const label = phaseLabels[phase] ?? phase
  if (phase === 'ok') return { label, tone: 'ok' }
  if (phase === 'failed') return { label, tone: 'bad' }
  if (phase === 'reverted' || phase === 'skipped') return { label, tone: 'warn' }
  if (t.status !== 'running' || t.canceling) return { label: '最后已知阶段 · ' + label, tone: 'idle' }
  return { label, tone: phase === 'pending' ? 'idle' : 'active' }
}

function effect(t: Operation) {
  const op = t.operation ?? ''
  if (op === 'deploy') {
    const phases = t.targetStates?.map(s => s.phase)
    if (phases?.length && phases.every(p => ['pending', 'connecting', 'preflight', 'runtime', 'uploading'].includes(p))) {
      const note = [
        phases.includes('runtime') && '请检查服务器的运行环境。',
        phases.includes('uploading') && '已上传的文件可能保留。',
      ].filter(Boolean).join('')
      return '尚未收到开始切换的消息。' + note + '请逐台核对部署历史。'
    }
    return '已发起的服务器切换可能继续，请按版本号逐台核对部署历史。'
  }
  if (op === 'runtime download' || op === 'runtime') return '请检查本机运行环境缓存，下载不完整时可重新下载。'
  const kind = importKind(t)
  if (kind === 'CSV') return '已清空的表和已提交的批次不会自动恢复，请核对行数和主键后再导入。'
  if (kind === 'SQL') return '已提交的 SQL 可能已经生效，请检查事务与执行记录，避免重复执行。'
  if (op === 'db native-install-tools') return '服务器端数据库工具安装可能已完成部分步骤，请重新检测工具状态。'
  if (op === 'files compress') return '服务器上的压缩可能继续，请检查归档文件是否完整。'
  if (op === 'files extract') return '服务器上可能已有部分文件解压或被覆盖，请核对目标目录。'
  if (op === 'files download') return '已下载到本机的文件可能保留，请核对两端文件清单和内容。'
  if (op === 'files upload') return '已上传到服务器的文件可能保留，请核对两端文件清单和内容。'
  if (op === 'software install') return '远端安装可能仍在运行，请查询服务器安装状态。'
  if (op.startsWith('db ')) return '已提交的数据和已生成的文件可能保留，请核对数据库与备份记录。'
  if (['status', 'server-info', 'logs', 'changes'].includes(op)) return '仅影响本次读取。'
  return '请检查目标端是否已完成部分操作。'
}

export function cancelEffect(t: Operation): string {
  const prefix = t.canceling ? '已请求取消，正在中止本地工作。' : t.status === 'interrupted' ? '本地任务已中断，结果待核对。'
    : t.cancelled ? '本地任务已停止，结果待核对。' : '取消会中止本地工作。'
  return prefix + effect(t)
}

export function dbImportFailureHint(t: Operation): string {
  return '导入已中止，结果待核对。' + effect(t)
}

export function closeWarning(tasks: readonly Operation[], fileJobs: readonly string[], terminals: number) {
  const live = tasks.filter(t => t.status === 'running')
  const count = live.length + fileJobs.length
  if (!count && !terminals) return ''
  const effects = new Set([...live.map(effect), ...fileJobs.map(kind => effect({ operation: 'files ' + kind, status: 'running' }))])
  return [count && `还有 ${count} 个任务在进行中。关闭窗口会停止本机工作。`, ...effects,
    terminals && `还有 ${terminals} 个终端连着，关闭后会断开连接，请核对远端命令状态。`, '确定关闭？'].filter(Boolean).join('\n')
}

function reports(t: Task): DeployReport[] {
  return Array.isArray(t.data) ? t.data.filter(r => r && typeof r.target === 'string' && 'release' in r) : []
}

export function importKind(t: Pick<Task, 'operation'> & Partial<Pick<Task, 'title' | 'sqlFile'>>) {
  if (t.operation === 'db import-csv' || t.operation === 'import-csv' || t.title?.startsWith('导入 CSV 到 ')) return 'CSV'
  if (t.sqlFile || t.operation === 'db import-sql' || t.operation === 'import-sql' || t.title?.startsWith('执行 SQL 文件') || t.title?.startsWith('还原备份：')) return 'SQL'
}

const sqlReasons = new Map<string, string>([
  ['uncommitted-tx', 'SQL 文件结束时仍有未提交的事务，已自动回滚，请检查文件是否缺少 COMMIT'],
  ['copy-end', 'COPY 数据缺少结束标记 \\.'], ['canceled', '已取消'], ['timeout', '执行超时'],
  ['gzip', 'gzip 文件头或校验失败'], ['truncated', '文件意外截断'], ['read', '读取或解析 SQL 文件失败'],
])

export function sqlImportSummary(t?: Task) {
  if (!t || importKind(t) !== 'SQL' || t.status === 'running') return ''
  const d = (t.detail ?? {}) as Record<string, unknown>
  const r = (t.data ?? {}) as Record<string, unknown>
  const last = d.lastSuccessfulStatement ?? r.lastSuccessfulStatement
  const reason = typeof d.stopReason === 'string' && sqlReasons.get(d.stopReason)
  const position = typeof last === 'number' && Number.isSafeInteger(last) && last > 0
    ? `最后成功返回的是第 ${last} 条语句，提交状态请在数据库核对` : ''
  return [reason && !t.error?.includes(reason) ? reason : '', position].filter(Boolean).join('。')
}

export function progressPercent(done: number, total: number) {
  return total > 0 && Number.isFinite(done) ? Math.min(100, Math.max(0, Math.floor(done * 100 / total))) : 0
}

function isMcpDbExec(t: Pick<Task, 'operation'> & Partial<Pick<Task, 'title'>>) {
  return (
    t.operation === 'mcp db-exec' ||
    t.operation === 'db ai-exec' ||
    t.operation === 'ai-exec' ||
    !!t.title?.startsWith('MCP 改数据库') ||
    !!t.title?.startsWith('批量改数据库') ||
    !!t.title?.startsWith('改数据库 ') ||
    !!t.title?.startsWith('改数据库（') ||
    !!t.title?.startsWith('执行数据库语句')
  )
}

function isMigrateRun(t: Pick<Task, 'operation'> & Partial<Pick<Task, 'title'>>) {
  return t.operation === 'db migrate-run' || t.operation === 'migrate-run' || !!t.title?.startsWith('迁移数据库 · ')
}

function isNativeRun(t: Pick<Task, 'operation'> & Partial<Pick<Task, 'title'>>) {
  return (
    t.operation === 'db native-run' ||
    t.operation === 'native-run' ||
    !!t.title?.startsWith('服务器端迁移数据库 · ') ||
    !!t.title?.startsWith('实例物理克隆 · ')
  )
}

function isSensitiveDbRun(t: Pick<Task, 'operation'> & Partial<Pick<Task, 'title'>>) {
  return isMigrateRun(t) || isNativeRun(t)
}

function safeMigrateTables(v: unknown) {
  if (!Array.isArray(v)) return undefined
  const out = v
    .filter((x): x is Record<string, unknown> => !!x && typeof x === 'object')
    .map(x => ({
      ...(typeof x.schema === 'string' && x.schema ? { schema: x.schema } : {}),
      ...(typeof x.name === 'string' && x.name ? { name: x.name } : {}),
    }))
    .filter(x => x.name || x.schema)
  return out.length ? out : undefined
}

function safeMigrateSummary(v: unknown) {
  if (!v || typeof v !== 'object') return undefined
  const r = v as Record<string, unknown>
  const count = (n: unknown) => (typeof n === 'number' && Number.isSafeInteger(n) && n >= 0 ? n : undefined)
  const out = {
    phase: typeof r.phase === 'string' && r.phase ? r.phase : undefined,
    rows: count(r.rows),
    created: safeMigrateTables(r.created),
    completed: safeMigrateTables(r.completed),
    skipped: safeMigrateTables(r.skipped),
  }
  return out.phase || out.rows !== undefined || out.created || out.completed || out.skipped ? out : undefined
}

// 驱动报错会回显键值、SQL 字面量和整行数据。发送给历史进程时只复制安全字段，
// 原对象仍供当前会话展示和处理认证请求。
export function importHistory(t: Task) {
  const count = (n: unknown) => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0 ? n : undefined
  if (isMcpDbExec(t)) {
    let data: Record<string, unknown> | undefined
    if (Array.isArray(t.data)) {
      let succeeded = 0
      let failed = 0
      let skipped = 0
      for (const it of t.data) {
        if (!it || typeof it !== 'object') continue
        const row = it as Record<string, unknown>
        if (row.skipped === true) skipped++
        else if (row.ok === true) succeeded++
        else failed++
      }
      data = { total: t.data.length, succeeded, failed, skipped }
    } else if (t.data && typeof t.data === 'object') {
      const r = t.data as Record<string, unknown>
      const cand: Record<string, unknown> = {}
      if (typeof r.ok === 'boolean') cand.ok = r.ok
      for (const k of ['total', 'succeeded', 'failed', 'skipped', 'statements'] as const) {
        const v = count(r[k])
        if (v !== undefined) cand[k] = v
      }
      if (Object.keys(cand).length) data = cand
    }
    return { data }
  }
  const kind = importKind(t)
  const r = (t.data ?? {}) as Record<string, unknown>
  const d = (t.detail ?? {}) as Record<string, unknown>
  if (!kind) {
    if (!isSensitiveDbRun(t)) return
    if (isMigrateRun(t)) {
      const data = safeMigrateSummary(t.data)
      const migration = safeMigrateSummary(d.migration)
      return { data, detail: migration ? { migration } : undefined }
    }
    const data = t.data && typeof t.data === 'object' ? {
      method: typeof r.method === 'string' && r.method ? r.method : undefined,
      tables: count(r.tables),
      elapsedMs: count(r.elapsedMs),
    } : undefined
    const hasNative = data && (data.method || data.tables !== undefined || data.elapsedMs !== undefined)
    return { data: hasNative ? data : undefined }
  }
  if (kind === 'SQL') {
    const counts = (v: Record<string, unknown>) => ({ attempted: count(v.attempted), stmts: count(v.stmts),
      failed: count(v.failed), lastSuccessfulStatement: count(v.lastSuccessfulStatement) })
    const stopReason = typeof d.stopReason === 'string' && sqlReasons.has(d.stopReason) ? d.stopReason : undefined
    return { detail: { ...counts(d), stopReason }, data: counts(r) }
  }
  const detail = d.kind === 'csv-format' || d.kind === 'csv-write'
    ? { kind: d.kind, firstRow: count(d.firstRow), lastRow: count(d.lastRow), committedRows: count(d.committedRows) } : undefined
  const data = t.status === 'ok' && t.data ? { rows: count(r.rows), readRows: count(r.readRows), skipped: count(r.skipped),
    mixed: r.mixed === true, unknown: r.unknown === true } : undefined
  return { detail, data }
}

export function taskFailureMessage(t: Task) {
  if (t.cancelled) return cancelEffect(t)
  if (isMcpDbExec(t)) return '数据库写操作失败，请在本次任务中查看原因并核对目标库状态。'
  const kind = importKind(t)
  if (kind) return `${kind} 导入失败，请在本次任务中查看原因并核对已提交的数据。`
  if (isSensitiveDbRun(t)) return '数据库任务失败，请在本次任务中查看原因并核对目标库状态。'
  return t.error?.split('\n')[0] || '打开 Ferry 的任务面板看原因'
}
export function diagnosticTargets(t: Task) {
  const all = new Set<string>()
  const failed = new Set<string>()
  const succeeded = new Set<string>()
  for (const s of t.targetStates ?? []) {
    all.add(s.target)
    if (s.phase === 'failed') failed.add(s.target)
    if (s.phase === 'ok') succeeded.add(s.target)
  }
  for (const r of reports(t)) {
    all.add(r.target)
    if (r.error || r.recoveryIssues?.length || r.apps?.some(a => a.result?.includes('FAILED'))) failed.add(r.target)
    else if (!r.reverted && r.apps?.length && r.apps.every(a => a.result === 'OK') &&
      !t.targetStates?.some(s => s.target === r.target)) succeeded.add(r.target)
  }
  if (t.target) {
    for (const part of t.target.split(',').map(s => s.trim()).filter(Boolean)) all.add(part)
  }
  // 始终从结构化日志补齐目标；若某目标在日志里出现 error 且未确认成功，也计入失败候选。
  let hasStructuredLineTarget = false
  for (const line of t.lines) {
    if (line.target) {
      hasStructuredLineTarget = true
      all.add(line.target)
      if (line.kind === 'error' && !succeeded.has(line.target)) failed.add(line.target)
    }
  }
  // 兼容旧版未写 targetStates/reports/line.target 的多机日志：仅在已明确为多机任务时匹配已知目标的“目标名：”前缀，绝不伪造新目标。
  if (!t.targetStates?.length && !reports(t).length && !hasStructuredLineTarget && all.size > 1) {
    for (const line of t.lines) {
      if (!['step', 'info', 'warn', 'error'].includes(line.kind) || !line.msg) continue
      const idx = line.msg.indexOf('：')
      if (idx <= 0 || idx > 48) continue
      const candidate = line.msg.slice(0, idx).trim()
      if (!candidate || !all.has(candidate)) continue
      if (line.kind === 'error' && !succeeded.has(candidate)) failed.add(candidate)
    }
  }
  const interrupted = t.status === 'interrupted' || !!t.cancelled
  const unknown = interrupted || (all.size > 1 && !failed.size)
  const unresolved = [...all].filter(name => failed.has(name) || !succeeded.has(name))
  const options = interrupted
    ? unresolved
    : failed.size ? [...failed] : (unresolved.length ? unresolved : [...all])
  return { options, unknown, multi: all.size > 1 }
}

export function diagnosticText(t: Task, target: string, format: (l: Task['lines'][number]) => string) {
  if (isMcpDbExec(t)) return `请排查服务器 ${target} 上的数据库写操作任务。已隐藏原始 SQL 和驱动报错。请先只读核对目标库状态，不要重试写入或修改数据。`
  const kind = importKind(t)
  if (kind) return `请排查服务器 ${target} 上的 ${kind} 导入任务。已隐藏原始报错和导入内容。请先只读核对数据库状态与提交情况，不要重试导入或修改数据。`
  if (isSensitiveDbRun(t)) return `请排查服务器 ${target} 上的数据库迁移/工具任务。已隐藏原始报错与运行明细。请先只读核对目标库状态，不要重试写入或修改数据。`
  const { multi } = diagnosticTargets(t)
  const report = reports(t).find(r => r.target === target)
  const phase = t.targetStates?.find(s => s.target === target)
  // 结构化归属优先。旧版多机普通行只有精确的“目标名：”前缀，不采纳全局行及其他服务器的内容。
  const lines = t.lines.filter(l => l.target ? l.target === target : !multi ||
    (['step', 'info', 'warn', 'error'].includes(l.kind) && l.msg?.startsWith(target + '：'))).slice(-40).map(format)
  const details = [report?.error, ...(report?.recoveryIssues ?? []), phase?.msg, !multi && t.error, ...lines].filter(Boolean).join('\n').slice(-6000)
  return [`请排查服务器 ${target} 上的任务${t.release ? ' ' + t.release : ''}。`, details || '没有该目标独立的日志，结果待核对。', '请先只查看应用状态、日志、端口和磁盘，说明原因与修复方法，不要改动。'].join('\n')
}
