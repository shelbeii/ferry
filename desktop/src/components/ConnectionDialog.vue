<script setup lang="ts">
// 新建 / 修改连接：填主机、端口、用户和登录方式。保存后它出现在项目列表里，选中后右边显示终端，文件点「文件」打开。
// 保存在数据目录的 connections.yaml 里；密码不写进文件：勾选「记住」时存系统凭据库，否则只在这次打开 Ferry 期间记住。
import { computed, reactive, ref } from 'vue'
import { ElAutocomplete, ElMessage } from 'element-plus'
import 'element-plus/es/components/autocomplete/style/css'
import {
  describeJumpInput,
  filterJumpSuggestions,
  jumpToString,
  resolveJumpPayload,
  type JumpSuggestion,
} from '../connectionJump'
import { call, clearSessionCredential, setSessionCredential, type Connection, type SSHConfigHost } from '../ferry'
import { connectionSaver } from '../connectionSave'
import { pickMany } from '../platform'
import { CONN_PREFIX, connections, loadConnections, selectProject } from '../state'

const props = defineProps<{ conn?: Connection }>()
const emit = defineEmits<{ close: [] }>()

const initialJumpText = jumpToString(props.conn?.jump)
const visible = ref(true)
const saving = ref(false)
const error = ref('')
const savedWithoutCredentials = ref(false)
const editing = !!props.conn
const savedName = ref(props.conn?.name ?? '')
const sshHosts = ref<SSHConfigHost[]>([])
const sshConfigLoading = ref(false)
const sshConfigOpen = ref(false)
if (!connections.value.length) void loadConnections().catch(() => {})
const form = reactive({
  title: props.conn?.title ?? '',
  host: props.conn?.host ?? '',
  port: props.conn?.port ?? 22,
  user: props.conn?.user ?? 'root',
  auth: (props.conn?.auth ?? 'password') as 'key' | 'password',
  sudoAuth: props.conn?.sudoAuth ?? (editing ? '' : 'disabled'),
  sudoPassword: '',
  identityFile: props.conn?.identityFile ?? '',
  jump: initialJumpText,
  proxy: props.conn?.proxy ?? '',
  password: '',
  remember: true,
})

const jumpSummary = computed(() => describeJumpInput(form.jump, connections.value, savedName.value || undefined))

function fetchJumpSuggestions(query: string, cb: (items: JumpSuggestion[]) => void) {
  cb(filterJumpSuggestions(connections.value, query, savedName.value || undefined))
}

async function copySavedName() {
  if (!savedName.value) return
  try {
    await navigator.clipboard.writeText(savedName.value)
    ElMessage.success('已复制连接内部名')
  } catch {
    ElMessage.error('复制失败，请手动复制')
  }
}

async function loadSshConfig() {
  sshConfigLoading.value = true
  try {
    const r = await call<{ hosts: SSHConfigHost[] }>(['ssh-config', 'list'])
    sshHosts.value = r.hosts ?? []
    if (!sshHosts.value.length) ElMessage.info('~/.ssh/config 中没有可导入的独立主机配置')
  } catch (e) {
    ElMessage.error((e as Error).message)
  } finally {
    sshConfigLoading.value = false
  }
}

function applySshHost(h: SSHConfigHost) {
  if (saving.value) return
  form.title = h.alias
  form.host = h.hostName || h.alias
  form.port = h.port || 22
  if (h.user) form.user = h.user
  form.auth = 'key'
  if (h.identityFile) form.identityFile = h.identityFile
  if (h.proxyJump) form.jump = h.proxyJump
  sshConfigOpen.value = false
  if (h.ignoredProxyCommand) ElMessage.warning(`已导入 ${h.alias}（出于安全原因已忽略 ProxyCommand）`)
  else ElMessage.success(`已填充 ${h.alias}`)
}

async function pickKey() {
  const [p] = await pickMany('选择私钥文件', false)
  if (p && !saving.value && visible.value) form.identityFile = p
}

const persist = connectionSaver(savedName.value, {
  async settings(json) {
    const saved = await call<{ name: string; path: string; passwordEnv: string }>(['connection', 'save'], { FERRY_CONNECTION_VALUE: json })
    savedName.value = saved.name
    savedWithoutCredentials.value = true
    return saved
  },
  async login(r, password, remember) {
    if (remember) {
      await call(['secret', 'set', r.name, '-c', r.path], { FERRY_SECRET_VALUE: password })
      clearSessionCredential(r.passwordEnv)
    } else {
      setSessionCredential(r.passwordEnv, password)
    }
  },
  async sudo(r, password) {
    const saved = await call<{ env: string; passwordless?: boolean }>(['secret', 'set', '--sudo', '--verify', r.name, '-c', r.path], { FERRY_SECRET_VALUE: password })
    clearSessionCredential(saved.env)
    if (saved.passwordless) ElMessage.info('服务器未要求 sudo 密码')
  },
  async refresh() { await loadConnections() },
  async connect(name) { await selectProject(CONN_PREFIX + name) },
})

