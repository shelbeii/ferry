<script setup lang="ts">
// 「新建连接」保存的服务器：在右边显示连接信息和终端（可以开多个），文件点「文件」、连着的 SSH 点「登录用户」后从右边滑出。
import { computed, defineAsyncComponent, onActivated, onBeforeUnmount, onDeactivated, onMounted, reactive, ref, watch } from 'vue'
import { ElMessageBox } from 'element-plus'
import { ChatDotRound, Close, Delete, EditPen, FolderOpened, Monitor, Plus, Share, SwitchButton, User } from '@element-plus/icons-vue'
import { type Connection } from '../ferry'
import type { AiQuestion } from '../ai'
import { aiAskRequest, connGen, freeNumber, hangupConnection, newTermTab, pageTerminals, resolvedTheme, type TermTab } from '../state'
import { countServerTunnels, openTunnelDrawer, resetAutoStartForServer, sameConfigPath, triggerAutoStartTunnels } from '../tunnels'
import { themeDef } from '../theme'
import SshPanel from './SshPanel.vue'
import ServerInfoPanel from './ServerInfoPanel.vue'
import RuntimePanel from './RuntimePanel.vue'
import GlassButton from './glass/GlassButton.vue'

// 用到时才加载（编辑器、终端、AI 助手和各个对话框不放进启动时加载的代码里）
const TerminalView = defineAsyncComponent(() => import('./TerminalView.vue'))
const FilesDrawer = defineAsyncComponent(() => import('./FilesDrawer.vue'))
const AiDrawer = defineAsyncComponent(() => import('./AiDrawer.vue'))
const SoftwarePanel = defineAsyncComponent(() => import('./SoftwarePanel.vue'))

const props = defineProps<{ conn: Connection; config: string }>()
const emit = defineEmits<{ edit: []; remove: [] }>()

const tabs = reactive<TermTab[]>([])
const active = ref(0)
const shown = ref(true)
const filesOpen = ref(false)
const softwareOpen = ref(false)
const runtimeOpen = ref(false)
const runtimeMode = ref<'card' | 'list'>('card')
const sshOpen = ref(false)
const sshUsed = ref(false) // 第一次打开时才去查
const sshPanel = ref<InstanceType<typeof SshPanel>>()
const serverOpen = ref(false)
const serverUsed = ref(false)
const serverPanel = ref<InstanceType<typeof ServerInfoPanel>>()
const aiOpen = ref(false)
const aiUsed = ref(false) // 第一次打开后才创建（之后关掉再打开还是原来的对话）
const aiStatus = ref({ running: false, pending: false })
const aiQuestion = ref<AiQuestion>()

function onAiQuestionHandled(question: AiQuestion) {
  if (aiQuestion.value === question) aiQuestion.value = undefined
}

// 任务面板里点了「让 AI 看看」：是这个独立连接就打开对应服务器的 AI 助手
watch(
  aiAskRequest,
  (r) => {
    if (!r || !sameConfigPath(r.config, props.config) || r.target !== props.conn.name) return
    aiAskRequest.value = null
    aiQuestion.value = { text: r.text }
    aiUsed.value = true
    aiOpen.value = true
  },
  { immediate: true },
)

const addr = computed(() => `${props.conn.user}@${props.conn.host}:${props.conn.port}`)
// 有终端连着（或正在连接）：显示「断开」
const live = computed(() => tabs.some((t) => t.state !== 'closed'))
const hasOpenTerminal = computed(() => tabs.some((t) => t.state === 'open'))
const tunnelStats = computed(() => countServerTunnels(props.config, props.conn.name))

// 终端首次成功连通后，按需触发该服务器勾选了「自动开启」的已保存 SSH 隧道
watch(hasOpenTerminal, (isOpen, wasOpen) => {
  if (isOpen && !wasOpen) {
    void triggerAutoStartTunnels(props.config, props.conn.name, props.conn.title)
  }
})

async function disconnectConn() {
  await hangupConnection(props.conn.name, props.conn.title)
  resetAutoStartForServer(props.config, props.conn.name)
}
const termCardStyle = computed(() => {
  const pal = themeDef(resolvedTheme.value).terminal
  return {
    '--term-bg': pal.background,
    '--term-fg': pal.foreground,
    '--term-status-bg': pal.statusBg,
    '--term-status-border': pal.statusBorder,
    '--term-status-text': pal.statusText,
  }
})

