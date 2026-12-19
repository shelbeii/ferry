// 新建项目向导的纯逻辑：表单构造、默认值联动、校验（与 Go 端 config/load.go 和 render.go 对齐）以及生成 scaffold.Spec。
import type { Detected, NginxSite } from './ferry'

export type AppType = 'java' | 'binary' | 'static' | 'python' | 'node' | 'dotnet' | 'docker' | 'compose'
/** 前端运行方式：与 AddAppDialog 对齐的 4 种模式。 */
export type StaticServeMode = 'standalone' | 'installed' | 'site' | 'files'

export interface AppForm {
  id: string
  include: boolean
  name: string
  type: AppType
  lastType: AppType
  kind: string
  notes: string[]
  workdir: string
  command: string
  /** 构建环境变量（一行一个 KEY=值，如 GOOS=linux / GOARCH=amd64） */
  buildEnvText: string
  artifact: string
  /** 附带文件：本机路径（相对项目目录）→ 放到服务器上叫什么（空 = 同名） */
  files: { from: string; to: string; exec: boolean }[]
  /** 识别到的、看着像配置的文件（还没加进附带文件的才显示） */
  configFiles: string[]
  root: string
  sharedBuild: boolean
  buildGroup: string
  groupCommand: string
  module: string
  unit: string
  java: string
  jvmArgs: string
  args: string
  port?: number
  needJava?: number
  javaSource: 'ferry' | 'server'
  runtimeJava: number
  more: boolean
  health: 'tcp' | 'http' | 'none'
  healthUrl: string
  fileLogs: boolean
  link: string
  reload: string
  serve: StaticServeMode
  domains: string
  httpsDomains: string
  proxies: { path: string; to: string }[]
  spa: boolean
  exec: string
  svcEnv: string
  exclude: string
  registry: string
  dockerBuild: string
  dockerfile: string
  dockerImage: string
  dockerTransfer: '' | 'save' | 'registry'
  dockerPorts: string
  dockerVolumes: string
  composeFiles: string
  composeProject: string
}

export interface ProbeCheck {
  level: 'ok' | 'warn' | 'error'
  text: string
  /** create-user / goarch / dotnet-rid */
  fix?: string
}

export interface ProbeNginxInstance {
  name: string
  title?: string
  version?: string
  unit: string
  readyPort: number
  hosting?: { system?: boolean; sites: string }
}

export interface ProbeResult {
  os: string
  arch: string
  kernel: string
  priv: 'root' | 'sudo' | 'none'
  memMB: number
  freeMB: number
  javas: { path: string; version: string; major: number }[] | null
  nginx: string
  nginxInstances?: ProbeNginxInstance[] | null
  sites?: NginxSite[] | null
  docker?: string
  compose?: string
  python?: string
  node?: string
  runAsOK: boolean
  checks: ProbeCheck[]
}

import type { SELinuxStatus } from './ferry'

export interface Preflight {
  os: string
  arch: string
  systemd: number
  selinux?: string
  selinuxInfo?: SELinuxStatus
  rootFreeMB: number
  problems: string[] | null
  warnings: string[] | null
  fixable?: string[] | null
}

export interface CreateResult {
  path: string
  content: string
  exists: boolean
  problems?: string[]
  warnings?: string[]
  localWarning?: string
}

export interface TargetForm {
  environment: '' | 'production' | 'other'
  id: string
  /** 独立的 probe prepare 会话标识（写入 temp/probe-<session>.yaml，避免多台服务器并发覆盖） */
  probeSession: string
  probePath: string
  name: string
  host: string
  port: number
  user: string
  sudo: boolean
  sudoAuth: 'nopasswd' | 'password'
  auth: 'key' | 'password'
  /** 写入共享 ferry.yaml 的私钥路径 */
  identityFile: string
  /** 仅写入本机设置（local.json）的私钥路径（如来自已有连接数据目录的私钥） */
  localIdentityFile: string
  root: string
  rootTouched: boolean
  runAs: string
  runAsTouched: boolean
  arch: '' | 'amd64' | 'arm64'
  ferryDir: string
  connection: string
  nginxInstance: string
  /** serve === 'site' 时，每个前端应用在这台服务器上选择的已有站点目录（key = app.id） */
  siteDirs: Record<string, string>
  /** javaSource === 'server' 时，每个 Java 应用在这台服务器上选择的 JDK 路径（key = app.id） */
  javaPaths: Record<string, string>
  more: boolean
  probing: boolean
  probe?: ProbeResult
  probeError: string
  probedKey: string
  creatingUser: boolean
  checking: boolean
  preflight?: Preflight
  preflightError: string
}

export interface RuntimeNeeds {
  needDocker: boolean
  needCompose: boolean
  needPython: boolean
  needNode: boolean
  nodePM: string
}

export const isDirApp = (t: AppType) => t === 'python' || t === 'node' || t === 'dotnet'
export const isContainerApp = (t: AppType) => t === 'docker' || t === 'compose'

export const defaultExec: Record<string, string> = {
  python: '${running}/.venv/bin/uvicorn\nmain:app\n--host\n127.0.0.1\n--port\n8000',
  node: 'node\n${running}/dist/main.js',
  dotnet: '${running}/MyApp',
}

export const defaultPort: Record<string, number> = { python: 8000, node: 3000, dotnet: 5000 }
export const defaultWebPort = 8081

export const reProject = /^[a-z0-9][a-z0-9._-]*$/
export const reName = /^[A-Za-z0-9][A-Za-z0-9._-]*$/
export const reUser = /^[a-z_][a-z0-9_-]*\$?$/
export const reUnit = /^[A-Za-z0-9:_.@-]+\.service$/
export const reComposeProject = /^[a-z0-9][a-z0-9_-]*$/
export const reHttpsDomain = /^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$/
export const reStaticDomain = /^[A-Za-z0-9_.*-]+$/
export const reEnvLine = /^[A-Za-z_][A-Za-z0-9_]*=/

/** 版本目录里归 Ferry 用的名字（与 proto.CheckExtraFile 对齐） */
export const reservedTop = ['logs', 'www', '.ferry', 'release.json', 'unit.service', 'nginx.conf', '.failed', '.libs-seeded', '.logruns', '.ferry-secrets.env']
/** 容器应用版本目录保留文件名（与 proto.CheckContainerExtraFile 对齐） */
export const containerReservedTop = ['.ferry-image.env', '.ferry-compose.yaml', '.ferry-compose.env', '.ferry-compose-runtime.env']

