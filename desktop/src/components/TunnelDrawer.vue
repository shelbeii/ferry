<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ElCard, ElMessage, ElMessageBox } from 'element-plus'
import 'element-plus/es/components/card/style/css'
import {
  CollectionTag,
  CopyDocument,
  Delete,
  EditPen,
  Plus,
  Refresh,
  Search,
  SwitchButton,
  VideoPlay,
} from '@element-plus/icons-vue'
import { call, FerryError, isSecretKind, type ForwardInfo, type Inspect, type SavedTunnel, type TunnelKind } from '../ferry'
import { connections, connectionsPath, projects, secretRequest, trustRequest } from '../state'
import {
  activeTunnels,
  canSaveActiveAsPreset,
  deleteTunnelPreset,
  drainTunnel,
  formatSavedRuleRoute,
  formatSavedRuleTitle,
  isAdhocTunnel,
  isTunnelLive,
  loadingTunnels,
  matchActiveTunnel,
  refreshTunnelState,
  sameConfigPath,
  saveActiveAsPreset,
  saveTunnelPreset,
  savedTunnels,
  startGroupedTunnels,
  startSavedTunnel,
  startServerTunnels,
  stopServerTunnels,
  stopTunnel,
  tunnelBusyIds,
  tunnelDrawerFilter,
  tunnelEndpointText,
  tunnelKindLabel,
  tunnelKindTagType,
  tunnelRuleErrors,
  tunnelServerKey,
  type SaveTunnelInput,
} from '../tunnels'
import { useCascade } from '../cascade'

const open = defineModel<boolean>({ required: true })

const listEl = ref<HTMLElement>()
const cascade = useCascade(listEl, ':scope > .tunnel-group, :scope > .tunnel-adhoc-section')
watch(
  [open, loadingTunnels],
  ([isOpen, isLoading], [wasOpen, wasLoading]) => {
    if (isOpen && !isLoading && (savedTunnels.value.length > 0 || activeTunnels.value.length > 0) && (!wasOpen || wasLoading)) {
      cascade.play()
    }
  },
  { flush: 'post' },
)

interface ServerChoice {
  key: string
  label: string
  shortTitle: string
  subtitle: string
  config: string
  target: string
  missing?: boolean
}

const projectTargets = ref<ServerChoice[]>([])
const loadingTargets = ref(false)
const searchQuery = ref('')
const showForm = ref(false)
const editingId = ref<string | null>(null)
const submitting = ref(false)
const batchBusy = ref<Record<string, boolean>>({})

const allServers = computed<ServerChoice[]>(() => {
  const out: ServerChoice[] = []
  if (connectionsPath.value) {
    for (const c of connections.value) {
      out.push({
        key: tunnelServerKey(connectionsPath.value, c.name),
        label: `[连接] ${c.title} (${c.user}@${c.host})`,
        shortTitle: c.title || c.name,
        subtitle: `${c.user}@${c.host}:${c.port}`,
        config: connectionsPath.value,
        target: c.name,
      })
    }
  }
  return [...out, ...projectTargets.value]
})

const serverByKey = computed(() => {
  const map = new Map<string, ServerChoice>()
  for (const s of allServers.value) map.set(s.key, s)
  return map
})

const form = ref({
  serverKey: '',
  name: '',
  kind: 'local' as TunnelKind,
  targetMode: 'host' as 'host' | 'container',
  remoteHost: '127.0.0.1',
  remotePort: 3306,
  container: '',
  localPort: '',
  localAddr: '127.0.0.1:3000',
  autoStart: false,
})

const formServers = computed<ServerChoice[]>(() => {
  const base = allServers.value
  if (!form.value.serverKey || base.some((s) => s.key === form.value.serverKey)) return base
  const editing = editingId.value ? savedTunnels.value.find((r) => r.id === editingId.value) : undefined
  if (!editing) return base
  return [
    {
      key: form.value.serverKey,
      label: `[已移除] ${editing.target} (${editing.config})`,
      shortTitle: editing.target,
      subtitle: editing.config,
      config: editing.config,
      target: editing.target,
      missing: true,
    },
    ...base,
  ]
})

const autoStartExposureWarning = computed(() => {
  if (!form.value.autoStart) return false
  if (form.value.kind === 'reverse') return true
  const h = form.value.remoteHost.trim()
  return h === '0.0.0.0' || h === '::'
})

