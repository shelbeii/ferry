import { computed, reactive, ref } from 'vue'
import { ElMessage } from 'element-plus'
import * as ferryApi from './ferry'
import type { ForwardInfo, SavedTunnel, TunnelKind } from './ferry'
import * as stateApi from './state'

export interface TunnelServerScope {
  config: string
  target: string
  title?: string
}

export interface SaveTunnelInput {
  id?: string
  name?: string
  config: string
  target: string
  kind: TunnelKind
  host?: string
  port?: number
  localPort?: number
  localAddr?: string
  container?: string
  autoStart?: boolean
}

export interface TunnelBatchResult {
  started: number
  skipped: number
  failed: number
  authPaused: boolean
  firstError?: string
}

export const tunnelDrawerOpen = ref(false)
export const tunnelDrawerFilter = ref<TunnelServerScope | null>(null)
export const savedTunnels = ref<SavedTunnel[]>([])
export const activeTunnels = ref<ForwardInfo[]>([])
export const savedTunnelsLoaded = ref(false)
export const activeTunnelsLoaded = ref(false)
export const loadingTunnels = ref(false)
export const tunnelBusyIds = reactive<Record<string, boolean>>({})
export const tunnelRuleErrors = reactive<Record<string, string>>({})

/** 当前运行中的活跃隧道数量（不含仅用于展示的近期失败条目）。 */
export const runningTunnelCount = computed(() => activeTunnels.value.filter((t) => !t.failure).length)

const autoStartedServers = new Set<string>()
const autoStartInFlight = new Map<string, symbol>()
// 断开后服务端仍可能在处理最后一条开启命令。重连先等命令返回，再按实际列表补开。
const autoStartCommands = new Map<string, Promise<TunnelBatchResult>>()

let savedSeq = 0
let activeSeq = 0
let refreshSeq = 0
let initPromise: Promise<boolean> | null = null
let savedLoadFailures = 0
let retrySavedAfter = 0

/** 桌面端启动时调用一次：拉取本机已保存规则与当前活跃隧道（纯本地/内存读取，不触发 SSH 连接）。 */
export function initTunnels(): Promise<boolean> {
  if (!initPromise) {
    const pending = refreshTunnelState(true)
    initPromise = pending
    void pending.then(ok => {
      if (!ok && initPromise === pending) initPromise = null
    })
  }
  return initPromise
}

export function normalizeConfigPath(p: string): string {
  const s = (p || '').trim().replace(/\\/g, '/').replace(/\/+/g, '/')
  if (s.length > 1 && s.endsWith('/')) return s.slice(0, -1)
  return s
}

function isWindowsStylePath(p: string): boolean {
  return /^[a-zA-Z]:\//.test(p) || p.startsWith('//')
}

export function sameConfigPath(a: string, b: string): boolean {
  const na = normalizeConfigPath(a)
  const nb = normalizeConfigPath(b)
  if (!na || !nb) return na === nb
  if (isWindowsStylePath(na) || isWindowsStylePath(nb)) {
    return na.toLowerCase() === nb.toLowerCase()
  }
  return na === nb
}

export function tunnelServerKey(config: string, target: string): string {
  const norm = normalizeConfigPath(config)
  const cfg = isWindowsStylePath(norm) ? norm.toLowerCase() : norm
  return `${cfg}|${(target || '').trim()}`
}

function normHost(h?: string): string {
  const s = (h || '').trim().toLowerCase()
  return s || '127.0.0.1'
}

export function isTunnelLive(t: ForwardInfo | undefined): t is ForwardInfo {
  return !!t && !t.failure
}

