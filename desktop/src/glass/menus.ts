// 液态玻璃的下拉框：所有下拉选择（el-select）、下拉菜单（el-dropdown）、输入建议（el-autocomplete）的弹出层
// 以及标为 cg-menu-popover 的参数面板都是磨砂玻璃（样式见 style.css），里面的选中高亮是一颗玻璃液滴：
// 鼠标或方向键在选项间移动时，液滴滑过去，移动得快时被拉长一点，到位后回弹。
// 不用一个个改组件：全局监听指针、键盘、滚动，找到所在的弹出层，在弹出层里放一颗液滴、用弹簧移动。
// 液态玻璃关着时用普通底色，悬停与键盘高亮仍按同样的规则清理。
import { watch } from 'vue'
import { createSprings } from './optics'
import { glass, reducedMotion } from './runtime'

const POPPER = '.el-select__popper, .el-dropdown__popper, .el-autocomplete__popper, .cg-menu-popover, .db-grid-menu'
const ITEM = '.el-select-dropdown__item, .el-dropdown-menu__item, .el-autocomplete-suggestion li, .cg-menu-item, .db-grid-menu li'
const POINTER = 'data-menu-pointer'
const NAVIGATION_KEYS = ['ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Home', 'End', 'PageUp', 'PageDown']

interface Menu {
  popper: HTMLElement
  pill: HTMLElement
  springs: ReturnType<typeof createSprings>
  item?: HTMLElement
  shown: boolean
  observer?: MutationObserver
}
const menus = new WeakMap<HTMLElement, Menu>()
const trackedMenus = new Set<Menu>()
const activeMenus = new Set<Menu>()

function disposeMenu(menu: Menu) {
  hide(menu.popper)
  menu.observer?.disconnect()
  menu.observer = undefined
  menu.pill.remove()
  menus.delete(menu.popper)
  trackedMenus.delete(menu)
}

function pruneMenus() {
  if (!trackedMenus.size) return
  for (const menu of [...trackedMenus]) {
    if (!menu.popper.isConnected) disposeMenu(menu)
  }
}

function isPopperHidden(popper: HTMLElement): boolean {
  if (!popper.isConnected || popper.getAttribute('aria-hidden') === 'true' || popper.style.display === 'none') return true
  if (typeof getComputedStyle === 'function' && getComputedStyle(popper).display === 'none') return true
  return false
}

function menuOf(popper: HTMLElement): Menu {
  let menu = menus.get(popper)
  if (menu) return menu
  const pill = document.createElement('span')
  pill.className = 'cg-menu-pill'
  pill.setAttribute('aria-hidden', 'true')
  // 放在最前面：后面的内容（选项文字）画在它上面；Vue 只管自己的节点，前面多一个不影响它更新
  popper.prepend(pill)
  const springs = createSprings([{ stiffness: 520, damping: 34, precision: .05 }], ([y], [velocity]) => {
    // 移动快时沿移动方向拉长一点，像液滴被拖着走
    const stretch = 1 + Math.min(.35, Math.abs(velocity) / 2400)
    pill.style.transform = `translateY(${y.toFixed(2)}px) scaleY(${stretch.toFixed(4)})`
  })
  menu = { popper, pill, springs, shown: false }
  if (typeof MutationObserver === 'function') {
    const observer = new MutationObserver(() => {
      if (!popper.isConnected) {
        disposeMenu(menu!)
      } else if (isPopperHidden(popper)) {
        popper.removeAttribute(POINTER)
        hide(popper)
      } else if (menu?.shown && menu.item && !popper.contains(menu.item)) {
        hide(popper)
      }
    })
    observer.observe(popper, { attributes: true, attributeFilter: ['style', 'aria-hidden', 'class'], childList: true, subtree: true })
    menu.observer = observer
  }
  menus.set(popper, menu)
  trackedMenus.add(menu)
  return menu
}