const editingRuleActive = computed(() => {
  if (!editingId.value) return undefined
  const rule = savedTunnels.value.find((r) => r.id === editingId.value)
  if (!rule) return undefined
  const act = matchActiveTunnel(rule)
  return isTunnelLive(act) ? act : undefined
})

function defaultServerKey(): string {
  if (tunnelDrawerFilter.value) {
    const k = tunnelServerKey(tunnelDrawerFilter.value.config, tunnelDrawerFilter.value.target)
    if (serverByKey.value.has(k)) return k
  }
  return allServers.value[0]?.key ?? ''
}

function resetForm(presetServerKey?: string) {
  editingId.value = null
  form.value = {
    serverKey: presetServerKey || defaultServerKey(),
    name: '',
    kind: 'local',
    targetMode: 'host',
    remoteHost: '127.0.0.1',
    remotePort: 3306,
    container: '',
    localPort: '',
    localAddr: '127.0.0.1:3000',
    autoStart: false,
  }
}

function openCreateForm(serverKey?: string) {
  resetForm(serverKey)
  showForm.value = true
}

function openEditForm(rule: SavedTunnel) {
  editingId.value = rule.id
  form.value = {
    serverKey: tunnelServerKey(rule.config, rule.target),
    name: rule.name || '',
    kind: rule.kind || 'local',
    targetMode: rule.container ? 'container' : 'host',
    remoteHost: rule.host || '127.0.0.1',
    remotePort: rule.port || 3306,
    container: rule.container || '',
    localPort: rule.localPort ? String(rule.localPort) : '',
    localAddr: rule.localAddr || '127.0.0.1:3000',
    autoStart: !!rule.autoStart,
  }
  showForm.value = true
}

function toggleCreateForm() {
  if (showForm.value) {
    showForm.value = false
    editingId.value = null
  } else {
    openCreateForm()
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
            key: tunnelServerKey(p.path, t.name),
            label: `[${p.name}] ${t.title || t.name} (${t.user}@${t.host})`,
            shortTitle: `${p.name} · ${t.title || t.name}`,
            subtitle: `${t.user}@${t.host}:${t.port}`,
            config: p.path,
            target: t.name,
          })
        }
      } catch {
        // 单个项目配置有误时跳过
      }
    }
    projectTargets.value = out
    if (!form.value.serverKey) {
      form.value.serverKey = defaultServerKey()
    }
  } finally {
    loadingTargets.value = false
  }
}

let silentRefreshing = false
async function refresh(silent = false) {
  if (silent && silentRefreshing) return
  silentRefreshing = true
  try {
    await refreshTunnelState(silent)
  } finally {
    silentRefreshing = false
  }
}

watch(open, (v, _, cleanup) => {
  if (!v) return
  void refresh(false)
  void loadProjectTargets()
  if (showForm.value && !editingId.value) {
    form.value.serverKey = defaultServerKey()
  }
  const timer = window.setInterval(() => {
    if (!document.hidden && !loadingTunnels.value && !silentRefreshing && activeTunnels.value.some((t) => !t.failure)) {
      void refresh(true)
    }
  }, 4000)
  cleanup(() => window.clearInterval(timer))
})

watch(tunnelDrawerFilter, (scope) => {
  if (scope && showForm.value && !editingId.value) {
    form.value.serverKey = tunnelServerKey(scope.config, scope.target)
  }
})

function matchesScope(config: string, target: string): boolean {
  const scope = tunnelDrawerFilter.value
  if (!scope) return true
  return sameConfigPath(config, scope.config) && target === scope.target
}

function matchesSearch(haystack: string): boolean {
  const q = searchQuery.value.trim().toLowerCase()
  if (!q) return true
  return haystack.toLowerCase().includes(q)
}

interface RuleRow {
  rule: SavedTunnel
  active?: ForwardInfo
  live: boolean
  error: string
}

interface ServerGroup {
  key: string
  config: string
  target: string
  title: string
  subtitle: string
  missing: boolean
  rows: RuleRow[]
  liveCount: number
  stoppedRules: SavedTunnel[]
}

