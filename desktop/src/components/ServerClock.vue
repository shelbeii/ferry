<script setup lang="ts">
import { computed, onActivated, onDeactivated, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { call, FerryError } from '../ferry'
import { useInteractionScope } from '../interactionScope'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { clockSkewText, serverClockText } from '../serverinfo'
import { secretRequest, trustRequest } from '../state'
import { viewport } from '../glass/runtime'

interface ClockSample {
  unixMillis: number
  clientUnixMillis: number
  utcOffsetMinutes: number
}

const props = withDefaults(defineProps<{ config: string; target: string; connected: boolean; sampleAt?: number; active?: boolean }>(), {
  active: true,
})
const shown = ref(true)
const visible = computed(() => shown.value && props.active)
const key = computed(() => JSON.stringify([props.config, props.target]))
const capture = useInteractionScope(() => [key.value, visible.value])
const reads = useReadRequests()
const sample = ref<ClockSample>()
const anchor = ref({ time: 0, tick: 0 })
const tick = ref(0)
const error = ref('')
const pending = ref(false)

const live = computed(() => props.connected && !error.value && !!sample.value)
const clockText = computed(() => {
  if (!sample.value) return '—'
  const millis = live.value ? anchor.value.time + Math.max(0, tick.value - anchor.value.tick) : sample.value.unixMillis
  return serverClockText(millis, sample.value.utcOffsetMinutes)
})
const skew = computed(() => sample.value ? sample.value.unixMillis - sample.value.clientUnixMillis : 0)
const tooltip = computed(() => {
  if (error.value) return error.value
  if (!sample.value) return '等待服务器时间采样'
  const { utcOffsetMinutes } = sample.value
  const offset = Math.abs(utcOffsetMinutes)
  const zone = `UTC${utcOffsetMinutes >= 0 ? '+' : '−'}${String(Math.floor(offset / 60)).padStart(2, '0')}:${String(offset % 60).padStart(2, '0')}`
  return `服务器时区 ${zone}${live.value ? '' : ' · 上次读取的时间'}`
})

async function load(background: boolean): Promise<boolean> {
  const current = capture()
  const args = ['server-time', props.target, '-c', props.config]
  if (background) args.push('--background')
  try {
    const result = await reads.run(key.value, (signal) => readCall<ClockSample>(args, signal))
    if (!current()) return false
    const received = performance.now()
    anchor.value = { time: result.unixMillis + Math.max(0, Date.now() - result.clientUnixMillis), tick: received }
    tick.value = received
    sample.value = result
    error.value = ''
    return true
  } catch (e) {
    if (current() && !(e instanceof ReadCanceled)) error.value = `读取服务器时间失败：${(e as Error).message}`
    return false
  }
}

watch([key, visible, () => props.sampleAt, () => props.connected], ([id, active, at, connected], [previousId, , previousAt, wasConnected]) => {
  const changedTarget = id !== previousId
  if (changedTarget) {
    reads.cancelAll()
    sample.value = undefined
    error.value = ''
  }
  if (!active || (!connected && wasConnected && at === previousAt)) reads.cancelAll()
  else if (at !== undefined && (changedTarget || !pending.value)) void load(true)
}, { immediate: true })

watch([visible, () => viewport.modalOpen], ([active, occluded], _, onCleanup) => {
  if (!active || occluded) return
  tick.value = performance.now()
  const timer = setInterval(() => { if (live.value && !document.hidden) tick.value = performance.now() }, 250)
  onCleanup(() => clearInterval(timer))
}, { immediate: true })
onActivated(() => { shown.value = true })
onDeactivated(() => { shown.value = false })

async function sync() {
  if (pending.value || !sample.value) return
  const current = capture()
  const { target, config } = props
  pending.value = true
  try {
    await ElMessageBox.confirm(`使用本机当前时间校准「${target}」的系统时钟？时间跳变可能影响这台服务器上的定时任务。`, '同步服务器时间', {
      type: 'warning', confirmButtonText: '同步', cancelButtonText: '取消',
    })
  } catch {
    pending.value = false
    return
  }
  await apply()

  async function apply() {
    try {
      if (!current()) return
      pending.value = true
      reads.cancelAll()
      await call(['server-time', target, 'sync', '-c', config])
      if (!current()) return
      sample.value = undefined
      if (!await load(false)) {
        if (current()) ElMessage.warning('已校准服务器时钟，但未能读取结果。请刷新核对。')
      } else if (Math.abs(skew.value) < 1000) {
        ElMessage.success('服务器时间已同步')
      } else {
        ElMessage.warning(`校准后仍${clockSkewText(skew.value)}。请检查服务器上的自动对时服务。`)
      }
    } catch (e) {
      if (!current()) return
      if (e instanceof FerryError && e.needSecret && e.detail) {
        secretRequest.value = { detail: e.detail, config, retry: () => { if (!pending.value) void apply() } }
      } else if (e instanceof FerryError && e.unknownHost) {
        trustRequest.value = { target, config, retry: () => { if (!pending.value) void apply() } }
      } else {
        ElMessage.error((e as Error).message)
      }
    } finally {
      pending.value = false
    }
  }
}
</script>

<template>
  <div class="server-clock small">
    <span class="muted">服务器时间</span>
    <span class="clock-value" :class="{ muted: !live }" :title="tooltip">{{ clockText }}</span>
    <span v-if="live" :class="Math.abs(skew) >= 1000 ? 'clock-drift' : 'muted'">{{ clockSkewText(skew) }}</span>
    <el-button size="small" plain :loading="pending" :disabled="!sample" aria-label="用本机时间同步服务器" @click="sync">同步</el-button>
  </div>
</template>

<style scoped>
.server-clock { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 8px; }
.clock-value { font-variant-numeric: tabular-nums; }
.clock-drift { color: var(--el-color-warning); }
</style>