const systemRootTops = new Set(['/bin', '/boot', '/dev', '/etc', '/lib', '/lib64', '/proc', '/sbin', '/sys', '/usr'])
const allowedVolumeOpts = new Set([
  'ro', 'rw', 'z', 'Z', 'cached', 'delegated', 'consistent', 'nocopy',
  'rprivate', 'private', 'rshared', 'shared', 'rslave', 'slave',
])
const reDockerVolumeName = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/
const reExecAllowedBare = /^[A-Za-z0-9._+-]+$/

export const lines = (s: string): string[] =>
  s
    .split(/\r?\n/)
    .map((x) => x.trim())
    .filter(Boolean)

export const baseName = (p: string): string => p.replace(/[\\/]+$/, '').split(/[\\/]/).pop() ?? ''

export const fileTo = (f: { from: string; to: string }): string => f.to.trim().replace(/\/+$/, '') || baseName(f.from.trim())

export function splitDomains(s?: string): string[] {
  return (s ?? '').split(/[\s,，]+/).map((x) => x.trim()).filter(Boolean)
}

export function formatEnvLines(env?: Record<string, string>): string {
  if (!env) return ''
  return Object.entries(env)
    .filter(([k]) => k.trim())
    .map(([k, v]) => `${k}=${v}`)
    .join('\n')
}

export function parseEnvLines(text: string): { map: Record<string, string>; invalidLine?: string } {
  const map: Record<string, string> = {}
  for (const raw of text.split(/\r?\n/)) {
    const l = raw.trim()
    if (!l) continue
    if (!reEnvLine.test(l)) return { map, invalidLine: l }
    const i = l.indexOf('=')
    map[l.slice(0, i)] = l.slice(i + 1)
  }
  return { map }
}

/** 根据项目名生成合法的 Linux 非 root 运行用户名（匹配 reUser 且 <= 32 字符）。 */
export function sanitizeRunAs(project: string): string {
  let s = project
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, '-')
    .replace(/^-+|-+$/g, '')
  if (!s || s === 'root') return 'app'
  if (!/^[a-z_]/.test(s)) s = `app-${s}`
  if (s.length > 32) s = s.slice(0, 32).replace(/-+$/, '')
  if (!s || s === 'root' || !reUser.test(s)) return 'app'
  return s
}

/** 项目目录里的路径写成相对项目目录的（用 /）；仅在 Windows（大小写不敏感）时忽略大小写比较。 */
export function projectRel(p: string, rootDir: string, caseInsensitive: boolean): string {
  const norm = (s: string) => s.replace(/\\/g, '/').replace(/\/+$/, '')
  const root = norm(rootDir)
  const full = norm(p)
  if (!root) return full
  const prefix = root + '/'
  if (caseInsensitive ? full.toLowerCase().startsWith(prefix.toLowerCase()) : full.startsWith(prefix)) {
    return full.slice(prefix.length)
  }
  return full
}

/** 判断已有连接里的私钥路径是否属于 Ferry 数据目录里的相对私钥（应存进本机设置而非共享 ferry.yaml）。 */
export function isConnectionDataKey(identityFile: string): boolean {
  const id = identityFile.trim()
  return !!id && !/^([A-Za-z]:[\\/]|[\\/]|~)/.test(id)
}

export function resolveConnectionDataKey(identityFile: string, connFilePath: string): string {
  const dir = connFilePath.replace(/[\\/][^\\/]*$/, '').replace(/\\/g, '/')
  return dir ? `${dir}/${identityFile.trim().replace(/\\/g, '/')}` : identityFile.trim()
}

/** 检查服务器目录路径（与 internal/config/load.go:checkRoot 对齐）。 */
export function checkServerPath(p: string, label = '路径'): string {
  const s = p.trim()
  if (!s.startsWith('/')) return `${label}必须是绝对路径（以 / 开头）`
  const clean = s.replace(/\/+$/, '')
  const parts = clean.replace(/^\/+/, '').split('/')
  if (parts.length < 2 || parts.some((seg) => !seg)) return `${label}「${s}」太浅或格式不对，至少两级目录（如 /opt/myapp）`
  if (parts.some((seg) => seg === '.' || seg === '..')) return `${label}「${s}」不能包含 . 或 ..`
  if (systemRootTops.has('/' + parts[0])) {
    if (!(parts[0] === 'usr' && parts.length >= 3 && (parts[1] === 'local' || parts[1] === 'share'))) {
      return `${label}「${s}」在系统目录下，不能用作部署目录`
    }
  }
  return ''
}

export function validateDockerPort(raw: string): { error?: string; hostPort?: number; hostIP?: string } {
  const s = raw.trim()
  if (!s || /[\s\x00]/.test(s)) return { error: `端口映射「${raw}」不能包含空白字符` }
  let base = s
  const slash = s.indexOf('/')
  if (slash >= 0) {
    base = s.slice(0, slash)
    const proto = s.slice(slash + 1).toLowerCase()
    if (proto !== 'tcp' && proto !== 'udp') return { error: `端口映射「${raw}」的协议只能是 tcp 或 udp` }
  }
  let hostIP = '127.0.0.1'
  let hp = ''
  let cp = ''
  if (base.startsWith('[')) {
    const end = base.indexOf(']')
    if (end < 0 || base[end + 1] !== ':') return { error: `端口映射「${raw}」的 IPv6 地址格式无效` }
    hostIP = base.slice(0, end + 1)
    const rest = base.slice(end + 2).split(':')
    if (rest.length !== 2) return { error: `端口映射「${raw}」要写成 地址:宿主机端口:容器端口` }
    ;[hp, cp] = rest
  } else {
    const parts = base.split(':')
    if (parts.length === 2) {
      ;[hp, cp] = parts
    } else if (parts.length === 3) {
      ;[hostIP, hp, cp] = parts
      if (!hostIP) hostIP = '127.0.0.1'
    } else {
      return { error: `端口映射「${raw}」要写成 宿主机端口:容器端口 或 地址:宿主机端口:容器端口` }
    }
  }
  for (const [val, label] of [[hp, '宿主机端口'], [cp, '容器端口']] as const) {
    if (!val) return { error: `端口映射「${raw}」缺少${label}` }
    if (val.includes('-')) return { error: `端口映射「${raw}」不支持端口范围，请逐条写具体端口` }
    if (!val.includes('${')) {
      const n = Number(val)
      if (!Number.isInteger(n) || n < 1 || n > 65535) return { error: `端口映射「${raw}」的${label}「${val}」无效（须为 1～65535）` }
    }
  }
  const hostNum = !hp.includes('${') ? Number(hp) : undefined
  return { hostPort: hostNum, hostIP }
}

export function extractDockerHostPorts(portsText: string): number[] {
  const out: number[] = []
  const seen = new Set<number>()
  for (const line of lines(portsText)) {
    const r = validateDockerPort(line)
    if (!r.error && r.hostPort && !seen.has(r.hostPort)) {
      seen.add(r.hostPort)
      out.push(r.hostPort)
    }
  }
  return out
}

