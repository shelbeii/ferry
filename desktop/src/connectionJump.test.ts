import { describe, expect, it } from 'vitest'
import {
  connectionEndpoint,
  describeJumpInput,
  filterJumpSuggestions,
  jumpToString,
  resolveJumpPayload,
} from './connectionJump'
import type { Connection } from './ferry'

const sampleConns: Connection[] = [
  {
    name: 'Administrator-192.168.1.10',
    title: 'Windows 跳板机',
    host: '192.168.1.10',
    port: 22,
    user: 'Administrator',
    auth: 'password',
    identityFile: '',
    hostKey: '',
  },
  {
    name: 'ops-10.0.0.5',
    title: '二跳堡垒机',
    host: '10.0.0.5',
    port: 2222,
    user: 'ops',
    auth: 'key',
    identityFile: '~/.ssh/id_ed25519',
    hostKey: '',
  },
  {
    name: 'root-10.0.1.20',
    title: '内网 Linux',
    host: '10.0.1.20',
    port: 22,
    user: 'root',
    auth: 'password',
    identityFile: '',
    hostKey: '',
  },
]

describe('连接跳板机选择与提示逻辑', () => {
  it('正确转换不同形态的 jump 配置与地址摘要', () => {
    expect(jumpToString(undefined)).toBe('')
    expect(jumpToString('Administrator-192.168.1.10')).toBe('Administrator-192.168.1.10')
    expect(jumpToString({ ref: 'ops-10.0.0.5' })).toBe('ops-10.0.0.5')
    expect(jumpToString({ host: '10.0.0.9', user: 'admin', port: 2200 })).toBe('admin@10.0.0.9:2200')
    expect(jumpToString({ host: '10.0.0.9' })).toBe('root@10.0.0.9')

    expect(connectionEndpoint(sampleConns[0])).toBe('Administrator@192.168.1.10')
    expect(connectionEndpoint(sampleConns[1])).toBe('ops@10.0.0.5:2222')
  })

  it('过滤自身并按名称/内部名/IP 筛选候选，支持已有精确值展开改选与多跳逗号补全', () => {
    const allForLinux = filterJumpSuggestions(sampleConns, '', 'root-10.0.1.20')
    expect(allForLinux.map((x) => x.name)).toEqual(['Administrator-192.168.1.10', 'ops-10.0.0.5'])
    expect(allForLinux[0]).toMatchObject({
      value: 'Administrator-192.168.1.10',
      title: 'Windows 跳板机',
      endpoint: 'Administrator@192.168.1.10',
      authLabel: '密码',
    })

    // 按中文备注名与 IP 模糊匹配
    expect(filterJumpSuggestions(sampleConns, 'Windows', 'root-10.0.1.20').map((x) => x.name)).toEqual([
      'Administrator-192.168.1.10',
    ])
    expect(filterJumpSuggestions(sampleConns, '10.0.0.5', 'root-10.0.1.20').map((x) => x.name)).toEqual([
      'ops-10.0.0.5',
    ])

    // 已经填了精确内部名时聚焦下拉仍展示全部候选，方便直接改选
    expect(
      filterJumpSuggestions(sampleConns, 'Administrator-192.168.1.10', 'root-10.0.1.20').map((x) => x.name),
    ).toEqual(['Administrator-192.168.1.10', 'ops-10.0.0.5'])

    // 多跳逗号末段补全：自动排除已选的第一跳，并保留第一跳前缀
    const secondHop = filterJumpSuggestions(sampleConns, 'Administrator-192.168.1.10,', 'root-10.0.1.20')
    expect(secondHop.map((x) => x.value)).toEqual(['Administrator-192.168.1.10,ops-10.0.0.5'])
  })

  it('按输入内容生成清晰的底部提示', () => {
    expect(describeJumpInput('', sampleConns, 'root-10.0.1.20').kind).toBe('empty')
    expect(describeJumpInput('', [sampleConns[2]], 'root-10.0.1.20').text).toContain('先将其保存为连接')

    const saved = describeJumpInput('Administrator-192.168.1.10', sampleConns, 'root-10.0.1.20')
    expect(saved.kind).toBe('saved')
    expect(saved.text).toContain('Windows 跳板机')
    expect(saved.text).toContain('密码')

    const multi = describeJumpInput('Administrator-192.168.1.10, ops-10.0.0.5', sampleConns, 'root-10.0.1.20')
    expect(multi.kind).toBe('saved')
    expect(multi.text).toContain('→')

    const mixed = describeJumpInput('Administrator-192.168.1.10, root@10.0.2.1:22', sampleConns, 'root-10.0.1.20')
    expect(mixed.kind).toBe('mixed')

    const addr = describeJumpInput('Administrator@192.168.1.10:22', sampleConns, 'root-10.0.1.20')
    expect(addr.kind).toBe('address')
    expect(addr.text).toContain('默认私钥')
  })

  it('未改动对象形式的原 jump 配置时保留完整对象，改写后使用新值', () => {
    const orig = { host: '192.168.1.10', user: 'Administrator', port: 22, auth: 'password' }
    expect(resolveJumpPayload('Administrator@192.168.1.10', orig, 'Administrator@192.168.1.10')).toBe(orig)
    expect(resolveJumpPayload('Administrator-192.168.1.10', orig, 'Administrator@192.168.1.10')).toBe(
      'Administrator-192.168.1.10',
    )
    expect(resolveJumpPayload('   ', orig, 'Administrator@192.168.1.10')).toBeUndefined()
  })
})
