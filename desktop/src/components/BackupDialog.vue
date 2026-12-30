<script setup lang="ts">
// 数据备份（ferry backup）：配置里的 backups（MySQL、PostgreSQL、目录、自己写的命令）。
// 打开后服务器上按时备份、部署前备份，随时可以关；现在备份、恢复、下载到本机关着也能用。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { ferry, type FerryLine, type Running } from '../ferry'
import { createBackupReview, verificationState, type BackupSelection, type RestoreFailure, type VerifyResult } from '../backupReview'
import { pickDir } from '../platform'
import { confirmProduction } from '../ui'
import LoadingBlock from './LoadingBlock.vue'
import GlassSwitch from './glass/GlassSwitch.vue'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { useInteractionScope } from '../interactionScope'
import { useCascade } from '../cascade'

const props = defineProps<{ config: string; target: string; production?: boolean }>()
const emit = defineEmits<{ close: [] }>()
const visible = ref(true)
const captureContext = useInteractionScope(() => [props.config, props.target, props.production, visible.value])
const reads = useReadRequests()

interface Run {
  time: string
  ok: boolean
  error?: string
  file?: string
  size?: number
  sec: number
  reason: string
  uploaded?: string
  uploadError?: string
}
interface Item {
  name: string
  kind: 'mysql' | 'postgres' | 'redis' | 'mongodb' | 'sqlite' | 'paths' | 'command'
  database?: string
  sqlitePath?: string
  container?: string
  paths?: string[]
  onCalendar: string
  keep: number
  beforeDeploy?: boolean
  next?: string
  last?: Run
  lastOk?: Run
  lastScheduled?: string
  timerError?: string
  count: number
  bytes: number
  changed?: boolean
  removed?: boolean
  upload?: { endpoint: string; bucket: string; prefix: string; encrypt: boolean; recipients?: string[]; appendOnly?: boolean; keep: number }
}
interface BFile {
  item: string
  name: string
  path: string
  size: number
  sha256?: string
  encryptedMode?: string
  time: string
  remote?: boolean
  local?: boolean
}
interface Backlog {
  item: string
  count: number
  bytes: number
  oldest?: string
  lastUpload?: string
  missing?: string[]
  spaceWarning?: string
}
interface LocalChoice { item: string; file: string; token: string; missing?: boolean }
interface Status {
  localChoices?: LocalChoice[]
  timerError?: string
  manualRuns?: Record<string, Run>
  retryPolicy?: string
  policyChanges?: string[]
  on: boolean
  dir: string
  items: Item[]
  files?: BFile[]
  pendingUploads?: number
  queueError?: string
  recoveryPending?: boolean
  backlog?: Backlog[]
  restoreFailure?: RestoreFailure
  verified?: VerifyResult[]
}

const status = ref<Status>()
const files = ref<BFile[]>([])
const error = ref('')
const busy = ref('')
const canceling = ref(false)
const cancelStuck = ref(false)
let cancelGraceTimer: ReturnType<typeof setTimeout> | undefined
let activeRun: { run: Running<unknown>; key: string; canceled: boolean } | null = null
const log = ref<string[]>([])
const progress = ref<{ label: string; done: number; total: number; pct: number; speed?: number }>()
const filter = ref('')

const review = createBackupReview()
const { retry } = review
const verified = ref(new Map<string, VerifyResult>())
const issuesOnly = ref(false)
const shown = computed(() => files.value.flatMap((f) => {
  if (filter.value && f.item !== filter.value) return []
  const verification = verified.value.get(f.name)
  const state = verification && verificationState(verification)
  if (issuesOnly.value && (!state || state === 'matched')) return []
  return [{ ...f, verification, state, verifyText: state && verifyLabel[state] }]
}))

