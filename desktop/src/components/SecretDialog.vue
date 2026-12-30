<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Minus } from '@element-plus/icons-vue'
import { call, clearSessionCredential, setOneShotCredential, setSessionCredential, type ErrorDetail } from '../ferry'
import { useInteractionScope } from '../interactionScope'
import { removeDockPrompt, upsertDockPrompt } from '../pendingPrompts'

const props = defineProps<{ detail: ErrorDetail; config: string }>()
const emit = defineEmits<{ close: []; done: [] }>()

const DOCK_ID = 'ssh-secret-dialog'
const visible = ref(true)
const minimized = ref(false)
const captureContext = useInteractionScope(() => visible.value)
const value = ref('')
const remember = ref(false)
const saving = ref(false)
let settled = false
const error = ref('')

const isPassphrase = computed(() => props.detail.kind.startsWith('passphrase'))
const isSudo = computed(() => props.detail.kind.startsWith('sudo-'))
const isMFA = computed(() => props.detail.kind.startsWith('mfa-'))
const canRemember = computed(() => !isMFA.value && !!props.config.trim())
const rejected = computed(() => props.detail.kind.endsWith('-rejected'))
const title = computed(() => isMFA.value ? '二次验证（MFA / TOTP）' : isSudo.value ? 'sudo 密码' : isPassphrase.value ? '私钥密码' : '服务器登录密码')

watch(canRemember, (ok) => {
  if (!ok) remember.value = false
}, { immediate: true })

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
      kind: 'ssh-secret',
      badge: '凭据输入',
      title: `${title.value}${props.detail.target ? ' · ' + props.detail.target : ''}`,
      subtitle: props.detail.prompt,
      previewTitle: title.value,
      previewLines: props.detail.prompt ? [props.detail.prompt] : undefined,
      onRestore: restore,
    })
  } else {
    removeDockPrompt(DOCK_ID)
  }
})

onBeforeUnmount(() => {
  value.value = ''
  removeDockPrompt(DOCK_ID)
})

function onDialogModelUpdate(v: boolean) {
  if (!v && !minimized.value) visible.value = false
}

function onDialogClosed() {
  if (!minimized.value) {
    value.value = ''
    removeDockPrompt(DOCK_ID)
    emit('close')
  }
}

async function submit() {
  if (!value.value || saving.value || settled || !visible.value) return
  const current = captureContext()
  const detail = props.detail, secret = value.value
  saving.value = true
  error.value = ''
  try {
    if (remember.value && canRemember.value) {
      // 存进系统凭据库：值只经环境变量传给 ferry，不出现在命令行参数里
      const args = isPassphrase.value
        ? ['secret', 'set', '--passphrase', props.detail.key ?? '', '-c', props.config]
        : ['secret', 'set', ...(isSudo.value ? ['--sudo', '--verify'] : []), props.detail.target ?? '', '-c', props.config]
      const result = await call<{ passwordless?: boolean }>(args, { FERRY_SECRET_VALUE: secret })
      if (!current()) return
      clearSessionCredential(detail.env ?? '')
      if (result.passwordless) ElMessage.info('服务器未要求 sudo 密码')
      else ElMessage.success('已保存到系统凭据库')
    } else if (isMFA.value && detail.env) {
      // MFA 一次性验证码仅用于紧接着的这一次重试，绝不驻留 sessionEnv 或写入凭据库
      setOneShotCredential(detail.env, secret)
    } else if (detail.env) {
      // 只在本次运行期间记住
      setSessionCredential(detail.env, secret)
    } else {
      throw new Error('缺少凭据上下文，无法传递该密码，请前往对应项目或连接设置中认证')
    }
    settled = true
    value.value = ''
    minimized.value = false
    removeDockPrompt(DOCK_ID)
    visible.value = false
    emit('done')
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <el-dialog
    :model-value="visible && !minimized"
    :title="title"
    width="520px"
    class="ferry-prompt-modal"
    append-to-body
    :before-close="(done: () => void) => { if (!saving) done() }"
    @update:model-value="onDialogModelUpdate"
    @closed="onDialogClosed"
  >
    <el-alert
      v-if="rejected"
      type="error"
      :closable="false"
      show-icon
      :title="isMFA ? '服务器拒绝了这个验证码，请重新输入' : isSudo ? 'sudo 拒绝了这个密码，请重新输入' : isPassphrase ? '私钥密码不正确，请重新输入' : '服务器拒绝了这个密码，请重新输入'"
      class="mb"
    />
    <p>{{ detail.prompt }}</p>
    <el-input v-model="value" :type="isMFA ? 'text' : 'password'" :show-password="!isMFA" autofocus :placeholder="isMFA ? '输入 6 位动态验证码后回车' : '输入后回车'" @keyup.enter="submit" />
    <el-checkbox v-if="canRemember" v-model="remember" class="mt">记住到系统凭据库（Windows 凭据管理器 / macOS 钥匙串），以后不再询问</el-checkbox>
    <p class="muted small">
      {{ isMFA
        ? '一次性验证码仅用于本次 SSH 认证，不会落盘或保存到凭据库。'
        : canRemember
          ? '不勾选时只在本次打开 Ferry 期间记住。密码不会写进 ferry.yaml。'
          : '当前任务未关联配置文件，密码仅在本次打开 Ferry 期间记住；如需永久保存请前往对应项目或连接设置。' }}
    </p>
    <el-alert v-if="error" type="error" :title="error" :closable="false" show-icon />
    <template #footer>
      <el-button :icon="Minus" :disabled="saving" title="暂时收起到顶部悬浮条，去 Ferry 中查看或复制密码后再回来填" @click="minimize">暂时收起</el-button>
      <el-button :disabled="saving" @click="visible = false">取消</el-button>
      <el-button type="primary" :disabled="!value" :loading="saving" @click="submit">确定并重试</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.mb {
  margin-bottom: 10px;
}
.mt {
  margin-top: 10px;
}
.small {
  font-size: 12px;
  line-height: 1.6;
}
</style>
