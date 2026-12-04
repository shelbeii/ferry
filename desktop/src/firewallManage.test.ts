import { describe, expect, it } from 'vitest'
import {
  authMethodMeta,
  blockingInstalledFirewall,
  canInstallFirewall,
  defaultFirewallKind,
  firewallOptions,
  portProbeTip,
  portReach,
  summarizePorts,
  uninstallableFirewalls,
  validatePortSpecInput,
  validateSourceCidrInput,
} from './firewallManage'
import type { Firewall, PortInfo, PortReport } from './ferry'

describe('防火墙安装与卸载辅助逻辑', () => {
  it('按软件包管理器排序并推荐合适的防火墙类型', () => {
    const rpm = firewallOptions('dnf')
    expect(rpm[0].kind).toBe('firewalld')
    expect(rpm[0].recommended).toBe(true)
    expect(rpm.find((o) => o.kind === 'ufw')?.note).toContain('EPEL')
    expect(rpm.find((o) => o.kind === 'iptables')?.pkgHint).toContain('iptables-services')
    expect(defaultFirewallKind('dnf')).toBe('firewalld')

    const deb = firewallOptions('apt-get')
    expect(deb[0].kind).toBe('ufw')
    expect(deb[0].recommended).toBe(true)
    expect(deb.find((o) => o.kind === 'iptables')?.pkgHint).toContain('iptables-persistent')
    expect(defaultFirewallKind('apt-get')).toBe('ufw')
  })

  it('判断安装可用性与冲突状态', () => {
    const emptyRpm: Firewall = { active: false, manage: false, pkgMgr: 'dnf' }
    expect(canInstallFirewall(emptyRpm)).toBe(true)
    expect(uninstallableFirewalls(emptyRpm)).toEqual([])

    const noPkg: Firewall = { active: false, manage: false }
    expect(canInstallFirewall(noPkg)).toBe(false)

    const hasFwd: Firewall = {
      kind: 'firewalld',
      active: false,
      manage: false,
      pkgMgr: 'dnf',
      installed: [{ kind: 'firewalld', active: false, uninstall: true }],
    }
    expect(blockingInstalledFirewall(hasFwd)?.kind).toBe('firewalld')
    expect(canInstallFirewall(hasFwd)).toBe(false)
    expect(uninstallableFirewalls(hasFwd)).toHaveLength(1)

    // 仅安装了未启用的 nftables：既允许卸载，也允许继续安装 firewalld / ufw
    const inactiveNft: Firewall = {
      kind: 'nftables',
      active: false,
      manage: false,
      pkgMgr: 'apt-get',
      installed: [{ kind: 'nftables', active: false, uninstall: true }],
    }
    expect(canInstallFirewall(inactiveNft)).toBe(true)
    expect(uninstallableFirewalls(inactiveNft)).toHaveLength(1)
  })

  it('按认证方式生成正确的卸载认证文案并支持免密密钥切换密码认证', () => {
    const sudoMeta = authMethodMeta({ method: 'sudo-password', prompt: 'sudo', user: 'suidao3', host: '41.68.221.85', port: 22 }, false)
    expect(sudoMeta.method).toBe('sudo-password')
    expect(sudoMeta.isChallenge).toBe(false)
    expect(sudoMeta.badge).toBe('sudo 密码认证')

    const keyAuth = { method: 'ssh-key-challenge' as const, prompt: 'key', user: 'root', host: '10.0.0.1', port: 22, canPasswordFallback: true }
    expect(authMethodMeta(keyAuth, false).isChallenge).toBe(true)
    const fallback = authMethodMeta(keyAuth, true)
    expect(fallback.method).toBe('ssh-password')
    expect(fallback.isChallenge).toBe(false)

    // 不允许降级/切换非 fallback 目标
    const sshPw = { method: 'ssh-password' as const, prompt: 'pw', user: 'root', host: '10.0.0.1', port: 22 }
    expect(authMethodMeta(sshPw, true).method).toBe('ssh-password')
  })

  it('在 unknown 状态下准确汇总端口与风险提示，且超时测试不误报服务器已放行', () => {
    const fw: Firewall = { kind: 'nftables', active: true, manage: false, uncertain: true }
    const ports: PortInfo[] = [
      { port: 27310, proto: 'tcp', listen: ['*'], process: 'treesync-node', firewall: '' },
      { port: 8719, proto: 'tcp', listen: ['*'], process: 'java', firewall: '' },
      { port: 6379, proto: 'tcp', listen: ['127.0.0.1'], process: 'redis-server', firewall: '' },
    ]
    const report: PortReport = { firewall: fw, ports }
    expect(portReach(ports[0], fw)).toBe('unknown')
    expect(portReach(ports[2], fw)).toBe('local')

    const sum = summarizePorts(report, { 8719: 'Sentinel 客户端端口' })
    expect(sum?.listening).toBe(3)
    expect(sum?.open).toBe(0)
    expect(sum?.unknown).toBe(2)
    expect(sum?.attention).toBe(1)
    expect(sum?.why).toContain('状态未知')

    // unknown 状态本机测试超时不应谎称“服务器上已经放行了”；实测能连上时应明确提示虽无法静态判定但实测可达
    const tip = portProbeTip(ports[0], { port: 27310, ok: false, ms: 3000, why: 'timeout' }, fw)
    expect(tip).not.toContain('服务器上已经放行了')
    expect(tip).toContain('防火墙')
    const okTip = portProbeTip(ports[0], { port: 27310, ok: true, ms: 12 }, fw)
    expect(okTip).toContain('实测可达')
    expect(okTip).not.toContain('防火墙显示拦着')
  })

  it('校验手动放行端口范围与来源 IP/CIDR 输入', () => {
    expect(validatePortSpecInput('8080')).toEqual({ ok: true, spec: '8080', isRange: false })
    expect(validatePortSpecInput('8000-8100')).toEqual({ ok: true, spec: '8000-8100', isRange: true })
    expect(validatePortSpecInput('9000-8000').ok).toBe(false)
    expect(validatePortSpecInput('70000').ok).toBe(false)

    expect(validateSourceCidrInput('10.0.0.0/8')).toEqual({ ok: true, normalized: '10.0.0.0/8' })
    expect(validateSourceCidrInput('192.168.1.5')).toEqual({ ok: true, normalized: '192.168.1.5' })
    expect(validateSourceCidrInput('2001:db8::/32')).toEqual({ ok: true, normalized: '2001:db8::/32' })
    expect(validateSourceCidrInput('0.0.0.0/0').ok).toBe(false)
    expect(validateSourceCidrInput('999.1.1.1').ok).toBe(false)
    expect(validateSourceCidrInput('10.0.0.1;rm').ok).toBe(false)
  })
})
