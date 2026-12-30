// 调用内置的 ferry 命令行（Tauri sidecar）。--json 模式下每行一个 JSON，最后一行 kind=result。
import { spawnFerry } from './platform'
import { reactive } from 'vue'
import type { ThemeSetting } from './theme'
import type { AiStreamEffect } from './aiStreamEffect'

export interface FerryLine {
  kind: 'step' | 'info' | 'warn' | 'error' | 'event' | 'progress' | 'target-state' | 'confirm-required' | 'result' | string
  time?: string
  msg?: string
  level?: string
  code?: string
  app?: string
  target?: string
  phase?: string
  release?: string
  label?: string
  done?: number
  total?: number
  ok?: boolean
  data?: unknown
  error?: string
  errorDetail?: ErrorDetail
}

/** 结构化的错误信息：需要密码、密码被拒绝、未知主机…… */
export interface ErrorDetail {
  /** 非事务表批量保存失败时，前序成功语句数和失败语句的执行状态。 */
  completed?: number
  outcome?: 'not-applied' | 'applied' | 'unknown'
  kind: 'password-required' | 'password-rejected' | 'passphrase-required' | 'passphrase-rejected' | 'sudo-required' | 'sudo-rejected' | 'unknown-host' | 'key-missing' | string
  /** ID of the saved database connection that needs a password. */
  id?: string
  config?: string
  target?: string
  key?: string
  env?: string
  account?: string
  prompt?: string
  addr?: string
  fingerprint?: string
  jump?: string
  /** java-mismatch：哪个应用、需要的 / 现在的 Java 大版本 */
  app?: string
  need?: number
  have?: number
  /** busy-artifacts：本机正被程序占着的产物 */
  items?: BusyItem[]
  /** key-missing：私钥来自本机设置（不是 ferry.yaml） */
  local?: boolean
  /** files-exist：要传的文件在那边已经有了 */
  names?: string[]
  canSudo?: boolean
  /** blocked-dirs：运行用户 user 进不了的上级目录 */
  user?: string
  dirs?: string[]
  /** pkg-changes：从软件源要装的包，和会顺带改动的已装包（如「openssl-libs（升级）」） */
  packages?: string[]
  changes?: string[]
  /** selinux-blocked：操作被 SELinux 拦截时的结构化诊断与快捷修复方案 */
  selinux?: SELinuxBlock
  nativeProblem?: DbNativeProblem
}

export interface SELinuxStatus {
  runtime?: string
  config?: string
  configPath?: string
  lsmActive?: boolean
  mismatch?: boolean
  mismatchKind?: 'reboot-enforcing' | 'lsm-inactive-enforcing' | 'reboot-permissive' | 'reboot-disabled' | string
  hasSemanage?: boolean
  strictInit?: boolean
  os?: string
  backupPath?: string
  recentAvcs?: string[]
}

export interface SELinuxDirRule {
  path: string
  type: string
}

export interface SELinuxPortRule {
  port: number
  proto?: string
  type: string
}

export interface SELinuxFixSpec {
  execPaths?: string[]
  envPaths?: string[]
  fileDirs?: SELinuxDirRule[]
  ports?: SELinuxPortRule[]
  booleans?: string[]
  allowPkgChanges?: boolean
}

export interface SELinuxBlock {
  operation?: string
  subject?: string
  unit?: string
  dir?: string
  cause: 'exec-denied' | 'env-file-denied' | 'dir-denied' | 'port-denied' | 'missing-label' | 'runtime-avc' | string
  summary: string
  avcSamples?: string[]
  status: SELinuxStatus
  fix?: SELinuxFixSpec
  recommend?: 'permissive' | 'apply-fix' | 'sync-config' | string
}

export interface DbNativeProblem {
  code: string
  install?: ('mydumper' | 'mysql-shell' | 'postgresql-client')[]
  canEnableLocalInfile?: boolean
  canUseDumpStream?: boolean
  canCreateTargetDb?: boolean
}

/** 被本机程序占着的产物（Windows 锁住正在运行的 jar） */
export interface BusyItem {
  app: string
  path: string
  holders: { pid: number; name: string; cmd?: string }[]
}

/** 本机 JDK 库里的一个 JDK */
export interface JdkMeta {
  id: string
  java: number
  version: string
  arch: 'x64' | 'aarch64'
  vendor?: string
  sha256: string
  size: number
  source?: string
  added: string
  path?: string
}

export interface JdkList {
  dir: string
  source: string
  jdks: JdkMeta[]
  nginxDir: string
  nginxSource: string
  nginx: NginxMeta[]
}

/** 本机库里的一个 nginx（静态链接的单个程序） */
export interface NginxMeta {
  id: string
  version: string
  series: string
  arch: 'x86_64' | 'aarch64' | 'ppc64le'
  sha256: string
  size: number
  source?: string
}

export interface FerryResult<T> {
  ok: boolean
  data?: T
  error?: string
  detail?: ErrorDetail
}

export interface Running<T> {
  done: Promise<FerryResult<T>>
  kill: (mode?: 'report-failure', onDelivered?: () => void) => Promise<void>
  /** 取消请求是否已经送达后台进程（早于 kill() 的 5s 退出宽限生效） */
  wasCancelDelivered?: () => boolean
  /** 回答中途的提问（输出里 kind=ask 的行，如「先发的已上线，继续部署剩下的？」） */
  answer?: (yes: boolean) => void
}

/** 本次运行期间用户输入、但没有要求记住的密码（环境变量名 → 值），每次调用 ferry 都带上。 */
export const sessionEnv: Record<string, string> = {}
export const sessionCredentialKeys = reactive(new Set<string>())
/** 一次性凭据（例如 MFA / TOTP 动态验证码）：不进入 sessionCredentialKeys，仅在短期内随非纯本地调用发出后销毁。 */
const ONE_SHOT_TTL_MS = 30_000
const oneShotEnv: Record<string, { value: string; at: number }> = {}
let oneShotGen = 0
let oneShotBatchDepth = 0
let oneShotBatchHold = false
let oneShotBatchUsed = false

export function setSessionCredential(key: string, value: string) {
  if (!key) return
  delete oneShotEnv[key]
  sessionEnv[key] = value
  sessionCredentialKeys.add(key)
}

export function setOneShotCredential(key: string, value: string) {
  if (!key) return
  delete sessionEnv[key]
  sessionCredentialKeys.delete(key)
  oneShotGen++
  oneShotBatchUsed = false
  oneShotEnv[key] = { value, at: Date.now() }
}

export function clearSessionCredential(key: string) {
  if (!key) return
  delete sessionEnv[key]
  delete oneShotEnv[key]
  sessionCredentialKeys.delete(key)
}

/** 合并并发重试批次时共享同一批一次性 MFA 凭据（兼容同步与微任务异步续传如 db.ts:ask），微任务刷完后立即清除。 */
export function runWithOneShotBatch(fn: () => void) {
  oneShotBatchDepth++
  oneShotBatchHold = true
  const gen = oneShotGen
  try {
    fn()
  } finally {
    oneShotBatchDepth--
    if (oneShotBatchDepth === 0) {
      queueMicrotask(() => {
        queueMicrotask(() => {
          if (oneShotBatchDepth !== 0) return
          oneShotBatchHold = false
          if (oneShotBatchUsed && gen === oneShotGen) {
            oneShotBatchUsed = false
            for (const key of Object.keys(oneShotEnv)) delete oneShotEnv[key]
          }
        })
      })
    }
  }
}

const LOCAL_ONLY_COMMANDS = new Set([
  'task-history',
  'mcp-decide',
  'mcp-approvals',
  'mcp-log',
  'mcp-downloads',
  'mcp-tools',
  'mcp-sessions',
  'mcp-unblock',
  'settings',
  'local',
  'ai-history',
  'ai-secret',
  'ai-key',
  'ai-image',
  'ai-test',
  'dns-key',
  'version',
  'path',
  'datadir',
  'notify',
  'validate',
  'pool',
  'inspect',
  'connection',
  'ssh-config',
  'move-config',
  'detect',
  'create',
  'disconnect',
  'config-schema',
  'config-get',
  'config-edit',
])
const LOCAL_ONLY_SUBCOMMANDS: Record<string, Set<string>> = {
  db: new Set([
    // 注：'saved' 非远程 db 子命令，保留兼容 auditClosure.test.ts 历史用例；真实隧道规则命令在 forward.saved。
    'list', 'saved', 'history', 'save', 'remove', 'delete', 'close', 'danger',
    'cleanup-credentials', 'csv-preview', 'queries', 'query-load', 'query-save',
    'query-rename', 'query-delete', 'backups', 'backup-delete',
  ]),
  forward: new Set(['list', 'close', 'drain', 'reach', 'saved', 'save-account', 'forget-account']),
  update: new Set(['check']),
  secret: new Set(['list', 'show', 'delete', 'forget-session']),
  runtime: new Set(['list', 'import', 'remove', 'use']),
  software: new Set(['templates', 'template', 'latest', 'lib']),
  probe: new Set(['prepare']),
}
/** ferry secrets <target> <action> 中仅 push 连接服务器，其余动作均为纯本地操作。 */
const LOCAL_ONLY_SECRETS_ACTIONS = new Set(['', 'list', 'team', 'set', 'unset', 'keygen'])
const VALUE_FLAGS = new Set(['-c', '--config', '--dir', '--target'])