export function validateDockerVolume(raw: string): string {
  const s = raw.trim()
  if (!s || /[\r\n\x00]/.test(s)) return `挂载卷「${raw}」无效`
  const parts = s.split(':')
  if (parts.length < 2 || parts.length > 3) return `挂载卷「${raw}」要写成 宿主机路径或卷名:容器路径[:ro|rw]`
  const [src, dst, opts] = parts
  if (!src || !dst) return `挂载卷「${raw}」的来源和容器路径都不能为空`
  if (src.includes('\\') || dst.includes('\\')) return `挂载卷「${raw}」请使用 / 分隔路径`
  if (src.split('/').includes('..') || dst.split('/').includes('..')) return `挂载卷「${raw}」不能包含 ..`
  if (src === '.ferry-secrets.env' || src.includes('/.ferry-secrets.env')) return `挂载卷「${raw}」不能直接挂载 Ferry 密钥文件`
  if (!dst.startsWith('/') && !dst.includes('${')) return `挂载卷「${raw}」的容器路径「${dst}」必须是绝对路径`
  const validSrc =
    src.startsWith('/') ||
    src === '${data}' || src.startsWith('${data}/') ||
    src === '${shared}' || src.startsWith('${shared}/') ||
    src === '${running}' || src.startsWith('${running}/') ||
    reDockerVolumeName.test(src)
  if (!validSrc) return `挂载卷「${raw}」的来源「${src}」应为绝对路径、\${data}、\${running} 或命名卷`
  if (opts) {
    for (const o of opts.split(',')) {
      if (!allowedVolumeOpts.has(o)) return `挂载卷「${raw}」不支持选项「${o}」`
    }
  }
  return ''
}

export function usesPort(a: AppForm): boolean {
  return a.type !== 'static' || a.serve === 'standalone' || a.serve === 'installed'
}

/** 哪些应用需要目标提供非 root 的 runAs（与 config/load.go:RequiresTargetRunAs + nginxconf.go 对齐）。 */
export function needsTargetRunAs(apps: AppForm[]): boolean {
  return apps.some(
    (a) =>
      a.include &&
      ((a.type !== 'static' && !isContainerApp(a.type)) ||
        (a.type === 'static' && a.serve === 'standalone') ||
        (isContainerApp(a.type) && splitDomains(a.httpsDomains).length > 0)),
  )
}

export function needsInstalledNginx(apps: AppForm[]): boolean {
  return apps.some((a) => a.include && a.type === 'static' && a.serve === 'installed')
}

export function siteStaticApps(apps: AppForm[]): AppForm[] {
  return apps.filter((a) => a.include && a.type === 'static' && a.serve === 'site')
}

export function serverJavaApps(apps: AppForm[]): AppForm[] {
  return apps.filter((a) => a.include && a.type === 'java' && a.javaSource === 'server')
}

/** 前端的下一个空闲端口：从 8081 起，跳过其他应用与 Docker 映射已占用的端口。 */
export function nextWebPort(apps: AppForm[], self?: AppForm): number {
  const used = new Set<number>()
  for (const a of apps) {
    if (a === self) continue
    if (usesPort(a) && a.port) used.add(a.port)
    if (a.type === 'docker') for (const hp of extractDockerHostPorts(a.dockerPorts)) used.add(hp)
  }
  let p = defaultWebPort
  while (used.has(p)) p++
  return p
}

export function appFormFromDetected(s: Detected['apps'][number], id: string): AppForm {
  return {
    id,
    include: true,
    name: s.name,
    type: s.type,
    lastType: s.type,
    kind: s.ai ? `AI 识别 · ${s.kind}` : s.kind,
    notes: [...(s.ai ? [`AI 识别的，可能看错：请核对构建命令、产物路径和端口。${s.reason ? '判断依据：' + s.reason : ''}`] : []), ...(s.notes ?? [])],
    workdir: s.workdir,
    command: s.command,
    buildEnvText: formatEnvLines(s.env),
    artifact: s.artifact,
    files: [],
    configFiles: s.configFiles ?? [],
    root: '',
    sharedBuild: !!s.buildGroup,
    buildGroup: s.buildGroup ?? '',
    groupCommand: s.groupCommand ?? '',
    module: s.module ?? '',
    unit: '',
    java: '/usr/bin/java',
    jvmArgs: s.type === 'java' ? '-Xms256m\n-Xmx512m' : '',
    args: '',
    port: s.type === 'static' ? undefined : s.port || undefined,
    needJava: s.java || undefined,
    javaSource: 'ferry',
    runtimeJava: s.java && s.java > 8 ? s.java : 17,
    more: false,
    health: s.port ? 'tcp' : 'none',
    healthUrl: s.port ? `http://127.0.0.1:${s.port}/` : '',
    fileLogs: s.type === 'java',
    link: '',
    reload: '',
    // 默认使用 Ferry 独立运行的 Nginx：空白服务器与离线环境均可零阻塞创建并直接部署
    serve: 'standalone',
    domains: '',
    httpsDomains: '',
    proxies: Object.entries(s.proxy ?? {}).map(([path, to]) => ({ path, to })),
    spa: true,
    exec: (s.exec ?? []).join('\n'),
    svcEnv: formatEnvLines(s.serviceEnv),
    exclude: (s.exclude ?? []).join('\n'),
    registry: '',
    dockerBuild: s.dockerBuild ?? '',
    dockerfile: s.dockerfile ?? '',
    dockerImage: s.dockerImage ?? '',
    dockerTransfer: '',
    dockerPorts: (s.dockerPorts ?? []).join('\n'),
    dockerVolumes: '',
    composeFiles: (s.composeFiles ?? []).join('\n'),
    composeProject: '',
  }
}

