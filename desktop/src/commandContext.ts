const direct = new Set(['deploy', 'secrets', 'start', 'stop', 'restart', 'rollback', 'status', 'preflight', 'changes', 'app-info', 'app-runtimes', 'server-info', 'speedtest', 'logs', 'backup', 'monitor', 'keygen', 'trust', 'hostkey', 'ai-exec', 'mcp-exec', 'run-job', 'https-renew', 'server-time', 'releases', 'history'])
const softwareActions = new Set(['install', 'start', 'stop', 'restart', 'remove', 'restore', 'upgrade', 'backup', 'logs', 'password'])
const softwareLocal = new Set(['templates', 'template', 'latest', 'lib'])
const portActions = new Set(['open', 'close', 'enable', 'disable', 'persist', 'check', 'install', 'uninstall', 'uninstall-auth', 'uninstall-challenge'])
const selinuxActions = new Set(['status', 'permissive', 'enforcing', 'sync', 'fix'])
const dbConnActions = new Set(['backup', 'dump', 'export', 'import-sql', 'import-csv', 'migrate-run', 'mongo-export', 'native-run'])

export interface CommandDbRequestContext {
  connId?: string
  targetConnId?: string
  worker?: { config: string; target: string }
  via?: { config: string; target: string }
  relay?: boolean
}

/** 桌面版发出的命令所操作的服务器，供任务归属、认证重试和 AI 排查共同使用。 */
export function commandTarget(args: string[]): string | undefined {
  let index: number
  if (direct.has(args[0])) index = 1
  else if (args[0] === 'software') {
    if (softwareLocal.has(args[1])) return undefined
    if (args[1] === 'config' || (args[1] === 'service' && ['get', 'save'].includes(args[2])) || (['jdk', 'runtime'].includes(args[1]) && ['list', 'install', 'remove'].includes(args[2]))) index = 3
    else index = softwareActions.has(args[1]) ? 2 : 1
  } else if (args[0] === 'port') index = portActions.has(args[1]) ? 2 : 1
  else if (args[0] === 'selinux') index = selinuxActions.has(args[1]) ? 2 : 1
  else if (args[0] === 'db' && args[1] === 'native-install-tools') index = 2
  else if (args[0] === 'who') index = args[1] === 'kick' ? 2 : 1
  else if (args[0] === 'files') index = 2
  else return undefined
  const target = args[index]
  return target && !target.startsWith('-') ? target.split(',')[0] : undefined
}

/** 从数据库后台任务参数及 FERRY_DB_REQ 中提取连接 ID 与显式 SSH 隧道上下文。 */
export function commandDbRequestContext(args: string[], env?: Record<string, string>): CommandDbRequestContext | undefined {
  if (args[0] !== 'db') return undefined
  const sub = args[1] ?? ''
  const connId = dbConnActions.has(sub) && args[2] && !args[2].startsWith('-') ? args[2] : undefined
  let targetConnId: string | undefined
  let worker: { config: string; target: string } | undefined
  let via: { config: string; target: string } | undefined
  let relay: boolean | undefined
  const raw = env?.FERRY_DB_REQ
  if (raw) {
    try {
      const req = JSON.parse(raw) as {
        via?: { config?: unknown; target?: unknown }
        migration?: { targetConn?: unknown }
        nativeMigration?: { targetConn?: unknown; relay?: unknown; worker?: { config?: unknown; target?: unknown } }
      }
      if (typeof req?.via?.config === 'string' && typeof req?.via?.target === 'string' && req.via.config && req.via.target) {
        via = { config: req.via.config, target: req.via.target }
      }
      const w = req?.nativeMigration?.worker
      if (typeof w?.config === 'string' && typeof w?.target === 'string' && w.config && w.target) {
        worker = { config: w.config, target: w.target }
      }
      if (typeof req?.nativeMigration?.relay === 'boolean') {
        relay = req.nativeMigration.relay
      }
      const tc = req?.migration?.targetConn ?? req?.nativeMigration?.targetConn
      if (typeof tc === 'string' && tc) targetConnId = tc
    } catch {
      // 忽略非 JSON 或不带隧道字段的请求体
    }
  }
  if (!connId && !targetConnId && !worker && !via) return undefined
  return { connId, targetConnId, worker, via, relay }
}
