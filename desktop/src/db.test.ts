import { describe, expect, it } from 'vitest'
import { migrationTargetHelp, buildTriggerTemplate, connFromSoftware, dbRequestFromSoftware, formatDbConnTitle, formatReply, isDbSoftware, nextQueryTitle, parseTriggerHead, passwordEnv, ttlText, type DbConn } from './db'
import { statementAt } from './editor/sqlEditor'
import type { Software } from './ferry'

const via = { config: 'C:/p/ferry.yaml', target: 'prod' }

describe('connFromSoftware', () => {
  it('maps a host-listening MySQL to 127.0.0.1', () => {
    const sw = { kind: 'mysql', name: 'MySQL', state: 'running', via: 'docker', container: '1Panel-mysql-x', listen: ['0.0.0.0:3307'] } as Software
    const c = connFromSoftware(sw, via, 'prod')!
    expect(c).toMatchObject({ kind: 'mysql', host: '127.0.0.1', port: 3307, user: 'root', via })
    expect(c.container).toBeUndefined()
  })
  it('keeps a specific listen address and IPv6 any', () => {
    expect(connFromSoftware({ kind: 'mariadb', name: 'MariaDB', state: 'running', via: 'systemd', listen: ['10.0.0.5:3306'] } as Software, via, 'p')!.host).toBe('10.0.0.5')
    expect(connFromSoftware({ kind: 'postgresql', name: 'PostgreSQL', state: 'running', via: 'systemd', listen: ['[::]:5433'] } as Software, via, 'p')).toMatchObject({ kind: 'postgres', host: '127.0.0.1', port: 5433, user: 'postgres' })
  })
  it('uses the container address when the port is not published', () => {
    const c = connFromSoftware({ kind: 'postgresql', name: 'PostgreSQL', state: 'running', via: 'docker', container: 'pg', inner: ['0.0.0.0:5432'] } as Software, via, 'p')!
    expect(c).toMatchObject({ container: 'pg', port: 5432, host: '' })
  })
  it('uses the Ferry instance and account', () => {
    const c = connFromSoftware({ kind: 'mysql', name: 'MySQL', state: 'running', via: 'systemd', instance: 'mysql', account: 'admin', listen: ['127.0.0.1:3306'] } as Software, via, 'p')!
    expect(c).toMatchObject({ software: 'mysql', user: 'admin' })
  })
  it('maps Redis without a user', () => {
    const c = connFromSoftware({ kind: 'redis', name: 'Redis', state: 'running', via: 'systemd', instance: 'redis', account: 'x', listen: ['0.0.0.0:6380'] } as Software, via, 'p')!
    expect(c).toMatchObject({ kind: 'redis', port: 6380, host: '127.0.0.1', user: '', software: 'redis' })
  })
  it('opens Valkey using the existing Redis connection type', () => {
    const sw = { kind: 'valkey', name: 'Valkey', state: 'running', via: 'docker', container: 'cache', inner: ['*:6379'] } as Software
    expect(isDbSoftware(sw)).toBe(true)
    expect(connFromSoftware(sw, via, 'p')).toMatchObject({ kind: 'redis', container: 'cache', port: 6379, user: '' })
  })
  it('supplies SQL Server, MongoDB, Dameng and Kingbase defaults', () => {
    for (const [kind, port, user] of [['sqlserver', 1433, 'sa'], ['mongodb', 27017, ''], ['dm', 5236, 'SYSDBA'], ['kingbase', 54321, 'system']] as const) {
      const sw = { kind, name: kind, state: 'running', via: 'systemd' } as Software
      expect(isDbSoftware(sw)).toBe(true)
      expect(connFromSoftware(sw, via, 'p')).toMatchObject({ kind, port, user, readOnly: true, via })
    }
  })
  it('ignores other software', () => {
    expect(connFromSoftware({ kind: 'nacos', name: 'Nacos', state: 'running', via: 'systemd' } as Software, via, 'p')).toBeNull()
  })
  it('prefers a ClickHouse native port and skips the HTTP port', () => {
    const sw = { kind: 'clickhouse', name: 'ClickHouse', state: 'running', via: 'systemd', listen: ['*:8123', '*:9000'] } as Software
    expect(connFromSoftware(sw, via, 'p')).toMatchObject({ kind: 'clickhouse', port: 9000, user: 'default', readOnly: true })
    expect(dbRequestFromSoftware(sw, via, 'db.example')?.from.endpoint.direct).toBe(9000)
    expect(connFromSoftware({ ...sw, listen: ['*:8123', '*:9440'] }, via, 'p')).toMatchObject({ port: 9440, tls: 'verify' })
  })
  it('uses SSH to a Docker ClickHouse native port when only HTTP is published', () => {
    const sw = { kind: 'clickhouse', name: 'ClickHouse', state: 'running', via: 'docker', container: 'analytics',
      listen: ['*:18123'], inner: ['*:8123', '*:9000'] } as Software
    expect(connFromSoftware(sw, via, 'p')).toMatchObject({ kind: 'clickhouse', container: 'analytics', port: 9000 })
    expect(dbRequestFromSoftware(sw, via, 'db.example')?.from.endpoint.direct).toBeUndefined()
  })
})

