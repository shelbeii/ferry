import { describe, expect, it } from 'vitest'
import {
  defaultSELinuxAction,
  hasSELinuxFix,
  installSELinuxNotice,
  selinuxCauseTitle,
  selinuxCommandArgs,
  selinuxFixLines,
  selinuxSummary,
} from './selinux'
import type { SELinuxBlock, SELinuxStatus } from './ferry'

describe('SELinux 前端辅助逻辑', () => {
  it('selinuxSummary 正确区分无 SELinux、各类错配与正常状态', () => {
    expect(selinuxSummary(undefined)).toMatchObject({ present: false, needsAttention: false, tagType: 'info' })

    const rebootEnf = selinuxSummary({
      runtime: 'Permissive',
      config: 'enforcing',
      configPath: '/etc/selinux/config',
      lsmActive: true,
      mismatch: true,
      mismatchKind: 'reboot-enforcing',
    })
    expect(rebootEnf.present).toBe(true)
    expect(rebootEnf.needsAttention).toBe(true)
    expect(rebootEnf.tagType).toBe('danger')
    expect(rebootEnf.mismatchText).toContain('重启后会自动恢复拦截')

    const lsmInactive = selinuxSummary({
      runtime: 'Disabled',
      config: 'enforcing',
      lsmActive: false,
      mismatch: true,
      mismatchKind: 'lsm-inactive-enforcing',
    })
    expect(lsmInactive.needsAttention).toBe(true)
    expect(lsmInactive.tagType).toBe('warning')
    expect(lsmInactive.mismatchText).toContain('升级内核或改 GRUB')

    expect(selinuxSummary({ runtime: 'Enforcing', config: 'enforcing' })).toMatchObject({
      present: true,
      needsAttention: false,
      tagType: 'warning',
    })
    expect(selinuxSummary({ runtime: 'Permissive', config: 'permissive' })).toMatchObject({
      present: true,
      needsAttention: false,
      tagType: 'success',
    })
  })

  it('selinuxCauseTitle 与 selinuxFixLines 清晰呈现阻塞原因与精细规则', () => {
    expect(selinuxCauseTitle('env-file-denied')).toContain('环境变量文件')
    expect(selinuxCauseTitle('exec-denied')).toContain('203/EXEC')
    expect(selinuxCauseTitle('unknown-cause')).toContain('SELinux')

    expect(hasSELinuxFix(undefined)).toBe(false)
    expect(hasSELinuxFix({})).toBe(false)
    const fix = {
      execPaths: ['/home/ferry-software/redis/bin/redis-server'],
      envPaths: ['/home/ferry-software/minio/ferry.env'],
      fileDirs: [{ path: '/opt/ferry-software/redis', type: 'redis_var_lib_t' }],
      ports: [{ port: 8088, proto: 'tcp', type: 'http_port_t' }],
      booleans: ['httpd_can_network_connect'],
    }
    expect(hasSELinuxFix(fix)).toBe(true)
    const lines = selinuxFixLines(fix)
    expect(lines).toHaveLength(5)
    expect(lines[0]).toContain('bin_t')
    expect(lines[1]).toContain('etc_t')
    expect(lines[2]).toContain('redis_var_lib_t')
    expect(lines[3]).toContain('8088/tcp')
    expect(lines[4]).toContain('httpd_can_network_connect')
  })

  it('defaultSELinuxAction 根据诊断建议与服务器状态选出默认项', () => {
    const enStatus: SELinuxStatus = { runtime: 'Enforcing', config: 'enforcing', lsmActive: true }
    const blockWithFix: SELinuxBlock = {
      cause: 'env-file-denied',
      summary: 'env denied',
      status: enStatus,
      fix: { envPaths: ['/opt/app/ferry.env'] },
      recommend: 'apply-fix',
    }
    expect(defaultSELinuxAction(blockWithFix, enStatus)).toBe('apply-fix')
    expect(defaultSELinuxAction({ ...blockWithFix, recommend: 'permissive' }, enStatus)).toBe('permissive')
    expect(defaultSELinuxAction({ ...blockWithFix, fix: undefined }, enStatus)).toBe('permissive')
    expect(defaultSELinuxAction(undefined, { runtime: 'Permissive', config: 'enforcing', mismatch: true, mismatchKind: 'reboot-enforcing' })).toBe('sync-config')
    expect(defaultSELinuxAction(undefined, enStatus)).toBe('permissive')
  })

  it('selinuxCommandArgs 正确拼装各子命令参数', () => {
    expect(selinuxCommandArgs('permissive', 'prod', 'ferry.yaml', { persist: true, yes: true })).toEqual([
      'selinux', 'permissive', 'prod', '-c', 'ferry.yaml', '-y',
    ])
    expect(selinuxCommandArgs('permissive', 'prod', 'ferry.yaml', { persist: false })).toEqual([
      'selinux', 'permissive', 'prod', '-c', 'ferry.yaml', '--temp',
    ])
    expect(selinuxCommandArgs('enforcing', 'prod', 'ferry.yaml', { persist: true })).toEqual([
      'selinux', 'enforcing', 'prod', '-c', 'ferry.yaml',
    ])
    expect(selinuxCommandArgs('sync-config', 'prod', 'ferry.yaml')).toEqual([
      'selinux', 'sync', 'prod', '-c', 'ferry.yaml',
    ])
    expect(
      selinuxCommandArgs('apply-fix', 'prod', 'ferry.yaml', {
        fix: { envPaths: ['/home/a/ferry.env'] },
        allowChanges: true,
        yes: true,
      }),
    ).toEqual([
      'selinux', 'fix', 'prod', '-c', 'ferry.yaml', '-y', '--spec', '{"envPaths":["/home/a/ferry.env"]}', '--allow-changes',
    ])
  })

  it('installSELinuxNotice 优先提示重启错配，其次提示 /home + Enforcing 与 StrictInit', () => {
    expect(installSELinuxNotice(undefined, '/opt/ferry-software')).toBeNull()

    const mismatch = installSELinuxNotice(
      { runtime: 'Permissive', config: 'enforcing', mismatch: true, mismatchKind: 'reboot-enforcing' },
      '/opt/ferry-software',
    )
    expect(mismatch?.type).toBe('warning')
    expect(mismatch?.actionLabel).toBe('一键同步配置')
    expect(mismatch?.suggestOpt).toBe(false)
    expect(mismatch?.title).toContain('重启隐患')

    const homeEnf = installSELinuxNotice(
      { runtime: 'Enforcing', config: 'enforcing', strictInit: true },
      '/home/ferry-software',
    )
    expect(homeEnf?.type).toBe('warning')
    expect(homeEnf?.actionLabel).toBe('处理 SELinux')
    expect(homeEnf?.suggestOpt).toBe(true)
    expect(homeEnf?.detail).toContain('openEuler')

    const optStrict = installSELinuxNotice(
      { runtime: 'Enforcing', config: 'enforcing', strictInit: true },
      '/opt/ferry-software',
    )
    expect(optStrict?.type).toBe('info')
    expect(optStrict?.suggestOpt).toBe(false)

    expect(installSELinuxNotice({ runtime: 'Permissive', config: 'permissive' }, '/home/ferry-software')).toBeNull()
  })
})
