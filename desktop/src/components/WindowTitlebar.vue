<script setup lang="ts">
// 自绘一体化窗口栏：
// - Windows / Linux：浮于窗口顶部 28px，左图标栏与侧栏直接通顶不留空白；主工作区上方为透明拖拽区，
//   右上角为极简柔和的最小化/最大化/关闭按钮（仅按钮本体变色，不触发全局玻璃方框）；支持顶部 3px 拉伸与右键系统菜单；
// - macOS：配合 TitleBarStyle::Overlay 保留 36px 统一顶栏表面避开左上角红绿灯。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { invoke } from '@tauri-apps/api/core'
import { getCurrentWindow } from '@tauri-apps/api/window'
import { isTauri } from '../platform'
import { isMac } from '../os'

const maximized = ref(false)
const focused = ref(true)

const cleanups: Array<() => void> = []
let resizeSyncTimer: number | undefined

async function syncMaximized() {
  if (!isTauri) return
  try {
    maximized.value = await getCurrentWindow().isMaximized()
  } catch { /* 测试或窗口已关闭时忽略 */ }
}

function scheduleMaximizedSync() {
  if (resizeSyncTimer !== undefined) window.clearTimeout(resizeSyncTimer)
  resizeSyncTimer = window.setTimeout(() => {
    resizeSyncTimer = undefined
    void syncMaximized()
  }, 60)
}

function onWindowFocus() {
  focused.value = true
}

function onWindowBlur() {
  focused.value = false
}

onMounted(async () => {
  if (typeof document !== 'undefined') {
    document.documentElement.classList.add('ferry-custom-titlebar')
    document.documentElement.classList.toggle('ferry-titlebar-mac', isMac)
  }
  if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
    window.addEventListener('focus', onWindowFocus)
    window.addEventListener('blur', onWindowBlur)
    cleanups.push(() => {
      window.removeEventListener('focus', onWindowFocus)
      window.removeEventListener('blur', onWindowBlur)
    })
  }
  if (!isTauri) return
  try {
    const win = getCurrentWindow()
    const [isMax, isFoc] = await Promise.all([
      win.isMaximized?.().catch(() => false),
      win.isFocused?.().catch(() => true),
    ])
    maximized.value = Boolean(isMax)
    focused.value = isFoc !== false
    if (typeof win.onResized === 'function') {
      const unlistenResize = await win.onResized(() => scheduleMaximizedSync())
      cleanups.push(unlistenResize)
    }
    if (typeof win.onFocusChanged === 'function') {
      const unlistenFocus = await win.onFocusChanged(({ payload }) => {
        focused.value = payload
      })
      cleanups.push(unlistenFocus)
    }
  } catch { /* 测试环境或旧版本忽略 */ }
})

onBeforeUnmount(() => {
  if (resizeSyncTimer !== undefined) {
    window.clearTimeout(resizeSyncTimer)
    resizeSyncTimer = undefined
  }
  while (cleanups.length) {
    try { cleanups.pop()?.() } catch { /* 忽略清理异常 */ }
  }
  if (typeof document !== 'undefined') {
    document.documentElement.classList.remove('ferry-custom-titlebar', 'ferry-titlebar-mac')
  }
})

function minimize() {
  if (!isTauri) return
  void getCurrentWindow().minimize?.().catch(() => {})
}

async function toggleMaximize() {
  if (!isTauri) return
  try {
    const win = getCurrentWindow()
    await win.toggleMaximize?.()
    maximized.value = Boolean(await win.isMaximized?.().catch(() => !maximized.value))
  } catch { /* 忽略 */ }
}

function closeWindow() {
  if (!isTauri) return
  void getCurrentWindow().close?.().catch(() => {})
}

function startResize(direction: 'North' | 'NorthWest' | 'NorthEast', event: PointerEvent) {
  if (!isTauri || isMac || maximized.value || event.button !== 0) return
  void getCurrentWindow().startResizeDragging?.(direction).catch(() => {})
}

function onContextMenu() {
  if (!isTauri || isMac) return
  void invoke('show_window_menu').catch(() => {})
}
</script>