async function save(connect: boolean) {
  if (saving.value) return
  error.value = ''
  if (!form.host.trim()) {
    error.value = '请填写主机'
    return
  }
  if (!form.user.trim()) {
    error.value = '请填写用户名'
    return
  }
  if (!editing && form.auth === 'password' && !form.password) {
    error.value = '请填写密码'
    return
  }
  saving.value = true
  sshConfigOpen.value = false
  try {
    const value = {
      title: form.title.trim(),
      host: form.host.trim(),
      port: Number(form.port) || 22,
      user: form.user.trim(),
      auth: form.auth,
      sudoAuth: form.user.trim() === 'root' ? '' : form.sudoAuth,
      identityFile: form.auth === 'key' ? form.identityFile.trim() : '',
      jump: resolveJumpPayload(form.jump, props.conn?.jump, initialJumpText),
      proxy: form.proxy.trim() || undefined,
    }
    await persist(value, {
      password: form.auth === 'password' ? form.password : '',
      sudoPassword: value.sudoAuth === 'password' ? form.sudoPassword : '',
      remember: form.remember,
    }, connect || !editing)
    if (!connect) ElMessage.success('已保存')
    savedWithoutCredentials.value = false
    visible.value = false
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    saving.value = false
  }
}

function closed() {
  // 部分保存后直接关闭时也要让侧栏看到新连接。留在窗口内重试时由保存流程刷新一次。
  if (savedWithoutCredentials.value) void loadConnections().catch(() => {})
  emit('close')
}
</script>

