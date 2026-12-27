<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  ArrowUp,
  Close,
  CollectionTag,
  CopyDocument,
  Delete,
  EditPen,
  Monitor,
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
  closeAllTunnels,
  openAdhocTunnel,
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
  tunnelRuleErrors,
  tunnelServerKey,
  type SaveTunnelInput,
} from '../tunnels'
import { useCascade } from '../cascade'
import GlassSwitch from './glass/GlassSwitch.vue'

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

const modeDescription = computed(() => {
  if (form.value.kind === 'reverse') return '将本机端口暴露到服务器侧监听'
  if (form.value.kind === 'socks') return '经服务器建立本机 SOCKS5 动态代理'
  return '将服务器或内网端口映射至本机'
})

const routePreview = computed(() => {
  const lp = form.value.localPort.trim()
  if (form.value.kind === 'reverse') {
    const host = form.value.remoteHost.trim() || '127.0.0.1'
    const port = form.value.remotePort || '?'
    return {
      fromTag: '远端',
      fromAddr: `${host}:${port}`,
      toTag: '本机',
      toAddr: form.value.localAddr.trim() || '127.0.0.1:3000',
    }
  }
  if (form.value.kind === 'socks') {
    return {
      fromTag: '本机代理',
      fromAddr: `socks5://127.0.0.1:${lp || '(自动)'}`,
      toTag: '转发',
      toAddr: '经服务器动态代理',
    }
  }
  const toTag = form.value.targetMode === 'container' ? '容器' : '远端'
  const toHost = form.value.targetMode === 'container'
    ? form.value.container.trim() || '<容器名>'
    : form.value.remoteHost.trim() || '127.0.0.1'
  return {
    fromTag: '本机',
    fromAddr: `127.0.0.1:${lp || '(自动)'}`,
    toTag,
    toAddr: `${toHost}:${form.value.remotePort || '?'}`,
  }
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

function closeForm() {
  showForm.value = false
  editingId.value = null
}

function toggleCreateForm() {
  if (showForm.value) {
    closeForm()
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

const totalVisibleSavedCount = computed(() => {
  return serverGroups.value.reduce((sum, g) => sum + g.rows.length, 0)
})

const visibleLiveCount = computed(() => {
  return activeTunnels.value.filter((t) => !t.failure && matchesScope(t.config, t.target)).length
})

const hasAnyVisibleContent = computed(() => serverGroups.value.length > 0 || visibleAdhocTunnels.value.length > 0)

function kindToneClass(kind?: string): string {
  if (kind === 'reverse') return 'tone-reverse'
  if (kind === 'socks') return 'tone-socks'
  return 'tone-local'
}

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
  const submitted = form.value
  submitting.value = true
  try {
    const oldActive = editingRuleActive.value
    const saved = await saveTunnelPreset(built.input)
    if (mode === 'save-only') {
      ElMessage.success(built.input.id ? '隧道规则已更新' : '隧道规则已保存')
      if (form.value === submitted) closeForm()
      return
    }
    // 保存已经落盘。即使开启失败，原表单重试也应更新同一条规则。
    if (form.value === submitted && showForm.value) editingId.value = saved.id
    if (mode === 'restart-after-save' && oldActive) {
      if (!(await stopTunnel(oldActive))) return
    }
    const res = await startSavedTunnel(saved, { silentToast: false })
    if (form.value === submitted && (res.ok || res.authPaused)) {
      closeForm()
    }
  } catch (e) {
    ElMessage.error((e as Error).message)
  } finally {
    submitting.value = false
  }
}

async function submitAdhocTunnel(srv: ServerChoice, args: string[], submitted = form.value) {
  if (submitting.value) return
  submitting.value = true
  try {
    const info = await openAdhocTunnel(args)
    ElMessage.success(`隧道已建立：${tunnelEndpointText(info)}`)
    if (form.value === submitted) closeForm()
  } catch (e) {
    const err = e as Error
    const detail = e instanceof FerryError ? e.detail : undefined
    if (detail?.kind === 'unknown-host' || (e instanceof FerryError && e.unknownHost)) {
      trustRequest.value = { target: srv.target, config: srv.config, retry: () => void submitAdhocTunnel(srv, args, submitted) }
    } else if (detail && isSecretKind(detail.kind)) {
      secretRequest.value = { detail, config: srv.config, retry: () => void submitAdhocTunnel(srv, args, submitted) }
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
      if (!(await stopTunnel(row.active))) return
    }
    await deleteTunnelPreset(row.rule.id)
    if (editingId.value === row.rule.id) {
      closeForm()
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
      await closeAllTunnels()
      ElMessage.success('已关闭全部活跃隧道')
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
  <el-drawer v-model="open" title="SSH 隧道管理" size="min(680px, 94vw)" class="tunnel-drawer" append-to-body>
    <div class="tunnel-drawer-content">
      <div v-if="tunnelDrawerFilter" class="tunnel-scope-bar">
        <span class="scope-ident">
          <el-icon class="scope-icon"><Monitor /></el-icon>
          <span class="scope-label">当前服务器</span>
          <strong class="scope-name">{{ tunnelDrawerFilter.title || tunnelDrawerFilter.target }}</strong>
        </span>
        <el-button link type="primary" size="small" @click="clearScope">查看全部服务器</el-button>
      </div>

      <div class="tunnel-toolbar">
        <el-input
          v-model="searchQuery"
          clearable
          :prefix-icon="Search"
          placeholder="筛选备注、服务器或端口…"
          class="tunnel-search"
          aria-label="筛选隧道规则"
        />
        <div class="toolbar-actions">
          <el-button :icon="Refresh" :loading="loadingTunnels" @click="refresh(false)">刷新</el-button>
          <el-button
            :type="showForm ? 'default' : 'primary'"
            :icon="showForm ? ArrowUp : Plus"
            @click="toggleCreateForm"
          >
            {{ showForm ? '收起表单' : '新建规则' }}
          </el-button>
        </div>
      </div>

      <div v-if="hasAnyVisibleContent || visibleLiveCount > 0" class="tunnel-summary-bar">
        <div class="summary-stats">
          <span class="stat-pill" :class="{ live: visibleLiveCount > 0 }">
            <span class="stat-dot" />
            运行中 <strong>{{ visibleLiveCount }}</strong>
          </span>
          <span v-if="totalVisibleSavedCount > 0" class="stat-meta">
            已保存 {{ totalVisibleSavedCount }}
          </span>
          <span v-if="visibleAdhocTunnels.length > 0" class="stat-meta">
            临时 {{ visibleAdhocTunnels.length }}
          </span>
        </div>
        <div class="summary-ops">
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
      </div>

      <section v-if="showForm" class="tunnel-form-panel">
        <header class="form-head">
          <div class="form-head-copy">
            <div class="form-title-row">
              <strong>{{ editingId ? '编辑 SSH 隧道规则' : '新建 SSH 隧道规则' }}</strong>
              <span v-if="editingId" class="form-mode-badge">编辑中</span>
            </div>
            <p class="form-sub">保存在本机，不写入项目 ferry.yaml；手动及已保存隧道不因空闲自动断开</p>
          </div>
          <button type="button" class="form-close-btn" title="收起表单" aria-label="收起表单" @click="closeForm">
            <el-icon><Close /></el-icon>
          </button>
        </header>

        <el-form label-position="top" class="tunnel-form" @submit.prevent>
          <el-form-item label="服务器">
            <el-select v-model="form.serverKey" filterable placeholder="选择服务器目标" style="width: 100%" :loading="loadingTargets">
              <el-option v-for="s in formServers" :key="s.key" :label="s.label" :value="s.key" />
            </el-select>
          </el-form-item>

          <div class="form-mode-name-row">
            <el-form-item label="隧道模式" class="mode-form-item">
              <el-radio-group v-model="form.kind">
                <el-radio-button value="local">本地转发 (-L)</el-radio-button>
                <el-radio-button value="reverse">反向转发 (-R)</el-radio-button>
                <el-radio-button value="socks">SOCKS5 (-D)</el-radio-button>
              </el-radio-group>
            </el-form-item>
            <el-form-item class="name-form-item">
              <template #label>
                <span>备注名称</span>
                <span class="field-hint">可选</span>
              </template>
              <el-input v-model="form.name" maxlength="80" placeholder="如：测试库 MySQL / 内网 Redis" clearable />
            </el-form-item>
          </div>

          <div class="form-mapping-box">
            <template v-if="form.kind === 'local'">
              <div class="mapping-head">
                <div class="mapping-head-copy">
                  <span class="mapping-title">端口映射</span>
                  <span class="mapping-caption">{{ modeDescription }}</span>
                </div>
                <el-radio-group v-model="form.targetMode" size="small">
                  <el-radio-button value="host">服务器地址</el-radio-button>
                  <el-radio-button value="container">Docker 容器</el-radio-button>
                </el-radio-group>
              </div>
              <div class="mapping-grid mapping-grid-local">
                <el-form-item v-if="form.targetMode === 'host'">
                  <template #label>
                    <span>远端主机</span>
                    <span class="field-hint">默认 127.0.0.1</span>
                  </template>
                  <el-input v-model="form.remoteHost" class="mono-input" placeholder="127.0.0.1" />
                </el-form-item>
                <el-form-item v-else label="Docker 容器名">
                  <el-input v-model="form.container" class="mono-input" placeholder="例如 mysql 或 redis" />
                </el-form-item>
                <el-form-item :label="form.targetMode === 'container' ? '容器端口' : '远端端口'">
                  <el-input-number v-model="form.remotePort" :min="1" :max="65535" :controls="false" class="port-input" />
                </el-form-item>
                <el-form-item>
                  <template #label>
                    <span>本机端口</span>
                    <span class="field-hint">留空自动</span>
                  </template>
                  <el-input v-model="form.localPort" class="mono-input" placeholder="例如 13306" />
                </el-form-item>
              </div>
            </template>

            <template v-else-if="form.kind === 'reverse'">
              <div class="mapping-head">
                <div class="mapping-head-copy">
                  <span class="mapping-title">反向映射</span>
                  <span class="mapping-caption">{{ modeDescription }}</span>
                </div>
              </div>
              <div class="mapping-grid mapping-grid-reverse">
                <el-form-item>
                  <template #label>
                    <span>服务器绑定</span>
                    <span class="field-hint">默认 127.0.0.1</span>
                  </template>
                  <el-input v-model="form.remoteHost" class="mono-input" placeholder="127.0.0.1" />
                </el-form-item>
                <el-form-item label="监听端口">
                  <el-input-number v-model="form.remotePort" :min="1" :max="65535" :controls="false" class="port-input" />
                </el-form-item>
                <el-form-item label="本机目标地址">
                  <el-input v-model="form.localAddr" class="mono-input" placeholder="127.0.0.1:3000" />
                </el-form-item>
              </div>
            </template>

            <template v-else>
              <div class="mapping-head">
                <div class="mapping-head-copy">
                  <span class="mapping-title">代理监听</span>
                  <span class="mapping-caption">{{ modeDescription }}</span>
                </div>
              </div>
              <el-form-item class="socks-port-item">
                <template #label>
                  <span>本机 SOCKS5 端口</span>
                  <span class="field-hint">留空自动分配，常见 1080</span>
                </template>
                <el-input v-model="form.localPort" class="mono-input socks-input" placeholder="例如 1080" />
              </el-form-item>
            </template>

            <div class="route-preview" aria-label="隧道映射预览">
              <span class="preview-endpoint">
                <span class="preview-tag">{{ routePreview.fromTag }}</span>
                <span class="mono preview-addr">{{ routePreview.fromAddr }}</span>
              </span>
              <span class="preview-arrow" aria-hidden="true">→</span>
              <span class="preview-endpoint">
                <span class="preview-tag">{{ routePreview.toTag }}</span>
                <span class="mono preview-addr">{{ routePreview.toAddr }}</span>
              </span>
            </div>
          </div>

          <div class="form-auto-box">
            <div class="form-auto-copy" @click="form.autoStart = !form.autoStart">
              <span class="form-auto-title">连接这台服务器时自动开启此隧道</span>
              <span class="form-auto-desc">仅在主动打开并连通该服务器后触发，手动关闭后本次会话不重复拉起</span>
            </div>
            <GlassSwitch v-model="form.autoStart" size="small" aria-label="连接这台服务器时自动开启此隧道" />
          </div>

          <el-alert
            v-if="autoStartExposureWarning"
            type="warning"
            :closable="false"
            show-icon
            class="form-warn"
            title="反向转发 (-R) 或 0.0.0.0 绑定会将端口暴露到服务器侧，请确认目标服务可信后再启用自动开启。"
          />

          <div class="form-footer">
            <div class="form-footer-left">
              <el-button v-if="!editingId" link size="small" class="adhoc-trigger" :loading="submitting" @click="createAdhocTunnel">
                仅临时开启（不保存）
              </el-button>
              <span v-else-if="editingRuleActive" class="editing-live-hint">
                <span class="status-dot live" />
                该规则当前运行中
              </span>
            </div>
            <div class="form-footer-right">
              <el-button @click="closeForm">取消</el-button>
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
                <el-button :loading="submitting" @click="submitSave('save-only')">仅保存</el-button>
                <el-button type="primary" :loading="submitting" @click="submitSave('save-and-start')">保存并开启</el-button>
              </template>
            </div>
          </div>
        </el-form>
      </section>

      <div
        ref="listEl"
        v-loading="loadingTunnels && !hasAnyVisibleContent"
        class="tunnel-list ferry-refresh-host"
        :class="{ 'ferry-refresh-shimmer': loadingTunnels && hasAnyVisibleContent }"
      >
        <div v-if="!hasAnyVisibleContent && showForm && !searchQuery" class="tunnel-empty-compact">
          <span>{{ tunnelDrawerFilter ? '该服务器暂无已保存或运行中的隧道，填写上方表单即可保存或开启' : '暂无已保存或运行中的 SSH 隧道，填写上方表单即可保存或开启' }}</span>
        </div>

        <div v-else-if="!hasAnyVisibleContent" class="tunnel-empty-panel">
          <div class="empty-glyph" aria-hidden="true">
            <svg viewBox="0 0 48 48" fill="none">
              <rect x="6" y="14" width="12" height="20" rx="3.5" stroke="currentColor" stroke-width="2" />
              <rect x="30" y="14" width="12" height="20" rx="3.5" stroke="currentColor" stroke-width="2" />
              <path d="M18 21h12m0 0-3-3m3 3-3 3" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" />
              <path d="M30 27H18m0 0 3 3m-3-3 3-3" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" opacity=".55" />
            </svg>
          </div>
          <div class="empty-title">
            {{ searchQuery ? '没有匹配的隧道规则' : tunnelDrawerFilter ? '这台服务器还没有 SSH 隧道' : '还没有 SSH 隧道' }}
          </div>
          <p class="empty-desc">
            <template v-if="searchQuery">尝试调整关键词或清空筛选条件</template>
            <template v-else>支持保存常用端口映射，一键开启本地 (-L)、反向 (-R) 与 <span class="nowrap">SOCKS5 (-D)</span> 代理</template>
          </p>
          <el-button v-if="searchQuery" size="small" @click="searchQuery = ''">清空筛选</el-button>
          <el-button v-else type="primary" :icon="Plus" @click="openCreateForm()">新建一条隧道规则</el-button>
        </div>

        <!-- 按服务器分组展示已保存的隧道规则 -->
        <section v-for="group in serverGroups" :key="group.key" class="tunnel-group">
          <header class="tunnel-group-head">
            <div class="group-ident">
              <div class="group-title-line">
                <span class="group-title">{{ group.title }}</span>
                <el-tag v-if="group.missing" type="warning" size="small" effect="plain">配置不在列表中</el-tag>
              </div>
              <span class="group-sub mono">{{ group.subtitle }}</span>
            </div>
            <div class="group-actions">
              <span class="group-count mono" :class="{ live: group.liveCount > 0 }">
                {{ group.liveCount }}/{{ group.rows.length }} 运行
              </span>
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
                :icon="SwitchButton"
                :loading="!!batchBusy[group.key]"
                @click="stopGroup(group)"
              >
                全部断开
              </el-button>
              <el-button
                size="small"
                text
                class="icon-btn"
                :icon="Plus"
                title="为该服务器新增规则"
                aria-label="为该服务器新增规则"
                @click="openCreateForm(group.key)"
              />
            </div>
          </header>

          <div class="group-cards">
            <article
              v-for="row in group.rows"
              :key="row.rule.id"
              class="tunnel-card"
              :class="{ live: row.live, failed: !!row.error }"
            >
              <div class="tunnel-card-top">
                <div class="card-ident">
                  <span
                    class="status-dot"
                    :class="row.live ? (row.active?.draining ? 'draining' : 'live') : row.error ? 'err' : 'off'"
                    :title="row.live ? (row.active?.draining ? '停止接入中' : '运行中') : row.error ? '上次开启失败' : '未开启'"
                  />
                  <span class="rule-title">{{ formatSavedRuleTitle(row.rule) }}</span>
                  <span class="kind-pill mono" :class="kindToneClass(row.rule.kind)">{{ tunnelKindLabel(row.rule.kind) }}</span>
                  <span v-if="row.rule.autoStart" class="auto-pill">自动开启</span>
                </div>

                <div class="card-ops">
                  <template v-if="row.live && row.active">
                    <el-button
                      v-if="!row.active.draining"
                      text
                      size="small"
                      class="icon-btn"
                      :icon="CopyDocument"
                      title="复制监听地址"
                      aria-label="复制监听地址"
                      @click="copyEndpoint(row.active)"
                    />
                    <el-button
                      size="small"
                      type="danger"
                      plain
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
                  <el-button
                    text
                    size="small"
                    class="icon-btn"
                    :icon="EditPen"
                    title="编辑规则"
                    aria-label="编辑规则"
                    @click="openEditForm(row.rule)"
                  />
                  <el-button
                    text
                    size="small"
                    type="danger"
                    class="icon-btn"
                    :icon="Delete"
                    title="删除规则"
                    aria-label="删除规则"
                    @click="handleDeleteRule(row)"
                  />
                </div>
              </div>

              <div class="tunnel-card-meta">
                <button
                  v-if="row.live && row.active && !row.active.draining"
                  type="button"
                  class="route-chip mono copyable"
                  :title="`点击复制 ${tunnelEndpointText(row.active)}`"
                  @click="copyEndpoint(row.active)"
                >
                  <span>{{ formatSavedRuleRoute(row.rule, row.active) }}</span>
                </button>
                <span v-else class="route-chip mono">{{ formatSavedRuleRoute(row.rule, row.active) }}</span>

                <div v-if="row.live && row.active" class="card-live-meta">
                  <span class="active-conn-pill" :class="{ draining: row.active.draining }">
                    {{ row.active.draining ? '剩余连接' : '活跃连接' }} {{ row.active.active }}
                  </span>
                  <el-button
                    v-if="row.active.id && !row.active.draining && row.active.active > 0"
                    size="small"
                    link
                    type="warning"
                    @click="drainTunnel(row.active)"
                  >
                    停止接入
                  </el-button>
                </div>
              </div>

              <div v-if="row.error" class="tunnel-error-line">
                {{ row.error }}
              </div>
            </article>
          </div>
        </section>

        <!-- 未保存的临时运行中隧道（如软件页打开网页、命令行启动、或仅临时开启） -->
        <section v-if="visibleAdhocTunnels.length" class="tunnel-adhoc-section">
          <div class="tunnel-section-label">
            <span>独立运行的隧道</span>
            <span class="section-sub">{{ visibleAdhocTunnels.length }} 条与当前保存的规则不一致或尚未保存</span>
          </div>
          <div class="group-cards">
            <article
              v-for="t in visibleAdhocTunnels"
              :key="t.id || `${t.kind}:${t.local}:${t.remotePort}`"
              class="tunnel-card"
              :class="{ live: !t.failure, failed: !!t.failure }"
            >
              <div class="tunnel-card-top">
                <div class="card-ident">
                  <span class="status-dot" :class="t.failure ? 'err' : t.draining ? 'draining' : 'live'" />
                  <span class="mono tunnel-ep">{{ tunnelEndpointText(t) }}</span>
                  <span class="kind-pill mono" :class="kindToneClass(t.kind)">{{ tunnelKindLabel(t.kind) }}</span>
                </div>

                <div class="card-ops">
                  <el-tag v-if="t.failure" type="danger" size="small">监听异常，已关闭</el-tag>
                  <template v-else>
                    <el-button
                      v-if="!t.draining"
                      text
                      size="small"
                      class="icon-btn"
                      :icon="CopyDocument"
                      title="复制地址"
                      aria-label="复制地址"
                      @click="copyEndpoint(t)"
                    />
                    <el-button
                      v-if="canSaveActiveAsPreset(t)"
                      size="small"
                      type="primary"
                      plain
                      :icon="CollectionTag"
                      title="保存为常用规则，下次可一键开启"
                      @click="promoteAdhocToSaved(t)"
                    >
                      存为规则
                    </el-button>
                    <el-button
                      size="small"
                      type="danger"
                      plain
                      :icon="SwitchButton"
                      :loading="!!tunnelBusyIds[t.id || String(t.local)]"
                      title="立即断开全部现有连接并关闭隧道"
                      @click="stopTunnel(t)"
                    >
                      断开
                    </el-button>
                  </template>
                </div>
              </div>

              <div class="tunnel-card-meta">
                <span class="route-chip mono">→ {{ t.to }}</span>
                <div class="card-live-meta">
                  <span class="adhoc-via">经 {{ t.server || t.target }}</span>
                  <template v-if="!t.failure">
                    <span class="active-conn-pill" :class="{ draining: t.draining }">
                      {{ t.draining ? '剩余连接' : '活跃连接' }} {{ t.active }}
                    </span>
                    <el-button v-if="t.id && !t.draining && t.active > 0" size="small" link type="warning" @click="drainTunnel(t)">
                      停止接入
                    </el-button>
                  </template>
                </div>
              </div>

              <div v-if="t.failure" class="tunnel-error-line">{{ t.failure }}。请检查连接后重新建立隧道。</div>
            </article>
          </div>
        </section>
      </div>
    </div>
  </el-drawer>
</template>

<style scoped>
.tunnel-drawer-content {
  container-type: inline-size;
  container-name: tunnel;
  display: flex;
  flex-direction: column;
  gap: 14px;
}

/* 消除 Element Plus 默认 .el-button + .el-button { margin-left: 12px } 与 flex gap 叠加产生的双倍间距 */
.tunnel-drawer-content :deep(.el-button + .el-button) {
  margin-left: 0;
}

/* ---------------- 顶部服务器筛选上下文条 ---------------- */
.tunnel-scope-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 8px 12px;
  border-radius: 12px;
  background: color-mix(in srgb, var(--el-color-primary) 9%, transparent);
  border: 1px solid color-mix(in srgb, var(--el-color-primary) 22%, transparent);
  font-size: 12.5px;
}
.scope-ident {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}
.scope-icon {
  color: var(--el-color-primary);
  font-size: 14px;
  flex-shrink: 0;
}
.scope-label {
  color: var(--el-text-color-secondary);
  flex-shrink: 0;
}
.scope-name {
  color: var(--el-text-color-primary);
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* ---------------- 主工具栏（单行对齐） ---------------- */
.tunnel-toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
}
.tunnel-search {
  flex: 1;
  min-width: 0;
}
.toolbar-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
}

/* ---------------- 状态汇总与批量操作条 ---------------- */
.tunnel-summary-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px 12px;
  padding: 2px 2px 0;
}
.summary-stats {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 10px;
  font-size: 12.5px;
  font-variant-numeric: tabular-nums;
}
.stat-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 3px 10px;
  border-radius: 999px;
  background: var(--ferry-overlay-section-fill);
  color: var(--el-text-color-secondary);
  font-size: 12px;
  line-height: 1.4;
}
.stat-pill strong {
  color: var(--el-text-color-primary);
  font-weight: 600;
}
.stat-pill .stat-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--el-border-color-darker);
}
.stat-pill.live {
  background: color-mix(in srgb, var(--el-color-success) 13%, transparent);
  color: var(--el-color-success-dark-2);
}
.stat-pill.live strong {
  color: var(--el-color-success-dark-2);
}
.stat-pill.live .stat-dot {
  background: var(--el-color-success);
  box-shadow: 0 0 0 2.5px color-mix(in srgb, var(--el-color-success) 24%, transparent);
}
.stat-meta {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.summary-ops {
  display: flex;
  align-items: center;
  gap: 6px;
}

/* ---------------- 新建 / 编辑表单面板（自适应液态玻璃与普通模式） ---------------- */
.tunnel-form-panel {
  padding: 16px 18px 15px;
  border-radius: 16px;
  border: 1px solid var(--ferry-stroke, var(--el-border-color-lighter));
  background: var(--ferry-surface-raised, var(--el-bg-color));
  box-shadow: var(--ferry-shadow);
}
html.cg-on .tunnel-form-panel {
  border-color: var(--ferry-overlay-line);
  background: color-mix(in srgb, var(--ferry-surface-raised) clamp(42%, calc(58% * var(--cg-k, 1)), 76%), transparent);
  box-shadow:
    inset 0 1px 0 rgb(255 255 255 / .62),
    0 10px 28px -16px rgb(16 24 40 / .16);
}
html.dark.cg-on .tunnel-form-panel {
  background: color-mix(in srgb, var(--el-fill-color-light) clamp(34%, calc(52% * var(--cg-k, 1)), 70%), transparent);
  box-shadow:
    inset 0 1px 0 rgb(255 255 255 / .09),
    0 12px 30px -16px rgb(0 0 0 / .45);
}

.form-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 14px;
  padding-bottom: 12px;
  border-bottom: 1px solid var(--ferry-overlay-line);
}
.form-head-copy {
  min-width: 0;
}
.form-title-row {
  display: flex;
  align-items: center;
  gap: 8px;
}
.form-title-row strong {
  font-size: 14.5px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  line-height: 1.4;
}
.form-mode-badge {
  padding: 1px 7px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 500;
  background: color-mix(in srgb, var(--el-color-primary) 13%, transparent);
  color: var(--el-color-primary);
}
.form-sub {
  margin: 3px 0 0;
  font-size: 12px;
  line-height: 1.5;
  color: var(--el-text-color-secondary);
}
.form-close-btn {
  flex-shrink: 0;
  display: grid;
  place-items: center;
  width: 26px;
  height: 26px;
  padding: 0;
  border: 0;
  border-radius: 50%;
  background: transparent;
  color: var(--el-text-color-secondary);
  cursor: pointer;
}
.form-close-btn:hover {
  background: var(--ferry-overlay-section-fill);
  color: var(--el-text-color-primary);
}

