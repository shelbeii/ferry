import type { DbColumn, DbColumnInfo, DbResult, DbTableInfo } from './db'

export interface TableLoadRun<T> {
  done: Promise<T>
  cancel: () => void
}

/** 行结果里的列名或列数与缓存的表结构不一致时，说明外部可能改过表结构，需要后台静默刷新结构。 */
export function tableColumnsChanged(infoCols: readonly DbColumnInfo[], rowCols?: readonly DbColumn[]): boolean {
  if (!rowCols) return false
  if (infoCols.length !== rowCols.length) return true
  for (let i = 0; i < infoCols.length; i++) {
    if (infoCols[i].name !== rowCols[i].name) return true
  }
  return false
}

/** 表结构尚未返回前，先用行结果里的列名与类型兜底，筛选/排序面板立即可用。 */
export function fallbackFilterColumns(info: DbTableInfo | null, result: DbResult | null): DbColumnInfo[] {
  if (info) return info.columns
  return (result?.columns ?? []).map((c) => ({ name: c.name, type: c.type, nullable: true, default: null }))
}

export interface TableViewLoaderDeps {
  fetchRows: () => TableLoadRun<DbResult>
  fetchInfo: () => TableLoadRun<DbTableInfo>
  getInfo: () => DbTableInfo | null
  onRows: (r: DbResult) => void
  onRowsError: (msg: string) => void
  onRowsLoading: (loading: boolean) => void
  onInfo: (ti: DbTableInfo) => void
  onInfoError: (msg: string) => void
  onInfoLoading: (loading: boolean) => void
}

/**
 * 协调表标签页的数据加载与表结构加载：
 * - 首屏并行发起 rows 与 table，但 rows 返回即渲染，不因元数据慢而阻塞表格；
 * - 「数据」页点刷新时复用已缓存的表结构，仅刷新行数据（列集合变化时后台自动同步结构）；
 * - 切到「结构 / 建表语句」页点刷新或设计表保存后，显式刷新表结构。
 */
export function createTableViewLoader(deps: TableViewLoaderDeps) {
  let rowsSeq = 0
  let activeRows: TableLoadRun<DbResult> | null = null
  let infoSeq = 0
  let activeInfo: TableLoadRun<DbTableInfo> | null = null
  let activeInfoDone: Promise<void> | null = null

  function cancelRows() {
    activeRows?.cancel()
    activeRows = null
  }

  function cancelInfo() {
    activeInfo?.cancel()
    activeInfo = null
    activeInfoDone = null
  }

  function loadInfo(force = false): Promise<void> {
    if (!force) {
      if (deps.getInfo()) return Promise.resolve()
      if (activeInfoDone) return activeInfoDone
    } else {
      cancelInfo()
    }
    const seq = ++infoSeq
    deps.onInfoLoading(true)
    deps.onInfoError('')
    const req = deps.fetchInfo()
    activeInfo = req
    const done = req.done.then(
      (ti) => {
        if (seq !== infoSeq) return
        deps.onInfo(ti)
      },
      (e) => {
        if (seq !== infoSeq) return
        deps.onInfoError((e as Error).message)
      },
    ).finally(() => {
      if (activeInfo === req) {
        activeInfo = null
        activeInfoDone = null
      }
      if (seq === infoSeq) deps.onInfoLoading(false)
    })
    activeInfoDone = done
    return done
  }

  async function loadRows(opts: { refreshInfo?: boolean } = {}): Promise<boolean> {
    const seq = ++rowsSeq
    cancelRows()
    deps.onRowsLoading(true)
    deps.onRowsError('')
    const req = deps.fetchRows()
    activeRows = req
    if (opts.refreshInfo) {
      void loadInfo(true)
    } else if (!deps.getInfo() && !activeInfo) {
      void loadInfo(false)
    }
    try {
      const r = await req.done
      if (seq !== rowsSeq) return false
      deps.onRows(r)
      if (!opts.refreshInfo) {
        const cur = deps.getInfo()
        if (cur && tableColumnsChanged(cur.columns, r.columns)) {
          void loadInfo(true)
        }
      }
      return true
    } catch (e) {
      if (seq !== rowsSeq) return false
      deps.onRowsError((e as Error).message)
      return false
    } finally {
      if (activeRows === req) activeRows = null
      if (seq === rowsSeq) deps.onRowsLoading(false)
    }
  }

  function cancel() {
    rowsSeq++
    infoSeq++
    cancelRows()
    cancelInfo()
    deps.onRowsLoading(false)
    deps.onInfoLoading(false)
  }

  function dispose() {
    rowsSeq++
    infoSeq++
    cancelRows()
    cancelInfo()
  }

  return { loadRows, loadInfo, cancel, dispose }
}