export function createManualApp(type: AppType, existing: AppForm[], id: string): AppForm {
  const base = type === 'static' ? 'web' : type === 'compose' ? 'stack' : 'app'
  const usedNames = new Set(existing.map((a) => a.name.toLowerCase()))
  let name = base
  for (let i = 2; usedNames.has(name.toLowerCase()); i++) name = `${base}-${i}`
  const a: AppForm = {
    id,
    include: true,
    name,
    type,
    lastType: type,
    kind: '手动添加',
    notes: [],
    workdir: '.',
    command: '',
    buildEnvText: '',
    artifact: type === 'static' ? 'dist' : type === 'java' ? 'target/app.jar' : type === 'dotnet' ? 'build/publish' : isDirApp(type) ? '.' : isContainerApp(type) ? '' : 'build/app',
    files: [],
    configFiles: [],
    root: '',
    sharedBuild: false,
    buildGroup: '',
    groupCommand: '',
    module: '',
    unit: '',
    java: '/usr/bin/java',
    jvmArgs: type === 'java' ? '-Xms256m\n-Xmx512m' : '',
    args: '',
    port: undefined,
    needJava: undefined,
    javaSource: 'ferry',
    runtimeJava: 17,
    more: false,
    health: 'none',
    healthUrl: '',
    fileLogs: type === 'java',
    link: '',
    reload: '',
    serve: 'standalone',
    domains: '',
    httpsDomains: '',
    proxies: [],
    spa: true,
    exec: defaultExec[type] ?? '',
    svcEnv: '',
    exclude: '',
    registry: '',
    dockerBuild: type === 'docker' ? '.' : '',
    dockerfile: '',
    dockerImage: '',
    dockerTransfer: '',
    dockerPorts: '',
    dockerVolumes: '',
    composeFiles: type === 'compose' ? 'compose.yaml' : '',
    composeProject: '',
  }
  if (type === 'dotnet') a.command = 'dotnet publish -c Release -r linux-x64 --self-contained true -o build/publish'
  if (isDirApp(type)) {
    a.port = defaultPort[type]
    a.health = 'tcp'
    a.healthUrl = `http://127.0.0.1:${a.port}/`
  }
  if (type === 'static') a.port = nextWebPort(existing)
  return a
}

export function applyTypeChange(a: AppForm, apps: AppForm[]): void {
  const prev = a.lastType
  a.lastType = a.type
  if (prev !== a.type) {
    // 清理上一种类型的残留状态，避免污染新类型生成的配置
    if (a.type !== 'java') {
      a.sharedBuild = false
      a.buildGroup = ''
      a.groupCommand = ''
      a.module = ''
    }
    if (prev === 'binary' && a.type !== 'binary') {
      const parsed = parseEnvLines(a.buildEnvText)
      const keys = Object.keys(parsed.map)
      if (keys.length > 0 && keys.every((k) => k === 'CGO_ENABLED' || k === 'GOOS' || k === 'GOARCH')) {
        a.buildEnvText = ''
      }
    }
    a.notes = []
  }
  if (a.type === 'static') {
    if (/\.jar$/i.test(a.artifact) || a.artifact.startsWith('build/')) a.artifact = 'dist'
    a.serve = 'standalone'
    a.port = nextWebPort(apps, a)
  } else if (a.type === 'docker') {
    if (prev === 'static') a.port = undefined
    if (!a.dockerBuild.trim() && !a.dockerImage.trim()) a.dockerBuild = a.workdir || '.'
    if (a.port && !a.dockerPorts.trim()) a.dockerPorts = `127.0.0.1:${a.port}:${a.port}`
  } else if (a.type === 'compose') {
    if (prev === 'static') a.port = undefined
    if (!a.composeFiles.trim()) a.composeFiles = 'compose.yaml'
  } else {
    if (prev === 'static') a.port = undefined
    if (a.type === 'java' && !/\.jar$/i.test(a.artifact)) a.artifact = 'target/app.jar'
    if (a.type === 'binary' && (/\.jar$/i.test(a.artifact) || /(^|\/)dist$/.test(a.artifact))) a.artifact = 'build/app'
    if (isDirApp(a.type) && (/\.jar$/i.test(a.artifact) || a.artifact.startsWith('build/app'))) a.artifact = a.type === 'dotnet' ? 'build/publish' : '.'
    if (isDirApp(a.type) && !a.exec.trim()) a.exec = defaultExec[a.type]
    if (isDirApp(a.type) && !a.port) a.port = defaultPort[a.type]
  }
  a.jvmArgs = a.type === 'java' ? a.jvmArgs || '-Xms256m\n-Xmx512m' : ''
  a.fileLogs = a.type === 'java'
  applyPortChange(a)
}

/** 改端口时仅精确替换端口参数/地址/PORT 变量，不误伤 TIMEOUT=80 或 IP 段。 */
export function applyPortChange(a: AppForm, old?: number): void {
  if (a.type === 'static') return
  if (old && a.port && old !== a.port) {
    if (isDirApp(a.type)) {
      const oldStr = String(old)
      const newStr = String(a.port)
      a.exec = a.exec
        .replace(new RegExp(`((?:--port|-p)(?:=|\\s+|\\r?\\n))${oldStr}(?=\\s|$)`, 'g'), `$1${newStr}`)
        .replace(new RegExp(`(:)${oldStr}(?=/|\\s|$)`, 'g'), `$1${newStr}`)
      a.svcEnv = a.svcEnv
        .replace(new RegExp(`(^|\\r?\\n)([A-Za-z0-9_]*PORT=)${oldStr}(?=\\r?\\n|$)`, 'g'), `$1$2${newStr}`)
        .replace(new RegExp(`(https?://[^\\s:]+:)${oldStr}(?=/|\\s|\\r?\\n|$)`, 'g'), `$1${newStr}`)
    } else if (a.type === 'docker') {
      const portLines = lines(a.dockerPorts)
      if (portLines.length === 1) {
        const m = new RegExp(`^((?:\\[[^\\]]+\\]|[^:]+):)?${old}:(\\d+)(\\/(?:tcp|udp))?$`).exec(portLines[0])
        if (m) a.dockerPorts = `${m[1] ?? ''}${a.port}:${m[2]}${m[3] ?? ''}`
      }
    }
  }
  if (a.port && a.health === 'none') a.health = 'tcp'
  if (!a.port && a.health === 'tcp') a.health = 'none'
  if (a.port && (!a.healthUrl || /^http:\/\/127\.0\.0\.1:\d*\/$/.test(a.healthUrl))) a.healthUrl = `http://127.0.0.1:${a.port}/`
}

export function detectRuntimeNeeds(apps: AppForm[]): RuntimeNeeds {
  let needDocker = false
  let needCompose = false
  let needPython = false
  let needNode = false
  let nodePM = ''
  for (const a of apps) {
    if (!a.include) continue
    if (a.type === 'docker') needDocker = true
    if (a.type === 'compose') {
      needDocker = true
      needCompose = true
    }
    if (a.type === 'python') needPython = true
    if (a.type === 'node') {
      needNode = true
      if (!nodePM) {
        const hint = `${a.command} ${a.notes.join(' ')}`.toLowerCase()
        if (hint.includes('pnpm')) nodePM = 'pnpm'
        else if (hint.includes('yarn')) nodePM = 'yarn'
        else if (hint.includes('bun')) nodePM = 'bun'
        else nodePM = 'npm'
      }
    }
  }
  return { needDocker, needCompose, needPython, needNode, nodePM }
}