.tunnel-form :deep(.el-form-item) {
  margin-bottom: 14px;
}
.tunnel-form :deep(.el-form-item__label) {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
  width: 100%;
  height: auto;
  margin-bottom: 6px;
  padding: 0;
  font-size: 12.5px;
  font-weight: 500;
  line-height: 1.35;
  color: var(--el-text-color-regular);
}
.tunnel-form :deep(.el-form-item__content) {
  min-width: 0;
  line-height: normal;
}
.tunnel-form :deep(.el-input),
.tunnel-form :deep(.el-select),
.tunnel-form :deep(.el-input-number) {
  --el-input-height: 34px;
  font-size: 13px;
}
.tunnel-form :deep(.el-select__wrapper) {
  min-height: 34px;
  font-size: 13px;
}
.tunnel-form :deep(.el-radio-button__inner) {
  padding: 7px 14px;
  font-size: 12.5px;
  line-height: 18px;
}
.tunnel-form :deep(.el-radio-button--small .el-radio-button__inner) {
  padding: 5px 11px;
  font-size: 12px;
  line-height: 16px;
}
.field-hint {
  font-size: 11.5px;
  font-weight: 400;
  color: var(--el-text-color-placeholder);
  white-space: nowrap;
}

.form-mode-name-row {
  display: grid;
  grid-template-columns: max-content minmax(0, 1fr);
  gap: 0 12px;
  align-items: start;
}
.mode-form-item,
.name-form-item {
  margin-bottom: 12px;
}