function positionalTokens(args: readonly string[]): [string, string, string] {
  const pos: string[] = []
  for (let i = 0; i < args.length && pos.length < 3; i++) {
    const a = args[i] ?? ''
    if (VALUE_FLAGS.has(a)) {
      i++
      continue
    }
    if (a.startsWith('-')) continue
    pos.push(a)
  }
  return [pos[0] ?? '', pos[1] ?? '', pos[2] ?? '']
}

export function isLocalOnlyCommand(args: readonly string[]): boolean {
  const [cmd, sub, action] = positionalTokens(args)
  if (!cmd) return false
  if (LOCAL_ONLY_COMMANDS.has(cmd)) return true
  if (cmd === 'secrets') return !!sub && LOCAL_ONLY_SECRETS_ACTIONS.has(action)
  const subs = LOCAL_ONLY_SUBCOMMANDS[cmd]
  if (subs && subs.has(sub)) return true
  return false
}

export function consumeRunEnv(args: readonly string[], extra: Record<string, string> = {}): Record<string, string> {
  const now = Date.now()
  for (const [key, entry] of Object.entries(oneShotEnv)) {
    if (now - entry.at > ONE_SHOT_TTL_MS) delete oneShotEnv[key]
  }
  if (isLocalOnlyCommand(args)) {
    return { ...sessionEnv, ...extra }
  }
  const merged: Record<string, string> = { ...sessionEnv }
  let hasOneShot = false
  for (const [key, entry] of Object.entries(oneShotEnv)) {
    merged[key] = entry.value
    hasOneShot = true
  }
  Object.assign(merged, extra)
  if (hasOneShot) {
    if (oneShotBatchHold || oneShotBatchDepth > 0) {
      oneShotBatchUsed = true
    } else {
      for (const key of Object.keys(oneShotEnv)) delete oneShotEnv[key]
    }
  }
  return merged
}

/** 运行 ferry <args> --json，逐行回调，返回最终结果。 */
export function ferry<T = unknown>(args: string[], onLine?: (l: FerryLine) => void, env: Record<string, string> = {}): Running<T> {
  let result: FerryResult<T> | undefined
  let exited = false
  let killed = false
  let killState: Promise<boolean> | undefined
  const stderr: string[] = []
  const proc = spawnFerry(
    [...args, '--json'],
    (raw) => {
      const line = raw.trim()
      if (!line) return
      let obj: FerryLine
      try {
        obj = JSON.parse(line)
      } catch {
        onLine?.({ kind: 'info', msg: line })
        return
      }
      if (obj.kind === 'result') result = { ok: !!obj.ok, data: obj.data as T, error: obj.error, detail: obj.errorDetail }
      onLine?.(obj)
    },
    (l) => l.trim() && stderr.push(l.trim()),
    consumeRunEnv(args, env),
  )
  const done = proc.done.then(async (code): Promise<FerryResult<T>> => {
    exited = true
    if (result) return result
    const wasKilled = killed || !!proc.wasCancelDelivered?.() || (killState ? await killState : false)
    return { ok: false, error: wasKilled ? '已取消' : stderr.join('\n') || `ferry 异常退出（退出码 ${code}）` }
  })
  return {
    done,
    wasCancelDelivered: () => killed || !!proc.wasCancelDelivered?.(),
    kill: async (mode, onDelivered) => {
      if (exited || result) return
      let err: unknown
      const p = (onDelivered ? proc.kill(mode, onDelivered) : proc.kill(mode)).then(
        (ok) => {
          const delivered = ok !== false
          if (delivered) killed = true
          return delivered
        },
        (e) => { err = e; return false },
      )
      killState = killState ? Promise.all([killState, p]).then(([a, b]) => a || b) : p
      if (!(await p) && err !== undefined) throw err
    },
    answer: (yes) => proc.post('input', { data: yes ? 'yes\n' : 'no\n' }),
  }
}

/** 一次性调用，直接拿结果；失败抛出 FerryError。 */
export async function call<T = unknown>(args: string[], env: Record<string, string> = {}): Promise<T> {
  const r = await ferry<T>(args, undefined, env).done
  if (!r.ok) throw new FerryError(r.error ?? '未知错误', r.detail, r.data)
  return r.data as T
}

/** 非 JSON 模式（日志）：原样逐行输出。 */
export function ferryRaw(args: string[], onLine: (line: string) => void): Running<void> {
  let exited = false
  let killed = false
  let killState: Promise<boolean> | undefined
  const stderr: string[] = []
  const proc = spawnFerry(args, onLine, (l) => l.trim() && stderr.push(l.trim()), consumeRunEnv(args))
  const done = proc.done.then(async (code): Promise<FerryResult<void>> => {
    exited = true
    const wasKilled = killed || !!proc.wasCancelDelivered?.() || (killState ? await killState : false)
    return code === 0 || wasKilled ? { ok: true } : { ok: false, error: stderr.join('\n') || `退出码 ${code}` }
  })
  return {
    done,
    wasCancelDelivered: () => killed || !!proc.wasCancelDelivered?.(),
    kill: async (mode, onDelivered) => {
      if (exited) return
      let err: unknown
      const p = (onDelivered ? proc.kill(mode, onDelivered) : proc.kill(mode)).then(
        (ok) => {
          const delivered = ok !== false
          if (delivered) killed = true
          return delivered
        },
        (e) => { err = e; return false },
      )
      killState = killState ? Promise.all([killState, p]).then(([a, b]) => a || b) : p
      if (!(await p) && err !== undefined) throw err
    },
  }
}

/** 一个打开着的服务器终端（ferry terminal）。 */
export interface TerminalProc {
  /** 结束（shell 退出、连接断开、关闭）；失败时带原因（需要密码、未知主机……） */
  done: Promise<FerryResult<{ exit: number }>>
  input: (data: string) => void
  /** xterm 的 onBinary：每个字符是一个字节 */
  inputBinary: (data: string) => void
  resize: (cols: number, rows: number) => void
  /** 显示不过来时暂停输出（服务器上的程序也跟着停下），显示完再继续 */
  flow: (pause: boolean) => void
  close: () => Promise<void>
}

/** 打开目标的交互式终端：连接过程（kind=step / info）与 terminal-open 由 onLine 告知，终端输出交给 onData。 */
export function openTerminal(
  config: string,
  target: string,
  size: { cols: number; rows: number },
  onLine: (l: FerryLine) => void,
  onData: (data: string) => void,
): TerminalProc {
  let result: FerryResult<{ exit: number }> | undefined
  let closed = false
  const stderr: string[] = []
  const proc = spawnFerry(
    ['terminal', target, '-c', config, '--cols', String(size.cols), '--rows', String(size.rows), '--json'],
    (raw) => {
      let obj: FerryLine
      try {
        obj = JSON.parse(raw)
      } catch {
        return
      }
      if (obj.kind === 'result') result = { ok: !!obj.ok, data: obj.data as { exit: number }, error: obj.error, detail: obj.errorDetail }
      else onLine(obj)
    },
    (l) => l.trim() && stderr.push(l.trim()),
    consumeRunEnv(['terminal', target]),
    onData,
  )
  return {
    done: proc.done.then((code) => result ?? { ok: closed, error: stderr.join('\n') || `ferry 异常退出（退出码 ${code}）` }),
    input: (data) => proc.post('input', { data }),
    inputBinary: (data) => proc.post('input', { b64: btoa(data) }),
    resize: (cols, rows) => proc.post('resize', { cols, rows }),
    flow: (pause) => proc.post('flow', { pause }),
    close: async () => {
      closed = true
      await proc.kill()
    },
  }
}

