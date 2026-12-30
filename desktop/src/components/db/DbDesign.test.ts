// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, shallowRef } from 'vue'
import { FerryError } from '../../ferry'
import type { DbConn, DbDesign, DbTableInfo } from '../../db'
import DbDesignComp from './DbDesign.vue'
import { all, node, renderer, text } from './testRenderer'

const mock = vi.hoisted(() => ({
  dbCall: vi.fn(),
  confirmSql: vi.fn(),
  alert: vi.fn(),
  confirm: vi.fn(),
  success: vi.fn(),
  info: vi.fn(),
}))

vi.mock('../../db', async (orig) => ({
  ...(await orig<typeof import('../../db')>()),
  dbCall: mock.dbCall,
  confirmSql: mock.confirmSql,
}))
vi.mock('element-plus', () => ({
  ElAutocomplete: 'el-autocomplete',
  ElMessage: { success: mock.success, info: mock.info },
  ElMessageBox: { alert: mock.alert, confirm: mock.confirm },
}))

const flush = async () => {
  await Promise.resolve()
  await nextTick()
  await new Promise((r) => setTimeout(r, 0))
  await nextTick()
}

function tableInfo(colName: string, nullable = true): DbTableInfo {
  return {
    schema: 'public',
    name: 'users',
    type: 'table',
    columns: [
      { name: 'id', type: 'bigint', nullable: false, default: null, key: true },
      { name: colName, type: 'text', nullable, default: null },
    ],
    indexes: [],
    foreign: [],
    primaryKey: ['id'],
    key: ['id'],
    ddl: '',
  }
}

let unmount: (() => void) | undefined
beforeEach(() => {
  mock.confirmSql.mockResolvedValue(true)
  mock.alert.mockResolvedValue('ok')
  mock.confirm.mockResolvedValue('confirm')
})
afterEach(() => {
  unmount?.()
  unmount = undefined
  vi.clearAllMocks()
})

async function mountDesign(conn: DbConn) {
  const root = node('root')
  const paneRef = shallowRef<{ hasChanges: () => boolean; reload: () => Promise<void> }>()
  const app = renderer.createApp({
    render: () => h(DbDesignComp, { ref: paneRef, conn, db: 'app', schema: 'public', table: 'users' }),
  })
  app.directive('loading', {})
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve component')) throw Error(msg)
  }
  app.mount(root)
  unmount = () => app.unmount()
  await flush()
  const btn = (label: string) => all(root).find((n) => n.tag === 'el-button' && text(n).includes(label))!
  return { root, paneRef, btn }
}