<template>
  <header
    class="win-titlebar"
    :class="{ mac: isMac, unfocused: !focused, maximized }"
    :data-tauri-drag-region="isMac ? 'deep' : undefined"
  >
    <template v-if="!isMac && !maximized">
      <div
        class="resize-edge resize-nw"
        data-tauri-drag-region="false"
        @pointerdown.prevent="startResize('NorthWest', $event)"
      />
      <div
        class="resize-edge resize-n"
        data-tauri-drag-region="false"
        @pointerdown.prevent="startResize('North', $event)"
      />
      <div
        class="resize-edge resize-ne"
        data-tauri-drag-region="false"
        @pointerdown.prevent="startResize('NorthEast', $event)"
      />
    </template>

    <template v-if="!isMac">
      <div
        class="tb-drag"
        data-tauri-drag-region="deep"
        aria-hidden="true"
        @contextmenu.prevent="onContextMenu"
      />
      <div class="tb-controls" data-tauri-drag-region="false">
        <button
          type="button"
          class="tb-btn tb-min"
          tabindex="-1"
          aria-label="最小化"
          title="最小化"
          @click="minimize"
        >
          <svg viewBox="0 0 12 12" fill="none" aria-hidden="true">
            <path d="M2.25 6.25h7.5" stroke="currentColor" stroke-width="1.3" stroke-linecap="round" />
          </svg>
        </button>
        <button
          type="button"
          class="tb-btn tb-max"
          tabindex="-1"
          :aria-label="maximized ? '还原窗口' : '最大化'"
          :title="maximized ? '还原窗口' : '最大化'"
          @click="toggleMaximize"
        >
          <svg v-if="!maximized" viewBox="0 0 12 12" fill="none" aria-hidden="true">
            <rect x="2.25" y="2.25" width="7.5" height="7.5" rx="1.6" stroke="currentColor" stroke-width="1.25" />
          </svg>
          <svg v-else viewBox="0 0 12 12" fill="none" aria-hidden="true">
            <rect x="2" y="3.75" width="6.25" height="6.25" rx="1.35" stroke="currentColor" stroke-width="1.2" />
            <path d="M4.1 3.75V3.1c0-.6.5-1.1 1.1-1.1h3.7c.6 0 1.1.5 1.1 1.1v3.7c0 .6-.5 1.1-1.1 1.1h-.65" stroke="currentColor" stroke-width="1.2" stroke-linecap="round" />
          </svg>
        </button>
        <button
          type="button"
          class="tb-btn tb-close"
          tabindex="-1"
          aria-label="关闭"
          title="关闭"
          @click="closeWindow"
        >
          <svg viewBox="0 0 12 12" fill="none" aria-hidden="true">
            <path d="M2.85 2.85l6.3 6.3M9.15 2.85l-6.3 6.3" stroke="currentColor" stroke-width="1.3" stroke-linecap="round" />
          </svg>
        </button>
      </div>
    </template>

    <template v-else>
      <div class="tb-mac-bar" aria-hidden="true" />
    </template>
  </header>
</template>

<style scoped>
/* Windows / Linux：悬浮于顶部的透明交互层，左侧图标栏与侧栏区透传点击，保证 Logo 与侧栏卡片直达顶部 */
.win-titlebar {
  position: fixed;
  top: 0;
  left: 0;
  right: 0;
  z-index: 2147482000;
  height: var(--ferry-titlebar-h, 28px);
  pointer-events: none;
  user-select: none;
  -webkit-user-select: none;
  color: var(--el-text-color-secondary);
}

/* macOS：原生红绿灯位于左上，保留常规流 36px 统一主题顶栏避免竖线穿过绿色按钮 */
.win-titlebar.mac {
  position: relative;
  z-index: 1600;
  flex: none;
  display: flex;
  align-items: stretch;
  width: 100%;
  pointer-events: auto;
  background: var(--ferry-rail-bg);
}

.win-titlebar.mac::after {
  content: '';
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  height: 1px;
  background: var(--el-border-color-lighter);
  pointer-events: none;
}

