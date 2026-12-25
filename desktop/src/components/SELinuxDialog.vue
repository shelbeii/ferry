<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { CopyDocument, Refresh } from '@element-plus/icons-vue'
import { ferry, FerryError, type Inspect, type Running, type SELinuxBlock, type SELinuxStatus } from '../ferry'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { askPkgChanges, secretRequest, trustRequest, type SELinuxRequest } from '../state'
import {
  defaultSELinuxAction,
  hasSELinuxFix,
  selinuxCauseTitle,
  selinuxCommandArgs,
  selinuxFixLines,
  selinuxSummary,
  type SELinuxActionKind,
} from '../selinux'

const props = defineProps<{
  request?: SELinuxRequest
  config: string
  target: string
  block?: SELinuxBlock
  status?: SELinuxStatus
  retry?: () => void
  editRetry?: () => void
}>()
const emit = defineEmits<{
  close: []
  updated: [SELinuxStatus, SELinuxRequest | undefined]
  retry: [SELinuxRequest | undefined]
  editRetry: [SELinuxRequest | undefined]
}>()

const capturedRequest = props.request

const visible = ref(true)
let disposed = false
const reads = useReadRequests()
let activeRun: Running<SELinuxStatus> | null = null
const liveStatus = ref<SELinuxStatus | undefined>(props.status ?? props.block?.status)
const loading = ref(false)
const loadError = ref('')
const submitting = ref(false)
const canceling = ref(false)
const submitProgress = ref('')
const submitError = ref('')
const isProduction = ref(false)
const metaReady = ref(false)
const confirmName = ref('')
const persist = ref(true)
const avcOpen = ref(false)
const userPicked = ref(false)
const action = ref<SELinuxActionKind>(defaultSELinuxAction(props.block, props.status ?? props.block?.status))

const statusView = computed(() => selinuxSummary(liveStatus.value))
const fixLines = computed(() => selinuxFixLines(props.block?.fix))
const runtime = computed(() => liveStatus.value?.runtime ?? props.block?.status?.runtime ?? '')

const canPermissive = computed(() => runtime.value === 'Enforcing' || (!runtime.value && !!props.block))
const canApplyFix = computed(() => hasSELinuxFix(props.block?.fix) && runtime.value === 'Enforcing')
const canSyncConfig = computed(() => Boolean(liveStatus.value?.mismatch) && !props.block)
const canEnforcing = computed(() => !props.block && runtime.value === 'Permissive')
const canPersist = computed(() => !liveStatus.value || Boolean(liveStatus.value.configPath))

const availableActions = computed<SELinuxActionKind[]>(() => {
  const list: SELinuxActionKind[] = []
  if (canPermissive.value) list.push('permissive')
  if (canApplyFix.value) list.push('apply-fix')
  if (canSyncConfig.value) list.push('sync-config')
  if (canEnforcing.value) list.push('enforcing')
  return list
})

const avcs = computed<string[]>(() => {
  if (props.block?.avcSamples?.length) return props.block.avcSamples
  return liveStatus.value?.recentAvcs ?? []
})

const alreadyClearForRetry = computed(
  () => !!props.block && !availableActions.value.length && (runtime.value === 'Permissive' || runtime.value === 'Disabled'),
)

const needsProdConfirm = computed(() => isProduction.value && availableActions.value.length > 0)
const canSubmit = computed(
  () =>
    metaReady.value &&
    !submitting.value &&
    (!loading.value || Boolean(liveStatus.value)) &&
    availableActions.value.includes(action.value) &&
    (!needsProdConfirm.value || confirmName.value.trim() === props.target),
)

function pickAction(next: SELinuxActionKind) {
  userPicked.value = true
  action.value = next
  submitError.value = ''
}

function syncDefaultAction() {
  if (availableActions.value.length === 0) return
  if (userPicked.value && availableActions.value.includes(action.value)) return
  const preferred = defaultSELinuxAction(props.block, liveStatus.value)
  action.value = availableActions.value.includes(preferred) ? preferred : availableActions.value[0]
}