describe('formatReply', () => {
  it('formats like redis-cli', () => {
    expect(formatReply({ t: 'str', v: 'OK' })).toEqual(['OK'])
    expect(formatReply({ t: 'str', v: 'a"b' })).toEqual(['"a\\"b"'])
    expect(formatReply({ t: 'int', v: '3' })).toEqual(['(integer) 3'])
    expect(formatReply({ t: 'nil' })).toEqual(['(nil)'])
    expect(formatReply({ t: 'arr', items: [] })).toEqual(['(empty array)'])
    expect(formatReply({ t: 'arr', items: [{ t: 'str', v: 'x' }, { t: 'arr', items: [{ t: 'int', v: '1' }, { t: 'nil' }] }] })).toEqual(['1) "x"', '2) 1) (integer) 1', '   2) (nil)'])
    expect(formatReply({ t: 'str', v: '# Server\r\nredis_version:7\r\n' })).toEqual(['# Server', 'redis_version:7'])
  })
  it('says how long until a key expires', () => {
    expect(ttlText(-1)).toBe('永不过期')
    expect(ttlText(30_000)).toBe('30 秒后过期')
    expect(ttlText(3_720_000)).toBe('1 小时 2 分后过期')
    expect(ttlText(90_000_000)).toBe('1 天 1 小时后过期')
  })
})

describe('statementAt', () => {
  const text = 'select 1;\nselect 2;\n\nselect 3'
  it('finds the statement under the cursor', () => {
    expect(statementAt(text, 3)).toBe('select 1;')
    expect(statementAt(text, text.indexOf('2'))).toBe('select 2;')
    expect(statementAt(text, text.length)).toBe('select 3')
  })
  it('right after a semicolon picks the previous statement', () => {
    expect(statementAt(text, text.indexOf(';') + 1)).toBe('select 1;')
  })
})

it('passwordEnv matches dbx.PasswordEnv', () => {
  expect(passwordEnv('a1b2-c3')).toBe('FERRY_DB_PASSWORD_A1B2_C3')
})

describe('nextQueryTitle', () => {
  it('从 1 开始，取没被占用的最小编号', () => {
    expect(nextQueryTitle([])).toBe('查询 1')
    expect(nextQueryTitle(['查询 1', '查询 2'])).toBe('查询 3')
    // 关掉了「查询 1」
    expect(nextQueryTitle(['查询 2'])).toBe('查询 1')
    expect(nextQueryTitle(['查询 1', '查询 3'])).toBe('查询 2')
  })
  it('存过名字的、表、命令行不占编号', () => {
    expect(nextQueryTitle(['users', '命令行', '查询 10 备份', '慢查询'])).toBe('查询 1')
  })
})

describe('formatDbConnTitle', () => {
  it('在首行显示完整连接名称并保留连接地址与状态', () => {
    const conn: DbConn = {
      id: 'c1',
      name: '162.168.1.10-中原-郑-分-站-临时',
      kind: 'mysql',
      host: '127.0.0.1',
      port: 3306,
      user: 'root',
      via: { config: 'D:/ferry.yaml', target: 'tunnel-162', title: '162.168.1.10-三门峡' },
    }
    expect(formatDbConnTitle(conn, true)).toBe(
      '162.168.1.10-中原-郑-分-站-临时\nMySQL / MariaDB · root@127.0.0.1:3306 · 经 162.168.1.10-三门峡\n已连接（10 分钟没用自动断开）',
    )
    expect(formatDbConnTitle(conn, false)).toContain('没有连接：展开时连接')
  })

  it('SQLite 连接同时显示完整名称、文件路径与状态', () => {
    const conn: DbConn = { id: 's1', name: '本地业务库（完整名称）', kind: 'sqlite', host: '', port: 0, user: '', file: '/data/app.db' }
    expect(formatDbConnTitle(conn, false)).toBe('本地业务库（完整名称）\nSQLite · /data/app.db\n没有连接：展开时连接')

    const remote: DbConn = {
      id: 's2', name: '线上 PocketBase', kind: 'sqlite', host: '', port: 0, user: '',
      file: '/opt/pb/data.db', via: { config: 'D:/ferry.yaml', target: 'prod', title: '生产机' }, readOnly: true,
    }
    expect(formatDbConnTitle(remote, true)).toBe('线上 PocketBase\nSQLite · /opt/pb/data.db · 经 生产机\n已连接（10 分钟没用自动断开）')
  })
})

