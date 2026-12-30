// @vitest-environment vue-client
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import {
  clearDockPrompts,
  dismissTaskPrompts,
  enqueueRolloutContinue,
  resetRolloutContinueForTest,
  rolloutContinueRequest,
} from '../pendingPrompts'

vi.mock('../state', async () => {
  const { ref } = await import('vue')
  return { drawerOpen: ref(false) }
})

const { default: ContinueDialog } = await import('./ContinueDialog.vue')

function mountContinue() {
  const root = node('root')
  const app = renderer.createApp(ContinueDialog as never)
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.component('ElDialog', {
    props: ['modelValue'],
    setup(p: { modelValue?: boolean }, { slots }: SetupContext) {
      return () =>
        h('div', { class: 'el-dialog', 'data-open': String(!!p.modelValue) }, [
          slots.header?.(),
          slots.default?.(),
          slots.footer?.(),
        ])
    },
  })
  app.component('ElButton', {
    props: ['disabled'],
    emits: ['click'],
    setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
      return () =>
        h(
          'button',
          {
            type: 'button',
            disabled: p.disabled,
            onClick: (e: unknown) => emit('click', e),
          },
          slots.default?.(),
        )
    },
  })
  app.mount(root)
  const findBtn = (label: string) => all(root).find((n) => n.tag === 'button' && text(n).trim() === label)!
  return { root, app, findBtn }
}

beforeEach(() => {
  vi.useFakeTimers()
  vi.stubGlobal('window', {
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis),
  })
})

afterEach(() => {
  clearDockPrompts()
  resetRolloutContinueForTest()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('B205: ContinueDialog expectedId 绑定与切队 500ms 防误触锁', () => {
  it('队首任务在点击瞬间取消时，面向旧请求的点击绝不误批下一条灰度部署，且切队后 500ms 内禁用按钮', async () => {
    const { app, findBtn } = mountContinue()
    try {
      await nextTick()
      const pA = enqueueRolloutContinue('测试集群 A 已上线，继续部署？', 101)
      const pB = enqueueRolloutContinue('生产集群 B 已上线，继续部署？', 202)
      await nextTick()

      // 此时界面展示 reqA，记住此时按钮绑定着 reqA 的 id
      const okBtnWhileShowingA = findBtn('继续部署')
      expect(okBtnWhileShowingA.props.disabled).toBeFalsy()

      // 瞬间：任务 A 被取消触发 dismissTaskPrompts，rolloutContinueRequest 已同步切到 reqB，但 watch 尚未 flush
      dismissTaskPrompts(101)
      await expect(pA).resolves.toBe(false)
      expect(rolloutContinueRequest.value?.msg).toContain('生产集群 B')

      // 用户原本针对 A 的点击落到了旧按钮上（expectedId 仍为 reqA.id）
      ;(okBtnWhileShowingA.props.onClick as () => void)()

      // reqB 绝不能被误批准
      let settledB: boolean | undefined
      void pB.then((v) => { settledB = v })
      await nextTick()
      expect(settledB).toBeUndefined()
      expect(rolloutContinueRequest.value?.msg).toContain('生产集群 B')

      // watch flush 后进入 500ms 切队防误触锁：继续部署与停下按钮均禁用且点击无效
      expect(findBtn('继续部署').props.disabled).toBe(true)
      expect(findBtn('停下').props.disabled).toBe(true)
      ;(findBtn('继续部署').props.onClick as () => void)()
      await nextTick()
      expect(settledB).toBeUndefined()

      // 超过 500ms 后解锁，用户看清是生产集群 B 后可正常操作
      await vi.advanceTimersByTimeAsync(520)
      await nextTick()
      expect(findBtn('继续部署').props.disabled).toBe(false)
      ;(findBtn('继续部署').props.onClick as () => void)()
      await expect(pB).resolves.toBe(true)
    } finally {
      app.unmount()
    }
  })
})