export function collectProbePorts(apps: AppForm[]): { app: string; port: number }[] {
  const out: { app: string; port: number }[] = []
  const seen = new Set<string>()
  const push = (app: string, port: number) => {
    const k = `${app}:${port}`
    if (!seen.has(k)) {
      seen.add(k)
      out.push({ app, port })
    }
  }
  for (const a of apps) {
    if (!a.include) continue
    if (a.type === 'static') {
      if (a.serve === 'standalone' && a.port) push(a.name, a.port)
      continue
    }
    if (a.port) push(a.name, a.port)
    if (a.type === 'docker') {
      for (const hp of extractDockerHostPorts(a.dockerPorts)) push(a.name, hp)
    }
  }
  return out
}

export function siteLabel(s: NginxSite): string {
  const parts = [s.server]
  if (s.ports?.length) parts.push(s.ports.join('、') + ' 端口')
  if (s.names?.length) parts.push(s.names.join(' '))
  return parts.join(' · ')
}

export function probeTargetKey(t: TargetForm, needRunAs: boolean, ports: { app: string; port: number }[], rt: RuntimeNeeds): string {
  return JSON.stringify([
    t.name,
    t.host.trim(),
    t.port,
    t.user.trim() || 'root',
    t.auth,
    t.identityFile.trim(),
    t.localIdentityFile.trim(),
    t.sudo,
    t.sudoAuth,
    t.root.trim(),
    needRunAs ? t.runAs.trim() : '',
    t.ferryDir.trim(),
    ports,
    rt,
  ])
}

export function checkTargetWarnings(t: TargetForm, included: AppForm[], allTargets: TargetForm[]): ProbeCheck[] {
  const p = t.probe
  if (!p) return []
  const out = [...p.checks]
  const javas = p.javas ?? []
  const mixedArch = new Set(allTargets.map((x) => x.probe?.arch).filter((a) => a === 'amd64' || a === 'arm64')).size > 1

  for (const a of included) {
    if (a.type === 'java' && a.javaSource === 'server') {
      const selected = (t.javaPaths[a.id] || a.java).trim()
      const j = javas.find((x) => x.path === selected)
      const found = javas.length ? `找到的有：${javas.map((x) => `${x.path}（Java ${x.major || x.version}）`).join('、')}` : '服务器上没有找到 java'
      if (!j) out.push({ level: 'warn', text: `${a.name}：服务器上没有 ${selected || '(未填写)'}。${found}；也可以改用「由 Ferry 提供」的 JDK` })
      else if (a.needJava && j.major && j.major < a.needJava) out.push({ level: 'error', text: `${a.name} 需要 Java ${a.needJava}，${j.path} 是 Java ${j.major}。${found}` })
      else out.push({ level: 'ok', text: `${a.name}：${j.path} 是 Java ${j.major || j.version}` })
    }
    if (a.type === 'binary') {
      const env = parseEnvLines(a.buildEnvText).map
      const goarch = env.GOARCH
      if (goarch && (p.arch === 'amd64' || p.arch === 'arm64') && goarch !== p.arch) {
        out.push({
          level: 'warn',
          text: mixedArch
            ? `${a.name} 按 ${goarch} 编译，这台服务器是 ${p.arch}（多台服务器架构不同，创建后可在 ferry.yaml 使用 targets.<名>.arch 与 \${arch}）`
            : `${a.name} 按 ${goarch} 编译，服务器是 ${p.arch}`,
          fix: mixedArch ? undefined : 'goarch',
        })
      }
    }
    if (a.type === 'dotnet' && (p.arch === 'amd64' || p.arch === 'arm64')) {
      const wantRid = p.arch === 'arm64' ? 'linux-arm64' : 'linux-x64'
      const otherRid = p.arch === 'arm64' ? 'linux-x64' : 'linux-arm64'
      if (a.command.includes(otherRid)) {
        out.push({
          level: 'warn',
          text: mixedArch
            ? `${a.name} 构建参数包含 ${otherRid}，这台服务器是 ${p.arch}（多台服务器架构不同，请按需在创建后调整）`
            : `${a.name} 按 ${otherRid} 发布，服务器是 ${p.arch}（需要 ${wantRid}）`,
          fix: mixedArch ? undefined : 'dotnet-rid',
        })
      }
    }
  }
  return out
}

function normalizedUnitName(project: string, a: AppForm): string {
  const raw = a.unit.trim()
  if (!raw) return `${project}-${a.name.toLowerCase()}.service`
  return raw.endsWith('.service') ? raw : `${raw}.service`
}