const serverGroups = computed<ServerGroup[]>(() => {
  const map = new Map<string, ServerGroup>()
  for (const rule of savedTunnels.value) {
    if (!matchesScope(rule.config, rule.target)) continue
    const key = tunnelServerKey(rule.config, rule.target)
    const srv = serverByKey.value.get(key)
    const active = matchActiveTunnel(rule)
    const live = isTunnelLive(active)
    const error = tunnelRuleErrors[rule.id] || (active?.failure ? active.failure : '')
    const searchText = [
      rule.name,
      rule.target,
      srv?.shortTitle,
      srv?.subtitle,
      formatSavedRuleRoute(rule, active),
      rule.kind,
    ]
      .filter(Boolean)
      .join(' ')
    if (!matchesSearch(searchText)) continue

    let group = map.get(key)
    if (!group) {
      group = {
        key,
        config: rule.config,
        target: rule.target,
        title: srv?.shortTitle || (tunnelDrawerFilter.value && sameConfigPath(rule.config, tunnelDrawerFilter.value.config) && rule.target === tunnelDrawerFilter.value.target ? tunnelDrawerFilter.value.title || rule.target : rule.target),
        subtitle: srv?.subtitle || rule.config,
        missing: !srv && !loadingTargets.value,
        rows: [],
        liveCount: 0,
        stoppedRules: [],
      }
      map.set(key, group)
    }
    group.rows.push({ rule, active, live, error })
    if (live) {
      group.liveCount++
    } else {
      group.stoppedRules.push(rule)
    }
  }
  return Array.from(map.values())
})

const visibleAdhocTunnels = computed<ForwardInfo[]>(() => {
  return activeTunnels.value.filter((t) => {
    if (!isAdhocTunnel(t)) return false
    if (!matchesScope(t.config, t.target)) return false
    const text = [t.target, t.server, t.to, tunnelEndpointText(t), t.kind].filter(Boolean).join(' ')
    return matchesSearch(text)
  })
})

const allStoppedVisibleRules = computed<SavedTunnel[]>(() => {
  return serverGroups.value.flatMap((g) => g.stoppedRules)
})

const visibleLiveCount = computed(() => {
  return activeTunnels.value.filter((t) => !t.failure && matchesScope(t.config, t.target)).length
})

const hasAnyVisibleContent = computed(() => serverGroups.value.length > 0 || visibleAdhocTunnels.value.length > 0)

function parseOptionalPort(raw: string, label: string): number | null {
  const s = raw.trim()
  if (!s) return 0
  if (!/^\d+$/.test(s)) {
    ElMessage.warning(`${label}请填写 1～65535 的整数（留空表示自动分配）`)
    return null
  }
  const n = Number(s)
  if (!Number.isInteger(n) || n < 1 || n > 65535) {
    ElMessage.warning(`${label}应为 1～65535`)
    return null
  }
  return n
}

function buildInputFromForm(): { srv: ServerChoice; input: SaveTunnelInput } | null {
  const srv = formServers.value.find((s) => s.key === form.value.serverKey)
  if (!srv) {
    ElMessage.warning('请先选择一台服务器')
    return null
  }
  const kind = form.value.kind
  const base: SaveTunnelInput = {
    id: editingId.value || undefined,
    name: form.value.name.trim() || undefined,
    config: srv.config,
    target: srv.target,
    kind,
    autoStart: form.value.autoStart,
  }
  if (kind === 'local') {
    const rp = Number(form.value.remotePort)
    if (!Number.isInteger(rp) || rp < 1 || rp > 65535) {
      ElMessage.warning('请输入 1～65535 的远端端口')
      return null
    }
    const lp = parseOptionalPort(form.value.localPort, '本机监听端口')
    if (lp === null) return null
    base.port = rp
    base.localPort = lp
    if (form.value.targetMode === 'container') {
      const container = form.value.container.trim()
      if (!container) {
        ElMessage.warning('请填写 Docker 容器名')
        return null
      }
      base.container = container
    } else {
      base.host = form.value.remoteHost.trim() || '127.0.0.1'
    }
  } else if (kind === 'reverse') {
    const rp = Number(form.value.remotePort)
    if (!Number.isInteger(rp) || rp < 1 || rp > 65535) {
      ElMessage.warning('请输入 1～65535 的服务器监听端口')
      return null
    }
    const la = form.value.localAddr.trim()
    if (!la.includes(':')) {
      ElMessage.warning('本机目标地址请写 host:port，例如 127.0.0.1:3000')
      return null
    }
    base.host = form.value.remoteHost.trim() || '127.0.0.1'
    base.port = rp
    base.localAddr = la
  } else {
    const lp = parseOptionalPort(form.value.localPort, '本机 SOCKS5 端口')
    if (lp === null) return null
    base.localPort = lp
  }
  return { srv, input: base }
}

