import { describe, expect, it, vi } from 'vitest'
import type { DbResult, DbTableInfo } from './db'
import { createTableViewLoader, fallbackFilterColumns, tableColumnsChanged, type TableLoadRun } from './dbTableLoad'

function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: Error) => void
  const done = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  const cancel = vi.fn()
  const run: TableLoadRun<T> = { done, cancel }
  return { run, resolve, reject, cancel }
}

const sampleInfo: DbTableInfo = {
  name: 'treesync_pilot_test',
  type: 'table',
  columns: [
    { name: 'record_id', type: 'varchar(64)', nullable: false, default: null, key: true },
    { name: 'title', type: 'varchar(128)', nullable: true, default: null },
  ],
  indexes: [],
  foreign: [],
  primaryKey: ['record_id'],
  key: ['record_id'],
  ddl: 'CREATE TABLE ...',
}

const sampleRows: DbResult = {
  sql: 'SELECT * FROM `zhsd_pro`.`treesync_pilot_test` LIMIT 200',
  columns: [
    { name: 'record_id', type: 'VARCHAR' },
    { name: 'title', type: 'VARCHAR' },
  ],
  rows: [['PILOT-01', 'hello']],
  ms: 67,
}

describe('createTableViewLoader', () => {
  it('renders initial rows immediately without blocking on slow TableInfo', async () => {
    const rowsRun = deferred<DbResult>()
    const infoRun = deferred<DbTableInfo>()
    let info: DbTableInfo | null = null
    let result: DbResult | null = null
    let rowsLoading = false
    let infoLoading = false

    const fetchRows = vi.fn(() => rowsRun.run)
    const fetchInfo = vi.fn(() => infoRun.run)
    const loader = createTableViewLoader({
      fetchRows,
      fetchInfo,
      getInfo: () => info,
      onRows: (r) => { result = r },
      onRowsError: () => {},
      onRowsLoading: (v) => { rowsLoading = v },
      onInfo: (ti) => { info = ti },
      onInfoError: () => {},
      onInfoLoading: (v) => { infoLoading = v },
    })

    const p = loader.loadRows()
    expect(fetchRows).toHaveBeenCalledTimes(1)
    expect(fetchInfo).toHaveBeenCalledTimes(1)
    expect(rowsLoading).toBe(true)
    expect(infoLoading).toBe(true)

    // Rows return first while TableInfo is still pending
    rowsRun.resolve(sampleRows)
    expect(await p).toBe(true)
    expect(result).toBe(sampleRows)
    expect(rowsLoading).toBe(false)
    expect(info).toBeNull()
    expect(infoLoading).toBe(true)

    // Filter bar still gets fallback columns immediately
    expect(fallbackFilterColumns(info, result).map((c) => c.name)).toEqual(['record_id', 'title'])

    // TableInfo arrives later in background
    infoRun.resolve(sampleInfo)
    await Promise.resolve()
    await Promise.resolve()
    expect(info).toBe(sampleInfo)
    expect(infoLoading).toBe(false)
  })

  it('reuses cached TableInfo on data refresh and only refetches when columns change or explicitly requested', async () => {
    let info: DbTableInfo | null = sampleInfo
    const fetchRows = vi.fn(() => {
      const d = deferred<DbResult>()
      d.resolve(sampleRows)
      return d.run
    })
    const fetchInfo = vi.fn(() => {
      const d = deferred<DbTableInfo>()
      d.resolve(sampleInfo)
      return d.run
    })

    const loader = createTableViewLoader({
      fetchRows,
      fetchInfo,
      getInfo: () => info,
      onRows: () => {},
      onRowsError: () => {},
      onRowsLoading: () => {},
      onInfo: (ti) => { info = ti },
      onInfoError: () => {},
      onInfoLoading: () => {},
    })

    // Data refresh with unchanged columns must NOT fetch TableInfo
    await loader.loadRows()
    expect(fetchRows).toHaveBeenCalledTimes(1)
    expect(fetchInfo).toHaveBeenCalledTimes(0)

    // External ALTER TABLE adds a column -> rows return immediately & trigger background TableInfo refresh
    fetchRows.mockImplementationOnce(() => {
      const d = deferred<DbResult>()
      d.resolve({
        ...sampleRows,
        columns: [...sampleRows.columns!, { name: 'extra_col', type: 'INT' }],
      })
      return d.run
    })
    await loader.loadRows()
    expect(fetchInfo).toHaveBeenCalledTimes(1)

    // Explicit structure refresh (e.g. Structure/DDL tab refresh button)
    await loader.loadInfo(true)
    expect(fetchInfo).toHaveBeenCalledTimes(2)
  })

  it('cancels both active rows and info requests on dispose', () => {
    const rowsRun = deferred<DbResult>()
    const infoRun = deferred<DbTableInfo>()
    const loader = createTableViewLoader({
      fetchRows: () => rowsRun.run,
      fetchInfo: () => infoRun.run,
      getInfo: () => null,
      onRows: () => {},
      onRowsError: () => {},
      onRowsLoading: () => {},
      onInfo: () => {},
      onInfoError: () => {},
      onInfoLoading: () => {},
    })

    void loader.loadRows()
    loader.dispose()
    expect(rowsRun.cancel).toHaveBeenCalledTimes(1)
    expect(infoRun.cancel).toHaveBeenCalledTimes(1)
  })
})

describe('tableColumnsChanged', () => {
  it('detects added, removed, or renamed columns', () => {
    expect(tableColumnsChanged(sampleInfo.columns, sampleRows.columns)).toBe(false)
    expect(tableColumnsChanged(sampleInfo.columns, undefined)).toBe(false)
    expect(tableColumnsChanged(sampleInfo.columns, [{ name: 'record_id', type: 'VARCHAR' }])).toBe(true)
    expect(tableColumnsChanged(sampleInfo.columns, [
      { name: 'record_id', type: 'VARCHAR' },
      { name: 'renamed', type: 'VARCHAR' },
    ])).toBe(true)
  })
})