async function loadStatus() {
  if (disposed || !props.config || !props.target) return
  loading.value = true
  loadError.value = ''
  try {
    const st = await reads.run('status', (signal) =>
      readCall<SELinuxStatus>(['selinux', 'status', props.target, '--avc', '-c', props.config], signal),
    )
    if (disposed) return
    liveStatus.value = st
    if (!st.configPath) persist.value = false
    syncDefaultAction()
  } catch (e) {
    if (disposed || e instanceof ReadCanceled) return
    const err = e as FerryError
    if (err instanceof FerryError && err.unknownHost) {
      trustRequest.value = { target: props.target, config: props.config, retry: () => { if (!disposed) void loadStatus() } }
    } else if (err instanceof FerryError && err.needSecret && err.detail) {
      secretRequest.value = { detail: err.detail, config: props.config, retry: () => { if (!disposed) void loadStatus() } }
    } else {
      loadError.value = err.message
    }
  } finally {
    if (!disposed) loading.value = false
  }
}

async function loadTargetMeta() {
  if (!props.config || !props.target) {
    metaReady.value = true
    return
  }
  try {
    const info = await reads.run('meta', (signal) => readCall<Inspect>(['inspect', '-c', props.config], signal))
    if (disposed) return
    isProduction.value = Boolean(info.targets?.find((t) => t.name === props.target)?.production)
  } catch (e) {
    if (disposed || e instanceof ReadCanceled) return
    // 独立 SSH 连接（connections.yaml）或无法解析 inspect 时按非生产处理
    isProduction.value = false
  } finally {
    if (!disposed) metaReady.value = true
  }
}

onMounted(() => {
  syncDefaultAction()
  void loadTargetMeta()
  void loadStatus()
})
onBeforeUnmount(() => {
  disposed = true
  reads.cancelAll()
  if (activeRun) {
    const run = activeRun
    activeRun = null
    void run.kill()
  }
})

async function copyAVCs() {
  try {
    await navigator.clipboard.writeText(avcs.value.join('\n'))
    ElMessage.success('已复制 AVC 拒绝日志')
  } catch {
    ElMessage.error('复制失败，请手动选中复制')
  }
}

function successSummary(act: SELinuxActionKind, st: SELinuxStatus): string {
  const bak = st.backupPath ? `（原配置已备份至 ${st.backupPath}）` : ''
  switch (act) {
    case 'permissive':
      return persist.value
        ? `已将 ${props.target} 的 SELinux 切换为 Permissive 并持久化${bak}`
        : `已将 ${props.target} 的 SELinux 临时切换为 Permissive`
    case 'enforcing':
      return persist.value
        ? `已将 ${props.target} 的 SELinux 切换为 Enforcing 并持久化${bak}`
        : `已将 ${props.target} 的 SELinux 临时切换为 Enforcing`
    case 'sync-config':
      return `已将 ${props.target} 的 ${st.configPath || '/etc/selinux/config'} 同步为 ${st.config}${bak}`
    case 'apply-fix':
      return `已为 ${props.target} 补齐 SELinux 标签/策略规则`
  }
}

async function cancelExecute() {
  if (!activeRun || canceling.value) return
  canceling.value = true
  submitProgress.value = '正在取消…'
  try {
    await activeRun.kill()
  } catch {
    // 进程可能已自然结束
  }
}

