import { serveFrame } from './serveFrame'
// 运行环境适配：Tauri 桌面版用 sidecar / 插件；在普通浏览器里调试时走开发桥接（scripts/dev-bridge.mjs）。
import { Command } from '@tauri-apps/plugin-shell'
import { invoke } from '@tauri-apps/api/core'
import { open, save } from '@tauri-apps/plugin-dialog'
import { LazyStore } from '@tauri-apps/plugin-store'

declare const __BRIDGE_TOKEN__: string
declare const __APP_VERSION__: string

export const isTauri = typeof window !== 'undefined' && '__TAURI_INTERNALS__' in window
const BRIDGE = 'http://127.0.0.1:1421'

export interface Proc {
  /** 命令结束，返回退出码 */
  done: Promise<number | null>
  /** 发送取消信号；若进程在此之前已结束或未能送达则返回 false（兼容旧 mock 的 void 返回值）。 */
  kill: (mode?: 'report-failure', onDelivered?: () => void) => Promise<boolean | void>
  /** 取消帧是否已在进程退出前送达后台（用于避免快速退出导致 done 先于 kill() 5s 宽限返回）。 */
  wasCancelDelivered?: () => boolean
  /** 终端请求的其他操作：input（键盘输入）、resize（窗口大小）、flow（暂停 / 继续输出） */
  post: (op: 'input' | 'resize' | 'flow', fields: Record<string, unknown>) => void
}

/**
 * 在常驻的 ferry serve 里执行一条 ferry 命令，stdout / stderr 逐行回调。
 * 所有操作共用一个后台进程，到服务器的连接在操作之间复用（像终端工具的会话一样），空闲一段时间后自动断开。
 * env：本次命令额外的环境变量（密码等只经环境变量传递，不出现在命令行参数里）。
 * onTty：终端（ferry terminal）的输出，原样的一段文字。
 */
export function spawnFerry(
  args: string[],
  onOut: (line: string) => void,
  onErr: (line: string) => void,
  env: Record<string, string> = {},
  onTty?: (data: string) => void,
): Proc {
  const id = page + ++seq
  let resolve!: (c: number | null) => void
  const done = new Promise<number | null>((r) => (resolve = r))
  const srv = isTauri ? tauriServer() : bridgeServer()
  let cancelDelivered = false
  pending.set(id, { onOut, onErr, onTty, resolve, srv })
  srv.send({ id, op: 'run', args, env }).catch((e) => {
    if (pending.delete(id)) {
      onErr(String(e))
      resolve(-1)
    }
  })
  return {
    done,
    wasCancelDelivered: () => cancelDelivered,
    kill: async (mode, onDelivered) => {
      if (!pending.has(id)) return false
      try {
        await srv.send({ id, op: 'cancel' })
      } catch (e) {
        // 用户主动停止时允许重试。卸载组件等后台清理路径仍按原方式尽力取消，但未送达时不视作已取消。
        if (mode === 'report-failure' && pending.has(id)) throw e
        return false
      }
      cancelDelivered = true
      onDelivered?.()
      // 等它收尾（关闭这次操作的远程命令、上传或构建），最多 5 秒
      await Promise.race([done, new Promise((r) => setTimeout(r, 5000))])
      return true
    },
    post: (op, fields) => {
      if (pending.has(id)) srv.send({ id, op, ...fields }).catch((e) => onErr(String(e)))
    },
  }
}

interface Server {
  send: (msg: unknown) => Promise<void>
}

interface Pending {
  onOut: (l: string) => void
  onErr: (l: string) => void
  onTty?: (data: string) => void
  resolve: (c: number | null) => void
  srv: Server
}

let seq = 0
/** 每个页面的请求编号前缀（浏览器调试时多个页面共用一个 ferry serve） */
const page = Math.random().toString(36).slice(2, 8) + '-'
const pending = new Map<string, Pending>()