function matchesRoute(rule: SavedTunnel, info: ForwardInfo): boolean {
  // 旧规则改路由后，原监听器可另存。仅在已保存且能核对原始端口时复用。
  if (info.presetId && info.presetId !== rule.id) {
    if (info.failure || (rule.kind !== 'reverse' && info.requestedLocalPort == null)) return false
    if (!savedTunnels.value.some(r => r.id === rule.id)) return false
    const owner = savedTunnels.value.find(r => r.id === info.presetId)
    if (owner && matchesRoute(owner, info)) return false
  }
  if (!sameConfigPath(rule.config, info.config)) return false
  if (rule.target !== info.target) return false
  const rk: TunnelKind = rule.kind || 'local'
  const ik: TunnelKind = info.kind || 'local'
  if (rk !== ik) return false

  if (rk === 'reverse') {
    const rPort = rule.port || 0
    const iPort = info.remotePort || info.port || 0
    return normHost(rule.host) === normHost(info.host) && rPort === iPort && (rule.localAddr || '').trim() === (info.localAddr || '').trim()
  }
  // 修改固定/自动绑定方式时，已分配的实际端口无法反映原始请求。
  if (info.requestedLocalPort != null && (rule.localPort || 0) !== info.requestedLocalPort) return false
  if ((rule.localPort || 0) > 0 && info.local !== rule.localPort) return false
  if (rk === 'socks') return true
  if (info.vhost) return false
  if ((rule.container || '').trim()) {
    return (info.container || '').trim() === (rule.container || '').trim() && (rule.port || 0) === (info.port || 0)
  }
  if ((info.container || '').trim()) return false
  return normHost(rule.host) === normHost(info.host) && (rule.port || 0) === (info.port || 0)
}

/** 找到与已保存规则对应的运行中（或近期异常）隧道；优先精确匹配 presetId，其次按规范化路由匹配。 */
export function matchActiveTunnel(rule: SavedTunnel, list: ForwardInfo[] = activeTunnels.value): ForwardInfo | undefined {
  const byPresetLive = list.find((t) => !t.failure && t.presetId === rule.id && matchesRoute(rule, t))
  if (byPresetLive) return byPresetLive
  const byRouteLive = list.find((t) => !t.failure && matchesRoute(rule, t))
  if (byRouteLive) return byRouteLive
  const byPresetFailed = list.find((t) => !!t.failure && t.presetId === rule.id && matchesRoute(rule, t))
  if (byPresetFailed) return byPresetFailed
  return list.find((t) => !!t.failure && matchesRoute(rule, t))
}

/** 判断一条活跃/失败隧道是否未绑定到任何已保存规则（例如「软件 → 打开网页」或临时新建）。 */
export function isAdhocTunnel(info: ForwardInfo, saved: SavedTunnel[] = savedTunnels.value): boolean {
  return !saved.some((rule) => matchActiveTunnel(rule, [info]) !== undefined)
}

/** 该运行中隧道是否支持一键「存为常用规则」（不含 nginx --vhost 临时网页代理与已失败项）。 */
export function canSaveActiveAsPreset(info: ForwardInfo): boolean {
  return !info.failure && !info.vhost && !!info.config && !!info.target
}

export function tunnelKindLabel(kind?: string): string {
  if (kind === 'reverse') return '反向 -R'
  if (kind === 'socks') return 'SOCKS5 -D'
  return '本地 -L'
}

export function tunnelKindTagType(kind?: string): 'primary' | 'warning' | 'success' {
  if (kind === 'reverse') return 'warning'
  if (kind === 'socks') return 'success'
  return 'primary'
}

export function tunnelEndpointText(t: ForwardInfo): string {
  if (t.kind === 'reverse') return `远端 :${t.remotePort || t.port || 0}`
  if (t.kind === 'socks') return `socks5://127.0.0.1:${t.local}`
  return `127.0.0.1:${t.local}`
}

export function formatSavedRuleTitle(rule: SavedTunnel): string {
  if (rule.name?.trim()) return rule.name.trim()
  if (rule.kind === 'reverse') return `远端 :${rule.port || 0} → ${rule.localAddr || ''}`
  if (rule.kind === 'socks') return rule.localPort ? `SOCKS5 :${rule.localPort}` : 'SOCKS5 动态代理'
  if (rule.container) return `${rule.container}:${rule.port || 0}`
  const host = (rule.host || '').trim()
  return host && host !== '127.0.0.1' ? `${host}:${rule.port || 0}` : `端口 :${rule.port || 0}`
}

export function formatSavedRuleRoute(rule: SavedTunnel, active?: ForwardInfo): string {
  if (active && !matchesRoute(rule, active)) active = undefined
  if (rule.kind === 'reverse') {
    const h = (rule.host || '').trim() || '127.0.0.1'
    const rp = (active && !active.failure ? active.remotePort || active.port : rule.port) || 0
    return `远端 ${h}:${rp} → 本机 ${rule.localAddr || ''}`
  }
  if (rule.kind === 'socks') {
    const lp = active && !active.failure ? active.local : rule.localPort
    return lp ? `socks5://127.0.0.1:${lp}` : 'socks5://127.0.0.1:(自动)'
  }
  const lp = active && !active.failure ? String(active.local) : rule.localPort ? String(rule.localPort) : '(自动)'
  if (rule.container) {
    return `127.0.0.1:${lp} → 容器 ${rule.container}:${rule.port || 0}`
  }
  const h = (rule.host || '').trim() || '127.0.0.1'
  return `127.0.0.1:${lp} → ${h}:${rule.port || 0}`
}