// 选项在弹出层里的位置（弹出层打开时有缩放动画：按实际缩放换回布局尺寸）
function place(popper: HTMLElement, item: HTMLElement) {
  const box = popper.getBoundingClientRect()
  const scale = box.width / (popper.offsetWidth || box.width) || 1
  const rect = item.getBoundingClientRect()
  return { x: (rect.left - box.left) / scale, y: (rect.top - box.top) / scale, width: rect.width / scale, height: rect.height / scale }
}

function moveTo(item: HTMLElement, jump = false) {
  const popper = item.closest<HTMLElement>(POPPER)
  if (!popper || !glass.enabled) return
  const menu = menuOf(popper)
  if (item.matches(':disabled, [aria-disabled="true"], .is-disabled, .off')) { hide(popper); return }
  // 若选项在可滚动列表容器内且已滚出可视区域，隐藏液滴避免越界飘到菜单标题/底栏上；半滚出时裁剪上下溢出部分
  const scroller = item.closest<HTMLElement>('.el-scrollbar__wrap')
  let clipPath = ''
  if (scroller && popper.contains(scroller)) {
    const sr = scroller.getBoundingClientRect()
    const ir = item.getBoundingClientRect()
    if (ir.bottom <= sr.top + 2 || ir.top >= sr.bottom - 2) { hide(popper); return }
    const box = popper.getBoundingClientRect()
    const scale = box.width / (popper.offsetWidth || box.width) || 1
    const topClip = Math.max(0, (sr.top - ir.top) / scale)
    const bottomClip = Math.max(0, (ir.bottom - sr.bottom) / scale)
    if (topClip > 0.5 || bottomClip > 0.5) {
      clipPath = `inset(${topClip.toFixed(1)}px 0px ${bottomClip.toFixed(1)}px 0px round 9px)`
    }
  }
  const { x, y, width, height } = place(popper, item)
  const { pill, springs } = menu
  if (pill.style.clipPath !== clipPath) pill.style.clipPath = clipPath
  pill.style.left = `${x.toFixed(1)}px`
  pill.style.width = `${width.toFixed(1)}px`
  if (pill.style.height !== `${height.toFixed(1)}px`) pill.style.height = `${height.toFixed(1)}px`
  // 第一次出现、刚重新打开、减少动画时直接到位，否则滑过去
  if (jump || !menu.shown || reducedMotion()) springs.jump(0, y)
  else springs.to(0, y)
  menu.item = item
  if (!menu.shown) {
    menu.shown = true
    activeMenus.add(menu)
    pill.classList.add('is-on')
  }
}
function hide(popper: HTMLElement) {
  const menu = menus.get(popper)
  if (!menu?.shown) return
  menu.springs.stop()
  menu.shown = false
  menu.item = undefined
  activeMenus.delete(menu)
  menu.pill.style.clipPath = ''
  menu.pill.classList.remove('is-on')
}

function popperFor(target: EventTarget | null): HTMLElement | undefined {
  if (!(target instanceof Element)) return
  // 可输入选择框的焦点留在输入框里，aria-controls 指向弹层内的选项列表。
  return target.closest<HTMLElement>(POPPER)
    ?? document.getElementById(target.getAttribute('aria-controls') ?? '')?.closest<HTMLElement>(POPPER)
    ?? undefined
}

function onPointerOver(event: PointerEvent) {
  pruneMenus()
  if (event.pointerType === 'touch' || !(event.target instanceof Element)) return
  const popper = event.target.closest<HTMLElement>(POPPER)
  if (!popper) return
  // Element Plus 鼠标经过时也会移动焦点或更新内部选项索引，这两种状态都不能当成键盘高亮。
  popper.setAttribute(POINTER, '')
  const item = event.target.closest<HTMLElement>(ITEM)
  if (item && popper.contains(item)) {
    if (menus.get(popper)?.item !== item) moveTo(item)
  } else hide(popper)
}

