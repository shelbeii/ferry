import { expect, it } from 'vitest'
import { serveFrame } from './serveFrame'

it('checks the final escaped SQL envelope in UTF-8, excluding the newline', () => {
  const msg = { id: '1', env: { FERRY_DB_REQ: JSON.stringify({ sql: '中文🚢\n"\\' }) } }
  const size = new TextEncoder().encode(JSON.stringify(msg)).length
  expect(serveFrame(msg, size)).toBe(JSON.stringify(msg))
  expect(() => serveFrame(msg, size - 1)).toThrow('执行 SQL 文件')
})
