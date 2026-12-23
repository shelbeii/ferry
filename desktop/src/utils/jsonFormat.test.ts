import { describe, expect, it } from 'vitest'
import { formatJsonPreserve, minifyJsonPreserve } from './jsonFormat'

describe('jsonFormat token-level precision-preserving JSON formatter', () => {
  it('preserves 64-bit Snowflake IDs, trailing decimals, and scientific notation verbatim', () => {
    const raw = '{"id":9007199254740993,"uid":18446744073709551615,"price":12.30,"sci":1e+25,"empty":{},"arr":[]}'
    const pretty = formatJsonPreserve(raw)
    expect(pretty).toBe([
      '{',
      '  "id": 9007199254740993,',
      '  "uid": 18446744073709551615,',
      '  "price": 12.30,',
      '  "sci": 1e+25,',
      '  "empty": {},',
      '  "arr": []',
      '}',
    ].join('\n'))
    expect(minifyJsonPreserve(pretty!)).toBe(raw)
  })

  it('preserves escaped quotes, colons, braces, and unicode inside string literals', () => {
    const raw = '{"msg":"a:\\"b\\",{c},[d]\\\\","list":[1,true,false,null,"9007199254740993"]}'
    const pretty = formatJsonPreserve(raw)
    expect(pretty).not.toBeNull()
    expect(minifyJsonPreserve(pretty!)).toBe(raw)
  })

  it('returns null on invalid JSON or non-container primitives when containerOnly is true', () => {
    expect(formatJsonPreserve('{bad')).toBeNull()
    expect(formatJsonPreserve('12345')).toBeNull()
    expect(formatJsonPreserve('"hello"')).toBeNull()
    expect(minifyJsonPreserve('{bad')).toBeNull()
  })
})
