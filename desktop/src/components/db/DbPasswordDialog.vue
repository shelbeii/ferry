<script setup lang="ts">
import { reactive, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { passwordEnv, saveDbConn, type DbPasswordRequest } from '../../db'
import { clearSessionCredential, setSessionCredential } from '../../ferry'
import { completeRequest } from '../../requestQueue'

const props = defineProps<{ request: DbPasswordRequest }>()
const emit = defineEmits<{ close: [] }>()

const visible = ref(true)
const saving = ref(false)
const pw = reactive({ value: '', remember: !!props.request.conn.savePassword })
let settled = false

function cancel() {
  if (saving.value || settled) return
  settled = true
  pw.value = ''
  visible.value = false
}

function beforeClose(done: () => void) {
  if (saving.value) return
  settled = true
  pw.value = ''
  done()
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
    visible.value = false
    r.resolve(true)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <el-dialog
    v-model="visible"
    title="数据库密码"
    width="420px"
    append-to-body
    :close-on-click-modal="false"
    :before-close="beforeClose"
    @closed="emit('close')"
  >
    <p class="pw-tip">
      {{ request.rejected ? `${request.conn.name} 的密码不对，请重新填：` : `请填 ${request.conn.name}${request.conn.user ? `（${request.conn.user}）` : ''}的密码：` }}
    </p>
    <el-input v-model="pw.value" type="password" show-password autofocus @keyup.enter="submit" />
    <el-checkbox v-model="pw.remember" class="pw-remember">记住密码（存在系统凭据库里）</el-checkbox>
    <template #footer>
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
