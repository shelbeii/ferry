import type { SELinuxBlock, SELinuxFixSpec, SELinuxStatus } from './ferry'

export type SELinuxActionKind = 'permissive' | 'apply-fix' | 'sync-config' | 'enforcing'

export interface SELinuxSummaryView {
  present: boolean
  label: string
  tagType: 'danger' | 'warning' | 'success' | 'info'
  mismatchText: string
  needsAttention: boolean
}

/** 汇总服务器信息页/面板上的 SELinux 状态展示与错配提示。 */
export function selinuxSummary(st?: SELinuxStatus | null): SELinuxSummaryView {
  if (!st || (!st.runtime && !st.config)) {
    return { present: false, label: '未启用 / 无 SELinux', tagType: 'info', mismatchText: '', needsAttention: false }
  }
  const rt = st.runtime || 'Disabled'
  if (st.mismatch) {
    if (st.mismatchKind === 'reboot-enforcing') {
      return {
        present: true,
        label: `${rt}（重启后将恢复 Enforcing）`,
        tagType: 'danger',
        mismatchText: `当前运行态为 ${rt}，但 ${st.configPath || '/etc/selinux/config'} 仍为 SELINUX=enforcing；服务器重启后会自动恢复拦截，可能导致服务与软件自启失败。`,
        needsAttention: true,
      }
    }
    if (st.mismatchKind === 'lsm-inactive-enforcing') {
      return {
        present: true,
        label: `${rt}（配置文件仍为 enforcing）`,
        tagType: 'warning',
        mismatchText: `当前内核未激活 SELinux LSM（常规重启不会生效），但 ${st.configPath || '/etc/selinux/config'} 写着 SELINUX=enforcing；未来升级内核或改 GRUB 时可能意外开启。`,
        needsAttention: true,
      }
    }
    return {
      present: true,
      label: `${rt}（配置为 ${st.config}）`,
      tagType: 'warning',
      mismatchText: `运行态（${rt}）与重启配置（${st.config}）不一致，重启后模式会改变。`,
      needsAttention: true,
    }
  }
  if (rt === 'Enforcing') {
    return { present: true, label: 'Enforcing（强制拦截）', tagType: 'warning', mismatchText: '', needsAttention: false }
  }
  if (rt === 'Permissive') {
    return { present: true, label: 'Permissive（仅记录不拦截）', tagType: 'success', mismatchText: '', needsAttention: false }
  }
  return { present: true, label: 'Disabled（已关闭）', tagType: 'info', mismatchText: '', needsAttention: false }
}

const CAUSE_TITLES: Record<string, string> = {
  'env-file-denied': 'systemd 读取环境变量文件被 SELinux 拦截',
  'exec-denied': 'systemd 执行启动程序被 SELinux 拦截（203/EXEC）',
  'port-denied': '服务监听端口被 SELinux 拦截',
  'dir-denied': 'systemd 启动或访问目录被 SELinux 拦截',
  'missing-label': '启动程序缺少必需的 SELinux 标签',
  'runtime-avc': '服务运行时访问被 SELinux 拦截',
}

export function selinuxCauseTitle(cause?: string): string {
  return (cause && CAUSE_TITLES[cause]) || '操作被 SELinux 安全策略拦截'
}

export function hasSELinuxFix(fix?: SELinuxFixSpec | null): boolean {
  if (!fix) return false
  return Boolean(
    fix.execPaths?.length ||
      fix.envPaths?.length ||
      fix.fileDirs?.length ||
      fix.ports?.length ||
      fix.booleans?.length,
  )
}

/** 把精细策略修复规格转为清晰可读的预览列表。 */
export function selinuxFixLines(fix?: SELinuxFixSpec | null): string[] {
  if (!fix) return []
  const lines: string[] = []
  for (const p of fix.execPaths ?? []) lines.push(`启动程序 ${p} → 设为可执行标签 bin_t`)
  for (const p of fix.envPaths ?? []) lines.push(`环境变量文件 ${p} → 设为 etc_t（systemd 可读）`)
  for (const d of fix.fileDirs ?? []) lines.push(`目录 ${d.path}（递归）→ 设为 ${d.type}`)
  for (const pr of fix.ports ?? []) lines.push(`端口 ${pr.port}/${pr.proto || 'tcp'} → 设为 ${pr.type}`)
  for (const b of fix.booleans ?? []) lines.push(`持久化开启 SELinux 布尔项 ${b}`)
  return lines
}