export function buildForwardArgs(rule: SavedTunnel): string[] {
  const args: string[] = []
  if (rule.kind === 'reverse') {
    args.push('forward', 'reverse', rule.target, String(rule.port || 0), (rule.localAddr || '').trim(), '-c', rule.config)
    const host = (rule.host || '').trim()
    if (host) args.push('--host', host)
  } else if (rule.kind === 'socks') {
    args.push('forward', 'socks', rule.target, '-c', rule.config)
    if (rule.localPort && rule.localPort > 0) args.push('--local-port', String(rule.localPort))
  } else {
    args.push('forward', rule.target, String(rule.port || 0), '-c', rule.config)
    if ((rule.container || '').trim()) {
      args.push('--container', rule.container!.trim())
    } else {
      const host = (rule.host || '').trim()
      if (host && host !== '127.0.0.1') args.push('--host', host)
    }
    if (rule.localPort && rule.localPort > 0) args.push('--local-port', String(rule.localPort))
  }
  args.push('--persistent')
  if (rule.id) args.push('--preset-id', rule.id)
  return args
}

export function countServerTunnels(config: string, target: string): { saved: number; active: number; autoStart: number } {
  if (!config || !target) return { saved: 0, active: 0, autoStart: 0 }
  let saved = 0
  let autoStart = 0
  for (const r of savedTunnels.value) {
    if (sameConfigPath(r.config, config) && r.target === target) {
      saved++
      if (r.autoStart) autoStart++
    }
  }
  let active = 0
  for (const t of activeTunnels.value) {
    if (!t.failure && sameConfigPath(t.config, config) && t.target === target) {
      active++
    }
  }
  return { saved, active, autoStart }
}

export function openTunnelDrawer(scope?: TunnelServerScope | null) {
  tunnelDrawerFilter.value = scope ? { ...scope } : null
  tunnelDrawerOpen.value = true
}

export async function refreshSavedTunnels(silent = true): Promise<SavedTunnel[]> {
  const seq = ++savedSeq
  try {
    const next = (await ferryApi.call<SavedTunnel[]>(['forward', 'saved', 'list'])) ?? []
    if (seq !== savedSeq) return savedTunnels.value
    savedLoadFailures = 0
    retrySavedAfter = 0
    savedTunnels.value = next
    savedTunnelsLoaded.value = true
    return next
  } catch (e) {
    if (seq !== savedSeq) return savedTunnels.value
    if (!savedTunnelsLoaded.value && ++savedLoadFailures >= 2) {
      retrySavedAfter = Date.now() + Math.min(30000, 1000 * 2 ** (savedLoadFailures - 2))
      if (silent && savedLoadFailures === 2) ElMessage.warning('暂时无法读取已保存的 SSH 隧道，自动开启已暂停。可在「SSH 隧道」中刷新重试。')
    }
    if (!silent) ElMessage.error(`读取已保存 SSH 隧道失败：${(e as Error).message}`)
    throw e
  }
}

export async function refreshActiveTunnels(silent = true): Promise<ForwardInfo[]> {
  const seq = ++activeSeq
  try {
    const next = (await ferryApi.call<ForwardInfo[]>(['forward', 'list', '--include-failed'])) ?? []
    if (seq !== activeSeq) return activeTunnels.value
    activeTunnels.value = next
    activeTunnelsLoaded.value = true
    return next
  } catch (e) {
    if (seq !== activeSeq) return activeTunnels.value
    if (!silent) ElMessage.error(`读取活跃 SSH 隧道失败：${(e as Error).message}`)
    throw e
  }
}

export async function refreshTunnelState(silent = false): Promise<boolean> {
  const seq = silent ? refreshSeq : ++refreshSeq
  if (!silent) loadingTunnels.value = true
  try {
    // 与保存、删除和启停后的单项刷新共享序号，分别丢弃过期响应。
    const results = await Promise.allSettled([refreshSavedTunnels(silent), refreshActiveTunnels(silent)])
    return results.every(r => r.status === 'fulfilled')
  } finally {
    if (!silent && seq === refreshSeq) loadingTunnels.value = false
  }
}