/** 「新建连接」保存的服务器（ferry connection list） */
export interface Connection {
  sudoAuth?: 'nopasswd' | 'password' | 'disabled'
  /** 在 connections.yaml 里的名字（命令、凭据、主机公钥核对用） */
  name: string
  /** 显示名 */
  title: string
  host: string
  port: number
  user: string
  auth: 'key' | 'password'
  identityFile: string
  hostKey: string
  jump?: string | { ref?: string; host?: string; port?: number; user?: string; auth?: string; identityFile?: string; hostKey?: string; proxy?: string }
  proxy?: string
}

export interface SSHConfigHost {
  alias: string
  hostName: string
  port: number
  user?: string
  identityFile?: string
  proxyJump?: string
  ignoredProxyCommand?: boolean
}

/** 服务器上目录里的一项（ferry files ls） */
export interface FileEntry {
  name: string
  size: number
  mode: string
  dir: boolean
  link?: boolean
  linkTarget?: string
  brokenLink?: boolean
  mtime: string
  uid?: number
  gid?: number
  owner?: string
  group?: string
}

export interface DirListing {
  path: string
  home: string
  entries: FileEntry[]
  /** 打开的是文件时，在所在目录中定位它。 */
  focus?: string
  identity?: string
  canSudo?: boolean
  login?: string
  runAs?: string
}

export interface FileAccess { identity: string; exists: boolean; read: boolean; write: boolean; execute: boolean; parentWrite?: boolean }

/** 按需统计的逻辑大小，目录内部符号链接不展开。 */
export interface RemoteFileSize { path: string; bytes: number; dir: boolean }

/** 只读文本或图片预览（ferry files preview）；文本 content 最多读取服务器文件的前 limit 字节。 */
export interface FilePreview {
  identity?: string
  path: string
  size: number
  content: string
  encoding: string
  truncated: boolean
  tail?: boolean
  limit: number
  unsupported?: string
  revision?: string
  bom: boolean
  lineEnding: 'LF' | 'CRLF' | 'CR'
  readOnly?: string
  backup?: boolean
  imageMime?: string
  imageData?: string
}

/** 远端文件搜索单条匹配（ferry files search） */
export interface FileSearchMatch {
  path: string
  dir?: boolean
  line?: number
  preview?: string
}

/** 远端文件搜索结果（ferry files search） */
export interface FileSearchResult {
  dir: string
  mode: 'name' | 'content'
  query: string
  matches: FileSearchMatch[]
  truncated?: boolean
  identity: string
}

export type TunnelKind = 'local' | 'reverse' | 'socks'

/** SSH 端口转发隧道信息（ferry forward list / open / reverse / socks） */
export interface ForwardInfo {
  id?: string
  kind?: TunnelKind
  local: number
  requestedLocalPort?: number
  remotePort?: number
  host?: string
  port?: number
  localAddr?: string
  container?: string
  vhost?: string
  presetId?: string
  persistent?: boolean
  target: string
  to: string
  server: string
  config: string
  since: string
  active: number
  draining?: boolean
  failure?: string
}

/** 本机保存的 SSH 隧道端口映射规则（ferry forward saved list / save / remove） */
export interface SavedTunnel {
  id: string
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
  createdAt?: string
  updatedAt?: string
}

export class FerryError extends Error {
  constructor(
    message: string,
    public detail?: ErrorDetail,
    public data?: unknown,
  ) {
    super(message)
  }

  /** 未核对过主机公钥（需要先 trust） */
  get unknownHost(): boolean {
    return this.detail?.kind === 'unknown-host' || this.message.includes('未知主机')
  }

  /** 指定的私钥不在这台电脑上，默认私钥也登录不了 */
  get keyMissing(): boolean {
    return this.detail?.kind === 'key-missing'
  }

  /** 需要（或重新输入）密码 / 私钥密码 */
  get needSecret(): boolean {
    return isSecretKind(this.detail?.kind)
  }
}

export function isSecretKind(kind?: string): boolean {
  return !!kind && /^(password|passphrase|sudo|mfa)-(required|rejected)$/.test(kind)
}

/** 与 ferry 的 secret.PasswordEnv 一致：FERRY_PASSWORD_<目标名大写，非字母数字换成 _> */
export function passwordEnv(target: string): string {
  return 'FERRY_PASSWORD_' + target.toUpperCase().replace(/[^A-Z0-9]/g, '_')
}

// ---------------------------------------------------------------- 数据类型（与 Go 端 JSON 一致）

export interface InspectTarget {
  sudoAuth?: 'nopasswd' | 'password' | 'disabled'
  name: string
  title?: string
  host: string
  port: number
  user: string
  sudo: boolean
  root: string
  /** 服务器上的 Ferry 公共运行环境目录 */
  runtimeDir: string
  runAs: string
  arch: string
  keepReleases: number
  confirm: boolean
  hostKey: string
  apps: string[]
  auth: 'key' | 'password'
  identityFile: string
  /** 单独设置了部署目录的应用 → 在这个目标上的实际目录 */
  appRoots?: Record<string, string>
  /** 生产服务器：AI 助手每个改动都要确认 */
  production?: boolean
  /** 允许 AI 助手改动（false = 只能查看） */
  aiChanges?: boolean
  /** 这台电脑的本机设置（登录方式、私钥）；没有 = 按 ferry.yaml */
  local?: LocalTarget | null
  /** 本机设置里只对这台服务器改了值的变量 */
  localVars?: string[]
  /** 指定的私钥在这台电脑上不存在 */
  keyMissing?: boolean
}

/** 一个目标的本机设置（只对这台电脑，不写进 ferry.yaml） */
export interface LocalTarget {
  auth?: 'key' | 'password'
  /** 私钥；auth 为 key 且没有私钥 = 用默认私钥、ssh-agent */
  identityFile?: string
  /** 本机覆盖 SSH 代理地址（socks5:// / http://） */
  proxy?: string
  /** 本机覆盖跳板机（目标名、user@host:port 或对象） */
  jump?: string | { ref?: string; host?: string; port?: number; user?: string; auth?: string; identityFile?: string; hostKey?: string; proxy?: string }
  /** 这台服务器上变量的值（只对这台） */
  vars?: Record<string, string>
}

/** 本机设置里的一个变量：shared 是不改时的值，local 是本机设置的值 */
export interface LocalVar {
  name: string
  shared: string
  local: string | null
  /** 用在这台电脑上（源码目录等），所有服务器共用 */
  localUse?: boolean
}

/** 这台电脑上缺的东西：私钥、构建目录 */
export interface MachineProblem {
  kind: 'key-missing' | 'workdir-missing' | string
  target?: string
  build?: string
  path: string
  /** 构建目录里用到的项目变量（可以在本机设置里改） */
  vars?: string[]
  msg: string
}

/** ferry local --json */
export interface LocalReport {
  file: string
  targets: {
    name: string
    title?: string
    auth: 'key' | 'password'
    identityFile: string
    keyPath: string
    keyMissing: boolean
    sharedAuth: 'key' | 'password'
    sharedIdentityFile: string
    local: LocalTarget | null
    /** 这台服务器的变量（本机设置里只对它的值） */
    vars: LocalVar[]
  }[]
  /** 所有服务器共用的变量 */
  vars: LocalVar[]
  problems: MachineProblem[]
}

export interface InspectApp {
  name: string
  type: 'java' | 'binary' | 'static' | 'python' | 'node' | 'dotnet' | 'docker' | 'compose'
  order: number
  artifact: string
  /** 应用自己的部署根目录（原样，可能含变量） */
  root?: string
  build?: string
  unit?: string
  hasSecrets?: boolean
  /** 部署时保留服务器上的（artifact.keep） */
  keep?: KeepItem[]
  /** docker / compose 容器信息 */
  image?: string
  dockerBuild?: string
  container?: string
  composeFiles?: string[]
  composeProject?: string
}

/** 部署时保留服务器上的一个文件或目录（不用包里的）；shared = 放在 data/ 下共用 */
export interface KeepItem {
  path: string
  shared?: boolean
}

/** 一项保留在服务器上、本机包里的情况，和这次部署会怎么做 */
export interface KeepItemReport extends KeepItem {
  /** 服务器上运行中的版本里：file | dir | link | many（通配符匹配到几个）| none */
  server: 'file' | 'dir' | 'link' | 'many' | 'none'
  matches?: number
  size?: number
  /** 共用目录（data/ 下）里已经有了 */
  data?: boolean
  package?: 'file' | 'dir' | 'none'
  /** 服务器上的文件和包里的不同：包里改的这次不会上线 */
  differs?: boolean
  note: string
}