function newTab() {
  // 用最小的空号：关掉终端 1 后再开，还叫终端 1
  const num = freeNumber(tabs)
  const t = newTermTab(props.config, props.conn.name, `终端 ${num}`, num)
  tabs.push(t)
  pageTerminals.push(t)
  active.value = t.id
}

async function closeTab(t: TermTab) {
  if (t.state === 'open') {
    try {
      await ElMessageBox.confirm(`关闭「${t.title}」？里面正在运行的命令会被结束。`, '关闭终端', { type: 'warning', confirmButtonText: '关闭', lockScroll: false })
    } catch {
      return
    }
  }
  const i = tabs.indexOf(t)
  if (i < 0) return
  drop(t)
  tabs.splice(i, 1)
  if (active.value === t.id) active.value = tabs[Math.min(i, tabs.length - 1)]?.id ?? 0
}

function drop(t: TermTab) {
  const j = pageTerminals.indexOf(t)
  if (j >= 0) pageTerminals.splice(j, 1)
}

// 第一次打开这个连接时自动连上一个终端
onMounted(newTab)

// 这个连接被删了：关掉所有终端（断开连接）。页面还在后台保留着，但不会再显示（再建同名的连接是新的页面）
const gen = connGen[props.conn.name] ?? 0
watch(
  () => connGen[props.conn.name] ?? 0,
  (g) => {
    if (g === gen) return
    tabs.forEach(drop)
    tabs.splice(0)
    filesOpen.value = sshOpen.value = serverOpen.value = aiOpen.value = false
    aiStatus.value = { running: false, pending: false }
    aiQuestion.value = undefined
    runtimeOpen.value = false
  },
)
onActivated(() => (shown.value = true))
onDeactivated(() => {
  shown.value = false
  filesOpen.value = false
  softwareOpen.value = false
  runtimeOpen.value = false
  sshOpen.value = false
  serverOpen.value = false
  aiOpen.value = false
})
onBeforeUnmount(() => tabs.forEach(drop))
</script>