// 命令已经成功。刷新只同步列表，不能把读失败当成命令失败或触发认证重试。
async function refreshAfterChange(list: 'active' | 'saved') {
  try {
    if (list === 'active') await refreshActiveTunnels(true)
    else await refreshSavedTunnels(true)
  } catch (e) {
    ElMessage.warning(`隧道操作已完成，列表刷新失败，请手动刷新。` + (e as Error).message)
  }
}

export async function saveTunnelPreset(input: SaveTunnelInput): Promise<SavedTunnel> {
  const saved = await ferryApi.call<SavedTunnel>(['forward', 'saved', 'save'], {
    FERRY_TUNNEL_REQ: JSON.stringify(input),
  })
  delete tunnelRuleErrors[saved.id]
  savedTunnels.value = [...savedTunnels.value.filter(r => r.id !== saved.id), saved]
  await refreshAfterChange('saved')
  return saved
}

export async function deleteTunnelPreset(id: string): Promise<void> {
  await ferryApi.call(['forward', 'saved', 'remove', id])
  delete tunnelRuleErrors[id]
  savedTunnels.value = savedTunnels.value.filter(r => r.id !== id)
  await refreshAfterChange('saved')
}

export async function saveActiveAsPreset(info: ForwardInfo, name?: string, autoStart = false): Promise<SavedTunnel> {
  const kind: TunnelKind = info.kind || 'local'
  const input: SaveTunnelInput = {
    name: name?.trim() || undefined,
    config: info.config,
    target: info.target,
    kind,
    autoStart,
  }
  if (kind === 'reverse') {
    input.host = info.host || '127.0.0.1'
    input.port = info.remotePort || info.port || 0
    input.localAddr = info.localAddr || ''
  } else if (kind === 'socks') {
    input.localPort = info.requestedLocalPort ?? info.local ?? 0
  } else {
    input.port = info.port || 0
    input.localPort = info.requestedLocalPort ?? info.local ?? 0
    if (info.container) {
      input.container = info.container
    } else {
      input.host = info.host || '127.0.0.1'
    }
  }
  return saveTunnelPreset(input)
}

function isRuleScopedFailure(err: unknown): boolean {
  const msg = ((err as Error)?.message || '').toLowerCase()
  return (
    msg.includes('监听失败') ||
    msg.includes('端口') ||
    msg.includes('address already in use') ||
    msg.includes('bind') ||
    msg.includes('connection refused') ||
    msg.includes('connectex') ||
    msg.includes('容器 ')
  )
}

function recordTunnelStart(info: ForwardInfo) {
  // 已确认的命令比发出命令前读取的列表新。批量开启会延后刷新，需立即废弃旧响应。
  activeSeq++
  if (info?.id) activeTunnels.value = [...activeTunnels.value.filter(t => t.id !== info.id), info]
}

export async function openAdhocTunnel(args: string[]): Promise<ForwardInfo> {
  const info = await ferryApi.call<ForwardInfo>(args)
  recordTunnelStart(info)
  await refreshAfterChange('active')
  return info
}

export async function closeAllTunnels() {
  await ferryApi.call(['forward', 'close'])
  activeTunnels.value = activeTunnels.value.filter(t => t.failure)
  await refreshAfterChange('active')
}