/** 根据阻碍诊断与服务器当前状态，选出默认推荐的快捷处理方式。 */
export function defaultSELinuxAction(block?: SELinuxBlock | null, status?: SELinuxStatus | null): SELinuxActionKind {
  const st = status ?? block?.status
  if (block) {
    if (block.recommend === 'apply-fix' && hasSELinuxFix(block.fix)) return 'apply-fix'
    if (block.recommend === 'sync-config' && st?.mismatch) return 'sync-config'
    return 'permissive'
  }
  if (st?.mismatch) return 'sync-config'
  if (st?.runtime === 'Enforcing') return 'permissive'
  return 'permissive'
}

/** 构造调用 ferry selinux CLI 的参数数组。 */
export function selinuxCommandArgs(
  action: SELinuxActionKind,
  target: string,
  config: string,
  opts?: { persist?: boolean; fix?: SELinuxFixSpec; allowChanges?: boolean; yes?: boolean },
): string[] {
  const base = (sub: string) => ['selinux', sub, target, '-c', config, ...(opts?.yes ? ['-y'] : [])]
  switch (action) {
    case 'permissive':
      return [...base('permissive'), ...(opts?.persist === false ? ['--temp'] : [])]
    case 'enforcing':
      return [...base('enforcing'), ...(opts?.persist === false ? ['--temp'] : [])]
    case 'sync-config':
      return base('sync')
    case 'apply-fix':
      return [
        ...base('fix'),
        '--spec',
        JSON.stringify(opts?.fix ?? {}),
        ...(opts?.allowChanges ? ['--allow-changes'] : []),
      ]
  }
}

export interface InstallSELinuxNotice {
  type: 'warning' | 'info'
  title: string
  detail: string
  actionLabel: string
  suggestOpt: boolean
}

/** 安装软件表单的事前 SELinux 提醒（错配告警优先于 /home + Enforcing 提醒）。 */
export function installSELinuxNotice(status?: SELinuxStatus | null, installDir?: string): InstallSELinuxNotice | null {
  if (!status) return null
  if (status.mismatch && status.mismatchKind === 'reboot-enforcing') {
    return {
      type: 'warning',
      title: `检测到 SELinux 重启隐患：当前为 ${status.runtime}，但 ${status.configPath || '/etc/selinux/config'} 仍为 enforcing`,
      detail: '现在安装软件会自动跳过 SELinux 打标，服务器一旦重启就会恢复 Enforcing，极可能导致已装软件自启失败。建议先一键同步配置。',
      actionLabel: '一键同步配置',
      suggestOpt: false,
    }
  }
  if (status.runtime === 'Enforcing') {
    const inHome = Boolean(installDir && /^\/home(\/|$)/.test(installDir.trim()))
    if (inHome) {
      return {
        type: 'warning',
        title: 'SELinux 为 Enforcing，装到 /home 下极易被拦截',
        detail: status.strictInit
          ? '该系统（如 openEuler）对 systemd（init_t）策略很严，/home 下默认是 user_home_t，程序执行、读取 ferry.env 与连接端口都可能失败；建议换到 /opt 或先将 SELinux 切换为 Permissive（持久化）。'
          : '/home 下文件默认是 user_home_t，systemd 执行程序或读取环境文件可能报 203/EXEC 或 Permission denied；建议换到 /opt 或先调整 SELinux。',
        actionLabel: '处理 SELinux',
        suggestOpt: true,
      }
    }
    if (status.strictInit) {
      return {
        type: 'info',
        title: '服务器开启了 SELinux（Enforcing）',
        detail: '如安装后启动仍被策略拦截，Ferry 会自动弹出快捷处理窗口（可一键切换为持久化 Permissive 或补齐标签）。',
        actionLabel: '处理 SELinux',
        suggestOpt: false,
      }
    }
  }
  return null
}