<template>
  <div class="conn-page">
    <div class="head">
      <div class="conn-heading">
        <h2>{{ conn.title }}</h2>
        <div class="conn-meta muted">
          <span class="mono">{{ addr }}</span>
          <span class="conn-auth">{{ conn.auth === 'password' ? '密码登录' : '密钥登录' }}</span>
          <span v-if="conn.user !== 'root' && conn.sudoAuth" class="small">
            {{ conn.sudoAuth === 'disabled' ? 'sudo 已禁用' : conn.sudoAuth === 'password' ? 'sudo 密码认证' : 'sudo 免密认证' }}
          </span>
        </div>
      </div>
      <div class="head-actions">
        <GlassButton @click="softwareOpen = true">软件</GlassButton>
        <GlassButton @click="runtimeOpen = true">运行环境</GlassButton>
        <el-tooltip :show-after="HOVER_DELAY" content="浏览和管理服务器文件" placement="bottom">
          <GlassButton tone="primary" :icon="FolderOpened" @click="filesOpen = true">文件</GlassButton>
        </el-tooltip>
        <el-tooltip :show-after="HOVER_DELAY" content="谁连着这台服务器：登录用户、来源 IP、连了多久、在干什么，可以断开" placement="bottom">
          <GlassButton :icon="User" @click="(sshUsed = true), (sshOpen = true)">登录用户</GlassButton>
        </el-tooltip>
        <el-tooltip :show-after="HOVER_DELAY" content="管理这台服务器的已保存与运行中 SSH 隧道端口映射" placement="bottom">
          <GlassButton :icon="Share" @click="openTunnelDrawer({ config, target: conn.name, title: conn.title })">
            SSH 隧道<span v-if="tunnelStats.active" class="tunnel-pill on">{{ tunnelStats.active }}</span><span v-else-if="tunnelStats.saved" class="tunnel-pill">{{ tunnelStats.saved }}</span>
          </GlassButton>
        </el-tooltip>
        <el-tooltip :show-after="HOVER_DELAY" content="系统、CPU、内存和各挂载点的资源使用情况" placement="bottom">
          <GlassButton :icon="Monitor" @click="(serverUsed = true), (serverOpen = true)">服务器信息</GlassButton>
        </el-tooltip>
        <el-tooltip
          :show-after="HOVER_DELAY"
          :content="aiStatus.pending ? 'AI 助手：有一项操作等待确认' : aiStatus.running ? 'AI 助手：正在后台处理中' : '让 AI 查看、排查这台服务器；独立连接不支持自动确认，允许改动时需经你确认'"
          placement="bottom"
        >
          <GlassButton :icon="ChatDotRound" @click="(aiUsed = true), (aiOpen = true)">
            AI 助手<span v-if="aiStatus.pending" class="ai-btn-dot pending" aria-label="等待确认" /><span v-else-if="aiStatus.running" class="ai-btn-dot running" aria-label="运行中" />
          </GlassButton>
        </el-tooltip>
        <el-tooltip :show-after="HOVER_DELAY" content="断开这台服务器的所有终端和 SSH 连接（终端标签留着，按回车重新连接）" placement="bottom">
          <GlassButton v-if="live" :icon="SwitchButton" @click="disconnectConn">断开</GlassButton>
        </el-tooltip>
        <GlassButton :icon="EditPen" @click="emit('edit')">修改</GlassButton>
        <GlassButton tone="danger" :icon="Delete" @click="emit('remove')">删除</GlassButton>
      </div>
    </div>

    <div class="term-card" :style="termCardStyle">
      <div class="term-tabs">
        <div v-for="t in tabs" :key="t.id" class="tab" :class="{ active: t.id === active }" @click="active = t.id" @mousedown.middle.prevent="closeTab(t)">
          <span class="led" :class="t.state" />
          <span>{{ t.title }}</span>
          <button type="button" class="terminal-tab-close" :aria-label="`关闭${t.title}`" @click.stop="closeTab(t)"><el-icon><Close /></el-icon></button>
        </div>
        <el-tooltip :show-after="HOVER_DELAY" content="再开一个终端" placement="bottom">
          <el-button text size="small" :icon="Plus" class="add" @click="newTab" />
        </el-tooltip>
      </div>
      <div class="term-body">
        <TerminalView v-for="t in tabs" v-show="t.id === active" :key="t.id" :tab="t" :active="shown && t.id === active" no-files />
        <div v-if="!tabs.length" class="empty">
          <el-button type="primary" :icon="Plus" @click="newTab">打开终端</el-button>
        </div>
      </div>
    </div>

    <FilesDrawer v-model="filesOpen" :config="config" :target="conn.name" :title="conn.title" />
    <el-drawer v-if="softwareOpen" v-model="softwareOpen" direction="rtl" size="94vw" append-to-body class="inventory-drawer" :title="`软件：${conn.title}`"><SoftwarePanel :config="config" :target="conn.name" :host="conn.host" :connected="live" @leave="softwareOpen = false" /></el-drawer>
    <el-drawer v-if="runtimeOpen" v-model="runtimeOpen" direction="rtl" size="94vw" append-to-body class="inventory-drawer" :title="`运行环境：${conn.title}`">
      <RuntimePanel v-model:mode="runtimeMode" :config="config" :target="conn.name" :connected="live" />
    </el-drawer>
    <el-drawer v-if="sshUsed" v-model="sshOpen" direction="rtl" size="64%" append-to-body :title="`登录用户：${conn.title}`" class="ssh-drawer" @open="sshPanel?.load()">
      <SshPanel ref="sshPanel" :config="config" :target="conn.name" :connected="tabs.some((t) => t.state === 'open')" bar />
    </el-drawer>
    <el-drawer v-if="serverUsed" v-model="serverOpen" direction="rtl" size="80%" append-to-body :title="`服务器信息：${conn.title}`" @open="serverPanel?.load()">
      <ServerInfoPanel ref="serverPanel" :config="config" :target="conn.name" :connected="tabs.some((t) => t.state === 'open')" :active="shown && serverOpen" bar />
    </el-drawer>
    <AiDrawer v-if="aiUsed" v-model="aiOpen" :config="config" :target="conn.name" :server="conn" :title="conn.title" :question="aiQuestion" plain @question-handled="onAiQuestionHandled" @status-change="aiStatus = $event" />
  </div>
