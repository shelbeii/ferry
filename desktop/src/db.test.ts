import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  buildTriggerTemplate,
  collectCallVias,
  collectNativePlanVias,
  connFromSoftware,
  dbConns,
  dbOpened,
  dbRequestFromSoftware,
  extractMongoIdFilter,
  formatDbConnTitle,
  formatReply,
  isDbSoftware,
  isLocalDbSubcommand,
  matchSavedRoutine,
  matchSavedTrigger,
  migrationTargetHelp,
  nextQueryTitle,
  parseRoutineHead,
  parseTriggerHead,
  passwordEnv,
  resolveRetryVia,
  ttlText,
  type DbConn,
  type DbRoutine,
  type DbVia,
} from './db'
import { statementAt } from './editor/sqlEditor'
import type { Inspect, Software } from './ferry'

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

describe('B215: parseRoutineHead & parseTriggerHead 注释/引号与 PostgreSQL 大小写折叠', () => {
  it('忽略前导单行/块注释里的 CREATE 语句，并要求头部锚定', () => {
    expect(parseRoutineHead('-- CREATE FUNCTION demo()\n/* CREATE PROCEDURE fake() */\nCREATE OR REPLACE FUNCTION real_fn(x int) RETURNS int AS $$ SELECT 1 $$ LANGUAGE sql', 'postgres')).toEqual({
      type: 'function',
      schema: undefined,
      name: 'real_fn',
    })
    expect(parseRoutineHead('SELECT 1; CREATE FUNCTION later_fn() RETURNS int RETURN 1;', 'mysql')).toBeNull()
  })

  it('正确解析引号内点号、转义引号与带空格的 DEFINER', () => {
    expect(parseRoutineHead('CREATE DEFINER = `my user`@`localhost` FUNCTION `my.schema`.`fn``1`(x INT) RETURNS INT RETURN x', 'mysql')).toEqual({
      type: 'function',
      schema: 'my.schema',
      name: 'fn`1',
    })
    expect(parseRoutineHead('CREATE OR REPLACE PROCEDURE "my.schema"."Proc""A"(x int) LANGUAGE plpgsql AS $$ BEGIN END; $$', 'postgres')).toEqual({
      type: 'procedure',
      schema: 'my.schema',
      name: 'Proc"A',
    })
    expect(parseTriggerHead('CREATE TRIGGER "trg.1" -- ON fake_tbl\nBEFORE INSERT ON "my.schema"."my.orders" FOR EACH ROW EXECUTE FUNCTION fn()', 'postgres')).toEqual({
      name: 'trg.1',
      schema: 'my.schema',
      table: 'my.orders',
    })
  })

  it('PostgreSQL 下对未加引号的大写/混合大小写标识符自动折叠为小写，双引号标识符保持原大小写', () => {
    expect(parseRoutineHead('CREATE OR REPLACE FUNCTION MySchema.Calc_Total(x int) RETURNS int AS $$ SELECT x $$ LANGUAGE sql', 'postgres')).toEqual({
      type: 'function',
      schema: 'myschema',
      name: 'calc_total',
    })
    expect(parseRoutineHead('CREATE OR REPLACE FUNCTION MySchema."CalcTotal"(x int) RETURNS int AS $$ SELECT x $$ LANGUAGE sql', 'postgres')).toEqual({
      type: 'function',
      schema: 'myschema',
      name: 'CalcTotal',
    })
    expect(parseTriggerHead('CREATE TRIGGER Trg_B BEFORE INSERT ON Orders FOR EACH ROW EXECUTE FUNCTION fn()', 'postgres')).toEqual({
      name: 'trg_b',
      schema: undefined,
      table: 'orders',
    })
    expect(parseTriggerHead('CREATE TRIGGER "Trg_B" BEFORE INSERT ON Audit."Orders" FOR EACH ROW EXECUTE FUNCTION fn()', 'postgres')).toEqual({
      name: 'Trg_B',
      schema: 'audit',
      table: 'Orders',
    })
  })
})

