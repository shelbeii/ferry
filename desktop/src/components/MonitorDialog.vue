<script setup lang="ts">
// 服务器告警（ferry monitor）：服务器上每隔几分钟检查一次，有问题时发到设置 → 通知里的地方。可以随时打开、关闭。
import { computed, onMounted, reactive, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { call, NOTIFY_KINDS, type MonitorEvent } from '../ferry'
import { appSettings, settingsRequest } from '../state'
import LoadingBlock from './LoadingBlock.vue'
import GlassToggle from './glass/GlassToggle.vue'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { useInteractionScope } from '../interactionScope'

const props = defineProps<{ config: string; target: string }>()
const emit = defineEmits<{ close: [] }>()
const visible = ref(true)
const captureContext = useInteractionScope(() => [props.config, props.target, visible.value])
const reads = useReadRequests()

interface Problem {
  key: string
  level: 'bad' | 'warn'
  text: string
  since?: string
}
interface Status {
  timerError?: string
  next?: string
  on: boolean
  intervalMin?: number
  diskPct?: number
  inodePct?: number
  certDays?: number
  memPct?: number
  loadX?: number
  pingUrl?: string
  pingError?: string
  channels?: string[]
  lastRun?: string
  silencedUntil?: string
  silenceReason?: string
  pendingCount?: number
  problems: Problem[]
  recentEvents?: MonitorEvent[]
  sent?: Record<string, string>
}

const status = ref<Status>()
const error = ref('')
const busy = ref('')
const checked = ref<Problem[]>()
const silenceReason = ref('')
const form = reactive({ channels: [] as string[], interval: 5, disk: 90, inode: 90, certDays: 14, mem: 90, load: 2, ping: '' })
const channels = computed(() => (appSettings.value?.notify?.channels ?? []).filter((c) => !c.off))

function setChannel(id: string, enabled: boolean) {
  form.channels = enabled ? [...new Set([...form.channels, id])] : form.channels.filter((c) => c !== id)
}

function deliveredChannels(ev: MonitorEvent): string[] {
  if (!ev.channels) return []
  return Object.entries(ev.channels).filter(([, err]) => !err).map(([name]) => name)
}

async function run<T>(action: string, extra: string[] = []): Promise<T | undefined> {
  if (busy.value) return
  const current = captureContext()
  busy.value = action
  error.value = ''
  try {
    const args = ['monitor', props.target, action, ...extra, '-c', props.config]
    const result =
      action === 'status' || action === 'check'
        ? await reads.run(action, (s) => readCall<T>(args, s))
        : await call<T>(args)
    return current() ? result : undefined
  } catch (e) {
    if (current() && !(e instanceof ReadCanceled)) error.value = (e as Error).message
  } finally {
    busy.value = ''
  }
}

async function load(restoreForm = true) {
  const s = await run<Status>('status')
  if (!s) return
  status.value = s
  if (!restoreForm) return
  if (s.on) {
    form.interval = s.intervalMin ?? 5
    form.disk = s.diskPct ?? 90
    form.inode = s.inodePct ?? 90
    form.certDays = s.certDays ?? 14
    form.mem = s.memPct ?? 90
    form.load = s.loadX ?? 2
    form.ping = s.pingUrl ?? ''
    form.channels = channels.value.filter((c) => s.channels?.includes(c.name)).map((c) => c.id)
  } else {
    form.channels = channels.value.map((c) => c.id)
  }
}
onMounted(() => load())

async function refreshAfterToggle(success: boolean) {
  const current = captureContext()
  const message = error.value
  await load(success)
  if (current() && message) error.value = [message, error.value].filter(Boolean).join('。')
}

async function turnOn() {
  if (!form.channels.length) {
    ElMessage.warning('选一个告警发到的地方')
    return
  }
  const ping = form.ping.trim()
  if (ping && !/^https?:\/\/\S+$/.test(ping)) {
    ElMessage.warning('心跳地址要以 http:// 或 https:// 开头')
    return
  }
  const current = captureContext()
  const s = await run<Status>('on', ['--notify', form.channels.join(','), '--interval', String(form.interval), '--disk', String(form.disk), '--inode', String(form.inode), '--cert-days', String(form.certDays),
    '--mem', String(form.mem), '--load', String(form.load), '--ping', ping])
  if (!current()) return
  if (s) ElMessage.success(status.value?.on ? '设置已保存' : '告警已打开')
  await refreshAfterToggle(!!s)
}

async function turnOff() {
  const current = captureContext()
  const result = await run('off')
  if (!current()) return
  if (result) ElMessage.success('告警已关闭')
  await refreshAfterToggle(!!result)
}

async function checkNow() {
  const s = await run<Status>('check')
  if (s) checked.value = s.problems
}

async function silence(dur: string) {
  const extra = [dur]
  if (silenceReason.value.trim()) extra.push('--reason', silenceReason.value.trim())
  const s = await run<Status>('silence', extra)
  if (s) {
    ElMessage.success(`已开启维护静默（${dur}）`)
    silenceReason.value = ''
    await load()
  }
}

async function unsilence() {
  if (await run<Status>('unsilence')) {
    ElMessage.success('已解除维护静默')
    await load()
  }
}

async function test() {
  const s = await run<Status>('test')
  if (!s) return
  const bad = Object.entries(s.sent ?? {}).filter(([, e]) => e)
  if (bad.length) ElMessage.error(bad.map(([n, e]) => `${n}：${e}`).join('；'))
  else ElMessage.success('测试告警已发出，去群里看看')
}

const when = (t?: string) => (t ? new Date(t).toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' }) : '')
</script>

<template>
  <el-dialog v-model="visible" :title="`服务器告警（${target}）`" width="600px" append-to-body @closed="emit('close')">
    <LoadingBlock v-if="!status && !error" :text="`正在连接 ${target}…`" :rows="4" min-height="200px" />
    <el-alert v-if="error" type="error" :title="error" :closable="false" show-icon class="block" />
    <template v-if="status">
      <p class="muted small">
        服务器上的 Ferry 每隔几分钟检查一次：应用停了或反复重启、应用在运行但健康检查不通（假死）、不是部署引起的重启、
        内存快用完、负载太高、内存不够系统杀了进程、磁盘快满、HTTPS 证书快到期、防火墙被关、新出现对外开放的端口。
        问题出现时、恢复时各发一次通知；这台电脑不用开着。
      </p>
      <div class="state">
        <el-tag :type="status.timerError ? 'danger' : status.on ? 'success' : 'info'" effect="plain">{{ status.timerError || (status.on ? '开着' : '没开') }}</el-tag>
        <span v-if="status.on" class="muted small">每 {{ status.intervalMin }} 分钟检查一次，发到 {{ status.channels?.join('、') }}</span>
        <span v-if="status.lastRun" class="muted small">· 上次检查 {{ when(status.lastRun) }}</span>
        <span v-if="status.on && status.next" class="muted small">· 下次检查 {{ status.next }}</span>
      </div>
      <el-alert v-if="status.on && status.pingError" type="warning" :closable="false" show-icon class="block" :title="`上次心跳没发出去：${status.pingError}`" />
      <el-alert
        v-if="status.on && status.silencedUntil"
        type="info"
        :closable="false"
        show-icon
        class="block"
        :title="`维护静默中：至 ${when(status.silencedUntil)}${status.silenceReason ? '（' + status.silenceReason + '）' : ''}，期间仍采集指标但不外发群告警`"
      >
        <el-button size="small" link type="primary" :loading="busy === 'unsilence'" @click="unsilence">立即解除静默</el-button>
      </el-alert>
      <div v-if="status.on && !status.silencedUntil" class="silence-bar">
        <span class="muted small">维护静默：</span>
        <el-input v-model="silenceReason" size="small" placeholder="可选原因（如：升级内核）" style="width: 180px" />
        <el-button size="small" plain :loading="busy === 'silence'" @click="silence('30m')">静默 30 分钟</el-button>
        <el-button size="small" plain :loading="busy === 'silence'" @click="silence('2h')">静默 2 小时</el-button>
      </div>
      <div v-if="status.on" class="problems">
        <div v-if="status.pendingCount" class="warn small">有 {{ status.pendingCount }} 条通知未全部送达，失败渠道将在 24 小时内按退避间隔补发</div>
        <div v-if="!status.problems.length" class="ok small">现在没有问题</div>
        <div v-for="p in status.problems" :key="p.key" class="small" :class="p.level">{{ p.text }}<span class="muted">（{{ when(p.since) }} 起）</span></div>
      </div>
      <details v-if="status.recentEvents?.length" class="events-box">
        <summary class="small muted">最近告警历史（{{ status.recentEvents.length }} 条）</summary>
        <div class="events-list">
          <div v-for="(ev, i) in status.recentEvents" :key="i" class="event-row small">
            <span class="muted event-time">{{ when(ev.time) }}</span>
            <el-tag
              class="event-tag"
              size="small"
              :type="ev.silenced ? 'info' : ev.action === 'recovered' ? 'success' : 'danger'"
              effect="plain"
            >{{ ev.silenced ? (ev.action === 'recovered' ? '恢复（已静默）' : '已静默') : ev.action === 'recovered' ? '恢复' : '告警' }}</el-tag>
            <span>{{ ev.lines.join('；') }}</span>
            <span v-if="!ev.silenced && deliveredChannels(ev).length" class="muted">（已送达：{{ deliveredChannels(ev).join('、') }}）</span>
            <span v-if="ev.error" class="warn">{{ ev.error }}</span>
          </div>
        </div>
      </details>

      <h4>设置</h4>
      <el-form label-width="96px">
        <el-form-item label="发到">
          <div v-if="!channels.length" class="muted small">
            还没有地方发告警：先在<el-button link type="primary" @click="settingsRequest = 'notify'">设置 → 通知</el-button>里添加群机器人
          </div>
          <div v-else class="channel-list" role="group" aria-label="告警接收渠道">
            <GlassToggle v-for="c in channels" :key="c.id" :model-value="form.channels.includes(c.id)" size="default" :disabled="!!busy" @update:model-value="(enabled: boolean) => setChannel(c.id, enabled)">{{ c.name }}（{{ NOTIFY_KINDS[c.kind] }}）</GlassToggle>
          </div>
        </el-form-item>
        <!-- 三个数字框左边对齐，单位和说明都放在后面 -->
        <el-form-item label="检查间隔">
          <el-input-number v-model="form.interval" :min="1" :max="1440" size="small" class="num" />
          <span class="muted small ml">分钟检查一次</span>
        </el-form-item>
        <el-form-item label="磁盘">
          <el-input-number v-model="form.disk" :min="50" :max="99" size="small" class="num" />
          <span class="muted small ml">%，全真实挂载点用到这么多时告警</span>
        </el-form-item>
        <el-form-item label="Inode">
          <el-input-number v-model="form.inode" :min="50" :max="99" size="small" class="num" />
          <span class="muted small ml">%，任意挂载点 inode 用到这么多时告警</span>
        </el-form-item>
        <el-form-item label="HTTPS 证书">
          <el-input-number v-model="form.certDays" :min="1" :max="60" size="small" class="num" />
          <span class="muted small ml">天，剩这么多天到期时告警</span>
        </el-form-item>
        <el-form-item label="内存">
          <el-input-number v-model="form.mem" :min="50" :max="99" size="small" class="num" />
          <span class="muted small ml">%，用到这么多时告警</span>
        </el-form-item>
        <el-form-item label="负载">
          <el-input-number v-model="form.load" :min="1" :max="100" size="small" class="num" />
          <span class="muted small ml">倍，15 分钟平均负载超过 CPU 核数的这么多倍时告警</span>
        </el-form-item>
        <el-form-item label="心跳地址">
          <el-input v-model="form.ping" size="small" clearable placeholder="可以不填" />
          <div class="muted small hint">
            服务器整台宕机、断网时，它自己发不出告警。在 Healthchecks.io 或 Uptime Kuma（Push 类型）建一个检查，把它给的地址填在这里：
            每次检查完 Ferry 访问一下这个地址，那边超过间隔没收到就由那边告警。那边的「周期」设成比检查间隔长一些。
          </div>
        </el-form-item>
      </el-form>
      <div v-if="checked" class="problems">
        <div class="small muted">现在检查的结果：</div>
        <div v-if="!checked.length" class="ok small">没有发现问题</div>
        <div v-for="p in checked" :key="p.key + p.text" class="small" :class="p.level">{{ p.text }}</div>
      </div>
    </template>
    <template #footer>
      <el-button :loading="busy === 'check'" :disabled="!status" @click="checkNow">现在检查一次</el-button>
      <el-button v-if="status?.on" :loading="busy === 'test'" @click="test">发测试告警</el-button>
      <el-button v-if="status?.on || status?.timerError" type="danger" plain :loading="busy === 'off'" :disabled="!!busy" @click="turnOff">{{ status.on ? '关闭告警' : '重试关闭' }}</el-button>
      <el-button type="primary" :loading="busy === 'on'" :disabled="!status || !channels.length" @click="turnOn">{{ status?.on ? '保存设置' : '打开告警' }}</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.small {
  font-size: 12px;
}
.ml {
  margin-left: 8px;
}
.num {
  width: 130px;
}
.hint {
  line-height: 1.6;
  margin-top: 4px;
}
.channel-list {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 12px;
  padding-block: 3px;
}
.block {
  margin-bottom: 10px;
}
.state,
.silence-bar,
.event-row {
  font-variant-numeric: tabular-nums;
}
.state {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}
.problems {
  margin: 8px 0;
  line-height: 1.8;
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
.silence-bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin: 8px 0;
}
.events-box {
  margin: 8px 0 10px;
  border: 1px solid var(--ferry-stroke);
  border-radius: 6px;
  padding: 6px 10px;
}
.events-list {
  margin-top: 6px;
  max-height: 160px;
  overflow: auto;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.event-row {
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 6px;
}
.event-time,
.event-tag {
  flex-shrink: 0;
  white-space: nowrap;
}
</style>
