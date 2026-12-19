// 下拉框（下拉选择、下拉菜单、输入建议、日期时间选择、右键菜单、点击弹出的浮层如「部署参数」）和确认框（ElMessageBox：启动、停止、删除前的确认……）
// 打开、收起时也用对话框那套粒子动画（见 dialogParticles.ts）。
// 这些都用 CSS 过渡显示和隐藏（下拉框与右键菜单是 el-zoom-in-top，确认框的遮罩是 fade-in-linear），没有全局的过渡设置：
// 全局监听 transitionrun，过渡开始时看上面是 enter 还是 leave 的 class，就知道是打开还是收起，不用一个个改组件。
// 打开时不再缩放弹出、确认框不再下落（style.css 里 html.fx-particles 的规则），改由粒子收拢、跟着淡入；收起时淡出、化成粒子散开。
import { CLOSE_MS, OPEN_MS, particlesIn, particlesOn, particlesOut, slow, type ParticleAmount } from './dialogParticles'
import { syncModalOverlay } from '../glass/runtime'

const POPPER = '.el-select__popper, .el-dropdown__popper, .el-autocomplete__popper, .el-picker__popper, .el-popover.el-popper, .db-grid-menu'
const MESSAGE_BOX = '.el-overlay.is-message-box'
// 下拉框小，按对话框的密度（每 50 平方像素一颗）只有几百颗、显得稀：密一倍多，最少 900 颗；
// 下拉框要跟手，打开时收拢用对话框六成的时间（约 0.18 秒），收起和对话框一样
const POPPER_AMOUNT = { min: 900, density: 20, pace: .6 }
// 确认框和对话框一样（按对话框的默认数量和快慢）
const BOX_AMOUNT: ParticleAmount = {}

const phase = new WeakMap<Element, 'enter' | 'leave'>()
const running = new WeakMap<Element, Animation>()

function phaseOf(el: Element): 'enter' | 'leave' | '' {
  for (const c of el.classList) {
    if (c.endsWith('-enter-active')) return 'enter'
    if (c.endsWith('-leave-active')) return 'leave'
  }
  return ''
}

function matchTarget(el: HTMLElement): { target: HTMLElement; amount: ParticleAmount; box: boolean } | undefined {
  if (el.matches(POPPER)) return { target: el, amount: POPPER_AMOUNT, box: false }
  if (el.matches(MESSAGE_BOX)) {
    const target = el.querySelector<HTMLElement>('.el-message-box')
    return target ? { target, amount: BOX_AMOUNT, box: true } : undefined
  }
  return undefined
}

function handlePhase(el: HTMLElement, target: HTMLElement, amount: ParticleAmount, box: boolean, now: 'enter' | 'leave') {
  if (phase.get(el) === now) return
  phase.set(el, now)
  running.get(target)?.cancel()
  running.delete(target)
  if (now === 'enter') {
    if (box) syncModalOverlay()
    // 关掉粒子或系统开启「减少动态效果」时不强行劫持确认框淡入，交给原生 CSS / 减动效规则处理
    if (!particlesOn()) return
    // 确认框进场期间 CSS 先把它藏着（不然过渡开始前那一帧会闪一下），开启粒子时即便 canvas 不可用也要把它淡入
    if (!particlesIn(target, amount) && !box) return
    // 只淡入、不缩放（缩放会让里面的字先变大再缩回，动画结束时还会跳一下）。
    // 确认框：一直保持（fill both），进场的 class 去掉前不会被 CSS 的透明盖回去；收起时上面会先取消
    const a = target.animate([
      { opacity: 0, offset: 0 },
      { opacity: 0, offset: .4 },
      { opacity: 1, offset: 1 },
    ], { duration: OPEN_MS * (amount.pace ?? 1), easing: 'cubic-bezier(.25,.8,.3,1)', fill: box ? 'both' : 'backwards' })
    a.playbackRate = 1 / slow()
    running.set(target, a)
  } else {
    const transitions = typeof el.getAnimations === 'function'
      ? el.getAnimations().filter((animation) => animation instanceof CSSTransition)
      : []
    if (!particlesOn() || !particlesOut(target, amount)) {
      if (box) {
        void Promise.allSettled(transitions.map((animation) => animation.finished)).then(() => {
          queueMicrotask(syncModalOverlay)
        })
      }
      return
    }
    // 等 CSS 退场结束再释放透明度，否则一直保留的 opacity: 0 会让下次进场没有过渡可触发。
    const a = target.animate([{ opacity: 1 }, { opacity: 0 }], { duration: CLOSE_MS, easing: 'ease-out', fill: 'forwards' })
    a.playbackRate = 1 / slow()
    running.set(target, a)
    void Promise.allSettled([a, ...transitions].map((animation) => animation.finished)).then(() => {
      if (running.get(target) === a) {
        a.cancel()
        running.delete(target)
      }
      if (phase.get(el) === 'leave') phase.delete(el)
      if (box) queueMicrotask(syncModalOverlay)
    })
  }
}

function onTransition(e: Event) {
  const el = e.target
  if (!(el instanceof HTMLElement)) return
  const matched = matchTarget(el)
  if (!matched) return
  const now = phaseOf(el)
  // 一次过渡有几个属性，每个都会触发一次：同一阶段只处理第一次
  if (!now) return
  handlePhase(el, matched.target, matched.amount, matched.box, now)
}

function onTransitionDone(e: Event) {
  const el = e.target
  if (!(el instanceof HTMLElement)) return
  const matched = matchTarget(el)
  if (!matched) return
  const now = phaseOf(el)
  // 110ms 内退场被打断并立刻重新打开时，先释放退场 WAAPI 的 opacity: 0 避免吞掉下一次 CSS 过渡
  if (e.type === 'transitioncancel' && phase.get(el) === 'leave') {
    phase.delete(el)
    running.get(matched.target)?.cancel()
    running.delete(matched.target)
    if (now === 'enter') handlePhase(el, matched.target, matched.amount, matched.box, 'enter')
    return
  }
  if (!now || phase.get(el) !== now) phase.delete(el)
}

// 设置里关掉粒子特效时 particlesIn / particlesOut 返回 false、html 上没有 fx-particles：下拉框照原样缩放弹出，确认框照原样下落
export function installPopperParticles() {
  document.addEventListener('transitionend', onTransitionDone, true)
  document.addEventListener('transitioncancel', onTransitionDone, true)
  document.addEventListener('transitionrun', onTransition, true)
}
