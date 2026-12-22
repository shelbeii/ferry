import { computed, ref, watch } from 'vue'
import type { Connection } from './ferry'
import { setUiPref, uiPref } from './state'

export type AiAccessServer = Pick<Connection, 'host' | 'port' | 'user' | 'hostKey'>
const autoLevels = ['warning', 'danger'] as const
type AutoLevel = typeof autoLevels[number]

interface ApprovalTarget {
  production?: boolean
  plain?: boolean
  noChanges?: boolean
}

export function canAutoConfirm(target: ApprovalTarget) {
  return !target.production && !target.plain && !target.noChanges
}

export function approvalHint(target: ApprovalTarget, levels: readonly AutoLevel[]) {
  if (target.noChanges) return '此目标只允许查看。'
  if (target.production) return '生产目标不支持自动确认，改动需要确认。'
  if (target.plain) return '独立连接不支持自动确认，改动需要确认。'
  const actions = [levels.includes('warning') && '启动或重启', levels.includes('danger') && '停止'].filter(Boolean)
  if (!actions.length) return '改动默认需要确认。可在「自动确认」中选择允许自动执行的应用操作。'
  return `明确要求${actions.join('、')}单个符合条件的受管应用时，每条消息最多自动确认一次。其他改动需要确认，数据库写入须逐次确认（非生产且非高危可在确认卡片内选择 5 分钟同目标相同语句免重复询问）。`
}

interface AiAccessTarget {
  config: string
  target: string
  server?: AiAccessServer
  production?: boolean
  noChanges?: boolean
}

interface Preferences {
  allowChange: boolean
  shareData: boolean
  autoConfirm: AutoLevel[]
}

function savedLevels(value: unknown): AutoLevel[] {
  return Array.isArray(value) ? autoLevels.filter((level) => value.includes(level)) : []
}

function storedAccess(key: string): Preferences {
  try {
    const value = key ? JSON.parse(uiPref(key) ?? 'null') as Partial<Preferences> | null : null
    return { allowChange: value?.allowChange === true, shareData: value?.shareData === true, autoConfirm: savedLevels(value?.autoConfirm) }
  } catch {
    return { allowChange: false, shareData: false, autoConfirm: [] }
  }
}

export function useAiAccess(target: AiAccessTarget, isOpen: () => boolean) {
  const key = computed(() => {
    const { config, target: name, server } = target
    return server ? 'ai.access.' + JSON.stringify([config, name, server.host, server.port, server.user, server.hostKey]) : ''
  })
  const preferences = ref(storedAccess(key.value))
  watch(key, (value) => { preferences.value = storedAccess(value) }, { flush: 'sync' })

  const productionChange = ref(false)
  watch([key, isOpen, () => target.production, () => target.noChanges], () => {
    productionChange.value = false
  }, { flush: 'sync' })

  function save(update: Partial<Preferences>) {
    preferences.value = { ...preferences.value, ...update }
    if (key.value) setUiPref(key.value, JSON.stringify(preferences.value))
  }

  const allowChange = computed({
    get: () => !target.noChanges && (target.production ? productionChange.value : preferences.value.allowChange),
    set: (value: boolean) => {
      if (target.noChanges) return
      if (target.production) productionChange.value = value
      else save({ allowChange: value })
    },
  })
  const shareData = computed({
    get: () => preferences.value.shareData,
    set: (value: boolean) => save({ shareData: value }),
  })
  const autoConfirm = computed({
    get: () => preferences.value.autoConfirm,
    set: (value: AutoLevel[]) => save({ autoConfirm: savedLevels(value) }),
  })
  return { allowChange, shareData, autoConfirm }
}
