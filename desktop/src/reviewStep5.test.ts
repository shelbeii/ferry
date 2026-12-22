import { describe, expect, it } from 'vitest'
import appSrc from './App.vue?raw'
import sceneSrc from './components/ProjectScene.vue?raw'
import drawerSrc from './components/TaskDrawer.vue?raw'
import monSrc from './components/MonitorDialog.vue?raw'
import type { AppStatus, Inspect } from './ferry'
import type { Task } from './state'
import {
  beginSample,
  configureCoverage,
  forgetCoverage,
  isAppHealthy,
  isTargetDisconnected,
  type Coverage,
} from './projectCoverage'
import {
  cancelEffect,
  dbImportFailureHint,
  diagnosticTargets,
  diagnosticText,
  importHistory,
  taskFailureMessage,
} from './taskPolicy'

describe('Step 5 coverage, health and disconnected refresh (#28)', () => {
  it('excludes unhealthy static, unserved static, ZD problem and HTTPS problem from healthy/up', () => {
    const baseStatic = { name: 'web', type: 'static', current: { id: 'v1' } } as unknown as AppStatus
    expect(isAppHealthy(baseStatic)).toBe(true)
    expect(isAppHealthy({ ...baseStatic, healthy: false })).toBe(false)
    expect(isAppHealthy({ ...baseStatic, serving: 'nginx 里没有对应站点' })).toBe(false)

    const activeSvc = { name: 'api', type: 'binary', unit: 'shop-api.service', active: 'active', current: { id: 'v1' } } as unknown as AppStatus
    expect(isAppHealthy(activeSvc)).toBe(true)
    expect(isAppHealthy({ ...activeSvc, problem: '双槽切换未完成，请核实入口、槽位及运行版本' })).toBe(false)
    expect(isAppHealthy({ ...activeSvc, https: { enabled: true, problem: '证书即将过期' } } as unknown as AppStatus)).toBe(false)
    expect(isAppHealthy({ ...activeSvc, healthy: false })).toBe(false)
    expect(isAppHealthy({ ...activeSvc, sub: 'auto-restart' })).toBe(false)
    // 已部署定时任务若服务单元缺失（带 current），不能被误判为运行中
    const brokenJob = {
      name: 'cron',
      type: 'binary',
      current: { id: 'v1' },
      problem: '单元不存在',
      job: { timerActive: true, running: false },
    } as unknown as AppStatus
    expect(isAppHealthy(brokenJob)).toBe(false)
    // 未部署项无 current 时按未部署处理
    expect(isAppHealthy({ name: 'fresh', type: 'binary', active: 'inactive', problem: '单元不存在' } as unknown as AppStatus)).toBe(false)
  })

  it('tracks disconnected targets cleanly for KeepAlive re-entry reload', () => {
    const path = '/proj/ferry.yaml'
    const summaries: Record<string, Coverage> = {}
    const info = { project: 'demo', targets: [{ name: 'prod' }], apps: [{ name: 'api' }] } as unknown as Inspect
    summaries[path] = configureCoverage(path, info)
    const finish1 = beginSample(path, 'prod', summaries)
    finish1([{ name: 'api', type: 'binary', unit: 'u', active: 'active' } as unknown as AppStatus])
    expect(isTargetDisconnected(path, 'prod')).toBe(false)
    expect(summaries[path].up).toBe(1)

    const finish2 = beginSample(path, 'prod', summaries)
    finish2(null)
    expect(isTargetDisconnected(path, 'prod')).toBe(true)
    expect(summaries[path].disconnected).toBe(1)

    const finish3 = beginSample(path, 'prod', summaries)
    finish3([{ name: 'api', type: 'binary', unit: 'u', active: 'active', healthy: false } as unknown as AppStatus])
    expect(isTargetDisconnected(path, 'prod')).toBe(false)
    expect(summaries[path].up).toBe(0)
    forgetCoverage(path)
  })
})

