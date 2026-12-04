import type { Firewall, FirewallAuth, FirewallItem, FirewallKind, PortInfo, PortProbe, PortReport } from './ferry'

export interface FirewallOption {
  kind: FirewallKind
  name: string
  tagline: string
  desc: string
  manageable: boolean
  canEnable: boolean
  recommended: boolean
  pkgHint: string
  note?: string
}

/** 按服务器软件包管理器返回可安装的防火墙类型（推荐方案排在最前）。 */
export function firewallOptions(pkgMgr?: string): FirewallOption[] {
  const isApt = pkgMgr === 'apt-get'
  const isRpm = pkgMgr === 'dnf' || pkgMgr === 'yum'
  const list: FirewallOption[] = [
    {
      kind: 'firewalld',
      name: 'firewalld',
      tagline: '动态区域防火墙',
      desc: 'RHEL / CentOS / Rocky / Alma 等系统默认方案，支持在 Ferry 里直接放行、关闭端口与防锁死开关。',
      manageable: true,
      canEnable: true,
      recommended: isRpm || !pkgMgr,
      pkgHint: '软件包：firewalld',
    },
    {
      kind: 'ufw',
      name: 'ufw',
      tagline: '简洁主机防火墙',
      desc: 'Ubuntu / Debian 默认方案，规则直观易用，支持在 Ferry 里直接放行、关闭端口与防锁死开关。',
      manageable: true,
      canEnable: true,
      recommended: isApt,
      pkgHint: '软件包：ufw',
      note: isRpm ? 'RPM 系服务器通常需先启用 EPEL 软件源才能安装 ufw。' : undefined,
    },
    {
      kind: 'nftables',
      name: 'nftables',
      tagline: '现代内核防火墙',
      desc: 'Linux 内核新一代高性能防火墙服务（/etc/nftables.conf）；安装后在终端管理规则，Ferry 查看拦截状态。',
      manageable: false,
      canEnable: false,
      recommended: false,
      pkgHint: '软件包：nftables',
    },
    {
      kind: 'iptables',
      name: 'iptables',
      tagline: '传统规则持久化服务',
      desc: '安装系统 iptables 持久化服务，适合已有 iptables 脚本的环境；启用拦截策略后支持在 Ferry 里解析规则并放行/关闭端口。',
      manageable: true,
      canEnable: false,
      recommended: false,
      pkgHint: isApt ? '软件包：iptables-persistent' : '软件包：iptables-services',
    },
  ]
  return list.sort((a, b) => Number(b.recommended) - Number(a.recommended))
}

/** 默认选中的防火墙类型：DEB 系优先 ufw，RPM 系优先 firewalld。 */
export function defaultFirewallKind(pkgMgr?: string): FirewallKind {
  return pkgMgr === 'apt-get' ? 'ufw' : 'firewalld'
}

/** 可通过 Ferry 卸载的防火墙列表。 */
export function uninstallableFirewalls(fw?: Firewall): FirewallItem[] {
  return (fw?.installed ?? []).filter((item) => !!item.uninstall)
}

/** 会与安装新防火墙产生冲突的已安装防火墙。 */
export function blockingInstalledFirewall(fw?: Firewall): FirewallItem | undefined {
  return (fw?.installed ?? []).find((item) => item.active || item.kind === 'firewalld' || item.kind === 'ufw')
}

/** 当前是否允许通过 Ferry 安装防火墙。 */
export function canInstallFirewall(fw?: Firewall): boolean {
  return !!fw?.pkgMgr && !blockingInstalledFirewall(fw)
}

export interface AuthMethodMeta {
  method: FirewallAuth['method']
  badge: string
  label: string
  placeholder: string
  description: string
  isChallenge: boolean
}