/* 端口映射分组子面板 */
.form-mapping-box {
  padding: 12px 14px;
  margin-bottom: 12px;
  border-radius: 12px;
  background: var(--el-fill-color-extra-light);
  border: 1px solid var(--el-border-color-lighter);
}
html.cg-on .form-mapping-box {
  background: var(--ferry-overlay-section-fill);
  border-color: var(--ferry-overlay-line);
}
.mapping-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 6px 10px;
  margin-bottom: 10px;
}
.mapping-head-copy {
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 4px 8px;
  min-width: 0;
}
.mapping-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--el-text-color-regular);
  letter-spacing: 0.2px;
}
.mapping-caption {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
}
.mapping-grid {
  display: grid;
  gap: 10px;
  align-items: end;
}
.mapping-grid-local {
  grid-template-columns: minmax(0, 1.35fr) 104px minmax(0, 1.05fr);
}
.mapping-grid-reverse {
  grid-template-columns: minmax(0, 1.15fr) 104px minmax(0, 1.3fr);
}
.mapping-grid :deep(.el-form-item),
.socks-port-item {
  margin-bottom: 0;
}
.socks-input {
  max-width: 240px;
}
.mono-input :deep(.el-input__inner),
.port-input :deep(.el-input__inner) {
  font-family: 'Cascadia Mono', Consolas, 'Courier New', monospace;
  font-size: 12.5px;
  font-variant-numeric: tabular-nums;
}
.port-input {
  width: 100%;
}
.port-input :deep(.el-input__inner) {
  text-align: left;
}

