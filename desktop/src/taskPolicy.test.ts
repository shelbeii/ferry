import { describe, expect, it } from 'vitest'
import { bytes } from './ferry'
import {
  computeVirtualLogWindow,
  formatTaskProgressSummary,
  isNativeRun,
  isPercentProgressTask,
  resolveTaskAiRoute,
} from './taskPolicy'

describe('B201: resolveTaskAiRoute 区分独立连接、有效项目与已移除目标', () => {
  const ctx = {
    projects: [{ path: 'D:/work/mall/ferry.yaml' }],
    connections: [{ name: 'prod-box' }],
    connectionsPath: 'C:/Users/me/.ferry/connections.yaml',
    connPrefix: 'conn:',
  }

  it('独立连接任务正确解析到 conn:<name> 而不是 connections.yaml', () => {
    expect(resolveTaskAiRoute('c:\\Users\\me\\.ferry\\connections.yaml', 'prod-box', ctx)).toEqual({
      kind: 'connection',
      routePath: 'conn:prod-box',
      config: 'C:/Users/me/.ferry/connections.yaml',
      target: 'prod-box',
    })
  })

  it('有效项目任务按规范化路径命中项目', () => {
    expect(resolveTaskAiRoute('d:\\work\\mall\\ferry.yaml', 'srv-1', ctx)).toEqual({
      kind: 'project',
      routePath: 'D:/work/mall/ferry.yaml',
      config: 'D:/work/mall/ferry.yaml',
      target: 'srv-1',
    })
  })

  it('已移除的项目或已删除的独立连接返回 missing，绝不污染 currentPath', () => {
    expect(resolveTaskAiRoute('D:/removed/ferry.yaml', 'srv-1', ctx).kind).toBe('missing')
    expect(resolveTaskAiRoute('C:/Users/me/.ferry/connections.yaml', 'deleted-conn', ctx).kind).toBe('missing')
    expect(resolveTaskAiRoute(undefined, 'srv-1', ctx).kind).toBe('missing')
  })
})

describe('B202: db native-run 百分比进度摘要格式化', () => {
  it('复用了 isNativeRun，服务器端迁移与实例物理克隆按百分比显示而非字节速率', () => {
    const nativeMigrate = {
      operation: 'db native-run',
      title: '服务器端迁移数据库 · src / app → dst / app',
    }
    const nativeClone = {
      operation: 'db native-run',
      title: '实例物理克隆 · src',
    }
    expect(isNativeRun(nativeMigrate)).toBe(true)
    expect(isPercentProgressTask(nativeMigrate)).toBe(true)
    expect(
      formatTaskProgressSummary(nativeMigrate, { label: 'pg_basebackup', done: 63, total: 100, speed: 4, eta: 9 }, bytes),
    ).toBe('pg_basebackup · 63%')
    expect(
      formatTaskProgressSummary(nativeClone, { label: 'mysqlsh', done: 42, total: 100, speed: 5, eta: 11 }, bytes),
    ).toBe('mysqlsh · 42%')
    // 表数量进度仍原样返回
    expect(
      formatTaskProgressSummary(nativeMigrate, { label: '导出（3/20 表）', done: 3, total: 20 }, bytes),
    ).toBe('导出（3/20 表）')
    // 常规部署上传仍按字节和速率格式化
    const deploy = { operation: 'deploy', title: '部署 prod：api' }
    expect(
      formatTaskProgressSummary(deploy, { label: '上传 api.jar', done: 63, total: 100, speed: 10, eta: 4 }, bytes),
    ).toContain('63 B / 100 B')
  })
})

describe('B203: computeVirtualLogWindow 折行 >160 行向上滚动不空屏、不塌缩', () => {
  it('200 行 44px 折行日志从跟尾模式向上滚 60px 时视口非空且总高度一致', () => {
    const heights = Array.from({ length: 200 }, () => 44)
    const followWin = computeVirtualLogWindow({
      count: 200,
      viewHeight: 360,
      scrollTop: 0,
      followOutput: true,
      getRowHeight: (i) => heights[i],
    })
    expect(followWin.totalHeight).toBe(200 * 44)
    expect(followWin.end).toBe(200)
    expect(followWin.start).toBeLessThan(followWin.end)

    const scrolledUpTop = followWin.totalHeight - 360 - 60
    const freeWin = computeVirtualLogWindow({
      count: 200,
      viewHeight: 360,
      scrollTop: scrolledUpTop,
      followOutput: false,
      getRowHeight: (i) => heights[i],
    })
    expect(freeWin.totalHeight).toBe(followWin.totalHeight)
    expect(freeWin.end).toBeGreaterThan(freeWin.start)
    expect(freeWin.end - freeWin.start).toBeGreaterThan(10)
  })

  it('未测量完实高时即便 scrollTop 暂时超过 22px 估算总高，钳制后绝不产生空切片', () => {
    // 复现报告中的临界点：n=200，估算总高 4400，但折行容器真实 scrollTop 为 5606
    const win = computeVirtualLogWindow({
      count: 200,
      viewHeight: 360,
      scrollTop: 5606,
      followOutput: false,
      getRowHeight: () => 22,
    })
    expect(win.start).toBeLessThan(win.end)
    expect(win.end).toBe(200)
    expect(win.end - win.start).toBeGreaterThan(20)
  })

  it('滚动到最顶部时正确锚定第 0 行', () => {
    const win = computeVirtualLogWindow({
      count: 300,
      viewHeight: 360,
      scrollTop: 0,
      followOutput: false,
      getRowHeight: () => 48,
    })
    expect(win.start).toBe(0)
    expect(win.padTop).toBe(0)
    expect(win.end).toBeGreaterThan(0)
    expect(win.padBottom).toBeGreaterThan(0)
  })
})
