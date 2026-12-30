<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Minus } from '@element-plus/icons-vue'
import {
  removeDockPrompt,
  rolloutContinueRequest,
  setContinueDialogMounted,
  settleRolloutContinue,
  upsertDockPrompt,
} from '../pendingPrompts'
import { drawerOpen } from '../state'

const DOCK_ID = 'rollout-continue'
const SWITCH_GUARD_MS = 500
const minimized = ref(false)
const shown = ref(rolloutContinueRequest.value)
const switchGuardActive = ref(false)
let switchGuardTimer: number | undefined

function clearSwitchGuard() {
  if (switchGuardTimer !== undefined) {
    window.clearTimeout(switchGuardTimer)
    switchGuardTimer = undefined
  }
  switchGuardActive.value = false
}

function armSwitchGuard() {
  clearSwitchGuard()
  switchGuardActive.value = true
  switchGuardTimer = window.setTimeout(() => {
    switchGuardActive.value = false
    switchGuardTimer = undefined
  }, SWITCH_GUARD_MS)
}

onMounted(() => setContinueDialogMounted(true))
onBeforeUnmount(() => {
  setContinueDialogMounted(false)
  clearSwitchGuard()
  removeDockPrompt(DOCK_ID)
})

watch(rolloutContinueRequest, (req, prev) => {
  if (req) {
    const switchedHead = !!prev && prev.id !== req.id
    shown.value = req
    minimized.value = false
    removeDockPrompt(DOCK_ID)
    if (switchedHead) armSwitchGuard()
    else clearSwitchGuard()
  } else {
    minimized.value = false
    clearSwitchGuard()
    removeDockPrompt(DOCK_ID)
  }
})

function syncDock() {
  const req = rolloutContinueRequest.value
  if (!req || !minimized.value) {
    removeDockPrompt(DOCK_ID)
    return
  }
  upsertDockPrompt({
    id: DOCK_ID,
    kind: 'rollout-continue',
    badge: '灰度部署',
    title: '继续部署其余服务器？',
    subtitle: '首批服务器已上线，正在等待你确认',
    previewTitle: '继续部署？',
    previewLines: [req.msg],
    onRestore: () => {
      minimized.value = false
      removeDockPrompt(DOCK_ID)
    },
  })
}

watch([minimized, rolloutContinueRequest], syncDock)

function minimize(openTasks = false) {
  if (!rolloutContinueRequest.value) return
  minimized.value = true
  if (openTasks) drawerOpen.value = true
}

function answer(yes: boolean, expectedId?: number) {
  if (switchGuardActive.value) return
  const req = rolloutContinueRequest.value
  if (!req || !expectedId || req.id !== expectedId) return
  if (!shown.value || shown.value.id !== req.id) return
  minimized.value = false
  clearSwitchGuard()
  removeDockPrompt(DOCK_ID)
  settleRolloutContinue(req.id, yes)
}
</script>

<template>
  <el-dialog
    :model-value="!!rolloutContinueRequest && !minimized"
    width="500px"
    class="ferry-prompt-modal"
    :close-on-click-modal="false"
    :close-on-press-escape="false"
    :show-close="false"
    align-center
    append-to-body
    @keydown.esc.stop.prevent="minimize(false)"
  >
    <template #header>
      <div class="prompt-head">
        <span class="el-dialog__title">继续部署？</span>
        <el-button
          text
          size="small"
          class="prompt-min-btn"
          :icon="Minus"
          title="暂时收起去查看首批服务器状态或日志，不会停下部署 (Esc)"
          @click="minimize(false)"
        >
          暂时收起
        </el-button>
      </div>
    </template>
    <template v-if="shown">
      <p class="continue-msg">{{ shown.msg }}</p>
      <p class="muted small">可以先点击「暂时收起」或「去任务面板看日志」核对首批服务器运行状态，再从顶部悬浮条回来确认。</p>
    </template>
    <template #footer>
      <el-button @click="minimize(true)">去任务面板查看</el-button>
      <el-button :disabled="switchGuardActive || !shown" @click="answer(false, shown?.id)">停下</el-button>
      <el-button type="primary" :disabled="switchGuardActive || !shown" @click="answer(true, shown?.id)">继续部署</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.prompt-head {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  min-height: 28px;
}
.prompt-min-btn {
  position: absolute;
  right: 14px;
  top: 15px;
}
.continue-msg {
  margin: 0 0 8px;
  white-space: pre-wrap;
  line-height: 1.65;
  color: var(--el-text-color-primary);
}
.small {
  margin: 0;
  font-size: 12px;
  line-height: 1.6;
}
</style>