describe('Step 5 multi-target diagnostics and cancel hints (#29, #30, #18)', () => {
  it('always recovers structured line.target and excludes confirmed succeeded hosts when failed is empty', () => {
    const t = {
      operation: 'deploy',
      status: 'failed',
      targetStates: [{ target: 'web1', phase: 'ok' }],
      lines: [
        { kind: 'info', target: 'web1', msg: 'ok' },
        { kind: 'error', target: 'web2', msg: 'switch err' },
      ],
    } as unknown as Task
    const diag = diagnosticTargets(t)
    expect(diag.multi).toBe(true)
    expect(diag.options).toEqual(['web2'])
  })

  it('combines runtime and uploading deploy cancel hints and handles native-install-tools', () => {
    const deployHint = cancelEffect({
      status: 'running',
      canceling: true,
      operation: 'deploy',
      targetStates: [
        { target: 'a', phase: 'runtime' },
        { target: 'b', phase: 'uploading' },
      ],
    })
    expect(deployHint).toContain('运行环境')
    expect(deployHint).toContain('已上传的文件可能保留')

    const toolsHint = cancelEffect({
      status: 'failed',
      cancelled: true,
      operation: 'db native-install-tools',
    })
    expect(toolsHint).toContain('服务器端数据库工具安装')

    const importHint = dbImportFailureHint({ status: 'failed', operation: 'db import-csv' })
    expect(importHint).toContain('导入已中止')
    expect(importHint).not.toContain('本地任务已中断')
    expect(dbImportFailureHint({ status: 'failed', operation: 'import-csv' })).toContain('已清空的表')
    expect(dbImportFailureHint({ status: 'failed', sqlFile: true })).toContain('已提交的 SQL')
  })

  it('scrubs db migrate-run and db native-run in importHistory and taskFailureMessage', () => {
    const mig = {
      operation: 'db migrate-run',
      status: 'failed',
      error: "ERROR 1062 Duplicate entry 'SENSITIVE_USER'",
      data: { phase: '复制数据', rows: 12, rawSql: 'SENSITIVE_USER' },
    } as unknown as Task
    expect(taskFailureMessage(mig)).not.toContain('SENSITIVE_USER')
    expect(JSON.stringify(importHistory(mig))).not.toContain('SENSITIVE_USER')
    expect(importHistory(mig)?.data).toMatchObject({ phase: '复制数据', rows: 12 })

    const nat = {
      operation: 'db native-run',
      status: 'failed',
      error: "pg_restore: SENSITIVE_USER",
      data: { action: 'restore', tool: 'pg_restore', stderr: 'SENSITIVE_USER' },
    } as unknown as Task
    expect(taskFailureMessage(nat)).not.toContain('SENSITIVE_USER')
    expect(JSON.stringify(importHistory(nat))).not.toContain('SENSITIVE_USER')
    // diagnosticText 也必须对 migrate-run / native-run 脱敏，不泄露原始错误与日志
    expect(diagnosticText({ ...mig, lines: [{ kind: 'error', msg: 'SENSITIVE_USER' }] } as unknown as Task, 'db1', l => l.msg ?? '')).not.toContain('SENSITIVE_USER')
    expect(diagnosticText({ ...nat, lines: [{ kind: 'error', msg: 'SENSITIVE_USER' }] } as unknown as Task, 'db1', l => l.msg ?? '')).not.toContain('SENSITIVE_USER')
  })
})

describe('Step 5 keyboard accessibility and MonitorDialog silenced recovery (#31, #08)', () => {
  it('keeps rail tooltips non-intercepting and sidebar rows free of nested buttons', () => {
    const railBlock = appSrc.slice(appSrc.indexOf('<nav class="rail"'), appSrc.indexOf('</nav>'))
    const tooltipTags = railBlock.match(/<el-tooltip\b[^>]*>/g) ?? []
    expect(tooltipTags.length).toBeGreaterThanOrEqual(7)
    for (const tag of tooltipTags) {
      expect(tag).toContain(':trigger-keys="[]"')
    }
    const projBlock = appSrc.slice(appSrc.indexOf('<ul class="projects">'), appSrc.indexOf('</aside>'))
    expect(projBlock).not.toContain('role="button"')
    expect(projBlock).toContain('class="prow-btn"')

    expect(sceneSrc).not.toContain('?.blur?.()')
    expect(drawerSrc).toContain('dbImportFailureHint(selected)')
    expect(drawerSrc).toContain('!!importKind(selected)')
    expect(drawerSrc).toContain('outline-offset: -2px')
    expect(monSrc).toContain("ev.silenced ? (ev.action === 'recovered' ? '恢复（已静默）' : '已静默')")
    expect(monSrc).toContain('deliveredChannels(ev)')
  })
})
