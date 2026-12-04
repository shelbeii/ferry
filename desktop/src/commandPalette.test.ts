import { describe, expect, it } from 'vitest'
import { filterPaletteItems, matchPaletteScore, type PaletteItem } from './commandPalette'

describe('commandPalette fuzzy matching and ranking', () => {
  it('ranks exact > prefix > substring > fuzzy subsequence', () => {
    const exact = matchPaletteScore('prod', 'prod')
    const prefix = matchPaletteScore('prod-api', 'prod')
    const boundary = matchPaletteScore('my-prod-api', 'prod')
    const fuzzy = matchPaletteScore('p_r_o_d', 'prod')
    const miss = matchPaletteScore('staging', 'prod')

    expect(exact).toBeGreaterThan(prefix)
    expect(prefix).toBeGreaterThan(boundary)
    expect(boundary).toBeGreaterThan(fuzzy)
    expect(fuzzy).toBeGreaterThan(0)
    expect(miss).toBe(-1)
  })

  it('filters and ranks palette items across title, subtitle, and keywords', () => {
    const noop = () => undefined
    const items: PaletteItem[] = [
      { id: '1', kind: 'action', title: '设置', subtitle: '系统配置', keywords: 'settings', run: noop },
      { id: '2', kind: 'project', title: 'order-service', subtitle: '/srv/order/ferry.yaml', run: noop },
      { id: '3', kind: 'connection', title: '生产跳板机', subtitle: 'ops@10.0.1.5:22', keywords: 'prod bastion', run: noop },
      { id: '4', kind: 'project', title: 'prod-web', subtitle: '/srv/web/ferry.yaml', run: noop },
    ]

    expect(filterPaletteItems(items, '')).toHaveLength(4)
    const prodHits = filterPaletteItems(items, 'prod')
    expect(prodHits.map((i) => i.id)).toEqual(['4', '3'])

    const fuzzyHits = filterPaletteItems(items, 'osvc')
    expect(fuzzyHits.map((i) => i.id)).toEqual(['2'])

    expect(filterPaletteItems(items, 'zzzzz')).toHaveLength(0)
  })
})
