<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { ArrowDown, Clock, CopyDocument, FullScreen, Lock, View, WarningFilled } from '@element-plus/icons-vue'
import {
  computeDockZIndex,
  DOCK_EXTEND_HINT_MS,
  dockHasDanger,
  dockPrimaryPrompt,
  dockPrompts,
  dockTotalCount,
  formatDockCountdown,
  hasDockPrompts,
  type DockPrompt,
  type OverlayLayerSample,
} from '../pendingPrompts'

const now = ref(Date.now())
const previewOpen = ref(false)
const listOpen = ref(false)
const pulsing = ref(false)
const dockZ = ref(2001)

// 自由拖动偏移量（相对顶部居中默认锚点），列表清空时自动复位
const offset = ref({ x: 0, y: 0 })
const dragging = ref(false)
let dragStart: { px: number; py: number; ox: number; oy: number; moved: boolean } | null = null
let suppressClickUntil = 0
let pulseTimer: number | undefined

const primary = computed(() => dockPrimaryPrompt.value)
const primaryCountdown = computed(() => formatDockCountdown(primary.value?.expiresAt, now.value))
const showQuickExtend = computed(() => {
  const p = primary.value
  if (!p?.canExtend || !p.onExtend) return false
  const cd = primaryCountdown.value
  return !!cd && !cd.expired && cd.remainingMs <= DOCK_EXTEND_HINT_MS
})
const hasPreview = computed(() => {
  const p = primary.value
  return !!p && ((p.previewLines?.length ?? 0) > 0 || !!p.subtitle)
})

const observedOverlays = new WeakSet<Element>()
let bodyObserver: MutationObserver | undefined
let overlayAttrObserver: MutationObserver | undefined

function observeOverlayElement(el: Element) {
  if (!overlayAttrObserver || observedOverlays.has(el)) return
  observedOverlays.add(el)
  overlayAttrObserver.observe(el, { attributes: true, attributeFilter: ['style', 'class'] })
}

function registerOverlaysUnder(node: ParentNode | null | undefined) {
  if (!overlayAttrObserver || !node) return
  if ('classList' in node && (node as Element).classList?.contains('el-overlay')) {
    observeOverlayElement(node as Element)
  }
  if (typeof node.querySelectorAll === 'function') {
    for (const el of node.querySelectorAll('.el-overlay')) {
      observeOverlayElement(el)
    }
  }
}

function syncDockZIndex() {
  if (!hasDockPrompts.value) return
  if (typeof document === 'undefined') return
  const samples: OverlayLayerSample[] = []
  for (const el of document.querySelectorAll<HTMLElement>('.el-overlay')) {
    observeOverlayElement(el)
    if (el.style.display === 'none') continue
    if (/(?:^|\s|\S-?)leave-(?:active|to)(?:\s|$)/.test(el.className)) continue
    const cs = typeof getComputedStyle === 'function' ? getComputedStyle(el) : undefined
    if (cs?.display === 'none') continue
    const computedZ = Number.parseInt(cs?.zIndex || '', 10)
    const inlineZ = Number.parseInt(el.style.zIndex || '', 10)
    const zIndex = Number.isFinite(computedZ) ? computedZ : inlineZ
    if (!Number.isFinite(zIndex) || zIndex <= 0) continue
    const foregroundModal = Boolean(el.querySelector('.ferry-prompt-modal')) || el.classList.contains('is-message-box')
    samples.push({ zIndex, foregroundModal })
  }
  dockZ.value = computeDockZIndex(samples)
}

onMounted(() => {
  if (typeof document !== 'undefined' && typeof MutationObserver === 'function' && document.body) {
    overlayAttrObserver = new MutationObserver(() => {
      if (hasDockPrompts.value) syncDockZIndex()
    })
    registerOverlaysUnder(document.body)
    bodyObserver = new MutationObserver((records) => {
      for (const rec of records) {
        for (const added of rec.addedNodes) {
          if (added && typeof (added as ParentNode).querySelectorAll === 'function') {
            registerOverlaysUnder(added as ParentNode)
          }
        }
      }
      if (hasDockPrompts.value) syncDockZIndex()
    })
    bodyObserver.observe(document.body, { childList: true, subtree: false })
  }
})
onBeforeUnmount(() => {
  bodyObserver?.disconnect()
  overlayAttrObserver?.disconnect()
  window.clearTimeout(pulseTimer)
  stopDragListeners()
})

