import { describe, expect, it } from 'vitest'
import {
  aggregateStackTypes,
  computeProjectHealth,
  filterOverviewConnections,
  folderOfPath,
  formatDurationMs,
  formatRelativeTime,
  formatSshCommand,
  latestTaskByProject,
  matchProjectForTask,
  parseTaskDisplay,
  projectAvatarColor,
  projectInitial,
} from './overview'
import type { Task } from './state'

function fakeTask(partial: Partial<Task> & Pick<Task, 'id' | 'title'>): Task {
  return {
    hid: `t-${partial.id}`,
    status: 'ok',
    lines: [],
    startedAt: 1_700_000_000_000,
    lastAt: 1_700_000_010_000,
    endedAt: 1_700_000_010_000,
    ...partial,
  }
}

describe('overview helpers', () => {
  it('deduplicates and sorts app stack types by count descending', () => {
    const raw = [
      'java', 'java', 'java', 'java', 'java', 'java', 'java', 'java', 'java', 'java', 'java',
      'static', 'static', 'python', '  JAVA ', '',
    ]
    const res = aggregateStackTypes(raw)
    expect(res.map((x) => `${x.label}×${x.count}`)).toEqual(['Java×12', 'Static×2', 'Python×1'])
    expect(aggregateStackTypes(undefined)).toEqual([])
    expect(aggregateStackTypes(['rust'])[0]).toMatchObject({ key: 'rust', label: 'Rust', count: 1 })
  })

  it('computes deterministic avatar color and initial matching sidebar', () => {
    expect(projectInitial('gztunnel')).toBe('G')
    expect(projectInitial('  treesync')).toBe('T')
    expect(projectInitial('')).toBe('?')
    expect(projectAvatarColor('gztunnel')).toBe(projectAvatarColor('gztunnel'))
    expect(folderOfPath('D:\\Projects\\tunnel\\ferry.yaml')).toBe('tunnel')
    expect(folderOfPath('/opt/SyncDataDome/ferry.yaml')).toBe('SyncDataDome')
  })

  it('computes aggregate project health accurately', () => {
    const projects = [{ path: '/a/ferry.yaml' }, { path: '/b/ferry.yaml' }]
    expect(computeProjectHealth(projects, {})).toMatchObject({ state: 'unknown', up: 0, total: 0 })
    expect(
      computeProjectHealth(projects, {
        '/a/ferry.yaml': { up: 7, total: 7 },
        '/b/ferry.yaml': { up: 4, total: 4 },
      }),
    ).toMatchObject({ state: 'healthy', up: 11, total: 11, detected: 2 })
    expect(
      computeProjectHealth(projects, {
        '/a/ferry.yaml': { up: 6, total: 7 },
        '/b/ferry.yaml': { up: 4, total: 4 },
      }),
    ).toMatchObject({ state: 'degraded', up: 10, total: 11 })
  })

  it('filters standalone SSH connections by query and filter mode', () => {
    const conns = [
      { name: 'a', title: '172.22.18.28', user: 'root', host: '172.22.18.28', port: 22, auth: 'key' as const },
      { name: 'b', title: 'root@52.65.9.206', user: 'root', host: '52.65.9.206', port: 3222, auth: 'key' as const, jump: 'bastion' },
      { name: 'c', title: '41.75.165.76', user: 'admin', host: '41.75.165.76', port: 10225, auth: 'password' as const },
    ]
    const activeMap = { a: { open: 1, connecting: 0 } }
    expect(filterOverviewConnections(conns, { query: '', filter: 'online', activeMap }).map((x) => x.name)).toEqual(['a'])
    expect(filterOverviewConnections(conns, { query: '', filter: 'jump', activeMap }).map((x) => x.name)).toEqual(['b'])
    expect(filterOverviewConnections(conns, { query: '', filter: 'key', activeMap }).map((x) => x.name)).toEqual(['a', 'b'])
    expect(filterOverviewConnections(conns, { query: '10225', filter: 'all', activeMap }).map((x) => x.name)).toEqual(['c'])
    expect(filterOverviewConnections(conns, { query: 'ADMIN', filter: 'all', activeMap }).map((x) => x.name)).toEqual(['c'])
  })

  it('formats ssh command cleanly with optional non-22 port', () => {
    expect(formatSshCommand({ user: 'root', host: '172.22.18.28', port: 22 })).toBe('ssh root@172.22.18.28')
    expect(formatSshCommand({ user: 'root', host: '52.65.9.206', port: 3222 })).toBe('ssh root@52.65.9.206 -p 3222')
  })

  it('parses single-target, multi-target, and free-form task titles', () => {
    expect(parseTaskDisplay('部署 group-172.22.18.28: treesync-web')).toEqual({
      verb: '部署',
      primary: 'treesync-web',
      targetSummary: 'group-172.22.18.28',
      targets: ['group-172.22.18.28'],
    })
    expect(
      parseTaskDisplay('部署 branch-41.68.17.218, branch-41.68.171.201, station-41.68.221.85, station-41.68.17.217: treesync-sync'),
    ).toEqual({
      verb: '部署',
      primary: 'treesync-sync',
      targetSummary: 'branch-41.68.17.218 等 4 台节点',
      targets: ['branch-41.68.17.218', 'branch-41.68.171.201', 'station-41.68.221.85', 'station-41.68.17.217'],
    })
    expect(parseTaskDisplay('安装 nginx')).toEqual({
      verb: '',
      primary: '安装 nginx',
      targetSummary: '',
      targets: [],
    })
  })

  it('matches tasks back to projects across path separator styles', () => {
    const projects = [
      { path: 'D:\\Projects\\tunnel\\ferry.yaml', name: 'gztunnel' },
      { path: 'D:\\Projects\\SyncDataDome\\ferry.yaml', name: 'treesync' },
    ]
    const t1 = fakeTask({ id: 2, title: '部署 web', config: 'd:/projects/SyncDataDome/ferry.yaml' })
    const t2 = fakeTask({ id: 1, title: '部署 old', config: 'D:\\Projects\\SyncDataDome\\ferry.yaml' })
    expect(matchProjectForTask(t1, projects)).toBe('treesync')
    const latest = latestTaskByProject([t1, t2], projects)
    expect(latest['D:\\Projects\\SyncDataDome\\ferry.yaml']?.id).toBe(2)
    expect(latest['D:\\Projects\\tunnel\\ferry.yaml']).toBeUndefined()
  })

  it('formats relative time and duration cleanly', () => {
    const now = new Date(2026, 11, 15, 12, 0, 0).getTime()
    expect(formatRelativeTime(now - 15_000, now)).toBe('刚刚')
    expect(formatRelativeTime(now - 18 * 60_000, now)).toBe('18 分钟前')
    expect(formatRelativeTime(now - 2 * 3600_000, now)).toBe('2 小时前')
    expect(formatRelativeTime(new Date(2026, 11, 14, 18, 24, 0).getTime(), now)).toBe('昨天 18:24')

    expect(formatDurationMs(0, 600)).toBe('<1s')
    expect(formatDurationMs(0, 4200)).toBe('4.2s')
    expect(formatDurationMs(0, 38400)).toBe('38s')
    expect(formatDurationMs(0, 135_000)).toBe('2m 15s')
  })
})
