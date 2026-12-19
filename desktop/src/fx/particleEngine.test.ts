import { afterEach, describe, expect, it, vi } from 'vitest'
import { createEngine, inkPoints, type EffectSpec, type Ink, type View } from './particleEngine'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

interface PutCall {
  rx: number
  ry: number
  rw: number
  rh: number
}

function makeFakeCanvas() {
  const puts: PutCall[] = []
  const ctx = {
    createImageData(width: number, height: number) {
      return { width, height, data: new Uint8ClampedArray(width * height * 4) }
    },
    putImageData(_im: ImageData, _dx: number, _dy: number, rx: number, ry: number, rw: number, rh: number) {
      puts.push({ rx, ry, rw, rh })
    },
  }
  const canvas = {
    width: 0,
    height: 0,
    getContext: () => ctx,
  } as unknown as HTMLCanvasElement
  return { canvas, puts }
}

function makeSpec(overrides: Partial<EffectSpec> = {}): EffectSpec {
  return {
    id: 1,
    kind: 'open',
    rect: { left: 900, top: 600, width: 240, height: 120 },
    radius: 12,
    min: 120,
    density: 200,
    pace: 1,
    colors: [[79, 70, 229]],
    maxAlpha: 0.78,
    slow: 1,
    closeMs: 110,
    ...overrides,
  }
}