async function execute(allowChanges = false) {
  if (disposed || !visible.value || !canSubmit.value) return
  submitting.value = true
  canceling.value = false
  submitProgress.value = '正在连接服务器执行 SELinux 调整…'
  submitError.value = ''
  const chosen = action.value
  let run: Running<SELinuxStatus> | null = null
  try {
    const args = selinuxCommandArgs(chosen, props.target, props.config, {
      persist: canPersist.value && persist.value,
      fix: props.block?.fix,
      allowChanges,
      yes: isProduction.value,
    })
    run = ferry<SELinuxStatus>(args, (line) => {
      if (disposed || !visible.value || canceling.value) return
      if ((line.kind === 'step' || line.kind === 'info' || line.kind === 'warn') && line.msg) {
        submitProgress.value = line.msg
      }
    })
    activeRun = run
    const r = await run.done
    if (activeRun === run) activeRun = null
    if (disposed || !visible.value) return
    if (!r.ok) {
      throw new FerryError(r.error || '执行 SELinux 操作失败', r.detail)
    }
    const st = r.data as SELinuxStatus
    liveStatus.value = st
    confirmName.value = ''
    emit('updated', st, capturedRequest)
    ElMessage.success(successSummary(chosen, st))
    visible.value = false
    if (props.retry) emit('retry', capturedRequest)
  } catch (e) {
    if (activeRun === run) activeRun = null
    if (disposed || !visible.value) return
    if (canceling.value) {
      submitError.value = '已取消 SELinux 操作（若服务器侧正在安装工具或写规则，建议稍后点击「刷新状态」确认当前状态）'
      return
    }
    const err = e as FerryError
    if (err instanceof FerryError && err.detail?.kind === 'pkg-changes' && !allowChanges) {
      submitting.value = false
      const yes = await askPkgChanges(err.detail)
      if (!disposed && visible.value && yes) await execute(true)
      return
    }
    if (err instanceof FerryError && err.unknownHost) {
      trustRequest.value = { target: props.target, config: props.config, retry: () => { if (!disposed && visible.value) void execute(allowChanges) } }
      return
    }
    if (err instanceof FerryError && err.needSecret && err.detail) {
      secretRequest.value = { detail: err.detail, config: props.config, retry: () => { if (!disposed && visible.value) void execute(allowChanges) } }
      return
    }
    submitError.value = err.message
  } finally {
    if (activeRun === run) activeRun = null
    if (!disposed) {
      submitting.value = false
      canceling.value = false
      submitProgress.value = ''
    }
  }
}

function retryDirect() {
  if (disposed || !visible.value) return
  visible.value = false
  emit('retry', capturedRequest)
}

function goEditRetry() {
  if (disposed || !visible.value) return
  visible.value = false
  emit('editRetry', capturedRequest)
}

const dialogTitle = computed(() => (props.block ? `SELinux 拦截了本次操作 · ${props.target}` : `管理 SELinux · ${props.target}`))

const primaryButtonText = computed(() => {
  if (props.retry) {
    if (action.value === 'permissive') return '切换 Permissive 并重试原任务'
    if (action.value === 'apply-fix') return '补齐策略并重试原任务'
    if (action.value === 'sync-config') return '同步配置并重试原任务'
  }
  if (action.value === 'permissive') return persist.value ? '切换为 Permissive（持久化）' : '临时切换为 Permissive'
  if (action.value === 'apply-fix') return '立即应用 SELinux 策略'
  if (action.value === 'sync-config') return '立即同步 /etc/selinux/config'
  return persist.value ? '切换为 Enforcing（持久化）' : '临时切换为 Enforcing'
})
</script>

