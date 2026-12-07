import type { ServerInfo, ServerMount } from './ferry'

export const usagePercent = (used: number, total: number): number | undefined => total > 0 ? Math.min(100, Math.max(0, used / total * 100)) : undefined
export const percentText = (value: number | null | undefined): string => value == null ? '—' : `${value.toFixed(1)}%`
export const usageClass = (value: number | null | undefined): string => value == null ? 'off' : value >= 90 ? 'bad' : value >= 80 ? 'warn' : 'ok'

export function capacity(n: number): string {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let i = 0
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++ }
  return `${n.toFixed(i > 1 ? 2 : 0)} ${units[i]}`
}

export function uptimeText(seconds: number): string {
  const days = Math.floor(seconds / 86400)
  const hours = Math.floor(seconds % 86400 / 3600)
  const minutes = Math.floor(seconds % 3600 / 60)
  return days ? `${days} 天 ${hours} 小时` : hours ? `${hours} 小时 ${minutes} 分钟` : `${minutes} 分钟`
}

export function serverClockText(unixMillis: number, offsetMinutes: number): string {
  const clock = new Date(unixMillis + offsetMinutes * 60_000)
  return Number.isNaN(clock.getTime()) ? '—' : clock.toISOString().slice(0, -5).replace('T', ' ')
}

export function clockSkewText(millis: number): string {
  if (Math.abs(millis) < 1000) return '时差 < 1 秒'
  const seconds = Math.round(Math.abs(millis) / 1000)
  return `比本机${millis > 0 ? '快' : '慢'} ${seconds < 60 ? `${seconds} 秒` : uptimeText(seconds)}`
}

export function visibleMounts(mounts: ServerMount[], temporary: boolean): ServerMount[] {
  return mounts.filter((m) => temporary || !m.temporary || m.path === '/')
}

// CPU 使用率是多久内的平均：第一次读约 1 秒，之后是和上次读的这段时间
function cpuWindow(sec?: number): string {
  if (!sec || sec <= 1) return '约 1 秒内平均'
  return sec < 90 ? `近 ${Math.round(sec)} 秒平均` : `近 ${Math.round(sec / 60)} 分钟平均`
}

export function serverInfoCards(r?: ServerInfo) {
  const mem = r ? usagePercent(r.memory.used, r.memory.total) : undefined
  const swap = r ? usagePercent(r.swap.used, r.swap.total) : undefined
  const disks = r ? visibleMounts(r.mounts, false).filter((m) => m.usage != null) : []
  const highest = disks.reduce<ServerMount | undefined>((a, b) => !a || b.usage! > a.usage! ? b : a, undefined)
  return [
    { label: 'CPU 使用率', num: percentText(r?.cpu.usage), cls: usageClass(r?.cpu.usage), sub: r?.cpu.cores ? `${r.cpu.cores} 个逻辑 CPU · ${cpuWindow(r.cpu.window)}` : 'CPU 信息未读取' },
    { label: '内存使用率', num: percentText(mem), cls: usageClass(mem), sub: r?.memory.total ? `${capacity(r.memory.used)} / ${capacity(r.memory.total)}` : '内存信息未读取' },
    { label: 'Swap 使用率', num: r?.memory.total && !r.swap.total ? '未启用' : percentText(swap), cls: usageClass(swap), sub: r?.swap.total ? `${capacity(r.swap.used)} / ${capacity(r.swap.total)}` : '交换空间' },
    { label: '磁盘最高使用率', num: percentText(highest?.usage), cls: usageClass(highest?.usage), sub: highest?.path ?? '挂载点信息未读取', title: highest?.path },
  ]
}