/** 处理 ferry serve 的一行输出：{id, outs} / {id, out} / {id, err} / {id, tty} / {id, exit}。 */
function dispatch(raw: string) {
  const line = raw.replace(/\r?\n$/, '')
  if (!line) return
  let m: { id?: string; out?: string; outs?: string[]; err?: string; tty?: string; exit?: number }
  try {
    m = JSON.parse(line)
  } catch {
    console.warn('[ferry serve]', line)
    return
  }
  const p = m.id ? pending.get(m.id) : undefined
  if (!p) return
  if (m.out !== undefined) p.onOut(m.out)
  // stdout 一批几行（日志刷得快时 ferry serve 攒一会儿一起发）
  if (m.outs) for (const l of m.outs) p.onOut(l)
  if (m.err !== undefined) p.onErr(m.err)
  if (m.tty !== undefined) p.onTty?.(m.tty)
  if (m.exit !== undefined) {
    pending.delete(m.id!)
    p.resolve(m.exit)
  }
}

/** 后台进程没了：交给它的操作都按失败结束，下次操作时重新启动。 */
function lost(srv: Server, why: string) {
  for (const [id, p] of pending) {
    if (p.srv !== srv) continue
    pending.delete(id)
    p.onErr(why)
    p.resolve(-1)
  }
}

/**
 * 串行双优先级发帧：始终同一时刻只写一帧且同请求 id 内严格保序；
 * 取消、终端按键、流控与 resize 高优先插队，避免多 MB 的任务历史保存等大帧阻塞交互体验，
 * 同时绝不允许同 id 的控制帧越过尚未发出的 run 帧。
 */
const HIGH_PRIORITY_OPS = new Set(['cancel', 'input', 'flow', 'resize', 'quit'])
export function inOrder(send: (msg: string) => Promise<void>): (msg: unknown) => Promise<void> {
  type QueueItem = { id?: string; seq: number; msg: unknown; resolve: () => void; reject: (e: unknown) => void }
  const high: QueueItem[] = []
  const normal: QueueItem[] = []
  let nextSeq = 0
  let draining = false
  const pickNext = (): QueueItem => {
    for (let i = 0; i < high.length; i++) {
      const item = high[i]
      if (!item.id) return high.splice(i, 1)[0]
      let blocked = false
      for (let j = 0; j < normal.length; j++) {
        if (normal[j].id === item.id && normal[j].seq < item.seq) {
          blocked = true
          break
        }
      }
      if (blocked) continue
      for (let j = 0; j < i; j++) {
        if (high[j].id === item.id) {
          blocked = true
          break
        }
      }
      if (blocked) continue
      return high.splice(i, 1)[0]
    }
    return normal.shift()!
  }
  const drain = async () => {
    if (draining) return
    draining = true
    try {
      while (high.length > 0 || normal.length > 0) {
        const next = pickNext()
        try {
          await send(serveFrame(next.msg))
          next.resolve()
        } catch (e) {
          next.reject(e)
        }
      }
    } finally {
      draining = false
    }
  }
  return (msg) =>
    new Promise<void>((resolve, reject) => {
      const obj = msg && typeof msg === 'object' ? (msg as { op?: unknown; id?: unknown }) : undefined
      const op = obj?.op
      const id = typeof obj?.id === 'string' && obj.id ? obj.id : undefined
      const q = typeof op === 'string' && HIGH_PRIORITY_OPS.has(op) ? high : normal
      q.push({ id, seq: ++nextSeq, msg, resolve, reject })
      void drain()
    })
}

let tauri: Server | undefined
let tauriStop: (() => Promise<void>) | undefined