<template>
  <el-dialog v-model="visible" :title="dialogTitle" width="min(720px, 94vw)" append-to-body :before-close="(done: () => void) => { if (!submitting) done() }" :close-on-click-modal="!submitting" :close-on-press-escape="!submitting" @closed="emit('close')">
    <div class="se-body">
      <el-alert v-if="block" type="error" :closable="false" show-icon class="se-alert">
        <template #title>{{ selinuxCauseTitle(block.cause) }}</template>
        <div class="se-summary">{{ block.summary }}</div>
        <div v-if="block.subject || block.unit || block.dir" class="se-meta mono small">
          <span v-if="block.subject">对象：{{ block.subject }}</span>
          <span v-if="block.unit">服务：{{ block.unit }}</span>
          <span v-if="block.dir">目录：{{ block.dir }}</span>
        </div>
      </el-alert>

      <div class="se-status" v-loading="loading">
        <div class="se-status-head">
          <span class="se-status-title">当前服务器 SELinux 状态</span>
          <el-tag :type="statusView.tagType" size="small">{{ statusView.label }}</el-tag>
          <span v-if="liveStatus?.os" class="muted small">{{ liveStatus.os }}</span>
        </div>
        <div v-if="liveStatus" class="se-status-grid small">
          <div>
            <span class="muted">当前运行态：</span>
            <b class="mono">{{ liveStatus.runtime || '未启用' }}</b>
          </div>
          <div>
            <span class="muted">重启配置：</span>
            <b class="mono">{{ liveStatus.config || '—' }}</b>
            <span v-if="liveStatus.configPath" class="muted mono">（{{ liveStatus.configPath }}）</span>
          </div>
          <div>
            <span class="muted">内核 LSM：</span>
            <b>{{ liveStatus.lsmActive ? '已激活' : '未激活' }}</b>
          </div>
          <div>
            <span class="muted">semanage 工具：</span>
            <b>{{ liveStatus.hasSemanage ? '已安装' : '未安装（精细修标签时需安装）' }}</b>
          </div>
        </div>
        <el-alert
          v-if="statusView.mismatchText"
          :type="liveStatus?.mismatchKind === 'reboot-enforcing' ? 'error' : 'warning'"
          :closable="false"
          show-icon
          class="se-sub-alert"
          :title="statusView.mismatchText"
        />
        <div v-if="liveStatus?.strictInit && runtime === 'Enforcing'" class="muted small se-note">
          提示：当前系统（如 openEuler）的 systemd（init_t）策略较严，单补单条标签后运行期仍可能触发其他 AVC 拦截，常规部署服务器推荐使用「切换为 Permissive（持久化）」。
        </div>
      </div>

      <el-alert v-if="loadError" type="warning" :closable="false" show-icon :title="`读取实时 SELinux 状态失败：${loadError}`" />

      <el-alert
        v-if="alreadyClearForRetry"
        type="success"
        :closable="false"
        show-icon
        :title="`服务器当前 SELinux 已为 ${runtime}（且无重启错配），无需再调整策略，可直接重试原任务。`"
      />

      <div v-if="availableActions.length" class="se-actions">
        <div class="se-section-label">选择处理方案</div>

        <label
          v-if="canPermissive"
          class="se-option"
          :class="{ active: action === 'permissive' }"
          @click="pickAction('permissive')"
        >
          <el-radio :model-value="action" value="permissive" @change="pickAction('permissive')">
            <span class="se-opt-title">
              切换为 Permissive（仅记录审计日志，不再拦截操作）
              <el-tag v-if="defaultSELinuxAction(block, liveStatus) === 'permissive'" size="small" type="success" class="ml">推荐</el-tag>
            </span>
          </el-radio>
          <div class="se-opt-desc muted small">
            立即执行 <span class="mono">setenforce 0</span> 解除当前拦截；开启持久化后同步备份并更新 <span class="mono">{{ liveStatus?.configPath || '/etc/selinux/config' }}</span> 为 <span class="mono">SELINUX=permissive</span>，避免服务器重启后恢复拦截导致服务自启失败。
          </div>
          <div v-if="action === 'permissive'" class="se-opt-extra" @click.stop>
            <el-checkbox v-model="persist" :disabled="!canPersist">
              {{ canPersist ? '同时持久化写入 /etc/selinux/config（推荐，重启后保持生效）' : '未检测到 /etc/selinux/config，仅可临时切换' }}
            </el-checkbox>
          </div>
        </label>

        <label
          v-if="canApplyFix"
          class="se-option"
          :class="{ active: action === 'apply-fix' }"
          @click="pickAction('apply-fix')"
        >
          <el-radio :model-value="action" value="apply-fix" @change="pickAction('apply-fix')">
            <span class="se-opt-title">
              保持 Enforcing，仅补齐本次缺失的 SELinux 策略
              <el-tag v-if="defaultSELinuxAction(block, liveStatus) === 'apply-fix'" size="small" type="success" class="ml">推荐</el-tag>
            </span>
          </el-radio>
          <div class="se-opt-desc muted small">
            不改变服务器全局 SELinux 模式，只为本次受阻的程序/环境文件/目录/端口写入持久化规则并执行 <span class="mono">restorecon</span>：
          </div>
          <ul class="se-fix-list mono small">
            <li v-for="line in fixLines" :key="line">{{ line }}</li>
          </ul>
          <div v-if="liveStatus && !liveStatus.hasSemanage" class="muted small se-opt-extra">
            服务器尚未安装 <span class="mono">semanage</span>，应用时会自动尝试安装（如会改动系统已装包，会先弹窗征得同意）。
          </div>
        </label>

        <label
          v-if="canSyncConfig"
          class="se-option"
          :class="{ active: action === 'sync-config' }"
          @click="pickAction('sync-config')"
        >
          <el-radio :model-value="action" value="sync-config" @change="pickAction('sync-config')">
            <span class="se-opt-title">
              仅同步 <span class="mono">/etc/selinux/config</span> 与当前运行态（{{ liveStatus?.runtime }}）对齐
              <el-tag v-if="defaultSELinuxAction(block, liveStatus) === 'sync-config'" size="small" type="success" class="ml">推荐</el-tag>
            </span>
          </el-radio>
          <div class="se-opt-desc muted small">
            不调用 <span class="mono">setenforce</span>、不影响线上正在运行的进程，只备份原文件并将 <span class="mono">SELINUX=</span> 同步为当前运行态，彻底消除重启错配隐患。
          </div>
        </label>

        <label
          v-if="canEnforcing"
          class="se-option"
          :class="{ active: action === 'enforcing' }"
          @click="pickAction('enforcing')"
        >
          <el-radio :model-value="action" value="enforcing" @change="pickAction('enforcing')">
            <span class="se-opt-title">切换为 Enforcing（重新开启强制拦截）</span>
          </el-radio>
          <div class="se-opt-desc muted small">
            立即执行 <span class="mono">setenforce 1</span>。切换前建议先展开下方近期 AVC 日志确认无未放行的服务访问，以免服务重启或运行被拒。
          </div>
          <div v-if="action === 'enforcing'" class="se-opt-extra" @click.stop>
            <el-checkbox v-model="persist" :disabled="!canPersist">
              {{ canPersist ? '同时持久化写入 /etc/selinux/config' : '未检测到 /etc/selinux/config，仅可临时切换' }}
            </el-checkbox>
          </div>
        </label>
      </div>

      <div v-else-if="!alreadyClearForRetry && !loading && liveStatus" class="muted small">
        <template v-if="liveStatus.runtime === 'Disabled'">
          当前服务器 SELinux 为 Disabled（内核未启用），不会拦截 Ferry 操作，也无法在不改内核启动参数的情况下热切换为 Enforcing。
        </template>
        <template v-else-if="!statusView.present">
          该服务器未启用或未安装 SELinux，无需处理。
        </template>
      </div>

      <div v-if="needsProdConfirm" class="se-prod">
        <el-alert type="warning" :closable="false" show-icon>
          <template #title>生产保护：<b>{{ target }}</b> 已标记为生产服务器</template>
          <div class="small">调整 SELinux 模式或策略会写入服务器审计日志（类别：调整 SELinux）。请输入目标名 <b class="mono">{{ target }}</b> 以确认执行：</div>
          <el-input v-model="confirmName" size="small" class="mono se-prod-input" :placeholder="`输入 ${target} 确认`" />
        </el-alert>
      </div>

      <div v-if="avcs.length" class="se-avc">
        <div class="se-avc-head">
          <el-button link type="primary" size="small" @click="avcOpen = !avcOpen">
            {{ avcOpen ? '收起' : '查看' }}近期 SELinux 拒绝日志（AVC · {{ avcs.length }} 条）
          </el-button>
          <el-button v-if="avcOpen" link size="small" :icon="CopyDocument" @click="copyAVCs">复制日志</el-button>
        </div>
        <pre v-if="avcOpen" class="mono se-avc-pre">{{ avcs.join('\n') }}</pre>
      </div>

      <el-alert v-if="submitting && submitProgress" type="info" :closable="false" show-icon :title="submitProgress" />

      <el-alert v-if="submitError" type="error" :closable="false" show-icon :title="submitError" />
    </div>

    <template #footer>
      <div class="se-footer">
        <el-button :icon="Refresh" :loading="loading" :disabled="submitting" @click="loadStatus">刷新状态</el-button>
        <el-button v-if="editRetry" :disabled="submitting" @click="goEditRetry">修改配置并重装</el-button>
        <span class="se-spacer" />
        <el-button v-if="submitting" type="warning" plain :loading="canceling" @click="cancelExecute">取消</el-button>
        <el-button v-else @click="visible = false">关闭</el-button>
        <el-button v-if="alreadyClearForRetry && retry" type="primary" @click="retryDirect">直接重试原任务</el-button>
        <el-button v-else-if="availableActions.length" type="primary" :loading="submitting" :disabled="!canSubmit" @click="execute()">
          {{ primaryButtonText }}
        </el-button>
      </div>
    </template>
  </el-dialog>
