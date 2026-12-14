import { describe, expect, it } from 'vitest'
import {
  appFormFromDetected,
  applyPortChange,
  applyTypeChange,
  buildCreateSpec,
  checkServerPath,
  checkTargetWarnings,
  collectProbePorts,
  createManualApp,
  detectRuntimeNeeds,
  extractDockerHostPorts,
  isConnectionDataKey,
  needsTargetRunAs,
  parseEnvLines,
  projectRel,
  resolveConnectionDataKey,
  sanitizeRunAs,
  validateWizardStep,
  type AppForm,
  type TargetForm,
} from './newProject'
import type { Detected } from './ferry'

function makeTarget(overrides: Partial<TargetForm> = {}): TargetForm {
  return {
    id: 't1',
    probeSession: 's1',
    probePath: '',
    name: 'prod',
    environment: 'other',
    host: '10.0.0.1',
    port: 22,
    user: 'root',
    sudo: false,
    sudoAuth: 'nopasswd',
    auth: 'key',
    identityFile: '',
    localIdentityFile: '',
    root: '/opt/demo',
    rootTouched: false,
    runAs: 'demo',
    runAsTouched: false,
    arch: '',
    ferryDir: '/usr/local/lib/ferry',
    connection: '',
    nginxInstance: '',
    siteDirs: {},
    javaPaths: {},
    more: false,
    probing: false,
    probeError: '',
    probedKey: '',
    creatingUser: false,
    checking: false,
    preflightError: '',
    ...overrides,
  }
}

const sampleDetected: Detected = {
  dir: '/work/demo',
  project: 'demo',
  git: true,
  config: '',
  apps: [],
}

describe('sanitizeRunAs', () => {
  it('清洗含点号、数字开头、过长或 root 的项目名为合法 Linux 用户名', () => {
    expect(sanitizeRunAs('my.shop')).toBe('my-shop')
    expect(sanitizeRunAs('2025-api')).toBe('app-2025-api')
    expect(sanitizeRunAs('root')).toBe('app')
    expect(sanitizeRunAs('a'.repeat(50)).length).toBeLessThanOrEqual(32)
    expect(sanitizeRunAs('---')).toBe('app')
  })
})

describe('projectRel', () => {
  it('大小写敏感平台（Linux）不误截不同大小写的目录前缀', () => {
    expect(projectRel('/work/Demo/dist', '/work/demo', false)).toBe('/work/Demo/dist')
    expect(projectRel('/work/demo/dist', '/work/demo', false)).toBe('dist')
    expect(projectRel('D:\\Work\\Demo\\dist', 'd:\\work\\demo', true)).toBe('dist')
  })
})

describe('parseEnvLines & connection key helpers', () => {
  it('校验环境变量格式并忽略空行', () => {
    expect(parseEnvLines('GOOS=linux\n\nGOARCH=amd64\nFOO=a=b')).toEqual({
      map: { GOOS: 'linux', GOARCH: 'amd64', FOO: 'a=b' },
    })
    expect(parseEnvLines('GOOS=linux\n# comment').invalidLine).toBe('# comment')
    expect(parseEnvLines('BAD LINE').invalidLine).toBe('BAD LINE')
  })

  it('识别已有连接里的 Ferry 数据目录相对私钥', () => {
    expect(isConnectionDataKey('keys/prod.pem')).toBe(true)
    expect(isConnectionDataKey('/home/me/.ssh/id_ed25519')).toBe(false)
    expect(isConnectionDataKey('~/.ssh/id_ed25519')).toBe(false)
    expect(isConnectionDataKey('C:\\Users\\me\\.ssh\\id_ed25519')).toBe(false)
    expect(resolveConnectionDataKey('keys/prod.pem', 'C:\\Users\\me\\.ferry\\connections.yaml')).toBe('C:/Users/me/.ferry/keys/prod.pem')
  })
})

describe('checkServerPath & docker ports', () => {
  it('拦截系统目录与过浅路径，允许 /usr/local/... 与 /opt/app', () => {
    expect(checkServerPath('/opt')).not.toBe('')
    expect(checkServerPath('/etc/myapp')).not.toBe('')
    expect(checkServerPath('/opt/myapp/../bad')).not.toBe('')
    expect(checkServerPath('/opt/myapp')).toBe('')
    expect(checkServerPath('/usr/local/lib/ferry')).toBe('')
  })

  it('提取 Docker 宿主机端口用于冲突检测和探活', () => {
    expect(extractDockerHostPorts('127.0.0.1:8080:8080\n9090:9090/tcp\n[::1]:9091:9091')).toEqual([8080, 9090, 9091])
  })
})