async function submitSave(mode: 'save-only' | 'save-and-start' | 'restart-after-save') {
  if (submitting.value) return
  const built = buildInputFromForm()
  if (!built) return
  submitting.value = true
  try {
    const oldActive = editingRuleActive.value
    const saved = await saveTunnelPreset(built.input)
    if (mode === 'save-only') {
      ElMessage.success(editingId.value ? '隧道规则已更新' : '隧道规则已保存')
      showForm.value = false
      editingId.value = null
      return
    }
    if (mode === 'restart-after-save' && oldActive) {
      await stopTunnel(oldActive, true)
    }
    const res = await startSavedTunnel(saved, { silentToast: false })
    if (res.ok || res.authPaused) {
      showForm.value = false
      editingId.value = null
    }
  } catch (e) {
    ElMessage.error((e as Error).message)
  } finally {
    submitting.value = false
  }
}

async function submitAdhocTunnel(srv: ServerChoice, args: string[]) {
  if (submitting.value) return
  submitting.value = true
  try {
    const info = await call<ForwardInfo>(args)
    ElMessage.success(`隧道已建立：${tunnelEndpointText(info)}`)
    showForm.value = false
    editingId.value = null
    await refresh(true)
  } catch (e) {
    const err = e as Error
    const detail = e instanceof FerryError ? e.detail : undefined
    if (detail?.kind === 'unknown-host' || (e instanceof FerryError && e.unknownHost)) {
      trustRequest.value = { target: srv.target, config: srv.config, retry: () => void submitAdhocTunnel(srv, args) }
    } else if (detail && isSecretKind(detail.kind)) {
      secretRequest.value = { detail, config: srv.config, retry: () => void submitAdhocTunnel(srv, args) }
    } else {
      ElMessage.error(err.message)
    }
  } finally {
    submitting.value = false
  }
}

async function createAdhocTunnel() {
  const built = buildInputFromForm()
  if (!built) return
  const { srv, input } = built
  let args: string[]
  if (input.kind === 'local') {
    args = ['forward', srv.target, String(input.port), '-c', srv.config]
    if (input.container) args.push('--container', input.container)
    else if (input.host && input.host !== '127.0.0.1') args.push('--host', input.host)
    if (input.localPort && input.localPort > 0) args.push('--local-port', String(input.localPort))
  } else if (input.kind === 'reverse') {
    args = ['forward', 'reverse', srv.target, String(input.port), input.localAddr || '', '-c', srv.config]
    if (input.host) args.push('--host', input.host)
  } else {
    args = ['forward', 'socks', srv.target, '-c', srv.config]
    if (input.localPort && input.localPort > 0) args.push('--local-port', String(input.localPort))
  }
  args.push('--persistent')
  await submitAdhocTunnel(srv, args)
}

async function copyEndpoint(t: ForwardInfo) {
  const txt = tunnelEndpointText(t)
  try {
    await navigator.clipboard.writeText(txt)
    ElMessage.success(`已复制 ${txt}`)
  } catch {
    ElMessage.error('复制失败')
  }
}

