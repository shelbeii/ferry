import { describe, expect, it } from 'vitest'
import { filterIndexed, portSearchText, softwareSearchText } from './searchFilter'
import type { PortInfo, Software } from './ferry'

describe('searchFilter', () => {
  it('portSearchText matches visible fields and avoids JSON key/boolean false positives', () => {
    const p: PortInfo = {
      port: 8080,
      proto: 'tcp',
      listen: ['0.0.0.0'],
      process: 'java',
      unit: 'shop-api.service',
      ferry: true,
      firewall: 'open',
      rule: '8080/tcp',
    }
    const indexed = [{ item: p, text: portSearchText(p, '订单服务', '对外开放') }]

    expect(filterIndexed(indexed, '8080')).toHaveLength(1)
    expect(filterIndexed(indexed, '8080/tcp')).toHaveLength(1)
    expect(filterIndexed(indexed, '订单服务')).toHaveLength(1)
    expect(filterIndexed(indexed, 'shop-api')).toHaveLength(1)
    expect(filterIndexed(indexed, '对外开放')).toHaveLength(1)

    // 不应再误匹配 JSON 字段名或布尔值
    expect(filterIndexed(indexed, 'firewall')).toHaveLength(0)
    expect(filterIndexed(indexed, 'listen')).toHaveLength(0)
    expect(filterIndexed(indexed, 'true')).toHaveLength(0)
    expect(filterIndexed(indexed, 'ferry')).toHaveLength(0)
  })

  it('softwareSearchText matches visible fields and avoids JSON key/boolean false positives', () => {
    const s: Software = {
      kind: 'redis',
      name: 'Redis',
      instance: 'cache-main',
      version: '7.2.4',
      state: 'running',
      via: 'systemd',
      unit: 'ferry-cache-main.service',
      listen: ['127.0.0.1:6379'],
      upgradable: true,
      dir: '/opt/redis',
    }
    const indexed = [{ item: s, text: softwareSearchText(s) }]

    expect(filterIndexed(indexed, 'redis')).toHaveLength(1)
    expect(filterIndexed(indexed, 'cache-main')).toHaveLength(1)
    expect(filterIndexed(indexed, '7.2.4')).toHaveLength(1)
    expect(filterIndexed(indexed, '6379')).toHaveLength(1)
    expect(filterIndexed(indexed, '/opt/redis')).toHaveLength(1)

    // 不应误匹配 JSON 键名、布尔值或内部枚举键名
    expect(filterIndexed(indexed, 'upgradable')).toHaveLength(0)
    expect(filterIndexed(indexed, 'systemd')).toHaveLength(0)
    expect(filterIndexed(indexed, 'running')).toHaveLength(0)
    expect(filterIndexed(indexed, 'true')).toHaveLength(0)
  })
})