export async function startSavedTunnel(
  rule: SavedTunnel,
  opts: { silentAuth?: boolean; silentToast?: boolean; onAuthRetry?: () => void; onAuthCancel?: () => void; skipRefresh?: boolean; isCurrent?: () => boolean } = {},
): Promise<{ ok: boolean; info?: ForwardInfo; authPaused?: boolean; error?: string }> {
  if (tunnelBusyIds[rule.id]) return { ok: false }
  tunnelBusyIds[rule.id] = true
  delete tunnelRuleErrors[rule.id]
  try {
    const info = await ferryApi.call<ForwardInfo>(buildForwardArgs(rule))
    if (opts.isCurrent && !opts.isCurrent()) return { ok: false }
    recordTunnelStart(info)
    if (!opts.skipRefresh) await refreshAfterChange('active')
    if (!opts.silentToast) ElMessage.success(`隧道已建立：${tunnelEndpointText(info)}`)
    return { ok: true, info }
  } catch (e) {
    if (opts.isCurrent && !opts.isCurrent()) return { ok: false }
    const err = e as Error
    const isFerryErr = typeof ferryApi.FerryError === 'function' && e instanceof ferryApi.FerryError
    const detail = isFerryErr ? e.detail : undefined
    const isUnknownHost = detail?.kind === 'unknown-host' || (isFerryErr && e.unknownHost)
    const isSecret = !!detail && typeof ferryApi.isSecretKind === 'function' && ferryApi.isSecretKind(detail.kind)
    if (!opts.silentAuth && isUnknownHost && stateApi.trustRequest) {
      const retry = opts.onAuthRetry ?? (() => void startSavedTunnel(rule, opts))
      stateApi.trustRequest.value = { target: rule.target, config: rule.config, retry, cancel: opts.onAuthCancel }
      return { ok: false, authPaused: true, error: err.message }
    }
    if (!opts.silentAuth && isSecret && detail && stateApi.secretRequest) {
      const retry = opts.onAuthRetry ?? (() => void startSavedTunnel(rule, opts))
      stateApi.secretRequest.value = { detail, config: rule.config, retry, cancel: opts.onAuthCancel }
      return { ok: false, authPaused: true, error: err.message }
    }
    tunnelRuleErrors[rule.id] = err.message
    if (!opts.silentToast) ElMessage.error(`${formatSavedRuleTitle(rule)} 开启失败：${err.message}`)
    return { ok: false, error: err.message }
  } finally {
    delete tunnelBusyIds[rule.id]
  }
}

export async function stopTunnel(info: ForwardInfo, silent = false): Promise<boolean> {
  const key = info.id || String(info.local)
  const busyKey = info.presetId || key
  tunnelBusyIds[busyKey] = true
  try {
    await ferryApi.call(['forward', 'close', key])
    activeTunnels.value = activeTunnels.value.filter(t => (t.id || String(t.local)) !== key)
    await refreshAfterChange('active')
    if (!silent) ElMessage.success('已关闭隧道并断开现有连接')
    return true
  } catch (e) {
    if (!silent) ElMessage.error((e as Error).message)
    return false
  } finally {
    delete tunnelBusyIds[busyKey]
  }
}

export async function drainTunnel(info: ForwardInfo): Promise<boolean> {
  if (!info.id) return false
  const busyKey = info.presetId || info.id
  tunnelBusyIds[busyKey] = true
  try {
    await ferryApi.call(['forward', 'drain', info.id])
    // 后端停止接入，现有连接退出后监听器自动消失。最终以最新列表为准。
    activeTunnels.value = activeTunnels.value.map(t => t.id === info.id ? { ...t, draining: true } : t)
    await refreshAfterChange('active')
    ElMessage.success('已停止接入，现有连接结束后自动关闭')
    return true
  } catch (e) {
    ElMessage.error((e as Error).message)
    return false
  } finally {
    delete tunnelBusyIds[busyKey]
  }
}

/**
 * 批量开启同一台服务器（或同一批次）的多条已保存规则：
 * 先串行开启第 1 条以复用认证与避免同时弹出多个密码/主机公钥核对框；
 * 若第 1 条因 SSH 连不上或认证失败而失败，立即停止剩余项，否则高并发拉起其余规则。
 */
