<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { Connection, FolderOpened, List, Monitor, Plus, Refresh, Share } from '@element-plus/icons-vue'
import { call, type ForwardInfo } from '../ferry'
import { CONN_PREFIX, connections, drawerOpen, pageTerminals, projectSummary, projectTraits, projects, selectProject, tasks, terminals, terminalShown } from '../state'

const emit = defineEmits<{
  openTunnels: []
  newProject: []
  newConn: []
}>()

const tunnels = ref<ForwardInfo[]>([])
const loadingTunnels = ref(false)

async function loadTunnels() {
  loadingTunnels.value = true
  try {
    tunnels.value = (await call<ForwardInfo[]>(['forward', 'list'])) ?? []
  } catch {
    // 忽略读取失败
  } finally {
    loadingTunnels.value = false
  }
}

onMounted(() => {
  void loadTunnels()
})

const runningTasks = computed(() => tasks.filter((t) => t.status === 'running').length)
const openTermsCount = computed(
  () => [...terminals, ...pageTerminals].filter((t) => t.state === 'open').length,
)
const recentTasks = computed(() => tasks.slice(0, 8))

const connActiveMap = computed(() => {
  const m: Record<string, number> = {}
  for (const t of pageTerminals) {
    if (t.state === 'open') m[t.target] = (m[t.target] ?? 0) + 1
  }
  return m
})

const folderOf = (p: string) => p.split(/[\\/]/).slice(-2, -1)[0] ?? p
</script>

<template>
  <div class="overview">
    <header class="ov-head">
      <div>
        <h2>全局工作台总览</h2>
        <p class="muted">汇总所有项目、独立 SSH 连接、活跃隧道与最近任务，按 Ctrl+K 可全局快搜跳转。</p>
      </div>
      <div class="ov-actions">
        <el-button size="small" :icon="Plus" @click="emit('newProject')">新建项目</el-button>
        <el-button size="small" :icon="Monitor" @click="emit('newConn')">新建连接</el-button>
        <el-button size="small" :icon="Share" @click="emit('openTunnels')">管理隧道</el-button>
        <el-button size="small" :icon="Refresh" :loading="loadingTunnels" @click="loadTunnels">刷新</el-button>
      </div>
    </header>

    <section class="kpi-grid">
      <div class="kpi-card">
        <span class="kpi-label">项目</span>
        <strong class="kpi-val">{{ projects.length }}</strong>
      </div>
      <div class="kpi-card">
        <span class="kpi-label">独立连接</span>
        <strong class="kpi-val">{{ connections.length }}</strong>
      </div>
      <div class="kpi-card clickable" @click="terminals.length && (terminalShown = true)">
        <span class="kpi-label">活跃终端</span>
        <strong class="kpi-val">{{ openTermsCount }}</strong>
      </div>
      <div class="kpi-card clickable" @click="emit('openTunnels')">
        <span class="kpi-label">活跃 SSH 隧道</span>
        <strong class="kpi-val">{{ tunnels.length }}</strong>
      </div>
      <div class="kpi-card clickable" @click="drawerOpen = true">
        <span class="kpi-label">进行中任务</span>
        <strong class="kpi-val" :class="{ warn: runningTasks > 0 }">{{ runningTasks }}</strong>
      </div>
    </section>

    <section class="ov-section">
      <div class="ov-sec-head">
        <h3><el-icon><FolderOpened /></el-icon> 项目 ({{ projects.length }})</h3>
      </div>
      <el-empty v-if="!projects.length" description="还没有添加任何项目" :image-size="56" />
      <div v-else class="card-grid">
        <div
          v-for="p in projects"
          :key="p.path"
          class="ov-card clickable"
          @click="selectProject(p.path)"
        >
          <div class="ov-card-top">
            <span class="ov-card-title">{{ p.name }}</span>
            <el-tag
              v-if="projectSummary[p.path]"
              size="small"
              :type="projectSummary[p.path].up === projectSummary[p.path].total && projectSummary[p.path].total > 0 ? 'success' : 'warning'"
            >
              {{ projectSummary[p.path].up }}/{{ projectSummary[p.path].total }} 运行中
            </el-tag>
            <el-tag v-else size="small" type="info">未检测</el-tag>
          </div>
          <div class="ov-card-sub mono" :title="p.path">{{ folderOf(p.path) }}</div>
          <div v-if="projectTraits[p.path]" class="ov-card-meta muted small">
            {{ projectTraits[p.path].servers }} 台服务器 · {{ projectTraits[p.path].types.join(' / ') || '应用' }}
          </div>
        </div>
      </div>
    </section>

    <section v-if="connections.length" class="ov-section">
      <div class="ov-sec-head">
        <h3><el-icon><Monitor /></el-icon> 独立 SSH 连接 ({{ connections.length }})</h3>
      </div>
      <div class="card-grid">
        <div
          v-for="c in connections"
          :key="c.name"
          class="ov-card clickable"
          @click="selectProject(CONN_PREFIX + c.name)"
        >
          <div class="ov-card-top">
            <span class="ov-card-title">{{ c.title }}</span>
            <el-tag v-if="connActiveMap[c.name]" size="small" type="success">{{ connActiveMap[c.name] }} 终端在线</el-tag>
            <el-tag v-else size="small" type="info">空闲</el-tag>
          </div>
          <div class="ov-card-sub mono">{{ c.user }}@{{ c.host }}:{{ c.port }}</div>
          <div v-if="c.jump || c.proxy" class="ov-card-meta muted small">
            <span v-if="c.jump">经跳板机</span>
            <span v-if="c.jump && c.proxy"> · </span>
            <span v-if="c.proxy">经代理</span>
          </div>
        </div>
      </div>
    </section>

    <div class="ov-two-col">
      <section class="ov-section">
        <div class="ov-sec-head">
          <h3><el-icon><Connection /></el-icon> 活跃 SSH 隧道 ({{ tunnels.length }})</h3>
          <el-button link size="small" type="primary" @click="emit('openTunnels')">全部管理</el-button>
        </div>
        <div v-if="!tunnels.length" class="muted small ov-empty-line">当前没有运行中的端口转发或 SOCKS5 隧道。</div>
        <ul v-else class="ov-list">
          <li v-for="t in tunnels" :key="t.id || `${t.kind}:${t.local}`" @click="emit('openTunnels')">
            <el-tag size="small">{{ t.kind === 'reverse' ? '-R' : t.kind === 'socks' ? '-D' : '-L' }}</el-tag>
            <span class="mono">{{ t.kind === 'reverse' ? `:${t.remotePort}` : `127.0.0.1:${t.local}` }}</span>
            <span class="muted small ov-ellipsis">{{ t.to }}</span>
          </li>
        </ul>
      </section>

      <section class="ov-section">
        <div class="ov-sec-head">
          <h3><el-icon><List /></el-icon> 最近任务</h3>
          <el-button link size="small" type="primary" @click="drawerOpen = true">查看全部</el-button>
        </div>
        <div v-if="!recentTasks.length" class="muted small ov-empty-line">暂无任务记录。</div>
        <ul v-else class="ov-list">
          <li v-for="tk in recentTasks" :key="tk.id" @click="drawerOpen = true">
            <span class="t-dot" :class="tk.status" />
            <span class="ov-ellipsis">{{ tk.title }}</span>
            <span class="muted small">{{ tk.status === 'running' ? '进行中' : tk.status === 'ok' ? '成功' : tk.status === 'failed' ? '失败' : '已中断' }}</span>
          </li>
        </ul>
      </section>
    </div>
  </div>