.tb-mac-bar {
  flex: 1;
  min-width: 0;
}

.tb-drag {
  position: absolute;
  top: 0;
  left: var(--ferry-side, 286px);
  right: 112px;
  height: 100%;
  pointer-events: auto;
}

/* 模态弹层或抽屉打开时，整个顶部 28px 均可直接拖拽窗口 */
:global(html.cg-modal-open) .tb-drag {
  left: 0;
}

.tb-controls {
  position: absolute;
  top: 0;
  right: 0;
  height: 100%;
  display: flex;
  align-items: stretch;
  gap: 3px;
  padding: 0 6px 0 4px;
  pointer-events: auto;
}

/* 最大化时把关闭按钮的不可见点击热区向右延伸至屏幕角落，视觉圆角胶囊保持与非最大化完全一致 */
.win-titlebar.maximized .tb-controls {
  padding-right: 0;
}

.tb-btn {
  position: relative;
  width: 32px;
  height: 100%;
  padding: 0;
  border: 0;
  background: transparent;
  background-image: none;
  box-shadow: none;
  color: var(--el-text-color-secondary);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  cursor: default;
  outline: none;
  transition: color 140ms ease, opacity 160ms ease;
}

.win-titlebar.maximized .tb-btn.tb-close {
  width: 38px;
  padding-right: 6px;
}

.tb-btn::before {
  content: '';
  position: absolute;
  inset: 3px 0;
  border-radius: 6px;
  background: transparent;
  transition: background-color 140ms ease, transform 90ms ease;
}

.win-titlebar.maximized .tb-btn.tb-close::before {
  inset: 3px 6px 3px 0;
}

:global(html.cg-modal-open) .tb-btn {
  color: var(--el-text-color-regular);
}

.tb-btn svg {
  position: relative;
  z-index: 1;
  width: 11px;
  height: 11px;
  transition: transform 90ms ease;
}

.tb-btn:hover {
  color: var(--el-text-color-primary);
  background: transparent;
  background-image: none;
  box-shadow: none;
}

.tb-btn:hover::before {
  background: color-mix(in srgb, var(--el-text-color-primary) 8%, transparent);
}

:global(html.dark) .tb-btn:hover::before {
  background: color-mix(in srgb, var(--el-text-color-primary) 11%, transparent);
}

.tb-btn:active::before {
  background: color-mix(in srgb, var(--el-text-color-primary) 14%, transparent);
}

:global(html.dark) .tb-btn:active::before {
  background: color-mix(in srgb, var(--el-text-color-primary) 16%, transparent);
}

.tb-btn:active svg {
  transform: scale(0.92);
}

.tb-btn.tb-close:hover {
  color: #ffffff;
  background: transparent;
  background-image: none;
  box-shadow: none;
}

.tb-btn.tb-close:hover::before {
  background: color-mix(in srgb, var(--el-color-danger) 86%, #8b1a1a);
}

.tb-btn.tb-close:active {
  color: #ffffff;
}

.tb-btn.tb-close:active::before {
  background: color-mix(in srgb, var(--el-color-danger) 74%, #450a0a);
}

.tb-btn:focus-visible::before {
  box-shadow: 0 0 0 2px var(--el-color-primary);
}

.win-titlebar.unfocused .tb-btn {
  opacity: 0.48;
}

.win-titlebar.unfocused .tb-btn:hover {
  opacity: 1;
}

/* 非最大化时的全宽顶部 3px 缩放热区（与左/右/底部原生 DWM 边框互补） */
.resize-edge {
  position: absolute;
  top: 0;
  z-index: 3;
  pointer-events: auto;
}

.resize-n {
  left: 8px;
  right: 8px;
  height: 3px;
  cursor: ns-resize;
}

.resize-nw {
  left: 0;
  width: 8px;
  height: 6px;
  cursor: nwse-resize;
}

.resize-ne {
  right: 0;
  width: 8px;
  height: 6px;
  cursor: nesw-resize;
}
</style>
