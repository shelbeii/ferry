<script setup lang="ts">
import { computed, ref } from 'vue'
import { Delete, Plus, Search, Tickets } from '@element-plus/icons-vue'
import { addTerminalSnippet, removeTerminalSnippet, terminalSnippets, type TerminalSnippet } from '../terminalSnippets'

const emit = defineEmits<{ run: [payload: string] }>()
const visible = ref(false)
const filter = ref('')
const adding = ref(false)
const formName = ref('')
const formCmd = ref('')
const formCategory = ref('自定义')
const formNewline = ref(true)

const filtered = computed(() => {
  const q = filter.value.trim().toLowerCase()
  if (!q) return terminalSnippets.value
  return terminalSnippets.value.filter(
    (s) => s.name.toLowerCase().includes(q) || s.command.toLowerCase().includes(q) || (s.category ?? '').toLowerCase().includes(q),
  )
})

function send(s: TerminalSnippet) {
  emit('run', s.command + (s.newline === false ? '' : '\r'))
  visible.value = false
}

function create() {
  const name = formName.value.trim()
  const command = formCmd.value.trim()
  if (!name || !command) return
  addTerminalSnippet({ name, command, category: formCategory.value.trim() || '自定义', newline: formNewline.value })
  formName.value = ''
  formCmd.value = ''
  formNewline.value = true
  adding.value = false
}
</script>

<template>
  <el-popover v-model:visible="visible" placement="top-end" :width="380" trigger="click" popper-class="term-snippets-popper">
    <template #reference>
      <el-button link size="small" :icon="Tickets" :class="{ on: visible }">常用命令</el-button>
    </template>
    <div class="snip-wrap">
      <div class="snip-head">
        <el-input v-model="filter" size="small" :prefix-icon="Search" placeholder="筛选命令片段…" clearable />
        <el-button size="small" :icon="Plus" :type="adding ? 'primary' : undefined" @click="adding = !adding">新增</el-button>
      </div>
      <div v-if="adding" class="snip-form">
        <el-input v-model="formName" size="small" placeholder="名称（如：查看 Nginx 日志）" />
        <el-input v-model="formCmd" size="small" type="textarea" :rows="2" placeholder="命令内容（如：tail -n 100 /var/log/nginx/error.log）" />
        <div class="snip-form-row">
          <el-input v-model="formCategory" size="small" placeholder="分组" style="width: 110px" />
          <el-checkbox v-model="formNewline" size="small">发送后自动回车</el-checkbox>
          <span style="flex: 1" />
          <el-button size="small" @click="adding = false">取消</el-button>
          <el-button size="small" type="primary" :disabled="!formName.trim() || !formCmd.trim()" @click="create">保存</el-button>
        </div>
      </div>
      <div class="snip-list">
        <div v-if="!filtered.length" class="snip-empty">没有匹配的命令片段</div>
        <div v-for="s in filtered" :key="s.id" class="snip-item" @click="send(s)">
          <div class="snip-meta">
            <span class="snip-name">{{ s.name }}</span>
            <el-tag v-if="s.category" size="small" effect="plain">{{ s.category }}</el-tag>
            <el-button link size="small" :icon="Delete" class="snip-del" title="删除片段" @click.stop="removeTerminalSnippet(s.id)" />
          </div>
          <div class="snip-cmd mono">{{ s.command }}</div>
        </div>
      </div>
    </div>
  </el-popover>
</template>

<style scoped>
.snip-wrap {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.snip-head {
  display: flex;
  gap: 6px;
}
.snip-form {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 8px;
  border-radius: 6px;
  background: var(--el-fill-color-light);
}
.snip-form-row {
  display: flex;
  align-items: center;
  gap: 6px;
}
.snip-list {
  max-height: 260px;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.snip-empty {
  padding: 16px;
  text-align: center;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.snip-item {
  padding: 6px 8px;
  border-radius: 6px;
  border: 1px solid var(--el-border-color-lighter);
  cursor: pointer;
}
.snip-item:hover {
  background: var(--el-fill-color-light);
  border-color: var(--el-color-primary-light-5);
}
.snip-meta {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-bottom: 2px;
}
.snip-name {
  font-size: 13px;
  font-weight: 500;
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.snip-del {
  opacity: 0.55;
}
.snip-del:hover {
  opacity: 1;
  color: var(--el-color-danger);
}
.snip-cmd {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
</style>