function tauriServer(): Server {
  if (tauri) return tauri
  const cmd = Command.sidecar('binaries/ferry', ['serve'])
  const child = cmd.spawn()
  let closed!: () => void
  const exited = new Promise<void>((r) => (closed = r))
  let stopping = false
  const srv: Server = {
    send: inOrder(async (msg) => {
      const c = await child
      await c.write(msg + '\n')
    }),
  }
  const gone = (why: string) => {
    if (tauri === srv) {
      tauri = undefined
      tauriStop = undefined
    }
    closed()
    if (stopping) {
      for (const [id, p] of pending) {
        if (p.srv !== srv) continue
        pending.delete(id)
        p.resolve(-1)
      }
      return
    }
    lost(srv, why)
  }
  cmd.stdout.on('data', dispatch)
  cmd.stderr.on('data', (l: string) => console.warn('[ferry serve]', l))
  cmd.on('close', (p) => gone(`ferry 后台进程退出（退出码 ${p.code}），进行中的操作已中断，下次操作会自动重新启动`))
  cmd.on('error', (e) => gone(`ferry 后台进程出错：${e}`))
  child.catch((e) => gone(`无法启动 ferry：${e}`))
  tauri = srv
  tauriStop = async () => {
    stopping = true
    const c = await child.catch(() => undefined)
    if (!c) return
    await srv.send({ id: page + 'quit', op: 'quit' }).catch(() => undefined)
    const done = await Promise.race([
      exited.then(() => true),
      new Promise<boolean>((r) => setTimeout(() => r(false), 2000)),
    ])
    if (!done) await c.kill().catch(() => undefined)
  }
  return srv
}

/** 优雅结束常驻的 ferry serve 后台进程（更新退出前调用，尽快释放 ferry.exe 文件锁）。 */
export async function shutdownFerry(): Promise<void> {
  await tauriStop?.()
}

// 浏览器调试：开发桥接里同样只有一个 ferry serve，这里用一条长连接接收它的全部输出
let bridgeSrv: Server | undefined

function bridgeServer(): Server {
  if (bridgeSrv) return bridgeSrv
  const srv: Server = {
    send: inOrder(async (msg) => {
      await ready
      await bridge('/send', msg, true)
    }),
  }
  let opened!: () => void
  let failReady!: (e: unknown) => void
  let readySettled = false
  const ready = new Promise<void>((res, rej) => {
    opened = res
    failReady = rej
  })
  ready.catch(() => {})
  ;(async () => {
    try {
      const res = await bridge('/events', {})
      readySettled = true
      opened()
      const reader = res.body!.pipeThrough(new TextDecoderStream()).getReader()
      let buf = ''
      for (;;) {
        const { value, done } = await reader.read()
        if (done) break
        buf += value
        let i
        while ((i = buf.indexOf('\n')) >= 0) {
          dispatch(buf.slice(0, i))
          buf = buf.slice(i + 1)
        }
      }
      if (bridgeSrv === srv) bridgeSrv = undefined
      lost(srv, '开发桥接断开')
    } catch (e) {
      if (bridgeSrv === srv) bridgeSrv = undefined
      if (!readySettled) {
        readySettled = true
        failReady(e)
      }
      lost(srv, `开发桥接不可用：${e}（先运行 node scripts/dev-bridge.mjs）`)
    }
  })()
  bridgeSrv = srv
  return srv
}

async function bridge(path: string, body: unknown, encoded = false): Promise<Response> {
  const res = await fetch(BRIDGE + path, {
    method: 'POST',
    headers: { 'content-type': 'application/json', 'x-bridge-token': __BRIDGE_TOKEN__ },
    body: encoded ? body as string : JSON.stringify(body),
  })
  if (!res.ok) throw new Error(await res.text())
  return res
}

// ---------------------------------------------------------------- 配置文件

export async function readConfig(path: string): Promise<string> {
  if (isTauri) return invoke<string>('read_config', { path })
  return (await bridge('/read_config', { path })).json()
}

export async function writeConfig(path: string, content: string): Promise<void> {
  if (isTauri) return invoke('write_config', { path, content })
  await bridge('/write_config', { path, content })
}

/** 桌面端安全保存日志文件（后端限制仅允许 .log / .txt 原子写入，避免 WebKitGTK / WKWebView 拦截 blob: 下载）。 */
export async function saveLogFile(path: string, content: string): Promise<void> {
  if (isTauri) await invoke('save_log_file', { path, content })
}

