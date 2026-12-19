import { afterEach, expect, it, vi } from 'vitest'
import { installPopperParticles } from './popperParticles'

let particlesEnabled = true

vi.mock('./dialogParticles', () => ({
  CLOSE_MS: 110,
  OPEN_MS: 300,
  particlesOn: () => particlesEnabled,
  particlesIn: () => particlesEnabled,
  particlesOut: () => particlesEnabled,
  slow: () => 1,
}))

afterEach(() => {
  particlesEnabled = true
  vi.unstubAllGlobals()
})

function pendingTransition() {
  let finish!: () => void
  const finished = new Promise<void>((resolve) => { finish = resolve })
  return { finished, finish }
}

function setup() {
  class Transition {
    private done = pendingTransition()
    finished = this.done.finished
    finish = this.done.finish
  }
  const transition = new Transition()
  const enter = { ...pendingTransition(), cancel: vi.fn() }
  const leave = { ...pendingTransition(), cancel: vi.fn() }
  class Popper {
    classList = ['el-fade-in-linear-leave-active']
    matches = () => true
    querySelector = () => null
    getAnimations = () => [transition]
    animate = vi.fn().mockReturnValueOnce(leave).mockReturnValueOnce(enter)
  }
  const popper = new Popper()
  const listeners: Record<string, (event: { type: string; target: Popper }) => void> = {}
  vi.stubGlobal('HTMLElement', Popper)
  vi.stubGlobal('CSSTransition', Transition)
  vi.stubGlobal('document', {
    addEventListener: (type: string, handle: (event: { type: string; target: Popper }) => void) => { listeners[type] = handle },
  })
  installPopperParticles()
  return {
    popper,
    transition,
    leave,
    enter,
    run: (target = popper) => listeners.transitionrun?.({ type: 'transitionrun', target }),
    cancel: (target = popper) => listeners.transitioncancel?.({ type: 'transitioncancel', target }),
    end: (target = popper) => listeners.transitionend?.({ type: 'transitionend', target }),
  }
}

it('releases the closing opacity after the CSS transition hides a persistent popover', async () => {
  const { transition, leave, run } = setup()
  run()
  leave.finish()
  await leave.finished
  expect(leave.cancel).not.toHaveBeenCalled()

  transition.finish()
  await vi.waitFor(() => expect(leave.cancel).toHaveBeenCalledOnce())
})

it('keeps the new animation when the popover is reopened during its close transition', async () => {
  const { popper, transition, leave, enter, run } = setup()
  run()
  popper.classList = ['el-fade-in-linear-enter-active']
  run()
  transition.finish()
  leave.finish()
  await Promise.all([transition.finished, leave.finished])

  expect(popper.animate).toHaveBeenCalledTimes(2)
  expect(leave.cancel).toHaveBeenCalledOnce()
  expect(enter.cancel).not.toHaveBeenCalled()
})

it('cancels leaving opacity immediately on transitioncancel when reopened within CLOSE_MS', () => {
  const { popper, leave, run, cancel } = setup()
  run()
  popper.classList = ['el-fade-in-linear-enter-active']
  cancel()

  expect(leave.cancel).toHaveBeenCalledOnce()
  expect(popper.animate).toHaveBeenCalledTimes(2)
})

it('does not hijack ElMessageBox with WAAPI when particles are disabled', () => {
  particlesEnabled = false
  const { popper, run } = setup()
  const boxTarget = { animate: vi.fn() }
  popper.matches = ((selector: string) => selector.includes('.is-message-box')) as unknown as () => boolean
  popper.querySelector = (() => boxTarget) as unknown as () => null
  popper.classList = ['fade-in-linear-enter-active']

  run()
  expect(boxTarget.animate).not.toHaveBeenCalled()
})

it('handles date picker poppers and custom database context menus', () => {
  const { popper, run } = setup()
  const selectors: string[] = []
  popper.matches = ((selector: string) => {
    selectors.push(selector)
    return selector.includes('.el-picker__popper') && selector.includes('.db-grid-menu')
  }) as unknown as () => boolean
  popper.classList = ['el-zoom-in-top-enter-active']
  run()
  expect(selectors.length).toBeGreaterThan(0)
  expect(popper.animate).toHaveBeenCalledOnce()
})