</template>

<style scoped>
.overview {
  max-width: 1180px;
  margin: 0 auto;
  padding: 20px 24px 36px;
  display: flex;
  flex-direction: column;
  gap: 22px;
}
.ov-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  flex-wrap: wrap;
}
.ov-head h2 {
  margin: 0 0 4px;
  font-size: 20px;
}
.ov-head p {
  margin: 0;
  font-size: 13px;
}
.ov-actions {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
}
.ov-actions .el-button + .el-button {
  margin-left: 0;
}
.kpi-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
  gap: 12px;
}
.kpi-card {
  padding: 14px 16px;
  border-radius: 10px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-bg-color);
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.kpi-label {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.kpi-val {
  font-size: 26px;
  line-height: 1.1;
  font-variant-numeric: tabular-nums;
}
.kpi-val.warn {
  color: var(--el-color-primary);
}
.clickable {
  cursor: pointer;
  transition: border-color 0.15s, background-color 0.15s;
}
.clickable:hover {
  border-color: var(--el-color-primary-light-5);
  background: var(--el-fill-color-extra-light);
}
.ov-section {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.ov-sec-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.ov-sec-head h3 {
  margin: 0;
  font-size: 15px;
  display: flex;
  align-items: center;
  gap: 6px;
}
.card-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(240px, 1fr));
  gap: 12px;
}
.ov-card {
  padding: 12px 14px;
  border-radius: 10px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-bg-color);
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.ov-card-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.ov-card-title {
  font-weight: 600;
  font-size: 14px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-card-sub {
  font-size: 12px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-two-col {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(320px, 1fr));
  gap: 18px;
}
.ov-empty-line {
  padding: 10px 0;
}
.ov-list {
  list-style: none;
  margin: 0;
  padding: 0;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  background: var(--el-bg-color);
}
.ov-list li {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px;
  font-size: 13px;
  cursor: pointer;
  border-bottom: 1px solid var(--el-border-color-extra-light);
}
.ov-list li:last-child {
  border-bottom: 0;
}
.ov-list li:hover {
  background: var(--el-fill-color-light);
}
.ov-ellipsis {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.t-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
  background: var(--el-text-color-placeholder);
}
.t-dot.running { background: var(--el-color-primary); }
.t-dot.ok { background: var(--el-color-success); }
.t-dot.failed { background: var(--el-color-danger); }
.t-dot.interrupted { background: var(--el-color-warning); }
</style>