describe('particleEngine 首帧位置与并发墨点修复', () => {
  it.each([0.05, 0.65])('右下角弹层首次及第二次绘制不会因未初始化 (0,0) 扩张到左上角（随机值 %s）', (sample) => {
    vi.spyOn(Math, 'random').mockReturnValue(sample)
    let now = 1000
    vi.spyOn(performance, 'now').mockImplementation(() => now)
    const rafQueue: Array<(t: number) => void> = []
    vi.stubGlobal('requestAnimationFrame', (cb: (t: number) => void) => {
      rafQueue.push(cb)
      return rafQueue.length
    })

    const { canvas, puts } = makeFakeCanvas()
    const engine = createEngine(canvas, () => {})!
    const view: View = { width: 1600, height: 1000, dpr: 1 }

    engine.start(makeSpec({ id: 1, kind: 'open' }), view)
    // 粒子会延迟出现，第一次 RAF 可能没有可绘制的粒子。覆盖立即和延迟绘制两种情况。
    for (let i = 0; i < 8 && puts.length < 2; i++) {
      now += 16
      rafQueue.shift()!(now)
    }

    expect(puts.length).toBeGreaterThanOrEqual(2)
    // 弹窗中心在 (1020, 660)，最大扩散距离约 220px，绝不可能触达 (0, 0) 左上角
    for (const p of puts) {
      expect(p.rx).toBeGreaterThan(500)
      expect(p.ry).toBeGreaterThan(300)
    }
  })

  it('inkWorker 抢先于首帧 RAF 返回时，applyInk 不会用 (0,0) 拉出全屏斜线', () => {
    let now = 2000
    vi.spyOn(performance, 'now').mockImplementation(() => now)
    const rafQueue: Array<(t: number) => void> = []
    vi.stubGlobal('requestAnimationFrame', (cb: (t: number) => void) => {
      rafQueue.push(cb)
      return rafQueue.length
    })

    const { canvas, puts } = makeFakeCanvas()
    const engine = createEngine(canvas, () => {})!
    const view: View = { width: 1600, height: 1000, dpr: 1 }

    engine.start(makeSpec({ id: 2, kind: 'open', inkLater: true }), view)
    // 8ms 后（首帧 RAF 前）墨点到达，部分粒子此时 delay < 8ms (k > 0)
    now += 8
    const ink: Ink = { idx: new Uint32Array([0, 1, 2, 10, 20]), bx: 40, by: 30, bw: 80 }
    engine.applyInk(2, ink)

    now += 12
    rafQueue.shift()!(now)
    now += 16
    rafQueue.shift()!(now)

    expect(puts.length).toBeGreaterThanOrEqual(2)
    for (const p of puts) {
      expect(p.rx).toBeGreaterThan(500)
      expect(p.ry).toBeGreaterThan(300)
    }
  })

  it('全部图形被滚动裁剪框 sh.c 裁空时，inkPoints 安全返回 null 且不向 getImageData 传入 NaN', () => {
    const getImageData = vi.fn(() => ({ data: new Uint8ClampedArray(16) }))
    class FakeOffscreenCanvas {
      width: number
      height: number
      constructor(w: number, h: number) {
        this.width = w
        this.height = h
      }
      getContext() {
        return {
          canvas: this,
          setTransform: () => {},
          clearRect: () => {},
          scale: () => {},
          save: () => {},
          restore: () => {},
          beginPath: () => {},
          rect: () => {},
          clip: () => {},
          roundRect: () => {},
          fill: () => {},
          stroke: () => {},
          getImageData,
        }
      }
    }
    vi.stubGlobal('OffscreenCanvas', FakeOffscreenCanvas)
    const out = inkPoints(
      [
        { k: 'b', x: 10, y: 10, w: 80, h: 30, r: 4, fill: true, c: [0, 100, 200, 80] },
        { k: 'b', x: 20, y: 210, w: 90, h: 24, r: 4, fill: false, c: [0, 100, 200, 80] },
      ],
      300,
      260,
    )
    expect(out).toBeNull()
    expect(getImageData).not.toHaveBeenCalled()
  })

  it('并发效果下先 start(1) 不会清掉已经提前到达的 id=2 的 pendingInk', () => {
    let now = 3000
    vi.spyOn(performance, 'now').mockImplementation(() => now)
    const rafQueue: Array<(t: number) => void> = []
    vi.stubGlobal('requestAnimationFrame', (cb: (t: number) => void) => {
      rafQueue.push(cb)
      return rafQueue.length
    })

    const { canvas, puts } = makeFakeCanvas()
    const engine = createEngine(canvas, () => {})!
    const view: View = { width: 1600, height: 1000, dpr: 1 }

    // id=1 和 id=2 的墨点提前到达（id=2 为关闭效果，依赖墨点解除 waiting）
    const ink1: Ink = { idx: new Uint32Array([0, 1, 2]), bx: 10, by: 10, bw: 20 }
    engine.applyInk(1, ink1)
    engine.applyInk(2, null)

    engine.start(makeSpec({ id: 1, kind: 'open', inkLater: true }), view)
    engine.start(makeSpec({ id: 2, kind: 'close', inkLater: true, rect: { left: 200, top: 200, width: 180, height: 90 } }), view)

    // 16ms 后首帧即可绘制 id=2 的散开粒子，无需空等 100ms 超时
    now += 16
    rafQueue.shift()!(now)
    expect(puts.length).toBeGreaterThan(0)
    // id=2 在 left=200，若 id=2 仍在 waiting 则 rx 会 >500（仅有 id=1）；此处 rx 应覆盖到 id=2 的左侧区域
    expect(puts[0].rx).toBeLessThan(300)
  })

  it('关闭效果收到 null 墨点后立刻解除 waiting，不空等 100ms', () => {
    let now = 4000
    vi.spyOn(performance, 'now').mockImplementation(() => now)
    const rafQueue: Array<(t: number) => void> = []
    vi.stubGlobal('requestAnimationFrame', (cb: (t: number) => void) => {
      rafQueue.push(cb)
      return rafQueue.length
    })

    const { canvas, puts } = makeFakeCanvas()
    const engine = createEngine(canvas, () => {})!
    const view: View = { width: 1600, height: 1000, dpr: 1 }

    engine.start(makeSpec({ id: 5, kind: 'close', inkLater: true }), view)
    // 未收到墨点时，首帧处于 waiting，不输出粒子
    now += 16
    rafQueue.shift()!(now)
    expect(puts.length).toBe(0)

    // 收到 null 墨点后立刻解锁
    engine.applyInk(5, null)
    now += 20
    rafQueue.shift()!(now)
    expect(puts.length).toBe(1)
  })

  it('240Hz 高刷屏（dt=4.17ms）与 60Hz 屏幕（dt=16.67ms）在相同时刻保持一致的粒子拖尾像素覆盖量', () => {
    const measureLitPixelsAt120ms = (stepMs: number) => {
      vi.spyOn(Math, 'random').mockReturnValue(0.42)
      let now = 5000
      vi.spyOn(performance, 'now').mockImplementation(() => now)
      const rafQueue: Array<(t: number) => void> = []
      vi.stubGlobal('requestAnimationFrame', (cb: (t: number) => void) => {
        rafQueue.push(cb)
        return rafQueue.length
      })
      let lastImg: ImageData | null = null
      const ctx = {
        createImageData(width: number, height: number) {
          return { width, height, data: new Uint8ClampedArray(width * height * 4) }
        },
        putImageData(im: ImageData) {
          lastImg = im
        },
      }
      const canvas = { width: 0, height: 0, getContext: () => ctx } as unknown as HTMLCanvasElement
      const engine = createEngine(canvas, () => {})!
      engine.start(makeSpec({ id: 9, kind: 'open', min: 160, density: 180 }), { width: 1600, height: 1000, dpr: 1 })
      while (now < 5120 && rafQueue.length) {
        now = Math.min(5120, now + stepMs)
        rafQueue.shift()!(now)
      }
      let lit = 0
      const data = lastImg!.data
      for (let i = 3; i < data.length; i += 4) if (data[i] > 8) lit++
      return lit
    }

    const lit60 = measureLitPixelsAt120ms(16.67)
    const lit240 = measureLitPixelsAt120ms(4.1675)
    expect(lit60).toBeGreaterThan(100)
    // 归一化后 240Hz 的有墨拖尾像素数不会坍缩成 1/4，与 60Hz 误差在 15% 以内
    expect(lit240).toBeGreaterThan(lit60 * 0.85)
    expect(lit240).toBeLessThan(lit60 * 1.15)
  })
})