/* 实时映射方向预览条 */
.route-preview {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 8px;
  margin-top: 11px;
  padding-top: 9px;
  border-top: 1px dashed var(--ferry-overlay-line);
  font-size: 12px;
}
.preview-endpoint {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  min-width: 0;
}
.preview-tag {
  padding: 1px 6px;
  border-radius: 5px;
  background: color-mix(in srgb, var(--el-text-color-secondary) 11%, transparent);
  color: var(--el-text-color-secondary);
  font-size: 11px;
  font-weight: 500;
  line-height: 1.5;
  flex-shrink: 0;
}
.preview-addr {
  color: var(--el-text-color-primary);
  font-size: 12px;
  overflow-wrap: anywhere;
}
.preview-arrow {
  color: var(--el-color-primary);
  font-weight: 600;
  flex-shrink: 0;
}

/* 自动开启开关行 */
.form-auto-box {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 14px;
  padding: 10px 13px;
  border-radius: 12px;
  background: var(--el-fill-color-extra-light);
  border: 1px solid var(--el-border-color-lighter);
}
html.cg-on .form-auto-box {
  background: var(--ferry-overlay-section-fill);
  border-color: var(--ferry-overlay-line);
}
.form-auto-copy {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
  cursor: pointer;
  user-select: none;
}
.form-auto-title {
  font-size: 13px;
  font-weight: 500;
  color: var(--el-text-color-primary);
  line-height: 1.4;
}
.form-auto-desc {
  font-size: 11.5px;
  line-height: 1.45;
  color: var(--el-text-color-secondary);
}