// 异地（upload 传到对象存储）的备份：列出来，取回服务器后就能用来恢复
const uploadItems = computed(() => (status.value?.items ?? []).filter((it) => it.upload))
const remoteItem = ref('')
const remoteFiles = ref<BFile[]>()
const remoteError = ref('')
const remoteLoading = ref(false)
watch([filter, remoteItem, visible, issuesOnly], review.invalidate, { flush: 'sync' })
watch(() => [props.config, props.target, props.production], () => {
  review.invalidate()
  status.value = undefined
  files.value = []
  remoteFiles.value = undefined
  load()
}, { flush: 'sync' })
async function listRemote() {
  review.invalidate()
  const name = remoteItem.value || uploadItems.value[0]?.name
  if (!name) return
  remoteItem.value = name
  const current = captureContext()
  remoteLoading.value = true
  remoteError.value = ''
  try {
    const r = await reads.run('remote', signal => readCall<Status>(['backup', props.target, 'remote', name, '-c', props.config], signal))
    if (current()) remoteFiles.value = r.files ?? []
  } catch (e) {
    if (current() && !(e instanceof ReadCanceled)) remoteError.value = (e as Error).message
  } finally {
    remoteLoading.value = false
  }
}
async function fetchRemote(f: BFile) {
  if (await long('fetch:' + f.name, ['backup', props.target, 'fetch', f.item, f.name])) {
    ElMessage.success('已取回服务器：在上面的「备份文件」里可以用它恢复')
    await load()
    await listRemote()
  }
}

async function load() {
  review.invalidate()
  verified.value = new Map()
  issuesOnly.value = false
  const current = captureContext()
  error.value = ''
  try {
    // 合并 status 与 list 为单次常驻 RPC，避免并发启动 2 份 agent 重复扫盘
    const s = await reads.run('backups', signal =>
      readCall<Status>(['backup', props.target, 'status', '--with-files', '-c', props.config], signal),
    )
    if (!current()) return
    status.value = s
    files.value = s.files ?? []
  } catch (e) {
    if (!current() || e instanceof ReadCanceled) return
    error.value = (e as Error).message
  }
}
onMounted(load)
onBeforeUnmount(() => {
  clearCancelTimer()
  reads.cancelAll()
  if (activeRun) {
    const run = activeRun.run
    activeRun = null
    void run.kill().catch(() => undefined)
  }
})

function clearCancelTimer() {
  if (cancelGraceTimer !== undefined) {
    clearTimeout(cancelGraceTimer)
    cancelGraceTimer = undefined
  }
}

function cancelToast(key: string): string {
  if (key.startsWith('restore:')) return '已取消当前恢复操作'
  if (key.startsWith('delete:')) return '已取消当前删除操作'
  if (key.startsWith('fetch:')) return '已取消当前取回操作'
  if (key.startsWith('download:')) return '已取消当前下载操作'
  if (key.startsWith('verify:')) return '已取消当前校验操作'
  if (key === 'on' || key === 'off') return '已取消切换备份开关'
  if (key === 'retry-upload') return '已取消补传操作'
  if (key === 'keep-local') return '已取消移出补传队列操作'
  return '已取消当前备份操作'
}

async function cancelLong(retry = false) {
  const entry = activeRun
  if (!entry || (canceling.value && !retry)) return
  if (!retry && entry.key.startsWith('restore:')) {
    try {
      await ElMessageBox.confirm(
        '正在执行数据恢复，中途取消可能导致目标数据不完整或残留未完成恢复锁。确认要中止当前恢复吗？',
        '中止数据恢复',
        { type: 'warning', confirmButtonText: '确认中止', cancelButtonText: '继续等待' },
      )
    } catch {
      return
    }
    if (activeRun !== entry || !busy.value) return
  }
  canceling.value = true
  cancelStuck.value = false
  clearCancelTimer()
  cancelGraceTimer = setTimeout(() => {
    cancelGraceTimer = undefined
    if (activeRun === entry && busy.value) {
      cancelStuck.value = true
    }
  }, 5000)
  try {
    await entry.run.kill('report-failure', () => {
      entry.canceled = true
    })
    entry.canceled = true
  } catch (e) {
    if (activeRun === entry) {
      clearCancelTimer()
      entry.canceled = false
      canceling.value = false
      cancelStuck.value = false
      ElMessage.error(`发送取消指令失败：${(e as Error)?.message || String(e)}，请重试`)
    }
  }
}

async function forceCloseDialog() {
  const entry = activeRun
  if (!entry || !cancelStuck.value) return
  try {
    await ElMessageBox.confirm(
      '远端进程尚未响应取消。强制关闭弹窗后，后台仍会继续中止该进程；关闭后请重新打开备份面板核对实际状态。确认强制关闭吗？',
      '强制关闭弹窗',
      { type: 'warning', confirmButtonText: '强制关闭', cancelButtonText: '继续等待' },
    )
  } catch {
    return
  }
  if (activeRun !== entry) {
    visible.value = false
    return
  }
  clearCancelTimer()
  activeRun = null
  void entry.run.kill().catch(() => undefined)
  busy.value = ''
  canceling.value = false
  cancelStuck.value = false
  progress.value = undefined
  visible.value = false
}

