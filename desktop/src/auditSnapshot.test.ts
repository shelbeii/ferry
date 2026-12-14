import { expect, it } from 'vitest'
import { auditArgs, auditExportArgs } from './auditSnapshot'

const filter = {
  config: 'a.yaml', target: 'prod', kind: 'group:终端、服务器', range: '7d',
  where: 'server' as const, who: 'alice', query: '   demo  ',
}

it('类型组与精确操作人在分页前筛选，时间范围固定', () => {
  const args = auditArgs(filter, Date.parse('2026-12-13T01:02:03Z'))
  expect(args).toEqual(['audit', 'prod', '-c', 'a.yaml', '--page', '--since', '2026-12-06T01:02:03.000Z',
    '--exact-actor', 'alice', '--kinds', 'terminal-open,terminal-close,server-time-sync', '--q', 'demo'])
  expect(() => auditArgs({ ...filter, kind: 'group:missing' })).toThrow()
})

it('两种导出均从原快照首条读取，已加载导出不受单页上限影响', () => {
  const args = auditArgs({ ...filter, where: 'local', kind: 'deploy', range: '' })
  expect(args).toContain('--local')
  expect(args).not.toContain('--since')
  const snapshot = { args, start: 'key.0', next: 'key.2500', total: 4200 }
  expect(auditExportArgs(snapshot, 'a.csv', 2500, false)).toEqual([...args, '--cursor', 'key.0', '--limit', '2500', '--out', 'a.csv'])
  expect(auditExportArgs(snapshot, 'b.csv', 2500, true)).toEqual([...args, '--cursor', 'key.0', '--limit', '500', '--out', 'b.csv', '--all'])
})