/** 单应用校验：既用于 stepError，也用于在应用折叠头标出错误徽标。 */
export function validateApp(a: AppForm, project: string): string {
  if (!a.include) return ''
  const name = a.name.trim()
  if (!reName.test(name)) return `应用名「${a.name}」只能包含字母、数字和 . _ -，且以字母或数字开头`

  if (!isContainerApp(a.type) && !a.artifact.trim()) return `${name}：请填写或选择产物路径`
  if (!isContainerApp(a.type) && a.sharedBuild && a.buildGroup && !a.groupCommand.trim()) return `${name}：勾选共用构建时请填写共用构建命令`

  if (!isContainerApp(a.type)) {
    const buildEnv = parseEnvLines(a.buildEnvText)
    if (buildEnv.invalidLine) return `${name}：构建环境变量「${buildEnv.invalidLine}」须为 KEY=值`
  }

  if (a.type === 'docker') {
    if (!a.dockerBuild.trim() && !a.dockerImage.trim()) return `${name}：请填写 Dockerfile 构建目录或镜像名`
    if (a.dockerfile.trim() && !a.dockerBuild.trim()) return `${name}：填写了 Dockerfile，但没有填写构建目录`
    if (a.dockerTransfer === 'registry' && !a.dockerImage.trim()) return `${name}：选择经镜像仓库传输时必须填写镜像名`
    for (const p of lines(a.dockerPorts)) {
      const r = validateDockerPort(p)
      if (r.error) return `${name}：${r.error}`
    }
    for (const v of lines(a.dockerVolumes)) {
      const err = validateDockerVolume(v)
      if (err) return `${name}：${err}`
    }
  }

  if (a.type === 'compose') {
    const cfs = lines(a.composeFiles)
    if (!cfs.length) return `${name}：请填写 Compose 文件路径`
    for (const f of cfs) {
      if (f.includes('\\') || f.startsWith('/')) return `${name}：Compose 文件「${f}」请写相对项目目录的路径并用 / 分隔`
    }
    if (a.composeProject.trim() && !reComposeProject.test(a.composeProject.trim())) {
      return `${name}：Compose 项目名只能包含小写字母、数字和 _ -，且以小写字母或数字开头`
    }
  }

  if (isDirApp(a.type)) {
    const execArgs = lines(a.exec)
    if (!execArgs.length) return `${name}：请填写启动命令（一行一个参数）`
    const cmd0 = execArgs[0]
    if (cmd0.startsWith('./') || cmd0.startsWith('../') || cmd0.includes('\\')) {
      return `${name}：启动命令第一项「${cmd0}」不能用相对路径，请用 \${running}/... 或绝对路径（如 node、\${running}/.venv/bin/uvicorn）`
    }
    if (!cmd0.startsWith('/') && !cmd0.includes('${') && !reExecAllowedBare.test(cmd0)) {
      return `${name}：启动命令第一项「${cmd0}」无效，请填程序名、绝对路径或 \${running}/...`
    }
  }

  if (a.type !== 'static') {
    const svcEnv = parseEnvLines(a.svcEnv)
    if (svcEnv.invalidLine) return `${name}：运行环境变量「${svcEnv.invalidLine}」须为 KEY=值`
    if (a.type === 'docker' && Object.prototype.hasOwnProperty.call(svcEnv.map, 'FERRY_IMAGE')) {
      return `${name}：运行环境变量不能使用 Ferry 保留名 FERRY_IMAGE`
    }
  }

  if (a.type !== 'static' && !isDirApp(a.type)) {
    const tos = new Set<string>()
    const program = isContainerApp(a.type) ? '' : baseName(a.artifact)
    for (const f of a.files) {
      if (!f.from.trim()) continue
      const to = fileTo(f)
      const top = to.split('/')[0]
      if (!to || to.startsWith('/') || to.includes('\\') || to.split('/').some((x) => x === '' || x === '.' || x === '..')) {
        return `${name}：附带文件「${f.from}」放到的位置要写程序所在目录下的相对路径，如 config/application.yml`
      }
      if (program && top === program) return `${name}：附带文件「${to}」和程序文件同名`
      if (reservedTop.includes(top)) {
        return `${name}：附带文件不能放到「${to}」：${top === 'logs' ? 'logs 是程序运行日志的目录' : top + ' 是 Ferry 自己用的名字'}`
      }
      if (isContainerApp(a.type) && containerReservedTop.includes(top)) {
        return `${name}：附带文件不能放到「${to}」：${top} 是容器部署保留名`
      }
      for (const o of tos) {
        if (o === to || to.startsWith(o + '/') || o.startsWith(to + '/')) {
          return `${name}：附带文件「${to}」和「${o}」放到了同一个位置`
        }
      }
      tos.add(to)
    }
  }

  if (a.root.trim()) {
    const rootErr = checkServerPath(a.root, '单独部署目录')
    if (rootErr) return `${name}：${rootErr}`
  }

  if (a.unit.trim() && (a.type !== 'static' || a.serve === 'standalone')) {
    const u = normalizedUnitName(project, a)
    if (!reUnit.test(u)) return `${name}：单元名「${a.unit.trim()}」只能包含字母、数字和 : _ . @ -`
  }

  if (a.type === 'static') {
    if (a.serve === 'standalone' || a.serve === 'installed') {
      if (!a.port || a.port < 1 || a.port > 65535) return `${name}：请填写有效网站端口（1～65535）`
      const ds = splitDomains(a.domains)
      for (const d of ds) {
        if (!reStaticDomain.test(d)) return `${name}：站点域名「${d}」格式无效`
      }
      const proxyPaths = new Set<string>()
      for (const p of a.proxies) {
        if (!p.path.trim() && !p.to.trim()) continue
        const path = p.path.trim()
        const to = p.to.trim()
        if (!/^\/[A-Za-z0-9._~/-]*$/.test(path)) return `${name}：接口转发路径「${path}」要以 / 开头，如 /api/`
        if (!/^https?:\/\/[A-Za-z0-9.\-\[\]:]+(\/[A-Za-z0-9._~/-]*)?$/.test(to)) {
          return `${name}：接口转发后端「${to}」要写 http://地址:端口，如 http://127.0.0.1:8080`
        }
        if (proxyPaths.has(path)) return `${name}：接口转发路径「${path}」重复`
        proxyPaths.add(path)
      }
    } else if (a.serve === 'files') {
      if (a.link.trim()) {
        const linkErr = checkServerPath(a.link, 'nginx 链接')
        if (linkErr) return `${name}：${linkErr}`
      }
    }
    return ''
  }

  if (a.health === 'http' && !/^https?:\/\/\S+/.test(a.healthUrl.trim())) return `${name}：健康检查地址要以 http:// 或 https:// 开头`
  if (a.health === 'tcp' && (!a.port || a.port < 1 || a.port > 65535)) return `${name}：按端口检查健康时请填写端口`

  const httpsDs = splitDomains(a.httpsDomains)
  if (httpsDs.length > 0) {
    if (!a.port && a.health !== 'http') return `${name}：启用 HTTPS 时请填写后端端口或 HTTP 健康检查地址`
    for (const d of httpsDs) {
      const ld = d.toLowerCase()
      if (!reHttpsDomain.test(ld)) return `${name}：HTTPS 域名「${d}」不是有效域名（如 api.example.com）`
      if (ld.startsWith('*.')) return `${name}：通配符域名「${d}」需要 DNS 验证，请先创建后再配置 https.dns`
    }
  }

  return ''
}

export interface WizardValidationContext {
  aiRunning: boolean
  detected?: Detected
  dir: string
  project: string
  configPath: string
  configExists: boolean
  apps: AppForm[]
  targets: TargetForm[]
  isProbeStale: (t: TargetForm) => boolean
}