.form-warn {
  margin-top: 10px;
}

/* 表单操作底栏 */
.form-footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px 12px;
  margin-top: 14px;
  padding-top: 13px;
  border-top: 1px solid var(--ferry-overlay-line);
}
.form-footer-left {
  display: flex;
  align-items: center;
  min-height: 28px;
}
.adhoc-trigger {
  color: var(--el-text-color-secondary);
  font-size: 12.5px;
  padding: 4px 8px;
  margin-left: -8px;
  border-radius: 999px;
}
.adhoc-trigger:hover {
  color: var(--el-color-primary);
}
.form-footer-right {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-left: auto;
}
.editing-live-hint {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--el-color-success-dark-2);
}

/* ---------------- 列表与空态 ---------------- */
.tunnel-list {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.tunnel-empty-compact {
  padding: 14px 16px;
  border-radius: 12px;
  border: 1px dashed var(--ferry-overlay-line);
  text-align: center;
  font-size: 12.5px;
  color: var(--el-text-color-secondary);
}

.tunnel-empty-panel {
  display: flex;
  flex-direction: column;
  align-items: center;
  text-align: center;
  padding: 40px 24px 36px;
  border-radius: 16px;
  border: 1px dashed var(--ferry-stroke, var(--el-border-color));
  background: var(--el-fill-color-extra-light);
}
html.cg-on .tunnel-empty-panel {
  border-color: var(--ferry-overlay-line);
  background: var(--ferry-overlay-section-fill);
}
.empty-glyph {
  width: 52px;
  height: 52px;
  display: grid;
  place-items: center;
  border-radius: 14px;
  margin-bottom: 14px;
  color: var(--el-color-primary);
  background: color-mix(in srgb, var(--el-color-primary) 10%, transparent);
}
.empty-glyph svg {
  width: 30px;
  height: 30px;
}
.empty-title {
  font-size: 15px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  margin-bottom: 6px;
}
.empty-desc {
  max-width: 390px;
  margin: 0 0 18px;
  font-size: 12.5px;
  line-height: 1.65;
  color: var(--el-text-color-secondary);
}
.nowrap {
  white-space: nowrap;
}

/* ---------------- 服务器分组卡片 ---------------- */
.tunnel-group {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 12px 14px;
  border-radius: 14px;
  border: 1px solid var(--ferry-stroke, var(--el-border-color-lighter));
  background: var(--ferry-surface-raised, var(--el-fill-color-blank));
  box-shadow: var(--ferry-shadow);
}
html.cg-on .tunnel-group {
  border-color: var(--ferry-overlay-line);
  background: color-mix(in srgb, var(--ferry-surface-raised) clamp(36%, calc(52% * var(--cg-k, 1)), 72%), transparent);
  box-shadow: inset 0 1px 0 rgb(255 255 255 / .5);
}
html.dark.cg-on .tunnel-group {
  background: color-mix(in srgb, var(--el-fill-color-light) clamp(30%, calc(48% * var(--cg-k, 1)), 66%), transparent);
  box-shadow: inset 0 1px 0 rgb(255 255 255 / .07);
}

.tunnel-group-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px 12px;
  padding-bottom: 9px;
  border-bottom: 1px solid var(--ferry-overlay-line);
}
.group-ident {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
  flex: 1;
}
.group-title-line {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}
.group-title {
  font-weight: 600;
  font-size: 13.5px;
  line-height: 1.35;
  color: var(--el-text-color-primary);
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
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 11.5px;
  font-variant-numeric: tabular-nums;
  color: var(--el-text-color-secondary);
  background: var(--ferry-overlay-section-fill);
}
.group-count.live {
  color: var(--el-color-success-dark-2);
  background: color-mix(in srgb, var(--el-color-success) 13%, transparent);
}
.group-cards {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

/* ---------------- 临时隧道区 ---------------- */
.tunnel-adhoc-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.tunnel-section-label {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  padding: 0 4px;
  font-size: 12.5px;
  font-weight: 600;
  color: var(--el-text-color-regular);
}
.section-sub {
  font-size: 11.5px;
  font-weight: 400;
  color: var(--el-text-color-secondary);
}

/* ---------------- 单条隧道卡片 ---------------- */
.tunnel-card {
  padding: 10px 12px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 11px;
  background: var(--el-fill-color-extra-light);
  transition: border-color 0.16s ease, background-color 0.16s ease;
}
html.cg-on .tunnel-card {
  border-color: var(--ferry-overlay-line);
  background: color-mix(in srgb, var(--ferry-surface-raised) clamp(24%, calc(40% * var(--cg-k, 1)), 58%), transparent);
}
html.dark.cg-on .tunnel-card {
  background: color-mix(in srgb, var(--el-fill-color-extra-light) clamp(38%, calc(56% * var(--cg-k, 1)), 74%), transparent);
}
.tunnel-card:hover {
  border-color: color-mix(in srgb, var(--el-color-primary) 34%, var(--ferry-overlay-line));
}
.tunnel-card.live {
  border-color: color-mix(in srgb, var(--el-color-success) 42%, transparent);
  background: color-mix(in srgb, var(--el-color-success) 5%, var(--el-fill-color-extra-light));
}
html.cg-on .tunnel-card.live {
  background: color-mix(in srgb, var(--el-color-success) 7%, color-mix(in srgb, var(--ferry-surface-raised) 38%, transparent));
}
.tunnel-card.failed {
  border-color: color-mix(in srgb, var(--el-color-danger) 42%, transparent);
}

.tunnel-card-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px 12px;
}
.card-ident {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 7px;
  min-width: 0;
  flex: 1;
}
.card-ops {
  display: flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
}
.card-ops :deep(.el-button) {
  flex-shrink: 0;
  white-space: nowrap;
}
.icon-btn {
  width: 26px;
  height: 26px;
  padding: 0 !important;
  border-radius: 50% !important;
}