watch(hasDockPrompts, (active, _, onCleanup) => {
  if (!active) {
    previewOpen.value = false
    listOpen.value = false
    offset.value = { x: 0, y: 0 }
    return
  }
  now.value = Date.now()
  syncDockZIndex()
  void nextTick(syncDockZIndex)
  const timer = window.setInterval(() => {
    if (!document.hidden) now.value = Date.now()
  }, 1000)
  onCleanup(() => window.clearInterval(timer))
}, { immediate: true })

watch(
  () => dockPrompts.value.map((p) => `${p.id}:${p.count ?? 1}:${p.pulseTick ?? 0}`).join('|'),
  (nextVal, prevVal) => {
    if (prevVal && nextVal && nextVal !== prevVal && hasDockPrompts.value) {
      pulsing.value = false
      window.clearTimeout(pulseTimer)
      window.requestAnimationFrame(() => {
        pulsing.value = true
        pulseTimer = window.setTimeout(() => { pulsing.value = false }, 720)
      })
    }
  },
)

function onDragStart(e: PointerEvent) {
  if (e.button !== 0) return
  if ((e.target as HTMLElement | null)?.closest('button')) return
  dragStart = { px: e.clientX, py: e.clientY, ox: offset.value.x, oy: offset.value.y, moved: false }
  window.addEventListener('pointermove', onDragMove)
  window.addEventListener('pointerup', onDragEnd)
  window.addEventListener('pointercancel', onDragEnd)
}

