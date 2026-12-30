<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { FolderOpened, Lightning, Monitor, Search } from '@element-plus/icons-vue'
import { filterPaletteItems, PALETTE_KIND_LABEL, type PaletteItem } from '../commandPalette'
import { createSprings } from '../glass/optics'
import { glass, reducedMotion } from '../glass/runtime'

const open = defineModel<boolean>({ required: true })
const props = defineProps<{ items: PaletteItem[] }>()

const query = ref('')
const activeIdx = ref(0)
const inputRef = ref<{ focus: () => void }>()
const listRef = ref<HTMLElement>()
const pillRef = ref<HTMLElement>()
let pillShown = false

const pillSprings = createSprings([{ stiffness: 520, damping: 34, precision: 0.05 }], ([y], [velocity]) => {
  const pill = pillRef.value
  if (!pill) return
  const stretch = 1 + Math.min(0.28, Math.abs(velocity) / 2600)
  pill.style.transform = `translateY(${y.toFixed(2)}px) scaleY(${stretch.toFixed(4)})`
})

onMounted(() => window.addEventListener('keydown', onWindowKeydown))
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onWindowKeydown)
  pillSprings.stop()
})

const results = computed(() => filterPaletteItems(props.items, query.value))

function syncPill(jump = false) {
  const list = listRef.value
  const pill = pillRef.value
  if (!list || !pill || !open.value || !glass.enabled || !results.value.length) {
    pillShown = false
    pillSprings.stop()
    pill?.classList.remove('is-on')
    return
  }
  const activeEl = list.querySelector<HTMLElement>('.palette-item.active')
  if (!activeEl) {
    pillShown = false
    pill.classList.remove('is-on')
    return
  }
  const y = activeEl.offsetTop
  const h = activeEl.offsetHeight
  pill.style.left = `${activeEl.offsetLeft}px`
  pill.style.width = `${activeEl.offsetWidth}px`
  if (pill.style.height !== `${h}px`) pill.style.height = `${h}px`
  if (jump || !pillShown || reducedMotion()) pillSprings.jump(0, y)
  else pillSprings.to(0, y)
  if (!pillShown) {
    pillShown = true
    pill.classList.add('is-on')
  }
}

function onDialogOpened() {
  inputRef.value?.focus()
  syncPill(true)
}

function onWindowKeydown(e: KeyboardEvent) {
  if (!open.value || e.defaultPrevented || e.isComposing || e.keyCode === 229) return
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp' || e.key === 'Enter') {
    onKeydown(e)
  }
}

watch(
  open,
  async (v) => {
    if (!v) {
      pillShown = false
      pillSprings.stop()
      return
    }
    query.value = ''
    activeIdx.value = 0
    await nextTick()
    await nextTick()
    inputRef.value?.focus()
    syncPill(true)
  },
  { immediate: true },
)

watch(results, (list) => {
  if (activeIdx.value >= list.length) activeIdx.value = 0
  void nextTick(() => syncPill(true))
})

watch(activeIdx, () => {
  void nextTick(() => syncPill(false))
})

watch(() => glass.enabled, () => {
  void nextTick(() => syncPill(true))
})

function scrollActiveIntoView() {
  void nextTick(() => {
    listRef.value?.querySelector<HTMLElement>('.palette-item.active')?.scrollIntoView({ block: 'nearest' })
    syncPill(false)
  })
}

function onKeydown(e: KeyboardEvent) {
  if (e.isComposing || e.keyCode === 229) return
  if (e.key === 'ArrowDown') {
    e.preventDefault()
    if (results.value.length) {
      activeIdx.value = (activeIdx.value + 1) % results.value.length
      scrollActiveIntoView()
    }
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    if (results.value.length) {
      activeIdx.value = (activeIdx.value - 1 + results.value.length) % results.value.length
      scrollActiveIntoView()
    }
  } else if (e.key === 'Enter') {
    e.preventDefault()
    const item = results.value[activeIdx.value]
    if (item) select(item)
  } else if (e.key === 'Escape') {
    e.preventDefault()
    open.value = false
  }
}

function select(item: PaletteItem) {
  open.value = false
  item.run()
}
</script>

<template>
  <el-dialog
    v-model="open"
    :show-close="false"
    width="min(600px, 92vw)"
    top="12vh"
    append-to-body
    class="palette-dialog"
    @opened="onDialogOpened"
  >
    <div class="palette-wrap" @keydown="onKeydown">
      <div class="palette-input-row">
        <el-input
          ref="inputRef"
          v-model="query"
          :prefix-icon="Search"
          placeholder="搜索项目、连接或快捷操作…（↑↓ 选择，Enter 执行，Esc 关闭）"
          clearable
        />
      </div>
      <div ref="listRef" class="palette-list">
        <span ref="pillRef" class="cg-menu-pill" aria-hidden="true" />
        <div v-if="!results.length" class="palette-empty">没有匹配的项目、连接或操作</div>
        <button
          v-for="(item, idx) in results"
          :key="item.id"
          type="button"
          class="palette-item"
          :class="{ active: idx === activeIdx }"
          data-glass-motion="local"
          @mouseenter="activeIdx = idx"
          @click="select(item)"
        >
          <el-icon class="palette-icon">
            <FolderOpened v-if="item.kind === 'project'" />
            <Monitor v-else-if="item.kind === 'connection'" />
            <Lightning v-else />
          </el-icon>
          <span class="palette-text">
            <span class="palette-title">{{ item.title }}</span>
            <span v-if="item.subtitle" class="palette-sub mono">{{ item.subtitle }}</span>
          </span>
          <el-tag size="small" effect="plain" class="palette-kind">{{ PALETTE_KIND_LABEL[item.kind] }}</el-tag>
          <kbd v-if="item.shortcut" class="palette-kbd">{{ item.shortcut }}</kbd>
        </button>
      </div>
    </div>
  </el-dialog>
</template>

<style scoped>
.palette-wrap {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.palette-list {
  position: relative;
  isolation: isolate;
  max-height: min(52vh, 400px);
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.palette-list > .cg-menu-pill {
  z-index: 0;
}
.palette-empty {
  padding: 24px 12px;
  text-align: center;
  color: var(--el-text-color-secondary);
  font-size: 13px;
}
.palette-item {
  position: relative;
  z-index: 1;
  width: 100%;
  border: 0;
  background: transparent;
  color: var(--el-text-color-primary);
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 9px 10px;
  border-radius: 9px;
  cursor: pointer;
  text-align: left;
  font: inherit;
  transition: color 140ms ease;
}
.palette-item.active {
  background: var(--el-color-primary-light-9);
  color: var(--el-color-primary);
}
.palette-list:has(> .cg-menu-pill.is-on) .palette-item.active {
  background: transparent;
}
.palette-icon {
  font-size: 16px;
  flex-shrink: 0;
}
.palette-text {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.palette-title {
  font-size: 13.5px;
  font-weight: 500;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.palette-sub {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.palette-kind {
  flex-shrink: 0;
}
.palette-kbd {
  font-family: Consolas, monospace;
  font-size: 11px;
  padding: 2px 5px;
  border-radius: 4px;
  border: 1px solid var(--el-border-color);
  color: var(--el-text-color-secondary);
}
</style>

<style>
.palette-dialog .el-dialog__header {
  display: none;
}
</style>