export async function startServerTunnels(
  rules: SavedTunnel[],
  opts: { silentAuth?: boolean; silentToast?: boolean; concurrency?: number; isCurrent?: () => boolean; onAuthRetry?: () => void; onAuthCancel?: () => void } = {},
): Promise<TunnelBatchResult> {
  const pending: SavedTunnel[] = []
  let skipped = 0
  for (const rule of rules) {
    const existing = matchActiveTunnel(rule)
    if (isTunnelLive(existing) && !existing.draining) {
      skipped++
    } else {
      pending.push(rule)
    }
  }
  if (!pending.length) {
    return { started: 0, skipped, failed: 0, authPaused: false }
  }

  let started = 0
  let failed = 0
  let firstError: string | undefined

  const [first, ...rest] = pending
  const firstRes = await startSavedTunnel(first, {
    silentAuth: opts.silentAuth,
    isCurrent: opts.isCurrent,
    silentToast: true,
    skipRefresh: true,
    onAuthRetry: opts.onAuthRetry ?? (() => void startServerTunnels(rules, opts)),
    onAuthCancel: opts.onAuthCancel ?? (() => {
      if (!opts.silentToast) ElMessage.warning(`认证已取消，${pending.length} 条隧道尚未开启`)
    }),
  })
  if (opts.isCurrent && !opts.isCurrent()) return { started, skipped, failed, authPaused: false }
  if (firstRes.authPaused) {
    return { started: 0, skipped, failed: 0, authPaused: true, firstError: firstRes.error }
  }
  if (firstRes.ok) {
    started++
  } else {
    failed++
    firstError = firstRes.error
    // 首条若因服务器不可达/SSH 鉴权失败，后续同服务器规则必然同样失败，立即中止避免刷屏
    if (!isRuleScopedFailure({ message: firstRes.error })) {
      await refreshAfterChange('active')
      if (!opts.silentToast && firstError) ElMessage.error(firstError)
      return { started, skipped, failed, authPaused: false, firstError }
    }
  }

  if (rest.length) {
    const conc = Math.max(1, Math.min(opts.concurrency ?? 4, rest.length))
    let cursor = 0
    await Promise.all(
      Array.from({ length: conc }, async () => {
        while (cursor < rest.length && (!opts.isCurrent || opts.isCurrent())) {
          const item = rest[cursor++]
          const res = await startSavedTunnel(item, {
            silentAuth: true,
            isCurrent: opts.isCurrent,
            silentToast: true,
            skipRefresh: true,
          })
          if (res.ok) {
            started++
          } else {
            failed++
            if (!firstError) firstError = res.error
          }
        }
      }),
    )
  }

  if (!opts.isCurrent || opts.isCurrent()) await refreshAfterChange('active')
  if (!opts.silentToast) {
    if (started > 0 && failed === 0) {
      ElMessage.success(`已开启 ${started} 条 SSH 隧道`)
    } else if (started > 0 && failed > 0) {
      ElMessage.warning(`已开启 ${started} 条隧道，${failed} 条失败：${firstError || '请展开查看详情'}`)
    } else if (failed > 0) {
      ElMessage.error(`隧道开启失败：${firstError || '请检查连接或端口占用'}`)
    }
  }
  return { started, skipped, failed, authPaused: false, firstError }
}

export async function startGroupedTunnels(
  rules: SavedTunnel[],
  opts: { silentAuth?: boolean; silentToast?: boolean; concurrency?: number } = {},
): Promise<TunnelBatchResult> {
  const byServer = new Map<string, SavedTunnel[]>()
  for (const r of rules) {
    const k = tunnelServerKey(r.config, r.target)
    const bucket = byServer.get(k)
    if (bucket) bucket.push(r)
    else byServer.set(k, [r])
  }
  if (byServer.size <= 1) {
    return startServerTunnels(rules, opts)
  }
  const groups = [...byServer.values()]
  let cursor = 0
  let started = 0
  let skipped = 0
  let failed = 0
  let firstError: string | undefined

  async function resume(): Promise<TunnelBatchResult> {
    while (cursor < groups.length) {
      let answered = false
      const res = await startServerTunnels(groups[cursor], {
        ...opts,
        silentToast: true,
        onAuthRetry: () => {
          if (answered) return
          answered = true
          void resume()
        },
        onAuthCancel: () => {
          if (answered) return
          answered = true
          if (opts.silentToast) return
          const remaining = groups.slice(cursor).flat().filter(r => !isTunnelLive(matchActiveTunnel(r)))
          ElMessage.warning(`认证已取消，已开启 ${started} 条隧道，${remaining.length} 条尚未处理`)
        },
      })
      if (res.authPaused) {
        return { started, skipped: skipped + res.skipped, failed, authPaused: true, firstError: firstError ?? res.firstError }
      }
      cursor++
      started += res.started
      skipped += res.skipped
      failed += res.failed
      firstError ??= res.firstError
    }
    if (!opts.silentToast) {
      if (started > 0 && failed === 0) {
        ElMessage.success(`已开启 ${started} 条 SSH 隧道`)
      } else if (started > 0 && failed > 0) {
        ElMessage.warning(`已开启 ${started} 条隧道，${failed} 条失败：${firstError || '请展开查看详情'}`)
      } else if (failed > 0) {
        ElMessage.error(`隧道开启失败：${firstError || '请检查连接或端口占用'}`)
      }
    }
    return { started, skipped, failed, authPaused: false, firstError }
  }
  return resume()
}