export function validateWizardStep(step: number, ctx: WizardValidationContext): { error: string; badAppId?: string; badTargetId?: string } {
  if (step === 0) {
    if (ctx.aiRunning) return { error: 'AI 正在识别，等它看完或点「停止」' }
    if (!ctx.detected) return { error: '先选择项目目录并识别' }
    if (ctx.dir.trim() !== ctx.detected.dir) return { error: '项目目录已修改，请先点「识别」重新扫描' }
    if (!reProject.test(ctx.project)) return { error: '项目名只能是小写字母、数字和 . _ -，且以字母或数字开头' }
    if (!/\.ya?ml$/i.test(ctx.configPath.trim())) return { error: '配置文件要以 .yaml 或 .yml 结尾' }
    if (ctx.configExists) return { error: '配置文件的位置已经有文件了：直接添加它，或换一个位置' }
    return { error: '' }
  }

  const included = ctx.apps.filter((a) => a.include)

  if (step === 1) {
    if (!included.length) return { error: '至少选择一个应用' }
    const names = new Set<string>()
    const units = new Map<string, string>()

    for (const a of included) {
      const appErr = validateApp(a, ctx.project)
      if (appErr) return { error: appErr, badAppId: a.id }
      const lower = a.name.trim().toLowerCase()
      if (names.has(lower)) return { error: `应用名「${a.name.trim()}」重复`, badAppId: a.id }
      names.add(lower)

      if (a.type !== 'static' || a.serve === 'standalone') {
        const u = normalizedUnitName(ctx.project, a)
        const other = units.get(u.toLowerCase())
        if (other) return { error: `${other} 和 ${a.name} 的 systemd 单元名都是 ${u}`, badAppId: a.id }
        units.set(u.toLowerCase(), a.name)
      }
    }

    // 端口冲突检测：
    // 1) 非静态服务（含 Docker 宿主机端口）与 Ferry 独立运行的静态站占用独占端口；
    // 2) 共用已安装 Nginx 的静态站之间，同端口且都写不同域名可共存，否则冲突；且不可与独占端口应用冲突。
    const exclusivePorts = new Map<number, string>()
    const sharedStaticPorts = new Map<number, { app: string; domains: string[] }[]>()

    const claimExclusive = (port: number, app: AppForm): { error: string; badAppId?: string } | null => {
      const other = exclusivePorts.get(port)
      if (other && other !== app.name) return { error: `${other} 和 ${app.name} 都用端口 ${port}：同一台服务器上要用不同的端口`, badAppId: app.id }
      const shared = sharedStaticPorts.get(port)
      if (shared?.length) return { error: `${shared[0].app} 和 ${app.name} 都用端口 ${port}：同一台服务器上要用不同的端口`, badAppId: app.id }
      exclusivePorts.set(port, app.name)
      return null
    }

    for (const a of included) {
      if (a.type === 'static') {
        if (a.serve === 'standalone' && a.port) {
          const conflict = claimExclusive(a.port, a)
          if (conflict) return conflict
        } else if (a.serve === 'installed' && a.port) {
          const ex = exclusivePorts.get(a.port)
          if (ex) return { error: `${ex} 和 ${a.name} 都用端口 ${a.port}：同一台服务器上要用不同的端口`, badAppId: a.id }
          const ds = splitDomains(a.domains).map((d) => d.toLowerCase())
          const list = sharedStaticPorts.get(a.port) ?? []
          for (const prev of list) {
            if (!ds.length || !prev.domains.length) {
              return { error: `${prev.app} 和 ${a.name} 都用端口 ${a.port}：同端口的多个站点请分别填写不同的域名`, badAppId: a.id }
            }
            const dup = ds.find((d) => prev.domains.includes(d))
            if (dup) {
              return { error: `${prev.app} 和 ${a.name} 在端口 ${a.port} 上配置了重复域名「${dup}」`, badAppId: a.id }
            }
          }
          list.push({ app: a.name, domains: ds })
          sharedStaticPorts.set(a.port, list)
        }
        continue
      }
      if (a.port) {
        const conflict = claimExclusive(a.port, a)
        if (conflict) return conflict
      }
      if (a.type === 'docker') {
        for (const hp of extractDockerHostPorts(a.dockerPorts)) {
          if (hp === a.port) continue
          const conflict = claimExclusive(hp, a)
          if (conflict) return conflict
        }
      }
    }

    return { error: '' }
  }

  if (step === 2) {
    if (!ctx.targets.length) return { error: '至少添加一台服务器' }
    const needRunAs = needsTargetRunAs(ctx.apps)
    const needNginx = needsInstalledNginx(ctx.apps)
    const siteApps = siteStaticApps(ctx.apps)
    const javaApps = serverJavaApps(ctx.apps)
    const names = new Set<string>()

    for (const t of ctx.targets) {
      if (!t.environment) return { error: '请明确选择服务器「' + t.name + '」的环境类型', badTargetId: t.id }
      const name = t.name.trim()
      if (!reName.test(name)) return { error: `服务器名称「${t.name}」只能包含字母、数字和 . _ -`, badTargetId: t.id }
      if (names.has(name.toLowerCase())) return { error: `服务器名称「${name}」重复`, badTargetId: t.id }
      names.add(name.toLowerCase())
      if (!t.host.trim()) return { error: `${name}：请填写服务器地址`, badTargetId: t.id }
      if (!t.port || t.port < 1 || t.port > 65535) return { error: `${name}：SSH 端口须为 1～65535`, badTargetId: t.id }
      const user = t.user.trim() || 'root'
      if (user !== 'root' && !t.sudo) {
        return { error: `${name}：登录用户 ${user} 不是 root，部署需要勾选「用 sudo 执行部署」`, badTargetId: t.id }
      }
      const rootErr = checkServerPath(t.root, '部署目录')
      if (rootErr) return { error: `${name}：${rootErr}`, badTargetId: t.id }
      if (t.ferryDir.trim()) {
        const fdErr = checkServerPath(t.ferryDir, 'Ferry 组件目录')
        if (fdErr) return { error: `${name}：${fdErr}`, badTargetId: t.id }
      }
      if (needRunAs) {
        const runAs = t.runAs.trim()
        if (!runAs || runAs === 'root' || !reUser.test(runAs)) {
          return { error: `${name}：运行用户须为非 root 的合法 Linux 用户名（小写字母或下划线开头）`, badTargetId: t.id }
        }
      }
      if (needNginx) {
        if (!t.probe || ctx.isProbeStale(t)) {
          return { error: `${name}：前端选了「使用已安装的 Nginx」，请先测试连接读取实例（或改为 Ferry 独立运行 Nginx）`, badTargetId: t.id }
        }
        if (!t.probe.nginxInstances?.some((n) => n.name === t.nginxInstance)) {
          return { error: `${name}：未选择可接入的 Nginx 实例，可改用「由 Ferry 独立运行 Nginx」或在软件页安装后重测`, badTargetId: t.id }
        }
      }
      if (siteApps.length > 0) {
        if (!t.probe || ctx.isProbeStale(t)) {
          return { error: `${name}：前端选了「替换已有站点文件」，请先测试连接扫描服务器上的站点`, badTargetId: t.id }
        }
        for (const a of siteApps) {
          const pickedDir = t.siteDirs[a.id] ?? ''
          const ok = t.probe.sites?.some((s) => !s.disabled && (s.dir || s.root) === pickedDir)
          if (!ok) return { error: `${name}：请为前端 ${a.name} 选择一个检测到的已有站点`, badTargetId: t.id }
        }
      }
      for (const a of javaApps) {
        const jp = (t.javaPaths[a.id] || a.java).trim()
        if (!jp.startsWith('/')) return { error: `${name}：请为 ${a.name} 填写或选择服务器上的 java 绝对路径`, badTargetId: t.id }
      }
    }
  }

  return { error: '' }
}

export interface BuildSpecOptions {
  projectDir: string
  project: string
  apps: AppForm[]
  targets: TargetForm[]
  pinnedKey: (t: TargetForm) => string
}

