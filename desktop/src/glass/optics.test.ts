import { describe, expect, it } from 'vitest'
import { buttonPressScale, createSprings, fitButtonAxis, lensField, refractionProfile, rubber, stepSpring } from './optics'

describe('液态按钮按压缩放', () => {
  it('常规小按钮保持原有弹性比例', () => {
    const normal = buttonPressScale(80, 32, false, 1, 0, 0)
    expect(normal.scaleX).toBeCloseTo(1.16, 4)
    expect(normal.scaleY).toBeCloseTo(1.16, 4)
    const compact = buttonPressScale(60, 24, true, 1, 0, 0)
    expect(compact.scaleX).toBeCloseTo(1.08, 4)
    expect(compact.scaleY).toBeCloseTo(1.08, 4)
  })

  it('宽条按钮按像素上限约束横向放大与拖动拉伸，不超出内容框', () => {
    const wide = buttonPressScale(660, 24, true, 1, 0, 0)
    expect((wide.scaleX - 1) * 660).toBeLessThanOrEqual(8.01)
    expect(wide.scaleY).toBeCloseTo(wide.scaleX, 4)

    const dragged = buttonPressScale(660, 24, true, 1, 8, 0)
    expect((dragged.scaleX - 1) * 660).toBeLessThanOrEqual(12.2)

    const wideNormal = buttonPressScale(500, 36, false, 1, 8, 0)
    expect((wideNormal.scaleX - 1) * 500).toBeLessThanOrEqual(22.5)
  })
})

describe('玻璃按钮拖动边界', () => {
  it('有空间时保留拖动偏移和放大比例', () => {
    expect(fitButtonAxis(200, 120, 0, 400, -8, 1.2)).toEqual({ offset: -8, scale: 1.2 })
  })

  it('限制向外拖动，贴边按下和松手时保持原位', () => {
    for (const scale of [1.25, 1.1, 1.01, 1]) {
      expect(fitButtonAxis(60, 120, 0, 400, 0, scale)).toEqual({ offset: 0, scale: 1 })
      expect(fitButtonAxis(340, 120, 0, 400, 0, scale)).toEqual({ offset: 0, scale: 1 })
    }
    expect(fitButtonAxis(60, 120, 0, 400, -10, 1.25)).toEqual({ offset: 0, scale: 1 })
    expect(fitButtonAxis(340, 120, 0, 400, 10, 1.25)).toEqual({ offset: 0, scale: 1 })
  })

  it('向内拖动时按边缘余量连续限制放大', () => {
    const left = fitButtonAxis(60, 120, 0, 400, 10, 1.25)
    const right = fitButtonAxis(340, 120, 0, 400, -10, 1.25)
    expect(left.offset).toBe(10)
    expect(right.offset).toBe(-10)
    expect(60 + left.offset - 60 * left.scale).toBeCloseTo(0)
    expect(340 + right.offset + 60 * right.scale).toBeCloseTo(400)
  })

  it('可见区较窄时限制放大，保留滚动导致的原始边界', () => {
    expect(fitButtonAxis(50, 100, 0, 110, 8, 1.25)).toEqual({ offset: 3, scale: 1 })
    expect(fitButtonAxis(60, 120, 0, 90, -8, 1.25)).toEqual({ offset: 0, scale: 1 })
    expect(fitButtonAxis(45, 120, 0, 90, 0, 1)).toEqual({ offset: 0, scale: 1 })
  })
})

// 从位移图里读回某个像素的取样偏移（像素）
function offsetAt(field: ReturnType<typeof lensField>, x: number, y: number) {
  const i = (y * field.width + x) * 4
  return [(field.pixels[i] / 255 - .5) * field.scale, (field.pixels[i + 1] / 255 - .5) * field.scale]
}

describe('折射轮廓', () => {
  it('边缘附近最强，进入平顶后为零', () => {
    expect(refractionProfile(1)).toBe(0)
    expect(refractionProfile(.6)).toBeLessThan(.1)
    expect(Math.max(...[0, .01, .02, .05, .1].map(refractionProfile))).toBeCloseTo(1, 1)
    expect(refractionProfile(.05)).toBeGreaterThan(refractionProfile(.4))
  })
})