export async function stopServerTunnels(config: string, target: string, silent = false): Promise<number> {
  const matching = activeTunnels.value.filter((t) => !t.failure && sameConfigPath(t.config, config) && t.target === target)
  let closed = 0
  for (const t of matching) {
    const ok = await stopTunnel(t, true)
    if (ok) closed++
  }
  if (!silent && closed > 0) ElMessage.success(`已关闭 ${closed} 条 SSH 隧道`)
  return closed
}

/** 断开服务器连接后重置本次会话的自动开启记录，下次重新连接该服务器时可再次自动拉起。 */
export function resetAutoStartForServer(config: string, target: string) {
  const k = tunnelServerKey(config, target)
  autoStartedServers.delete(k)
  autoStartInFlight.delete(k)
}

/** 仅供测试清理内存状态。 */
export function __resetTunnelStateForTest() {
  tunnelDrawerOpen.value = false
  tunnelDrawerFilter.value = null
  savedTunnels.value = []
  activeTunnels.value = []
  savedTunnelsLoaded.value = false
  activeTunnelsLoaded.value = false
  loadingTunnels.value = false
  initPromise = null
  savedLoadFailures = 0
  retrySavedAfter = 0
  savedSeq++
  activeSeq++
  refreshSeq++
  for (const k of Object.keys(tunnelBusyIds)) delete tunnelBusyIds[k]
  for (const k of Object.keys(tunnelRuleErrors)) delete tunnelRuleErrors[k]
  autoStartedServers.clear()
  autoStartInFlight.clear()
  autoStartCommands.clear()
}

/**
 * 在用户主动连接服务器并完成鉴权后调用：自动开启该服务器上勾选了 autoStart 的已保存规则。
 * 特性：会话级幂等（手动关掉后切页不重复拉起）、不弹未预期密码框、失败温和降级不阻塞主界面。
 */
export async function triggerAutoStartTunnels(config: string, target: string, serverTitle?: string): Promise<TunnelBatchResult | null> {
  if (!config || !target) return null
  const key = tunnelServerKey(config, target)
  if (autoStartedServers.has(key) || autoStartInFlight.has(key)) return null
  const attempt = Symbol()
  autoStartInFlight.set(key, attempt)
  const isCurrent = () => autoStartInFlight.get(key) === attempt
  try {
    const previous = autoStartCommands.get(key)
    if (previous) await previous
    if (!isCurrent()) return null
    if (!savedTunnelsLoaded.value && Date.now() >= retrySavedAfter) await initTunnels()
    if (!isCurrent()) return null
    if (!savedTunnelsLoaded.value && savedTunnels.value.length === 0) {
      return null
    }
    const eligible = (r: SavedTunnel) => r.autoStart && sameConfigPath(r.config, config) && r.target === target
    if (!savedTunnels.value.some(eligible)) return null

    try {
      await refreshActiveTunnels(true)
    } catch {
      // 忽略刷新异常，继续尝试幂等开启（后端会复用已开隧道）
    }
    if (!isCurrent()) return null
    const candidates = savedTunnels.value.filter(eligible)
    if (!candidates.length) return null
    const pending = candidates.filter(r => {
      const active = matchActiveTunnel(r)
      return !isTunnelLive(active) || active.draining
    })
    autoStartedServers.add(key)
    if (!pending.length) {
      return { started: 0, skipped: candidates.length, failed: 0, authPaused: false }
    }

    const commands = startServerTunnels(pending, { silentAuth: true, silentToast: true, isCurrent })
    autoStartCommands.set(key, commands)
    let res: TunnelBatchResult
    try {
      res = await commands
    } finally {
      if (autoStartCommands.get(key) === commands) autoStartCommands.delete(key)
    }
    if (!isCurrent()) return null
    const label = serverTitle?.trim() || target
    if (res.started > 0 && res.failed === 0) {
      ElMessage.success({ message: `已为「${label}」自动开启 ${res.started} 条 SSH 隧道`, duration: 3000 })
    } else if (res.started > 0 && res.failed > 0) {
      ElMessage.warning({
        message: `「${label}」已自动开启 ${res.started} 条隧道，另有 ${res.failed} 条失败（可在「SSH 隧道」查看原因）`,
        duration: 5000,
      })
    } else if (res.failed > 0) {
      ElMessage.warning({
        message: `「${label}」的 ${res.failed} 条自动 SSH 隧道开启失败：${res.firstError || '请在「SSH 隧道」查看'}`,
        duration: 5000,
      })
    }
    return res
  } finally {
    if (isCurrent()) autoStartInFlight.delete(key)
  }
}
