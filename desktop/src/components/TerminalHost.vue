<script setup lang="ts">
// 终端窗口：停靠在主界面下方，可以开多个标签、拖动上边调高度、铺满窗口、收起（收起后终端保持连接）。
import { computed, defineAsyncComponent, onBeforeUnmount, ref, watch } from 'vue'
import { ElMessageBox } from 'element-plus'
import { Close, Connection, FullScreen, Minus, Monitor, Plus, ScaleToOriginal } from '@element-plus/icons-vue'
import { activeTerminal, addTerminal, removeTerminal, resolvedTheme, terminalHeight, terminalShown, terminals, type TermTab } from '../state'
import { themeDef } from '../theme'
import GlassButton from './glass/GlassButton.vue'

// 用到时才加载（编辑器、终端、AI 助手和各个对话框不放进启动时加载的代码里）
const TerminalView = defineAsyncComponent(() => import('./TerminalView.vue'))

const termHostStyle = computed(() => {
  const pal = themeDef(resolvedTheme.value).terminal
  return {
    '--term-bg': pal.background,
    '--term-fg': pal.foreground,
    '--term-status-bg': pal.statusBg,
    '--term-status-border': pal.statusBorder,
    '--term-status-text': pal.statusText,
  }
})

const full = ref(false)
const broadcast = ref(false)
const current = computed(() => terminals.find((t) => t.id === activeTerminal.value))
const canBroadcast = computed(() => terminals.length > 1)
const broadcastActive = computed(() => broadcast.value && canBroadcast.value)

watch(canBroadcast, (ok) => {
  if (!ok) broadcast.value = false
})

type TermRef = { focus?: () => void; sendInput?: (data: string) => void }
const termRefs = new Map<number, TermRef>()
function setTermRef(id: number, el: unknown) {
  if (el) termRefs.set(id, el as TermRef)
  else termRefs.delete(id)
}

function onBroadcastInput(data: string) {
  for (const t of terminals) {
    if (t.state === 'open') {
      termRefs.get(t.id)?.sendInput?.(data)
    }
  }
}

async function close(t: TermTab) {
  if (t.state === 'open') {
    try {
      // 工作台本身固定在窗口内，只滚动内部区域；确认时不改 body 的宽度或滚动状态。
      await ElMessageBox.confirm(`关闭 ${t.title} 的终端？里面正在运行的命令会被结束。`, '关闭终端', { type: 'warning', confirmButtonText: '关闭', lockScroll: false })
    } catch {
      return
    }
  }
  removeTerminal(t.id)
}

function another() {
  if (current.value) addTerminal(current.value.config, current.value.target)
}

// 拖动上边调整高度
let stopActiveDrag: (() => void) | undefined
function clampHeight(h: number) {
  return Math.round(Math.min(Math.max(h, 160), Math.max(160, window.innerHeight - 120)))
}
function startDrag(e: PointerEvent) {
  if (full.value || e.button !== 0) return
  e.preventDefault()
  stopActiveDrag?.()
  const el = e.currentTarget as HTMLElement | null
  const pointerId = e.pointerId
  try { el?.setPointerCapture?.(pointerId) } catch { /* ignore */ }
  const startY = e.clientY
  const startH = terminalHeight.value
  document.body.style.userSelect = 'none'
  const onMove = (ev: PointerEvent) => {
    if (ev.pointerId !== pointerId) return
    if ((ev.buttons & 1) === 0) { stop(); return }
    terminalHeight.value = clampHeight(startH + startY - ev.clientY)
  }
  const stop = () => {
    stopActiveDrag = undefined
    try { if (el?.hasPointerCapture?.(pointerId)) el.releasePointerCapture(pointerId) } catch { /* ignore */ }
    if (typeof window !== 'undefined') {
      window.removeEventListener('pointermove', onMove)
      window.removeEventListener('pointerup', stop)
      window.removeEventListener('pointercancel', stop)
      window.removeEventListener('blur', stop)
    }
    document.body.style.userSelect = ''
  }
  stopActiveDrag = stop
  window.addEventListener('pointermove', onMove)
  window.addEventListener('pointerup', stop)
  window.addEventListener('pointercancel', stop)
  window.addEventListener('blur', stop)
}
function onWindowResize() {
  const clamped = clampHeight(terminalHeight.value)
  if (clamped !== terminalHeight.value) terminalHeight.value = clamped
}
function stopDrag() {
  stopActiveDrag?.()
}
if (typeof window !== 'undefined') window.addEventListener('resize', onWindowResize, { passive: true })
onBeforeUnmount(() => {
  stopDrag()
  if (typeof window !== 'undefined') window.removeEventListener('resize', onWindowResize)
})
</script>