describe('applyPortChange & applyTypeChange', () => {
  it('改端口只替换端口参数与 PORT 变量，不破坏 TIMEOUT 或 IP 地址', () => {
    const app = createManualApp('python', [], 'a1')
    app.port = 80
    app.exec = '${running}/.venv/bin/uvicorn\nmain:app\n--host\n127.0.0.1\n--port\n80'
    app.svcEnv = 'PORT=80\nTIMEOUT=80\nAPI_BASE=http://127.0.0.1:80/api'
    app.port = 8080
    applyPortChange(app, 80)
    expect(app.exec).toContain('--port\n8080')
    expect(app.svcEnv).toContain('PORT=8080')
    expect(app.svcEnv).toContain('TIMEOUT=80')
    expect(app.svcEnv).toContain('API_BASE=http://127.0.0.1:8080/api')
  })

  it('切换应用类型清理旧类型字段并默认静态站为 standalone', () => {
    const app = createManualApp('binary', [], 'a1')
    app.buildEnvText = 'CGO_ENABLED=0\nGOOS=linux\nGOARCH=amd64'
    app.port = 8080
    app.type = 'docker'
    applyTypeChange(app, [app])
    expect(app.buildEnvText).toBe('')
    expect(app.dockerPorts).toBe('127.0.0.1:8080:8080')

    app.type = 'static'
    applyTypeChange(app, [app])
    expect(app.serve).toBe('standalone')
    expect(app.port).toBe(8081)
  })
})

describe('validateWizardStep', () => {
  it('第 1 步拦截修改目录后未重新识别的状态', () => {
    const res = validateWizardStep(0, {
      aiRunning: false,
      detected: sampleDetected,
      dir: '/work/other',
      project: 'demo',
      configPath: '/work/demo/ferry.yaml',
      configExists: false,
      apps: [],
      targets: [],
      isProbeStale: () => false,
    })
    expect(res.error).toContain('重新扫描')
  })

  it('第 2 步拦截相对路径 exec[0]、FERRY_IMAGE、端口冲突及合法同端口多域名共存', () => {
    const py = createManualApp('python', [], 'a1')
    py.exec = './run.sh'
    const r1 = validateWizardStep(1, {
      aiRunning: false, detected: sampleDetected, dir: '/work/demo', project: 'demo', configPath: '/work/demo/ferry.yaml', configExists: false,
      apps: [py], targets: [], isProbeStale: () => false,
    })
    expect(r1.error).toContain('相对路径')
    expect(r1.badAppId).toBe('a1')

    const dk = createManualApp('docker', [], 'a2')
    dk.svcEnv = 'FERRY_IMAGE=evil'
    const r2 = validateWizardStep(1, {
      aiRunning: false, detected: sampleDetected, dir: '/work/demo', project: 'demo', configPath: '/work/demo/ferry.yaml', configExists: false,
      apps: [dk], targets: [], isProbeStale: () => false,
    })
    expect(r2.error).toContain('FERRY_IMAGE')

    // 两个 installed 静态站同端口不同域名应放行，但与后端同端口应报错
    const w1 = createManualApp('static', [], 'w1')
    w1.name = 'web1'; w1.serve = 'installed'; w1.port = 80; w1.domains = 'a.example.com，b.example.com'
    const w2 = createManualApp('static', [w1], 'w2')
    w2.name = 'web2'; w2.serve = 'installed'; w2.port = 80; w2.domains = 'c.example.com'
    const r3 = validateWizardStep(1, {
      aiRunning: false, detected: sampleDetected, dir: '/work/demo', project: 'demo', configPath: '/work/demo/ferry.yaml', configExists: false,
      apps: [w1, w2], targets: [], isProbeStale: () => false,
    })
    expect(r3.error).toBe('')

    const api = createManualApp('java', [w1, w2], 'api')
    api.port = 80
    const r4 = validateWizardStep(1, {
      aiRunning: false, detected: sampleDetected, dir: '/work/demo', project: 'demo', configPath: '/work/demo/ferry.yaml', configExists: false,
      apps: [w1, w2, api], targets: [], isProbeStale: () => false,
    })
    expect(r4.error).toContain('端口 80')
  })

  it('第 3 步拦截非 root 未开 sudo，并允许 standalone 静态站离线免 probe 创建', () => {
    const web = appFormFromDetected({
      name: 'web', type: 'static', kind: 'Vite', workdir: '.', command: 'npm run build', artifact: 'dist',
    }, 'w1')
    expect(web.serve).toBe('standalone')
    web.port = 8081

    const tNoSudo = makeTarget({ user: 'ubuntu', sudo: false })
    const r1 = validateWizardStep(2, {
      aiRunning: false, detected: sampleDetected, dir: '/work/demo', project: 'demo', configPath: '/work/demo/ferry.yaml', configExists: false,
      apps: [web], targets: [tNoSudo], isProbeStale: () => false,
    })
    expect(r1.error).toContain('sudo')

    const tOffline = makeTarget({ user: 'ubuntu', sudo: true, runAs: 'demo' })
    const r2 = validateWizardStep(2, {
      aiRunning: false, detected: sampleDetected, dir: '/work/demo', project: 'demo', configPath: '/work/demo/ferry.yaml', configExists: false,
      apps: [web], targets: [tOffline], isProbeStale: () => false,
    })
    expect(r2.error).toBe('')
    tOffline.environment = ''
    const unclassified = validateWizardStep(2, {
      aiRunning: false, detected: sampleDetected, dir: '/work/demo', project: 'demo', configPath: '/work/demo/ferry.yaml', configExists: false,
      apps: [web], targets: [tOffline], isProbeStale: () => false,
    })
    expect(unclassified.error).toContain('环境类型')
  })

  it('容器应用启用 HTTPS 与 standalone 静态站均需要 runAs', () => {
    const dk = createManualApp('docker', [], 'd1')
    expect(needsTargetRunAs([dk])).toBe(false)
    dk.httpsDomains = 'api.example.com'
    expect(needsTargetRunAs([dk])).toBe(true)

    const web = createManualApp('static', [], 'w1')
    web.serve = 'files'
    expect(needsTargetRunAs([web])).toBe(false)
    web.serve = 'standalone'
    expect(needsTargetRunAs([web])).toBe(true)
  })
})