function beforeClose(done: () => void) {
  if (!busy.value) done()
}

/** 要等一会儿的操作：服务器上的进展显示在下面（支持实时字节/速度进度与随时取消）。 */
async function long<T>(
  key: string,
  args: string[],
  onFailure?: (data?: T) => void,
  onCancel?: () => void,
): Promise<T | undefined> {
  if (busy.value) return
  if (!key.startsWith('restore:') && !key.startsWith('delete:')) review.invalidate()
  const current = captureContext()
  busy.value = key
  canceling.value = false
  cancelStuck.value = false
  clearCancelTimer()
  error.value = ''
  log.value = []
  progress.value = undefined
  let sample: { t: number; done: number } | undefined
  const onLine = (l: FerryLine) => {
    if (l.kind === 'progress' && l.done !== undefined && l.total !== undefined && (l.total > 0 || l.done > 0)) {
      const now = Date.now()
      let speed = progress.value?.speed
      if (!sample || l.done < sample.done) sample = { t: now, done: l.done }
      else if (now - sample.t >= 800) {
        const v = ((l.done - sample.done) * 1000) / (now - sample.t)
        speed = speed ? speed * 0.6 + v * 0.4 : v
        sample = { t: now, done: l.done }
      }
      const pct = l.total > 0 ? Math.min(100, Math.round((l.done * 100) / l.total)) : 0
      progress.value = { label: l.label ?? '', done: l.done, total: l.total, pct, speed }
    } else if (l.msg && ['info', 'warn', 'error', 'event', 'step'].includes(l.kind)) {
      log.value.push(l.msg)
    }
  }
  const run = ferry<T>([...args, '-c', props.config], onLine)
  const entry = { run, key, canceled: false }
  activeRun = entry
  try {
    const r = await run.done
    if (activeRun !== entry) return
    if (!current()) return
    if (entry.canceled || canceling.value) {
      ElMessage.info(cancelToast(key))
      onCancel?.()
      return
    }
    if (!r.ok) {
      error.value = r.error ?? '失败了'
      onFailure?.(r.data)
      return
    }
    return r.data ?? ({} as T)
  } catch (e) {
    if (activeRun !== entry) return
    if (current() && !entry.canceled && !canceling.value) error.value = (e as Error).message
  } finally {
    if (activeRun === entry) {
      activeRun = null
      clearCancelTimer()
      busy.value = ''
      canceling.value = false
      cancelStuck.value = false
      progress.value = undefined
    }
  }
}

async function toggle(on: boolean) {
  review.invalidate()
  const current = captureContext()
  if (!on) {
    try {
      await ElMessageBox.confirm('关掉后服务器上不再定时备份，部署前也不备份。已有的备份文件留着，随时可以再打开。', '关闭数据备份', { type: 'warning', confirmButtonText: '关闭' })
    } catch {
      return
    }
  }
  if (!current()) return
  if (await long(on ? 'on' : 'off', ['backup', props.target, on ? 'on' : 'off'])) {
    ElMessage.success(on ? '数据备份已打开' : '数据备份已关闭')
  }
  if (current()) await reloadAfterChange()
}

async function reloadAfterChange() {
  const current = captureContext()
  const message = error.value
  reads.cancel('backups')
  await load()
  if (current() && message) error.value = [message, error.value].filter(Boolean).join('。')
}

// 手动备份只汇总本次执行。旧积压和队列故障由状态区单独展示。
function showManualResult(result: Status, name: string) {
  const runs = new Map(Object.entries(result.manualRuns ?? {}))
  const items = new Map((result.items ?? []).filter(it => !it.removed).map(it => [it.name, it]))
  const names = name ? [name] : [...new Set([...items.keys(), ...runs.keys()])]
  let uploaded = 0
  let uncertain = 0
  let missing = 0
  for (const key of names) {
    const run = runs.get(key)
    const item = items.get(key)
    if (!run?.ok) missing++
    else if (run.uploadError || (!run.uploaded && item?.upload && !item.changed)) uncertain++
    else if (run.uploaded) uploaded++
  }
  if (!names.length || missing) {
    ElMessage.warning('本次备份结果不完整，请核对备份记录')
    return
  }
  const message = '本地备份已完成' + (uploaded ? '，本次已上传异地 ' + uploaded + ' 份' : '')
  if (uncertain) ElMessage.warning(message + '，本次有 ' + uncertain + ' 份异地结果待核对')
  else ElMessage.success(message)
}