export function buildCreateSpec(opts: BuildSpecOptions) {
  const included = opts.apps.filter((a) => a.include)
  const needRunAs = needsTargetRunAs(opts.apps)
  const needNginx = needsInstalledNginx(opts.apps)
  const targetVars: Record<string, Record<string, string>> = Object.fromEntries(opts.targets.map((t) => [t.id, {}]))
  const usedVarKeys = new Set<string>(needNginx ? ['nginxInstance'] : [])

  function assignPerTargetVar(prefix: string, appName: string, values: Map<string, string>): string {
    const unique = [...new Set(opts.targets.map((t) => values.get(t.id) ?? ''))]
    if (unique.length === 1) return unique[0]
    const base = `${prefix}_${appName.replace(/[^A-Za-z0-9_]/g, '_')}`
    let key = base
    for (let i = 2; usedVarKeys.has(key); i++) key = `${base}_${i}`
    usedVarKeys.add(key)
    for (const t of opts.targets) {
      targetVars[t.id][key] = values.get(t.id) ?? ''
    }
    return '${' + key + '}'
  }

  const proxyMap = (a: AppForm): Record<string, string> => {
    const m: Record<string, string> = {}
    for (const p of a.proxies) if (p.path.trim() && p.to.trim()) m[p.path.trim()] = p.to.trim()
    return m
  }

  const appsSpec = included.map((a) => {
    let javaPath = ''
    if (a.type === 'java' && a.javaSource === 'server') {
      const vals = new Map(opts.targets.map((t) => [t.id, (t.javaPaths[a.id] || a.java).trim()]))
      javaPath = assignPerTargetVar('java', a.name, vals)
    }

    let siteDir = ''
    let siteHealthUrl = ''
    if (a.type === 'static' && a.serve === 'site') {
      const vals = new Map(opts.targets.map((t) => [t.id, (t.siteDirs[a.id] ?? '').trim()]))
      siteDir = assignPerTargetVar('siteDir', a.name, vals)
      const ports = opts.targets.map((t) => {
        const picked = t.siteDirs[a.id]
        const site = t.probe?.sites?.find((s) => (s.dir || s.root) === picked)
        return site && !site.ssl && !site.shared && site.ports?.length ? site.ports[0] : 0
      })
      if (ports.length > 0 && ports.every((p) => p > 0 && p === ports[0])) {
        siteHealthUrl = `http://127.0.0.1:${ports[0]}/`
      }
    }

    const staticHosted = a.type === 'static' && (a.serve === 'standalone' || a.serve === 'installed')
    return {
      name: a.name.trim(),
      type: a.type,
      workdir: a.workdir,
      command: a.command,
      env: isContainerApp(a.type) ? {} : parseEnvLines(a.buildEnvText).map,
      artifact: a.artifact,
      root: a.root.trim(),
      files: a.type === 'static' || isDirApp(a.type) ? [] : a.files.filter((f) => f.from.trim()).map((f) => ({ from: f.from.trim(), to: f.to.trim(), exec: f.exec })),
      sharedBuild: a.sharedBuild && !!a.buildGroup,
      buildGroup: a.buildGroup,
      groupCommand: a.groupCommand,
      module: a.module,
      unit: a.type !== 'static' || a.serve === 'standalone' ? a.unit.trim() : '',
      java: javaPath,
      runtimeJava: a.type === 'java' && a.javaSource === 'ferry' ? a.runtimeJava : 0,
      jvmArgs: a.type === 'java' ? lines(a.jvmArgs) : [],
      args: a.type === 'java' || a.type === 'binary' ? lines(a.args) : [],
      port: staticHosted ? a.port ?? 0 : a.type === 'static' ? 0 : a.port ?? 0,
      health: a.type === 'static' ? 'none' : a.health,
      healthUrl: a.healthUrl.trim(),
      fileLogs: a.type === 'java' && a.fileLogs,
      httpsDomains: a.type === 'static' ? [] : splitDomains(a.httpsDomains),
      link: a.type === 'static' && a.serve === 'files' ? a.link.trim() : '',
      reload: a.type === 'static' && a.serve === 'files' ? a.reload.trim() : '',
      siteDir,
      siteHealthUrl,
      proxy: staticHosted ? proxyMap(a) : {},
      noSpa: staticHosted && !a.spa,
      nginxInstance: a.type === 'static' && a.serve === 'installed' ? '${nginxInstance}' : '',
      domains: staticHosted ? splitDomains(a.domains) : [],
      exec: isDirApp(a.type) ? lines(a.exec) : [],
      exclude: isDirApp(a.type) ? lines(a.exclude) : [],
      serviceEnv: a.type === 'static' ? {} : parseEnvLines(a.svcEnv).map,
      registry: a.type === 'python' || a.type === 'node' ? a.registry.trim() : '',
      dockerBuild: a.type === 'docker' ? a.dockerBuild.trim() : '',
      dockerfile: a.type === 'docker' ? a.dockerfile.trim() : '',
      dockerImage: a.type === 'docker' ? a.dockerImage.trim() : '',
      dockerTransfer: isContainerApp(a.type) ? a.dockerTransfer : '',
      dockerPorts: a.type === 'docker' ? lines(a.dockerPorts) : [],
      dockerVolumes: a.type === 'docker' ? lines(a.dockerVolumes) : [],
      composeFiles: a.type === 'compose' ? lines(a.composeFiles) : [],
      composeProject: a.type === 'compose' ? a.composeProject.trim() : '',
    }
  })

  return {
    projectDir: opts.projectDir,
    project: opts.project,
    targets: opts.targets.map((t) => {
      const user = t.user.trim() || 'root'
      const useSudo = user !== 'root' && t.sudo
      const useLocalKey = t.auth !== 'password' && !t.identityFile.trim() && !!t.localIdentityFile.trim()
      return {
        name: t.name.trim(),
        production: t.environment === 'production',
        host: t.host.trim(),
        port: t.port,
        user,
        sudo: useSudo,
        sudoAuth: useSudo && t.sudoAuth === 'password' ? 'password' : '',
        auth: t.auth,
        identityFile: t.auth === 'password' || useLocalKey ? '' : t.identityFile.trim(),
        localIdentityFile: useLocalKey ? t.localIdentityFile.trim() : '',
        root: t.root.trim(),
        runAs: needRunAs ? t.runAs.trim() : '',
        arch: t.arch,
        ferryDir: t.ferryDir.trim(),
        hostKey: opts.pinnedKey(t),
        nginxInstance: needNginx ? t.nginxInstance : '',
        vars: Object.keys(targetVars[t.id]).length ? targetVars[t.id] : undefined,
      }
    }),
    apps: appsSpec,
  }
}