describe('位移图', () => {
  const field = lensField({ width: 120, height: 40, radius: 20, bezel: 12, edge: 10 })

  it('中间平顶不偏移', () => {
    const [x, y] = offsetAt(field, 60, 20)
    expect(Math.abs(x)).toBeLessThan(.2)
    expect(Math.abs(y)).toBeLessThan(.2)
  })

  it('边缘往里取背景，左右对称', () => {
    const [left] = offsetAt(field, 1, 20)
    const [right] = offsetAt(field, 118, 20)
    expect(left).toBeGreaterThan(2)
    expect(right).toBeLessThan(-2)
    expect(left).toBeCloseTo(-right, 0)
    const [, top] = offsetAt(field, 60, 1)
    expect(top).toBeGreaterThan(2)
  })

  it('圆角外面保持中性', () => {
    const [x, y] = offsetAt(field, 0, 0)
    expect(Math.abs(x)).toBeLessThan(.2)
    expect(Math.abs(y)).toBeLessThan(.2)
  })

  it('放大时整体往中心取', () => {
    const lens = lensField({ width: 100, height: 100, radius: 50, bezel: 10, edge: 0, magnify: .2 })
    const [x] = offsetAt(lens, 70, 50)
    expect(x).toBeCloseTo(-.2 * 20.5, 0)
  })
})

describe('弹簧', () => {
  it('慢帧也收敛，欠阻尼时有回弹', () => {
    let state = { value: 0, velocity: 0 }
    let peak = 0
    for (let i = 0; i < 120; i++) {
      state = stepSpring(state, 1, i % 10 === 0 ? .2 : 1 / 60, { stiffness: 400, damping: 18 })
      peak = Math.max(peak, state.value)
    }
    expect(peak).toBeGreaterThan(1.05)
    expect(state.value).toBeCloseTo(1, 2)
  })

  it('共用一个帧循环，停下后不再申请帧，写回调里改目标不会重复申请', () => {
    const queue: FrameRequestCallback[] = []
    let requests = 0
    const clock = { request: (fn: FrameRequestCallback) => { requests++; queue.push(fn); return requests }, cancel: () => {} }
    let retargeted = false
    const springs = createSprings([{ stiffness: 400, damping: 40 }, { stiffness: 400, damping: 40 }], ([a]) => {
      if (!retargeted && a > .5) { retargeted = true; springs.to(1, 3) }
    }, clock)
    springs.to(0, 1)
    springs.to(0, 1)
    expect(queue.length).toBe(1)
    let time = 0
    while (queue.length) {
      expect(queue.length).toBe(1)
      queue.shift()!(time += 16)
    }
    expect(springs.value(0)).toBe(1)
    expect(springs.value(1)).toBe(3)
    expect(springs.running).toBe(false)
  })

  it('中途换弹性参数：位置和速度接着走，之后按新参数变慢', () => {
    const queue: FrameRequestCallback[] = []
    const clock = { request: (fn: FrameRequestCallback) => { queue.push(fn); return queue.length }, cancel: () => {} }
    let seen = 0
    const springs = createSprings([{ stiffness: 500, damping: 30, precision: .002 }], ([v]) => { seen = v }, clock)
    springs.jump(0, 1)
    springs.tune(0, { stiffness: 100, damping: 14, precision: .002 })
    springs.to(0, 0)
    let time = 0
    for (let i = 0; i < 6; i++) queue.shift()!(time += 1000 / 60)
    // 100 / 14 的弹簧 0.1 秒内还落不到一半；500 / 30 的早就过半了
    expect(seen).toBeGreaterThan(.5)
    while (queue.length) queue.shift()!(time += 1000 / 60)
    expect(springs.value(0)).toBe(0)
  })

  it('write 回调内部调用 stop() 后不再额外预约下一帧 RAF，且 to() 能唤醒被中途停下的同目标弹簧', () => {
    const queue: FrameRequestCallback[] = []
    const clock = { request: (fn: FrameRequestCallback) => { queue.push(fn); return queue.length }, cancel: () => {} }
    let stopOnFirst = true
    const springs = createSprings([{ stiffness: 300, damping: 24, precision: .005 }], () => {
      if (stopOnFirst) { stopOnFirst = false; springs.stop() }
    }, clock)

    springs.to(0, 1)
    expect(queue.length).toBe(1)
    queue.shift()!(16)
    expect(queue.length).toBe(0)
    expect(springs.running).toBe(false)
    expect(springs.value(0)).toBeLessThan(1)

    // 同一目标 1 尚未到达时再次 to(0, 1) 必须能重新唤醒并收敛到位
    springs.to(0, 1)
    expect(springs.running).toBe(true)
    let t = 32
    while (queue.length) queue.shift()!(t += 16)
    expect(springs.value(0)).toBe(1)
  })

  it('橡皮筋不超过上限', () => {
    expect(rubber(1000, 8)).toBeLessThanOrEqual(8)
    expect(rubber(-1000, 8)).toBeGreaterThanOrEqual(-8)
    expect(rubber(10, 8)).toBeLessThan(10)
    expect(rubber(0, 8)).toBe(0)
  })
})
