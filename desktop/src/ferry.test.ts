import { describe, expect, it } from 'vitest'
import { clearSessionCredential, consumeRunEnv, evLabel, isLocalOnlyCommand, setOneShotCredential } from './ferry'

describe('B200: 纯本地命令白名单防一次性 MFA 码被提前销毁', () => {
  it('识别 forward saved、secrets 本地子命令与 config-* 为纯本地命令，且不误放行远程命令', () => {
    // 纯本地命令
    expect(isLocalOnlyCommand(['forward', 'saved', 'list'])).toBe(true)
    expect(isLocalOnlyCommand(['forward', 'saved', 'save'])).toBe(true)
    expect(isLocalOnlyCommand(['forward', 'saved', 'remove', 't1'])).toBe(true)
    expect(isLocalOnlyCommand(['forward', '--target', 'prod', 'saved', 'list'])).toBe(true)
    expect(isLocalOnlyCommand(['secrets', 'prod', 'list', 'api', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['secrets', 'prod', 'team', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['secrets', 'prod', 'team', 'add', 'age1abc', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['secrets', 'prod', 'set', 'api', 'DB_PW', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['secrets', 'prod', 'unset', 'api', 'DB_PW', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['secrets', 'prod', 'keygen', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['secrets', 'prod', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['config-schema'])).toBe(true)
    expect(isLocalOnlyCommand(['config-get', '-c', 'ferry.yaml'])).toBe(true)
    expect(isLocalOnlyCommand(['config-edit', '-c', 'ferry.yaml'])).toBe(true)

    // 需要连 SSH 的远程命令绝不能误判为纯本地
    expect(isLocalOnlyCommand(['forward', 'accounts', 'prod', '-c', 'ferry.yaml'])).toBe(false)
    expect(isLocalOnlyCommand(['forward', 'up', 'preset-1'])).toBe(false)
    expect(isLocalOnlyCommand(['forward', 'prod', '8080', '-c', 'ferry.yaml'])).toBe(false)
    expect(isLocalOnlyCommand(['forward', 'reverse', 'prod', '8080', '127.0.0.1:3000'])).toBe(false)
    expect(isLocalOnlyCommand(['forward', 'socks', 'prod'])).toBe(false)
    expect(isLocalOnlyCommand(['secrets', 'prod', 'push', 'api', '-c', 'ferry.yaml', '--yes'])).toBe(false)
    expect(isLocalOnlyCommand(['secrets', '-c', 'ferry.yaml', 'prod', 'push'])).toBe(false)
  })

  it('在轮询 forward saved、读取 secrets list 与 config-get 后，一次性 MFA 码仍完整留给真正远程命令', () => {
    const key = 'FERRY_MFA_B200'
    clearSessionCredential(key)
    setOneShotCredential(key, '123456')

    for (const localArgs of [
      ['forward', 'saved', 'list'],
      ['secrets', 'prod', 'list', 'api', '-c', 'ferry.yaml'],
      ['secrets', 'prod', 'team', '-c', 'ferry.yaml'],
      ['config-schema'],
      ['config-get', '-c', 'ferry.yaml'],
      ['config-edit', '-c', 'ferry.yaml'],
    ]) {
      expect(consumeRunEnv(localArgs)[key]).toBeUndefined()
    }

    // 紧随其后的真实远程部署准确拿到一次性 MFA 码且消费一次后清除
    expect(consumeRunEnv(['deploy', 'prod', 'api', '-c', 'ferry.yaml'])[key]).toBe('123456')
    expect(consumeRunEnv(['secrets', 'prod', 'push', 'api', '-c', 'ferry.yaml'])[key]).toBeUndefined()

    // secrets push 本身作为远程命令也能消费 MFA 码
    setOneShotCredential(key, '654321')
    expect(consumeRunEnv(['secrets', 'prod', 'push', 'api', '-c', 'ferry.yaml'])[key]).toBe('654321')
    expect(consumeRunEnv(['deploy', 'prod', 'api', '-c', 'ferry.yaml'])[key]).toBeUndefined()
    clearSessionCredential(key)
  })
})

describe('B208: EV_LABELS 同步后端安装与心跳事件码', () => {
  it('正确映射 INSTALL_PHASE / INSTALL_TASK / HEARTBEAT 中文标签', () => {
    expect(evLabel('INSTALL_PHASE')).toBe('安装')
    expect(evLabel('INSTALL_TASK')).toBe('安装任务')
    expect(evLabel('HEARTBEAT')).toBe('进度')
    expect(evLabel('UNKNOWN_CODE')).toBe('UNKNOWN_CODE')
    expect(evLabel(undefined)).toBe('')
  })
})