</template>

<style scoped>
.se-body {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.se-alert :deep(.el-alert__title) {
  font-weight: 600;
}
.se-summary {
  margin-top: 4px;
  line-height: 1.6;
  white-space: pre-wrap;
}
.se-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 14px;
  margin-top: 6px;
  color: var(--el-text-color-secondary);
}
.se-status {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  padding: 12px 14px;
  background: var(--el-fill-color-lighter);
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.se-status-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}
.se-status-title {
  font-weight: 600;
  font-size: 13px;
}
.se-status-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 6px 16px;
}
@media (max-width: 600px) {
  .se-status-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
.se-sub-alert {
  margin-top: 2px;
}
.se-note {
  line-height: 1.6;
}
.se-actions {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.se-section-label {
  font-size: 13px;
  font-weight: 600;
}
.se-option {
  display: block;
  border: 1px solid var(--el-border-color-light);
  border-radius: 8px;
  padding: 10px 12px;
  cursor: pointer;
  transition: border-color 0.15s, background-color 0.15s;
}
.se-option:hover {
  border-color: var(--el-color-primary-light-5);
}
.se-option.active {
  border-color: var(--el-color-primary);
  background: var(--el-color-primary-light-9);
}
.se-opt-title {
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.se-opt-desc {
  margin: 4px 0 0 22px;
  line-height: 1.6;
}
.se-opt-extra {
  margin: 6px 0 0 22px;
}
.se-fix-list {
  margin: 6px 0 0 38px;
  padding: 0;
  line-height: 1.65;
  color: var(--el-text-color-regular);
}
.se-prod-input {
  margin-top: 8px;
  max-width: 260px;
}
.se-avc {
  border-top: 1px solid var(--el-border-color-lighter);
  padding-top: 8px;
}
.se-avc-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.se-avc-pre {
  margin: 6px 0 0;
  padding: 10px 12px;
  border-radius: 6px;
  background: #0f172a;
  color: #e2e8f0;
  font-size: 11.5px;
  line-height: 1.55;
  max-height: 180px;
  overflow: auto;
  white-space: pre-wrap;
  word-break: break-all;
}
.se-footer {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
}
.se-spacer {
  flex: 1;
}
.small {
  font-size: 12px;
}
.ml {
  margin-left: 6px;
}
</style>