/** 运行中的版本里的一个文件或目录（从服务器上选要保留的） */
export interface KeepEntry {
  name: string
  path: string
  dir?: boolean
  link?: boolean
  size?: number
}

export interface KeepReport {
  app: string
  type: string
  /** 服务器上运行中的版本；空 = 还没部署过 */
  release?: string
  items: KeepItemReport[] | null
  entries?: KeepEntry[] | null
  more?: boolean
}

export interface Inspect {
  project: string
  path: string
  dir: string
  targets: InspectTarget[]
  apps: InspectApp[]
  /** 值来自本机设置的变量 */
  localVars?: string[]
  /** 这台电脑上缺的东西 */
  problems?: MachineProblem[]
  /** 整份已合并配置的确定性摘要，用于审阅提交与后端防漂移校验 */
  reviewDigest?: string
  /** 部署到多台时怎么切换（ferry.yaml 的 rollout） */
  rollout?: { batch?: number; canary?: number; observeSec?: number; onFailure?: '' | 'stop' | 'rollback' | 'continue'; drain?: string }
}

export interface ReleaseMeta {
  id: string
  app: string
  sha256: string
  size: number
  commit?: string
  branch?: string
  dirty?: boolean
  builtAt?: string
  deployedAt?: string
  deployedBy?: string
  source?: string
  /** 附带文件放到版本目录里的位置 */
  files?: string[]
  /** 部署时保留了服务器上的（共用的带「（共用）」） */
  kept?: string[]
  /** 容器应用的镜像元数据 */
  docker?: {
    image?: string
    imageId?: string
    digest?: string
    anchorTag?: string
    transfer?: string
    services?: Record<string, { image?: string; imageId?: string; anchorTag?: string }>
  }
}

/** 正拿着部署锁的操作：谁、在做什么 */
export interface LockHolder {
  actor: string
  action: string
  apps?: string[]
  since: string
}

export interface AppStatus {
  https?: { domains: string[]; port: number; expires?: string; custom?: boolean; temporary?: boolean; active: boolean; problem?: string }
  name: string
  /** 现在有人在这台服务器上部署、回滚、启停 */
  busy?: LockHolder
  type: string
  unit?: string
  active?: string
  sub?: string
  pid?: number
  since?: string
  healthy?: boolean
  current?: ReleaseMeta
  releases: number
  problem?: string
  /** 正在监听的 TCP 地址，如 127.0.0.1:9201、*:8080 */
  listen?: string[]
  /** 配置里健康检查用的端口（没运行时显示） */
  port?: string
  /** 附加端口：服务还在监听的其他地址及其用途 */
  extra?: ExtraPort[]
  /** 静态站点：nginx 里 root / alias 指向它的 server */
  sites?: Site[]
  /** 静态站点没找到 nginx 站点时的原因 */
  serving?: string
  /** 开机自启（服务；不知道时没有） */
  autostart?: boolean
  /** 开机自启时开机后等多少秒再启动（service.autostartDelay） */
  bootDelaySec?: number
  /** 意外退出后的重启方式：on-failure / always / no；restartSec 等多久（systemd 的写法，如 5s） */
  restart?: string
  restartSec?: string
  /** 这次启动（部署、启动、重启）后自动重启过几次 */
  restarts?: number
  /** 在 Ferry 里手动停止的（开机也不会起来） */
  stopped?: boolean
  /** 定时任务（配置里写了 job）：定时器开没开、下次运行、上次结果 */
  job?: JobStatus
  /** docker / compose：容器名、镜像、子服务状态 */
  container?: string
  image?: string
  composeServices?: {
    service: string
    container?: string
    state: string
    health?: string
    exitCode?: number
    image?: string
    ports?: string[]
  }[]
}

export interface JobRun {
  start?: string
  end?: string
  sec?: number
  /** systemd 的 Result：success、exit-code、timeout、signal…… */
  result: string
  exitCode: number
  ok: boolean
}
export interface JobStatus {
  schedule: string[]
  timerActive: boolean
  next?: string
  running?: boolean
  last?: JobRun
}

export interface AppInfoField { label: string; value: string; path?: boolean }
export interface AppRuntimeChoice { id: string; path: string; version?: string; source: string; unit?: string; state?: string; current?: boolean; disabled?: string; existingSiteInUse?: boolean; site?: NginxSite }
/** 服务器上已有的 nginx / OpenResty（容器里的也算）里的一个站点：选它部署时只换网站目录里的文件 */
export interface NginxSite { server: string; container?: string; unit?: string; pid?: number; ports: number[] | null; ssl?: boolean; names?: string[] | null; root: string; dir?: string; owner?: string; conf?: string; shared?: boolean; disabled?: string }
/** 部署前检查：要用的端口被别的程序占着 */
export interface PortConflict { app: string; port: number; owner: string; sites?: NginxSite[] | null }
export interface AppRuntimeChoices { app: string; type: string; canSwitch: boolean; reason?: string; port?: string; current?: string; choices: AppRuntimeChoice[]; notes?: string[] }
export interface AppInfoSection { id: string; title: string; fields: AppInfoField[] }
export interface AppInfo {
  name: string
  type: string
  collectedAt: string
  status: AppStatus
  sections: AppInfoSection[]
  notes?: string[]
  appliedSecrets?: string[]
}

export interface AppSecretStatus {
  app: string
  name: string
  doc?: string
  optional?: boolean
  available: boolean
  source?: 'env' | 'target' | 'shared' | 'team' | 'team-unavailable' | 'unavailable' | 'invalid'
}

export interface TeamSecretsStatus {
  path?: string
  publicKey?: string
  recipients?: string[]
  exists: boolean
  ready: boolean
  problem?: string
}

export function appSecretBlocksDeployment(row: AppSecretStatus): boolean {
  return !row.available && (!row.optional || row.source === 'invalid' || row.source === 'team-unavailable')
}

export function appSecretStatus(row: AppSecretStatus): string {
  if (row.source === 'env') return '环境变量'
  if (row.source === 'target') return '已填（当前目标）'
  if (row.source === 'shared') return '已填（所有目标）'
  if (row.source === 'team') return '已填（团队文件）'
  if (row.source === 'team-unavailable') return '无法读取团队文件'
  if (row.source === 'unavailable') return '凭据库不可用'
  if (row.source === 'invalid') return '值格式无效'
  return row.optional ? '缺少（可选）' : '缺少'
}

export interface InstalledJDK {
  id: string
  java: number
  version?: string
  arch: string
  path: string
  shared: boolean
  custom?: boolean
}

export interface InstalledRuntime {
  kind: 'jdk' | 'node' | 'python' | 'dotnet'
  component?: 'aspnetcore' | 'runtime' | 'sdk'
  id: string
  version: string
  arch: string
  home: string
  path: string
  java?: number
  shared?: boolean
  custom?: boolean
  unavailable?: boolean
}

/** ferry software：服务器上已有的软件（只读查看） */
export interface SoftwareReport {
  items: Software[]
  /** 空 = 没装 Docker；ok = 已读取容器；其他为读取不了的原因 */
  docker?: string
  notes?: string[]
  /** 安装软件时用：服务器架构、Ferry 提供的 JDK、各目录剩余空间、已占用的端口 */
  arch?: string
  os?: { id: string; like?: string[]; version?: string; pretty?: string }
  runtimes?: Record<string, { id: string; java: number }>
  jdks?: InstalledJDK[]
  /** 服务器上 ferry 组件的目录：公共的 JDK 在它下面的 runtimes */
  ferryDir?: string
  disks?: { path: string; freeMB: number }[]
  /** 已占用的 TCP、UDP 端口（含 Ferry 装的软件停着时也要用的） */
  ports?: number[]
  udpPorts?: number[]
  /** 端口被谁占着：键为 tcp/端口、udp/端口 */
  portUsers?: Record<string, string>
  /** 卸载时保留了数据的 Ferry 软件（可以恢复） */
  kept?: KeptSoftware[]
  /** 最近一次安装软件的结果 */
  lastInstall?: { name: string; ok: boolean; msg?: string; time: string }
  /** 服务器当前的 SELinux 状态 */
  selinux?: SELinuxStatus
  /** 服务器上的包管理器：dnf | yum | apt-get */
  pkgMgr?: string
  /** 内存总量与可用量（MB） */
  memTotalMB?: number
  memAvailMB?: number
}

