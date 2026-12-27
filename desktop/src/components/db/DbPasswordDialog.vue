<script setup lang="ts">
import { onBeforeUnmount, reactive, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Minus } from '@element-plus/icons-vue'
import { passwordEnv, saveDbConn, type DbPasswordRequest } from '../../db'
import { clearSessionCredential, setSessionCredential } from '../../ferry'
import { completeRequest } from '../../requestQueue'
import { removeDockPrompt, upsertDockPrompt } from '../../pendingPrompts'

const props = defineProps<{ request: DbPasswordRequest }>()
const emit = defineEmits<{ close: [] }>()

const DOCK_ID = 'db-password-dialog'
const visible = ref(true)
const minimized = ref(false)
const saving = ref(false)
const pw = reactive({ value: '', remember: !!props.request.conn.savePassword })
let settled = false

function minimize() {
  if (saving.value || settled || !visible.value) return
  minimized.value = true
}

function restore() {
  minimized.value = false
  removeDockPrompt(DOCK_ID)
}

watch([minimized, visible], ([isMin, isVis]) => {
  if (isMin && isVis && !settled) {
    upsertDockPrompt({
      id: DOCK_ID,
      kind: 'db-password',
      badge: '数据库密码',
      title: `填写数据库密码：${props.request.conn.name}`,
      subtitle: props.request.conn.user ? `用户 ${props.request.conn.user}` : undefined,
      onRestore: restore,
    })
  } else {
    removeDockPrompt(DOCK_ID)
  }
})

onBeforeUnmount(() => {
  pw.value = ''
  removeDockPrompt(DOCK_ID)
})

function cancel() {
  if (saving.value || settled) return
  settled = true
  pw.value = ''
  minimized.value = false
  removeDockPrompt(DOCK_ID)
  visible.value = false
}

function beforeClose(done: () => void) {
  if (saving.value || minimized.value) return
  settled = true
  pw.value = ''
  removeDockPrompt(DOCK_ID)
  done()
}

function onDialogModelUpdate(v: boolean) {
  if (!v && !minimized.value) cancel()
}

function onDialogClosed() {
  if (!minimized.value) {
    pw.value = ''
    removeDockPrompt(DOCK_ID)
    emit('close')
  }
}

async function submit() {
  if (saving.value || settled || !visible.value) return
  settled = true
  saving.value = true
  const r = props.request
  const secret = pw.value
  const remember = pw.remember
  pw.value = ''
  try {
    let savedToKeyring = false
    if (remember) {
      try {
        const { warning } = await saveDbConn({ ...r.conn, savePassword: true }, secret)
        savedToKeyring = true
        clearSessionCredential(passwordEnv(r.conn.id))
        if (warning) ElMessage.warning('连接已保存。' + warning)
      } catch (e) {
        ElMessage.error((e as Error).message)
      }
    }
    if (!savedToKeyring) {
      setSessionCredential(passwordEnv(r.conn.id), secret)
    }
    completeRequest(r)
    minimized.value = false
    removeDockPrompt(DOCK_ID)
    visible.value = false
    r.resolve(true)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <el-dialog
    :model-value="visible && !minimized"
    title="数据库密码"
    width="440px"
    class="ferry-prompt-modal"
    append-to-body
    :close-on-click-modal="false"
    :before-close="beforeClose"
    @update:model-value="onDialogModelUpdate"
    @closed="onDialogClosed"
  >
    <p class="pw-tip">
      {{ request.rejected ? `${request.conn.name} 的密码不对，请重新填：` : `请填 ${request.conn.name}${request.conn.user ? `（${request.conn.user}）` : ''}的密码：` }}
    </p>
    <el-input v-model="pw.value" type="password" show-password autofocus @keyup.enter="submit" />
    <el-checkbox v-model="pw.remember" class="pw-remember">记住密码（存在系统凭据库里）</el-checkbox>
    <template #footer>
      <el-button :icon="Minus" :disabled="saving" title="暂时收起到顶部悬浮条，去查看或复制密码后再回来填" @click="minimize">暂时收起</el-button>
      <el-button :disabled="saving" @click="cancel">取消</el-button>
      <el-button type="primary" :loading="saving" @click="submit">连接</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.pw-tip {
  margin: 0 0 10px;
}
.pw-remember {
  margin-top: 8px;
}
</style>