function onDragMove(e: PointerEvent) {
  if (!dragStart) return
  const dx = e.clientX - dragStart.px
  const dy = e.clientY - dragStart.py
  if (!dragStart.moved && Math.hypot(dx, dy) < 4) return
  dragStart.moved = true
  dragging.value = true
  const maxX = Math.max(120, window.innerWidth / 2 - 140)
  const titlebarH = typeof document !== 'undefined' && typeof getComputedStyle === 'function'
    ? (parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--ferry-titlebar-h')) || 0)
    : 0
  const maxY = Math.max(120, window.innerHeight - titlebarH - 96)
  offset.value = {
    x: Math.max(-maxX, Math.min(maxX, dragStart.ox + dx)),
    y: Math.max(-4, Math.min(maxY, dragStart.oy + dy)),
  }
}

function stopDragListeners() {
  window.removeEventListener('pointermove', onDragMove)
  window.removeEventListener('pointerup', onDragEnd)
  window.removeEventListener('pointercancel', onDragEnd)
}

function onDragEnd() {
  const moved = dragStart?.moved ?? false
  dragStart = null
  dragging.value = false
  stopDragListeners()
  if (moved) suppressClickUntil = Date.now() + 180
}

function resetPosition() {
  offset.value = { x: 0, y: 0 }
}

function restore(p: DockPrompt | undefined) {
  if (!p || Date.now() < suppressClickUntil) return
  previewOpen.value = false
  listOpen.value = false
  p.onRestore()
}

function togglePreview() {
  if (Date.now() < suppressClickUntil) return
  listOpen.value = false
  previewOpen.value = !previewOpen.value
}

function toggleList() {
  if (Date.now() < suppressClickUntil) return
  previewOpen.value = false
  listOpen.value = !listOpen.value
}

async function copyPreview(p: DockPrompt) {
  const text = p.previewCopyText || (p.previewLines ?? []).join('\n') || p.title
  if (!text) return
  try {
    await navigator.clipboard.writeText(text)
    ElMessage.success('已复制摘要内容')
  } catch {
    ElMessage.error('复制失败')
  }
}

const dockTransform = computed(() => `translate(calc(-50% + ${offset.value.x}px), ${offset.value.y}px)`)
</script>

<template>
  <Teleport to="body">
    <div v-if="hasDockPrompts && primary" class="ferry-dock-layer" :style="{ zIndex: dockZ }">
      <div
        class="ferry-dock-anchor"
        :style="{ transform: dockTransform }"
      >
        <div
          class="ferry-dock-pill"
          :class="{
            danger: dockHasDanger,
            urgent: !!primaryCountdown?.urgent,
            pulsing,
            dragging,
          }"
          role="region"
          aria-label="已收起的待处理弹窗"
          @pointerdown="onDragStart"
          @dblclick="resetPosition"
        >
          <button
            type="button"
            class="dock-main-btn"
            :title="`点击展开处理：${primary.title}${primary.subtitle ? '（' + primary.subtitle + '）' : ''}（可按住拖动位置，双击复位）`"
            @click="restore(primary)"
          >
            <span class="dock-dot" :class="{ danger: primary.danger, urgent: primaryCountdown?.urgent }" />
            <el-icon v-if="primary.kind === 'mcp-secret' || primary.kind === 'ssh-secret' || primary.kind === 'db-password' || primary.kind === 'app-secrets'" class="dock-kind-icon"><Lock /></el-icon>
            <el-icon v-else-if="primary.danger" class="dock-kind-icon danger"><WarningFilled /></el-icon>
            <span class="dock-badge">{{ primary.badge }}</span>
            <span class="dock-title">{{ primary.title }}</span>
            <span v-if="dockTotalCount > 1" class="dock-count">+{{ dockTotalCount - 1 }}</span>
            <span v-if="primaryCountdown" class="dock-timer mono" :class="{ urgent: primaryCountdown.urgent }">
              <el-icon class="timer-icon"><Clock /></el-icon>
              {{ primaryCountdown.text }}
            </span>
          </button>

          <div class="dock-actions">
            <button
              v-if="showQuickExtend"
              type="button"
              class="dock-action-btn extend"
              :disabled="primary.extending"
              title="延长等待时间 +5 分钟"
              @click.stop="primary.onExtend?.()"
            >
              {{ primary.extending ? '延长中…' : '+5 分钟' }}
            </button>

            <button
              v-if="hasPreview"
              type="button"
              class="dock-icon-btn"
              :class="{ active: previewOpen }"
              title="查看只读摘要（不打断当前页面）"
              aria-label="查看只读摘要"
              @click.stop="togglePreview"
            >
              <el-icon><View /></el-icon>
            </button>

            <button
              v-if="dockPrompts.length > 1"
              type="button"
              class="dock-icon-btn"
              :class="{ active: listOpen }"
              title="切换其他已收起的待处理项"
              aria-label="切换其他已收起的待处理项"
              @click.stop="toggleList"
            >
              <el-icon><ArrowDown /></el-icon>
            </button>

            <button
              type="button"
              class="dock-restore-btn"
              title="展开完整确认窗口"
              @click.stop="restore(primary)"
            >
              <el-icon><FullScreen /></el-icon>
              <span>展开</span>
            </button>
          </div>
        </div>

        <!-- 只读摘要浮层：一边对照数据库/终端/配置，一边随时回看请求内容 -->
        <div v-if="previewOpen && primary" class="ferry-dock-popover" role="dialog" aria-label="待处理请求只读摘要">
          <div class="popover-head">
            <div class="popover-ident">
              <span class="popover-badge" :class="{ danger: primary.danger }">{{ primary.badge }}</span>
              <strong>{{ primary.previewTitle || primary.title }}</strong>
            </div>
            <div class="popover-head-ops">
              <button
                v-if="primary.canExtend && primary.onExtend"
                type="button"
                class="popover-mini-btn"
                :disabled="primary.extending"
                @click="primary.onExtend?.()"
              >
                <el-icon><Clock /></el-icon>
                <span>{{ primary.extending ? '延长中…' : '+5 分钟' }}</span>
              </button>
              <button
                v-if="(primary.previewLines?.length ?? 0) > 0 || primary.previewCopyText"
                type="button"
                class="popover-mini-btn"
                @click="copyPreview(primary)"
              >
                <el-icon><CopyDocument /></el-icon>
                <span>复制</span>
              </button>
              <button type="button" class="popover-mini-btn primary" @click="restore(primary)">
                展开处理
              </button>
            </div>
          </div>
          <p v-if="primary.subtitle" class="popover-sub">{{ primary.subtitle }}</p>
          <pre v-if="primary.previewLines?.length" class="popover-code mono">{{ primary.previewLines.join('\n') }}</pre>
          <p class="popover-foot-note">此处仅供核查参考，同意或拒绝请点「展开处理」返回完整弹窗。</p>
        </div>

        <!-- 多项待处理切换器 -->
        <div v-if="listOpen && dockPrompts.length > 1" class="ferry-dock-popover dock-list-popover" role="menu" aria-label="已收起的待处理事项">
          <div class="popover-head">
            <strong>已收起的待处理事项（{{ dockPrompts.length }}）</strong>
          </div>
          <ul class="dock-list">
            <li v-for="item in dockPrompts" :key="item.id">
              <button type="button" class="dock-list-item" @click="restore(item)">
                <span class="dock-dot" :class="{ danger: item.danger }" />
                <span class="dock-list-copy">
                  <span class="dock-list-top">
                    <span class="dock-badge">{{ item.badge }}</span>
                    <span class="dock-list-title">{{ item.title }}</span>
                    <span v-if="(item.count ?? 1) > 1" class="dock-count">{{ item.count }}</span>
                  </span>
                  <span v-if="item.subtitle" class="dock-list-sub">{{ item.subtitle }}</span>
                </span>
                <span v-if="formatDockCountdown(item.expiresAt, now)" class="dock-timer mono" :class="{ urgent: formatDockCountdown(item.expiresAt, now)?.urgent }">
                  {{ formatDockCountdown(item.expiresAt, now)?.text }}
                </span>
              </button>
            </li>
          </ul>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.ferry-dock-layer {
  position: fixed;
  inset: 0;
  pointer-events: none;
}