async function runNow(name = '') {
  if (busy.value) return
  const current = captureContext()
  const result = await long<Status>('run:' + name, ['backup', props.target, 'run', ...(name ? [name] : [])])
  if (!current()) return
  if (result) showManualResult(result, name)
  await reloadAfterChange()
}

async function changeBackup(action: 'restore' | 'delete' | 'force', f: BackupSelection) {
  if (busy.value) return
  error.value = ''
  const request = await review.prepare(action, props.target, f, !!props.production, captureContext(), async (message, title) => {
    try {
      await ElMessageBox.confirm(message, title, { type: action === 'restore' ? 'warning' : 'error', confirmButtonText: title })
      return true
    } catch {
      return false
    }
  }, confirmProduction)
  if (!request?.valid()) return
  const key = (action === 'delete' ? 'delete:' : 'restore:') + f.name
  let canceled = false
  if (await long<Status>(key, request.args, (data) => request.failed(data?.restoreFailure), () => { canceled = true })) {
    ElMessage.success(action === 'delete' ? '已删除' : '已恢复')
    await load()
  } else if (canceled && key.startsWith('restore:')) {
    await load()
  }
}

function forceRestore() {
  const failed = retry.value
  if (failed) return changeBackup('force', { name: failed.file, item: failed.item, sha256: failed.sha256 })
}

async function download(f: BFile) {
  review.invalidate()
  const current = captureContext()
  const dir = await pickDir('下载到哪个文件夹')
  if (!dir || !current()) return
  const r = await long<{ file: string }>('download:' + f.name, ['backup', props.target, 'download', f.item, f.name, dir])
  if (r) ElMessage.success(`已下载到 ${r.file}`)
}

async function verifyFile(f?: BFile) {
  const args = f ? ['backup', props.target, 'verify', f.item, f.name] : ['backup', props.target, 'verify']
  const key = f ? 'verify:' + f.name : 'verify:all'
  let partial: Status | undefined
  const result = await long<Status>(key, args, (data) => { partial = data })
  const list = (result ?? partial)?.verified ?? []
  if (!list.length) {
    if (result) ElMessage.info('没有可校验的备份文件')
    return
  }
  const next = new Map(f ? verified.value : [])
  for (const entry of list) next.set(entry.file, entry)
  verified.value = next
  const failed = list.filter((r) => verificationState(r) === 'failed').length
  const missing = list.filter((r) => verificationState(r) === 'readable').length
  const summary = `匹配摘要 ${list.length - failed - missing} 份，仅验证可读性 ${missing} 份，校验失败 ${failed} 份`
  if (failed || !result) ElMessage.error(failed ? summary : `${summary}（校验命令执行异常）`)
  else if (missing) ElMessage.warning(summary)
  else ElMessage.success(summary)
}

async function keepLocal(choice: LocalChoice) {
  const current = captureContext()
  const valid = () => current() && !busy.value && status.value?.localChoices?.some(c => c.token === choice.token)
  const message = `放弃补传 ${props.target} 上的 ${choice.item}/${choice.file}？未确认异地送达。` +
    (choice.missing ? '本地文件不可用，可能没有可恢复的副本。' : '现有文件不会立即删除，今后会按本地保留策略轮换，可能被删除。')
  try {
    await ElMessageBox.confirm(message, '确认放弃这份备份的补传', {
      type: 'warning', confirmButtonText: '移出补传队列', cancelButtonText: '保留原队列',
    })
  } catch { return }
  if (!valid() || (props.production && !await confirmProduction(message, props.target)) || !valid()) return
  if (await long('keep-local', ['backup', props.target, 'keep-local', choice.item, choice.file, '--confirm-local', choice.token, '--yes'])) {
    ElMessage.success('已移出补传队列，未记作异地送达')
  }
  if (current()) await reloadAfterChange()
}

