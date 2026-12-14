import { expect, it, vi } from 'vitest'
import { connectionSaver } from './connectionSave'

it('freezes both secrets and address, retries only the failed stage, and reuses the saved name', async () => {
  let release!: () => void
  const wait = new Promise<void>(resolve => { release = resolve })
  const steps = {
    settings: vi.fn(async (_json: string) => ({ name: 'box', path: '/a', passwordEnv: 'LOGIN' })),
    login: vi.fn(async () => { await wait }),
    sudo: vi.fn(async () => {}).mockRejectedValueOnce(new Error('verify')),
    refresh: vi.fn(async () => {}),
    connect: vi.fn(async () => {}),
  }
  const save = connectionSaver('', steps)
  const value = { user: 'alice', host: 'a', jump: ['gate'] }
  const creds = { password: 'p', sudoPassword: 's', remember: true }
  const first = save(value, creds, true)
  await Promise.resolve()
  value.host = 'another'
  value.jump.push('other')
  creds.sudoPassword = 'new'
  await save(value, creds, true)
  release()
  await expect(first).rejects.toThrow('sudo 密码验证')
  expect(JSON.parse(steps.settings.mock.calls[0][0])).toEqual({ name: '', host: 'a', user: 'alice', jump: ['gate'] })
  expect(steps.sudo).toHaveBeenCalledWith(expect.anything(), 's')
  steps.connect.mockRejectedValueOnce(new Error('offline'))
  value.host = 'a'
  value.jump.pop()
  await expect(save(value, creds, true)).rejects.toThrow('打开连接')
  await save(value, creds, true)
  expect(steps.settings).toHaveBeenCalledTimes(1)
  expect(steps.login).toHaveBeenCalledTimes(1)
  expect(steps.sudo).toHaveBeenLastCalledWith(expect.anything(), 'new')
  expect(steps.sudo).toHaveBeenCalledTimes(2)
  expect(steps.refresh).toHaveBeenCalledTimes(1)
  expect(steps.connect).toHaveBeenCalledTimes(2)
})

it('keeps the assigned name when the host changes after a credential store failure', async () => {
  const steps = {
    settings: vi.fn(async (_json: string) => ({ name: 'stable', path: '/a', passwordEnv: 'LOGIN' })),
    login: vi.fn(async () => {}).mockRejectedValueOnce(new Error('locked')),
    sudo: vi.fn(async () => {}),
    refresh: vi.fn(async () => {}),
    connect: vi.fn(async () => {}),
  }
  const save = connectionSaver('', steps)
  const creds = { password: 'p', sudoPassword: '', remember: true }
  await expect(save({ host: 'a' }, creds, false)).rejects.toThrow('登录密码')
  await save({ host: 'b' }, creds, false)
  expect(JSON.parse(steps.settings.mock.calls[1][0])).toEqual({ name: 'stable', host: 'b' })
})

it('retries the failed login and then the failed refresh without rewriting earlier steps', async () => {
  const steps = {
    settings: vi.fn(async () => ({ name: 'saved', path: '/a', passwordEnv: 'LOGIN' })),
    login: vi.fn(async () => {}).mockRejectedValueOnce(new Error('locked')),
    sudo: vi.fn(async () => {}),
    refresh: vi.fn(async () => {}).mockRejectedValueOnce(new Error('temporarily unavailable')),
    connect: vi.fn(async () => {}),
  }
  const save = connectionSaver('', steps)
  const submit = () => save({ host: 'a' }, { password: 'p', sudoPassword: 's', remember: true }, false)
  await expect(submit()).rejects.toThrow('登录密码')
  expect(steps.sudo).not.toHaveBeenCalled()
  await expect(submit()).rejects.toThrow('连接列表刷新')
  await expect(submit()).resolves.toBe('saved')
  expect(steps.settings).toHaveBeenCalledTimes(1)
  expect(steps.login).toHaveBeenCalledTimes(2)
  expect(steps.sudo).toHaveBeenCalledTimes(1)
  expect(steps.refresh).toHaveBeenCalledTimes(2)
  expect(steps.connect).not.toHaveBeenCalled()
})
