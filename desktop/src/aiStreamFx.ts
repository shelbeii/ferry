// 轻量级 AI 流式叠加 Canvas 特效层：服务于「激光蚀刻」火星粒子与「神经电弧」字间跃迁微电弧。
// 无活跃粒子/电弧时自动休眠（零 RAF 占用），自动适配亮色/暗色及全部 Ferry 主题主色。

import type { AiStreamEffect } from './aiStreamEffect'
import { reducedMotion } from './glass/runtime'

interface Spark {
  x: number
  y: number
  vx: number
  vy: number
  life: number
  decay: number
  size: number
  hot: boolean
}

interface Arc {
  x1: number
  y1: number
  mx: number
  my: number
  x2: number
  y2: number
  life: number
}

export class AiStreamFx {
  private canvas: HTMLCanvasElement
  private host: HTMLElement
  private ctx: CanvasRenderingContext2D | null
  private sparks: Spark[] = []
  private arcs: Arc[] = []
  private lastAnchor: { x: number; y: number } | null = null
  private rafId = 0
  private lastTime = 0
  private ro?: ResizeObserver

  constructor(canvas: HTMLCanvasElement, host: HTMLElement) {
    this.canvas = canvas
    this.host = host
    this.ctx = canvas.getContext('2d')
    this.syncSize()
    if (typeof ResizeObserver !== 'undefined') {
      this.ro = new ResizeObserver(() => this.syncSize())
      this.ro.observe(host)
    }
  }

  syncSize() {
    if (!this.ctx) return
    const dpr = Math.min(2, window.devicePixelRatio || 1)
    const w = Math.max(1, this.host.clientWidth)
    const h = Math.max(1, this.host.clientHeight)
    const cw = Math.round(w * dpr)
    const ch = Math.round(h * dpr)
    if (this.canvas.width !== cw || this.canvas.height !== ch) {
      this.canvas.width = cw
      this.canvas.height = ch
      this.ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
    }
  }

  /** 按最新出现的字符节点位置，在对应特效下触发激光火星或神经电弧。 */
  triggerAtElement(effect: AiStreamEffect, el: Element | null) {
    if (!el || !this.ctx || reducedMotion()) return
    if (effect !== 'laser' && effect !== 'arc') return
    const hr = this.host.getBoundingClientRect()
    const r = el.getBoundingClientRect()
    if (r.width <= 0 || r.height <= 0) return
    // 元素滚动出可视区域外时不绘制，避免越界飞点
    if (r.bottom < hr.top || r.top > hr.bottom || r.right < hr.left || r.left > hr.right) return
    const x = r.right - hr.left
    const y = r.top + r.height * 0.5 - hr.top
    if (effect === 'laser') this.spawnSparks(x, y)
    else this.spawnArc(x, y)
  }

  resetAnchor() {
    this.lastAnchor = null
  }

  clear() {
    this.sparks.length = 0
    this.arcs.length = 0
    this.lastAnchor = null
    if (this.rafId) {
      cancelAnimationFrame(this.rafId)
      this.rafId = 0
    }
    if (this.ctx) this.ctx.clearRect(0, 0, this.host.clientWidth, this.host.clientHeight)
  }

  destroy() {
    this.clear()
    this.ro?.disconnect()
    this.ro = undefined
  }

  private spawnSparks(x: number, y: number) {
    if (this.sparks.length > 72) this.sparks.splice(0, this.sparks.length - 60)
    const n = 2 + (Math.random() > 0.55 ? 1 : 0)
    for (let i = 0; i < n; i++) {
      const angle = -Math.PI * (0.15 + Math.random() * 0.85) + (Math.random() - 0.5) * 0.8
      const speed = 34 + Math.random() * 72
      this.sparks.push({
        x,
        y,
        vx: Math.cos(angle) * speed,
        vy: Math.sin(angle) * speed - 16,
        life: 1,
        decay: 3.4 + Math.random() * 2.2,
        size: 1.1 + Math.random() * 1.4,
        hot: Math.random() > 0.4,
      })
    }
    this.wake()
  }

  private spawnArc(x: number, y: number) {
    if (this.lastAnchor) {
      const dist = Math.hypot(x - this.lastAnchor.x, y - this.lastAnchor.y)
      if (dist > 3 && dist < 170) {
        const mx = (this.lastAnchor.x + x) / 2 + (Math.random() - 0.5) * Math.min(18, dist * 0.45)
        const my = (this.lastAnchor.y + y) / 2 + (Math.random() - 0.5) * Math.min(14, dist * 0.4)
        this.arcs.push({ x1: this.lastAnchor.x, y1: this.lastAnchor.y, mx, my, x2: x, y2: y, life: 1 })
        if (this.arcs.length > 26) this.arcs.shift()
        this.wake()
      }
    }
    this.lastAnchor = { x, y }
  }

  private wake() {
    if (!this.rafId) {
      this.lastTime = performance.now()
      this.rafId = requestAnimationFrame((now) => this.loop(now))
    }
  }

  private primaryColor(): string {
    const c = getComputedStyle(document.documentElement).getPropertyValue('--el-color-primary').trim()
    return c || '#4f46e5'
  }

  private loop(now: number) {
    this.rafId = 0
    const ctx = this.ctx
    if (!ctx) return
    this.syncSize()
    const dt = Math.min(0.05, Math.max(0.004, (now - this.lastTime) / 1000))
    this.lastTime = now
    ctx.clearRect(0, 0, this.host.clientWidth, this.host.clientHeight)

    for (let i = this.sparks.length - 1; i >= 0; i--) {
      const p = this.sparks[i]
      p.x += p.vx * dt
      p.y += p.vy * dt
      p.vy += 170 * dt
      p.life -= p.decay * dt
      if (p.life <= 0) {
        this.sparks.splice(i, 1)
        continue
      }
      ctx.save()
      ctx.globalAlpha = Math.max(0, p.life)
      ctx.fillStyle = p.hot ? '#fde68a' : '#f97316'
      ctx.shadowColor = '#f97316'
      ctx.shadowBlur = 6
      ctx.beginPath()
      ctx.arc(p.x, p.y, p.size * p.life, 0, Math.PI * 2)
      ctx.fill()
      ctx.restore()
    }

    if (this.arcs.length) {
      const primary = this.primaryColor()
      for (let i = this.arcs.length - 1; i >= 0; i--) {
        const a = this.arcs[i]
        a.life -= dt * 5.2
        if (a.life <= 0) {
          this.arcs.splice(i, 1)
          continue
        }
        ctx.save()
        ctx.globalAlpha = Math.max(0, a.life * 0.9)
        ctx.strokeStyle = primary
        ctx.lineWidth = 1.6 * a.life + 0.5
        ctx.shadowColor = '#38bdf8'
        ctx.shadowBlur = 7
        ctx.beginPath()
        ctx.moveTo(a.x1, a.y1)
        ctx.lineTo(a.mx, a.my)
        ctx.lineTo(a.x2, a.y2)
        ctx.stroke()
        ctx.restore()
      }
    }

    if (this.sparks.length || this.arcs.length) {
      this.rafId = requestAnimationFrame((t) => this.loop(t))
    }
  }
}