describe('buildCreateSpec & probe helpers', () => {
  it('本机连接私钥只进入 localIdentityFile；多服务器不同站点目录自动生成 vars', () => {
    const web = createManualApp('static', [], 'w1')
    web.serve = 'site'
    const api = createManualApp('java', [web], 'a1')
    api.svcEnv = 'SPRING_PROFILES_ACTIVE=prod'
    api.port = 8080

    const t1 = makeTarget({
      id: 't1',
      name: 'prod1',
      localIdentityFile: 'C:/Users/me/.ferry/keys/prod1.pem',
      siteDirs: { w1: '/var/www/site1' },
      probe: {
        os: 'Ubuntu', arch: 'amd64', kernel: '6.8', priv: 'root', memMB: 4096, freeMB: 20480, javas: null, nginx: '1.24',
        sites: [{ server: 'nginx', ports: [80], root: '/var/www/site1', dir: '/var/www/site1' }],
        runAsOK: true, checks: [],
      },
    })
    const t2 = makeTarget({
      id: 't2',
      name: 'prod2',
      environment: 'production',
      siteDirs: { w1: '/opt/1panel/www/site2' },
      probe: {
        os: 'Ubuntu', arch: 'amd64', kernel: '6.8', priv: 'root', memMB: 4096, freeMB: 20480, javas: null, nginx: '1.24',
        sites: [{ server: 'nginx', ports: [80], root: '/www/site2', dir: '/opt/1panel/www/site2' }],
        runAsOK: true, checks: [],
      },
    })

    const spec = buildCreateSpec({
      projectDir: '/work/demo',
      project: 'demo',
      apps: [web, api],
      targets: [t1, t2],
      pinnedKey: () => '',
    })

    expect(spec.targets[0].identityFile).toBe('')
    expect(spec.targets.map(t => t.production)).toEqual([false, true])
    expect(spec.targets[0].localIdentityFile).toBe('C:/Users/me/.ferry/keys/prod1.pem')
    expect(spec.targets[0].vars).toEqual({ siteDir_web: '/var/www/site1' })
    expect(spec.targets[1].vars).toEqual({ siteDir_web: '/opt/1panel/www/site2' })
    expect(spec.apps[0].siteDir).toBe('${siteDir_web}')
    expect(spec.apps[0].siteHealthUrl).toBe('http://127.0.0.1:80/')
    expect(spec.apps[1].serviceEnv).toEqual({ SPRING_PROFILES_ACTIVE: 'prod' })
  })

  it('纯容器且无 HTTPS 时不发送 runAs，避免禁用输入框导致非法值死锁', () => {
    const dk = createManualApp('docker', [], 'd1')
    const t = makeTarget({ runAs: 'root' })
    const spec = buildCreateSpec({
      projectDir: '/work/demo',
      project: 'demo',
      apps: [dk],
      targets: [t],
      pinnedKey: () => '',
    })
    expect(spec.targets[0].runAs).toBe('')
  })

  it('探活端口包含 standalone 静态站与 docker 宿主机端口，运行时需求检测正确', () => {
    const web = createManualApp('static', [], 'w1')
    web.serve = 'standalone'; web.port = 8081
    const dk = createManualApp('docker', [web], 'd1')
    dk.dockerPorts = '127.0.0.1:9000:80'
    const nd = createManualApp('node', [web, dk], 'n1')
    nd.command = 'pnpm run build'
    const ports = collectProbePorts([web, dk, nd])
    expect(ports).toContainEqual({ app: 'web', port: 8081 })
    expect(ports).toContainEqual({ app: 'app', port: 9000 })
    const rt = detectRuntimeNeeds([web, dk, nd])
    expect(rt).toEqual({ needDocker: true, needCompose: false, needPython: false, needNode: true, nodePM: 'pnpm' })
  })

  it('检测 .NET linux-x64 在 arm64 服务器上的架构不匹配', () => {
    const dn = createManualApp('dotnet', [], 'dn1')
    const t = makeTarget({
      probe: {
        os: 'Ubuntu', arch: 'arm64', kernel: '6.8', priv: 'root', memMB: 4096, freeMB: 20480,
        javas: null, nginx: '', runAsOK: true, checks: [],
      },
    })
    const checks = checkTargetWarnings(t, [dn], [t])
    expect(checks.some((c) => c.fix === 'dotnet-rid')).toBe(true)
  })
})