describe('B210: DbDesign 部分 DDL 失败及保存期并发编辑保护，避免生成 DROP COLUMN', () => {
  const pgConn: DbConn = { id: 'pg1', name: 'PG', kind: 'postgres', host: '127.0.0.1', port: 5432, user: 'postgres' }

  it('部分 DDL 成功（done > 0）后强制重载最新表结构同步列 orig，再次保存绝不携带旧 orig 生成 DROP COLUMN', async () => {
    const designsSent: DbDesign[] = []
    let tableLoadCount = 0
    mock.dbCall.mockImplementation(async (_conn, sub: string, _db: string, req: Record<string, unknown>) => {
      if (sub === 'table') {
        tableLoadCount++
        // 第 1 次读取旧结构 (id, a)；部分 DDL 执行后第 2 次读取服务器最新结构 (id, b)
        return tableLoadCount === 1 ? tableInfo('a', true) : tableInfo('b', true)
      }
      if (sub === 'design') {
        designsSent.push(req.design as DbDesign)
        return {
          sql: [
            'ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"',
            'ALTER TABLE "public"."users" ALTER COLUMN "b" SET NOT NULL',
          ],
        }
      }
      if (sub === 'exec') {
        return {
          results: [
            { sql: 'ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"', ms: 2 },
            { sql: 'ALTER TABLE "public"."users" ALTER COLUMN "b" SET NOT NULL', ms: 2, error: 'column "b" contains null values' },
          ],
        }
      }
      return {}
    })

    const { root, btn } = await mountDesign(pgConn)
    // 将列 a 改名为 b 并取消勾选可为空
    const colInputs = all(root).filter((n) => n.tag === 'el-input' && n.props.modelValue === 'a')
    expect(colInputs).toHaveLength(1)
    ;(colInputs[0].props['onUpdate:modelValue'] as (v: string) => void)('b')
    await nextTick()

    // 第 1 次保存：第 1 条 RENAME 成功，第 2 条失败
    await (btn('保存修改').props.onClick as () => Promise<void>)()
    await flush()

    expect(mock.alert).toHaveBeenCalledOnce()
    expect(tableLoadCount).toBe(2)

    // 重试点「看 SQL」或「保存修改」时，传给 design 的第 2 列 orig 必须是最新服务器列名 'b'，绝不是陈旧的 'a'
    await (btn('看 SQL').props.onClick as () => Promise<void>)()
    await flush()
    expect(designsSent).toHaveLength(2)
    expect(designsSent[0].columns[1]).toMatchObject({ orig: 'a', name: 'b' })
    expect(designsSent[1].columns[1]).toMatchObject({ orig: 'b', name: 'b' })
  })

  it('保存进行期间禁用表单输入，且部分失败后若重载失败则锁定保存直至手动重新读取', async () => {
    let resolveExec!: (v: unknown) => void
    const execPromise = new Promise((r) => { resolveExec = r })
    let tableLoads = 0
    mock.dbCall.mockImplementation(async (_conn, sub: string) => {
      if (sub === 'table') {
        tableLoads++
        if (tableLoads === 1) return tableInfo('a', true)
        if (tableLoads === 2) throw new Error('network dropped')
        return tableInfo('b', true)
      }
      if (sub === 'design') return { sql: ['ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"', 'BAD SQL'] }
      if (sub === 'exec') return execPromise
      return {}
    })

    const { root, btn } = await mountDesign(pgConn)
    const nameInput = () => all(root).find((n) => n.tag === 'el-input' && n.props.placeholder === '表名')!
    expect(nameInput().props.disabled).toBe(false)

    // 触发保存并停留在 exec 在途阶段
    const saveTask = (btn('保存修改').props.onClick as () => Promise<void>)()
    await flush()
    expect(nameInput().props.disabled).toBe(true)
    expect(btn('重新读取').props.disabled).toBe(true)

    // 部分执行失败且后续 reload 失败 -> 进入 staleAfterPartial 锁定态
    resolveExec({
      results: [
        { sql: 'ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"', ms: 1 },
        { sql: 'BAD SQL', ms: 1, error: 'boom' },
      ],
    })
    await saveTask
    await flush()

    expect(btn('保存修改').props.disabled).toBe(true)
    expect(btn('重新读取').props.disabled).toBe(false)
    expect(nameInput().props.disabled).toBe(true)

    // 点击「重新读取」同步成功后解除锁定
    await (btn('重新读取').props.onClick as () => Promise<void>)()
    await flush()
    expect(btn('保存修改').props.disabled).toBe(false)
    expect(nameInput().props.disabled).toBe(false)
  })

  it('R33: PostgreSQL 保存改表发送 transactional: true，事务回滚（rolledBack: true）时不重载并完整保留用户草稿以便直接重试', async () => {
    const execReqs: Record<string, unknown>[] = []
    let tableLoadCount = 0
    mock.dbCall.mockImplementation(async (_conn, sub: string, _db: string, req: Record<string, unknown>) => {
      if (sub === 'table') {
        tableLoadCount++
        return tableInfo('a', true)
      }
      if (sub === 'design') {
        return {
          sql: [
            'ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"',
            'ALTER TABLE "public"."users" ALTER COLUMN "b" SET NOT NULL',
          ],
        }
      }
      if (sub === 'exec') {
        execReqs.push(req)
        return {
          rolledBack: true,
          results: [
            { sql: 'ALTER TABLE "public"."users" RENAME COLUMN "a" TO "b"', ms: 2 },
            { sql: 'ALTER TABLE "public"."users" ALTER COLUMN "b" SET NOT NULL', ms: 2, error: 'column "b" contains null values' },
          ],
        }
      }
      return {}
    })

    const { root, paneRef, btn } = await mountDesign(pgConn)
    const colInput = all(root).find((n) => n.tag === 'el-input' && n.props.modelValue === 'a')!
    ;(colInput.props['onUpdate:modelValue'] as (v: string) => void)('b')
    await nextTick()

    await (btn('保存修改').props.onClick as () => Promise<void>)()
    await flush()

    // 发送了 transactional: true
    expect(execReqs).toHaveLength(1)
    expect(execReqs[0]).toMatchObject({ transactional: true })
    // 事务已回滚：不调用 load(true)，保留用户草稿 'b' 且不锁死保存按钮
    expect(tableLoadCount).toBe(1)
    expect(all(root).some((n) => n.tag === 'el-input' && n.props.modelValue === 'b')).toBe(true)
    expect(paneRef.value?.hasChanges()).toBe(true)
    expect(btn('保存修改').props.disabled).toBe(false)
    expect(mock.alert).toHaveBeenCalledWith(expect.stringContaining('回滚'), '没有全部成功', { type: 'error' })
  })

  it('R33: MySQL 非事务改表不传 transactional，且部分成功（done > 0）时仍重载最新表结构', async () => {
    const mysqlConn: DbConn = { id: 'my1', name: 'MySQL', kind: 'mysql', host: '127.0.0.1', port: 3306, user: 'root' }
    const execReqs: Record<string, unknown>[] = []
    let tableLoadCount = 0
    mock.dbCall.mockImplementation(async (_conn, sub: string, _db: string, req: Record<string, unknown>) => {
      if (sub === 'table') {
        tableLoadCount++
        return tableLoadCount === 1 ? tableInfo('a', true) : tableInfo('b', true)
      }
      if (sub === 'design') {
        return { sql: ['ALTER TABLE `users` RENAME COLUMN `a` TO `b`', 'ALTER TABLE `users` MODIFY `b` TEXT NOT NULL'] }
      }
      if (sub === 'exec') {
        execReqs.push(req)
        return {
          results: [
            { sql: 'ALTER TABLE `users` RENAME COLUMN `a` TO `b`', ms: 2 },
            { sql: 'ALTER TABLE `users` MODIFY `b` TEXT NOT NULL', ms: 2, error: 'Invalid use of NULL value' },
          ],
        }
      }
      return {}
    })

    const { btn } = await mountDesign(mysqlConn)
    await (btn('保存修改').props.onClick as () => Promise<void>)()
    await flush()

    expect(execReqs).toHaveLength(1)
    expect(execReqs[0].transactional).toBeUndefined()
    expect(tableLoadCount).toBe(2)
  })

  it('R33 线协议: PostgreSQL COMMIT 失败返回 ok:false + FerryError.data.rolledBack=true 时保留草稿且不锁定表单', async () => {
    const pgConn: DbConn = { id: 'c-pg-commit', name: 'pg-prod', kind: 'postgres', host: '127.0.0.1', port: 5432, user: 'postgres' }
    let tableLoadCount = 0
    mock.confirmSql.mockResolvedValue(true)
    mock.dbCall.mockImplementation(async (_conn: DbConn, sub: string) => {
      if (sub === 'table') {
        tableLoadCount++
        return tableInfo('bio', true)
      }
      if (sub === 'triggers') return { items: [] }
      if (sub === 'design') {
        return {
          sql: [
            'ALTER TABLE "public"."users" RENAME COLUMN "bio" TO "profile"',
            'ALTER TABLE "public"."users" ALTER COLUMN "profile" SET NOT NULL',
          ],
        }
      }
      if (sub === 'exec') {
        throw new FerryError(
          'pq: insert or update on table "users" violates deferred foreign key constraint',
          undefined,
          {
            results: [
              { sql: 'ALTER TABLE "public"."users" RENAME COLUMN "bio" TO "profile"', affected: 0 },
              { sql: 'ALTER TABLE "public"."users" ALTER COLUMN "profile" SET NOT NULL', affected: 0 },
            ],
            rolledBack: true,
          },
        )
      }
      return {}
    })

    const { root, btn } = await mountDesign(pgConn)
    await (btn('保存修改').props.onClick as () => Promise<void>)()
    await flush()

    expect(tableLoadCount).toBe(1)
    expect(mock.alert).toHaveBeenCalledTimes(1)
    expect(String(mock.alert.mock.calls[0][0])).toContain('同一事务内全部回滚')
    expect(btn('保存修改').props.disabled).toBeFalsy()
    expect(text(root)).not.toContain('已锁定保存')
  })
})