<template>
  <el-dialog v-model="visible" :title="editing ? '修改连接' : '新建连接'" width="520px" append-to-body :before-close="(done: () => void) => { if (!saving) done() }" @closed="closed">
    <div v-if="!editing" class="ssh-import-row">
      <el-popover v-model:visible="sshConfigOpen" placement="bottom-start" :width="380" trigger="click" @before-enter="loadSshConfig">
        <template #reference>
          <el-button size="small" plain :disabled="saving" :loading="sshConfigLoading">从 ~/.ssh/config 导入</el-button>
        </template>
        <div v-if="sshConfigLoading" class="muted small">正在读取 ~/.ssh/config…</div>
        <div v-else-if="!sshHosts.length" class="muted small">未找到可导入的主机配置</div>
        <div v-else class="ssh-host-list">
          <div v-for="h in sshHosts" :key="h.alias" class="ssh-host-item" @click="applySshHost(h)">
            <div class="ssh-host-alias">{{ h.alias }}</div>
            <div class="muted small mono">{{ h.user || 'root' }}@{{ h.hostName }}:{{ h.port }}<template v-if="h.proxyJump"> · via {{ h.proxyJump }}</template></div>
          </div>
        </div>
      </el-popover>
    </div>
    <el-form :disabled="saving" label-width="84px" @submit.prevent>
      <el-form-item label="主机" required>
        <div class="row">
          <el-input v-model="form.host" placeholder="IP 或域名" autofocus class="grow" />
          <span class="muted">端口</span>
          <el-input-number v-model="form.port" :min="1" :max="65535" :controls="false" class="port" />
        </div>
      </el-form-item>
      <el-form-item label="用户名" required>
        <el-input v-model="form.user" placeholder="root" />
      </el-form-item>
      <el-form-item label="登录方式">
        <el-radio-group v-model="form.auth">
          <el-radio-button value="password">密码</el-radio-button>
          <el-radio-button value="key">密钥</el-radio-button>
        </el-radio-group>
      </el-form-item>
      <template v-if="form.auth === 'password'">
        <el-form-item label="密码" :required="!editing">
          <el-input v-model="form.password" type="password" show-password :placeholder="editing ? '不改就留空' : ''" @keyup.enter="save(true)" />
        </el-form-item>
        <el-form-item label=" ">
          <el-checkbox v-model="form.remember">记住到系统凭据库（Windows 凭据管理器 / macOS 钥匙串）</el-checkbox>
          <div class="muted small">不勾选时只在这次打开 Ferry 期间记住。密码不会写进任何文件。</div>
        </el-form-item>
      </template>
      <el-form-item v-else label="私钥">
        <div class="row">
          <el-input v-model="form.identityFile" placeholder="留空 = 用本机 .ssh 里的默认私钥" class="grow" />
          <el-button @click="pickKey">选择…</el-button>
        </div>
      </el-form-item>
      <el-form-item label="名称">
        <el-input v-model="form.title" :placeholder="`${form.user || 'root'}@${form.host || '主机'}`" />
      </el-form-item>
      <el-form-item v-if="editing && savedName" label="内部名">
        <div class="row">
          <code class="conn-id mono grow">{{ savedName }}</code>
          <el-button size="small" plain @click="copySavedName">复制</el-button>
        </div>
        <div class="muted small">用作跳板机引用名或命令行连接名（不可修改）。</div>
      </el-form-item>
      <el-form-item label="跳板机">
        <div class="jump-field">
          <el-autocomplete
            v-model="form.jump"
            :fetch-suggestions="fetchJumpSuggestions"
            :trigger-on-focus="true"
            placeholder="选择已保存连接，或填 user@bastion:22（多跳用逗号分隔）"
            clearable
            class="jump-input"
          >
            <template #default="{ item }">
              <div class="jump-option">
                <div class="jump-option-top">
                  <span class="jump-option-title">{{ item.title }}</span>
                  <span class="jump-option-auth">{{ item.authLabel }}</span>
                </div>
                <div class="jump-option-sub mono">{{ item.name }} · {{ item.endpoint }}</div>
              </div>
            </template>
          </el-autocomplete>
          <div :class="['small', jumpSummary.kind === 'saved' ? 'jump-hint-ok' : 'muted']">{{ jumpSummary.text }}</div>
        </div>
      </el-form-item>
      <el-form-item label="SSH 代理">
        <el-input v-model="form.proxy" placeholder="可选：socks5://127.0.0.1:1080 或 http://proxy:8080" clearable />
      </el-form-item>
      <el-form-item v-if="form.user.trim() && form.user.trim() !== 'root'" label="sudo 认证">
        <div>
          <el-radio-group v-model="form.sudoAuth">
            <el-radio-button v-if="form.sudoAuth === ''" value="">沿用默认</el-radio-button>
            <el-radio-button value="disabled">禁用</el-radio-button>
            <el-radio-button value="nopasswd">免密</el-radio-button>
            <el-radio-button value="password">使用密码</el-radio-button>
          </el-radio-group>
        </div>
      </el-form-item>
      <el-form-item v-if="form.user.trim() && form.user.trim() !== 'root' && form.sudoAuth === 'password'" label="sudo 密码">
        <div class="grow">
          <el-input v-model="form.sudoPassword" type="password" show-password autocomplete="new-password" placeholder="留空可在首次提权时输入" />
          <div class="muted small">在这里填写的 sudo 密码保存到系统凭据库。</div>
        </div>
      </el-form-item>
    </el-form>
    <div class="muted small">第一次连接时会请你核对服务器的主机公钥。</div>
    <el-alert v-if="error" type="error" :title="error" :closable="false" show-icon class="mt" />
    <template #footer>
      <el-button :disabled="saving" @click="visible = false">{{ savedWithoutCredentials ? '关闭' : '取消' }}</el-button>
      <el-button :loading="saving" @click="save(false)">只保存</el-button>
      <el-button type="primary" :loading="saving" @click="save(true)">保存并连接</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.row {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
}
.grow {
  flex: 1;
}
.port {
  width: 90px;
}
.small {
  font-size: 12px;
  line-height: 1.6;
}
.mt {
  margin-top: 10px;
}
.ssh-import-row {
  margin-bottom: 10px;
  display: flex;
  justify-content: flex-end;
}
.ssh-host-list {
  max-height: 240px;
  overflow: auto;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.ssh-host-item {
  padding: 6px 8px;
  border-radius: 6px;
  cursor: pointer;
}
.ssh-host-item:hover {
  background: var(--el-fill-color-light);
}
.ssh-host-alias {
  font-weight: 600;
  font-size: 13px;
}
.conn-id {
  padding: 2px 8px;
  border-radius: 5px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-regular);
  font-size: 12px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.jump-field {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.jump-input {
  width: 100%;
}
.jump-field :deep(.el-autocomplete) {
  width: 100%;
}
.jump-option {
  display: flex;
  flex-direction: column;
  gap: 1px;
  padding: 3px 0;
  line-height: 1.35;
}
.jump-option-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.jump-option-title {
  font-weight: 600;
  font-size: 13px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.jump-option-auth {
  font-size: 11px;
  padding: 0 6px;
  border-radius: 4px;
  background: var(--el-fill-color);
  color: var(--el-text-color-secondary);
  flex-shrink: 0;
}
.jump-option-sub {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.jump-hint-ok {
  color: var(--el-color-success);
}
</style>