// ---------------------------------------------------------------- 内置浏览器

/** 内置浏览器的数据（缓存、Cookie、登录状态等）占用多少字节；null = 不能单独统计、清理（macOS、浏览器调试时） */
export async function browserDataUsage(): Promise<number | null> {
  return isTauri ? invoke<number | null>('browser_data_usage') : null
}

export async function clearBrowserData(): Promise<void> {
  if (isTauri) await invoke('browser_clear_data')
}

/** Ferry 界面自己的缓存（网页缓存、脚本编译缓存、显卡缓存）占用多少字节；null = 不能单独统计、清理（macOS、浏览器调试时） */
export async function uiCacheUsage(): Promise<number | null> {
  return isTauri ? invoke<number | null>('ui_cache_usage') : null
}

/** 清除界面缓存，返回清完后还占用多少字节 */
export async function clearUiCache(): Promise<number> {
  return isTauri ? invoke<number>('ui_cache_clear') : 0
}

/** 选择 ferry.yaml（浏览器调试时手工输入路径）。 */
export async function pickConfig(): Promise<string | null> {
  if (!isTauri) return promptPath('ferry.yaml 的绝对路径')
  const picked = await open({
    title: '选择 ferry.yaml',
    multiple: false,
    directory: false,
    filters: [{ name: 'ferry 配置', extensions: ['yaml', 'yml'] }],
  })
  return picked ? String(picked) : null
}

// ---------------------------------------------------------------- 设置存储

const store = isTauri ? new LazyStore('projects.json') : null

export async function storeGet<T>(key: string): Promise<T | undefined> {
  if (store) return store.get<T>(key)
  const v = localStorage.getItem('ferry:' + key)
  return v === null ? undefined : (JSON.parse(v) as T)
}

export async function storeSet(key: string, value: unknown): Promise<void> {
  if (store) {
    await store.set(key, value)
    await store.save()
    return
  }
  localStorage.setItem('ferry:' + key, JSON.stringify(value))
}

// ---------------------------------------------------------------- 其他

/** 浏览器调试时也用应用内的输入弹窗，和桌面版保持相同的主题与排版。 */
async function promptPath(title: string, value = ''): Promise<string | null> {
  const { ElMessageBox } = await import('element-plus')
  try {
    const result = await ElMessageBox.prompt('请输入本机上的路径。', title, { inputValue: value, confirmButtonText: '确定', cancelButtonText: '取消' })
    return result.value
  } catch {
    return null
  }
}

/** 在资源管理器 / Finder 中显示（浏览器调试时不可用）。 */
export async function reveal(path: string): Promise<boolean> {
  if (!isTauri) return false
  const { revealItemInDir } = await import('@tauri-apps/plugin-opener')
  await revealItemInDir(path)
  return true
}

/** 选择文件夹（浏览器调试时手工输入）。 */
/** 选择一个文件（浏览器调试时手工输入路径）；extensions 为空 = 不限类型（私钥这类没有扩展名的文件）。 */
export async function pickFile(title: string, name: string, extensions: string[]): Promise<string | null> {
  if (!isTauri) return promptPath(title)
  const picked = await open({ title, multiple: false, directory: false, filters: extensions.length ? [{ name, extensions }] : undefined })
  return picked ? String(picked) : null
}

/** 选择保存到哪里（浏览器调试时手工输入路径）。 */
export async function pickSaveFile(title: string, defaultName: string, name: string, extensions: string[]): Promise<string | null> {
  if (!isTauri) return promptPath(title, defaultName)
  const picked = await save({ title, defaultPath: defaultName, filters: [{ name, extensions }] })
  return picked ? String(picked) : null
}