describe('B213: matchSavedRoutine PostgreSQL 重载精准匹配', () => {
  const overloads: DbRoutine[] = [
    { schema: 'public', name: 'calc', type: 'function', args: 'integer', oid: 16401 },
    { schema: 'public', name: 'calc', type: 'function', args: 'text', oid: 16402 },
  ]

  it('原地更新较早重载时优先保留 old.oid，绝不误切到更大 OID 的另一重载', () => {
    const found = matchSavedRoutine(overloads, {
      kind: 'postgres',
      head: { type: 'function', schema: 'public', name: 'calc' },
      old: overloads[0],
      preOids: new Set([16401, 16402]),
    })
    expect(found?.oid).toBe(16401)
    expect(found?.args).toBe('integer')
  })

  it('新建或改参数签名产生新重载时通过保存前 OID 差集精准命中新增重载', () => {
    const after: DbRoutine[] = [
      ...overloads,
      { schema: 'public', name: 'calc', type: 'function', args: 'numeric', oid: 16403 },
    ]
    const found = matchSavedRoutine(after, {
      kind: 'postgres',
      head: { type: 'function', schema: 'public', name: 'calc' },
      old: overloads[0],
      preOids: new Set([16401, 16402]),
    })
    expect(found?.oid).toBe(16403)
    expect(found?.args).toBe('numeric')
  })

  it('matchSavedTrigger 精确匹配 PG 折叠后的触发器名与表名', () => {
    const found = matchSavedTrigger(
      [{ schema: 'public', table: 'orders', name: 'trg_b', timing: 'BEFORE', event: 'INSERT' }],
      { kind: 'postgres', head: { name: 'trg_b', table: 'orders' }, targetSchema: 'public', targetTable: 'orders' },
    )
    expect(found?.name).toBe('trg_b')
  })
})

describe('B220: extractMongoIdFilter 保持复合 _id 字段顺序', () => {
  it('不因 ECMA-262 数字键提前规则重排复合对象 _id 的字段顺序', () => {
    const raw = '{\n  "_id": {\n    "tenant": "acme",\n    "1": "k",\n    "0": "z"\n  },\n  "v": 1\n}'
    expect(extractMongoIdFilter(raw)).toBe('{"_id":{"tenant":"acme","1":"k","0":"z"}}')
  })

  it('忽略非顶层嵌套 _id，并保留字符串中的特殊字符与深层复合键顺序', () => {
    const raw = '{"meta": {"_id": "nested"}, "_id": {"outer": {"b": "x:y,z{}\\"\\\\", "2": 2}, "0": [1, {"z": 1, "1": 2}]}}'
    expect(extractMongoIdFilter(raw)).toBe('{"_id":{"outer":{"b":"x:y,z{}\\"\\\\","2":2},"0":[1,{"z":1,"1":2}]}}')
    expect(extractMongoIdFilter('{"\\u005fid": {"$oid": "507f1f77bcf86cd799439011"}}')).toBe('{"_id":{"$oid":"507f1f77bcf86cd799439011"}}')
    expect(extractMongoIdFilter('{"v": 1}')).toBeNull()
    expect(extractMongoIdFilter('{"_id": {broken')).toBeNull()
  })

  it('R50: 大型数值/布尔/空值数组位于 _id 之前时通过粘性正则线性扫描准确抽取 _id', () => {
    const nums = Array.from({ length: 50_000 }, (_, i) => (i % 4 === 0 ? -i * 1.25 : i % 4 === 1 ? 'true' : i % 4 === 2 ? 'null' : '1e-3')).join(',')
    const raw = `{"metrics":[${nums}],"flag":false,"_id":{"tenant":"acme","1":"k","0":"z"}}`
    expect(extractMongoIdFilter(raw)).toBe('{"_id":{"tenant":"acme","1":"k","0":"z"}}')
    expect(extractMongoIdFilter('{"bad": truex, "_id": 1}')).toBeNull()
    expect(extractMongoIdFilter('{"bad": 123abc, "_id": 1}')).toBeNull()
    expect(extractMongoIdFilter('{"_id": 123abc}')).toBeNull()
    expect(extractMongoIdFilter('{"_id": truefalse}')).toBeNull()
  })
})