/** ferry who：服务器上一个已登录的 SSH 连接 */
export interface SSHSession {
  /** 连接最上面的 sshd 进程（断开时用它） */
  pid: number
  user: string
  /** 对方 IP；看不到时没有 */
  from?: string
  fromPort?: number
  /** 这个连接开的终端（pts/0……） */
  ttys?: string[]
  /** 连上的时间（Unix 秒） */
  since: number
  /** 终端多久没有输入（秒）；没有终端时 -1 */
  idle: number
  /** 正在运行的程序 */
  cmds?: string[]
  kind: 'terminal' | 'sftp' | 'ferry' | 'exec' | 'idle'
  /** 本机 Ferry 正在用的连接：不能断开 */
  self?: boolean
  /** 登录用户能不能断开它 */
  kick: boolean
  /** 归属分类：当前连接 / 本机 Ferry 其他连接 / 本机其他进程 / 同 IP 其他设备 / 经 NAT 的同出口 IP / 外部 IP */
  origin?: 'self' | 'ferry-pool' | 'local-proc' | 'same-ip' | 'nat-same-ip' | 'remote'
  /** 简短归属标签 */
  originLabel?: string
  /** 归属详情说明 */
  originDetail?: string
  /** 匹配到本机进程时的本地 PID */
  localPid?: number
  /** 匹配到本机进程时的进程名 */
  localProcess?: string
  /** 服务端认证方式（publickey | password | keyboard-interactive） */
  authMethod?: string
  /** 公钥登录指纹（SHA256:...） */
  authKey?: string
  /** 从目标用户 authorized_keys 反查到的公钥备注 */
  authKeyComment?: string
  /** 该 SSH 连接当前活跃的端口转发目标 */
  forwards?: string[]
}

/** ferry server-info：Linux 服务器的一次只读采样；容量单位为字节。 */
export interface ServerInfo {
  hostname: string
  os: string
  kernel: string
  arch: string
  virtualization: string
  timezone: string
  now: number
  uptime: number
  cpu: { model: string; cores: number; usage: number | null; window?: number; load: number[] | null }
  memory: { total: number; used: number; available: number; free: number; cached: number }
  swap: { total: number; used: number; free: number }
  mounts: ServerMount[]
  addresses: { interface: string; family: string; address: string }[]
  selinux?: SELinuxStatus
  notes?: string[]
}

export interface ServerMount {
  device: string
  path: string
  fsType: string
  total: number
  used: number
  available: number
  usage: number | null
  inodes: number
  inodesUsed: number
  inodesUsage: number | null
  temporary: boolean
}

/** ferry speedtest：本机与服务器之间的无落盘网络传输测速结果。 */
export interface SpeedTestResult {
  target: string
  host: string
  rttMinMs: number
  rttAvgMs: number
  rttMaxMs: number
  jitterMs: number
  uploadSingleBps: number
  uploadMultiBps: number
  streams: number
  configuredStreams: number
  multiGain: number
  downloadBps: number
  durationMs: number
  advice?: string
}

/** ferry who：服务器上连着的 SSH */
export interface SSHReport {
  priv: 'root' | 'sudo' | 'none'
  me: string
  sessions: SSHSession[]
  /** 正在登录、还没通过验证的连接数 */
  pending?: number
  notes?: string[]
  /** 服务器上的当前时间（Unix 秒） */
  now: number
  /** 当前连接在服务器侧看到的客户端 IP */
  selfFrom?: string
  /** 客户端本地源端口与服务器看到的源端口不一致（存在 NAT / 代理端口转换） */
  natPortTranslated?: boolean
}

/** ferry port：服务器上的端口与防火墙 */
export interface PortReport {
  firewall: Firewall
  ports: PortInfo[]
  /** 有 Docker 映射的端口时：能不能在 Docker 的 DOCKER-USER 规则链里拦外部访问 */
  dockerGuard?: { ok: boolean; iface?: string; ifaces?: string[]; why?: string }
  notes?: string[]
}

export interface Firewall {
  /** firewalld | ufw | iptables | nftables；空 = 没找到防火墙 */
  kind?: string
  active: boolean
  /** Ferry 能不能放行 / 关闭端口 */
  manage: boolean
  zone?: string
  /** firewalld 活跃区域概览 */
  zones?: string[]
  /** 不能改或需注意的原因 */
  why?: string
  /** 放行的规则（给人看） */
  rules?: string[]
  /** 防火墙原始规则原文（供只读查看） */
  rawRules?: string
  /** 持久化方式说明（主要用于 iptables） */
  persistHint?: string
  /** 规则中是否含自定义跳转链/集合等无法完全静态判定的内容 */
  uncertain?: boolean
  /** 装了没开、Ferry 能打开 */
  enable?: boolean
  /** 在运行、Ferry 能关掉 */
  disable?: boolean
  /** Docker 正在运行（打开、关闭、卸载 firewalld / iptables 后要重启它） */
  docker?: boolean
  /** 服务器软件包管理器：dnf | yum | apt-get */
  pkgMgr?: string
  /** 服务器上已安装的防火墙列表 */
  installed?: FirewallItem[]
  /** 卸载防火墙前需要完成的认证方式 */
  uninstallAuth?: FirewallAuth
}

export type FirewallKind = 'firewalld' | 'ufw' | 'nftables' | 'iptables'

export interface FirewallItem {
  kind: FirewallKind | string
  active: boolean
  manage?: boolean
  uninstall?: boolean
  why?: string
}

export interface FirewallAuth {
  method: 'sudo-password' | 'ssh-password' | 'key-passphrase' | 'ssh-key-challenge'
  prompt: string
  user?: string
  host?: string
  port?: number
  production?: boolean
  canPasswordFallback?: boolean
}

export interface FirewallChallenge {
  id: string
  code: string
  kind: string
  expiresAt: string
}

export interface FirewallTicket {
  token: string
  kind: string
  method: string
  expiresAt: string
}

export interface PortInfo {
  port: number
  proto: 'tcp' | 'udp'
  /** 监听的地址（*、127.0.0.1……）；没有程序在监听时为空 */
  listen?: string[]
  pid?: number
  process?: string
  unit?: string
  /** unit 是 Ferry 生成的（部署的应用、装的软件） */
  ferry?: boolean
  /** Docker 映射到主机的端口（防火墙规则管不住） */
  docker?: boolean
  container?: string
  /** SSH 端口：不能关闭 */
  ssh?: boolean
  /** 监听的是具体地址时，地址所在的网卡 */
  iface?: string
  /** 只在内部的虚拟网卡（libvirt、Docker 网桥……）上监听：外部连不到 */
  internal?: boolean
  /** open 放行 | blocked 拦截 | partial 只放行部分来源；空 = 没有防火墙或看不出来 */
  firewall?: '' | 'open' | 'blocked' | 'partial'
  rule?: string
  /** 只对部分来源放行时的来源 IP / CIDR 列表 */
  sources?: string[]
  /** 放行只在这次开机有效 */
  temp?: boolean
  /** Docker 映射：容器里的端口 */
  ctrPort?: number
  /** Docker 映射：Ferry 在 DOCKER-USER 里拦着外部访问 */
  guard?: boolean
  /** 容器是谁建的：1Panel | compose；空 = docker run 或认不出 */
  manager?: '1Panel' | 'compose' | ''
  composeFile?: string
  composeDir?: string
  composeService?: string
}

/** ferry port check：从本机连服务器端口的结果 */
export interface PortProbe {
  port: number
  ok: boolean
  ms: number
  why?: 'refused' | 'timeout' | 'error'
  msg?: string
}

/** 软件模板（ferry software templates） */
export interface SwParam {
  key: string
  label: string
  type: 'text' | 'port' | 'password' | 'account' | 'bool' | 'memory' | 'select' | 'number'
  default?: string
  options?: string[]
  help?: string
  /** port：还要占用的端口（主端口加上这些数） */
  offsets?: number[]
  /** port：tcp（默认）| udp | both */
  proto?: 'tcp' | 'udp' | 'both'
}

export interface SwVariant {
  label: string
  os?: string[]
  arch?: string[]
  note?: string
  java?: number
  user: string
  package?: { url?: string; file?: string; github?: string; fallback?: string; recommended?: string; size?: string; format?: string; strip?: number; into?: string }
  system?: { dnf?: string[]; apt?: string[]; disable?: string[]; require?: string }
  /** 开着 SELinux 时给安装目录、端口加的标签 */
  selinux?: { files?: string; port?: string }
  files?: { path: string }[] | null
  /** 改安装包里的配置文件 */
  props?: { file: string }[] | null
  steps?: { run?: string; http?: { post: string } }[] | null
  service?: { exec: string }
}

