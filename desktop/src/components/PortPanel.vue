<script lang="ts">
import { reactive } from 'vue'
import type { PortProbe, PortReport } from '../ferry'

// 各项目各目标的查看结果、本机测试结果（切换目标、切回「应用」再回来不用重新查）
const cache = reactive<Record<string, PortReport>>({})
const errors = reactive<Record<string, { msg: string; unknownHost: boolean }>>({})
const probes = reactive<Record<string, Record<number, PortProbe | 'running'>>>({})
</script>

<script setup lang="ts">
import { computed, nextTick, onActivated, onBeforeUnmount, onDeactivated, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { CopyDocument, Document, Key, Lock, Plus, Refresh } from '@element-plus/icons-vue'
import { call, FerryError, type FirewallChallenge, type FirewallKind, type FirewallTicket, type PortInfo } from '../ferry'
import { secretRequest, startTask, trustRequest, trustedTick } from '../state'
import { useTextHoverTip } from '../hoverTip'
import {
  authMethodMeta,
  blockingInstalledFirewall,
  canInstallFirewall,
  defaultFirewallKind,
  firewallKindLabel,
  firewallOptions,
  isLocalOnlyPort,
  portProbeTip,
  portReach,
  summarizePorts,
  uninstallableFirewalls,
  validatePortSpecInput,
  validateSourceCidrInput,
  type PortReach,
} from '../firewallManage'
import LoadingBlock from './LoadingBlock.vue'
import GlassPane from './glass/GlassPane.vue'
import { glass } from '../glass/runtime'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { useManualRefresh } from '../manualRefresh'
import { useInteractionScope } from '../interactionScope'
import { filterIndexed, portSearchText } from '../searchFilter'
import { useCascade } from '../cascade'

const props = defineProps<{
  config: string
  target: string
  connected: boolean
  /** 应用的 systemd 单元 → 应用名（「谁在用」里显示应用名） */
  apps?: Record<string, string>
  /** 应用的附加端口里不宜对外开放的：端口 → 用途 */
  risky?: Record<number, string>
  /** 从「应用」点过来要看的端口：标出来、滚到那里 */
  focus?: number
}>()
const emit = defineEmits<{ loaded: [] }>()

const key = computed(() => `${props.config}|${props.target}`)
const captureContext = useInteractionScope(() => key.value)
const report = computed(() => cache[key.value])
const error = computed(() => errors[key.value])
const probe = computed(() => probes[key.value] ?? {})
const reads = useReadRequests()
const probeReads = useReadRequests()
const loading = computed(() => !!reads.loading.value[key.value])
const readHint = computed(() => reads.status.value[key.value])
onBeforeUnmount(() => {
  reads.cancelAll()
  probeReads.cancelAll()
})

async function load(_background = false, signal?: AbortSignal, onActivity?: () => void) {
  const k = key.value
  const config = props.config
  const target = props.target
  try {
    await reads.run(k, async (s, { onLine }) => {
      cache[k] = await readCall<PortReport>(['port', target, '-c', config], s, {}, onLine)
      delete errors[k]
    }, { signal, onActivity, onWarn: (msg) => ElMessage.warning({ message: msg, duration: 10000 }) })
  } catch (e) {
    if (e instanceof ReadCanceled || signal?.aborted) return
    const err = e as FerryError
    errors[k] = { msg: err.message, unknownHost: err instanceof FerryError && err.unknownHost }
    if (err instanceof FerryError && err.needSecret && err.detail) {
      secretRequest.value = { detail: err.detail, config, retry: () => { if (key.value === k) load() } }
    }
  } finally {
    if (key.value === k) emit('loaded')
  }
}

watch(
  key,
  (_, previous) => {
    if (previous) reads.cancel(previous)
    if (previous) probeReads.cancel(previous)
    if (!cache[key.value]) load()
  },
  { immediate: true },
)
let active = true
onActivated(() => { active = true; if (errors[key.value]) load() })
onDeactivated(() => { active = false })
watch(trustedTick, () => { if (active && errors[key.value]) load() })

const fw = computed(() => report.value?.firewall)
const ports = computed<PortInfo[]>(() => report.value?.ports ?? [])
const portQuery = ref('')
const indexedPorts = computed(() => ports.value.map((p) => ({
  item: p,
  text: portSearchText(p, p.unit ? props.apps?.[p.unit] : undefined, reachText[reach(p)]),
})))
const matchingPorts = computed(() => filterIndexed(indexedPorts.value, portQuery.value))
const guard = computed(() => report.value?.dockerGuard)

// ---------------------------------------------------------------- 外部能不能连

const localOnly = (p: PortInfo) => isLocalOnlyPort(p)
type Reach = PortReach
const reach = (p: PortInfo): Reach => portReach(p, fw.value)

const reachText: Record<Reach, string> = {
  open: '对外开放',
  blocked: '防火墙拦着',
  partial: '部分来源能连',
  local: '只有本机能连',
  internal: '只在内部网卡',
  docker: '对外开放',
  guarded: 'Ferry 拦着外部',
  idle: '没有程序在用',
  unknown: '看不出来',
}

const guardIfaceLabel = computed(() => {
  const g = guard.value
  if (g?.ifaces?.length) return g.ifaces.join('、')
  return g?.iface ?? '外网卡'
})

function reachTip(p: PortInfo): string {
  switch (reach(p)) {
    case 'open':
      return fw.value?.active
        ? `防火墙放行了（${p.rule || '默认放行'}）：其他机器都能连。云服务器还要看云服务商的安全组`
        : '服务器没开防火墙：其他机器都能连。云服务器还要看云服务商的安全组'
    case 'blocked':
      return p.rule ? `防火墙拦着（${p.rule}）：其他机器连不上，服务器本机能连` : '防火墙没有放行它：其他机器连不上，服务器本机能连'
    case 'partial':
      return p.sources?.length
        ? `防火墙仅允许以下来源访问：${p.sources.join('、')}`
        : `防火墙只对部分来源放行（${p.rule}）`
    case 'local':
      return `只监听本机（${p.listen!.join('、')}）：不管防火墙怎么设，其他机器都连不上。要对外提供，得改程序的监听地址`
    case 'internal':
      return `只监听 ${p.iface} 上的 ${p.listen!.join('、')}：这是服务器内部的虚拟网卡（libvirt、Docker 等的内部网络），外部的机器连不到`
    case 'docker':
      return `Docker 把容器 ${p.container ?? ''} 的端口映射到了主机：不经过 firewalld / ufw 的规则，其他机器都能连。不想对外，点「关闭」在 Docker 的规则链里拦住外部访问，或者点「改映射」看怎么改成只映射到本机`
    case 'guarded':
      return `Ferry 在 Docker 的 DOCKER-USER 规则链里拦住了从 ${guardIfaceLabel.value} 进来的连接：其他机器连不上，服务器本机和同一台服务器上的容器照常能连。开机、Docker 或防火墙启动后自动加回`
    case 'idle':
      if (p.guard) return '容器已经不在了，Ferry 拦它的规则还在：不需要了可以点「放行」去掉规则'
      return p.firewall === 'open' ? `防火墙放行了（${p.rule}），但现在没有程序在监听：不用了可以关掉` : '没有程序在监听'
    default:
      return fw.value?.why || '看不出防火墙对它的设置（可点「查看规则」或「从本机测试」核对）'
  }
}

/** 程序：应用名、Ferry 装的软件、系统服务、容器 */
function who(p: PortInfo): { name: string; sub: string } {
  if (p.docker) {
    const sub = p.manager === '1Panel' ? '1Panel 应用' : p.manager === 'compose' ? `compose ${p.composeService ?? ''}` : 'Docker 映射'
    return { name: `容器 ${p.container || '（已不在）'}`, sub }
  }
  const app = p.unit ? props.apps?.[p.unit] : undefined
  if (app) return { name: app, sub: '应用' }
  if (p.unit?.startsWith('ferry-') && p.ferry) return { name: p.unit.slice(6, -8), sub: 'Ferry 装的软件' }
  if (p.container) return { name: `容器 ${p.container}`, sub: p.process ?? '' }
  if (p.unit) return { name: p.process ?? p.unit, sub: p.unit }
  if (p.process) return { name: p.process, sub: p.pid ? `PID ${p.pid}` : '' }
  return { name: '', sub: '' }
}

function listenText(p: PortInfo): string {
  if (!p.listen?.length) return '—'
  if (p.listen.includes('*')) return '所有地址'
  return p.listen.join(' ') + (p.iface ? `（${p.iface}）` : '')
}

/** 「外部能不能连」下面那一行：起作用的规则，或说明 */
function ruleLine(p: PortInfo): string {
  const r = reach(p)
  if (r === 'local' || r === 'internal') return ''
  if (p.docker) return p.rule ? `防火墙规则 ${p.rule} 对 Docker 映射不起作用` : ''
  if (p.rule) return p.rule
  if (r === 'open' && !fw.value?.active) return '没开防火墙，不拦'
  return ''
}

// ---------------------------------------------------------------- 放行 / 关闭

const pkey = (p: PortInfo) => `${p.port}/${p.proto}`

// 只监听本机的不给放行：防火墙放行了外部也连不上。
// Docker 映射的端口不经过防火墙：关闭、放行改的是 DOCKER-USER 里 Ferry 加的规则
function canOpen(p: PortInfo): boolean {
  if (p.docker) return !!p.guard
  return !!fw.value?.manage && (p.firewall === 'blocked' || p.firewall === 'partial' || p.firewall === '') && !localOnly(p) && !p.internal
}
function canClose(p: PortInfo): boolean {
  if (p.docker) return !!guard.value?.ok && !p.guard && !!p.listen?.length && !localOnly(p)
  return !!fw.value?.manage && p.firewall === 'open' && !p.ssh
}
/** 关不了的原因（显示「不能关」）；空 = 不显示 */
function closeWhy(p: PortInfo): string {
  if (p.docker) return !p.guard && !localOnly(p) && p.listen?.length && guard.value && !guard.value.ok ? (guard.value.why ?? '') : ''
  if (!fw.value?.manage || p.firewall !== 'open') return ''
  if (p.ssh) return 'SSH 端口：Ferry 用它连服务器，关掉就连不上了'
  return ''
}

async function setPort(p: PortInfo, action: 'open' | 'close') {
  const current = captureContext()
  const target = props.target, config = props.config, k = key.value
  const what = pkey(p)
  const label = action === 'open' ? '放行' : '关闭'
  const lines: string[] = []
  const w = who(p)
  if (p.docker) {
    const iface = guardIfaceLabel.value
    if (action === 'close') {
      lines.push(`在 Docker 的 DOCKER-USER 规则链里拦住从 ${iface} 进来、访问 ${p.port} 的连接（${w.name}）。`)
      lines.push('其他机器连不上；服务器本机、同一台服务器上的容器照常能连。不用重建容器，也不停服务。')
      lines.push('规则存在服务器上，开机、Docker 或防火墙启动后由 ferry-docker-guard 服务自动加回。')
    } else {
      lines.push(`去掉 Ferry 在 DOCKER-USER 里拦 ${p.port} 的规则，之后其他机器又能连（${w.name}）。`)
      if (props.risky?.[p.port]) lines.push(`注意：${props.risky[p.port]}`)
    }
  } else if (action === 'open') {
    if (p.firewall === 'partial') {
      lines.push(`⚠️ 当前端口已限制仅允许 ${p.sources?.join('、') || p.rule} 访问。`)
      lines.push(`继续全网放行后，任何地址都能连 ${p.port} 端口${w.name ? `（${w.name}）` : ''}；如只需追加某个 IP / 网段，请取消并使用「+ 放行端口」。`)
    } else {
      lines.push(`放行后，任何地址都能连 ${p.port} 端口${w.name ? `（${w.name}）` : ''}。`)
    }
    if (props.risky?.[p.port]) lines.push(`注意：${props.risky[p.port]}`)
    if (localOnly(p)) lines.push('它只监听本机，放行了其他机器也连不上，要先改程序的监听地址。')
  } else {
    lines.push(`关闭后，其他机器（包括别的服务器上连它的程序）连不上 ${p.port} 端口；服务器本机不受影响。`)
    if (w.name && p.listen?.length) lines.push(`现在在用它的：${w.name}。`)
    if (p.rule && /^(服务|应用) /.test(p.rule)) lines.push(`它是「${p.rule}」放行的：会去掉这条规则，里面的端口一起关闭。`)
  }
  if (p.docker) {
    // 不改防火墙
  } else if (fw.value?.kind === 'firewalld') lines.push(`改 firewalld 区域 ${fw.value.zone} 的运行时和永久配置，马上生效，重启后也保持。`)
  else if (fw.value?.kind === 'ufw') lines.push('改 ufw 的规则，马上生效，重启后也保持。')
  else if (fw.value?.kind === 'iptables') lines.push(`改 iptables（FERRY-INPUT 链）规则，马上生效；${fw.value.persistHint || '若有持久化服务将自动写入配置'}。`)
  try {
    await ElMessageBox.confirm(lines.join('\n'), `${label} ${target} 的端口 ${what}`, {
      type: action === 'close' || p.firewall === 'partial' ? 'warning' : 'info',
      confirmButtonText: p.firewall === 'partial' && action === 'open' ? '确认全网放行' : label,
      customStyle: { whiteSpace: 'pre-line' },
    })
  } catch {
    return
  }
  if (!current()) return
  startTask(`${label} ${target} 的端口 ${what}`, ['port', action, target, what, '-y', '-c', config], (t) => {
    if (t.status === 'ok' && t.data) cache[k] = t.data as PortReport
    else if (current()) load()
    delete probes[k]?.[p.port]
  })
}

async function persistPort(p: PortInfo) {
  const current = captureContext()
  const target = props.target, config = props.config, k = key.value
  const what = pkey(p)
  try {
    await ElMessageBox.confirm(
      `将 ${what} 当前仅在运行时生效的放行规则直接写入永久配置，重启服务器或防火墙后继续保持，不会中断现有连接。`,
      `写入永久配置：${what}`,
      { type: 'info', confirmButtonText: '写入永久配置' },
    )
  } catch {
    return
  }
  if (!current()) return
  startTask(`持久化 ${target} 的端口 ${what}`, ['port', 'persist', target, what, '-y', '-c', config], (t) => {
    if (t.status === 'ok' && t.data) {
      cache[k] = t.data as PortReport
      ElMessage.success(`${what} 已写入永久配置`)
    } else if (current()) {
      load()
    }
  })
}

async function closeSource(p: PortInfo, src: string) {
  const current = captureContext()
  const target = props.target, config = props.config, k = key.value
  const what = pkey(p)
  try {
    await ElMessageBox.confirm(
      `移除端口 ${what} 上仅允许 ${src} 访问的放行规则？移除后该来源将无法连接 ${what}。`,
      `移除来源规则：${what}`,
      { type: 'warning', confirmButtonText: '移除规则' },
    )
  } catch {
    return
  }
  if (!current()) return
  startTask(`移除 ${target} 端口 ${what} 的来源规则 ${src}`, ['port', 'close', target, what, '--source', src, '-y', '-c', config], (t) => {
    if (t.status === 'ok' && t.data) cache[k] = t.data as PortReport
    else if (current()) load()
    delete probes[k]?.[p.port]
  })
}

// ---------------------------------------------------------------- 手动放行端口（支持范围、UDP、来源白名单）

const addPortOpen = ref(false)
const addPortSpec = ref('')
const addPortProto = ref<'tcp' | 'udp'>('tcp')
const addPortScope = ref<'all' | 'source'>('all')
const addPortSource = ref('')

const addPortSpecCheck = computed(() => validatePortSpecInput(addPortSpec.value))
const addPortSourceCheck = computed(() =>
  addPortScope.value === 'source'
    ? (addPortSource.value.trim() ? validateSourceCidrInput(addPortSource.value) : { ok: false, error: '请输入允许访问的来源 IP 或网段' })
    : { ok: true, normalized: '' },
)
const canSubmitAddPort = computed(() => !!fw.value?.manage && addPortSpecCheck.value.ok && addPortSourceCheck.value.ok)

function openAddPort(prefill?: { port?: number; proto?: 'tcp' | 'udp'; scope?: 'all' | 'source' }) {
  addPortSpec.value = prefill?.port ? String(prefill.port) : ''
  addPortProto.value = prefill?.proto ?? 'tcp'
  addPortScope.value = prefill?.scope ?? 'all'
  addPortSource.value = ''
  addPortOpen.value = true
}

function doAddPort() {
  if (!canSubmitAddPort.value || !addPortSpecCheck.value.spec) return
  const current = captureContext()
  const target = props.target, config = props.config, k = key.value
  const spec = `${addPortSpecCheck.value.spec}/${addPortProto.value}`
  const source = addPortScope.value === 'source' ? (addPortSourceCheck.value.normalized ?? '') : ''
  const args = ['port', 'open', target, spec, '-y', '-c', config]
  if (source) args.push('--source', source)
  addPortOpen.value = false
  const title = source ? `放行 ${target} 的端口 ${spec}（仅 ${source}）` : `放行 ${target} 的端口 ${spec}`
  startTask(title, args, (t) => {
    if (t.status === 'ok' && t.data) {
      cache[k] = t.data as PortReport
      ElMessage.success(`已放行 ${spec}${source ? `（仅 ${source}）` : ''}`)
    } else if (current()) {
      load()
    }
    delete probes[k]
  })
}

// ---------------------------------------------------------------- 查看防火墙原始规则

const rawRulesOpen = ref(false)

// ---------------------------------------------------------------- 打开防火墙（装了没开）

const enableOpen = ref(false)
const enableSel = ref<string[]>([])
const enableExtra = ref('')
const enableDocker = ref(true)
/** 现在外部能连的端口（打开后要不要继续放行，让用户勾） */
const candidates = computed(() => ports.value.filter((p) => !p.ssh && !p.docker && reach(p) === 'open'))
const sshList = computed(() => ports.value.filter((p) => p.ssh).map(pkey).join(' ') || '22/tcp')
const extraTokens = computed(() => enableExtra.value.split(/[\s,，、]+/).filter(Boolean))
const extraList = computed(() =>
  extraTokens.value
    .filter((t) => /^\d{1,5}(\/(tcp|udp))?$/.test(t) && +t.split('/')[0] >= 1 && +t.split('/')[0] <= 65535)
    .map((t) => (t.includes('/') ? t : t + '/tcp')),
)
const extraBad = computed(() => extraTokens.value.filter((t) => !extraList.value.includes(t.includes('/') ? t : t + '/tcp')))
const needDocker = computed(() => !!fw.value?.docker && fw.value.kind === 'firewalld')

function openEnable() {
  // 默认继续放行现在对外开放的端口，不宜对外的不勾
  enableSel.value = candidates.value.filter((p) => !props.risky?.[p.port]).map(pkey)
  enableExtra.value = ''
  enableDocker.value = true
  enableOpen.value = true
}

function doEnable() {
  const current = captureContext()
  const allow = [...new Set([...enableSel.value, ...extraList.value])]
  const args = ['port', 'enable', props.target, '-y', '-c', props.config]
  if (allow.length) args.push('--allow', allow.join(','))
  if (needDocker.value && enableDocker.value) args.push('--restart-docker')
  const k = key.value
  enableOpen.value = false
  startTask(`打开 ${props.target} 的防火墙`, args, (t) => {
    if (t.status === 'ok' && t.data) cache[k] = t.data as PortReport
    else if (current()) load()
    else delete cache[k]
    delete probes[k]
  })
}

// ---------------------------------------------------------------- 关闭防火墙（在运行）

const disableOpen = ref(false)
const disableDocker = ref(true)
/** 现在防火墙拦着、关掉后外部能连上的端口 */
const unblocked = computed(() => ports.value.filter((p) => reach(p) === 'blocked' || reach(p) === 'partial'))
/** Ferry 在 DOCKER-USER 里拦着的：关防火墙不影响 */
const guarded = computed(() => ports.value.filter((p) => reach(p) === 'guarded'))

function openDisable() {
  disableDocker.value = true
  disableOpen.value = true
}

function doDisable() {
  const current = captureContext()
  const args = ['port', 'disable', props.target, '-y', '-c', props.config]
  if (needDocker.value && disableDocker.value) args.push('--restart-docker')
  const k = key.value
  disableOpen.value = false
  startTask(`关闭 ${props.target} 的防火墙`, args, (t) => {
    if (t.status === 'ok' && t.data) cache[k] = t.data as PortReport
    else if (current()) load()
    else delete cache[k]
    delete probes[k]
  })
}

// ---------------------------------------------------------------- 安装防火墙（支持多种类型）

const installedFws = computed(() => fw.value?.installed ?? [])
const hasInstalledFw = computed(() => installedFws.value.length > 0 || !!fw.value?.kind)
const uninstallable = computed(() => uninstallableFirewalls(fw.value))
const blockingFw = computed(() => blockingInstalledFirewall(fw.value))
const canInstall = computed(() => canInstallFirewall(fw.value))
const hasPkgMgr = computed(() => !!fw.value?.pkgMgr)
const nonUninstallableWhy = computed(() => installedFws.value.find((i) => !i.uninstall && i.why)?.why ?? '')

const installOpen = ref(false)
const installKind = ref<FirewallKind>('firewalld')
const installNetwork = ref<'auto' | 'server' | 'local'>('auto')
const installEnable = ref(false)
const installSel = ref<string[]>([])
const installExtra = ref('')
const installDocker = ref(true)

const installOpts = computed(() => firewallOptions(fw.value?.pkgMgr))
const selectedInstallOpt = computed(() => installOpts.value.find((o) => o.kind === installKind.value))
const isKindInstalled = (kind: string) => installedFws.value.some((i) => i.kind === kind)
const installExtraTokens = computed(() => installExtra.value.split(/[\s,，、]+/).filter(Boolean))
const installExtraList = computed(() =>
  installExtraTokens.value
    .filter((t) => /^\d{1,5}(\/(tcp|udp))?$/.test(t) && +t.split('/')[0] >= 1 && +t.split('/')[0] <= 65535)
    .map((t) => (t.includes('/') ? t : t + '/tcp')),
)
const installExtraBad = computed(() => installExtraTokens.value.filter((t) => !installExtraList.value.includes(t.includes('/') ? t : t + '/tcp')))
const installNeedDocker = computed(() => installEnable.value && !!fw.value?.docker && installKind.value === 'firewalld')
const canSubmitInstall = computed(() => {
  if (!canInstall.value || !selectedInstallOpt.value || isKindInstalled(installKind.value)) return false
  if (installEnable.value && selectedInstallOpt.value.canEnable) {
    if (installExtraBad.value.length > 0) return false
    if (installNeedDocker.value && !installDocker.value) return false
  }
  return true
})

function switchFromInstallToUninstall(kind: string) {
  installOpen.value = false
  openUninstall(kind)
}

function pickInstallKind(kind: FirewallKind) {
  if (isKindInstalled(kind)) return
  installKind.value = kind
  if (kind !== 'firewalld' && kind !== 'ufw') installEnable.value = false
}

function openInstall() {
  const def = defaultFirewallKind(fw.value?.pkgMgr)
  const firstAvail = !isKindInstalled(def) ? def : (installOpts.value.find((o) => !isKindInstalled(o.kind))?.kind ?? def)
  installKind.value = firstAvail
  installNetwork.value = 'auto'
  installEnable.value = false
  installSel.value = candidates.value.filter((p) => !props.risky?.[p.port]).map(pkey)
  installExtra.value = ''
  installDocker.value = true
  installOpen.value = true
}

function doInstall() {
  if (!canSubmitInstall.value) return
  const kind = installKind.value
  const enable = installEnable.value && !!selectedInstallOpt.value?.canEnable
  const args = ['port', 'install', props.target, kind, '-y', '-c', props.config]
  if (installNetwork.value !== 'auto') args.push('--network', installNetwork.value)
  if (enable) {
    args.push('--enable')
    const allow = [...new Set([...installSel.value, ...installExtraList.value])]
    if (allow.length) args.push('--allow', allow.join(','))
    if (installNeedDocker.value && installDocker.value) args.push('--restart-docker')
  }
  const k = key.value
  const current = captureContext()
  installOpen.value = false
  const title = enable ? `在 ${props.target} 安装并打开防火墙（${kind}）` : `在 ${props.target} 安装防火墙（${kind}）`
  startTask(title, args, (t) => {
    if (t.status === 'ok' && t.data) {
      cache[k] = t.data as PortReport
      ElMessage.success(enable ? `防火墙 ${kind} 已安装并打开` : `防火墙 ${kind} 已安装`)
    } else if (current()) {
      load()
    }
    delete probes[k]
  })
}

// ---------------------------------------------------------------- 卸载防火墙（需实时身份认证）

const uninstallOpen = ref(false)
const uninstallKind = ref<string>('')
const uninstallPurge = ref(false)
const uninstallFlushRules = ref(true)
const uninstallDocker = ref(true)
const uninstallSecret = ref('')
const uninstallConfirmText = ref('')
const uninstallUsePassword = ref(false)
const uninstallChallenge = ref<FirewallChallenge | null>(null)
const uninstallChallengeLoading = ref(false)
const uninstallChallengeError = ref('')
const uninstallAuthError = ref('')
const uninstallAuthenticating = ref(false)

const selectedUninstallItem = computed(() => uninstallable.value.find((i) => i.kind === uninstallKind.value))
const uninstallNeedDocker = computed(
  () => !!fw.value?.docker && (uninstallKind.value === 'firewalld' || uninstallKind.value === 'iptables') && !!selectedUninstallItem.value?.active,
)
const uninstallCanFlush = computed(
  () => !!selectedUninstallItem.value?.active && (uninstallKind.value === 'iptables' || uninstallKind.value === 'nftables'),
)
const uninstallAuthMeta = computed(() => authMethodMeta(fw.value?.uninstallAuth, uninstallUsePassword.value))
const needProductionConfirm = computed(() => !!fw.value?.uninstallAuth?.production)
const canSubmitUninstall = computed(() => {
  if (!selectedUninstallItem.value || uninstallAuthenticating.value) return false
  if (uninstallNeedDocker.value && !uninstallDocker.value) return false
  if (uninstallAuthMeta.value.isChallenge && (!uninstallChallenge.value || uninstallChallengeLoading.value)) return false
  if (!uninstallSecret.value.trim()) return false
  if (needProductionConfirm.value && uninstallConfirmText.value.trim() !== uninstallKind.value) return false
  return true
})

let challengeSeq = 0

async function fetchUninstallChallenge(kind = uninstallKind.value) {
  if (!kind) return
  const seq = ++challengeSeq
  const current = captureContext()
  const target = props.target, config = props.config
  uninstallChallengeLoading.value = true
  uninstallChallengeError.value = ''
  uninstallChallenge.value = null
  try {
    const ch = await call<FirewallChallenge>(['port', 'uninstall-challenge', target, kind, '-c', config])
    if (seq !== challengeSeq || !current() || !uninstallOpen.value || uninstallKind.value !== kind) return
    uninstallChallenge.value = ch
  } catch (e) {
    if (seq !== challengeSeq || !current() || !uninstallOpen.value) return
    uninstallChallengeError.value = (e as Error).message
  } finally {
    if (seq === challengeSeq && current()) uninstallChallengeLoading.value = false
  }
}

function openUninstall(preferredKind?: string) {
  const list = uninstallable.value
  if (!list.length) return
  const pick = (preferredKind && list.find((i) => i.kind === preferredKind)?.kind)
    || (fw.value?.kind && list.find((i) => i.kind === fw.value?.kind)?.kind)
    || list[0].kind
  uninstallKind.value = pick
  uninstallPurge.value = false
  uninstallFlushRules.value = true
  uninstallDocker.value = true
  uninstallSecret.value = ''
  uninstallConfirmText.value = ''
  uninstallUsePassword.value = false
  uninstallAuthError.value = ''
  uninstallAuthenticating.value = false
  uninstallChallenge.value = null
  uninstallChallengeLoading.value = false
  uninstallChallengeError.value = ''
  uninstallOpen.value = true
  if (uninstallAuthMeta.value.isChallenge) {
    void fetchUninstallChallenge(pick)
  }
}

function closeUninstall() {
  if (uninstallAuthenticating.value) return
  challengeSeq++
  uninstallChallengeLoading.value = false
  uninstallOpen.value = false
  uninstallSecret.value = ''
  uninstallConfirmText.value = ''
  uninstallAuthError.value = ''
  uninstallChallenge.value = null
  uninstallChallengeError.value = ''
}

function toggleUninstallAuthFallback() {
  uninstallUsePassword.value = !uninstallUsePassword.value
  uninstallSecret.value = ''
  uninstallAuthError.value = ''
  if (uninstallAuthMeta.value.isChallenge && !uninstallChallenge.value && !uninstallChallengeLoading.value) {
    void fetchUninstallChallenge(uninstallKind.value)
  }
}

watch(uninstallKind, (next, prev) => {
  if (!uninstallOpen.value || !next || next === prev) return
  uninstallAuthError.value = ''
  uninstallConfirmText.value = ''
  if (uninstallAuthMeta.value.isChallenge) {
    uninstallSecret.value = ''
    void fetchUninstallChallenge(next)
  }
})

async function doUninstall() {
  if (!canSubmitUninstall.value) return
  const current = captureContext()
  const target = props.target, config = props.config, k = key.value
  const kind = uninstallKind.value
  const purge = uninstallPurge.value
  const flushRules = uninstallCanFlush.value && uninstallFlushRules.value
  const restartDocker = uninstallNeedDocker.value && uninstallDocker.value
  const meta = uninstallAuthMeta.value
  const secretValue = uninstallSecret.value
  const challengeId = uninstallChallenge.value?.id ?? ''

  uninstallAuthenticating.value = true
  uninstallAuthError.value = ''
  try {
    const authArgs = ['port', 'uninstall-auth', target, kind, '-c', config]
    if (uninstallUsePassword.value && fw.value?.uninstallAuth?.canPasswordFallback) {
      authArgs.push('--method', 'ssh-password')
    }
    if (meta.isChallenge && challengeId) {
      authArgs.push('--challenge-id', challengeId)
    }
    const ticket = await call<FirewallTicket>(authArgs, { FERRY_FW_AUTH_SECRET: secretValue })
    if (!current()) return
    // 认证通过：立刻清空输入密码并关闭认证框，用服务端签发的一次性令牌发起卸载任务
    uninstallSecret.value = ''
    uninstallConfirmText.value = ''
    uninstallChallenge.value = null
    uninstallOpen.value = false

    const args = ['port', 'uninstall', target, kind, '-y', '-c', config]
    if (purge) args.push('--purge')
    if (flushRules) args.push('--flush-rules')
    if (restartDocker) args.push('--restart-docker')
    startTask(
      `卸载 ${target} 的防火墙（${kind}）`,
      args,
      (t) => {
        if (t.status === 'ok' && t.data) {
          cache[k] = t.data as PortReport
          ElMessage.success(`已卸载防火墙 ${kind}`)
        } else if (current()) {
          load()
        }
        delete probes[k]
      },
      { FERRY_FW_UNINSTALL_TOKEN: ticket.token },
    )
  } catch (e) {
    if (!current()) return
    uninstallAuthError.value = (e as Error).message
    uninstallSecret.value = ''
    if (meta.isChallenge && /过期|作废|不存在|不匹配/.test(uninstallAuthError.value)) {
      void fetchUninstallChallenge(kind)
    }
  } finally {
    if (current()) uninstallAuthenticating.value = false
  }
}

watch(key, () => {
  challengeSeq++
  enableOpen.value = false
  disableOpen.value = false
  installOpen.value = false
  uninstallOpen.value = false
  addPortOpen.value = false
  rawRulesOpen.value = false
  uninstallSecret.value = ''
  uninstallConfirmText.value = ''
  uninstallAuthError.value = ''
  uninstallAuthenticating.value = false
  uninstallChallenge.value = null
  uninstallChallengeLoading.value = false
  uninstallChallengeError.value = ''
})

// ---------------------------------------------------------------- 改映射（只映射到本机）

const remap = ref<PortInfo | null>(null)
const remapOpen = ref(false)
watch(remap, (v) => { remapOpen.value = !!v }, { flush: 'sync' })
const remapSpec = computed(() => {
  const p = remap.value
  if (!p) return { from: '', to: '' }
  const ctr = `${p.ctrPort || p.port}${p.proto === 'udp' ? '/udp' : ''}`
  return { from: `${p.port}:${ctr}`, to: `127.0.0.1:${p.port}:${ctr}` }
})
const composeCmd = computed(() => {
  const p = remap.value
  if (!p?.composeDir) return ''
  return `cd ${p.composeDir} && docker compose up -d ${p.composeService ?? ''}`.trim()
})

async function copy(text: string) {
  try {
    await navigator.clipboard.writeText(text)
    ElMessage.success('已复制')
  } catch {
    ElMessage.error('复制失败，请手动选中复制')
  }
}

// ---------------------------------------------------------------- 从本机测试

/** 值得从本机测的端口：TCP、不是只监听本机的，或防火墙放行了的 */
const testable = (p: PortInfo) => p.proto === 'tcp' && !p.internal && (p.firewall === 'open' || (!!p.listen?.length && !localOnly(p)))
const testing = computed(() => Object.values(probe.value).some((v) => v === 'running'))

async function test(list: PortInfo[]) {
  const k = key.value, target = props.target, config = props.config
  const current = captureContext()
  const ports = list.filter(testable).map((p) => p.port)
  if (!ports.length) {
    ElMessage.info('没有要测试的端口（只监听本机的不用测）')
    return
  }
  probes[k] = { ...probes[k] }
  const pr = probes[k]
  for (const n of ports) pr[n] = 'running'
  // 按批次端口建键：允许单个端口测试并发进行而不撞车，彻底避免第二个端口永久卡在「测试中…」。
  const batchKey = `${k}:${ports.join(',')}`
  const returned = new Set<number>()
  try {
    const res = await probeReads.run(batchKey, s => readCall<PortProbe[]>(['port', 'check', target, ports.join(','), '-c', config], s))
    for (const r of res) {
      pr[r.port] = r
      returned.add(r.port)
    }
  } catch (e) {
    for (const n of ports) {
      if (pr[n] === 'running') delete pr[n]
    }
    if (current() && !(e instanceof ReadCanceled)) ElMessage.error((e as Error).message)
  } finally {
    for (const n of ports) {
      if (!returned.has(n) && pr[n] === 'running') delete pr[n]
    }
  }
}

function probeOf(p: PortInfo): PortProbe | 'running' | undefined {
  return p.proto === 'tcp' ? probe.value[p.port] : undefined
}

function probeTip(p: PortInfo, r: PortProbe): string {
  return portProbeTip(p, r, fw.value)
}

// ---------------------------------------------------------------- 概览、定位

// 概览的数字和点进去筛选用同一套判断
const isOpen = (p: PortInfo) => !!p.listen?.length && ['open', 'docker', 'partial'].includes(reach(p))
const isBlocked = (p: PortInfo) => !!p.listen?.length && (reach(p) === 'blocked' || reach(p) === 'guarded')
const isUnknown = (p: PortInfo) => !!p.listen?.length && reach(p) === 'unknown'
const unknownPorts = computed(() => ports.value.filter(isUnknown))
const isRisky = (p: PortInfo) => (isOpen(p) || isUnknown(p)) && !!props.risky?.[p.port]
const isDockerOpen = (p: PortInfo) => isOpen(p) && !!p.docker
const isIdle = (p: PortInfo) => !p.listen?.length && p.firewall === 'open'
const needsAttention = (p: PortInfo) => isRisky(p) || isDockerOpen(p) || isIdle(p) || !!p.temp

/** 项目页上方的概览用：还没读到时为 null */
const counts = computed(() => summarizePorts(report.value, props.risky))

// 项目页上方概览里点「对外开放 / 已拦住 / 需要留意」：只看这些
const portFilter = defineModel<'all' | 'open' | 'blocked' | 'attention'>('filter', { default: 'all' })
const shownPorts = computed(() => {
  const f = portFilter.value
  if (f === 'open') return matchingPorts.value.filter(isOpen)
  if (f === 'blocked') return matchingPorts.value.filter(isBlocked)
  if (f === 'attention') return matchingPorts.value.filter(needsAttention)
  return matchingPorts.value
})
const shownCount = computed(() => shownPorts.value.length)
const filterName = { all: '', open: '对外开放', blocked: '已拦住', attention: '需要留意' }
const emptyText = computed(() => portQuery.value.trim() || portFilter.value === 'all' ? '没有匹配的端口' : `没有${filterName[portFilter.value]}的端口`)

// 点刷新按钮：读取期间按钮转圈、内容变淡，读完提示（见 manualRefresh.ts）
const manual = useManualRefresh(() => key.value)
const refreshing = manual.refreshing
const refresh = () => manual.run('端口', () => load(), () => !error.value)
defineExpose({ load, refresh, refreshing, loading, error, counts, shownCount, test: () => test(ports.value), testing })

const focused = ref<number>()
const box = ref<HTMLElement>()
const cascade = useCascade(box, '.table-box .el-table__body tbody > tr.el-table__row')
watch(
  [key, () => !!(report.value && fw.value)],
  ([, ready]) => { if (ready) cascade.play() },
  { immediate: true, flush: 'post' },
)
const rowTip = useTextHoverTip()
onDeactivated(() => rowTip.hide())
onBeforeUnmount(() => rowTip.hide())
async function showFocus() {
  if (!props.focus || !report.value) return
  focused.value = props.focus
  await nextTick()
  box.value?.querySelector('.row-focus')?.scrollIntoView({ block: 'center', behavior: 'smooth' })
  setTimeout(() => (focused.value = undefined), 2500)
}
watch(() => [props.focus, report.value], showFocus, { immediate: true })

const rowClass = ({ row }: { row: PortInfo }) => (row.port === focused.value ? 'row-focus' : '')

const fwName = computed(() => {
  const f = fw.value
  if (!f) return ''
  if (!f.kind) return '没有防火墙'
  return f.kind + (f.zone ? `（区域 ${f.zone}）` : '')
})
</script>

<template>
  <div ref="box" class="pp" :class="{ refreshing }">
    <div class="fw-line" role="group" aria-label="端口操作">
      <GlassPane v-if="glass.enabled" class="cg-strip" :radius="14" :adaptive="false" aria-hidden="true" />
      <div class="toolbar-scroll">
      <el-input v-model="portQuery" class="port-search" placeholder="搜索端口、进程或监听地址" clearable aria-label="搜索服务器端口" />
      <el-tooltip :show-after="HOVER_DELAY" content="从这台电脑连服务器上对外的端口，看实际能不能连上（不改动服务器）" placement="bottom">
        <el-button :loading="testing" :disabled="!report" @click="test(ports)">从本机测试</el-button>
      </el-tooltip>
      <template v-if="report && fw">
        <el-button v-if="fw.manage" type="primary" plain :icon="Plus" @click="openAddPort()">放行端口</el-button>
        <el-button v-if="fw.rawRules" plain :icon="Document" @click="rawRulesOpen = true">查看规则</el-button>
        <el-button v-if="fw.enable && !fw.active" type="primary" plain @click="openEnable">打开防火墙</el-button>
        <el-button v-if="fw.disable && fw.active" plain @click="openDisable">关闭防火墙</el-button>
        <el-button v-if="canInstall" type="primary" plain :icon="Plus" @click="openInstall">安装防火墙</el-button>
        <el-tooltip
          v-else-if="hasPkgMgr && blockingFw"
          :show-after="HOVER_DELAY"
          :content="`服务器上已安装 ${firewallKindLabel(blockingFw.kind)}，如需切换请先卸载后再安装其他防火墙`"
          placement="bottom"
        >
          <el-button plain disabled :icon="Plus">安装防火墙</el-button>
        </el-tooltip>
        <el-tooltip v-else-if="!hasPkgMgr" :show-after="HOVER_DELAY" content="服务器未检测到 dnf / yum / apt-get，不支持自动安装防火墙" placement="bottom">
          <el-button plain disabled :icon="Plus">安装防火墙</el-button>
        </el-tooltip>
        <el-tooltip v-if="uninstallable.length" :show-after="HOVER_DELAY" content="需通过实时身份认证后方可卸载防火墙" placement="bottom">
          <el-button type="danger" plain :icon="Lock" @click="openUninstall()">卸载防火墙</el-button>
        </el-tooltip>
        <el-tooltip v-else-if="nonUninstallableWhy" :show-after="HOVER_DELAY" :content="nonUninstallableWhy" placement="bottom">
          <el-button plain disabled :icon="Lock">卸载防火墙</el-button>
        </el-tooltip>
      </template>
      <el-tooltip :show-after="HOVER_DELAY" content="只重新读这一页的端口" placement="bottom"><el-button :icon="Refresh" :loading="loading || refreshing" circle aria-label="刷新端口" @click="refresh()" /></el-tooltip>
      <span class="spacer" />
      <template v-if="report && fw">
        <span class="fw-state" :class="fw.active ? 'on' : 'off'"><span class="dot" />{{ fw.active ? '防火墙在运行' : hasInstalledFw ? '防火墙没开' : '未安装防火墙' }}</span>
        <el-tooltip :show-after="HOVER_DELAY" :disabled="!fw.rules?.length && !fw.persistHint && !fw.zones?.length" placement="bottom">
          <template #content>
            <div v-if="fw.persistHint">{{ fw.persistHint }}</div>
            <div v-if="fw.zones?.length">活跃区域：{{ fw.zones.join(' / ') }}</div>
            <template v-if="fw.rules?.length">
              <div>已解析规则：</div>
              <span v-for="r in fw.rules" :key="r" class="mono">{{ r }}<br /></span>
            </template>
          </template>
          <span class="fw-name" :title="fwName">{{ fwName }}</span>
        </el-tooltip>
      </template>
      <el-tooltip v-if="report && fw" :show-after="HOVER_DELAY" content="云服务器在云服务商那边还有一层「安全组」，Ferry 看不到。用「从本机测试」看这台电脑实际能不能连上" placement="bottom">
        <span class="muted small hint-sg">云服务器还有安全组</span>
      </el-tooltip>
      </div>
    </div>
    <el-alert v-if="error" type="error" :closable="false" show-icon class="pp-err">
      <template #title>{{ error.unknownHost ? '还没有核对这台服务器的主机公钥' : '查看端口失败' }}</template>
      <div class="mono err">{{ error.msg }}</div>
      <el-button v-if="error.unknownHost" type="primary" size="small" :icon="Key" class="trust-btn" @click="trustRequest = { target, config }">
        核对并记录主机公钥
      </el-button>
    </el-alert>

    <LoadingBlock
      v-if="loading && !report && !error"
      :text="readHint?.text || (connected ? `正在查看 ${target} 的端口和防火墙（复用已有连接）…` : `正在连接 ${target}，查看端口和防火墙…`)"
      :progress="readHint?.percent"
      :rows="6"
      min-height="220px"
      class="pp-loading"
    />
    <template v-else-if="report && fw">
      <div v-if="fw.why || (fw.persistHint && fw.persistHint.includes('未检测到')) || report.notes?.length" class="fw-notes">
        <div v-if="fw.why" class="fw-notice-row">
          <span class="fw-why">{{ fw.why }}</span>
          <span class="fw-notice-actions">
            <el-button v-if="!fw.manage && fw.rawRules" type="primary" size="small" link :icon="Document" @click="rawRulesOpen = true">查看原始规则</el-button>
            <el-button v-if="fw.enable && !fw.active" type="primary" size="small" link @click="openEnable">打开防火墙</el-button>
            <span v-if="!hasPkgMgr && !hasInstalledFw" class="muted small">当前系统无 dnf / yum / apt-get，不支持自动安装</span>
          </span>
        </div>
        <div v-if="fw.persistHint && fw.persistHint.includes('未检测到')" class="fw-notice-row">
          <span class="fw-why">{{ fw.persistHint }}</span>
        </div>
        <span v-for="n in report.notes ?? []" :key="n" class="fw-why">{{ n }}</span>
      </div>

      <div class="table-box" @mouseover="rowTip.over" @focusin="rowTip.over" @mouseleave="rowTip.hide" @focusout="rowTip.hide" @scroll.capture.passive="rowTip.hide">
        <el-table :data="shownPorts" :row-class-name="rowClass" :empty-text="emptyText">
          <el-table-column label="端口" width="110">
            <template #default="{ row }">
              <span class="mono port-num">{{ row.port }}</span><span class="muted proto">/{{ row.proto }}</span>
            </template>
          </el-table-column>
          <el-table-column label="谁在用" min-width="170">
            <template #default="{ row }">
              <template v-if="who(row).name">
                <span class="name">{{ who(row).name }}</span>
                <span class="sub">{{ who(row).sub }}</span>
              </template>
              <span v-else class="muted">—</span>
              <el-tag v-if="row.ssh" size="small" type="info" class="ml">SSH</el-tag>
              <el-tag v-if="risky?.[row.port]" size="small" type="warning" class="ml" :data-tip="risky[row.port]">不宜对外</el-tag>
            </template>
          </el-table-column>
          <el-table-column label="监听" min-width="110">
            <template #default="{ row }">
              <span class="mono" :class="{ muted: localOnly(row) || !row.listen?.length }">{{ listenText(row) }}</span>
            </template>
          </el-table-column>
          <el-table-column label="外部能不能连" min-width="210">
            <template #default="{ row }">
              <span class="reach" :class="reach(row)" :data-tip="reachTip(row)"><span class="dot" />{{ reachText[reach(row)] }}</span>
              <el-tag v-if="row.temp" size="small" type="warning" class="ml" data-tip="这条放行规则没写进永久配置：重启服务器或防火墙后会失效。点右侧「转永久」即可无中断写入永久配置">临时</el-tag>
              <div v-if="row.sources?.length" class="src-list">
                <el-tag
                  v-for="src in row.sources"
                  :key="src"
                  size="small"
                  effect="plain"
                  :closable="!!fw.manage && !row.ssh"
                  class="mono src-tag"
                  @close="closeSource(row, src)"
                >
                  {{ src }}
                </el-tag>
              </div>
              <div v-else-if="ruleLine(row)" class="rule">{{ ruleLine(row) }}</div>
            </template>
          </el-table-column>
          <el-table-column label="从本机连" min-width="120">
            <template #default="{ row }">
              <template v-if="probeOf(row) === 'running'"><span class="muted">测试中…</span></template>
              <template v-else-if="probeOf(row)">
                <span v-if="(probeOf(row) as PortProbe).ok" class="probe ok" :data-tip="probeTip(row, probeOf(row) as PortProbe)">能连上</span>
                <span v-else class="probe bad" :data-tip="probeTip(row, probeOf(row) as PortProbe)">连不上</span>
              </template>
              <span v-else class="muted">—</span>
            </template>
          </el-table-column>
          <el-table-column label="操作" width="230" fixed="right">
            <template #default="{ row }">
              <el-button v-if="row.temp && fw.manage && !row.docker" link type="warning" @click="persistPort(row)">转永久</el-button>
              <el-button v-if="canOpen(row)" link type="primary" @click="setPort(row, 'open')">{{ row.firewall === 'partial' ? '全网放行' : '放行' }}</el-button>
              <el-button v-if="fw.manage && !row.docker && (row.firewall === 'blocked' || row.firewall === 'partial' || row.firewall === '') && !localOnly(row) && !row.internal" link type="primary" @click="openAddPort({ port: row.port, proto: row.proto, scope: 'source' })">限来源</el-button>
              <el-button v-if="canClose(row)" link type="danger" @click="setPort(row, 'close')">关闭</el-button>
              <span v-else-if="closeWhy(row)" class="muted small" :data-tip="closeWhy(row)" data-tip-pos="left">不能关</span>
              <el-button v-if="row.docker && row.listen?.length && !localOnly(row)" link type="primary" data-tip="怎么把映射改成只到本机（从根上不对外）" data-tip-pos="left" @click="remap = row">改映射</el-button>
              <el-button v-if="testable(row)" link type="primary" :disabled="probeOf(row) === 'running'" @click="test([row])">测试</el-button>
            </template>
          </el-table-column>
        </el-table>
        <el-tooltip :visible="!!rowTip.tip.value" virtual-triggering :virtual-ref="rowTip.tip.value?.el" :placement="rowTip.tip.value?.placement ?? 'top'" :content="rowTip.tip.value?.text" />
      </div>
    </template>

    <el-dialog v-if="fw" v-model="enableOpen" append-to-body :title="`打开 ${target} 的防火墙（${fw.kind}）`" width="620px">
      <p>打开后，外部只能连下面放行的端口，其他端口外部就连不上了（服务器本机不受影响）。</p>
      <div class="en-sec">一定放行（SSH，Ferry 用它连服务器）：<span class="mono">{{ sshList }}</span></div>
      <div class="en-sec">现在对外开放的端口，勾上的继续放行：</div>
      <el-checkbox-group v-if="candidates.length" v-model="enableSel" class="en-list">
        <el-checkbox v-for="p in candidates" :key="pkey(p)" :value="pkey(p)">
          <span class="mono">{{ pkey(p) }}</span>
          <span class="sub">{{ who(p).name || '—' }}</span>
          <el-tooltip v-if="risky?.[p.port]" :show-after="HOVER_DELAY" :content="risky[p.port]" placement="top">
            <el-tag size="small" type="warning" class="ml">不宜对外</el-tag>
          </el-tooltip>
        </el-checkbox>
      </el-checkbox-group>
      <p v-else class="muted small">除了 SSH，现在没有别的端口对外开放。</p>
      <div class="en-sec">其他要放行的端口（可以不填）：</div>
      <el-input v-model="enableExtra" placeholder="如 51820/udp, 9000" />
      <p class="muted small">尚未启动的服务或需要预放行的端口（如 51820/udp、9000）可以在这里加上。Docker 映射的端口不经过防火墙，不受影响。</p>
      <p v-if="extraBad.length" class="bad-text">看不懂：{{ extraBad.join(' ') }}（写 9000、9000/tcp 或 53/udp）</p>
      <el-alert v-if="needDocker" type="warning" :closable="false" show-icon class="en-docker">
        <template #title>Docker 正在运行</template>
        firewalld 打开时会动 Docker 的网络规则，容器的端口映射可能失效，要重启 Docker 才能恢复。
        <div><el-checkbox v-model="enableDocker">打开后重启 Docker（所有容器会重启一次）</el-checkbox></div>
      </el-alert>
      <p class="muted small">安全保护：打开后 Ferry 马上用新的连接试一次 SSH；连不上的话，3 分钟后服务器会自动关掉防火墙，恢复原样。</p>
      <template #footer>
        <el-button @click="enableOpen = false">取消</el-button>
        <el-button type="primary" :disabled="extraBad.length > 0 || (needDocker && !enableDocker)" @click="doEnable">打开防火墙</el-button>
      </template>
    </el-dialog>

    <el-dialog v-if="fw" v-model="disableOpen" append-to-body :title="`关闭 ${target} 的防火墙（${fw.kind}）`" width="620px">
      <p>关闭后防火墙不再拦任何端口：服务器上对外监听的端口，其他机器都能连。</p>
      <div class="en-sec">现在被防火墙拦着、关闭后外部能连上的端口：</div>
      <div v-if="unblocked.length" class="en-list">
        <div v-for="p in unblocked" :key="pkey(p)">
          <span class="mono">{{ pkey(p) }}</span>
          <span class="sub">{{ who(p).name || '—' }}</span>
          <el-tag v-if="reach(p) === 'partial'" size="small" type="info" class="ml">现在只放行部分来源</el-tag>
          <el-tooltip v-if="risky?.[p.port]" :show-after="HOVER_DELAY" :content="risky[p.port]" placement="top">
            <el-tag size="small" type="warning" class="ml">不宜对外</el-tag>
          </el-tooltip>
        </div>
      </div>
      <p v-else class="muted small">没有：现在对外监听的端口防火墙都放行了，关闭后外部能连的端口和现在一样。</p>
      <ul class="dis-notes">
        <li>已经放行的端口照旧能连；只监听本机、只在内部网卡上的端口，外部照样连不上。</li>
        <li v-if="fw.kind === 'firewalld'">开机也不再启动。放行规则留在 firewalld 的配置里，以后点「打开防火墙」时照旧生效。</li>
        <li v-else>开机也不再启用。ufw 的规则留着，以后点「打开防火墙」时照旧生效。</li>
        <li v-if="guarded.length">
          Ferry 在 Docker 规则链里拦着的端口（<span class="mono">{{ guarded.map(pkey).join(' ') }}</span>）不受影响，仍然拦着外部。
        </li>
        <li>云服务器在云服务商那边还有安全组：安全组没放行的端口，外部仍然连不上。</li>
      </ul>
      <el-alert v-if="needDocker" type="warning" :closable="false" show-icon class="en-docker">
        <template #title>Docker 正在运行</template>
        关闭 firewalld 时可能清掉 Docker 的网络规则，容器的端口映射会失效，要重启 Docker 才能恢复。
        <div><el-checkbox v-model="disableDocker">关闭后重启 Docker（所有容器会重启一次）</el-checkbox></div>
      </el-alert>
      <template #footer>
        <el-button @click="disableOpen = false">取消</el-button>
        <el-button type="danger" :disabled="needDocker && !disableDocker" @click="doDisable">关闭防火墙</el-button>
      </template>
    </el-dialog>

    <el-dialog v-if="fw" v-model="installOpen" append-to-body :title="`在 ${target} 上安装防火墙`" width="680px">
      <el-alert v-if="blockingFw" type="warning" :closable="false" show-icon class="fw-conflict-alert">
        <template #title>
          服务器上已安装 {{ firewallKindLabel(blockingFw.kind) }}（{{ blockingFw.active ? '运行中' : '未启用' }}）
        </template>
        <div class="fw-conflict-body">
          <span>为避免多套防火墙规则冲突，安装其他类型前请先卸载当前防火墙。</span>
          <el-button
            v-if="blockingFw.uninstall"
            type="danger"
            size="small"
            plain
            :icon="Lock"
            @click="switchFromInstallToUninstall(blockingFw.kind)"
          >
            先卸载 {{ blockingFw.kind }}（需认证）
          </el-button>
          <span v-else-if="blockingFw.why" class="muted small">{{ blockingFw.why }}</span>
        </div>
      </el-alert>
      <div class="fw-dlg-head">
        <span>选择要安装的防火墙类型</span>
        <el-tag v-if="fw.pkgMgr" size="small" type="info" class="mono">包管理器：{{ fw.pkgMgr }}</el-tag>
      </div>
      <div class="fw-cards" role="radiogroup" aria-label="防火墙类型">
        <button
          v-for="opt in installOpts"
          :key="opt.kind"
          type="button"
          class="fw-card"
          :class="{ selected: installKind === opt.kind, disabled: isKindInstalled(opt.kind) }"
          :disabled="isKindInstalled(opt.kind)"
          role="radio"
          :aria-checked="installKind === opt.kind"
          @click="pickInstallKind(opt.kind)"
        >
          <div class="fw-card-top">
            <span class="fw-card-name mono">{{ opt.name }}</span>
            <span class="fw-card-tags">
              <el-tag v-if="isKindInstalled(opt.kind)" size="small" type="warning">已安装</el-tag>
              <el-tag v-else-if="opt.recommended" size="small" type="success">推荐</el-tag>
              <el-tag size="small" :type="opt.manageable ? 'primary' : 'info'">{{ opt.manageable ? '支持界面管理' : '仅查看状态' }}</el-tag>
            </span>
          </div>
          <div class="fw-card-tagline">{{ opt.tagline }}</div>
          <div class="fw-card-desc">{{ opt.desc }}</div>
          <div class="fw-card-foot mono">{{ opt.pkgHint }}</div>
          <div v-if="opt.note" class="fw-card-note">{{ opt.note }}</div>
        </button>
      </div>

      <div class="en-sec">软件包下载路线：</div>
      <el-radio-group v-model="installNetwork" size="small">
        <el-radio-button value="auto">自动（服务器连不上源时经本机）</el-radio-button>
        <el-radio-button value="server">服务器自己下载</el-radio-button>
        <el-radio-button value="local">经这台电脑下载</el-radio-button>
      </el-radio-group>

      <template v-if="selectedInstallOpt?.canEnable">
        <div class="fw-enable-opt">
          <el-checkbox v-model="installEnable">安装完成后立即打开防火墙</el-checkbox>
          <p v-if="!installEnable" class="muted small fw-sub-tip">
            默认仅安装软件包、不启用防火墙，不会拦截现有端口或影响 SSH 连接。安装完成后可随时点「打开防火墙」配置放行规则。
          </p>
        </div>
        <div v-if="installEnable" class="fw-enable-box">
          <div class="en-sec" style="margin-top: 0">一定放行（SSH，Ferry 用它连服务器）：<span class="mono">{{ sshList }}</span></div>
          <div class="en-sec">现在对外开放的端口，勾上的继续放行：</div>
          <el-checkbox-group v-if="candidates.length" v-model="installSel" class="en-list">
            <el-checkbox v-for="p in candidates" :key="pkey(p)" :value="pkey(p)">
              <span class="mono">{{ pkey(p) }}</span>
              <span class="sub">{{ who(p).name || '—' }}</span>
              <el-tooltip v-if="risky?.[p.port]" :show-after="HOVER_DELAY" :content="risky[p.port]" placement="top">
                <el-tag size="small" type="warning" class="ml">不宜对外</el-tag>
              </el-tooltip>
            </el-checkbox>
          </el-checkbox-group>
          <p v-else class="muted small">除了 SSH，现在没有别的端口对外开放。</p>
          <div class="en-sec">其他要放行的端口（可以不填）：</div>
          <el-input v-model="installExtra" placeholder="如 51820/udp, 9000" />
          <p v-if="installExtraBad.length" class="bad-text">看不懂：{{ installExtraBad.join(' ') }}（写 9000、9000/tcp 或 53/udp）</p>
          <el-alert v-if="installNeedDocker" type="warning" :closable="false" show-icon class="en-docker">
            <template #title>Docker 正在运行</template>
            firewalld 打开时会动 Docker 的网络规则，容器的端口映射可能失效，要重启 Docker 才能恢复。
            <div><el-checkbox v-model="installDocker">打开后重启 Docker（所有容器会重启一次）</el-checkbox></div>
          </el-alert>
          <p class="muted small" style="margin: 8px 0 0">安全保护：打开后 Ferry 马上用新的连接试一次 SSH；连不上的话，3 分钟后服务器会自动关掉防火墙，恢复原样。</p>
        </div>
      </template>
      <p v-else class="muted small fw-sub-tip" style="margin-top: 12px">
        安装 {{ installKind }} 后默认保持未启用状态，避免未审核规则意外阻断 SSH；安装完成后请在终端配置规则并按需启用。
      </p>

      <template #footer>
        <el-button @click="installOpen = false">取消</el-button>
        <el-button type="primary" :disabled="!canSubmitInstall" @click="doInstall">
          {{ installEnable && selectedInstallOpt?.canEnable ? `安装并打开 ${installKind}` : `安装 ${installKind}` }}
        </el-button>
      </template>
    </el-dialog>

    <el-dialog
      v-if="fw"
      v-model="uninstallOpen"
      append-to-body
      :title="`卸载 ${target} 的防火墙`"
      width="620px"
      :close-on-click-modal="!uninstallAuthenticating"
      :close-on-press-escape="!uninstallAuthenticating"
      :before-close="(done: () => void) => { if (!uninstallAuthenticating) { closeUninstall(); done() } }"
      @closed="!uninstallOpen && closeUninstall()"
    >
      <div v-if="uninstallable.length > 1" class="fw-uninstall-pick">
        <div class="en-sec" style="margin-top: 0">选择要卸载的防火墙：</div>
        <el-radio-group v-model="uninstallKind">
          <el-radio v-for="item in uninstallable" :key="item.kind" :value="item.kind">
            <span class="mono">{{ firewallKindLabel(item.kind) }}</span>
            <el-tag size="small" :type="item.active ? 'success' : 'info'" class="ml">{{ item.active ? '运行中' : '未启用' }}</el-tag>
          </el-radio>
        </el-radio-group>
      </div>
      <div v-else-if="selectedUninstallItem" class="fw-uninstall-target">
        <span>目标防火墙：<b class="mono">{{ firewallKindLabel(selectedUninstallItem.kind) }}</b></span>
        <el-tag size="small" :type="selectedUninstallItem.active ? 'success' : 'info'" class="ml">{{ selectedUninstallItem.active ? '运行中' : '未启用' }}</el-tag>
      </div>

      <el-alert type="warning" :closable="false" show-icon class="en-docker">
        <template #title>卸载防火墙属于高危操作，需要实时身份认证</template>
        <template v-if="selectedUninstallItem?.active">
          卸载前会先停止并禁用防火墙服务，随后从系统中移除软件包；所有对外监听的端口将不再受此防火墙保护。
        </template>
        <template v-else>
          将从系统中移除 {{ uninstallKind }} 软件包；卸载前会自动检查依赖，避免误删其他服务。
        </template>
      </el-alert>

      <template v-if="selectedUninstallItem?.active">
        <div class="en-sec">现在被防火墙拦着、卸载后外部能连上的端口：</div>
        <div v-if="unblocked.length" class="en-list">
          <div v-for="p in unblocked" :key="pkey(p)">
            <span class="mono">{{ pkey(p) }}</span>
            <span class="sub">{{ who(p).name || '—' }}</span>
            <el-tag v-if="reach(p) === 'partial'" size="small" type="info" class="ml">现在只放行部分来源</el-tag>
            <el-tooltip v-if="risky?.[p.port]" :show-after="HOVER_DELAY" :content="risky[p.port]" placement="top">
              <el-tag size="small" type="warning" class="ml">不宜对外</el-tag>
            </el-tooltip>
          </div>
        </div>
        <el-alert v-else-if="unknownPorts.length || fw.uncertain" type="warning" :closable="false" show-icon class="en-docker">
          当前有 {{ unknownPorts.length }} 个对外监听端口无法静态确定拦截状态；卸载并清空规则后，这些端口将全部对外可连，请确认风险或云安全组已做好隔离。
        </el-alert>
        <p v-else class="muted small">没有：现在对外监听的端口防火墙都放行了。</p>
      </template>

      <el-alert v-if="uninstallNeedDocker" type="warning" :closable="false" show-icon class="en-docker">
        <template #title>Docker 正在运行</template>
        卸载运行中的 {{ uninstallKind }} 时可能清掉 Docker 的网络规则，容器的端口映射会失效，要重启 Docker 才能恢复。
        <div><el-checkbox v-model="uninstallDocker">卸载后重启 Docker（所有容器会重启一次）</el-checkbox></div>
      </el-alert>

      <div v-if="uninstallCanFlush" class="fw-purge-row">
        <el-checkbox v-model="uninstallFlushRules">
          同时清空当前内核过滤规则（将 INPUT 默认策略恢复为 ACCEPT，不动 Docker / NAT 链；不勾选则 Debian/Ubuntu 卸载后规则可能仍在内核中生效）
        </el-checkbox>
      </div>
      <div class="fw-purge-row">
        <el-checkbox v-model="uninstallPurge">同时清除防火墙配置文件（原有放行规则和自定义配置将一并删除，不可恢复）</el-checkbox>
      </div>

      <div class="fw-auth-box">
        <div class="fw-auth-head">
          <span class="fw-auth-title">
            <el-icon><Lock /></el-icon>
            <span>卸载身份认证</span>
            <el-tag size="small" type="warning" effect="plain">{{ uninstallAuthMeta.badge }}</el-tag>
          </span>
          <el-button v-if="fw.uninstallAuth?.canPasswordFallback" link type="primary" size="small" :disabled="uninstallAuthenticating" @click="toggleUninstallAuthFallback">
            {{ uninstallUsePassword ? '切回一次性认证码' : '改用 SSH 密码认证' }}
          </el-button>
        </div>
        <p class="muted small fw-auth-desc">{{ uninstallAuthMeta.description }}</p>

        <template v-if="uninstallAuthMeta.isChallenge">
          <div class="fw-challenge-row">
            <span class="muted small">服务端一次性认证码：</span>
            <span v-if="uninstallChallengeLoading" class="muted small">正在获取…</span>
            <span v-else-if="uninstallChallenge" class="fw-challenge-code mono">{{ uninstallChallenge.code }}</span>
            <span v-else class="bad-text">{{ uninstallChallengeError || '未获取到认证码' }}</span>
            <el-button link type="primary" size="small" :disabled="uninstallChallengeLoading || uninstallAuthenticating" @click="fetchUninstallChallenge()">
              重新获取
            </el-button>
          </div>
          <el-input
            v-model="uninstallSecret"
            class="mono"
            :placeholder="uninstallAuthMeta.placeholder"
            :disabled="uninstallAuthenticating || !uninstallChallenge"
            autocomplete="off"
            @keyup.enter="doUninstall"
          />
        </template>
        <template v-else>
          <el-input
            v-model="uninstallSecret"
            type="password"
            show-password
            :placeholder="uninstallAuthMeta.placeholder"
            :disabled="uninstallAuthenticating"
            autocomplete="off"
            @keyup.enter="doUninstall"
          />
        </template>

        <div v-if="needProductionConfirm" class="fw-prod-confirm">
          <div class="small">此目标标记为<b>生产服务器</b>，请输入 <span class="mono">{{ uninstallKind }}</span> 以二次确认：</div>
          <el-input v-model="uninstallConfirmText" class="mono" :placeholder="`输入 ${uninstallKind}`" :disabled="uninstallAuthenticating" @keyup.enter="doUninstall" />
        </div>

        <el-alert v-if="uninstallAuthError" type="error" :title="uninstallAuthError" :closable="false" show-icon class="fw-auth-err" />
      </div>

      <template #footer>
        <el-button :disabled="uninstallAuthenticating" @click="closeUninstall">取消</el-button>
        <el-button type="danger" :loading="uninstallAuthenticating" :disabled="!canSubmitUninstall" @click="doUninstall">
          {{ uninstallAuthenticating ? '正在认证…' : `认证并卸载 ${uninstallKind}` }}
        </el-button>
      </template>
    </el-dialog>

    <el-dialog v-model="remapOpen" append-to-body :title="remap ? `把容器 ${remap.container} 的 ${remap.port} 改成只映射到本机` : ''" width="600px" @closed="!remapOpen && (remap = null)">
      <template v-if="remap">
        <p>
          现在是 <span class="mono">{{ remapSpec.from }}</span>，监听所有地址，其他机器都能连。改成
          <span class="mono">{{ remapSpec.to }}</span> 后只有服务器本机能连（本机的程序、nginx 转发照常能用），也就不需要拦截规则。端口映射要重建容器才能改。
        </p>
        <template v-if="remap.manager === '1Panel'">
          <p><b>这是 1Panel 装的应用</b>，请在 1Panel 里改：打开「应用商店 → 已安装」，找到这个应用，在它的参数里取消「端口外部访问」，保存后 1Panel 会重建容器。</p>
          <p class="muted small">不同版本的 1Panel 位置可能不一样。不要直接改 1Panel 生成的 compose 文件，1Panel 下次操作时会覆盖掉。</p>
        </template>
        <template v-else-if="remap.manager === 'compose'">
          <p>
            <b>这是 docker compose 起的</b>（服务 <span class="mono">{{ remap.composeService }}</span>）。打开
            <span class="mono">{{ remap.composeFile || '它的 compose 文件' }}</span>，在这个服务的 <span class="mono">ports</span> 里改：
          </p>
          <pre class="mono snippet">services:
  {{ remap.composeService || '服务名' }}:
    ports:
      - "{{ remapSpec.to }}"   # 原来是 "{{ remapSpec.from }}"</pre>
          <p class="muted small">如果那里写的是变量（如 <span class="mono">${PORT}:3306</span>），就在前面加上 <span class="mono">127.0.0.1:</span>。改好后在服务器上执行（只重建这个服务）：</p>
          <div v-if="composeCmd" class="cmd">
            <span class="mono">{{ composeCmd }}</span>
            <el-button :icon="CopyDocument" link @click="copy(composeCmd)">复制</el-button>
          </div>
        </template>
        <template v-else>
          <p><b>这个容器是直接用 docker run 建的</b>（或认不出来源）。重建时把参数</p>
          <pre class="mono snippet">-p {{ remapSpec.from }}   改成   -p {{ remapSpec.to }}</pre>
          <p class="muted small">Ferry 不替你重建：要照搬原来的数据卷、环境变量、网络、重启策略，漏一项就可能丢数据或起不来。不方便重建的话，用「关闭」在 Docker 的规则链里拦外部访问就行。</p>
        </template>
        <p v-if="remap.guard" class="muted small">改好以后，Ferry 拦这个端口的规则就用不着了，可以点「放行」去掉。</p>
      </template>
      <template #footer>
        <el-button v-if="remap && canClose(remap)" @click="setPort(remap, 'close'); remapOpen = false">先用「关闭」拦住</el-button>
        <el-button type="primary" @click="remapOpen = false">知道了</el-button>
      </template>
    </el-dialog>

    <el-dialog v-if="fw" v-model="addPortOpen" append-to-body :title="`在 ${target} 上放行端口（${fw.kind}）`" width="540px">
      <div class="en-sec" style="margin-top: 0">端口或端口范围：</div>
      <div class="add-port-row">
        <el-input v-model="addPortSpec" class="mono" placeholder="如 8080 或 8000-8100" @keyup.enter="doAddPort" />
        <el-radio-group v-model="addPortProto">
          <el-radio-button value="tcp">TCP</el-radio-button>
          <el-radio-button value="udp">UDP</el-radio-button>
        </el-radio-group>
      </div>
      <p v-if="addPortSpec.trim() && !addPortSpecCheck.ok" class="bad-text">{{ addPortSpecCheck.error }}</p>

      <div class="en-sec">允许访问的来源：</div>
      <el-radio-group v-model="addPortScope">
        <el-radio value="all">所有地址（全部来源）</el-radio>
        <el-radio value="source">仅限指定 IP / 网段</el-radio>
      </el-radio-group>
      <div v-if="addPortScope === 'source'" class="add-src-box">
        <el-input v-model="addPortSource" class="mono" placeholder="如 10.0.0.0/8 或 192.168.1.5" @keyup.enter="doAddPort" />
        <p v-if="addPortSource.trim() && !addPortSourceCheck.ok" class="bad-text">{{ addPortSourceCheck.error }}</p>
        <p v-else class="muted small">仅允许该 IP 或 CIDR 网段访问，其他外部地址仍会被拦截（适合数据库、中间件或内部管理端口）。</p>
      </div>

      <p class="muted small" style="margin-top: 12px">
        <template v-if="fw.kind === 'firewalld'">将写入 firewalld 区域 {{ fw.zone }} 的运行时和永久配置。</template>
        <template v-else-if="fw.kind === 'ufw'">将写入 ufw 规则，立即并永久生效。</template>
        <template v-else-if="fw.kind === 'iptables'">将通过 iptables 的 FERRY-INPUT 链放行；{{ fw.persistHint || '若有持久化服务将自动保存' }}。</template>
      </p>
      <template #footer>
        <el-button @click="addPortOpen = false">取消</el-button>
        <el-button type="primary" :disabled="!canSubmitAddPort" @click="doAddPort">确认放行</el-button>
      </template>
    </el-dialog>

    <el-dialog v-if="fw" v-model="rawRulesOpen" append-to-body :title="`${target} 防火墙原始规则（${fwName}）`" width="740px">
      <div v-if="fw.persistHint || fw.zones?.length" class="raw-meta">
        <span v-if="fw.persistHint" class="muted small">{{ fw.persistHint }}</span>
        <span v-if="fw.zones?.length" class="muted small">活跃区域：{{ fw.zones.join(' · ') }}</span>
      </div>
      <pre class="mono raw-rules-pre">{{ fw.rawRules }}</pre>
      <template #footer>
        <el-button :icon="CopyDocument" @click="copy(fw.rawRules ?? '')">复制规则</el-button>
        <el-button type="primary" @click="rawRulesOpen = false">关闭</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
/* 点刷新时内容变淡（工具栏不变），读完恢复 */
.pp.refreshing > :not(.fw-line) {
  opacity: 0.4;
  transition: opacity 0.2s;
}
.pp {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.pp-loading {
  background: var(--el-bg-color);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: var(--ferry-card-radius);
  padding: 14px 16px;
}
.pp-err :deep(.el-alert__content) {
  width: 100%;
}
.err {
  white-space: pre-wrap;
  margin: 4px 0 0;
}
.trust-btn {
  margin-top: 8px;
}
.spacer {
  flex: 1;
}
.small {
  font-size: 12px;
}
.ml {
  margin-left: 6px;
}
.fw-line {
  display: flex;
  min-height: 32px;
  padding: 3px;
  margin: -3px;
  position: sticky;
  top: -3px;
  z-index: 2;
  background: var(--el-bg-color-page);
  font-size: 13px;
}
.fw-line > .toolbar-scroll {
  display: flex;
  align-items: center;
  flex-wrap: nowrap;
  flex: 1;
  min-width: 0;
  gap: 10px;
  white-space: nowrap;
  overflow-x: auto;
  overflow-y: hidden;
}
.fw-line > .toolbar-scroll > * { flex-shrink: 0; }
.fw-line > .toolbar-scroll > .port-search { flex: 0 1 320px; min-width: 120px; }
.fw-line > .toolbar-scroll > .spacer { flex-shrink: 1; min-width: 0; }
.fw-line .el-button + .el-button { margin-left: 0; }
.fw-notes { display: flex; flex-direction: column; gap: 6px; font-size: 13px; }
.fw-notice-row {
  display: flex;
  align-items: center;
  justify-content: flex-start;
  flex-wrap: wrap;
  gap: 8px 14px;
  padding: 8px 12px;
  border-radius: var(--ferry-card-radius);
  border: 1px solid var(--el-color-warning-light-7);
  background: var(--el-color-warning-light-9);
}
.fw-conflict-alert {
  margin-bottom: 12px;
}
.fw-conflict-body {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px 12px;
  margin-top: 4px;
}
.fw-notice-actions {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
}
.fw-dlg-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 10px;
  font-weight: 500;
}
.fw-cards {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
}
.fw-card {
  display: flex;
  flex-direction: column;
  gap: 4px;
  text-align: left;
  padding: 10px 12px;
  border-radius: 10px;
  border: 1px solid var(--el-border-color-light);
  background: var(--el-fill-color-blank);
  color: var(--el-text-color-primary);
  cursor: pointer;
  transition: border-color 0.15s, background-color 0.15s, box-shadow 0.15s;
}
.fw-card:hover:not(:disabled) {
  border-color: var(--el-color-primary-light-5);
  background: var(--el-fill-color-lighter);
}
.fw-card.selected {
  border-color: var(--el-color-primary);
  background: var(--el-color-primary-light-9);
  box-shadow: 0 0 0 1px var(--el-color-primary) inset;
}
.fw-card.disabled {
  opacity: 0.6;
  cursor: not-allowed;
}
.fw-card-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
}
.fw-card-name {
  font-size: 14px;
  font-weight: 600;
}
.fw-card-tags {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-wrap: wrap;
}
.fw-card-tagline {
  font-size: 12px;
  font-weight: 500;
  color: var(--el-text-color-regular);
}
.fw-card-desc {
  font-size: 12px;
  line-height: 1.5;
  color: var(--el-text-color-secondary);
}
.fw-card-foot {
  margin-top: auto;
  padding-top: 4px;
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
}
.fw-card-note {
  font-size: 11.5px;
  color: var(--el-color-warning-dark-2);
}
.fw-enable-opt {
  margin-top: 12px;
}
.fw-sub-tip {
  margin: 4px 0 0;
  line-height: 1.5;
}
.fw-enable-box {
  margin-top: 8px;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-lighter);
}
.fw-uninstall-pick,
.fw-uninstall-target {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 8px;
}
.fw-uninstall-pick {
  flex-direction: column;
  align-items: flex-start;
}
.fw-purge-row {
  margin: 10px 0;
}
.fw-auth-box {
  margin-top: 12px;
  padding: 12px 14px;
  border-radius: 10px;
  border: 1px solid var(--el-color-danger-light-7);
  background: var(--el-fill-color-lighter);
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.fw-auth-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}
.fw-auth-title {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-weight: 600;
  font-size: 13.5px;
}
.fw-auth-desc {
  margin: 0;
  line-height: 1.5;
}
.fw-challenge-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.fw-challenge-code {
  padding: 3px 10px;
  border-radius: 6px;
  background: var(--el-bg-color);
  border: 1px dashed var(--el-color-primary);
  font-size: 16px;
  font-weight: 700;
  letter-spacing: 0.18em;
  color: var(--el-color-primary);
  user-select: all;
}
.fw-prod-confirm {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: 4px;
}
.fw-auth-err {
  margin-top: 2px;
}
@media (max-width: 640px) {
  .fw-cards {
    grid-template-columns: 1fr;
  }
}
@container workspace (max-width: 700px) { .hint-sg { display: none; } }
.fw-name {
  flex: 0 1 auto;
  min-width: 60px;
  max-width: 220px;
  overflow: hidden;
  text-overflow: ellipsis;
  font-weight: 500;
  cursor: default;
}
.fw-why {
  color: var(--el-color-warning-dark-2);
}
.hint-sg {
  border-bottom: 1px dashed var(--el-border-color);
  cursor: default;
}
.fw-state,
.reach {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 1px 8px;
  border-radius: 10px;
  font-size: 12px;
  white-space: nowrap;
}
.dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
}
.fw-state.on,
.reach.blocked,
.reach.guarded {
  background: var(--el-color-success-light-9);
  color: var(--el-color-success-dark-2);
}
.reach.internal {
  background: var(--el-fill-color);
  color: var(--el-text-color-secondary);
}
.en-sec {
  margin: 12px 0 6px;
  font-weight: 500;
}
.en-list {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  max-height: 220px;
  overflow-y: auto;
}
.en-docker {
  margin: 10px 0;
}
.dis-notes {
  margin: 12px 0 0;
  padding-left: 18px;
  font-size: 13px;
  line-height: 1.7;
  color: var(--el-text-color-regular);
}
.bad-text {
  color: var(--el-color-danger);
  font-size: 12px;
}
.fw-state.off,
.reach.open,
.reach.docker {
  background: var(--el-color-warning-light-9);
  color: var(--el-color-warning-dark-2);
}
.reach.partial {
  background: var(--el-color-primary-light-9);
  color: var(--el-color-primary);
}
.reach.local,
.reach.idle,
.reach.unknown {
  background: var(--el-fill-color);
  color: var(--el-text-color-secondary);
}
.port-num {
  font-weight: 600;
}
.proto {
  font-size: 12px;
}
.name {
  font-weight: 500;
}
.sub {
  margin-left: 6px;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.rule {
  margin-top: 2px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.src-list {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
  margin-top: 4px;
}
.src-tag {
  max-width: 100%;
}
.add-port-row {
  display: flex;
  align-items: center;
  gap: 10px;
}
.add-src-box {
  margin-top: 8px;
}
.raw-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 16px;
  margin-bottom: 8px;
}
.raw-rules-pre {
  margin: 0;
  padding: 12px 14px;
  max-height: 420px;
  overflow: auto;
  border-radius: 8px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-lighter);
  font-size: 12px;
  line-height: 1.55;
  white-space: pre-wrap;
  word-break: break-all;
}
.snippet {
  margin: 6px 0 10px;
  padding: 8px 10px;
  background: var(--el-fill-color-light);
  border-radius: 4px;
  white-space: pre;
  overflow-x: auto;
}
.cmd {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 10px;
  background: var(--el-fill-color-light);
  border-radius: 4px;
}
.probe.ok {
  color: var(--el-color-success);
}
.probe.bad {
  color: var(--el-color-danger);
}
.table-box {
  /* 固定操作列的层级只在表格内生效，滚动时不能盖过吸顶工具栏。 */
  isolation: isolate;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: var(--ferry-card-radius);
  overflow: hidden;
  background: var(--el-bg-color);
}
.table-box :deep(.el-table th.el-table__cell) {
  background: var(--el-fill-color-lighter);
  font-weight: 500;
  font-size: 12.5px;
}
.table-box :deep(.el-table__inner-wrapper::before) {
  display: none;
}
.table-box :deep(.row-focus td.el-table__cell) {
  background: var(--el-color-primary-light-9);
  transition: background 0.3s;
}
</style>