describe('B223 & B224: 跨 SSH 主机候选收集与纯本地子命令判定', () => {
  afterEach(() => {
    vi.restoreAllMocks()
    dbConns.value = []
    for (const k of Object.keys(dbOpened)) delete dbOpened[k]
  })

  it('B223: resolveRetryVia 按 target / account / addr 精准定位跨 SSH 主机', async () => {
    const viaA: DbVia = { config: 'D:/projA/ferry.yaml', target: 'srv-a' }
    const viaB: DbVia = { config: 'D:/projB/ferry.yaml', target: 'srv-b' }
    const viaProdA: DbVia = { config: 'D:/projA/ferry.yaml', target: 'prod' }
    const viaProdB: DbVia = { config: 'D:/projB/ferry.yaml', target: 'prod' }

    const makeTarget = (name: string, host: string, port: number, user: string, hostKey: string) => ({
      name, host, port, user, sudo: false, root: '', runtimeDir: '', runAs: '', arch: '', keepReleases: 0, confirm: false, hostKey, apps: [], auth: 'password' as const, identityFile: '',
    })
    const inspectMap: Record<string, Inspect> = {
      'D:/projA/ferry.yaml': {
        project: 'A', path: 'D:/projA/ferry.yaml', dir: 'D:/projA', apps: [],
        targets: [
          makeTarget('srv-a', '10.0.0.1', 22, 'root', 'SHA256:aaa'),
          makeTarget('prod', '10.0.0.1', 22, 'root', 'SHA256:aaa'),
        ],
      },
      'D:/projB/ferry.yaml': {
        project: 'B', path: 'D:/projB/ferry.yaml', dir: 'D:/projB', apps: [],
        targets: [
          makeTarget('srv-b', '10.0.0.2', 2222, 'ops', ''),
          makeTarget('prod', '10.0.0.2', 2222, 'ops', ''),
        ],
      },
    }
    const inspect = vi.fn(async (cfg: string) => inspectMap[cfg] ?? null)

    // 1) 不同 target 名直接命中，无需 inspect
    expect(await resolveRetryVia([viaA, viaB], { kind: 'password-required', target: 'srv-b' }, inspect)).toEqual(viaB)
    expect(inspect).not.toHaveBeenCalled()

    // 2) 同名 target（不同项目 config）通过 account 中 user@host:port 精准区分
    expect(await resolveRetryVia([viaProdA, viaProdB], { kind: 'password-required', target: 'prod', account: 'password:ops@10.0.0.2:2222' }, inspect)).toEqual(viaProdB)

    // 3) UnknownHostError 通过 addr 精准匹配目标主机
    expect(await resolveRetryVia([viaA, viaB], { kind: 'unknown-host', addr: '10.0.0.2:2222', fingerprint: 'SHA256:bbb' }, inspect)).toEqual(viaB)

    // 4) 若后端附带 config，优先直接命中
    expect(await resolveRetryVia([viaProdA, viaProdB], { kind: 'unknown-host', target: 'prod', config: 'D:/projB/ferry.yaml' }, inspect)).toEqual(viaProdB)
  })

  it('R32: 跨项目同名目标私钥口令（passphrase:<keyPath>）与跳板机 UnknownHostError 精准定位对应 via', async () => {
    const viaProdA: DbVia = { config: 'D:/projA/ferry.yaml', target: 'prod' }
    const viaProdB: DbVia = { config: 'D:/projB/ferry.yaml', target: 'prod' }
    const makeTarget = (
      name: string,
      host: string,
      port: number,
      identityFile: string,
      local?: { identityFile?: string; jump?: string | { host?: string; port?: number } },
    ) => ({
      name, host, port, user: 'ops', sudo: false, root: '', runtimeDir: '', runAs: '', arch: '', keepReleases: 0, confirm: false, hostKey: 'SHA256:ok', apps: [], auth: 'key' as const, identityFile, local: local ?? null,
    })
    const inspectMap: Record<string, Inspect> = {
      'D:/projA/ferry.yaml': {
        project: 'A', path: 'D:/projA/ferry.yaml', dir: 'D:/projA', apps: [],
        targets: [makeTarget('prod', '10.0.0.1', 22, '~/.ssh/proj_a_ed25519')],
      },
      'D:/projB/ferry.yaml': {
        project: 'B', path: 'D:/projB/ferry.yaml', dir: 'D:/projB', apps: [],
        targets: [makeTarget('prod', '10.0.0.2', 22, '~/.ssh/proj_b_ed25519', { jump: 'ops@192.168.9.9:2200' })],
      },
    }
    const inspect = vi.fn(async (cfg: string) => inspectMap[cfg] ?? null)

    // 1) 后端附带权威 config 时优先精确命中，无需 inspect
    expect(
      await resolveRetryVia(
        [viaProdA, viaProdB],
        { kind: 'passphrase-required', target: 'prod', config: 'D:/projB/ferry.yaml', account: 'passphrase:C:\\Users\\alice\\.ssh\\proj_b_ed25519' },
        inspect,
      ),
    ).toEqual(viaProdB)
    expect(inspect).not.toHaveBeenCalled()

    // 2) 未附带 config 时，通过 passphrase:<keyPath> 归一化斜杠与 ~/ 兜底匹配 identityFile
    expect(
      await resolveRetryVia(
        [viaProdA, viaProdB],
        { kind: 'passphrase-required', target: 'prod', account: 'passphrase:C:\\Users\\alice\\.ssh\\proj_b_ed25519' },
        inspect,
      ),
    ).toEqual(viaProdB)

    // 3) 跳板机 UnknownHostError 附带 detail.config 时直接命中精确 via
    inspect.mockClear()
    expect(
      await resolveRetryVia(
        [viaProdA, viaProdB],
        { kind: 'unknown-host', config: 'D:/projB/ferry.yaml', target: 'prod', addr: '192.168.9.9:2200', jump: 'bastion' },
        inspect,
      ),
    ).toEqual(viaProdB)
    expect(inspect).not.toHaveBeenCalled()

    // 4) 跳板机 UnknownHostError 缺少 detail.config 时回退匹配 target.local.jump 地址
    expect(
      await resolveRetryVia(
        [viaProdA, viaProdB],
        { kind: 'unknown-host', addr: '192.168.9.9:2200', jump: 'bastion' },
        inspect,
      ),
    ).toEqual(viaProdB)
  })

  it('B223: 直连源库迁移至 SSH 目标库及 dbNativePlan 跨机中转收集全部候选隧道', () => {
    const directSrc: DbConn = { id: 'src-direct', name: '直连源', kind: 'postgres', host: '10.1.0.1', port: 5432, user: 'pg' }
    const sshDst: DbConn = { id: 'dst-ssh', name: 'SSH目标', kind: 'postgres', host: '127.0.0.1', port: 5432, user: 'pg', via: { config: 'D:/b/ferry.yaml', target: 'srv-b' } }
    const sshSrc: DbConn = { id: 'src-ssh', name: 'SSH源容器', kind: 'postgres', host: '', port: 5432, user: 'pg', container: 'pg-c', via: { config: 'D:/a/ferry.yaml', target: 'srv-a' } }
    const worker: DbVia = { config: 'D:/c/ferry.yaml', target: 'srv-c' }
    dbConns.value = [directSrc, sshDst, sshSrc]

    expect(collectCallVias(directSrc, { migration: { targetConn: 'dst-ssh', targetDb: 'app', whole: true, dataOnly: false } })).toEqual([sshDst.via])
    expect(collectNativePlanVias(sshSrc, { worker, relay: true, scope: 'instance', threads: 4, directory: '/tmp/c' })).toEqual([sshSrc.via, worker])
  })

  it('B224: isLocalDbSubcommand 准确识别纯本地查询/备份子命令', () => {
    for (const sub of ['queries', 'query-load', 'query-save', 'query-rename', 'query-delete', 'backups', 'backup-delete']) {
      expect(isLocalDbSubcommand(sub)).toBe(true)
    }
    expect(isLocalDbSubcommand('tables')).toBe(false)
    expect(isLocalDbSubcommand('rows')).toBe(false)
    expect(isLocalDbSubcommand('backup-check')).toBe(false)
  })
})
