<script setup lang="ts">
// 首次安装打开桌面版时的欢迎配置引导：让用户自由挑主题、界面质感与 AI 助手流式回答样式；
// 可随时点「跳过，使用默认」直接进入工作台，后续仍可在「设置 → 界面」里随时修改。
import { ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { appSettings, applyTheme, saveSettings } from '../state'
import { THEMES, type ThemeSetting } from '../theme'
import { appIconPath } from '../appIcon'
import { glass } from '../glass/runtime'
import { setParticles } from '../fx/dialogParticles'
import { DEFAULT_AI_STREAM_EFFECT, normalizeAiStreamEffect, type AiStreamEffect } from '../aiStreamEffect'
import type { AppSettings } from '../ferry'
import FerryLogo from './FerryLogo.vue'
import GlassToggle from './glass/GlassToggle.vue'
import AiStreamEffectPicker from './AiStreamEffectPicker.vue'

const props = defineProps<{
  /** 从「设置 → 界面」主动重新打开预览引导：取消/跳过时不重置用户已有设置 */
  revisit?: boolean
}>()
const emit = defineEmits<{ close: [] }>()

const visible = ref(true)
const step = ref<0 | 1>(0)
const saving = ref(false)
let committed = false

const initial = appSettings.value
const theme = ref<ThemeSetting>(initial?.ui.theme ?? 'system')
const glassOn = ref<boolean>(initial?.ui.glass !== false)
const particlesOn = ref<boolean>(initial?.ui.particles !== false)
const streamEffect = ref<AiStreamEffect>(normalizeAiStreamEffect(initial?.ui.aiStreamEffect))

// 实时预览主题、液态玻璃与粒子特效
watch(theme, (t) => applyTheme(t, { preview: true }))
watch(glassOn, (on) => { glass.enabled = on })
watch(particlesOn, (on) => setParticles(on))

function restorePreview(toDefaults = false) {
  if (committed) return
  if (toDefaults && !props.revisit) {
    applyTheme('system')
    glass.enabled = true
    setParticles(true)
    return
  }
  const saved = appSettings.value
  if (!saved) return
  applyTheme(saved.ui.theme)
  glass.enabled = saved.ui.glass !== false
  setParticles(saved.ui.particles !== false)
}

async function persist(useDefaults: boolean) {
  if (saving.value) return
  if (useDefaults && props.revisit) {
    restorePreview(false)
    visible.value = false
    return
  }
  const base = appSettings.value
  if (!base) {
    committed = true
    visible.value = false
    return
  }
  saving.value = true
  try {
    const next: AppSettings = JSON.parse(JSON.stringify(base))
    if (useDefaults) {
      next.ui.theme = 'system'
      next.ui.glass = true
      next.ui.particles = true
      next.ui.aiStreamEffect = DEFAULT_AI_STREAM_EFFECT
    } else {
      next.ui.theme = theme.value
      next.ui.glass = glassOn.value
      next.ui.particles = particlesOn.value
      next.ui.aiStreamEffect = streamEffect.value
    }
    next.ui.onboardingDone = true
    await saveSettings(next)
    committed = true
    visible.value = false
  } catch (e) {
    ElMessage.error(`保存偏好失败：${(e as Error).message}`)
  } finally {
    saving.value = false
  }
}

function onDialogClose() {
  if (committed) return
  if (props.revisit) {
    restorePreview(false)
    return
  }
  // 首次启动直接点右上角关闭或按 Esc：按「跳过，使用默认」静默落盘，避免下次再弹
  restorePreview(true)
  const base = appSettings.value
  if (base && !base.ui.onboardingDone) {
    const next: AppSettings = JSON.parse(JSON.stringify(base))
    next.ui.theme = 'system'
    next.ui.glass = true
    next.ui.particles = true
    next.ui.aiStreamEffect = DEFAULT_AI_STREAM_EFFECT
    next.ui.onboardingDone = true
    void saveSettings(next).catch(() => undefined)
  }
}
function beforeClose(done: () => void) {
  if (!saving.value) done()
}
</script>

<template>
  <el-dialog
    v-model="visible"
    width="min(760px, 94vw)"
    top="6vh"
    class="welcome-setup-dialog"
    append-to-body
    :close-on-click-modal="false"
    :close-on-press-escape="!saving"
    :show-close="!saving"
    :before-close="beforeClose"
    @close="onDialogClose"
    @closed="emit('close')"
  >
    <template #header>
      <div class="setup-head">
        <FerryLogo class="setup-logo" />
        <div class="setup-head-text">
          <div class="setup-title">欢迎使用 Ferry</div>
          <div class="muted small">花 15 秒选好顺眼的外观与 AI 回答动效，也可以随时跳过使用默认配置</div>
        </div>
        <div class="setup-steps" aria-label="引导步骤">
          <button type="button" data-glass-motion="local" class="step-pill" :class="{ active: step === 0 }" @click="step = 0">1. 外观主题</button>
          <button type="button" data-glass-motion="local" class="step-pill" :class="{ active: step === 1 }" @click="step = 1">2. AI 流式动效</button>
        </div>
      </div>
    </template>

    <div v-if="step === 0" class="setup-body">
      <div class="setup-section">
        <div class="setup-label">选择界面主题（点选立即实时预览）</div>
        <div class="theme-picker" role="radiogroup" aria-label="界面主题">
          <button
            type="button"
            role="radio"
            data-glass-motion="local"
            class="theme-card"
            :class="{ active: theme === 'system' }"
            :aria-checked="theme === 'system'"
            @click="theme = 'system'"
          >
            <span class="theme-system-badge" aria-hidden="true">
              <img :src="appIconPath('light')" alt="" class="half-light" />
              <img :src="appIconPath('dark')" alt="" class="half-dark" />
            </span>
            <span class="theme-meta">
              <span class="theme-name">跟随系统</span>
              <span class="theme-desc">按系统浅色 / 深色自动切换</span>
            </span>
          </button>
          <button
            v-for="item in THEMES"
            :key="item.id"
            type="button"
            role="radio"
            data-glass-motion="local"
            class="theme-card"
            :class="{ active: theme === item.id }"
            :aria-checked="theme === item.id"
            @click="theme = item.id"
          >
            <img class="theme-icon" :src="appIconPath(item.id)" alt="" aria-hidden="true" draggable="false" />
            <span class="theme-meta">
              <span class="theme-name">{{ item.label }}</span>
              <span class="theme-desc">{{ item.summary }}</span>
            </span>
            <span class="theme-swatches" aria-hidden="true">
              <i :style="{ background: item.swatches.page }" />
              <i :style="{ background: item.swatches.surface }" />
              <i :style="{ background: item.swatches.primary }" />
            </span>
          </button>
        </div>
      </div>

      <div class="setup-section setup-toggles">
        <div class="setup-label">界面质感与动效</div>
        <div class="toggle-grid">
          <div class="toggle-item">
            <GlassToggle v-model="glassOn">液态玻璃材质与弹性交互</GlassToggle>
            <div class="muted small">半透明磨砂顶栏、抽屉与浮层（老旧设备可关闭）</div>
          </div>
          <div class="toggle-item">
            <GlassToggle v-model="particlesOn">弹窗粒子进出场动画</GlassToggle>
            <div class="muted small">对话框与弹出菜单带细微粒子收拢散开效果</div>
          </div>
        </div>
      </div>
    </div>

    <div v-else class="setup-body">
      <div class="setup-section">
        <div class="setup-label">选择 AI 助手的流式回答与思考过程样式（默认「激光蚀刻」）</div>
        <AiStreamEffectPicker v-model="streamEffect" />
        <div class="muted small setup-tip">
          自动适配不同模型的吐字速度（慢速推理、极速 Flash 与中转攒包均能平滑呈现）。AI 模型与 API Key 可在进入后于「设置 → AI 助手」随时添加。
        </div>
      </div>
    </div>

    <template #footer>
      <div class="setup-footer">
        <el-button text :disabled="saving" @click="persist(true)">
          {{ revisit ? '取消' : '跳过，使用默认' }}
        </el-button>
        <div class="setup-footer-right">
          <el-button v-if="step === 1" :disabled="saving" @click="step = 0">上一步</el-button>
          <el-button v-if="step === 0" type="primary" :disabled="saving" @click="step = 1">下一步：AI 动效</el-button>
          <el-button v-else type="primary" :loading="saving" @click="persist(false)">完成并开始使用</el-button>
        </div>
      </div>
    </template>
  </el-dialog>
</template>

<style scoped>
.setup-head {
  display: flex;
  align-items: center;
  gap: 12px;
  text-align: left;
  flex-wrap: wrap;
}
.setup-logo {
  width: 36px;
  height: 36px;
  flex-shrink: 0;
}
.setup-head-text {
  flex: 1;
  min-width: 200px;
}
.setup-title {
  font-size: 17px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  line-height: 1.3;
}
.setup-steps {
  display: inline-flex;
  gap: 6px;
}
.step-pill {
  padding: 4px 10px;
  border-radius: 999px;
  border: 1px solid var(--el-border-color);
  background: var(--el-fill-color-extra-light);
  color: var(--el-text-color-secondary);
  font-size: 12px;
  cursor: pointer;
}
.step-pill.active {
  border-color: var(--el-color-primary);
  background: var(--el-color-primary-light-9);
  color: var(--el-color-primary);
  font-weight: 600;
}
.setup-body {
  display: flex;
  flex-direction: column;
  gap: 16px;
}
.setup-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.setup-label {
  font-size: 13px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.theme-picker {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(200px, 1fr));
  gap: 8px;
}
.theme-card {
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
  transition: none;
}
.theme-card:hover {
  border-color: var(--el-color-primary-light-3);
}
.theme-card:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: 2px;
}
.theme-card.active {
  border-color: var(--el-color-primary);
  background: var(--el-color-primary-light-9);
  box-shadow: 0 0 0 1px color-mix(in srgb, var(--el-color-primary) 26%, transparent);
}
.theme-icon,
.theme-system-badge {
  width: 28px;
  height: 28px;
  flex-shrink: 0;
  border-radius: 7px;
  overflow: hidden;
  display: block;
}
.theme-system-badge {
  position: relative;
}
.theme-system-badge img {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  display: block;
}
.theme-system-badge .half-dark {
  clip-path: polygon(50% 0, 100% 0, 100% 100%, 50% 100%);
}
.theme-meta {
  display: flex;
  flex-direction: column;
  min-width: 0;
  flex: 1;
  line-height: 1.35;
}
.theme-name {
  font-size: 13px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.theme-card.active .theme-name {
  color: var(--el-color-primary);
}
.theme-desc {
  font-size: 11px;
  color: var(--el-text-color-secondary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.theme-swatches {
  display: inline-flex;
  gap: 3px;
  flex-shrink: 0;
}
.theme-swatches i {
  width: 8px;
  height: 16px;
  border-radius: 3px;
  border: 1px solid rgb(128 128 128 / 0.25);
  display: block;
}
.setup-toggles {
  padding-top: 8px;
  border-top: 1px solid var(--ferry-stroke);
}
.toggle-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(240px, 1fr));
  gap: 10px 16px;
}
.toggle-item {
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.setup-tip {
  margin-top: 2px;
  line-height: 1.55;
}
.setup-footer {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.setup-footer-right {
  display: flex;
  align-items: center;
  gap: 8px;
}
.small {
  font-size: 12px;
}
</style>

<style>
.welcome-setup-dialog .el-dialog__header {
  padding-inline: var(--ferry-overlay-space) 52px;
  text-align: left;
}
</style>
