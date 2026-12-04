<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { FolderOpened, Lightning, Monitor, Search } from '@element-plus/icons-vue'
import { filterPaletteItems, PALETTE_KIND_LABEL, type PaletteItem } from '../commandPalette'

const open = defineModel<boolean>({ required: true })
const props = defineProps<{ items: PaletteItem[] }>()

const query = ref('')
const activeIdx = ref(0)
const inputRef = ref<{ focus: () => void }>()

const results = computed(() => filterPaletteItems(props.items, query.value))

watch(open, async (v) => {
  if (!v) return
  query.value = ''
  activeIdx.value = 0
  await nextTick()
  inputRef.value?.focus()
})

watch(results, (list) => {
  if (activeIdx.value >= list.length) activeIdx.value = 0
})

function onKeydown(e: KeyboardEvent) {
  if (e.key === 'ArrowDown') {
    e.preventDefault()
    if (results.value.length) activeIdx.value = (activeIdx.value + 1) % results.value.length
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    if (results.value.length) activeIdx.value = (activeIdx.value - 1 + results.value.length) % results.value.length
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
      <div class="palette-list">
        <div v-if="!results.length" class="palette-empty">没有匹配的项目、连接或操作</div>
        <button
          v-for="(item, idx) in results"
          :key="item.id"
          type="button"
          class="palette-item"
          :class="{ active: idx === activeIdx }"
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
  max-height: min(52vh, 400px);
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.palette-empty {
  padding: 24px 12px;
  text-align: center;
  color: var(--el-text-color-secondary);
  font-size: 13px;
}
.palette-item {
  width: 100%;
  border: 0;
  background: transparent;
  color: var(--el-text-color-primary);
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 9px 10px;
  border-radius: 7px;
  cursor: pointer;
  text-align: left;
  font: inherit;
}
.palette-item.active {
  background: var(--el-color-primary-light-9);
  color: var(--el-color-primary);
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