/** 卸载认证弹窗的展示文案与模式。 */
export function authMethodMeta(auth: FirewallAuth | undefined, usePasswordFallback: boolean): AuthMethodMeta {
  const who = auth?.user && auth?.host ? `${auth.user}@${auth.host}:${auth.port || 22}` : '当前服务器'
  const effective: FirewallAuth['method'] =
    usePasswordFallback && auth?.canPasswordFallback ? 'ssh-password' : (auth?.method ?? 'ssh-key-challenge')
  switch (effective) {
    case 'sudo-password':
      return {
        method: 'sudo-password',
        badge: 'sudo 密码认证',
        label: '输入 sudo 密码',
        placeholder: `输入 ${who} 的 sudo 密码`,
        description: '本次输入将直接向服务器 sudo 实时校验，不使用已保存的凭据库或会话缓存密码。',
        isChallenge: false,
      }
    case 'ssh-password':
      return {
        method: 'ssh-password',
        badge: 'SSH 登录密码认证',
        label: '输入 SSH 登录密码',
        placeholder: `输入 ${who} 的登录密码`,
        description: '本次输入将建立全新 SSH 握手向服务器实时校验，不使用已保存的凭据库或会话缓存密码。',
        isChallenge: false,
      }
    case 'key-passphrase':
      return {
        method: 'key-passphrase',
        badge: 'SSH 私钥密码认证',
        label: '输入私钥密码',
        placeholder: '输入 SSH 私钥解密密码',
        description: `${auth?.prompt || '请输入 SSH 私钥密码'}。校验时会实时解密私钥并重新认证服务器。`,
        isChallenge: false,
      }
    default:
      return {
        method: 'ssh-key-challenge',
        badge: 'SSH 密钥 + 一次性认证码',
        label: '输入上方 6 位认证码',
        placeholder: '输入服务端签发的 6 位认证码',
        description: `此服务器使用免密 SSH 密钥登录（${who}）。提交时将重新校验当前 SSH 密钥权限并核销服务端一次性认证码。`,
        isChallenge: true,
      }
  }
}

export function firewallKindLabel(kind: string): string {
  switch (kind) {
    case 'firewalld':
      return 'firewalld'
    case 'ufw':
      return 'ufw'
    case 'nftables':
      return 'nftables'
    case 'iptables':
      return 'iptables 持久化服务'
    default:
      return kind
  }
}

export type PortReach = 'open' | 'blocked' | 'partial' | 'local' | 'internal' | 'docker' | 'guarded' | 'idle' | 'unknown'

const isLocalHostAddr = (h: string) => h.startsWith('127.') || h === '[::1]'

export function isLocalOnlyPort(p: PortInfo): boolean {
  return !!p.listen?.length && p.listen.every(isLocalHostAddr)
}

export function portReach(p: PortInfo, fw?: Firewall): PortReach {
  if (!p.listen?.length) return 'idle'
  if (isLocalOnlyPort(p)) return 'local'
  if (p.internal) return 'internal'
  if (p.docker) return p.guard ? 'guarded' : 'docker'
  if (p.firewall === 'blocked') return 'blocked'
  if (p.firewall === 'partial') return 'partial'
  if (p.firewall === 'open' || !fw?.active) return 'open'
  return 'unknown'
}

export function portProbeTip(p: PortInfo, r: PortProbe, fw?: Firewall): string {
  const re = portReach(p, fw)
  if (r.ok) {
    if (re === 'blocked') return `能连上（${r.ms} ms）。防火墙显示拦着它，可能你和服务器在同一个内网、走了别的规则，或者有别的程序放行了`
    if (re === 'unknown') return `从这台电脑能连上（${r.ms} ms）：虽无法从规则静态判定，但实测可达`
    return `从这台电脑能连上（${r.ms} ms）`
  }
  const how = r.why === 'refused' ? '服务器回绝了' : r.why === 'timeout' ? '一直没有回应' : r.msg ?? ''
  if (re === 'blocked') return `连不上（${how}）：防火墙拦着，这是正常的`
  if (re === 'idle' || !p.listen?.length) return `连不上（${how}）：没有程序在监听这个端口`
  if (re === 'unknown') {
    if (r.why === 'timeout') return `连不上（${how}）：可能被服务器本机防火墙（${fw?.kind || '规则'}）或云服务商的安全组挡住了`
    return `连不上（${how}）：可能被服务器防火墙拒绝或中间网络拦截`
  }
  if (r.why === 'timeout') return `连不上（${how}）：服务器上已经放行了，多半是云服务商的安全组没放行，或者中间还有别的防火墙`
  return `连不上（${how}）`
}

export interface PortSummaryCounts {
  fw: Firewall
  listening: number
  open: number
  blocked: number
  unknown: number
  attention: number
  why: string
}