.ferry-dock-anchor {
  position: fixed;
  top: calc(var(--ferry-titlebar-h, 0px) + 6px);
  left: 50%;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
  max-width: calc(100vw - 24px);
  pointer-events: none;
}

.ferry-dock-pill {
  pointer-events: auto;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  max-width: min(680px, calc(100vw - 24px));
  padding: 5px 6px 5px 12px;
  border-radius: 999px;
  border: 1px solid color-mix(in srgb, var(--el-color-primary) 26%, var(--ferry-stroke, var(--el-border-color)));
  background: var(--ferry-surface-raised, var(--el-bg-color-overlay));
  box-shadow:
    0 12px 32px -12px rgb(16 24 40 / .28),
    0 2px 8px -2px rgb(16 24 40 / .12);
  color: var(--el-text-color-primary);
  cursor: grab;
  user-select: none;
  transition: border-color 180ms ease, box-shadow 180ms ease;
}
.ferry-dock-pill.dragging {
  cursor: grabbing;
}
html.cg-on .ferry-dock-pill {
  border-color: color-mix(in srgb, var(--el-color-primary) 28%, rgb(255 255 255 / .55));
  background: linear-gradient(180deg, rgb(255 255 255 / max(.76, calc(.9 * var(--cg-k, 1)))), rgb(244 247 254 / max(.68, calc(.82 * var(--cg-k, 1)))));
  -webkit-backdrop-filter: blur(max(14px, calc(20px * var(--cg-blur-k, 1)))) saturate(1.7);
  backdrop-filter: blur(max(14px, calc(20px * var(--cg-blur-k, 1)))) saturate(1.7);
  box-shadow:
    inset 1px 1.5px 1px -1px rgb(255 255 255 / .95),
    inset -1px -1px 1px -.5px rgb(255 255 255 / .45),
    0 14px 36px -12px rgb(16 24 40 / .32),
    0 2px 8px -2px rgb(16 24 40 / .14);
}
html.dark.cg-on .ferry-dock-pill {
  border-color: color-mix(in srgb, var(--el-color-primary) 34%, rgb(255 255 255 / .14));
  background: linear-gradient(180deg, rgb(40 48 70 / max(.78, calc(.9 * var(--cg-k, 1)))), rgb(24 31 48 / max(.72, calc(.84 * var(--cg-k, 1)))));
  box-shadow:
    inset 1px 1.5px 1px -1px rgb(255 255 255 / .32),
    inset -1px -1px 1px -.5px rgb(255 255 255 / .1),
    0 16px 40px -12px rgb(0 0 0 / .62),
    0 2px 8px -2px rgb(0 0 0 / .36);
}
.ferry-dock-pill.danger {
  border-color: color-mix(in srgb, var(--el-color-danger) 50%, var(--ferry-stroke, var(--el-border-color)));
}
.ferry-dock-pill.urgent {
  border-color: color-mix(in srgb, var(--el-color-warning) 62%, var(--ferry-stroke, var(--el-border-color)));
  box-shadow:
    0 0 0 2px color-mix(in srgb, var(--el-color-warning) 20%, transparent),
    0 14px 36px -12px rgb(16 24 40 / .32);
}
.ferry-dock-pill.pulsing {
  animation: dock-pulse-ring 680ms cubic-bezier(0.22, 1, 0.36, 1);
}
@keyframes dock-pulse-ring {
  0% { box-shadow: 0 0 0 0 color-mix(in srgb, var(--el-color-primary) 42%, transparent), 0 12px 32px -12px rgb(16 24 40 / .28); }
  100% { box-shadow: 0 0 0 10px transparent, 0 12px 32px -12px rgb(16 24 40 / .28); }
}