async function retryUploads() {
  const current = captureContext()
  const token = status.value?.retryPolicy
  if (token) {
    const message = (status.value?.policyChanges ?? []).join('。') + '。确认后会将这些旧归档按新策略补传。'
    try {
      await ElMessageBox.confirm(message, '确认变更补传目的地', { type: 'warning', confirmButtonText: '按新策略补传', cancelButtonText: '保留原队列' })
    } catch { return }
    if (!current() || token !== status.value?.retryPolicy) return
    if (props.production && !await confirmProduction(message, props.target)) return
    if (!current() || token !== status.value?.retryPolicy) return
  }
  if (await long<Status>('retry-upload', ['backup', props.target, 'retry-upload', ...(token ? ['--retry-policy', token, '--yes'] : [])], (data) => {
    if (data?.items) status.value = data
  })) {
    ElMessage.success('待补传队列已处理')
    await load()
  }
}

const kindText = (it: Item) => {
  const base =
    {
      mysql: `MySQL ${it.database ?? ''}`,
      postgres: `PostgreSQL ${it.database ?? ''}`,
      redis: 'Redis RDB',
      mongodb: `MongoDB ${it.database || '*'}`,
      sqlite: `SQLite ${it.sqlitePath ?? ''}`,
      paths: (it.paths ?? []).join('、'),
      command: '自己写的命令',
    }[it.kind] ?? it.kind
  return base + (it.container ? `（容器 ${it.container}）` : '')
}
const uploadDesc = (u: NonNullable<Item['upload']>) => {
  const enc = u.recipients?.length ? '公钥加密（取回时在本机解密）' : u.encrypt ? '口令加密' : '不加密'
  const keep = u.appendOnly ? 'Ferry 不清理远端，存储端保护未核验' : `留 ${u.keep} 份`
  return `异地：${enc}，${keep}`
}
const calendar = (c: string) => ({ '*-*-* 03:00:00': '每天 3 点', hourly: '每小时', 'Sun *-*-* 03:00:00': '每周日 3 点' })[c] ?? c
const when = (t?: string) => (t ? new Date(t).toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' }) : '')
function size(n = 0) {
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(2) + ' GB'
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(1) + ' MB'
  if (n >= 1 << 10) return Math.round(n / 1024) + ' KB'
  return n + ' B'
}
const verifyLabel = { matched: '已匹配记录摘要', readable: '仅验证可读性，缺少原摘要', failed: '校验失败' }
function age(t: string) {
  const minutes = Math.max(0, Math.floor((Date.now() - Date.parse(t)) / 60000))
  return minutes < 60 ? `${minutes} 分钟` : `${Math.floor(minutes / 60)} 小时`
}

const example = `backups:
  - name: db
    mysql: { database: shop }      # 数据库在容器里：加 container: 1Panel-mysql-xxxx
    envFile: /etc/shop/db.env      # 密码：MYSQL_PWD=…（PostgreSQL 用 PGPASSWORD=…）
    schedule: daily                # daily | hourly | weekly | systemd 的 OnCalendar
    keep: 7
    beforeDeploy: true             # 部署前先备份一次
    upload:                        # 再加密传一份到对象存储（可以不写）
      s3: { endpoint: https://oss-cn-hangzhou.aliyuncs.com, bucket: shop-backups }
      # envFile 里再写 S3_ACCESS_KEY_ID=…、S3_SECRET_ACCESS_KEY=…、FERRY_BACKUP_PASSWORD=…
  - name: uploads
    paths: [/srv/shop/uploads]`
const bodyEl = ref<HTMLElement>()
const itemsCascade = useCascade(bodyEl, '.items .el-table__body tbody > tr.el-table__row')
const filesCascade = useCascade(bodyEl, '.backup-files-table .el-table__body tbody > tr.el-table__row')
const remoteCascade = useCascade(bodyEl, '.remote-files-table .el-table__body tbody > tr.el-table__row')
watch(
  () => !!status.value && status.value.items.length > 0,
  (ready) => {
    if (!ready) return
    itemsCascade.play()
    filesCascade.play()
  },
  { flush: 'post' },
)
watch(
  () => remoteFiles.value,
  (list) => { if (list?.length) remoteCascade.play() },
  { flush: 'post' },
)
</script>

<template>
  <el-dialog
    v-model="visible"
    :title="`数据备份（${target}）`"
    width="820px"
    append-to-body
    :close-on-click-modal="!busy"
    :close-on-press-escape="!busy"
    :show-close="!busy"
    :before-close="beforeClose"
    @closed="emit('close')"
  >
    <div ref="bodyEl">
    <LoadingBlock v-if="!status && !error" :text="`正在连接 ${target}…`" :rows="4" min-height="200px" />
    <el-alert v-if="error" type="error" :title="error" :closable="false" show-icon class="block">
      <el-button v-if="retry" size="small" type="danger" plain :disabled="!!busy" @click="forceRestore">强制恢复 {{ retry.file }}</el-button>
    </el-alert>
    <template v-if="status">
      <el-alert v-if="status.recoveryPending" type="error" :closable="false" title="上次目录恢复未完成。请暂停相关写入，下次持锁操作会先处理恢复记录。" />
      <el-alert v-if="status.queueError" type="error" :closable="false" :title="status.queueError" />
      <el-alert v-if="status.pendingUploads" type="warning" :closable="false" show-icon class="block" :title="`有 ${status.pendingUploads} 份异地备份未确认送达`">
        <div v-for="change in status.policyChanges" :key="change" class="warn err">策略变更 · {{ change }}</div>
        <div v-for="b in status.backlog?.filter(b => b.count)" :key="b.item">
          {{ b.item }} · {{ b.count }} 份 · 占用 {{ size(b.bytes) }}
          <span v-if="b.oldest"> · 最早 {{ when(b.oldest) }}，已积压 {{ age(b.oldest) }}</span>
          <div v-if="b.missing?.length" class="bad">本地已缺失 {{ b.missing.length }} 份，无法补传：{{ b.missing.join('、') }}</div>
          <div v-if="b.spaceWarning" class="bad">{{ b.spaceWarning }}</div>
        </div>
        <el-button size="small" type="warning" plain :loading="busy === 'retry-upload'" :disabled="!!busy" @click="retryUploads">立即补传</el-button>
        <details v-if="status.localChoices?.length">
          <summary>逐份放弃补传</summary>
          <div class="small">移出后不再补传，现有文件按本地保留策略轮换。</div>
          <div v-for="choice in status.localChoices" :key="choice.token">
            {{ choice.item }}/{{ choice.file }}
            <el-button size="small" type="danger" plain :disabled="!!busy" @click="keepLocal(choice)">
              {{ choice.missing ? '文件不可用，移出队列' : '仅保留本地' }}
            </el-button>
          </div>
        </details>
      </el-alert>
      <template v-if="!status.items.length">
        <p class="muted small">配置里还没写这台服务器要备份什么。在「编辑配置」的表单里点「数据备份 → 新增备份」，或在 ferry.yaml 里加上 backups（MySQL、PostgreSQL、目录、自己写的备份命令），例如：</p>
        <pre class="example">{{ example }}</pre>
      </template>
      <template v-else>
        <div class="state">
          <GlassSwitch :model-value="status.on" :disabled="!!busy" :loading="busy === 'on' || busy === 'off'" active-text="开" inactive-text="关" aria-label="数据备份" @change="(v: boolean) => toggle(v)" />
          <template v-if="status.timerError"><span class="warn err">{{ status.timerError }}</span><el-button :disabled="!!busy" @click="toggle(true)">重试启用</el-button></template>
          <span v-else class="small">{{ status.on ? '开着：服务器上按时备份' : '没开：不定时备份、部署前也不备份（下面的「现在备份」、恢复照样能用）' }}</span>
          <span class="muted small">· 备份文件在服务器的 {{ status.dir }}</span>
        </div>
        <el-table :data="status.items" size="small" class="items">
          <el-table-column label="名字" prop="name" width="96" />
          <el-table-column label="备份什么" min-width="170">
            <template #default="{ row }">{{ kindText(row) }}</template>
          </el-table-column>
          <el-table-column label="什么时候" width="170">
            <template #default="{ row }">
              {{ calendar(row.onCalendar) }}<span v-if="row.beforeDeploy">、部署前</span>
              <div v-if="row.timerError" class="warn err">{{ row.timerError }}</div>
              <div v-if="status.on && row.next" class="small">下次备份 {{ row.next }}</div>
              <div v-if="status.on" class="small">上次按计划成功 {{ row.lastScheduled ? new Date(row.lastScheduled).toLocaleString() : '暂无记录' }}</div>
              <div class="muted">留 {{ row.keep }} 份</div>
              <div v-if="row.upload" class="muted">{{ uploadDesc(row.upload) }}</div>
            </template>
          </el-table-column>
          <el-table-column label="上次" min-width="170">
            <template #default="{ row }">
              <template v-if="row.last">
                <span :class="row.last.ok ? 'ok' : 'bad'">{{ row.last.ok ? '成功' : '失败' }}</span>
                <span class="muted">（{{ row.last.reason }}，{{ when(row.last.time) }}）</span>
                <div v-if="!row.last.ok" class="bad err">{{ row.last.error }}</div>
                <div v-else-if="row.last.uploaded" class="ok err">已传到异地</div>
                <div v-else-if="row.last.uploadError" class="warn err">当次上传异常：{{ row.last.uploadError }}</div>
              </template>
              <span v-else class="muted">还没备份过</span>
              <div v-if="row.upload" class="muted">最近异地成功 {{ when(status.backlog?.find(b => b.item === row.name)?.lastUpload) || '暂无记录' }}</div>
              <div v-if="row.changed" class="warn">配置改过了，打开或部署一次后同步到服务器</div>
              <div v-if="row.removed" class="warn">配置里已经没有了</div>
            </template>
          </el-table-column>
          <el-table-column label="现有" width="90">
            <template #default="{ row }">{{ row.count }} 份<div class="muted">{{ size(row.bytes) }}</div></template>
          </el-table-column>
          <el-table-column width="96">
            <template #default="{ row }">
              <el-button size="small" :loading="busy === 'run:' + row.name" :disabled="!!busy" @click="runNow(row.name)">现在备份</el-button>
            </template>
          </el-table-column>
        </el-table>

        <div class="files-head">
          <h4>备份文件</h4>
          <div class="remote-tools">
            <el-button v-if="files.length" size="small" :loading="busy === 'verify:all'" :disabled="!!busy" @click="verifyFile()">全部校验</el-button>
            <el-checkbox v-if="verified.size" v-model="issuesOnly" size="small">只看异常和缺摘要</el-checkbox>
            <el-select v-model="filter" size="small" clearable placeholder="全部" style="width: 140px">
              <el-option v-for="it in status.items" :key="it.name" :label="it.name" :value="it.name" />
            </el-select>
          </div>
        </div>
        <el-table :data="shown" size="small" max-height="260" class="backup-files-table" :empty-text="issuesOnly ? '没有符合条件的校验结果' : '还没有备份文件'">
          <el-table-column label="文件" min-width="250">
            <template #default="{ row }">
              <div>{{ row.name }}</div>
              <div v-if="row.sha256" class="muted" style="font-size: 11px">sha256: {{ row.sha256.slice(0, 12) }}</div>
              <div v-if="row.state" :class="row.state === 'matched' ? 'ok' : row.state === 'failed' ? 'bad' : 'warn'">
                {{ row.verifyText }} {{ row.verification.error }}
              </div>
            </template>
          </el-table-column>
          <el-table-column label="大小" width="90">
            <template #default="{ row }">{{ size(row.size) }}</template>
          </el-table-column>
          <el-table-column label="时间" width="110">
            <template #default="{ row }">{{ when(row.time) }}</template>
          </el-table-column>
          <el-table-column width="225">
            <template #default="{ row }">
              <el-button link type="success" size="small" :loading="busy === 'verify:' + row.name" :disabled="!!busy" @click="verifyFile(row)">校验</el-button>
              <el-button link type="primary" size="small" :loading="busy === 'download:' + row.name" :disabled="!!busy" @click="download(row)">下载</el-button>
              <el-button link type="warning" size="small" :loading="busy === 'restore:' + row.name" :disabled="!!busy" @click="changeBackup('restore', row)">恢复</el-button>
              <el-button link type="danger" size="small" :loading="busy === 'delete:' + row.name" :disabled="!!busy" @click="changeBackup('delete', { ...row, sha256: row.verification?.actualSha || row.sha256 })">删除</el-button>
            </template>
          </el-table-column>
        </el-table>

        <template v-if="uploadItems.length">
          <div class="files-head">
            <h4>异地的备份</h4>
            <div class="remote-tools">
              <el-select v-model="remoteItem" size="small" placeholder="选一项" style="width: 140px" @change="remoteFiles = undefined">
                <el-option v-for="it in uploadItems" :key="it.name" :label="it.name" :value="it.name" />
              </el-select>
              <el-button size="small" :loading="remoteLoading" :disabled="!!busy" @click="listRemote">列出</el-button>
            </div>
          </div>
          <p class="muted small">服务器坏了、数据丢了时，在新服务器上配好同样的 ferry.yaml 和 envFile（访问密钥、加密密码；使用 age 公钥加密时需在本机提供环境变量 FERRY_BACKUP_AGE_IDENTITY），在这里把异地的一份取回服务器，再在「备份文件」里恢复。</p>
          <el-alert v-if="remoteError" type="error" :title="remoteError" :closable="false" show-icon class="block" />
          <el-table v-if="remoteFiles" :data="remoteFiles" size="small" max-height="220" class="remote-files-table" empty-text="异地还没有备份">
            <el-table-column label="文件" prop="name" min-width="250" />
            <el-table-column label="大小" width="90">
              <template #default="{ row }">{{ size(row.size) }}</template>
            </el-table-column>
            <el-table-column label="时间" width="110">
              <template #default="{ row }">{{ when(row.time) }}</template>
            </el-table-column>
            <el-table-column width="130">
              <template #default="{ row }">
                <span v-if="row.local" class="muted">服务器上也有</span>
                <el-button v-else link type="primary" size="small" :loading="busy === 'fetch:' + row.name" :disabled="!!busy" @click="fetchRemote(row)">取回服务器</el-button>
              </template>
            </el-table-column>
          </el-table>
        </template>
      </template>
      <div v-if="progress" class="block">
        <el-progress :percentage="progress.total > 0 ? progress.pct : 100" :indeterminate="progress.total <= 0" />
        <div class="muted small">
          <template v-if="progress.label">{{ progress.label }} · </template>{{ size(progress.done) }}<template v-if="progress.total > 0"> / {{ size(progress.total) }}</template><template v-if="progress.speed"> · {{ size(Math.round(progress.speed)) }}/s</template>
        </div>
      </div>
      <pre v-if="log.length" class="log">{{ log.join('\n') }}</pre>
    </template>
    </div>
    <template #footer>
      <div class="dialog-footer">
        <span v-if="busy" class="footer-hint" :class="cancelStuck ? 'warn' : 'muted'">
          {{ cancelStuck ? '远端进程尚未响应取消' : '操作进行中，关闭前请等待完成或点击取消' }}
        </span>
        <div class="footer-actions">
          <template v-if="busy">
            <template v-if="cancelStuck">
              <el-button type="warning" plain @click="cancelLong(true)">重试取消</el-button>
              <el-button type="danger" plain @click="forceCloseDialog">强制关闭弹窗</el-button>
            </template>
            <el-button v-else type="warning" plain :loading="canceling" :disabled="canceling" @click="cancelLong()">{{ canceling ? '正在取消…' : '取消当前操作' }}</el-button>
          </template>
          <el-button :disabled="!!busy" @click="load">刷新</el-button>
          <el-button v-if="status?.items.length" type="primary" :loading="busy === 'run:'" :disabled="!!busy" @click="runNow()">全部现在备份</el-button>
        </div>
      </div>
    </template>
  </el-dialog>
</template>

<style scoped>
.state {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  margin-bottom: 10px;
}
.files-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin: 14px 0 6px;
}
.files-head h4 {
  margin: 0;
}
.remote-tools {
  display: flex;
  gap: 8px;
}
.example,
.log {
  background: var(--el-fill-color-light);
  padding: 8px 10px;
  border-radius: 6px;
  font-size: 12px;
  white-space: pre-wrap;
  max-height: 200px;
  overflow: auto;
}
.ok {
  color: var(--el-color-success);
}
.bad {
  color: var(--el-color-danger);
}
.warn {
  color: var(--el-color-warning);
}
.err {
  font-size: 12px;
  word-break: break-all;
}
.muted {
  color: var(--el-text-color-secondary);
}
.small {
  font-size: 13px;
}
.block {
  margin: 8px 0;
}
.dialog-footer {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 12px;
  flex-wrap: wrap;
}
.footer-hint {
  margin-right: auto;
  font-size: 12px;
}
.footer-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
</style>