.status-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
}
.status-dot.live {
  background: var(--el-color-success);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--el-color-success) 20%, transparent);
}
.status-dot.draining {
  background: var(--el-color-warning);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--el-color-warning) 22%, transparent);
}
.status-dot.err {
  background: var(--el-color-danger);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--el-color-danger) 20%, transparent);
}
.status-dot.off {
  background: var(--el-border-color-darker);
}

.rule-title,
.tunnel-ep {
  font-weight: 600;
  font-size: 13px;
  line-height: 1.4;
  color: var(--el-text-color-primary);
  min-width: 0;
  overflow-wrap: anywhere;
}

.kind-pill {
  padding: 1px 6px;
  border-radius: 6px;
  font-size: 11px;
  font-weight: 500;
  line-height: 1.5;
  flex-shrink: 0;
  white-space: nowrap;
}
.kind-pill.tone-local {
  color: var(--el-color-primary);
  background: color-mix(in srgb, var(--el-color-primary) 11%, transparent);
}
.kind-pill.tone-reverse {
  color: var(--el-color-warning-dark-2, var(--el-color-warning));
  background: color-mix(in srgb, var(--el-color-warning) 13%, transparent);
}
.kind-pill.tone-socks {
  color: var(--el-color-success-dark-2);
  background: color-mix(in srgb, var(--el-color-success) 13%, transparent);
}

