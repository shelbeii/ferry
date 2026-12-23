<script setup lang="ts">
// 执行改动前确认：列出要执行的语句，危险的（删表、不带 WHERE 的删改）标出来。
import { computed, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { CopyDocument, WarningFilled } from '@element-plus/icons-vue'
import { sqlCheck, sqlConfirm } from '../../db'

const open = ref(!!sqlConfirm.value)
const shownReq = ref(sqlConfirm.value)
let decided = false
const dangers = ref<string[]>([])
const count = ref(0) // 按语法拆开后几条（查询窗口把整段当一条传来）
const checking = ref(false)
watch(sqlConfirm, async (r) => {
  open.value = !!r
  if (!r) {
    checking.value = false
    return
  }
  decided = false
  shownReq.value = r
  dangers.value = []
  count.value = r.stmts.length
  if (r.whole) {
    checking.value = false
    return
  }
  checking.value = true
  try {
    const c = await sqlCheck(r.conn, { stmts: r.stmts })
    if (sqlConfirm.value === r) [dangers.value, count.value] = [c.dangers, c.count || count.value]
  } catch {
    // 判断不了时不标；语句照样列出来给用户看
  } finally {
    if (sqlConfirm.value === r) checking.value = false
  }
}, { immediate: true })
const text = computed(() => (shownReq.value?.stmts ?? []).map((s) => s.trim().replace(/;$/, '') + ';').join('\n\n'))

function done(ok: boolean) {
  if (decided || (ok && checking.value)) return
  decided = true
  open.value = false
  checking.value = false
  const r = sqlConfirm.value
  sqlConfirm.value = null
  r?.resolve(ok)
}
async function copy() {
  await navigator.clipboard.writeText(text.value)
  ElMessage.success({ message: '已复制', duration: 1200 })
}
</script>

<template>
  <el-dialog v-model="open" :title="shownReq?.title" width="720px" append-to-body :close-on-click-modal="false" @close="done(false)" @closed="!open && (shownReq = null)">
    <template v-if="shownReq">
      <div class="where">
        在 <b>{{ shownReq.conn.name }}</b> 上执行 {{ count }} 条语句{{ shownReq.conn.via ? `（经服务器 ${shownReq.conn.via.title || shownReq.conn.via.target}）` : '' }}：
      </div>
      <el-alert v-for="d in dangers" :key="d" type="error" :closable="false" show-icon class="danger">
        <template #title><el-icon><WarningFilled /></el-icon> 注意：{{ d }}，做了就改不回来</template>
      </el-alert>
      <pre class="sql">{{ text }}</pre>
      <div v-if="shownReq.note" class="note">{{ shownReq.note }}</div>
    </template>
    <template #footer>
      <el-button :icon="CopyDocument" @click="copy">复制语句</el-button>
      <el-button @click="done(false)">取消</el-button>
      <el-button :type="dangers.length ? 'danger' : 'primary'" :loading="checking" :disabled="checking" @click="done(true)">{{ checking ? '检查风险…' : (shownReq?.okText || '执行') }}</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.where {
  margin-bottom: 8px;
  color: var(--el-text-color-regular);
}
.danger {
  margin-bottom: 8px;
}
.sql {
  max-height: 46vh;
  overflow: auto;
  margin: 0;
  padding: 10px 12px;
  background: var(--el-fill-color-lighter);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  font-family: 'Cascadia Mono', Consolas, monospace;
  font-size: 12.5px;
  line-height: 1.55;
  white-space: pre-wrap;
  word-break: break-all;
}
.note {
  margin-top: 8px;
  color: var(--el-text-color-secondary);
  font-size: 12.5px;
}
</style>