.dock-main-btn {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  padding: 2px 4px 2px 0;
  border: 0;
  background: transparent;
  color: inherit;
  cursor: pointer;
  text-align: left;
}
.dock-main-btn:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: 2px;
  border-radius: 999px;
}

.dock-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
  background: var(--el-color-primary);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--el-color-primary) 22%, transparent);
}
.dock-dot.danger {
  background: var(--el-color-danger);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--el-color-danger) 24%, transparent);
}
.dock-dot.urgent {
  background: var(--el-color-warning);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--el-color-warning) 28%, transparent);
}
.dock-kind-icon {
  font-size: 13px;
  color: var(--el-color-primary);
  flex-shrink: 0;
}
.dock-kind-icon.danger {
  color: var(--el-color-danger);
}
.dock-badge {
  flex-shrink: 0;
  padding: 1px 7px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 600;
  line-height: 1.5;
  color: var(--el-color-primary);
  background: color-mix(in srgb, var(--el-color-primary) 12%, transparent);
}
.dock-title {
  font-size: 12.5px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  max-width: 240px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dock-count {
  flex-shrink: 0;
  padding: 0 6px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 600;
  line-height: 1.55;
  font-variant-numeric: tabular-nums;
  color: var(--el-color-warning-dark-2, var(--el-color-warning));
  background: color-mix(in srgb, var(--el-color-warning) 16%, transparent);
}
.dock-timer {
  flex-shrink: 0;
  display: inline-flex;
  align-items: center;
  gap: 3px;
  font-size: 11.5px;
  font-variant-numeric: tabular-nums;
  color: var(--el-text-color-secondary);
}
.dock-timer.urgent {
  color: var(--el-color-warning-dark-2, var(--el-color-warning));
  font-weight: 600;
}
.timer-icon {
  font-size: 12px;
}

.dock-actions {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
  padding-left: 6px;
  border-left: 1px solid var(--ferry-overlay-line, var(--el-border-color-lighter));
}

.dock-icon-btn {
  display: grid;
  place-items: center;
  width: 26px;
  height: 26px;
  padding: 0;
  border: 0;
  border-radius: 50%;
  background: transparent;
  color: var(--el-text-color-regular);
  cursor: pointer;
}
.dock-icon-btn:hover,
.dock-icon-btn.active {
  background: color-mix(in srgb, var(--el-color-primary) 13%, transparent);
  color: var(--el-color-primary);
}

.dock-action-btn {
  height: 26px;
  padding: 0 9px;
  border: 1px solid color-mix(in srgb, var(--el-color-warning) 40%, transparent);
  border-radius: 999px;
  background: color-mix(in srgb, var(--el-color-warning) 13%, transparent);
  color: var(--el-color-warning-dark-2, var(--el-color-warning));
  font-size: 11.5px;
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
}
.dock-action-btn:hover:not(:disabled) {
  background: color-mix(in srgb, var(--el-color-warning) 22%, transparent);
}
.dock-action-btn:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.dock-restore-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 26px;
  padding: 0 11px;
  border: 0;
  border-radius: 999px;
  background: var(--el-color-primary);
  color: var(--ferry-primary-fg, #fff);
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
}
.dock-restore-btn:hover {
  filter: brightness(1.06);
}
.dock-restore-btn .el-icon {
  font-size: 12px;
}

/* ---------------- 只读摘要与多任务切换浮层 ---------------- */
.ferry-dock-popover {
  pointer-events: auto;
  width: min(520px, calc(100vw - 32px));
  padding: 12px 14px;
  border-radius: 16px;
  border: 1px solid var(--ferry-stroke, var(--el-border-color-light));
  background: var(--ferry-surface-raised, var(--el-bg-color-overlay));
  box-shadow:
    0 20px 52px -16px rgb(16 24 40 / .34),
    0 4px 12px -4px rgb(16 24 40 / .14);
  color: var(--el-text-color-primary);
}
html.cg-on .ferry-dock-popover {
  background: var(--ferry-overlay-glass);
  border-color: rgb(255 255 255 / .52);
  -webkit-backdrop-filter: blur(max(18px, calc(24px * var(--cg-blur-k, 1)))) saturate(1.65);
  backdrop-filter: blur(max(18px, calc(24px * var(--cg-blur-k, 1)))) saturate(1.65);
  box-shadow: var(--ferry-overlay-shadow);
}
html.dark.cg-on .ferry-dock-popover {
  border-color: rgb(207 223 255 / .16);
}

.popover-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
}
.popover-ident {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  flex: 1;
}
.popover-ident strong {
  font-size: 13px;
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.popover-badge {
  flex-shrink: 0;
  padding: 1px 7px;
  border-radius: 6px;
  font-size: 11px;
  font-weight: 600;
  color: var(--el-color-primary);
  background: color-mix(in srgb, var(--el-color-primary) 12%, transparent);
}
.popover-badge.danger {
  color: var(--el-color-danger);
  background: color-mix(in srgb, var(--el-color-danger) 14%, transparent);
}
.popover-head-ops {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-shrink: 0;
}
.popover-mini-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 24px;
  padding: 0 9px;
  border: 1px solid var(--ferry-overlay-line, var(--el-border-color));
  border-radius: 999px;
  background: var(--ferry-overlay-section-fill);
  color: var(--el-text-color-regular);
  font-size: 11.5px;
  font-weight: 500;
  cursor: pointer;
}
.popover-mini-btn:hover:not(:disabled) {
  color: var(--el-text-color-primary);
  border-color: var(--el-color-primary-light-5);
}
.popover-mini-btn.primary {
  border-color: transparent;
  background: var(--el-color-primary);
  color: var(--ferry-primary-fg, #fff);
}
.popover-mini-btn:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}
.popover-sub {
  margin: 6px 0 0;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.popover-code {
  margin: 8px 0 0;
  padding: 8px 10px;
  max-height: 210px;
  overflow: auto;
  border-radius: 9px;
  border: 1px solid var(--ferry-overlay-line, var(--el-border-color-lighter));
  background: var(--el-fill-color-extra-light);
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-word;
  user-select: text;
}
html.cg-on .popover-code {
  background: var(--ferry-overlay-section-fill);
}
.popover-foot-note {
  margin: 8px 0 0;
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
}

.dock-list-popover {
  width: min(440px, calc(100vw - 32px));
}
.dock-list {
  list-style: none;
  margin: 8px 0 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 5px;
}
.dock-list-item {
  width: 100%;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 10px;
  border: 1px solid var(--ferry-overlay-line, var(--el-border-color-lighter));
  border-radius: 10px;
  background: var(--ferry-overlay-section-fill);
  color: inherit;
  text-align: left;
  cursor: pointer;
}
.dock-list-item:hover {
  border-color: var(--el-color-primary-light-5);
  background: color-mix(in srgb, var(--el-color-primary) 7%, var(--ferry-overlay-section-fill));
}
.dock-list-copy {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
  flex: 1;
}
.dock-list-top {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}
.dock-list-title {
  font-size: 12.5px;
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dock-list-sub {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
</style>
