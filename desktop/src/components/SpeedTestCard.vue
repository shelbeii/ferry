<script setup lang="ts">
import { computed } from 'vue'
import { Key, Odometer, RefreshRight, VideoPause, VideoPlay } from '@element-plus/icons-vue'
import { cancelSpeedTest, formatBandwidth, getSpeedTestState, runSpeedTest } from '../speedtest'
import { trustRequest } from '../state'

const props = defineProps<{
  config: string
  target: string
  /** 紧凑浮层模式（用于顶栏、终端状态栏的延迟徽章弹窗） */
  compact?: boolean
  /** 是否显示「调整上传并行连接数」快捷入口（仅项目目标有意义） */
  canEditStreams?: boolean
}>()

const emit = defineEmits<{ editStreams: [] }>()

const st = computed(() => getSpeedTestState(props.config, props.target))
const r = computed(() => st.value.result)
const testedAt = computed(() =>
  st.value.at ? new Date(st.value.at).toLocaleTimeString('zh-CN', { hour12: false }) : '',
)

const singleText = computed(() => (r.value ? formatBandwidth(r.value.uploadSingleBps) : null))
const multiText = computed(() => (r.value ? formatBandwidth(r.value.uploadMultiBps) : null))
const downText = computed(() => (r.value ? formatBandwidth(r.value.downloadBps) : null))

const rttClass = computed(() => {
  if (!r.value) return ''
  if (r.value.rttAvgMs < 80) return 'good'
  if (r.value.rttAvgMs < 200) return 'fair'
  return 'poor'
})

function start() {
  void runSpeedTest(props.config, props.target)
}

function stop() {
  void cancelSpeedTest(props.config, props.target)
}
</script>

<template>
  <section class="speedtest-card" :class="{ compact, 'section': !compact }" aria-label="本机与服务器网络测速">
    <div class="st-head">
      <div class="st-title-wrap">
        <h3 class="st-title"><el-icon class="st-icon"><Odometer /></el-icon><span>本机 ↔ 服务器网络测速</span></h3>
        <span class="muted small">
          {{ testedAt ? `上次测速 ${testedAt}` : '全程内存流传输，不写服务器磁盘' }}
        </span>
      </div>
      <div class="st-actions">
        <el-button
          v-if="st.running"
          size="small"
          type="danger"
          plain
          :icon="VideoPause"
          :loading="st.canceling"
          :disabled="st.canceling"
          @click="stop"
        >{{ st.canceling ? '正在停止…' : '停止' }}</el-button>
        <el-button
          v-else
          size="small"
          :type="r ? 'default' : 'primary'"
          :icon="r ? RefreshRight : VideoPlay"
          @click="start"
        >{{ r ? '重新测速' : '开始测速' }}</el-button>
      </div>
    </div>

    <div v-if="st.running" class="st-running">
      <div class="st-step-row">
        <span class="small">{{ st.step || '正在测速…' }}</span>
        <span class="muted small mono">{{ st.percent }}%</span>
      </div>
      <el-progress :percentage="st.percent" :show-text="false" :stroke-width="6" striped striped-flow :duration="10" />
    </div>

    <el-alert v-if="st.error && !st.running" type="error" :closable="false" show-icon class="st-alert">
      <template #title>{{ st.unknownHost ? '还没有核对这台服务器的主机公钥' : '网络测速失败' }}</template>
      <div class="mono small st-err">{{ st.error }}</div>
      <el-button
        v-if="st.unknownHost"
        type="primary"
        size="small"
        :icon="Key"
        class="st-trust-btn"
        @click="trustRequest = { target, config: config || undefined, retry: start }"
      >核对并记录主机公钥</el-button>
    </el-alert>

    <div v-if="r" class="st-grid">
      <div class="st-metric">
        <span class="muted small">SSH 往返延迟</span>
        <strong class="mono" :class="rttClass">{{ r.rttAvgMs.toFixed(1) }} ms</strong>
        <span class="muted small mono">最小 {{ r.rttMinMs.toFixed(1) }} / 最大 {{ r.rttMaxMs.toFixed(1) }} · 抖动 {{ r.jitterMs.toFixed(1) }} ms</span>
      </div>
      <div class="st-metric">
        <span class="muted small">单路上传（本机 → 服务器）</span>
        <strong class="mono">{{ singleText?.rate }}</strong>
        <span class="muted small mono">≈ {{ singleText?.mbps }} · 1 条连接</span>
      </div>
      <div class="st-metric">
        <span class="muted small">{{ r.streams }} 路并行上传</span>
        <strong class="mono" :class="{ good: r.multiGain >= 1.6 }">{{ multiText?.rate }}</strong>
        <span class="muted small mono">
          ≈ {{ multiText?.mbps }}<template v-if="r.streams > 1"> · {{ r.multiGain.toFixed(1) }}x 单路</template>
        </span>
      </div>
      <div class="st-metric">
        <span class="muted small">下载速度（服务器 → 本机）</span>
        <strong class="mono">{{ downText?.rate }}</strong>
        <span class="muted small mono">≈ {{ downText?.mbps }}</span>
      </div>
    </div>
    <p v-else-if="!st.running && !st.error" class="muted small st-placeholder">
      点击「开始测速」测量 SSH 延迟抖动、单路与多路并行上传吞吐及下载速度（约需 6 秒，用于排查跨网 / VPN 单连接限速）。
    </p>

    <div v-if="r?.advice" class="st-advice">
      <span class="small">{{ r.advice }}</span>
      <el-button v-if="canEditStreams" link type="primary" size="small" @click="emit('editStreams')">调整并行连接数</el-button>
    </div>
  </section>
</template>

<style scoped>
.speedtest-card {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.speedtest-card.section {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  padding: 14px 16px;
  background: var(--el-bg-color-overlay);
}
.st-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.st-title-wrap {
  display: flex;
  align-items: baseline;
  gap: 10px;
  flex-wrap: wrap;
}
.compact .st-title-wrap {
  flex-direction: column;
  gap: 2px;
}
.st-title {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.st-icon {
  color: var(--el-color-primary);
}
.st-running {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.st-step-row,
.st-metric {
  font-variant-numeric: tabular-nums;
}
.st-step-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
}
.st-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 10px;
}
.compact .st-grid {
  grid-template-columns: repeat(2, minmax(0, 1fr));
}
@media (max-width: 820px) {
  .st-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
.st-metric {
  display: flex;
  flex-direction: column;
  gap: 3px;
  padding: 10px 12px;
  border-radius: 6px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-lighter);
}
.st-metric strong {
  font-size: 16px;
  line-height: 1.3;
}
.compact .st-metric strong {
  font-size: 15px;
}
.st-metric strong.good {
  color: var(--el-color-success);
}
.st-metric strong.fair {
  color: var(--el-color-warning);
}
.st-metric strong.poor {
  color: var(--el-color-danger);
}
.st-placeholder {
  margin: 0;
}
.st-advice {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 8px 12px;
  border-radius: 6px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-regular);
}
.st-err {
  margin-top: 4px;
  word-break: break-word;
}
.st-trust-btn {
  margin-top: 8px;
}
</style>