export function summarizePorts(report: PortReport | undefined, risky?: Record<number, string>): PortSummaryCounts | null {
  if (!report) return null
  const fw = report.firewall
  const list = report.ports ?? []
  const isOpen = (p: PortInfo) => !!p.listen?.length && ['open', 'docker', 'partial'].includes(portReach(p, fw))
  const isBlocked = (p: PortInfo) => !!p.listen?.length && ['blocked', 'guarded'].includes(portReach(p, fw))
  const isUnknown = (p: PortInfo) => !!p.listen?.length && portReach(p, fw) === 'unknown'
  const isRiskyExposed = (p: PortInfo) => (isOpen(p) || isUnknown(p)) && !!risky?.[p.port]
  const isDockerOpen = (p: PortInfo) => isOpen(p) && !!p.docker
  const isIdle = (p: PortInfo) => !p.listen?.length && p.firewall === 'open'
  const needsAttention = (p: PortInfo) => isRiskyExposed(p) || isDockerOpen(p) || isIdle(p) || !!p.temp

  const listening = list.filter((p) => p.listen?.length).length
  const open = list.filter(isOpen).length
  const blocked = list.filter(isBlocked).length
  const unknown = list.filter(isUnknown).length
  const riskyOpen = list.filter((p) => isOpen(p) && !!risky?.[p.port]).length
  const riskyUnknown = list.filter((p) => isUnknown(p) && !!risky?.[p.port]).length
  const docker = list.filter(isDockerOpen).length
  const idle = list.filter(isIdle).length
  const temp = list.filter((p) => p.temp).length

  const why = [
    riskyOpen ? `${riskyOpen} 个不宜对外的端口开着` : '',
    riskyUnknown ? `${riskyUnknown} 个不宜对外端口状态未知` : '',
    docker ? `${docker} 个 Docker 端口对外开放` : '',
    idle ? `${idle} 个放行了没人用` : '',
    temp ? `${temp} 个重启后失效` : '',
  ]
    .filter(Boolean)
    .join('，')

  return {
    fw,
    listening,
    open,
    blocked,
    unknown,
    attention: list.filter(needsAttention).length,
    why,
  }
}

export function validatePortSpecInput(raw: string): { ok: boolean; spec?: string; isRange?: boolean; error?: string } {
  const s = raw.trim()
  if (!s) return { ok: false, error: '请输入端口号或端口范围（如 8080 或 8000-8100）' }
  const m = /^(\d{1,5})(?:-(\d{1,5}))?$/.exec(s)
  if (!m) return { ok: false, error: '格式不对：请写单个端口（如 8080）或范围（如 8000-8100）' }
  const lo = Number(m[1])
  const hi = m[2] ? Number(m[2]) : lo
  if (lo < 1 || hi > 65535 || lo > hi) return { ok: false, error: '端口范围必须是 1～65535，且起始端口不能大于结束端口' }
  return { ok: true, spec: hi > lo ? `${lo}-${hi}` : String(lo), isRange: hi > lo }
}

export function validateSourceCidrInput(raw: string): { ok: boolean; normalized?: string; error?: string } {
  const s = raw.trim()
  if (!s) return { ok: true, normalized: '' }
  if (/\s|[;'"`$|&<>\\()]/.test(s)) return { ok: false, error: '来源地址包含非法字符' }
  const v4 = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?:\/(\d{1,2}))?$/.exec(s)
  if (v4) {
    const octets = [Number(v4[1]), Number(v4[2]), Number(v4[3]), Number(v4[4])]
    if (octets.some((n) => n > 255)) return { ok: false, error: 'IPv4 地址每段不能超过 255' }
    if (v4[5] !== undefined) {
      const mask = Number(v4[5])
      if (mask === 0) return { ok: false, error: '/0 表示全部地址，放行全部来源请直接选择「所有地址」' }
      if (mask < 1 || mask > 32) return { ok: false, error: 'IPv4 掩码必须在 1～32 之间' }
    }
    return { ok: true, normalized: s }
  }
  const v6 = /^([0-9a-fA-F:]+)(?:\/(\d{1,3}))?$/.exec(s)
  if (v6 && s.includes(':')) {
    if (v6[2] !== undefined) {
      const mask = Number(v6[2])
      if (mask === 0) return { ok: false, error: '/0 表示全部地址，放行全部来源请直接选择「所有地址」' }
      if (mask < 1 || mask > 128) return { ok: false, error: 'IPv6 掩码必须在 1～128 之间' }
    }
    return { ok: true, normalized: s }
  }
  return { ok: false, error: '请输入合法 IP 或网段（如 192.168.1.5 或 10.0.0.0/8）' }
}
