<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ElCard, ElMessage } from 'element-plus'
import 'element-plus/es/components/card/style/css'
import { CopyDocument, Delete, Plus, Refresh } from '@element-plus/icons-vue'
import { call, FerryError, isSecretKind, type ForwardInfo, type Inspect } from '../ferry'
import { connections, connectionsPath, projects, secretRequest, trustRequest } from '../state'
import { useCascade } from '../cascade'

const open = defineModel<boolean>({ required: true })

const list = ref<ForwardInfo[]>([])
const listEl = ref<HTMLElement>()
const loading = ref(false)
const cascade = useCascade(listEl, ':scope > .tunnel-card')
watch(
  [open, loading],
  ([isOpen, isLoading], [wasOpen, wasLoading]) => {
    if (isOpen && !isLoading && list.value.length > 0 && (!wasOpen || wasLoading)) cascade.play()
  },
  { flush: 'post' },
)
const creating = ref(false)
const showForm = ref(false)

interface ServerChoice {
  key: string
  label: string
  config: string
  target: string
}

const projectTargets = ref<ServerChoice[]>([])
const loadingTargets = ref(false)

const allServers = computed<ServerChoice[]>(() => {
  const out: ServerChoice[] = []
  if (connectionsPath.value) {
    for (const c of connections.value) {
      out.push({
        key: `conn:${c.name}`,
        label: `[连接] ${c.title} (${c.user}@${c.host})`,
        config: connectionsPath.value,
        target: c.name,
      })
    }
  }
  return [...out, ...projectTargets.value]
})

const form = ref({
  serverKey: '',
  kind: 'local' as 'local' | 'reverse' | 'socks',
  remoteHost: '127.0.0.1',
  remotePort: 8080,
  localPort: '',
  localAddr: '127.0.0.1:3000',
})

let refreshing = false
let refreshSeq = 0

async function refresh(silent = false) {
  if (silent && refreshing) return
  const seq = ++refreshSeq
  refreshing = true
  if (!silent) loading.value = true
  try {
    const next = (await call<ForwardInfo[]>(['forward', 'list', '--include-failed'])) ?? []
    if (seq === refreshSeq) list.value = next
  } catch (e) {
    if (!silent && seq === refreshSeq) ElMessage.error((e as Error).message)
  } finally {
    if (seq === refreshSeq) {
      refreshing = false
      if (!silent) loading.value = false
    }
  }
}

async function loadProjectTargets() {
  if (loadingTargets.value) return
  loadingTargets.value = true
  try {
    const out: ServerChoice[] = []
    for (const p of projects.value) {
      try {
        const info = await call<Inspect>(['inspect', '-c', p.path])
        for (const t of info.targets ?? []) {
          out.push({
            key: `proj:${p.path}::${t.name}`,
            label: `[${p.name}] ${t.title || t.name} (${t.user}@${t.host})`,
            config: p.path,
            target: t.name,
          })
        }
      } catch {
        // 单个项目配置有误时跳过
      }
    }
    projectTargets.value = out
    if (!form.value.serverKey && allServers.value.length) {
      form.value.serverKey = allServers.value[0].key
    }
  } finally {
    loadingTargets.value = false
  }
}

watch(open, (v, _, cleanup) => {
  if (!v) return
  void refresh()
  void loadProjectTargets()
  const timer = window.setInterval(() => {
    if (!document.hidden && !loading.value && !refreshing && list.value.length) void refresh(true)
  }, 4000)
  cleanup(() => window.clearInterval(timer))
})

function kindLabel(k?: string) {
  if (k === 'reverse') return '反向 -R'
  if (k === 'socks') return 'SOCKS5 -D'
  return '本地 -L'
}

function kindTagType(k?: string): 'primary' | 'warning' | 'success' {
  if (k === 'reverse') return 'warning'
  if (k === 'socks') return 'success'
  return 'primary'
}

function endpointText(t: ForwardInfo): string {
  if (t.kind === 'reverse') return `远端 :${t.remotePort || 0}`
  if (t.kind === 'socks') return `socks5://127.0.0.1:${t.local}`
  return `127.0.0.1:${t.local}`
}

async function copyEndpoint(t: ForwardInfo) {
  const txt = endpointText(t)
  try {
    await navigator.clipboard.writeText(txt)
    ElMessage.success(`已复制 ${txt}`)
  } catch {
    ElMessage.error('复制失败')
  }
}