.auto-pill {
  padding: 1px 6px;
  border-radius: 6px;
  font-size: 11px;
  line-height: 1.5;
  color: var(--el-text-color-secondary);
  background: var(--ferry-overlay-section-fill);
  flex-shrink: 0;
  white-space: nowrap;
}

.tunnel-card-meta {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 6px 10px;
  margin-top: 7px;
  padding-left: 14px;
}
.route-chip {
  display: inline-flex;
  align-items: center;
  max-width: 100%;
  padding: 2px 8px;
  border-radius: 6px;
  border: 0;
  background: var(--ferry-overlay-section-fill);
  color: var(--el-text-color-regular);
  font-size: 12px;
  line-height: 1.45;
  text-align: left;
  overflow-wrap: anywhere;
}
.route-chip.copyable {
  cursor: pointer;
  color: var(--el-color-success-dark-2);
  background: color-mix(in srgb, var(--el-color-success) 10%, transparent);
  transition: background-color var(--ferry-ease);
}
.route-chip.copyable:hover {
  background: color-mix(in srgb, var(--el-color-success) 17%, transparent);
}
.card-live-meta {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
  font-size: 11.5px;
  font-variant-numeric: tabular-nums;
}
.active-conn-pill {
  color: var(--el-text-color-secondary);
}
.active-conn-pill.draining {
  color: var(--el-color-warning-dark-2, var(--el-color-warning));
}
.adhoc-via {
  color: var(--el-text-color-secondary);
}

.tunnel-error-line {
  margin-top: 8px;
  padding: 6px 10px;
  border-radius: 8px;
  border-left: 3px solid var(--el-color-danger);
  background: color-mix(in srgb, var(--el-color-danger) 10%, transparent);
  color: var(--el-color-danger);
  font-size: 12px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}

/* ---------------- 窄宽容器响应 ---------------- */
@container tunnel (max-width: 540px) {
  .tunnel-toolbar {
    flex-wrap: wrap;
  }
  .toolbar-actions {
    width: 100%;
    justify-content: flex-end;
  }
  .form-mode-name-row {
    grid-template-columns: 1fr;
  }
  .mapping-grid-local,
  .mapping-grid-reverse {
    grid-template-columns: 1fr 1fr;
  }
  .mapping-grid-local > :last-child,
  .mapping-grid-reverse > :last-child {
    grid-column: 1 / -1;
  }
  .tunnel-card-top {
    flex-wrap: wrap;
  }
  .tunnel-card-meta {
    padding-left: 0;
  }
}

@container tunnel (max-width: 380px) {
  .mapping-grid-local,
  .mapping-grid-reverse {
    grid-template-columns: 1fr;
  }
}
</style>
