import { describe, expect, it } from 'vitest'
import { splitStatements, statementAt } from './sqlEditor'

describe('sqlEditor lexer-aware statement splitter', () => {
  it('ignores semicolons inside single, double, and backtick quotes', () => {
    const sql = `SELECT 'a;b;''c;d' AS s, "col;1" FROM \`tbl;1\`; SELECT 2;`
    const parts = splitStatements(sql, 'mysql')
    expect(parts.map((p) => p.sql)).toEqual([
      `SELECT 'a;b;''c;d' AS s, "col;1" FROM \`tbl;1\`;`,
      'SELECT 2;',
    ])
    expect(statementAt(sql, sql.indexOf('b;'), 'mysql')).toBe(parts[0].sql)
    expect(statementAt(sql, sql.indexOf('2'), 'mysql')).toBe('SELECT 2;')
  })

  it('ignores semicolons inside line and block comments (including nested PG comments)', () => {
    const sql = `-- comment ; not a split\nSELECT 1 /* ; /* nested ; */ */ + 2;\n# mysql comment ;\nSELECT 3;`
    const pgParts = splitStatements(`-- c ;\nSELECT 1 /* ; /* inner ; */ */ + 2;\nSELECT 3;`, 'postgres')
    expect(pgParts).toHaveLength(2)
    expect(pgParts[0].sql).toContain('SELECT 1')
    expect(pgParts[1].sql).toBe('SELECT 3;')

    const myParts = splitStatements(sql + '\n-- trailing comment ; only', 'mysql')
    expect(myParts).toHaveLength(2)
    expect(myParts[0].sql).toContain('SELECT 1')
    expect(myParts[1].sql).toContain('SELECT 3;')
  })

  it('preserves PostgreSQL / Kingbase $$ and $tag$ function bodies containing semicolons', () => {
    const sql = [
      'CREATE OR REPLACE FUNCTION add_one(x int) RETURNS int AS $fn$',
      'BEGIN',
      '  RETURN x + 1;',
      'END;',
      '$fn$ LANGUAGE plpgsql;',
      'SELECT add_one(41);',
    ].join('\n')
    const parts = splitStatements(sql, 'postgres')
    expect(parts).toHaveLength(2)
    expect(parts[0].sql).toContain('RETURN x + 1;')
    expect(parts[0].sql).toContain('$fn$ LANGUAGE plpgsql;')
    expect(parts[1].sql).toBe('SELECT add_one(41);')

    const cursorInsideBody = sql.indexOf('RETURN')
    expect(statementAt(sql, cursorInsideBody, 'postgres')).toBe(parts[0].sql)
    expect(statementAt(sql, sql.indexOf('41'), 'kingbase')).toBe('SELECT add_one(41);')
  })

  it('handles MySQL backslash escapes inside strings', () => {
    const sql = `SELECT 'it\\'; still string'; SELECT 9;`
    const parts = splitStatements(sql, 'mysql')
    expect(parts.map((p) => p.sql)).toEqual([
      `SELECT 'it\\'; still string';`,
      'SELECT 9;',
    ])
  })

  it('handles bracketed identifiers in SQL Server / SQLite', () => {
    const sql = `SELECT [a;b] FROM [dbo].[t;1]; SELECT 2`
    const parts = splitStatements(sql, 'sqlserver')
    expect(parts.map((p) => p.sql)).toEqual([
      `SELECT [a;b] FROM [dbo].[t;1];`,
      'SELECT 2',
    ])
  })

  it('handles PostgreSQL / Kingbase E-escape strings and dollar-tag identifier boundaries (P2-52)', () => {
    const pgEscape = `SELECT E'it\\'; still inside', e'back\\\\'; SELECT 2;`
    const parts = splitStatements(pgEscape, 'postgres')
    expect(parts.map((p) => p.sql)).toEqual([
      `SELECT E'it\\'; still inside', e'back\\\\';`,
      'SELECT 2;',
    ])
    expect(splitStatements(pgEscape, 'kingbase')).toHaveLength(2)

    // a$b$c must NOT start a $b$ dollar-quoted string
    const identDollar = `SELECT a$b$c FROM t; SELECT 2;`
    expect(splitStatements(identDollar, 'postgres').map((p) => p.sql)).toEqual([
      'SELECT a$b$c FROM t;',
      'SELECT 2;',
    ])
  })
})