function onPointerOut(event: PointerEvent) {
  if (!(event.target instanceof Element)) return
  const popper = event.target.closest<HTMLElement>(POPPER)
  if (!popper?.hasAttribute(POINTER) || popper.contains(event.relatedTarget as Node | null)) return
  hide(popper)
}

function onFocusIn(event: FocusEvent) {
  pruneMenus()
  if (!(event.target instanceof Element) || !event.target.matches(':focus-visible')) return
  const item = event.target.closest<HTMLElement>(ITEM)
  if (item && !item.closest(`[${POINTER}]`)) moveTo(item)
}

function onFocusOut(event: FocusEvent) {
  const popper = popperFor(event.target)
  if (!popper || popperFor(event.relatedTarget) === popper || popper.hasAttribute(POINTER)) return
  hide(popper)
}
// 选中后弹出层收起：液滴一起淡出，下次打开从新位置出现（多选/复选框菜单不收起，保留液滴）
function onClick(event: MouseEvent) {
  pruneMenus()
  const item = (event.target as Element | null)?.closest?.<HTMLElement>(ITEM)
  const popper = item?.closest<HTMLElement>(POPPER)
  if (!popper || !item) return
  if (item.matches('.el-checkbox') || item.querySelector('input[type="checkbox"]') || item.closest('[aria-multiselectable="true"]')) return
  popper.removeAttribute(POINTER)
  hide(popper)
}
function onKey(event: KeyboardEvent) {
  pruneMenus()
  const popper = popperFor(event.target)
  if (!popper) return
  if (event.key === 'Escape' || event.key === 'Enter') {
    popper.removeAttribute(POINTER)
    hide(popper)
    return
  }
  if (event.key === 'Tab') {
    popper.removeAttribute(POINTER)
    hide(popper)
    return
  }
  if (!NAVIGATION_KEYS.includes(event.key)) return
  if (event.target instanceof HTMLInputElement && (event.key === 'ArrowLeft' || event.key === 'ArrowRight')) return
  popper.removeAttribute(POINTER)
  if (!glass.enabled) return
  requestAnimationFrame(() => {
    const active = document.activeElement
    if (popperFor(active) !== popper || popper.hasAttribute(POINTER) || popper.getAttribute('aria-hidden') === 'true') return
    const id = active?.getAttribute('aria-activedescendant')
    const item = id ? document.getElementById(id) : active?.closest<HTMLElement>(ITEM)
    if (item?.matches(ITEM) && popper.contains(item)) moveTo(item)
    else hide(popper)
  })
}

function onInput(event: Event) {
  const popper = popperFor(event.target)
  if (!popper) return
  popper.removeAttribute(POINTER)
  hide(popper)
}
// 选项列表滚动时液滴跟着选项走
function onScroll(event: Event) {
  const target = event.target
  if (!(target instanceof Element)) return
  const popper = target.closest<HTMLElement>(POPPER)
  const menu = popper && menus.get(popper)
  if (!menu?.shown || !popper) return
  if (menu.item && popper.contains(menu.item)) moveTo(menu.item, true)
  else hide(popper)
}

let installed = false
export function installGlassMenus() {
  if (installed || typeof document === 'undefined') return
  installed = true
  document.addEventListener('pointerover', onPointerOver, { capture: true, passive: true })
  document.addEventListener('pointerout', onPointerOut, { capture: true, passive: true })
  document.addEventListener('focusin', onFocusIn, { capture: true, passive: true })
  document.addEventListener('focusout', onFocusOut, { capture: true, passive: true })
  document.addEventListener('click', onClick, { capture: true, passive: true })
  document.addEventListener('keydown', onKey, { capture: true, passive: true })
  document.addEventListener('input', onInput, { capture: true, passive: true })
  document.addEventListener('scroll', onScroll, { capture: true, passive: true })
  watch(() => glass.enabled, (on) => {
    if (on) return
    for (const menu of [...activeMenus]) hide(menu.popper)
  })
}