describe('parseTriggerHead & buildTriggerTemplate', () => {
  it('解析 MySQL 与 PostgreSQL 触发器头部（含 DEFINER、注释、模式与引号）', () => {
    expect(parseTriggerHead('CREATE TRIGGER `trg_u_ins` BEFORE INSERT ON `users` FOR EACH ROW BEGIN SET NEW.a = 1; END')).toEqual({
      name: 'trg_u_ins',
      table: 'users',
      schema: undefined,
    })
    expect(parseTriggerHead('-- 注释\n/* 块注释 */\nCREATE DEFINER=`root`@`%` TRIGGER `shop`.`trg_orders` AFTER UPDATE ON `shop`.`orders` FOR EACH ROW SET @x = 1')).toEqual({
      name: 'trg_orders',
      table: 'orders',
      schema: 'shop',
    })
    expect(parseTriggerHead('CREATE OR REPLACE TRIGGER "trg_audit" AFTER INSERT OR UPDATE ON "audit"."orders" FOR EACH ROW EXECUTE FUNCTION audit.fn()')).toEqual({
      name: 'trg_audit',
      table: 'orders',
      schema: 'audit',
    })
    expect(parseTriggerHead('CREATE CONSTRAINT TRIGGER trg_c AFTER DELETE ON public.items FOR EACH ROW EXECUTE PROCEDURE fn()')).toEqual({
      name: 'trg_c',
      table: 'items',
      schema: 'public',
    })
    expect(parseTriggerHead('SELECT * FROM users')).toBeNull()
    expect(parseTriggerHead('CREATE TABLE t (id INT)')).toBeNull()
  })

  it('生成 MySQL 与 PostgreSQL 触发器模板并能被 parseTriggerHead 正确解析', () => {
    const mySql = buildTriggerTemplate('mysql', { name: 'trg_orders_ins', table: 'orders', timing: 'BEFORE', event: 'INSERT' })
    expect(mySql).toContain('CREATE TRIGGER `trg_orders_ins`')
    expect(mySql).toContain('BEFORE INSERT ON `orders`')
    expect(mySql).toContain('FOR EACH ROW')
    expect(parseTriggerHead(mySql)).toEqual({ name: 'trg_orders_ins', table: 'orders', schema: undefined })

    const pgSql = buildTriggerTemplate('postgres', {
      name: 'trg_orders_del',
      schema: 'audit',
      table: 'orders',
      timing: 'AFTER',
      event: 'DELETE',
      orientation: 'STATEMENT',
    })
    expect(pgSql).toContain('CREATE TRIGGER "trg_orders_del"')
    expect(pgSql).toContain('AFTER DELETE ON "audit"."orders"')
    expect(pgSql).toContain('FOR EACH STATEMENT')
    expect(pgSql).toContain('EXECUTE FUNCTION')
    expect(parseTriggerHead(pgSql)).toEqual({ name: 'trg_orders_del', table: 'orders', schema: 'audit' })
  })
})

it.each(['tables', 'whole'] as const)('迁移目标说明跟随策略并区分服务器迁移 · %s', mode => {
  const skip = migrationTargetHelp('direct', mode, 'skip')
  expect(skip).toContain('跳过非空目标表')
  expect(skip).toContain('不补齐')
  expect(skip).not.toMatch(/必须为空|需要空目标库/)
  expect(migrationTargetHelp('direct', mode, 'replace')).toContain('清空并覆盖')
  expect(migrationTargetHelp('direct', mode, 'fail')).toContain(mode === 'whole' ? '空目标库' : '必须为空')
  for (const policy of ['skip', 'replace', 'fail'] as const) {
    expect(migrationTargetHelp('server', mode, policy)).toContain(mode === 'whole' ? '空目标库' : '没有同名表')
  }
})