export interface SwTemplate {
  id: string
  name: string
  category: string
  desc: string
  homepage?: string
  params: SwParam[] | null
  variants: SwVariant[]
  builtin: boolean
  file?: string
  overrides?: boolean
  /** ai = AI 助手保存的 */
  origin?: string
  /** 安装时可以补充的配置（参数没有的设置） */
  extras?: SwExtra[] | null
}

/** 模板的附加配置：安装时按「名称=值」补充，合并进配置文件、环境变量或启动参数 */
export interface SwExtra {
  id: string
  label: string
  format: 'ini' | 'keyvalue' | 'properties' | 'env' | 'args'
  file?: string
  /** ini：合并进哪一段；没有时名称写成「段.名称」 */
  section?: string
  /** args：每项前面加的（"-c "、"--"） */
  prefix?: string
  help?: string
  protect?: string[] | null
  suggest?: { key: string; example?: string; help?: string }[] | null
  /** 不能改的名称（由参数决定或会影响 Ferry 管理） */
  locked?: string[] | null
}

/** 预检返回的附加配置：会写进去的项、合并后的文件、启动命令 */
export interface SwExtraPreview {
  id: string
  label: string
  format: SwExtra['format']
  file?: string
  items: { section?: string; key: string; value: string }[]
  content?: string
  exec?: string
}

/** 本机库里的安装包 */
export interface SwPackage {
  id: string
  template?: string
  version?: string
  file: string
  size: number
  sha256: string
  /** 「导入：本机路径」或下载地址 */
  source?: string
  added?: string
  /** tar.gz / tar.xz / tar.bz2 / tar.zst / tar / zip / jar / rpm / deb / binary */
  format?: string
  /** ZIP 内的系统包类型，或单包 rpm / deb */
  bundle?: 'rpm' | 'deb'
  /** binary 是 Linux 程序时：amd64 / arm64 */
  arch?: string
  /** 给人看的类型：Linux 程序（arm64）、tar.gz 压缩包…… */
  desc?: string
}

export interface ArchiveCandidate {
  path: string
  kind: 'elf' | 'script' | 'jar' | 'binary'
  arch?: string
  exec: string
  daemon?: boolean
  crlf?: boolean
}

export interface ArchivePreview {
  files: string[]
  entries: number
  bundle?: 'rpm' | 'deb'
  strip: number
  recommendedStrip: number
  singleTopDir?: string
  candidates?: ArchiveCandidate[]
  configs?: string[]
  arches?: string[]
  hasSymlinks?: boolean
}

export interface SwServiceView {
  instance: string
  unit: string
  dir: string
  user: string
  exec: string
  workdir?: string
  env?: Record<string, string>
  serviceType?: 'simple' | 'forking'
  readyMode?: 'tcp' | 'http' | 'process'
  readyPort?: number
  readyUrl?: string
  logs?: string[]
}

export interface SwServiceEdit {
  exec: string
  workdir?: string
  env?: Record<string, string>
  serviceType?: 'simple' | 'forking'
  readyMode?: 'tcp' | 'http' | 'process'
  readyPort?: number
  readyUrl?: string
  readyTimeout?: number
  logs?: string[]
}