<template>
  <div v-show="terminalShown && terminals.length" class="term-host" :class="{ full }" :style="[termHostStyle, full ? {} : { height: terminalHeight + 'px' }]">
    <div class="drag" @pointerdown="startDrag" />
    <div class="term-head">
      <div class="tabs">
        <div
          v-for="t in terminals"
          :key="t.id"
          class="tab"
          :class="{ active: t.id === activeTerminal }"
          @click="activeTerminal = t.id"
          @mousedown.middle.prevent="close(t)"
        >
          <span class="led" :class="t.state" />
          <span class="title">{{ t.title }}</span>
          <button type="button" class="terminal-tab-close" :aria-label="`关闭${t.title}`" @click.stop="close(t)"><el-icon><Close /></el-icon></button>
        </div>
        <el-tooltip :show-after="HOVER_DELAY" content="再开一个终端，连到同一台服务器" placement="bottom">
          <el-button text size="small" :icon="Plus" class="head-btn" @click="another" />
        </el-tooltip>
      </div>
      <el-tooltip
        v-if="canBroadcast"
        :show-after="HOVER_DELAY"
        :content="broadcastActive ? '广播输入已开启：按键与常用命令会同步发送到所有已连接的终端标签，点击关闭' : '将键盘输入同步广播到所有已连接的终端标签'"
        placement="bottom"
      >
        <el-button
          text
          size="small"
          :icon="Connection"
          class="head-btn broadcast-btn"
          :class="{ on: broadcastActive }"
          @click="broadcast = !broadcast"
        >
          {{ broadcastActive ? '广播中' : '广播输入' }}
        </el-button>
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" :content="full ? '还原' : '铺满窗口'" placement="bottom">
        <el-button text size="small" :icon="full ? ScaleToOriginal : FullScreen" class="head-btn" @click="full = !full" />
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" content="收起（终端保持连接，点右下角的「终端」再打开）" placement="bottom">
        <el-button text size="small" :icon="Minus" class="head-btn" @click="terminalShown = false" />
      </el-tooltip>
    </div>
    <div class="term-body">
      <TerminalView
        v-for="t in terminals"
        v-show="t.id === activeTerminal"
        :key="t.id"
        :ref="(el) => setTermRef(t.id, el)"
        :tab="t"
        :active="terminalShown && t.id === activeTerminal"
        :broadcast="broadcastActive"
        @broadcast-input="onBroadcastInput"
      />
    </div>
  </div>
  <GlassButton v-if="!terminalShown && terminals.length" :icon="Monitor" class="term-pill" @click="terminalShown = true">
    终端（{{ terminals.length }}）
  </GlassButton>
</template>

<style scoped>
.term-host {
  position: fixed;
  left: var(--ferry-side, 264px);
  right: 0;
  bottom: 0;
  z-index: 1500;
  max-height: calc(100vh - var(--ferry-titlebar-h, 0px) - 40px);
  display: flex;
  flex-direction: column;
  background: var(--term-bg, #1e1e1e);
  border-top: 1px solid var(--term-status-border, #333);
  box-shadow: 0 -4px 16px rgba(0, 0, 0, 0.25);
}
.term-host.full {
  left: 0;
  top: var(--ferry-titlebar-h, 0px);
  max-height: none;
}
.drag {
  position: absolute;
  top: -3px;
  left: 0;
  right: 0;
  height: 6px;
  cursor: ns-resize;
  z-index: 1;
}
.full .drag {
  display: none;
}
.term-head {
  display: flex;
  align-items: center;
  height: 32px;
  padding: 0 6px;
  background: var(--term-status-bg, #252526);
  color: var(--term-status-text, #ccc);
  --cg-action-surface: rgb(255 255 255);
  --cg-action-tint: 10%;
  --cg-action-highlight: rgb(255 255 255 / .18);
  --el-text-color-regular: var(--term-fg, #e5e7eb);
  --el-text-color-primary: var(--term-fg, #f3f4f6);
  --el-fill-color-light: rgb(255 255 255 / .1);
  --el-fill-color: rgb(255 255 255 / .14);
}
.tabs {
  flex: 1;
  display: flex;
  align-items: center;
  gap: 2px;
  min-width: 0;
  overflow-x: auto;
  overflow-y: hidden;
}
.tab {
  display: flex;
  align-items: center;
  gap: 6px;
  height: 26px;
  padding: 0 8px 0 10px;
  border-radius: 4px 4px 0 0;
  font-size: 13px;
  cursor: pointer;
  white-space: nowrap;
  color: var(--term-status-text, #aaa);
}
.tab:hover {
  background: rgb(255 255 255 / .07);
}
.tab.active {
  background: var(--term-bg, #1e1e1e);
  color: var(--term-fg, #fff);
}
.led {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: #777;
}
.led.open {
  background: #4caf50;
}
.led.connecting {
  background: #e6a23c;
}
.head-btn {
  color: var(--term-status-text, #ccc);
}
.head-btn:hover {
  color: var(--term-fg, #fff);
}
.broadcast-btn.on {
  color: #e6a23c;
  background: rgba(230, 162, 60, 0.16);
}
.term-body {
  flex: 1;
  min-height: 0;
}
.cg-button.term-pill {
  position: fixed;
  right: 16px;
  bottom: 16px;
  z-index: 1500;
}
</style>