async function drain(t: ForwardInfo) {
  if (!t.id) return
  try {
    await call(['forward', 'drain', t.id])
    await refresh(true)
    ElMessage.success('已停止接入，现有连接结束后自动关闭')
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

async function closeOne(t: ForwardInfo) {
  const key = t.id || String(t.local)
  try {
    await call(['forward', 'close', key])
    ElMessage.success('已关闭隧道并断开现有连接')
    await refresh()
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

async function closeAll() {
  try {
    await call(['forward', 'close'])
    ElMessage.success('已关闭全部隧道')
    await refresh()
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

async function submitTunnel(srv: ServerChoice, args: string[]) {
  if (creating.value) return
  creating.value = true
  try {
    const info = await call<ForwardInfo>(args)
    ElMessage.success(`隧道已建立：${endpointText(info)}`)
    showForm.value = false
    await refresh()
  } catch (e) {
    const err = e as Error
    const detail = e instanceof FerryError ? e.detail : undefined
    if (detail?.kind === 'unknown-host' || (e instanceof FerryError && e.unknownHost)) {
      trustRequest.value = { target: srv.target, config: srv.config, retry: () => void submitTunnel(srv, args) }
    } else if (detail && isSecretKind(detail.kind)) {
      secretRequest.value = { detail, config: srv.config, retry: () => void submitTunnel(srv, args) }
    } else {
      ElMessage.error(err.message)
    }
  } finally {
    creating.value = false
  }
}

async function createTunnel() {
  if (creating.value) return
  const srv = allServers.value.find((s) => s.key === form.value.serverKey)
  if (!srv) {
    ElMessage.warning('请先选择一台服务器')
    return
  }
  const lp = form.value.localPort.trim()
  let args: string[]
  if (form.value.kind === 'local') {
    if (!form.value.remotePort || form.value.remotePort < 1 || form.value.remotePort > 65535) {
      ElMessage.warning('请输入 1～65535 的远端端口')
      return
    }
    args = ['forward', srv.target, String(form.value.remotePort), '-c', srv.config]
    if (form.value.remoteHost.trim() && form.value.remoteHost.trim() !== '127.0.0.1') {
      args.push('--host', form.value.remoteHost.trim())
    }
    if (lp) args.push('--local-port', lp)
  } else if (form.value.kind === 'reverse') {
    if (!form.value.remotePort || form.value.remotePort < 1 || form.value.remotePort > 65535) {
      ElMessage.warning('请输入 1～65535 的服务器监听端口')
      return
    }
    if (!form.value.localAddr.trim().includes(':')) {
      ElMessage.warning('本机目标地址请写 host:port，例如 127.0.0.1:3000')
      return
    }
    args = ['forward', 'reverse', srv.target, String(form.value.remotePort), form.value.localAddr.trim(), '-c', srv.config]
    if (form.value.remoteHost.trim()) args.push('--host', form.value.remoteHost.trim())
  } else {
    args = ['forward', 'socks', srv.target, '-c', srv.config]
    if (lp) args.push('--local-port', lp)
  }

  await submitTunnel(srv, args)
}
</script>

<template>
  <el-drawer v-model="open" title="SSH 隧道管理" size="min(620px, 94vw)" append-to-body>
    <div class="tunnel-toolbar">
      <el-button type="primary" size="small" :icon="Plus" @click="showForm = !showForm">
        {{ showForm ? '收起表单' : '新建隧道' }}
      </el-button>
      <el-button size="small" :icon="Refresh" :loading="loading" @click="refresh()">刷新</el-button>
      <span class="spacer" />
      <el-button v-if="list.some(t => !t.failure)" size="small" type="danger" plain @click="closeAll">立即断开全部</el-button>
    </div>

    <el-card v-if="showForm" shadow="never" class="tunnel-form-card">
      <el-form label-position="top" size="small">
        <el-form-item label="服务器">
          <el-select v-model="form.serverKey" filterable placeholder="选择服务器目标" style="width: 100%" :loading="loadingTargets">
            <el-option v-for="s in allServers" :key="s.key" :label="s.label" :value="s.key" />
          </el-select>
        </el-form-item>
        <el-form-item label="隧道模式">
          <el-radio-group v-model="form.kind">
            <el-radio-button value="local">本地转发 (-L)</el-radio-button>
            <el-radio-button value="reverse">反向转发 (-R)</el-radio-button>
            <el-radio-button value="socks">SOCKS5 代理 (-D)</el-radio-button>
          </el-radio-group>
        </el-form-item>
        <template v-if="form.kind === 'local'">
          <div class="form-grid">
            <el-form-item label="远端主机（默认 127.0.0.1）">
              <el-input v-model="form.remoteHost" placeholder="127.0.0.1" />
            </el-form-item>
            <el-form-item label="远端端口">
              <el-input-number v-model="form.remotePort" :min="1" :max="65535" style="width: 100%" />
            </el-form-item>
            <el-form-item label="本机监听端口（留空自动分配）">
              <el-input v-model="form.localPort" placeholder="例如 18080" />
            </el-form-item>
          </div>
        </template>
        <template v-else-if="form.kind === 'reverse'">
          <div class="form-grid">
            <el-form-item label="服务器绑定地址">
              <el-input v-model="form.remoteHost" placeholder="127.0.0.1" />
            </el-form-item>
            <el-form-item label="服务器监听端口">
              <el-input-number v-model="form.remotePort" :min="1" :max="65535" style="width: 100%" />
            </el-form-item>
            <el-form-item label="转发到本机地址:端口">
              <el-input v-model="form.localAddr" placeholder="127.0.0.1:3000" />
            </el-form-item>
          </div>
        </template>
        <template v-else>
          <el-form-item label="本机 SOCKS5 端口（留空自动分配，常见 1080）">
            <el-input v-model="form.localPort" placeholder="例如 1080" style="width: 220px" />
          </el-form-item>
        </template>
        <div class="form-actions">
          <el-button @click="showForm = false">取消</el-button>
          <el-button type="primary" :loading="creating" @click="createTunnel">建立隧道</el-button>
        </div>
      </el-form>
    </el-card>

    <div
      ref="listEl"
      v-loading="loading && !list.length"
      class="tunnel-list ferry-refresh-host"
      :class="{ 'ferry-refresh-shimmer': loading && list.length > 0 }"
    >
      <el-empty v-if="!list.length" description="当前没有活跃的 SSH 隧道" :image-size="64">
        <el-button type="primary" size="small" :icon="Plus" @click="showForm = true">新建一条隧道</el-button>
      </el-empty>
      <div v-for="t in list" :key="t.id || `${t.kind}:${t.local}:${t.remotePort}`" class="tunnel-card">
        <div class="tunnel-card-top">
          <el-tag size="small" :type="kindTagType(t.kind)">{{ kindLabel(t.kind) }}</el-tag>
          <span class="mono tunnel-ep">{{ endpointText(t) }}</span>
          <span class="spacer" />
          <el-tag v-if="t.failure" type="danger" size="small">监听异常，已关闭</el-tag>
          <template v-else>
            <span class="muted small">{{ t.draining ? '已停止接入，剩余连接' : '活跃连接' }} {{ t.active }}</span>
            <el-button v-if="t.id && !t.draining && t.active" size="small" link @click="drain(t)">停止接入</el-button>
            <el-button v-if="!t.draining" link size="small" :icon="CopyDocument" title="复制地址" @click="copyEndpoint(t)" />
            <el-button link size="small" type="danger" :icon="Delete" title="立即断开全部现有连接并关闭隧道" @click="closeOne(t)">立即断开</el-button>
          </template>
        </div>
        <div class="tunnel-card-meta">
          <span class="mono">{{ t.to }}</span>
          <span class="muted small">经 {{ t.server || t.target }}</span>
        </div>
        <div v-if="t.failure" class="small">{{ t.failure }}。请检查连接后重新建立隧道。</div>
      </div>
    </div>
  </el-drawer>
</template>

<style scoped>
.tunnel-toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 12px;
}
.spacer {
  flex: 1;
}
.tunnel-form-card {
  margin-bottom: 14px;
}
.form-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
  gap: 10px;
}
.form-actions {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}
.tunnel-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.tunnel-card {
  padding: 10px 12px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  background: var(--el-fill-color-extra-light);
}
.tunnel-card-top {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 8px;
}
.tunnel-card-top :deep(.el-button),
.tunnel-card-top :deep(.el-tag) {
  flex-shrink: 0;
  white-space: nowrap;
}
.tunnel-ep {
  min-width: 0;
  overflow-wrap: anywhere;
  font-weight: 600;
  font-size: 13.5px;
}
.tunnel-card-meta {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-top: 6px;
  font-size: 12.5px;
  color: var(--el-text-color-regular);
}
</style>