/** 安装包什么时候、怎么加进来的；path = 导入时的本机路径 */
export function pkgOrigin(m: SwPackage): { text: string; path: string } {
  const s = m.source ?? ''
  const join = (...a: string[]) => a.filter(Boolean).join(' ')
  if (s.startsWith('导入：')) return { text: join(time(m.added), '导入'), path: s.slice(3) }
  if (/^https?:\/\//.test(s)) return { text: join(time(m.added), `从 ${new URL(s).host} 下载`), path: '' }
  return { text: join(time(m.added), s), path: '' }
}

export interface SwTemplates {
  templates: SwTemplate[]
  errors: string[] | null
  dir: string
  library: SwPackage[] | null
}

/** 变体能不能用在这台服务器上（与 Go 的 Variant.Fits 一致）；能用返回空 */
export function variantMisfit(v: SwVariant, os: SoftwareReport['os'], arch?: string): string {
  if (arch && v.arch?.length && !v.arch.includes(arch)) return `不支持 ${arch} 架构`
  if (os && v.os?.length) {
    const ids = [os.id, ...(os.like ?? [])].map((x) => x.toLowerCase())
    if (!v.os.some((x) => ids.includes(x.toLowerCase()))) return `只适用于 ${v.os.join('、')} 系列，这台服务器是 ${os.pretty || os.id}`
  }
  return ''
}

/** ferry software install 的结果 */
export interface SoftwareResult {
  name: string
  kind: string
  title?: string
  version: string
  dir: string
  unit: string
  user: string
  ports: Record<string, number>
  /** 登录用的账号（模板有账号参数时） */
  account?: string
  /** chosen = 选了允许其他机器访问；always = 软件总是监听所有地址；没有 = 只有本机能连 */
  public?: 'chosen' | 'always'
  /** 其他机器要连时要放行的端口（含附加端口） */
  openPorts?: number[]
  openUDP?: number[]
  notes?: string[]
  target: string
  password?: string
  saved: boolean
}

/** 卸载时保留了数据的 Ferry 软件 */
export interface KeptSoftware {
  name: string
  kind: string
  title: string
  version?: string
  dir: string
  account?: string
  removedAt: string
}

export interface Software {
  /** mysql、redis、nacos……；认不出的容器为空 */
  kind?: string
  /** Ferry 用安装包装的：可以升级 */
  upgradable?: boolean
  name: string
  version?: string
  state: 'running' | 'stopped'
  /** systemd 系统服务 | docker 容器 | process 直接启动的进程 */
  via: 'systemd' | 'docker' | 'process'
  unit?: string
  container?: string
  image?: string
  /** 容器状态原文，如 Exited (0) 3 days ago */
  status?: string
  /** 1Panel、宝塔面板、Ferry、Docker Compose（项目）…… */
  manager?: string
  pid?: number
  since?: string
  /** 主机上能访问的监听地址 */
  listen?: string[]
  /** 容器里监听、没映射到主机的端口 */
  inner?: string[]
  path?: string
  /** Ferry 安装的：实例名（可以启停、看日志、卸载）与安装目录 */
  instance?: string
  /** Ferry 安装的：登录用的账号 */
  account?: string
  dir?: string
  hosting?: {binary: string; config: string; prefix: string; sites: string}
  /** 容器在主机上的 Compose 目录、持久化挂载位置。 */
  locations?: { label: string; path: string }[]
  /** 能在浏览器里打开的网页：控制台、管理面板、网站 */
  web?: WebPanel[]
  /** 运行中的程序文件在它启动后被换掉了：replaced（升级、重装，重启后生效）| deleted（删掉了） */
  replaced?: 'replaced' | 'deleted'
}

/** 软件的一个网页（proto.WebPanel） */
export interface WebPanel {
  label: string
  scheme: 'http' | 'https'
  /** 主机上的端口；没有 = 只在容器里监听（只能经服务器连容器的地址） */
  port?: number
  /** 容器里的端口（port 没有时用） */
  inner?: number
  /** 只在服务器本机监听（127.0.0.1）：这台电脑直接连不上 */
  local?: boolean
  path?: string
  /** 默认账号、怎么登录 */
  note?: string
  /** 网站的域名（nginx 的 server_name）：同一个端口上有几个网站时按它分，打开时用它当地址 */
  host?: string
}

export interface SoftwareConfigFile { id: string; label: string; path: string; source?: string; format?: string; readOnly?: string; apply?: 'reload' | 'restart'; backup: boolean; inPlace?: boolean }
export interface SoftwareConfigs { files: SoftwareConfigFile[]; notes?: string[]; software: Software }

export interface ExtraPort {
  addr: string
  /** 用途；识别不出时为空 */
  use?: string
  /** 不宜对外开放（没有认证，或能控制进程） */
  risky?: boolean
  /** 不宜对外、监听所有地址时防火墙对它的状态：open 放行、blocked 拦着、partial 只对部分来源放行；空 = 没有防火墙或看不出来 */
  firewall?: 'open' | 'blocked' | 'partial'
}

export interface Site {
  listen: string[]
  ssl?: boolean
  names?: string[]
  location?: string
  file?: string
}

export interface ReleaseInfo extends ReleaseMeta {
  current: boolean
  failed: boolean
  /** 归档了几次运行的日志 */
  logRuns?: number
}

export interface AppReleases {
  previous?: string
  app: string
  releases: ReleaseInfo[] | null
  legacy: boolean
  /** 接管前的是什么：空 = 服务；接管已有站点的是「接管前的网站文件」 */
  legacyLabel?: string
}

export interface HistoryEntry {
  time: string
  action: string
  app: string
  release?: string
  result: string
  commit?: string
  sha256?: string
  actor?: string
  msg?: string
}

export interface AppOutcome {
  app: string
  release?: string
  result: string
  msg?: string
  /** 从启动到就绪用了几秒；prevReadySec 上一次成功部署时用了几秒 */
  readySec?: number
  prevReadySec?: number
  /** 启动期间服务输出里的错误行数；prevErrorLines 上一次的（-1 = 没有记录） */
  errorLines?: number
  prevErrorLines?: number
}

/** 部署会带上线的改动（ferry changes） */
export interface AppChange {
  rollbackPoints?: string[]
  app: string
  online?: Pick<ReleaseMeta, 'id' | 'commit' | 'branch' | 'deployedAt' | 'deployedBy' | 'kept'>
  local: { commit: string; branch: string; dirty: boolean; unverified?: string }
  known: boolean
  ahead: number
  behind: number
  commits: { hash: string; author: string; date: string; subject: string }[] | null
  note?: string
  warn?: boolean
  /** 生成的 systemd 单元和线上比变了的行（「+ 」新增、「- 」去掉） */
  unitDiff?: string[] | null
  filesAdded?: string[] | null
  filesChanged?: string[] | null
  filesRemoved?: string[] | null
  /** 部署时保留的在服务器上的情况和这次会怎么做 */
  keep?: KeepItemReport[] | null
  /** 这次按什么运行（Ferry 自带的 Nginx、已有站点的网站目录、JDK……） */
  runtime?: string
  /** 要用的端口已经被别的程序占着 */
  ports?: PortConflict[] | null
}

export interface DeployReport {
  target: string
  release: string
  git: { commit: string; branch: string; dirty: boolean; unverified?: string }
  apps: AppOutcome[] | null
  upload: number
  total: number
  elapsed: number
  /** 这台失败的原因（部署到多台时） */
  error?: string
  /** 别的服务器失败后，这台这次部署的已回滚到部署前的版本 */
  reverted?: boolean
  traffic?: 'unknown' | 'drained' | 'restored'
  recoveryIssues?: string[]
}

export interface KeyGenResult {
  target: string
  keyPath: string
  generated: boolean
  installed: boolean
  fingerprint: string
  configUpdated: boolean
  localUpdated: boolean
  configValue: string
}

export interface HostKey {
  target: string
  host: string
  port: number
  type: string
  fingerprint: string
  state: 'known' | 'unknown' | 'mismatch'
  pinned: string
}

// ---------------------------------------------------------------- 格式化

export function bytes(n: number): string {
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(2) + ' GB'
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(1) + ' MB'
  if (n >= 1 << 10) return (n / (1 << 10)).toFixed(0) + ' KB'
  return n + ' B'
}

export function shortCommit(c?: string, dirty?: boolean): string {
  if (!c) return ''
  return c.slice(0, 8) + (dirty ? '*' : '')
}

export function time(t?: string): string {
  if (!t || t.startsWith('0001')) return ''
  const d = new Date(t)
  if (isNaN(d.getTime())) return t
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

/** 新建项目：识别出的一个应用（路径相对项目目录） */
export interface Suggestion {
  name: string
  kind: string
  type: 'java' | 'binary' | 'static' | 'python' | 'node' | 'dotnet' | 'docker' | 'compose'
  workdir: string
  command: string
  env?: Record<string, string>
  artifact: string
  port?: number
  /** 需要的 Java 版本（从 pom 推断） */
  java?: number
  /** 前端的接口转发（从开发代理推断）：路径前缀 → 后端地址 */
  proxy?: Record<string, string>
  module?: string
  buildGroup?: string
  groupCommand?: string
  notes?: string[]
  /** 工程目录里看着像配置的文件、目录（相对项目目录）：附带文件的候选 */
  configFiles?: string[]
  /** python、node、dotnet：启动命令、服务的环境变量、不上传的 */
  exec?: string[]
  serviceEnv?: Record<string, string>
  exclude?: string[]
  /** docker / compose */
  hasDockerfile?: boolean
  dockerBuild?: string
  dockerfile?: string
  dockerImage?: string
  dockerPorts?: string[]
  composeFiles?: string[]
  /** AI 识别新加或改过的（要用户核对）和它的判断依据 */
  ai?: boolean
  reason?: string
}

/** 新建项目：目录的识别结果 */
export interface Detected {
  dir: string
  project: string
  git: boolean
  /** 目录里已有的 ferry.yaml */
  config: string
  apps: Suggestion[]
}

/** AI 识别的结果（ferry detect --ai）：应用列表、模型的总结、用量 */
export interface AiDetected extends Detected {
  summary: string
  usage: { input: number; cacheRead?: number; cacheWrite?: number; output: number }
  model?: string
}

/** 某个版本一次运行的日志（当前运行，或切换版本时归档的） */
export interface LogRun {
  release: string
  /** 归档名；当前运行没有 */
  id?: string
  start?: string
  end?: string
  current?: boolean
  files: { path: string; size: number; mtime?: string }[]
  /** 这次运行的日志在服务器上的目录（文件路径相对它，如 logs/app.log）；以前压缩的归档没有 */
  dir?: string
  size: number
}

/** 目标的常驻连接状态（ferry serve 的 pool 命令） */
export interface ConnStatus {
  target: string
  connected: boolean
  /** 该连接上的服务器端组件 agent 已校验就绪（此时读取列表才是真正的秒级复用） */
  agentReady?: boolean
  /** 该连接正在后台检查、上传或安装服务器端组件 agent */
  agentBusy?: boolean
  label?: string
  since?: string
  lastUsed?: string
  inUse: number
  /** 到服务器的往返时间（毫秒）；slow：量的时候超过 3 秒还没回来 */
  rtt?: number
  slow?: boolean
}

/** 到服务器的往返时间怎么显示：文字和快慢（100 毫秒以内顺畅，300 毫秒以内能感觉到，再慢就明显卡了） */
export function latencyInfo(ms?: number, slow?: boolean): { text: string; level: 'good' | 'fair' | 'poor' } | undefined {
  if (slow) return { text: '超过 3 秒', level: 'poor' }
  if (ms === undefined || ms <= 0) return undefined
  const text = ms < 10 ? `${ms.toFixed(1)} ms` : `${Math.round(ms)} ms`
  return { text, level: ms < 100 ? 'good' : ms < 300 ? 'fair' : 'poor' }
}

/** 往返时间的说明（鼠标悬停时看） */
export function latencyTip(level?: 'good' | 'fair' | 'poor'): string {
  const base = '到服务器的网络往返时间：在终端里打一个字，要等这么久才显示出来；每 5～10 秒量一次。'
  if (level === 'good') return base + '现在很顺畅。'
  if (level === 'fair') return base + '打字能感觉到一点延迟。'
  if (level === 'poor') return base + '网络较慢，打字会明显卡顿（和 Ferry 无关，换别的 SSH 工具也一样）。'
  return base
}

// ---------------------------------------------------------------- 设置

/** 一个思考档位：label 显示名，value 传给接口的值 */
export interface AiEffort {
  label: string
  value: string
}

/** 设置 → AI 里的一个模型（API Key 在系统凭据库，按 id 区分） */
export interface AiModel {
  id: string
  name: string
  provider: 'anthropic' | 'openai'
  baseUrl: string
  model: string
  /** 默认思考档位（levels 里的 value）：'' = 不设置 */
  effort: string
  /** 对话时能选的思考档位（显示名 → 传给接口的值，off = 关闭思考）；没有 = 按服务商和思考参数的默认档位 */
  levels?: AiEffort[]
  /** OpenAI 兼容接口怎么传思考设置：'' = 自动识别 | effort | deepseek | qwen | none */
  thinking: string
  /** 能不能看图片：'' = 自动识别 | on | off */
  images?: string
  /** 单价（每百万 tokens，0 = 没填）：输入、命中缓存的输入、输出；currency 为 ¥ 或 $ */
  priceIn: number
  priceCache: number
  priceOut: number
  currency: string
}

export interface AppSettings {
  // statusMinutes：自动读取应用状态的间隔（分钟），-1 = 不自动读取
  connect: { timeoutSec: number; acceptNewHostKey: boolean; keyDir: string; uploadStreams: number; idleMinutes: number; statusMinutes: number }
  build: { env: Record<string, string> | null; path: string[] | null; verbose: boolean }
  logs: { buildLogDays: number }
  deploy: { skipBuild: boolean; full: boolean; keepPerms: boolean; allowPublicPerms?: boolean; parallel?: boolean; onFailure?: '' | 'stop' | 'rollback' | 'continue' }
  runtime: { source: string; cacheDir: string; nginxSource: string; githubMirror: string; mysqlSource: string }
  ui: {
    theme: ThemeSetting
    taskKeep: number
    taskKeepDays: number
    taskMaxMB: number
    confirmClose: boolean
    notify: boolean
    glass: boolean
    glassTransparency: number
    particles: boolean
    checkUpdate: boolean
    aiStreamEffect?: AiStreamEffect
    onboardingDone?: boolean
  }
  ai: { models: AiModel[]; default: string; keepDays: number; maxMB: number }
  /** targets：只允许这些目标（「项目/目标」）；空 = 全部非生产目标 */
  mcp: {
    allowChanges: boolean
    targets: string[] | null
    confirmIn?: string
    clientConfirmScope?: string
    clientConfirmFallback?: string
    forceDesktopOnDanger?: boolean
    cardWaitMode?: string
    logKeepDays: number
    logMaxMB: number
    downloadKeepDays?: number
    downloadMaxMB?: number
    hideChangesWhenReadOnly?: boolean
    disabledToolGroups?: string[] | null
  }
  notify: { channels: NotifyChannel[] }
  desktop: { projects: { path: string; name: string }[] | null; current: string }
  team: { name: string }
}

/** 部署通知的一种方式（设置 → 通知）。地址、加签密钥存在系统凭据库 */
export interface NotifyChannel {
  id: string
  name: string
  kind: 'wecom' | 'dingtalk' | 'feishu' | 'slack' | 'telegram' | 'email' | 'webhook'
  /** success、failure；空 = 都发 */
  on: string[] | null
  /** 只发这些项目（或「项目/目标」）的；空 = 全部 */
  scope: string[] | null
  productionOnly: boolean
  off: boolean
}

export const NOTIFY_KINDS: Record<NotifyChannel['kind'], string> = {
  wecom: '企业微信',
  dingtalk: '钉钉',
  feishu: '飞书',
  slack: 'Slack',
  telegram: 'Telegram',
  email: '邮件 (SMTP)',
  webhook: '自定义接口',
}

export interface MetricSample {
  ts: number
  cpuPct: number
  memPct: number
  load1: number
  load5: number
  load15: number
  diskMaxPct: number
  netRxBps?: number
  netTxBps?: number
  problemCount?: number
}

export interface MonitorEvent {
  time: string
  action: 'alert' | 'recovered' | string
  project?: string
  target?: string
  lines: string[]
  silenced?: boolean
  delivered: boolean
  channels?: Record<string, string>
  error?: string
}

export interface MonitorMetricsResult {
  range: string
  samples: MetricSample[]
  events?: MonitorEvent[]
}

export interface DataDirInfo {
  dir: string
  mode: 'env' | 'custom' | 'install' | 'user'
  defaultDir: string
  installDir?: string
  /** 没有用安装目录的原因 */
  note?: string
}

export interface SettingsResponse {
  /** 后台支持设置与凭据批量提交的协议版本。 */
  secretsTransaction?: number
  /** 首次安装尚无 settings.json 且未完成引导时为 true。 */
  firstRun?: boolean
  settings: AppSettings
  dataDir: DataDirInfo
  file: string
  keyDir: string
  legacyDir: string
}

export interface SecretEntry {
  account: string
  kind: 'password' | 'passphrase' | string
  label: string
  savedAt: string
}

/** 事件代码的中文名称（代码本身留在协议里，程序按代码判断） */
const EV_LABELS: Record<string, string> = {
  INFO: '信息',
  WARN: '注意',
  LOCK: '加锁',
  CACHE: '缓存',
  ASSEMBLE: '组装',
  VERIFY: '校验',
  RELEASE: '新版本',
  STOP: '停止',
  SWITCH: '切换',
  UNIT: '单元文件',
  START: '启动',
  WAIT: '等待就绪',
  READY: '已就绪',
  CRASH: '崩溃',
  FAIL: '失败',
  DIAG: '诊断',
  ROLLBACK: '回滚',
  ABORT: '中止',
  PRUNE: '清理',
  RELOAD: '重新加载',
  HOOK: '部署命令',
  CERT: '证书',
  KEEP: '保留',
  LOGS: '日志',
  RUNTIME: '运行环境',
  SOFTWARE: '软件',
  INSTALL_PHASE: '安装',
  INSTALL_TASK: '安装任务',
  HEARTBEAT: '进度',
  FIREWALL: '防火墙',
}
export const evLabel = (code?: string) => (code ? EV_LABELS[code] ?? code : '')

/** 按显示宽度补空格（中文占两格），用于等宽字体里对齐 */
export function padWidth(s: string, n: number): string {
  let w = 0
  for (const ch of s) w += /[\u1100-\u115f\u2e80-\ua4cf\uac00-\ud7a3\uf900-\ufaff\ufe30-\ufe4f\uff00-\uff60\uffe0-\uffe6]/.test(ch) ? 2 : 1
  return w < n ? s + ' '.repeat(n - w) : s
}

/** ferry logs --grep 的结果 */
export interface LogSearch {
  matches: { file: string; line: number; offset?: number; text: string; before?: string[]; after?: string[] }[]
  files: number
  truncated: boolean
  /** 有文件太大、只搜了每个文件最近这么多字节；没有就是搜的完整文件 */
  tailBytes?: number
}

/** 审计记录（ferry audit）：谁、什么时候、在哪台服务器上做了什么改动。 */
export interface AuditEntry {
  time: string
  actor: string
  identity?: string
  source?: string
  project?: string
  target?: string
  host?: string
  /** Ferry 的会话：同一次打开的终端的开、关是同一个 */
  session?: string
  kind: string
  object?: string
  detail?: string
  result: 'ok' | 'failed'
  error?: string
}

/** 审计记录的类型，按组（筛选用）；和 internal/proto/audit.go 的 AuditKinds 一致 */
export const AUDIT_GROUPS: { label: string; kinds: Record<string, string> }[] = [
  { label: '部署、启停', kinds: { deploy: '部署', rollback: '回滚', control: '启停应用', runjob: '运行定时任务', runtime: '安装 JDK', 'runtime-remove': '卸载 JDK', 'runtime-install': '安装运行环境', 'runtime-uninstall': '卸载运行环境', 'https-renew': '续期 HTTPS 证书', secretset: '更新应用密钥' } },
  { label: '终端、服务器', kinds: { 'terminal-open': '打开终端', 'terminal-close': '关闭终端', 'server-time-sync': '校准服务器时间' } },
  { label: '文件', kinds: { 'file-save': '保存文件', 'file-rename': '改名', 'file-remove': '删除文件', 'file-upload': '上传文件', 'file-mkdir': '新建文件夹', 'file-compress': '压缩文件', 'file-extract': '解压文件' } },
  { label: '数据库', kinds: { 'db-exec': '执行 SQL', 'redis-exec': '执行 Redis 命令', 'db-migrate': '数据库迁移', 'db-native-migration': '服务器端数据库迁移', 'db-tools-install': '安装迁移工具' } },
  {
    label: '软件',
    kinds: {
      'software-install': '安装软件', 'software-remove': '卸载软件', 'software-upgrade': '升级软件', 'software-restore': '恢复软件',
      'software-control': '启停软件', 'software-config': '改软件配置',
    },
  },
  { label: '防火墙、端口', kinds: { port: '放行 / 关闭端口', 'firewall-on': '打开防火墙', 'firewall-off': '关闭防火墙', 'firewall-install': '安装防火墙', 'firewall-uninstall': '卸载防火墙', selinux: '调整 SELinux', 'ssh-kick': '断开 SSH 连接' } },
  {
    label: '告警、备份',
    kinds: {
      'monitor-on': '打开告警', 'monitor-off': '关闭告警', 'backup-on': '打开数据备份', 'backup-off': '关闭数据备份', 'backup-run': '现在备份',
      'backup-restore': '恢复备份', 'backup-fetch': '取回异地备份', 'backup-delete': '删除备份',
      'backup-keep-local': '放弃异地补传', 'backup-retry-upload': '补传异地备份',
    },
  },
]

/** 审计记录类型的中文名 */
export function auditKindText(kind: string): string {
  for (const g of AUDIT_GROUPS) if (g.kinds[kind]) return g.kinds[kind]
  return kind
}
