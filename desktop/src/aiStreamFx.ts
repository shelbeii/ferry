// 轻量级 AI 流式叠加 Canvas 特效层：服务于「激光蚀刻」火星粒子与「神经电弧」字间跃迁微电弧。
// 无活跃粒子/电弧时自动休眠（零 RAF 占用），采用预渲染径向辉光贴图替代每帧数十次 Canvas shadowBlur 高斯模糊。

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

const SPRITE_SIZE = 32
const spriteCache = new Map<string, HTMLCanvasElement>()

function getSparkSprite(key: string, core: string, mid: string, outer: string): HTMLCanvasElement | null {
  const hit = spriteCache.get(key)
  if (hit) return hit
  if (typeof document === 'undefined' || typeof document.createElement !== 'function') return null
  const c = document.createElement('canvas')
  c.width = SPRITE_SIZE
  c.height = SPRITE_SIZE
  const g = c.getContext('2d')
  if (!g) return null
  const half = SPRITE_SIZE / 2
  const grad = g.createRadialGradient(half, half, 0, half, half, half)
  grad.addColorStop(0, core)
  grad.addColorStop(0.24, mid)
  grad.addColorStop(0.55, outer)
  grad.addColorStop(1, 'rgba(0, 0, 0, 0)')
  g.fillStyle = grad
  g.fillRect(0, 0, SPRITE_SIZE, SPRITE_SIZE)
  spriteCache.set(key, c)
  return c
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
  private cachedTopInset = 0
  private cachedBottomInset = 0
  private insetStamp = 0
  private cachedPrimary = ''
  private primaryStamp = 0

  constructor(canvas: HTMLCanvasElement, host: HTMLElement) {
    this.canvas = canvas
    this.host = host
    this.ctx = canvas.getContext('2d')
    this.syncSize()
    if (typeof ResizeObserver !== 'undefined') {
      this.ro = new ResizeObserver(() => {
        this.insetStamp = 0
        this.syncSize()
      })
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

  private readInsets(now: number): { top: number; bottom: number } {
    if (now - this.insetStamp < 250) {
      return { top: this.cachedTopInset, bottom: this.cachedBottomInset }
    }
    this.insetStamp = now
    const glassDrawer = this.host.closest?.<HTMLElement>('.ai-drawer.ai-glass')
    if (glassDrawer && typeof getComputedStyle === 'function') {
      const cs = getComputedStyle(glassDrawer)
      this.cachedTopInset = (parseFloat(cs.getPropertyValue('--ai-head')) || 0) + (parseFloat(cs.getPropertyValue('--ai-banner')) || 0)
      this.cachedBottomInset = parseFloat(cs.getPropertyValue('--ai-input')) || 0
    } else {
      this.cachedTopInset = 0
      this.cachedBottomInset = 0
    }
    return { top: this.cachedTopInset, bottom: this.cachedBottomInset }
  }

  /** 按最新出现的字符节点位置，在对应特效下触发激光火星或神经电弧。 */
  triggerAtElement(effect: AiStreamEffect, el: Element | null) {
    if (!el || !this.ctx || reducedMotion()) return
    if (effect !== 'laser' && effect !== 'arc') return
    const hr = this.host.getBoundingClientRect()
    const r = el.getBoundingClientRect()
    if (r.width <= 0 || r.height <= 0) return
    const { top: topInset, bottom: bottomInset } = this.readInsets(performance.now())
    // 元素滚动出可视区域或被浮空顶栏/输入区遮挡时不绘制，避免越界飞点
    if (r.bottom < hr.top + topInset || r.top > hr.bottom - bottomInset || r.right < hr.left || r.left > hr.right) return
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

  private primaryColor(now: number): string {
    if (this.cachedPrimary && now - this.primaryStamp < 500) return this.cachedPrimary
    this.primaryStamp = now
    const c = getComputedStyle(document.documentElement).getPropertyValue('--el-color-primary').trim()
    this.cachedPrimary = c || '#4f46e5'
    return this.cachedPrimary
  }

  private loop(now: number) {
    this.rafId = 0
    const ctx = this.ctx
    if (!ctx) return
    this.syncSize()
    const dt = Math.min(0.05, Math.max(0.004, (now - this.lastTime) / 1000))
    this.lastTime = now
    ctx.clearRect(0, 0, this.host.clientWidth, this.host.clientHeight)

    const isDark = document.documentElement.classList.contains('dark')
    if (this.sparks.length) {
      const hotSprite = isDark
        ? getSparkSprite('dark-hot', '#fffbeb', '#fde68a', 'rgba(249, 115, 22, 0.36)')
        : getSparkSprite('light-hot', '#9a3412', '#ea580c', 'rgba(234, 88, 12, 0.32)')
      const warmSprite = isDark
        ? getSparkSprite('dark-warm', '#fed7aa', '#f97316', 'rgba(234, 88, 12, 0.3)')
        : getSparkSprite('light-warm', '#b91c1c', '#dc2626', 'rgba(220, 38, 38, 0.28)')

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
        const sprite = p.hot ? hotSprite : warmSprite
        ctx.globalAlpha = Math.max(0, p.life)
        if (sprite) {
          const rad = Math.max(2.6, p.size * p.life * 3.8)
          ctx.drawImage(sprite, p.x - rad, p.y - rad, rad * 2, rad * 2)
        } else {
          ctx.fillStyle = isDark ? (p.hot ? '#fde68a' : '#f97316') : (p.hot ? '#ea580c' : '#dc2626')
          ctx.beginPath()
          ctx.arc(p.x, p.y, p.size * p.life, 0, Math.PI * 2)
          ctx.fill()
        }
      }
      ctx.globalAlpha = 1
    }

    if (this.arcs.length) {
      const primary = this.primaryColor(now)
      ctx.lineCap = 'round'
      ctx.lineJoin = 'round'
      for (let i = this.arcs.length - 1; i >= 0; i--) {
        const a = this.arcs[i]
        a.life -= dt * 5.2
        if (a.life <= 0) {
          this.arcs.splice(i, 1)
          continue
        }
        // 双笔描边替代 shadowBlur：底层宽透明青色光晕 + 顶层锐利主题色主电弧
        ctx.globalAlpha = Math.max(0, a.life * 0.28)
        ctx.strokeStyle = '#38bdf8'
        ctx.lineWidth = 4.6 * a.life + 1.2
        ctx.beginPath()
        ctx.moveTo(a.x1, a.y1)
        ctx.lineTo(a.mx, a.my)
        ctx.lineTo(a.x2, a.y2)
        ctx.stroke()

        ctx.globalAlpha = Math.max(0, a.life * 0.92)
        ctx.strokeStyle = primary
        ctx.lineWidth = 1.5 * a.life + 0.45
        ctx.stroke()
      }
      ctx.globalAlpha = 1
    }

    if (this.sparks.length || this.arcs.length) {
      this.rafId = requestAnimationFrame((t) => this.loop(t))
    }
  }
}