export async function pickDir(title: string, defaultPath?: string): Promise<string | null> {
  if (!isTauri) return promptPath(title, defaultPath || '')
  const picked = await open({ title, directory: true, multiple: false, defaultPath: defaultPath || undefined })
  return picked ? String(picked) : null
}

/** 选择多个文件或文件夹（浏览器调试时手工输入，多个用 | 分开）。 */
export async function pickMany(title: string, directory: boolean): Promise<string[]> {
  if (!isTauri) {
    const v = await promptPath(title)
    return v ? v.split('|').map((s) => s.trim()).filter(Boolean) : []
  }
  const picked = await open({ title, directory, multiple: true })
  if (!picked) return []
  return (Array.isArray(picked) ? picked : [picked]).map(String)
}

/**
 * 从资源管理器 / Finder 拖进窗口的文件：hit(x, y) 判断落点（CSS 像素）是否在接收区域内，在就回调 onDrop。
 * 返回取消监听的函数。浏览器调试时不可用。
 */
export async function onFileDrop(hit: (x: number, y: number) => boolean, onDrop: (paths: string[]) => void, onOver?: (over: boolean) => void): Promise<() => void> {
  if (!isTauri) return () => undefined
  const { getCurrentWebview } = await import('@tauri-apps/api/webview')
  return getCurrentWebview().onDragDropEvent((e) => {
    const p = e.payload
    const ratio = window.devicePixelRatio || 1
    if (p.type === 'over' || p.type === 'enter') onOver?.(hit(p.position.x / ratio, p.position.y / ratio))
    else if (p.type === 'leave') onOver?.(false)
    else if (p.type === 'drop') {
      onOver?.(false)
      if (hit(p.position.x / ratio, p.position.y / ratio) && p.paths.length) onDrop(p.paths)
    }
  })
}

/** 桌面版自身的信息。 */
export async function appInfo(): Promise<{ name: string; version: string; tauri: string }> {
  if (!isTauri) return { name: 'Ferry', version: __APP_VERSION__, tauri: '（浏览器调试）' }
  const app = await import('@tauri-apps/api/app')
  return { name: await app.getName(), version: await app.getVersion(), tauri: await app.getTauriVersion() }
}

function isUnsupportedSecretClipError(e: unknown): boolean {
  const msg = e instanceof Error ? e.message : typeof e === 'string' ? e : ''
  return msg.trim().toLowerCase() === 'unsupported'
}

/** 复制密码：Windows 与 macOS 上均标记不进剪贴板历史、不同步到云/通用剪贴板，30 秒后还在剪贴板里就清掉；
 *  仅非 Tauri 浏览器调试或无原生安全剪贴板的平台（后端明确返回 unsupported）回退普通复制，避免安全剪贴板失败时 fail-open 泄露明文。
 *  返回 true = 用了不进历史、会自动清的复制 */
export async function copySecret(text: string): Promise<boolean> {
  if (isTauri) {
    try {
      await invoke('copy_secret', { text })
      return true
    } catch (e) {
      if (!isUnsupportedSecretClipError(e)) {
        throw e instanceof Error ? e : new Error(String(e))
      }
    }
  }
  await navigator.clipboard.writeText(text)
  return false
}

/** 用系统默认浏览器打开网址（http / https；经 Ferry 自己的命令，opener 插件的权限只给 GitHub）。 */
export async function openUrl(url: string): Promise<void> {
  if (!isTauri) {
    window.open(url, '_blank', 'noopener')
    return
  }
  await invoke('open_external', { url })
}

/** 退出 Ferry（更新时安装程序已经启动）；浏览器调试时什么也不做。 */
export async function exitApp(): Promise<void> {
  if (isTauri) await invoke('exit_app')
}

/** 清理安装目录中残留的 ferry.exe.old-*，返回仍被外部进程（如 ferry mcp）占用删不掉的文件名。 */
export async function cleanupOldBinaries(): Promise<string[]> {
  if (!isTauri) return []
  try {
    return await invoke<string[]>('cleanup_old_binaries')
  } catch {
    return []
  }
}
