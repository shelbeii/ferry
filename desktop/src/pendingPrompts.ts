import { computed, ref } from 'vue'

export type DockPromptKind =
  | 'mcp-approval'
  | 'mcp-secret'
  | 'ssh-secret'
  | 'host-trust'
  | 'db-password'
  | 'app-secrets'
  | 'rollout-continue'

export interface DockPrompt {
  id: string
  kind: DockPromptKind
  /** 胶囊短分类徽标，如「MCP 确认」「填写密码」「主机公钥」「灰度部署」 */
  badge: string
  /** 胶囊主摘要，如「改数据库 test_db」 */
  title: string
  /** 来源或目标补充说明，如「Cursor · 10.0.0.10」 */
  subtitle?: string
  danger?: boolean
  /** 同组排队请求总数（例如 MCP 队列同时有多条请求） */
  count?: number
  /** 等待截止时间戳（毫秒），用于实时倒计时与临近超时提醒 */
  expiresAt?: number
  /** 是否允许一键延长等待时间 */
  canExtend?: boolean
  extending?: boolean
  /** 悬停/展开只读摘要卡片标题 */
  previewTitle?: string
  /** 悬停/展开只读摘要行（SQL / Diff / 命令 / 说明） */
  previewLines?: string[]
  /** 点击「复制摘要」时复制的文本 */
  previewCopyText?: string
  /** 收起期间有新请求静默入队时递增，驱动胶囊柔和脉冲提示 */
  pulseTick?: number
  onRestore: () => void
  onExtend?: () => void
}

export const DOCK_URGENT_MS = 60 * 1000
export const DOCK_EXTEND_HINT_MS = 2 * 60 * 1000

export const dockPrompts = ref<DockPrompt[]>([])

export const hasDockPrompts = computed(() => dockPrompts.value.length > 0)

export const dockTotalCount = computed(() =>
  dockPrompts.value.reduce((sum, item) => sum + Math.max(1, item.count ?? 1), 0),
)

export const dockPrimaryPrompt = computed<DockPrompt | undefined>(() => dockPrompts.value[0])

export const dockHasDanger = computed(() => dockPrompts.value.some((p) => !!p.danger))

function syncDockBodyClass() {
  if (typeof document !== 'undefined') {
    document.documentElement?.classList?.toggle('ferry-dock-open', dockPrompts.value.length > 0)
  }
}

export function upsertDockPrompt(prompt: DockPrompt): void {
  const idx = dockPrompts.value.findIndex((p) => p.id === prompt.id)
  if (idx >= 0) {
    const next = [...dockPrompts.value]
    next[idx] = prompt
    dockPrompts.value = next
  } else {
    dockPrompts.value = [...dockPrompts.value, prompt]
  }
  syncDockBodyClass()
}

export function removeDockPrompt(id: string): void {
  if (!dockPrompts.value.some((p) => p.id === id)) return
  dockPrompts.value = dockPrompts.value.filter((p) => p.id !== id)
  syncDockBodyClass()
}

export function clearDockPrompts(): void {
  dockPrompts.value = []
  syncDockBodyClass()
}

export function restoreDockPrompt(id?: string): boolean {
  const target = id ? dockPrompts.value.find((p) => p.id === id) : dockPrompts.value[0]
  if (!target) return false
  target.onRestore()
  return true
}

export interface DockCountdown {
  text: string
  remainingMs: number
  urgent: boolean
  expired: boolean
}

export function formatDockCountdown(expiresAt: number | undefined, nowMs: number): DockCountdown | null {
  if (!expiresAt || !Number.isFinite(expiresAt)) return null
  const remainingMs = expiresAt - nowMs
  if (remainingMs <= 0) {
    return { text: '已超时', remainingMs: 0, urgent: true, expired: true }
  }
  const totalSec = Math.ceil(remainingMs / 1000)
  const min = Math.floor(totalSec / 60)
  const sec = totalSec % 60
  return {
    text: `${min}:${String(sec).padStart(2, '0')}`,
    remainingMs,
    urgent: remainingMs <= DOCK_URGENT_MS,
    expired: false,
  }
}

// ---------------------------------------------------------------- 多台灰度部署「继续部署？」可收起弹窗队列

export interface RolloutContinueRequest {
  taskId?: number
  id: number
  msg: string
  resolve: (yes: boolean) => void
}

let continueDialogMounted = false
let nextContinueId = 0
const continueQueue = ref<RolloutContinueRequest[]>([])

export const rolloutContinueRequest = computed<RolloutContinueRequest | null>(() => continueQueue.value[0] ?? null)

export function setContinueDialogMounted(mounted: boolean): void {
  continueDialogMounted = mounted
}

export function isContinueDialogMounted(): boolean {
  return continueDialogMounted
}

export function enqueueRolloutContinue(msg: string, taskId?: number): Promise<boolean> {
  return new Promise<boolean>((resolve) => {
    continueQueue.value = [...continueQueue.value, { id: ++nextContinueId, taskId, msg, resolve }]
  })
}

export function settleRolloutContinue(id: number, yes: boolean): void {
  const idx = continueQueue.value.findIndex((r) => r.id === id)
  if (idx < 0) return
  const [item] = continueQueue.value.splice(idx, 1)
  continueQueue.value = [...continueQueue.value]
  item.resolve(yes)
}

export function dismissTaskPrompts(taskId: number): void {
  for (const req of continueQueue.value.filter(item => item.taskId === taskId)) {
    settleRolloutContinue(req.id, false)
  }
}

export interface OverlayLayerSample {
  zIndex: number
  foregroundModal: boolean
}

/**
 * 计算悬浮托盘胶囊的理想 z-index：
 * - 始终浮在普通抽屉与非提示遮罩之上（避免重开抽屉后被遮挡）；
 * - 存在活跃前台提示弹窗（.ferry-prompt-modal / MessageBox）时严格钳制在其之下，绝不反盖活跃弹窗。
 */
export function computeDockZIndex(overlays: ReadonlyArray<OverlayLayerSample>): number {
  let maxOther = 2000
  let minForeground = Number.POSITIVE_INFINITY
  for (const ov of overlays) {
    if (!Number.isFinite(ov.zIndex) || ov.zIndex <= 0) continue
    if (ov.foregroundModal) {
      if (ov.zIndex < minForeground) minForeground = ov.zIndex
    } else if (ov.zIndex > maxOther) {
      maxOther = ov.zIndex
    }
  }
  const aboveOthers = Math.max(2001, maxOther + 1)
  if (Number.isFinite(minForeground)) {
    return Math.max(1, Math.min(aboveOthers, minForeground - 1))
  }
  return aboveOthers
}

export function resetRolloutContinueForTest(): void {
  continueQueue.value = []
  continueDialogMounted = false
}
