<script setup lang="ts">
// AI 助手流式回答动效选择器 + 真实引擎内嵌实时预览（供「设置 → 界面」与初次启动引导复用）。
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RefreshRight } from '@element-plus/icons-vue'
import { AI_STREAM_EFFECTS, createStreamPacer, effectUsesCanvas, normalizeAiStreamEffect, type AiStreamEffect } from '../aiStreamEffect'
import { patchStreamingPlainText, unwrapStreamingChunks } from '../aiStreamDom'
import { AiStreamFx } from '../aiStreamFx'
import { reducedMotion } from '../glass/runtime'
import '../aiStreamStyles.css'

const model = defineModel<AiStreamEffect>({ required: true })

const stageEl = ref<HTMLElement>()
const canvasEl = ref<HTMLCanvasElement>()
const thinkEl = ref<HTMLElement>()
const answerEl = ref<HTMLElement>()

const phase = ref<'thinking' | 'answering' | 'done'>('thinking')
let fx: AiStreamFx | undefined
let runSeq = 0
let timers: ReturnType<typeof setTimeout>[] = []

const SAMPLE_THINK = '正在核对 41.68.17.218 上各服务状态、健康探针与内存水位…'
const SAMPLE_ANSWER = '所有核心服务运行正常（System / Gateway / Auth 均健康），内存占用 42%，无异常重启。'

const activePacer = createStreamPacer((delta, staggerMs) => {
  const effect = normalizeAiStreamEffect(model.value)
  if (phase.value === 'thinking' && thinkEl.value) {
    thinkBuf += delta
    const { lastEl } = patchStreamingPlainText(thinkEl.value, thinkBuf, { animate: true, effect, staggerStepMs: staggerMs })
    if (lastEl && effectUsesCanvas(effect)) fx?.triggerAtElement(effect, lastEl)
  } else if (phase.value === 'answering' && answerEl.value) {
    ansBuf += delta
    const { lastEl } = patchStreamingPlainText(answerEl.value, ansBuf, { animate: true, effect, staggerStepMs: staggerMs })
    if (lastEl && effectUsesCanvas(effect)) fx?.triggerAtElement(effect, lastEl)
  }
})

let thinkBuf = ''
let ansBuf = ''

function clearTimers() {
  for (const id of timers) clearTimeout(id)
  timers = []
  activePacer.reset()
}

function later(fn: () => void, ms: number) {
  const id = setTimeout(() => {
    timers = timers.filter((x) => x !== id)
    fn()
  }, ms)
  timers.push(id)
}

function replay() {
  clearTimers()
  fx?.clear()
  const seq = ++runSeq
  const effect = normalizeAiStreamEffect(model.value)
  thinkBuf = ''
  ansBuf = ''
  if (thinkEl.value) thinkEl.value.textContent = ''
  if (answerEl.value) answerEl.value.textContent = ''

  if (effect === 'none' || reducedMotion()) {
    phase.value = 'done'
    if (thinkEl.value) thinkEl.value.textContent = SAMPLE_THINK
    if (answerEl.value) answerEl.value.textContent = SAMPLE_ANSWER
    return
  }

  phase.value = 'thinking'
  // 模拟真实 SSE 分批到达，验证自适应变速与逐字渲染效果
  const feed = (text: string, chunkLen: number, intervalMs: number, onAllFed: () => void) => {
    let offset = 0
    const step = () => {
      if (seq !== runSeq) return
      const next = text.slice(offset, offset + chunkLen)
      offset += next.length
      if (next) activePacer.push(next)
      if (offset < text.length) later(step, intervalMs)
      else onAllFed()
    }
    step()
  }

  feed(SAMPLE_THINK, 4, 48, () => {
    later(() => {
      if (seq !== runSeq) return
      activePacer.flush()
      if (thinkEl.value) unwrapStreamingChunks(thinkEl.value)
      fx?.resetAnchor()
      phase.value = 'answering'
      feed(SAMPLE_ANSWER, 5, 44, () => {
        later(() => {
          if (seq !== runSeq) return
          activePacer.flush()
          phase.value = 'done'
          later(() => {
            if (seq !== runSeq) return
            if (answerEl.value) unwrapStreamingChunks(answerEl.value)
          }, 480)
        }, 280)
      })
    }, 300)
  })
}

function pick(id: AiStreamEffect) {
  model.value = id
  replay()
}

onMounted(() => {
  if (stageEl.value && canvasEl.value) {
    fx = new AiStreamFx(canvasEl.value, stageEl.value)
  }
  replay()
})

watch(
  () => model.value,
  () => {
    replay()
  },
)

onBeforeUnmount(() => {
  runSeq++
  clearTimers()
  fx?.destroy()
  fx = undefined
})
</script>

