<script setup lang="ts">
// 渲染 AI 回答的 Markdown 内容：支持 4 套流式动效逐字/逐块呈现，历史对话直接静态渲染。
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { CHUNK_LIFETIME_MS, patchStreamingElement, unwrapStreamingChunks } from '../aiStreamDom'
import type { AiStreamEffect } from '../aiStreamEffect'
import { reducedMotion } from '../glass/runtime'

const props = defineProps<{
  html: string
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
    el.innerHTML = props.html
    return
  }
  clearCleanup()
  const { lastEl } = patchStreamingElement(el, props.html, {
    animate: true,
    effect,
    staggerStepMs: props.staggerStepMs,
  })
  if (lastEl) props.onEmitElement?.(lastEl)
  if (!props.streaming) scheduleCleanup()
}

onMounted(sync)
watch(() => [props.html, props.animate, props.streaming, props.effect] as const, sync)
onBeforeUnmount(clearCleanup)
</script>

<template>
  <div ref="root" class="msg bot" :class="{ streaming, 'ai-stream-active': streaming }" />
</template>
