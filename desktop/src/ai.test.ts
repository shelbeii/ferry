import { describe, expect, it } from 'vitest'
import { defaultEffort, defaultLevels, effortLabel, effortOptions, formatTotalUsage, modelEffort, validEffortValue } from './ai'

const m = (o: Record<string, unknown>) => ({ provider: 'openai' as const, thinking: '', baseUrl: '', model: '', ...o })

describe('思考档位', () => {
  it('没设置时按接口给默认档位', () => {
    expect(defaultLevels(m({ baseUrl: 'https://api.deepseek.com', model: 'deepseek-flash' })).map((l) => l.value)).toEqual(['off', 'low', 'high', 'max'])
    expect(defaultLevels(m({ provider: 'anthropic' })).map((l) => l.value)).toEqual(['low', 'medium', 'high', 'xhigh', 'max'])
    expect(defaultLevels(m({ model: 'gpt-5' })).map((l) => l.value)).toEqual(['low', 'medium', 'high'])
    expect(defaultLevels(m({ thinking: 'none' }))).toEqual([])
  })
  it('设置了就用设置的', () => {
    const x = m({ model: 'deepseek-flash', levels: [{ label: '快', value: 'low' }, { label: '超高', value: 'max' }] })
    expect(effortOptions(x)).toEqual([
      { value: 'low', label: '快' },
      { value: 'max', label: '超高' },
    ])
    expect(effortLabel(x, 'max')).toBe('超高')
    expect(effortLabel(x, 'weird')).toBe('weird')
  })
  it('没选过默认档位时挑一个具体的档位', () => {
    const ds = m({ model: 'deepseek-flash' })
    expect(modelEffort({ ...ds, effort: '' })).toBe('high')
    expect(modelEffort({ ...ds, effort: 'off' })).toBe('off')
    expect(modelEffort({ ...ds, effort: 'on' })).toBe('high')
    expect(defaultEffort([{ value: 'off' }, { value: 'low' }, { value: 'max' }])).toBe('low')
    expect(defaultEffort([{ value: 'off' }])).toBe('off')
    expect(defaultEffort([])).toBe('')
  })
  it('档位的值', () => {
    expect(validEffortValue('high')).toBe(true)
    expect(validEffortValue('8192')).toBe(true)
    expect(validEffortValue('none')).toBe(false)
    expect(validEffortValue('a b')).toBe(false)
    expect(validEffortValue('')).toBe(false)
  })
})

describe('对话费用汇总', () => {
  const models = [
    { id: '1', name: 'Claude', provider: 'anthropic' as const, baseUrl: '', model: 'claude-sonnet', effort: '', thinking: '', images: '', priceIn: 3, priceCache: 0.3, priceOut: 15, currency: '$' },
    { id: '1b', name: 'Claude Opus', provider: 'anthropic' as const, baseUrl: '', model: 'claude-opus', effort: '', thinking: '', images: '', priceIn: 10, priceCache: 1, priceOut: 30, currency: '$' },
    { id: '2', name: 'DeepSeek', provider: 'openai' as const, baseUrl: '', model: 'deepseek-chat', effort: '', thinking: '', images: '', priceIn: 2, priceCache: 0.5, priceOut: 8, currency: '¥' },
    { id: '3', name: 'Free', provider: 'openai' as const, baseUrl: '', model: 'local-llm', effort: '', thinking: '', images: '', priceIn: 0, priceCache: 0, priceOut: 0, currency: '' },
  ]
  it('同币种相加、多币种分别展示不混算', () => {
    const mixed = formatTotalUsage(
      {
        'claude-sonnet': { input: 20_000, output: 2_000 }, // $0.06 + $0.03 = $0.09
        'claude-opus': { input: 10_000, output: 0 }, // $0.10 -> 合计 $0.19
        'deepseek-chat': { input: 20_000, output: 10_000 }, // ¥0.04 + ¥0.08 = ¥0.12
      },
      models,
    )
    expect(mixed).toBe('本对话 62.0k tokens · 约 $0.19 + ¥0.12')
  })
  it('无定价模型只显示 token 总数，零用量返回空字符串', () => {
    expect(formatTotalUsage({ 'local-llm': { input: 500, output: 200 } }, models)).toBe('本对话 700 tokens')
    expect(formatTotalUsage({}, models)).toBe('')
  })
})
