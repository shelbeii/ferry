<script setup lang="ts">
// 渲染 AI「思考过程」纯文本：流式思考时采用与回答一致的逐字动效与 Canvas 锚点，历史记录直接静态展示。
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { CHUNK_LIFETIME_MS, patchStreamingPlainText, unwrapStreamingChunks } from '../aiStreamDom'
import type { AiStreamEffect } from '../aiStreamEffect'
import { reducedMotion } from '../glass/runtime'

const props = defineProps<{
  text: string
  animate?: boolean
  streaming?: boolean
  effect?: AiStreamEffect
  staggerStepMs?: number
  onEmitElement?: (el: Element) => void
}>()

const root = ref<HTMLElement>()
let cleanupTimer: ReturnType<typeof setTimeout> | undefined

function clearCleanup() {
  if (cleanupTimer !== undefined) {
    clearTimeout(cleanupTimer)
    cleanupTimer = undefined
  }
}

function scheduleCleanup() {
  clearCleanup()
  cleanupTimer = setTimeout(() => {
    cleanupTimer = undefined
    if (root.value) unwrapStreamingChunks(root.value)
  }, CHUNK_LIFETIME_MS + 80)
}

function sync() {
  const el = root.value
  if (!el) return
  const effect = props.effect ?? 'laser'
  const shouldAnimate = !!props.animate && effect !== 'none' && !reducedMotion()
  if (!shouldAnimate) {
    clearCleanup()
    el.textContent = props.text
    return
  }
  clearCleanup()
  const { lastEl } = patchStreamingPlainText(el, props.text, {
    animate: true,
    effect,
    staggerStepMs: props.staggerStepMs,
  })
  if (lastEl) props.onEmitElement?.(lastEl)
  if (!props.streaming) scheduleCleanup()
}

onMounted(sync)
watch(() => [props.text, props.animate, props.streaming, props.effect] as const, sync)
onBeforeUnmount(clearCleanup)
</script>

<template>
  <div ref="root" :class="{ 'ai-stream-active': streaming }" />
</template>