<template>
  <div class="effect-picker-wrap">
    <div class="effect-picker" role="radiogroup" aria-label="AI 助手流式回答动效">
      <button
        v-for="item in AI_STREAM_EFFECTS"
        :key="item.id"
        type="button"
        role="radio"
        data-glass-motion="local"
        class="effect-card"
        :class="{ active: normalizeAiStreamEffect(model) === item.id }"
        :aria-checked="normalizeAiStreamEffect(model) === item.id"
        @click="pick(item.id)"
      >
        <span class="effect-dot" :class="`dot-${item.id}`" aria-hidden="true" />
        <span class="effect-meta">
          <span class="effect-name">
            {{ item.label }}
            <span v-if="item.badge" class="effect-badge">{{ item.badge }}</span>
          </span>
          <span class="effect-desc">{{ item.summary }}</span>
        </span>
      </button>
    </div>

    <div
      ref="stageEl"
      class="effect-preview ai-stream-scope"
      :class="'ai-stream-' + normalizeAiStreamEffect(model)"
    >
      <canvas ref="canvasEl" class="effect-preview-canvas" aria-hidden="true" />
      <div class="effect-preview-head">
        <span :class="{ 'ai-shimmer-label': phase === 'thinking' }">
          {{ phase === 'thinking' ? '正在思考…' : '思考过程 · 实时预览' }}
        </span>
        <el-button link type="primary" size="small" :icon="RefreshRight" @click="replay">重播</el-button>
      </div>
      <div ref="thinkEl" class="effect-preview-think" :class="{ 'ai-stream-active': phase === 'thinking' }" />
      <div ref="answerEl" class="effect-preview-answer" :class="{ 'ai-stream-active': phase === 'answering' }" />
    </div>
  </div>
</template>

<style scoped>
.effect-picker-wrap {
  display: flex;
  flex-direction: column;
  gap: 10px;
  width: 100%;
}
.effect-picker {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(215px, 1fr));
  gap: 8px;
  width: 100%;
}
.effect-card {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 9px 11px;
  border: 1px solid var(--el-border-color);
  border-radius: 11px;
  background: var(--el-fill-color-extra-light);
  color: var(--el-text-color-primary);
  text-align: left;
  cursor: pointer;
  transition: border-color 140ms, background-color 140ms;
}
.effect-card:hover {
  border-color: var(--el-color-primary-light-3);
}
.effect-card:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: 2px;
}
.effect-card.active {
  border-color: var(--el-color-primary);
  background: var(--el-color-primary-light-9);
  box-shadow: 0 0 0 1px color-mix(in srgb, var(--el-color-primary) 26%, transparent);
}
.effect-dot {
  width: 24px;
  height: 24px;
  border-radius: 7px;
  flex-shrink: 0;
  position: relative;
}
.dot-laser {
  background: radial-gradient(circle at 38% 38%, #fde68a, #f97316 58%, #9a3412);
  box-shadow: 0 0 8px rgba(249, 115, 22, 0.35);
}
.dot-arc {
  background: radial-gradient(circle at 38% 38%, #bae6fd, #38bdf8 55%, #3730a3);
  box-shadow: 0 0 8px rgba(56, 189, 248, 0.35);
}
.dot-ink-float {
  background: linear-gradient(135deg, color-mix(in srgb, var(--el-color-primary) 28%, var(--ferry-surface)), var(--el-color-primary));
}
.dot-decode {
  background: linear-gradient(135deg, #0f172a, #1e293b 55%, var(--el-color-primary));
}
.dot-none {
  background: var(--el-fill-color);
  border: 1px dashed var(--el-border-color);
}
.effect-meta {
  display: flex;
  flex-direction: column;
  min-width: 0;
  flex: 1;
  line-height: 1.35;
}
.effect-name {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.effect-card.active .effect-name {
  color: var(--el-color-primary);
}
.effect-badge {
  font-size: 10px;
  font-weight: 600;
  padding: 0 5px;
  line-height: 16px;
  border-radius: 999px;
  color: var(--el-color-primary);
  background: color-mix(in srgb, var(--el-color-primary) 14%, transparent);
}
.effect-desc {
  font-size: 11px;
  color: var(--el-text-color-secondary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.effect-preview {
  position: relative;
  overflow: hidden;
  border: 1px solid var(--ferry-stroke);
  border-radius: 10px;
  background: var(--ferry-surface);
  padding: 10px 12px;
  min-height: 92px;
  display: flex;
  flex-direction: column;
  gap: 5px;
}
.effect-preview-canvas {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  pointer-events: none;
  z-index: 2;
}
.effect-preview-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.effect-preview-think {
  font-size: 12px;
  line-height: 1.55;
  color: var(--el-text-color-secondary);
  padding-left: 8px;
  border-left: 2px solid var(--el-border-color);
  min-height: 19px;
}
.effect-preview-answer {
  font-size: 13px;
  line-height: 1.65;
  color: var(--el-text-color-primary);
  min-height: 22px;
}
</style>