</template>

<style scoped>
.conn-page {
  display: flex;
  flex-direction: column;
  gap: 12px;
  height: 100%;
  min-height: 0;
}
.head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  gap: 10px 16px;
}
.conn-heading {
  min-width: 0;
  overflow-wrap: anywhere;
}
.conn-meta { display: flex; flex-wrap: wrap; align-items: baseline; gap: 4px 10px; }
.conn-auth { font-size: 12px; }
h2 {
  margin: 0 0 4px;
}
.head-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  align-items: center;
  gap: 8px;
  max-width: 100%;
  margin-inline-start: auto;
}
.term-card {
  flex: 1;
  min-height: 300px;
  display: flex;
  flex-direction: column;
  border-radius: var(--ferry-radius);
  overflow: hidden;
  border: 1px solid var(--term-status-border, #333);
  background: var(--term-bg, #1e1e1e);
}
.term-tabs {
  display: flex;
  align-items: center;
  gap: 2px;
  height: 32px;
  padding: 0 6px;
  background: var(--term-status-bg, #252526);
  --cg-action-surface: rgb(255 255 255);
  --cg-action-tint: 10%;
  --cg-action-highlight: rgb(255 255 255 / .18);
  --el-text-color-regular: var(--term-fg, #e5e7eb);
  --el-text-color-primary: var(--term-fg, #f3f4f6);
  --el-fill-color-light: rgb(255 255 255 / .1);
  --el-fill-color: rgb(255 255 255 / .14);
}
.tab {
  display: flex;
  align-items: center;
  gap: 6px;
  height: 26px;
  padding: 0 8px 0 10px;
  border-radius: 4px 4px 0 0;
  font-size: 13px;
  cursor: pointer;
  color: var(--term-status-text, #aaa);
}
.tab:hover {
  background: rgb(255 255 255 / .07);
}
.tab.active {
  background: var(--term-bg, #1e1e1e);
  color: var(--term-fg, #fff);
}
.led {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: #777;
}
.led.open {
  background: #4caf50;
}
.led.connecting {
  background: #e6a23c;
}
.add {
  color: var(--term-status-text, #ccc);
}
.add:hover {
  color: var(--term-fg, #fff);
}
.term-body {
  flex: 1;
  min-height: 0;
  position: relative;
}
.empty {
  height: 100%;
  display: flex;
  align-items: center;
  justify-content: center;
}
.ai-btn-dot {
  display: inline-block;
  width: 7px;
  height: 7px;
  margin-left: 5px;
  border-radius: 50%;
  vertical-align: middle;
}
.ai-btn-dot.pending {
  background: var(--el-color-warning);
}
.ai-btn-dot.running {
  background: var(--el-color-primary);
  animation: ai-dot-pulse 1.2s ease-in-out infinite;
}
.tunnel-pill {
  margin-left: 5px;
  padding: 0 5px;
  border-radius: 99px;
  font-size: 11px;
  line-height: 16px;
  background: var(--el-fill-color-dark);
  color: var(--el-text-color-regular);
}
.tunnel-pill.on {
  background: var(--el-color-success-light-8);
  color: var(--el-color-success-dark-2);
}
@keyframes ai-dot-pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.35; }
}
</style>

<style>
/* 独立连接的软件/运行环境抽屉：去掉顶内边距让吸顶工具栏贴紧标题栏底线（消除 17px 内容穿帮缝隙），液态玻璃模式透出 .cg-strip */
.inventory-drawer .el-drawer__body {
  padding-top: 0;
}
.inventory-drawer .software-toolbar {
  top: 0;
  margin: 0 -3px;
  padding: 12px 3px 8px;
  background: var(--el-bg-color-overlay);
}
html.cg-on .inventory-drawer .software-toolbar {
  padding: 8px 6px;
  margin: 10px -3px 0;
  border-radius: 14px;
  background: transparent;
}
</style>