async function handleDeleteRule(row: RuleRow) {
  const title = formatSavedRuleTitle(row.rule)
  const msg = row.live
    ? `删除规则「${title}」？同时会关闭当前正在运行的这条隧道。`
    : `删除已保存的隧道规则「${title}」？`
  try {
    await ElMessageBox.confirm(msg, '删除隧道规则', {
      type: 'warning',
      confirmButtonText: '删除',
    })
  } catch {
    return
  }
  try {
    if (row.live && row.active) {
      await stopTunnel(row.active, true)
    }
    await deleteTunnelPreset(row.rule.id)
    if (editingId.value === row.rule.id) {
      showForm.value = false
      editingId.value = null
    }
    ElMessage.success('已删除隧道规则')
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

async function startGroup(group: ServerGroup) {
  if (!group.stoppedRules.length || batchBusy.value[group.key]) return
  batchBusy.value[group.key] = true
  try {
    await startServerTunnels(group.stoppedRules)
  } finally {
    delete batchBusy.value[group.key]
  }
}

async function stopGroup(group: ServerGroup) {
  if (!group.liveCount || batchBusy.value[group.key]) return
  batchBusy.value[group.key] = true
  try {
    await stopServerTunnels(group.config, group.target)
  } finally {
    delete batchBusy.value[group.key]
  }
}

async function startAllVisible() {
  if (!allStoppedVisibleRules.value.length || batchBusy.value.__all) return
  batchBusy.value.__all = true
  try {
    await startGroupedTunnels(allStoppedVisibleRules.value)
  } finally {
    delete batchBusy.value.__all
  }
}

async function closeAllVisible() {
  const scope = tunnelDrawerFilter.value
  try {
    if (scope) {
      await stopServerTunnels(scope.config, scope.target)
    } else {
      await call(['forward', 'close'])
      ElMessage.success('已关闭全部活跃隧道')
      await refresh(true)
    }
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

async function promoteAdhocToSaved(t: ForwardInfo) {
  try {
    const saved = await saveActiveAsPreset(t)
    ElMessage.success(`已保存为规则：${formatSavedRuleTitle(saved)}`)
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

function clearScope() {
  tunnelDrawerFilter.value = null
}
</script>

<template>
  <el-drawer v-model="open" title="SSH 隧道管理" size="min(680px, 94vw)" append-to-body>
    <div v-if="tunnelDrawerFilter" class="tunnel-scope-bar">
      <span class="scope-text">
        当前服务器：<strong>{{ tunnelDrawerFilter.title || tunnelDrawerFilter.target }}</strong>
      </span>
      <el-button link type="primary" size="small" @click="clearScope">查看全部服务器</el-button>
    </div>

    <div class="tunnel-toolbar">
      <el-button type="primary" size="small" :icon="Plus" @click="toggleCreateForm">
        {{ showForm ? '收起表单' : '新建规则' }}
      </el-button>
      <el-input
        v-model="searchQuery"
        size="small"
        clearable
        :prefix-icon="Search"
        placeholder="筛选备注、服务器或端口…"
        class="tunnel-search"
        aria-label="筛选隧道规则"
      />
      <el-button size="small" :icon="Refresh" :loading="loadingTunnels" @click="refresh(false)">刷新</el-button>
      <el-button
        v-if="allStoppedVisibleRules.length"
        size="small"
        type="success"
        plain
        :icon="VideoPlay"
        :loading="!!batchBusy.__all"
        @click="startAllVisible"
      >
        全部开启 ({{ allStoppedVisibleRules.length }})
      </el-button>
      <el-button
        v-if="visibleLiveCount > 0"
        size="small"
        type="danger"
        plain
        :icon="SwitchButton"
        @click="closeAllVisible"
      >
        {{ tunnelDrawerFilter ? '断开本机全部' : '断开全部' }}
      </el-button>
    </div>

    <el-card v-if="showForm" shadow="never" class="tunnel-form-card">
      <div class="form-header">
        <strong>{{ editingId ? '编辑 SSH 隧道规则' : '新建 SSH 隧道规则' }}</strong>
        <span class="muted small">保存在本机，不写入项目 ferry.yaml，手动/已保存隧道不因空闲自动断开</span>
      </div>
      <el-form label-position="top" size="small">
        <div class="form-grid-2">
          <el-form-item label="服务器">
            <el-select v-model="form.serverKey" filterable placeholder="选择服务器目标" style="width: 100%" :loading="loadingTargets">
              <el-option v-for="s in formServers" :key="s.key" :label="s.label" :value="s.key" />
            </el-select>
          </el-form-item>
          <el-form-item label="备注名称（可选）">
            <el-input v-model="form.name" maxlength="80" placeholder="例如：测试库 MySQL / 内网 Redis" clearable />
          </el-form-item>
        </div>

        <el-form-item label="隧道模式">
          <el-radio-group v-model="form.kind">
            <el-radio-button value="local">本地转发 (-L)</el-radio-button>
            <el-radio-button value="reverse">反向转发 (-R)</el-radio-button>
            <el-radio-button value="socks">SOCKS5 代理 (-D)</el-radio-button>
          </el-radio-group>
        </el-form-item>

        <template v-if="form.kind === 'local'">
          <el-form-item label="远端目标类型">
            <el-radio-group v-model="form.targetMode" size="small">
              <el-radio-button value="host">服务器地址与端口</el-radio-button>
              <el-radio-button value="container">Docker 容器内部端口</el-radio-button>
            </el-radio-group>
          </el-form-item>
          <div class="form-grid">
            <el-form-item v-if="form.targetMode === 'host'" label="远端主机（默认 127.0.0.1）">
              <el-input v-model="form.remoteHost" placeholder="127.0.0.1" />
            </el-form-item>
            <el-form-item v-else label="Docker 容器名">
              <el-input v-model="form.container" placeholder="例如 mysql 或 redis" />
            </el-form-item>
            <el-form-item :label="form.targetMode === 'container' ? '容器端口' : '远端端口'">
              <el-input-number v-model="form.remotePort" :min="1" :max="65535" style="width: 100%" />
            </el-form-item>
            <el-form-item label="本机监听端口（留空自动分配）">
              <el-input v-model="form.localPort" placeholder="例如 13306" />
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
            <el-input v-model="form.localPort" placeholder="例如 1080" style="width: 240px" />
          </el-form-item>
        </template>

        <div class="form-auto-row">
          <el-checkbox v-model="form.autoStart">
            连接这台服务器时自动开启此隧道
          </el-checkbox>
          <span class="muted small">仅在你主动打开并连通该服务器后触发，手动关闭后本次会话不重复拉起</span>
        </div>
        <el-alert
          v-if="autoStartExposureWarning"
          type="warning"
          :closable="false"
          show-icon
          class="form-warn"
          title="反向转发 (-R) 或 0.0.0.0 绑定会将端口暴露到服务器侧，请确认目标服务可信后再启用自动开启。"
        />

        <div class="form-actions">
          <el-button @click="showForm = false; editingId = null">取消</el-button>
          <template v-if="editingId">
            <el-button :loading="submitting" @click="submitSave('save-only')">保存修改</el-button>
            <el-button v-if="editingRuleActive" type="primary" :loading="submitting" @click="submitSave('restart-after-save')">
              保存并重启隧道
            </el-button>
            <el-button v-else type="primary" :loading="submitting" @click="submitSave('save-and-start')">
              保存并开启
            </el-button>
          </template>
          <template v-else>
            <el-button :loading="submitting" @click="createAdhocTunnel">仅临时开启</el-button>
            <el-button :loading="submitting" @click="submitSave('save-only')">仅保存</el-button>
            <el-button type="primary" :loading="submitting" @click="submitSave('save-and-start')">保存并开启</el-button>
          </template>
        </div>
      </el-form>
    </el-card>

    <div
      ref="listEl"
      v-loading="loadingTunnels && !hasAnyVisibleContent"
      class="tunnel-list ferry-refresh-host"
      :class="{ 'ferry-refresh-shimmer': loadingTunnels && hasAnyVisibleContent }"
    >
      <el-empty
        v-if="!hasAnyVisibleContent"
        :description="searchQuery ? '没有匹配的隧道规则' : tunnelDrawerFilter ? '这台服务器还没有保存或运行中的 SSH 隧道' : '还没有保存或运行中的 SSH 隧道'"
        :image-size="64"
      >
        <el-button v-if="searchQuery" size="small" @click="searchQuery = ''">清空筛选</el-button>
        <el-button v-else type="primary" size="small" :icon="Plus" @click="openCreateForm()">新建一条隧道规则</el-button>
      </el-empty>

      <!-- 按服务器分组展示已保存的隧道规则 -->
      <section v-for="group in serverGroups" :key="group.key" class="tunnel-group">
        <div class="tunnel-group-head">
          <div class="group-ident">
            <span class="group-title">{{ group.title }}</span>
            <span class="group-sub mono">{{ group.subtitle }}</span>
            <el-tag v-if="group.missing" type="warning" size="small" effect="plain">配置不在列表中</el-tag>
          </div>
          <div class="group-actions">
            <span class="group-count mono">{{ group.liveCount }}/{{ group.rows.length }} 运行</span>
            <el-button
              v-if="group.stoppedRules.length"
              size="small"
              type="primary"
              plain
              :icon="VideoPlay"
              :loading="!!batchBusy[group.key]"
              @click="startGroup(group)"
            >
              全部开启
            </el-button>
            <el-button
              v-if="group.liveCount > 0"
              size="small"
              type="danger"
              plain
              :loading="!!batchBusy[group.key]"
              @click="stopGroup(group)"
            >
              全部断开
            </el-button>
            <el-button size="small" text :icon="Plus" title="为该服务器新增规则" @click="openCreateForm(group.key)" />
          </div>
        </div>

        <div class="group-cards">
          <div
            v-for="row in group.rows"
            :key="row.rule.id"
            class="tunnel-card"
            :class="{ live: row.live, failed: !!row.error }"
          >
            <div class="tunnel-card-top">
              <span
                class="status-dot"
                :class="row.live ? (row.active?.draining ? 'draining' : 'live') : row.error ? 'err' : 'off'"
                :title="row.live ? (row.active?.draining ? '停止接入中' : '运行中') : row.error ? '上次开启失败' : '未开启'"
              />
              <el-tag size="small" :type="tunnelKindTagType(row.rule.kind)">{{ tunnelKindLabel(row.rule.kind) }}</el-tag>
              <span class="rule-title">{{ formatSavedRuleTitle(row.rule) }}</span>
              <el-tag v-if="row.rule.autoStart" size="small" type="info" effect="plain">自动开启</el-tag>
              <span class="spacer" />

              <template v-if="row.live && row.active">
                <span class="muted small">{{ row.active.draining ? '剩余连接' : '活跃' }} {{ row.active.active }}</span>
                <el-button
                  v-if="row.active.id && !row.active.draining && row.active.active > 0"
                  size="small"
                  link
                  @click="drainTunnel(row.active)"
                >
                  停止接入
                </el-button>
                <el-button
                  v-if="!row.active.draining"
                  link
                  size="small"
                  :icon="CopyDocument"
                  title="复制监听地址"
                  @click="copyEndpoint(row.active)"
                />
                <el-button
                  link
                  size="small"
                  type="danger"
                  :icon="SwitchButton"
                  :loading="!!tunnelBusyIds[row.rule.id]"
                  title="立即断开该隧道"
                  @click="stopTunnel(row.active)"
                >
                  断开
                </el-button>
              </template>
              <template v-else>
                <el-button
                  type="primary"
                  size="small"
                  plain
                  :icon="VideoPlay"
                  :loading="!!tunnelBusyIds[row.rule.id]"
                  @click="startSavedTunnel(row.rule)"
                >
                  开启
                </el-button>
              </template>

              <el-button link size="small" :icon="EditPen" title="编辑规则" @click="openEditForm(row.rule)" />
              <el-button link size="small" type="danger" :icon="Delete" title="删除规则" @click="handleDeleteRule(row)" />
            </div>

            <div class="tunnel-card-meta">
              <span class="mono route-text">{{ formatSavedRuleRoute(row.rule, row.active) }}</span>
              <span v-if="row.live && row.active" class="mono small live-ep">
                {{ tunnelEndpointText(row.active) }}
              </span>
            </div>

            <div v-if="row.error" class="tunnel-error-line">
              {{ row.error }}
            </div>
          </div>
        </div>
      </section>

      <!-- 未保存的临时运行中隧道（如软件页打开网页、命令行启动、或仅临时开启） -->
      <section v-if="visibleAdhocTunnels.length" class="tunnel-adhoc-section">
        <div class="tunnel-section-label">
          <span>临时隧道</span>
          <span class="muted small">{{ visibleAdhocTunnels.length }} 条未保存为常用规则</span>
        </div>
        <div class="group-cards">
          <div
            v-for="t in visibleAdhocTunnels"
            :key="t.id || `${t.kind}:${t.local}:${t.remotePort}`"
            class="tunnel-card"
            :class="{ live: !t.failure, failed: !!t.failure }"
          >
            <div class="tunnel-card-top">
              <span class="status-dot" :class="t.failure ? 'err' : t.draining ? 'draining' : 'live'" />
              <el-tag size="small" :type="tunnelKindTagType(t.kind)">{{ tunnelKindLabel(t.kind) }}</el-tag>
              <span class="mono tunnel-ep">{{ tunnelEndpointText(t) }}</span>
              <span class="spacer" />
              <el-tag v-if="t.failure" type="danger" size="small">监听异常，已关闭</el-tag>
              <template v-else>
                <span class="muted small">{{ t.draining ? '剩余连接' : '活跃' }} {{ t.active }}</span>
                <el-button v-if="t.id && !t.draining && t.active > 0" size="small" link @click="drainTunnel(t)">停止接入</el-button>
                <el-button v-if="!t.draining" link size="small" :icon="CopyDocument" title="复制地址" @click="copyEndpoint(t)" />
                <el-button
                  v-if="canSaveActiveAsPreset(t)"
                  link
                  size="small"
                  type="primary"
                  :icon="CollectionTag"
                  title="保存为常用规则，下次可一键开启"
                  @click="promoteAdhocToSaved(t)"
                >
                  存为规则
                </el-button>
                <el-button
                  link
                  size="small"
                  type="danger"
                  :icon="Delete"
                  :loading="!!tunnelBusyIds[t.id || String(t.local)]"
                  title="立即断开全部现有连接并关闭隧道"
                  @click="stopTunnel(t)"
                >
                  断开
                </el-button>
              </template>
            </div>
            <div class="tunnel-card-meta">
              <span class="mono route-text">{{ t.to }}</span>
              <span class="muted small">经 {{ t.server || t.target }}</span>
            </div>
            <div v-if="t.failure" class="tunnel-error-line">{{ t.failure }}。请检查连接后重新建立隧道。</div>
          </div>
        </div>
      </section>
    </div>
  </el-drawer>
</template>

<style scoped>
.tunnel-scope-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 10px;
  padding: 6px 10px;
  border-radius: 8px;
  background: var(--el-color-primary-light-9);
  border: 1px solid var(--el-color-primary-light-7);
  font-size: 12.5px;
}
.scope-text {
  min-width: 0;
  overflow-wrap: anywhere;
}
.tunnel-toolbar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-bottom: 12px;
}
.tunnel-search {
  flex: 1;
  min-width: 150px;
}
.spacer {
  flex: 1;
}
.tunnel-form-card {
  margin-bottom: 14px;
}
.form-header {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  justify-content: space-between;
  gap: 4px 10px;
  margin-bottom: 10px;
}
.form-grid-2 {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 0 12px;
}
.form-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
  gap: 0 10px;
}
.form-auto-row {
  display: flex;
  flex-direction: column;
  gap: 2px;
  margin-bottom: 10px;
}
.form-warn {
  margin-bottom: 10px;
}
.form-actions {
  display: flex;
  justify-content: flex-end;
  flex-wrap: wrap;
  gap: 8px;
}
.tunnel-list {
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.tunnel-group {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 10px 12px;
  border-radius: 10px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-blank);
}
.tunnel-group-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 6px 10px;
  padding-bottom: 6px;
  border-bottom: 1px solid var(--el-border-color-extra-light);
}
.group-ident {
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 6px;
  min-width: 0;
}
.group-title {
  font-weight: 600;
  font-size: 13.5px;
}
.group-sub {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  overflow-wrap: anywhere;
}
.group-actions {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-shrink: 0;
}
.group-count {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
}
.group-cards {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.tunnel-adhoc-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.tunnel-section-label {
  display: flex;
  align-items: baseline;
  gap: 8px;
  font-size: 12.5px;
  font-weight: 600;
  color: var(--el-text-color-regular);
  padding: 0 2px;
}
.tunnel-card {
  padding: 9px 11px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  background: var(--el-fill-color-extra-light);
  transition: border-color 0.15s ease;
}
.tunnel-card.live {
  border-color: var(--el-color-success-light-5);
}
.tunnel-card.failed {
  border-color: var(--el-color-danger-light-5);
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
.status-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
}
.status-dot.live {
  background: var(--el-color-success);
}
.status-dot.draining {
  background: var(--el-color-warning);
}
.status-dot.err {
  background: var(--el-color-danger);
}
.status-dot.off {
  background: var(--el-border-color-darker);
}
.rule-title {
  font-weight: 600;
  font-size: 13px;
  min-width: 0;
  overflow-wrap: anywhere;
}
.tunnel-ep {
  min-width: 0;
  overflow-wrap: anywhere;
  font-weight: 600;
  font-size: 13px;
}
.tunnel-card-meta {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 4px 10px;
  margin-top: 5px;
  font-size: 12px;
  color: var(--el-text-color-regular);
}
.route-text {
  overflow-wrap: anywhere;
}
.live-ep {
  color: var(--el-color-success-dark-2);
}
.tunnel-error-line {
  margin-top: 6px;
  padding: 5px 8px;
  border-radius: 6px;
  background: var(--el-color-danger-light-9);
  color: var(--el-color-danger);
  font-size: 12px;
  line-height: 1.45;
  overflow-wrap: anywhere;
}
</style>
