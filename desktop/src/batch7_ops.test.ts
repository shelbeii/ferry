import { describe, expect, it } from 'vitest'
import { taskOperation } from './taskPolicy'

describe('Batch 7: taskOperation & ops helpers', () => {
  it('classifies port install subcommand as "port install" (P1-37)', () => {
    expect(taskOperation(['port', 'install', 'prod', 'firewalld', '-c', '/tmp/ferry.yaml'])).toBe('port install')
    expect(taskOperation(['port', 'open', 'prod', '80/tcp'])).toBe('port open')
    expect(taskOperation(['software', 'install', 'prod', 'nginx'])).toBe('software install')
    expect(taskOperation(['deploy', 'prod'])).toBe('deploy')
  })
})
