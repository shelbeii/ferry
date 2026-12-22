// ferry.yaml 的结构说明：编辑器的补全、悬停提示和表单编辑都用它。与 docs/config.md、internal/config 保持一致
// （字段增减由 schema.test.ts 对照 internal/config/testdata/fields.txt 检查）。

/** 表单里的输入方式。 */
export type Kind =
  | 'str' // 一行文字
  | 'num' // 数字
  | 'bool' // 是 / 否
  | 'dur' // 时长：90s、2m
  | 'list' // 一组文字（或数字，见 numbers）
  | 'map' // 名字 → 文字（vars、env）
  | 'obj' // 固定字段的对象
  | 'objMap' // 名字 → 对象（targets、builds）
  | 'objList' // 对象列表（apps、backups）

export interface SchemaNode {
  /** 表单里显示的名字 */
  label?: string
  doc: string
  kind?: Kind
  /** 固定字段 */
  fields?: Record<string, SchemaNode>
  /** 任意键名的映射（targets.<名字>、builds.<名字>、vars、env） */
  map?: SchemaNode
  /** 对象列表的元素（apps 下的每一项） */
  item?: SchemaNode
  /** 可选值 */
  values?: string[]
  /** 除了 values 还可以写别的（如 schedule 的 OnCalendar） */
  open?: boolean
  /** 值的类型说明（显示在补全项右侧） */
  type?: string
  /** 不写时用的值（只用来显示） */
  default?: string
  /** 必填；写应用类型时表示只对这些类型必填 */
  required?: boolean | string[]
  /** 只用于这些应用类型（表单里其他类型的应用不显示） */
  appTypes?: string[]
  /** 只在同一对象里写了这个字段时有用 */
  needs?: string
  /** 同一对象里写了这个字段时就不用写它 */
  unless?: string
  /** 对象里这几组字段，每组只能写一个（第一组为 true 时表示必须写一个） */
  oneOf?: string[][]
  oneOfRequired?: boolean
  /** 对象也可以只写一个值：等于只写了这个字段（hooks 的 run、files 的 from） */
  short?: string
  /** list：元素是数字 */
  numbers?: boolean
  /** list：也可以只写一个值（不写成列表） */
  single?: boolean
  /** list：支持 true（全部）或字符串列表（如 hooks.*.secrets） */
  boolList?: boolean
  /** list / obj：允许显式写入空列表 [] 或空对象 {} 以表达独立语义 */
  allowEmpty?: boolean
  /** dur：支持毫秒精度（默认仅支持秒/分/小时） */
  ms?: boolean
  /** num：最小、最大值；dur：最短、最长（秒）。超出时表单里提示 */
  min?: number
  max?: number
  /** num：数字后面显示的单位（次、个） */
  unit?: string
}

type Opts = Partial<Omit<SchemaNode, 'label' | 'doc'>>

const str = (label: string, doc: string, o?: Opts): SchemaNode => ({ label, doc, kind: 'str', type: '字符串', ...o })
const pick = (label: string, doc: string, values: string[], o?: Opts): SchemaNode => ({ label, doc, kind: 'str', type: '字符串', values, ...o })
const dur = (label: string, doc: string, o?: Opts): SchemaNode => ({ label, doc, kind: 'dur', type: '时长', ...o })
const bool = (label: string, doc: string, o?: Opts): SchemaNode => ({ label, doc, kind: 'bool', type: '布尔', values: ['true', 'false'], ...o })
const num = (label: string, doc: string, o?: Opts): SchemaNode => ({ label, doc, kind: 'num', type: '数字', ...o })
const list = (label: string, doc: string, o?: Opts): SchemaNode => ({ label, doc, kind: 'list', type: '列表', ...o })
const strMap = (label: string, doc: string, o?: Opts): SchemaNode => ({
  label,
  doc,
  kind: 'map',
  type: '映射',
  map: { doc: '值（可以用 ${变量}）', kind: 'str', type: '字符串' },
  ...o,
})
const obj = (label: string, doc: string, fields: Record<string, SchemaNode>, o?: Opts): SchemaNode => ({
  label,
  doc,
  kind: 'obj',
  type: '对象',
  fields,
  ...o,
})

const health = (forStatic = false): SchemaNode =>
  obj(
    '健康检查',
    forStatic ? '切换后检查网站能不能访问（可选）' : '启动后怎样算成功：健康检查通过（并稳定 stable）才算启动成功；进程退出立即判失败',
    {
      tcp: str('TCP 端口', '端口或 主机:端口，能连上就算健康，如 "${port}"'),
      http: str('HTTP 地址', 'http:// 或 https:// 开头，返回 2xx/3xx（或 status 指定的状态码）就算健康'),
      status: list('HTTP 状态码', '认为健康的状态码，如 [200]', { numbers: true, default: '2xx、3xx', needs: 'http' }),
      contains: str('响应里要有的文字', 'HTTP 响应里必须包含的文字', { needs: 'http' }),
      timeout: dur('最长等待', '等多久还不健康就算启动失败', { default: forStatic ? '30s' : '180s' }),
      stable: dur('稳定运行多久', '通过后还要稳定运行多久', { default: '没有 tcp、http 时 10 秒，否则 0' }),
    },
  )

function hookItem(allowOnce = true): SchemaNode {
  const fields: Record<string, SchemaNode> = {
    run: str('命令', '用 sh -c 执行，如 java -jar flyway.jar migrate', { required: true }),
    user: str('执行用户', '以谁的身份执行；可以写 root', { default: '应用的运行用户' }),
    timeout: dur('最长执行多久', '最多 2 小时', { default: '5m', min: 0, max: 7200 }),
    optional: bool('失败也接着部署', '失败只提示、接着部署', { default: 'false（失败就中止）' }),
  }
  if (allowOnce) {
    fields.once = bool('多目标仅执行一次', '一次部署到多台服务器时，仅在首个待切换目标执行，其余目标自动跳过（适合全集群共享的数据库迁移）', { default: 'false' })
  }
  fields.secrets = {
    ...list('注入应用密钥', '写 true 注入全部 service.secrets，或写密钥名列表按需注入（如 [DB_PASSWORD]）；默认不注入，输出会自动脱敏', { boolList: true }),
    type: '布尔或列表',
  }
  return obj(
    '命令',
    allowOnce ? '一条命令，或 {run, user, timeout, optional, once, secrets}' : '一条命令，或 {run, user, timeout, optional, secrets}',
    fields,
    { type: '字符串或对象', short: 'run' },
  )
}

const buildFields = (): Record<string, SchemaNode> => ({
  command: str('构建命令', '${each:变量} 展开成引用它的各应用的值（逗号连接）', { required: true }),
  workdir: str('工作目录', '相对配置文件所在目录', { default: '配置文件所在目录' }),
  shell: pick('用哪个 shell', '执行构建命令的 shell', ['cmd', 'powershell', 'pwsh', 'bash', 'sh'], { open: true, default: 'Windows 上 cmd，其他 sh' }),
  env: strMap('环境变量', '构建时额外的环境变量'),
  lock: str('构建锁名', '同名的构建（不同窗口、命令行同时部署时）一个一个执行', { default: '按工作目录' }),
})

const build = obj('构建', '一条构建命令。多个应用引用同一条构建时，一次部署只执行一次', buildFields())

// service 里各字段适用的应用类型（static 的应用只能写 unit、user、description）
const svc = ['java', 'binary', 'python', 'node', 'dotnet']
const svcAndDocker = [...svc, 'docker']
const allSvc = [...svc, 'docker', 'compose']

const service = obj('服务', 'systemd 服务：怎样启动程序', {
  unit: str('服务名', 'systemd 单元名（自动补 .service）；已存在且不是 Ferry 生成的会被接管', { default: '<项目名>-<应用名小写>' }),
  description: str('服务描述', '单元文件里的 Description', { default: '<项目名> <应用名>' }),
  user: str('运行用户', '不能是 root；docker / compose 默认无需填写，仅在开启独立 nginx 的 HTTPS / 不停机转发或未指定用户的 hooks 时需要', { default: '服务器的 runAs' }),
  workdir: str('工作目录', '程序启动时所在的目录；按相对路径写的日志也就和程序在一起', { default: '${running}（运行中的版本目录）', appTypes: svc }),
  runtime: obj(
    'Ferry 提供的 JDK',
    '部署时自动下载 JDK（本机已有就不下载）、上传到服务器的 ferryDir/runtimes，服务用它的 java（启动命令里是 ${java}）',
    {
      java: pick('JDK 版本', 'JDK 大版本', ['8', '11', '17', '21', '25'], { kind: 'num', type: '数字', required: true }),
      version: str(
        '锁定完整版本',
        '如 25.0.4.1+1（java -version 里 build 后面那一段）：只用这个版本，换版本要改这里再部署，回滚时 JDK 也回到当时的版本。不写时用服务器上这个大版本当前装的 JDK，同一台服务器上不锁版本的项目共用它',
        { default: '不锁定' },
      ),
    },
    { appTypes: ['java'] },
  ),
  java: str('java 路径', 'java 可执行文件的绝对路径', { default: '/usr/bin/java', appTypes: ['java'] }),
  jvmArgs: list('JVM 参数', '启动命令是 java <JVM 参数> -jar ${artifact} <程序参数>', { appTypes: ['java'] }),
  args: list('程序参数', '加在启动命令最后', { appTypes: ['java', 'binary'] }),
  exec: list('启动命令', '完整命令行，第一项是程序（绝对路径或 node、dotnet 这类命令），后面每项一个参数；写了它 java、JVM 参数、程序参数都不用', {
    appTypes: svc,
    required: ['python', 'node', 'dotnet'],
  }),
  env: strMap('环境变量', '写进单元文件的 Environment=（docker 透传给容器，compose 注入编排环境）', { appTypes: allSvc }),
  envFile: list('环境变量文件', '服务器上的文件（EnvironmentFile=；docker 传给 --env-file，不支持 - 前缀）。密码等推荐放 service.secrets', { appTypes: svcAndDocker, single: true }),
  secrets: {
    ...list('应用密钥', '只写环境变量名，值在应用详情中填写，或由 CI 的 FERRY_SECRET_<应用>_<变量> 提供。部署时随版本保存', { appTypes: allSvc }),
    kind: 'objList',
    item: obj('应用密钥', '大写环境变量名，或 {name, optional, doc}', {
      name: str('变量名', '只能使用大写英文字母、数字和下划线，且不能以数字开头', { required: true }),
      optional: bool('可选', '没有值时仍可部署'),
      doc: str('说明', '用于在填写时说明这个变量的用途'),
    }, { type: '字符串或对象', short: 'name' }),
  },
  execStartPre: list('启动前执行', '原样写入 ExecStartPre=', { appTypes: allSvc }),
  conflicts: list('要替换的旧服务', '同端口的其他单元：部署前停止，成功后取消它的开机自启，失败回滚时恢复', { appTypes: allSvc }),
  sharedDirs: list('数据目录', 'data 下要创建的目录（不随版本变化）；不写时不建 data', { appTypes: allSvc }),
  diagLogs: list('启动失败时看的日志', '启动失败时显示这些日志文件的末尾，如 ${logs}/error.log（相对路径为相对 data）', { appTypes: allSvc }),
  archiveLogs: list('随版本归档的日志目录', 'data 下的日志目录，切换版本时随离开的版本归档；写 [] 表示不归档', { appTypes: allSvc, default: 'sharedDirs 里的 logs（有的话）', allowEmpty: true }),
  health: { ...health(), appTypes: allSvc },
  preflight: obj('部署预检', '上传前检查目标服务器上的环境变量和外部依赖', {
    requiredEnv: list('必需环境变量', '非空的服务环境变量名。值可以来自 env、服务器上的 envFile 或 Ferry 应用密钥'),
    dependencies: {
      ...list('依赖服务', '从目标服务器验证协议和可达性'),
      kind: 'objList',
      item: obj('依赖服务', '', {
        name: str('名称', '预检失败时显示的名称', { required: true }),
        protocol: pick('协议', 'TCP、HTTP、MySQL、Redis 或 Nacos', ['tcp', 'http', 'mysql', 'redis', 'nacos'], { default: 'tcp' }),
        address: str('地址', 'TCP、MySQL、Redis 用主机:端口；HTTP、Nacos 用健康检查 URL', { required: true }),
      }),
    },
  }, { appTypes: allSvc }),
  restart: {
    ...obj(
      '意外退出后重启',
      '程序自己退出了（崩溃、被系统杀掉）怎么自动拉起来。在 Ferry 里点「停止」或用 systemctl stop 停的不会被拉起。只改「什么时候重启」时可以只写一个值，如 restart: always',
      {
        when: pick(
          '什么时候重启',
          'on-failure：出错退出、被强制结束（kill -9、内存不够被系统杀掉）时重启，正常退出不重启；always：不管怎么退出都重启；no：不自动重启',
          ['on-failure', 'always', 'no'],
          { default: 'on-failure' },
        ),
        delay: dur('等多久再重启', '程序退出后等多久再启动，0 秒～10 分钟', { default: '5s', min: 0, max: 600, ms: true }),
        max: num(
          '最多重启几次',
          '在下面「多长时间内」这段时间里最多自动重启几次（1～100）。次数用完还要重启时就不再重启，应用停着，打开了服务器告警会报「应用停了」。用来防止起不来的程序（配置写错、端口被占）一直被反复拉起',
          { default: '不限，一直重启', min: 1, max: 100, unit: '次' },
        ),
        within: dur(
          '多长时间内',
          '和「最多重启几次」一起用：在这段时间里数重启次数，过了这段时间从头算（1 秒～24 小时）。例：3 次、10 分钟 = 10 分钟里要重启第 4 次时就停下；一天崩一次的程序每次都会重启',
          { default: '10m', needs: 'max', min: 1, max: 86400 },
        ),
      },
    ),
    type: '字符串或对象',
    short: 'when',
    appTypes: allSvc,
    default: '出错退出时等 5 秒重启，一直重启',
  },
  autostart: bool('开机自启', '服务器重启后自动启动。在 Ferry 里手动「停止」的应用开机不会起来，「启动」后恢复', { appTypes: allSvc, default: 'true' }),
  autostartDelay: dur(
    '开机后等多久再启动',
    '开机后过这么久才启动应用（1 秒～1 小时），比如等数据库、注册中心先就绪。只影响开机：部署、重启、意外退出后的重启都不等。服务器上用 systemd 定时器做，几乎不占资源',
    { appTypes: allSvc, default: '不等，开机马上启动', min: 1, max: 3600 },
  ),
  after: list('开机时先等这些服务', '开机时这些服务先启动、再启动应用（After=），如 mysqld、redis、docker（自动补 .service）；只管顺序，不会替你启动它们', { appTypes: allSvc }),
  zeroDowntime: obj(
    '不停机发布',
    '两个端口轮流用，新版本在空着的端口启动、就绪后再停旧的（失败时旧版本一直没停过）。${port} 是这次用的端口，程序还会拿到环境变量 SERVER_PORT、PORT；docker 应用请在 docker.ports 写 127.0.0.1:${port}:<容器端口>',
    {
      ports: list('两个端口', '轮流用，如 [9201, 19201]', { numbers: true, required: true }),
      listen: str('对外端口', '直接对外的应用：Ferry 的 nginx 监听这个端口（8080 或 0.0.0.0:8080），转发到运行中的版本'),
      drain: dur('停旧版本前等多久', '新版本接上后等多久再停旧版本（还在处理的请求做完、注册中心摘掉旧版本），最多 10 分钟', { default: '30s', min: 0, max: 600 }),
      nginx: str('nginx 版本', 'listen 用的 nginx 版本系列，如 1.30', { needs: 'listen', default: '服务器上 Ferry 已装的' }),
    },
    { appTypes: svcAndDocker },
  ),
  unitExtra: obj(
    '单元文件追加内容',
    '追加到单元文件各段末尾的原样行（后出现的单值设置会覆盖前面的）',
    { unit: list('[Unit] 段', '原样行'), service: list('[Service] 段', '原样行'), install: list('[Install] 段', '原样行') },
    { appTypes: allSvc },
  ),
}, { oneOf: [['runtime', 'java']] })

const docker = obj('Docker 容器', '容器镜像来源与运行参数（build 与 image 至少填其一）', {
  build: str('构建上下文目录', '包含 Dockerfile 的本机目录（相对配置文件所在目录）'),
  dockerfile: str('Dockerfile', '相对 build 目录（或绝对路径）', { default: 'Dockerfile', needs: 'build' }),
  target: str('构建阶段', '多阶段 Dockerfile 的 --target', { needs: 'build' }),
  args: strMap('构建参数', '传给 docker build 的 --build-arg（不要放运行时密钥）', { needs: 'build' }),
  platform: str('目标平台', '如 linux/amd64、linux/arm64', { default: '按目标服务器架构自动选择' }),
  image: str('镜像名', '现成镜像（如 nginx:1.27），或 build + transfer: registry 时要推送的目标仓库镜像名'),
  transfer: pick('传输方式', 'save：本机按层增量直传服务器（无需仓库）；registry：由镜像仓库拉取（有 build 时先推送再拉取）', ['save', 'registry'], { default: '有 build 时 save，仅 image 时 registry' }),
  pull: pick('拉取策略', '使用 registry 或本机拉取 image 时的策略', ['always', 'missing', 'never'], { default: 'always' }),
  ports: list('端口映射', 'docker run -p，如 127.0.0.1:8080:8080；省略地址（如 8080:8080）默认补 127.0.0.1 防止绕过防火墙；对外开放请显式写 0.0.0.0:8080:8080'),
  volumes: list('数据卷挂载', 'docker run -v，支持 ${data}/...、${running}/...、绝对路径或命名卷，可带 :ro/:rw/:z/:Z'),
  network: str('Docker 网络', 'docker run --network，如 bridge、host 或已有自定义网络（如 1panel-network）'),
  extraHosts: list('额外主机映射', 'docker run --add-host，如 host.docker.internal:host-gateway'),
  user: str('容器内用户', 'docker run --user，如 1000:1000；不写按镜像默认 USER'),
  entrypoint: list('覆盖入口点', '覆盖镜像 ENTRYPOINT（docker run --entrypoint）'),
  command: list('覆盖启动命令', '覆盖镜像 CMD，追加在镜像 ID 之后'),
  stopTimeout: dur('停止超时', 'docker stop -t 优雅等待时长，1s～10m', { default: '30s', min: 1, max: 600 }),
  logMaxSize: str('容器日志上限', 'json-file 单文件上限（最多保留 3 份），如 20m、100m', { default: '20m' }),
  run: list('额外运行参数', '透传给 docker run 的其他参数（如 --memory=1g、--cpus=1）；禁止 -d、--name、--rm、--restart、-it、--env-file'),
}, { appTypes: ['docker'], required: ['docker'] })

const compose = obj('Docker Compose', '多服务 Compose 栈编排与镜像传输设置', {
  file: list('Compose 文件', 'compose.yaml 路径（相对配置文件所在目录），支持单个或多个覆盖文件', { required: true, single: true }),
  project: str('Compose 项目名', 'docker compose -p 项目名（小写字母、数字、_ -）', { default: '跟随 service.unit 去掉 .service' }),
  profiles: list('启用 Profiles', '传给 docker compose --profile'),
  transfer: pick('本地构建传输方式', 'compose 中含 build: 的服务镜像的传输方式', ['save', 'registry'], { default: 'save' }),
  pull: pick('镜像拉取策略', '纯 image: 服务在服务器上的拉取策略', ['always', 'missing', 'never'], { default: 'missing' }),
  stopTimeout: dur('停止超时', 'docker compose down --timeout 优雅等待时长，1s～10m', { default: '30s', min: 1, max: 600 }),
  secretsServices: list('注入密钥的服务', '将 service.secrets 经 env_file 注入到哪些服务；不填 = 全部服务'),
  oneShotServices: list('一次性服务', '允许正常退出（退出码 0）的初始化/迁移服务名，就绪检查和告警不会把它们误判为停机'),
  completionServices: list('须完成的服务', '所有启用的副本都以退出码 0 结束后才放行，适用于迁移任务'),
  optionalServices: list('可选服务', '不参与就绪检查的服务名，不能与另两种一次性服务重复'),
}, { appTypes: ['compose'], required: ['compose'] })

const nonContainer = ['java', 'binary', 'static', 'python', 'node', 'dotnet']

const app: SchemaNode = obj('应用', '一个可部署的应用', {
  name: str('应用名', '不区分大小写，不能重复', { required: true }),
  type: pick(
    '类型',
    'java（jar）、binary（原生程序）、static（前端）、python、node（Node 服务端）、dotnet（.NET）、docker（单容器镜像）、compose（Docker Compose 多服务）',
    ['java', 'binary', 'static', 'python', 'node', 'dotnet', 'docker', 'compose'],
    { required: true },
  ),
  order: num('顺序', '部署与启动顺序（小的先），停止按反过来的顺序', { default: '0，再按配置里的先后' }),
  build: {
    ...obj('构建', 'builds 里的名字，或直接写一条构建', buildFields()),
    type: '字符串或对象',
    short: '@build',
    default: '不构建',
  },
  artifact: obj('构建产物', '要上传的文件或目录（docker / compose 仅需附带配置文件时填写 artifact.files）', {
    path: str('产物路径', 'java / binary 是文件（文件名就是服务器上的文件名），static、python、node、dotnet 是目录；相对配置文件所在目录', {
      required: nonContainer,
      appTypes: nonContainer,
    }),
    exclude: list('不上传的', '目录里不上传的：文件名或相对路径，可以用 * ?', {
      appTypes: ['static', 'python', 'node', 'dotnet'],
      default: 'python 不传 .venv、__pycache__……，node 不传 node_modules……',
    }),
    verify: obj('上传前检查', '上传前对产物的检查', {
      springBoot: obj('Spring Boot 检查', '检查是 Spring Boot 可执行 JAR；写 {} 表示只做这一项', {
        requireLibs: list('必须有的依赖', 'BOOT-INF/lib 下必须存在的依赖（通配符），如 my-common-core-*.jar'),
        nonEmptyLibs: bool('依赖不能是空包', '上面匹配到的依赖里必须有 .class'),
      }, { appTypes: ['java'], allowEmpty: true }),
      static: obj('静态目录检查', '前端目录里必须有某个文件', { index: str('必须有的文件', '相对产物目录', { default: 'index.html' }) }, { appTypes: ['static'] }),
      minSize: num('最小字节数', '产物比这个小就不上传；目录（static、python、node、dotnet）按要上传的文件加起来算', { min: 0, unit: '字节' }),
    }, { appTypes: nonContainer }),
    files: {
      ...list('附带文件', '配置文件、证书目录等：放到版本目录（${running}/），每次部署都上传，回滚时一起回滚；docker / compose 可用 ${running}/... 挂载进容器'),
      kind: 'objList',
      appTypes: ['java', 'binary', 'docker', 'compose'],
      item: obj('附带文件', '本机路径（放过去同名），或 {from, to, exec}', {
        from: str('本机路径', '文件或目录，相对配置文件所在目录，可以用 ${变量}，如 deploy/${target}/application.yml', { required: true }),
        to: str('放到服务器上叫什么', '版本目录下的相对路径，如 config/application.yml', { default: '本机的文件名' }),
        exec: bool('可执行', '脚本要勾上'),
      }, { type: '字符串或对象', short: 'from' }),
    },
    keep: {
      ...list('保留服务器上的', '部署时不用包里的、用服务器上运行中的版本里的：配置文件等。服务器上还没有时用包里的。部署窗口里也能勾选'),
      kind: 'objList',
      appTypes: nonContainer,
      item: obj('保留', '相对版本目录（静态站点是站点目录）的路径，或 {path, shared}', {
        path: str('路径', '文件或目录，如 config.js、conf/*.json（不共用的可以用 * ?）', { required: true }),
        shared: bool('共用', '放在应用的 data/ 下，每个版本链接过去（上传目录等）：只有一份，回滚时不动'),
      }, { type: '字符串或对象', short: 'path' }),
    },
  }, { required: nonContainer }),
  deps: obj('装依赖', '部署时在服务器上装依赖（requirements.txt / package.json），依赖文件没变就用上次装好的', {
    registry: str('镜像源', 'pip 的 index-url（如 https://mirrors.aliyun.com/pypi/simple）/ npm 的 registry（如 https://registry.npmmirror.com）'),
    python: str('Python', '建 venv 用的 Python', { default: 'python3', appTypes: ['python'] }),
    off: bool('不装依赖', '依赖已经在上传的目录里'),
  }, { appTypes: ['python', 'node'] }),
  service: { ...service, appTypes: [...allSvc, 'static'] },
  docker,
  compose,
  https: obj('后端 HTTPS', '通过 nginx 转发到运行中的后端。Ferry 自动申请并续期证书，也可以使用服务器上的证书', {
    domains: list('域名', '如 api.example.com；HTTP 验证要求域名指向服务器且外网可访问 80 端口', { required: true }),
    email: str('联系邮箱', '提交给证书服务，可留空', { unless: 'cert,key' }),
    port: str('HTTPS 端口', 'HTTP 验证使用 443', { default: '443' }),
    dns: pick('DNS 验证', '在设置 → 部署中填写 DNS 密钥', ['aliyun', 'dnspod', 'cloudflare', 'huaweicloud', 'route53'], { unless: 'cert,key' }),
    ca: pick('证书服务', '可填写 HTTPS ACME 目录地址', ['letsencrypt', 'letsencrypt-staging'], { open: true, default: 'letsencrypt', unless: 'cert,key' }),
    redirect: bool('HTTP 跳到 HTTPS', '仅在 HTTP 验证时默认启用 80 端口；显式打开也可在 DNS 验证或自带证书时启用'),
    upstream: str('后端地址', '如 127.0.0.1:8080；留空时从健康检查或 docker 唯一回环端口推断，不停机发布时自动转发到当前槽位'),
    nginxInstance: str('共享 nginx 实例', '软件中已安装的 nginx 实例名，或 system:nginx.service；留空由 Ferry 启动 nginx'),
    maxBody: str('请求体上限', '如 100m', { default: '100m' }),
    websocket: bool('WebSocket 转发', '', { default: 'true' }),
    cert: str('自带证书', '服务器上的 PEM 证书链绝对路径，与私钥一起填写', { unless: 'dns,ca,email' }),
    key: str('自带证书私钥', '服务器上的 PEM 私钥绝对路径，与证书一起填写', { unless: 'dns,ca,email' }),
  }, { appTypes: allSvc }),
  static: obj('静态站点', '选择软件中已安装的 nginx 实例托管站点；旧配置仍兼容独立运行', {
    nginxInstance: str('nginx 实例', '软件中安装的实例名称，或 system:nginx.service 使用现有系统 nginx（需 http include 站点目录）；支持目标变量，如 ${nginxInstance}', { needs: 'port' }),
    domains: list('站点域名', '同一个 nginx 可按域名托管多个站点；不填为此端口的默认站点', { needs: 'port' }),
    port: str('网站端口', '如 8081，或 127.0.0.1:8081 只让本机访问；配合 nginxInstance 使用已安装的 nginx。旧配置未绑定实例时沿用独立运行环境', { unless: 'siteDir' }),
    nginx: str('nginx 版本', 'nginx 版本系列，如 1.30', { needs: 'port', unless: 'nginxInstance', default: '服务器上 Ferry 已装的（没有就装最新稳定版）' }),
    spa: bool('前端路由（history 模式）', '找不到的路径返回 index.html', { needs: 'port', default: 'true' }),
    proxy: strMap('接口转发', '路径前缀 → 后端地址，如 /prod-api/: http://127.0.0.1:8080/（末尾带 / 时去掉前缀再转发）', { needs: 'port' }),
    maxBody: str('请求体上限', '经接口转发上传文件时的大小上限', { needs: 'port', default: '100m' }),
    server: list('nginx 原样配置', '原样加到 nginx server 块里的配置行，如 "location /files/ { alias /data/files/; }"', { needs: 'port' }),
    https: obj(
      'HTTPS',
      '服务器上的 Ferry 自动申请证书（Let\'s Encrypt）、每天检查续期。默认 HTTP 验证（域名解析到这台服务器、外网能访问 80 端口，网站端口要是 80）；80 不通或要通配符证书时用 DNS 验证',
      {
        domains: list('域名', '证书里的域名，如 [www.example.com, example.com]；通配符（*.example.com）只能用 DNS 验证', { required: true }),
        email: str('联系邮箱', '证书服务发到期提醒，可以不填'),
        port: str('https 端口', '', { default: '443' }),
        dns: pick('DNS 验证', '密钥在 Ferry 的「设置 → 部署 → HTTPS 证书的 DNS 密钥」里填', ['aliyun', 'dnspod', 'cloudflare', 'huaweicloud', 'route53'], { default: '不用（HTTP 验证）' }),
        redirect: bool('http 跳到 https', '', { default: 'true' }),
        ca: pick('证书服务', 'letsencrypt-staging 是测试用的（浏览器不认），也可以写 ACME 目录地址', ['letsencrypt', 'letsencrypt-staging'], { open: true, default: 'letsencrypt' }),
      },
      { needs: 'port' },
    ),
    link: str('链接', '额外维护的符号链接，指向当前版本（例如 nginx 的 root）', { unless: 'port,siteDir' }),
    reload: str('切换后执行', '用 sh -c 执行，失败则切回，如 nginx -t && nginx -s reload', { unless: 'port' }),
    siteDir: str('已有站点的网站目录', '服务器上原来就有的 nginx / OpenResty（1Panel、宝塔、容器里的也行）在用的网站目录（服务器上的路径）：每次部署把这一版的文件换进去，不改 nginx 的配置；第一次部署前备份原来的文件，可以「回到接管前」。不能和 port、link 一起用', { unless: 'port,link' }),
    health: health(true),
  }, { appTypes: ['static'] }),
  hooks: obj('部署与回滚时执行的命令', '在服务器上执行（sh -c），过程显示在输出里。命令里可以用 $FERRY_RELEASE、$FERRY_PREVIOUS 等环境变量，非静态应用还能拿到服务的 env、envFile，以及按需声明的 secrets', {
    beforeSwitch: { ...list('切换前', '新版本放好之后、停止旧版本之前执行（工作目录是新版本的目录），如数据库迁移；失败时不切换，线上照旧'), kind: 'objList', item: hookItem(true) },
    afterSwitch: { ...list('切换后', '新版本就绪之后执行（工作目录是 running/），如预热、刷新缓存；失败时回滚（optional 的只提示）'), kind: 'objList', item: hookItem(true) },
    beforeRollback: { ...list('回滚前', '手动回滚到目标版本之前执行（工作目录是当前运行目录）；失败时不切换'), kind: 'objList', item: hookItem(false) },
    afterRollback: { ...list('回滚后', '手动回滚成功并就绪后执行（工作目录是 running/），如清理缓存、通知'), kind: 'objList', item: hookItem(false) },
  }),
  job: obj('定时任务', '写了就是定时任务：到点由 systemd 定时器运行一次，运行完就结束（不常驻、不开机自启）；照常构建、部署、回滚，失败时服务器告警会报', {
    schedule: { ...list('什么时候运行', 'daily（每天 0 点）、hourly、weekly、minutely，或 systemd 的 OnCalendar，如 *-*-* 02:30:00、Mon..Fri 09:00；可以写几个', { required: true }), values: ['daily', 'hourly', 'weekly', 'minutely'] },
    timeout: dur('最长运行多久', '超过就停掉，算失败；1s～168h', { default: '6h' }),
    catchUp: bool('补跑错过的', '关机、停着的时候错过的那次，开机后补跑一次', { default: 'true' }),
    runOnDeploy: bool('部署后马上运行一次', '成功才算部署成功（数据迁移这类）'),
  }, { appTypes: svcAndDocker }),
  keepReleases: num('保留几个版本', '至少 2', { default: '服务器的设置（5）', min: 2, unit: '个' }),
  root: str('部署根目录', '应用自己的部署根目录（应用目录为 <root>/apps/<应用>），用于把它放到另一个分区；可以用 ${变量}（如各服务器 vars 里的数据盘路径）', { default: '服务器的 root' }),
  vars: strMap('变量', '应用自己的变量（优先于服务器、项目的变量）'),
})

const target: SchemaNode = obj('服务器', '一台要部署到的服务器', {
  title: str('显示名', '界面上显示的名字，可以是中文', { default: '服务器的名字' }),
  host: str('服务器地址', 'IP 或域名', { required: true }),
  port: num('SSH 端口', '', { default: '22', min: 1, max: 65535 }),
  user: str('SSH 用户', '', { default: 'root' }),
  auth: pick('登录方式', 'key：私钥或 ssh-agent；password：密码（密码不写在这里，存在系统凭据库）', ['key', 'password'], { default: 'key' }),
  identityFile: str('私钥', '相对配置文件所在目录，支持 ~；用「配置免密登录」可以自动生成并写入。登录方式是 password 时不要写'),
  hostKey: str('主机公钥指纹', 'SHA256:…', { default: '用 known_hosts' }),
  jump: {
    ...obj('跳板机', '通过跳板机（Bastion / ProxyJump）中转连接目标服务器；可简写为目标名或 user@host:port（多跳用逗号分隔，最多 3 跳），或写对象配置', {
      host: str('跳板机地址', 'IP 或域名', { required: true }),
      port: num('跳板机 SSH 端口', '', { default: '22', min: 1, max: 65535 }),
      user: str('跳板机 SSH 用户', '', { default: 'root' }),
      auth: pick('跳板机登录方式', 'key 或 password', ['key', 'password'], { default: 'key' }),
      identityFile: str('跳板机私钥', '相对配置文件所在目录，支持 ~'),
      hostKey: str('跳板机公钥指纹', 'SHA256:…', { default: '用 known_hosts' }),
      proxy: str('跳板机代理', '连接跳板机时使用的 SOCKS5 / HTTP 代理地址，如 socks5://127.0.0.1:1080'),
    }),
    type: '字符串或对象',
    short: '@jump',
  },
  proxy: str('SSH 代理', '通过 SOCKS5 / HTTP CONNECT 代理建立 SSH 连接，如 socks5://127.0.0.1:1080 或 http://proxy:8080'),
  sudo: bool('用 sudo', '非 root 登录时，为部署等管理操作启用 sudo'),
  sudoAuth: pick('sudo 认证', 'nopasswd 为免密。password 使用单独的 sudo 密码。disabled 禁用提权。', ['nopasswd', 'password', 'disabled'], { default: 'nopasswd' }),
  root: str('部署根目录', '必须归 root 且其他人不可写', { default: '/opt/<项目名>' }),
  runAs: str('运行用户', '服务默认的运行用户（不能是 root；服务器上没有时部署会自动创建）'),
  arch: pick('CPU 架构', '和服务器不符时报错', ['amd64', 'arm64'], { default: '自动' }),
  keepReleases: num('保留几个版本', '每个应用保留的版本数，至少 2', { default: '5', min: 2, unit: '个' }),
  ferryDir: str('Ferry 组件目录', 'agent、Ferry 提供的 JDK 放在服务器上的哪里；必须归 root、其他人不可写，同一台服务器上的项目共用', { default: '/usr/local/lib/ferry' }),
  uploadStreams: num('上传并行连接数', '1～32：8 MB 以上切片后多条连接同时传，VPN 等对单条连接限速时调大', { default: '设置里的值（6）', min: 1, max: 32, unit: '条' }),
  secretsFrom: str('应用密钥来源', 'keyring 使用本机系统凭据库；file:secrets/prod.age 使用项目里的团队加密文件。CI 环境变量优先', { default: 'keyring' }),
  confirm: bool('部署前确认', '部署、回滚前先确认', { default: 'true' }),
  production: bool('生产服务器', 'AI 助手禁用自动确认与免确认复用，每个改动都须逐项确认，打开时默认只读，界面上标出「生产」'),
  aiChanges: bool('允许 AI 助手改动', '允许 AI 助手申请改动此目标（非生产项目可在桌面助手中开启单个应用启停自动确认）；false = 只能查看', { default: 'true' }),
  deployers: list('谁能部署', '只有这些人能部署、回滚、启停（各自在设置 → 部署里填的名字，或 用户@电脑名）；防误操作的简单名单，不是权限控制', { default: '谁都可以' }),
  apps: list('只部署这些应用', '应用名', { default: '全部应用' }),
  vars: strMap('变量', '这台服务器的变量（优先于项目变量）'),
  appRuntimes: { label: '应用运行环境', doc: '只覆盖当前服务器上的指定应用；由运行情况中的切换功能填写', kind: 'objMap', type: '映射', map: obj('运行环境', '选择与应用类型一致的一项', {
    java: str('Java 程序', '已安装 JDK 的 java 绝对路径', { appTypes: ['java'] }),
    nginxInstance: str('Nginx 实例', '已有共享 Nginx 实例名，或 system:nginx.service', { appTypes: ['static'] }),
    python: str('Python 程序', '解释器绝对路径；项目虚拟环境会使用它重建', { appTypes: ['python'] }),
    node: str('Node 程序', 'Node 绝对路径；服务及安装依赖使用相同版本', { appTypes: ['node'] }),
    dotnet: str('.NET 主机', 'dotnet 绝对路径，适用于通过 dotnet 启动的应用', { appTypes: ['dotnet'] }),
    siteDir: str('已有站点的网站目录', '前端站点改成只换服务器上已有站点（nginx / OpenResty，容器里的也行）网站目录里的文件，不改 nginx 配置', { appTypes: ['static'] }),
    port: str('网站端口', '切换 Nginx 时可同时调整本站点端口；用 siteDir 时是已有站点的端口（部署后检查首页能打开）', { appTypes: ['static'] }),
  }, { oneOf: [['java','nginxInstance','siteDir','python','node','dotnet']], oneOfRequired: true }) },
})

const db = (name: string, tool: string, port: number, user: string): SchemaNode =>
  obj(name, `${name} 数据库（用 ${tool} 导出）；密码写在 envFile 里`, {
    database: str('库名', '* 为全部库', { required: true }),
    host: str('地址', '', { default: '127.0.0.1（写了容器时在容器里连本机）' }),
    port: num('端口', '', { default: String(port), min: 1, max: 65535 }),
    user: str('用户', '', { default: user }),
    container: str('Docker 容器', '数据库在 Docker 容器里（如 1Panel 装的 1Panel-mysql-xxxx）：在容器里执行；没写密码时用容器自己的'),
    bin: str('程序目录', `${tool} 所在的目录（服务器上的绝对路径）；不在 PATH 里时写，如 Ferry 装的 MySQL 的 <安装目录>/mysql/bin`),
  })

const backup: SchemaNode = obj('数据备份', '一项数据备份：MySQL、PostgreSQL、Redis、MongoDB、SQLite、目录、命令写一个', {
  name: str('名字', '小写字母、数字、横线；备份文件在 <root>/backups/<名字>/', { required: true }),
  mysql: db('MySQL / MariaDB', 'mysqldump', 3306, 'root'),
  postgres: db('PostgreSQL', 'pg_dump', 5432, 'postgres'),
  redis: obj('Redis', 'Redis RDB 原生备份（redis-cli --rdb -）；密码写在 envFile 的 REDISCLI_AUTH 里', {
    host: str('地址', '', { default: '127.0.0.1（写了容器时在容器里连本机）' }),
    port: num('端口', '', { default: '6379', min: 1, max: 65535 }),
    user: str('ACL 用户名', 'Redis 6+ 启用 ACL 时填写'),
    container: str('Docker 容器', 'Redis 在 Docker 容器里时在容器内执行'),
    bin: str('程序目录', 'redis-cli 所在的目录（不在 PATH 里时写）'),
    dataDir: str('数据目录', '恢复 RDB 时写入 dump.rdb 的绝对路径（填写 container 时为容器内路径，否则为宿主机路径）'),
  }),
  mongodb: obj('MongoDB', 'MongoDB 原生备份（mongodump --archive / mongorestore --archive --drop）；连接串或密码写在 envFile 的 MONGO_URI / MONGO_PASSWORD 里', {
    database: str('库名', '* 或留空表示全部库'),
    host: str('地址', '', { default: '127.0.0.1（写了容器时在容器里连本机）' }),
    port: num('端口', '', { default: '27017', min: 1, max: 65535 }),
    user: str('用户', ''),
    authSource: str('认证库', '认证数据库名', { default: 'admin' }),
    container: str('Docker 容器', 'MongoDB 在 Docker 容器里时在容器内执行'),
    bin: str('程序目录', 'mongodump / mongorestore 所在的目录（不在 PATH 里时写）'),
  }),
  sqlite: obj('SQLite', 'SQLite 在线快照备份（sqlite3 .backup 或内置一致性安全拷贝）', {
    path: str('数据库文件路径', '服务器上的 SQLite 文件绝对路径，支持 ${变量}', { required: true }),
    bin: str('程序目录', 'sqlite3 所在的目录（可选）'),
  }),
  paths: list('目录或文件', '要打包的目录或文件（服务器上的绝对路径，可以用 ${变量}）'),
  command: str('备份命令', '输出就是备份内容的命令（以 root 执行），如 redis-cli --rdb -'),
  restore: str('恢复命令', '备份的内容从标准输入进来', { needs: 'command' }),
  envFile: list('环境变量文件', '执行时读的环境变量文件（服务器上）：MYSQL_PWD / PGPASSWORD / REDISCLI_AUTH / MONGO_URI；传到异地时写 S3_ACCESS_KEY_ID、S3_SECRET_ACCESS_KEY（未用公钥加密时还需 FERRY_BACKUP_PASSWORD）', { single: true }),
  upload: obj('传到异地', '每次定时、手动备份完，再加密传一份到对象存储（服务器坏了、被删、被勒索加密时数据还在）', {
    s3: obj('对象存储', 'S3 兼容的：阿里云 OSS、腾讯云 COS、MinIO、AWS S3……', {
      endpoint: str('地址', 'https://oss-cn-hangzhou.aliyuncs.com、https://cos.ap-guangzhou.myqcloud.com、http://10.0.0.5:9000', { required: true }),
      bucket: str('桶', '先在对象存储的控制台建好', { required: true }),
      region: str('区域', '签名用；OSS、COS、AWS 能从地址猜出来', { default: '按地址猜，猜不到用 us-east-1' }),
      prefix: str('目录', '放在桶里的哪个目录', { default: 'ferry/<项目>/<服务器>/' }),
      pathStyle: bool('路径形式', '用 http://地址/桶/文件（MinIO 常用）；地址是 IP 或带端口时自动用'),
    }, { required: true }),
    encrypt: bool('加密', 'age 格式，密码是 envFile 里的 FERRY_BACKUP_PASSWORD（配置 publicKey/recipients 时自动使用公钥防勒索加密）', { default: 'true' }),
    publicKey: str('备份公钥', 'age X25519 公钥（age1...）。取回时在本机设置 FERRY_BACKUP_AGE_IDENTITY，勿将私钥写入服务器'),
    recipients: list('多个防勒索公钥', '多个 age1... 公钥，任一对应私钥均可解密'),
    appendOnly: bool('仅追加模式', 'Ferry 跳过远端清理。请在存储端另行设置并验证删除和覆盖保护', { default: 'false' }),
    keep: num('异地留几份', '1～1000（仅追加模式下不删除远端）', { default: '和 keep 一样', min: 1, max: 1000, unit: '份' }),
  }),
  schedule: pick('什么时候备份', 'daily 每天 3 点、hourly 每小时、weekly 每周，或 systemd 的 OnCalendar（如 *-*-* 02:30:00）', ['daily', 'hourly', 'weekly'], { open: true, default: 'daily' }),
  keep: num('保留几份', '1～1000', { default: '7', min: 1, max: 1000, unit: '份' }),
  beforeDeploy: bool('部署前先备份', '失败就不部署'),
  targets: list('只在这些服务器上', '服务器名', { default: '全部服务器' }),
}, { oneOf: [['mysql', 'postgres', 'redis', 'mongodb', 'sqlite', 'paths', 'command']], oneOfRequired: true })

export const schema: SchemaNode = obj('ferry.yaml', 'ferry.yaml', {
  version: pick('配置格式版本', '固定为 1', ['1'], { kind: 'num', type: '数字', required: true }),
  kind: pick('文件类型', '不写 = 项目配置；connections = 桌面版「新建连接」保存的服务器（只有 targets）', ['connections']),
  project: str('项目名', '小写字母、数字、. _ -；默认的服务名、部署根目录会用到', { required: true }),
  vars: strMap('项目变量', '字符串里用 ${名字} 引用'),
  git: obj('Git', '部署前对本地工作区的要求', { requireClean: bool('仅允许已核实且干净的 Git 工作区', '检查构建目录、产物、附带文件、Docker 构建目录和全部 Compose 文件。未提交修改、未忽略的新文件或无法核实来源时拒绝部署，包括仓库外产物和无本地构建的现成镜像。默认仅提示。') }),
  builds: { label: '构建', doc: '有名字的构建命令，应用里用名字引用', kind: 'objMap', type: '映射', map: build },
  targets: { label: '服务器', doc: '要部署到的服务器（键是服务器名）', kind: 'objMap', type: '映射', map: target, required: true },
  apps: { label: '应用', doc: '要部署的应用', kind: 'objList', type: '列表', item: app, required: true },
  backups: { label: '数据备份', doc: '数据库、目录、自己写的命令：在「数据备份」里打开后服务器上按时备份，随时可以关', kind: 'objList', type: '列表', item: backup },
  rollout: obj('部署到多台', '一次部署到几台服务器时怎么切换（命令行、部署对话框可以改）；不写 = 一台一台切换，一台失败就停', {
    batch: num('一次切换几台', '同一批同时切换，一批做完再做下一批；1～50', { default: '1', min: 1, max: 50, unit: '台' }),
    canary: num('先切换几台', '先切换的成功后暂停，确认了再部署其余的；0 = 不暂停', { default: '0', min: 0, max: 50, unit: '台' }),
    observe: dur('先切换的观察多久', '这期间应用一直要在运行、健康检查一直要通过才继续；要同时写 canary；最长 1h', { default: '不观察', needs: 'canary', min: 0, max: 3600, ms: true }),
    onFailure: pick('有一台失败时', 'stop 停止后续批次，rollback 尝试恢复已切换的应用，continue 在普通节点失败后继续。灰度异常须另行确认，必需的一次性前置任务未确认成功时停止', ['stop', 'rollback', 'continue'], { default: 'stop' }),
    drain: obj('摘流量钩子', '单机和多机均生效。摘流后等待排空，核实版本、运行状态和健康检查后才恢复流量', {
      host: str('执行主机', '留空在当前切换的目标上执行。填写时必须是 targets 中的目标名，local 也按目标名处理'),
      before: str('摘流命令', '切换前执行，支持 ${target.name}、${target.host}、${project}'),
      after: str('恢复命令', '版本与健康状态确认后执行，支持 ${target.name}、${target.host}、${project}'),
      wait: dur('排空等待', '摘流命令完成后等多久再切换，0～10m', { default: '0s', min: 0, max: 600, ms: true }),
      timeout: dur('命令超时', '单条摘流/恢复命令超时，1s～30m', { default: '1m', min: 1, max: 1800, ms: true }),
    }),
  }),
})

/** 内置变量（部署时按目标、应用计算）。 */
export const builtinVars: Record<string, string> = {
  project: '项目名',
  target: '目标名',
  app: '应用名',
  root: '目标的部署根目录',
  appDir: '<root>/apps/<应用>',
  running: '运行中的版本目录 <appDir>/running：程序和它的日志',
  current: '同 running（以前的名字）',
  logs: '运行中版本的日志目录 <running>/logs：日志和程序放在一起',
  versions: '各版本所在目录 <appDir>/versions',
  releases: '同 versions（以前的名字）',
  data: '不随版本变化的目录 <appDir>/data',
  shared: '同 data（以前的名字）',
  artifact: '<running>/<产物文件名>',
  java: 'service.java 的值',
  user: '运行用户',
  host: '目标主机',
  configDir: '配置文件所在目录（只在本机路径、构建命令里）',
  release: '本次部署的版本号（部署前预览为 preview）',
  'git.commit': '当前 Git 提交完整哈希',
  'git.short': '当前 Git 提交前 8 位哈希（不含 *）',
  'git.branch': '当前 Git 分支名',
  'git.tag': '当前提交精确匹配的 Git 标签名（无标签时为空）',
}

/** 按路径找结构说明。路径元素：字段名；映射的任意键用实际键名；列表元素用 '[]'。 */
export function lookup(path: string[]): SchemaNode | undefined {
  let node: SchemaNode | undefined = schema
  for (const p of path) {
    if (!node) return undefined
    if (p === '[]') node = node.item
    else node = node.fields?.[p] ?? node.map
  }
  return node
}

/** 说明文字：doc 加上可选值、默认值、必填、适用的应用类型（补全和悬停提示用）。 */
export function describe(n: SchemaNode): string {
  const parts = [n.label && n.label !== n.doc ? `${n.label}${n.doc ? '：' + n.doc : ''}` : n.doc]
  if (n.values && n.kind !== 'bool') parts.push(`可选：${n.values.join(' / ')}${n.open ? ' 或其他' : ''}`)
  if (n.default) parts.push(`不写时：${n.default}`)
  if (n.required === true) parts.push('必填')
  else if (Array.isArray(n.required)) parts.push(`${n.required.join('、')} 必填`)
  if (n.appTypes) parts.push(`只用于 ${n.appTypes.join('、')} 应用`)
  if (n.needs) parts.push(`写了 ${n.needs} 才有用`)
  if (n.unless) parts.push(`写了 ${n.unless.replaceAll(',', '、')} 时不用`)
  return parts.filter(Boolean).join('\n')
}

/** 所有字段路径（映射的任意键写 *，列表元素写 []），与 Go 的配置结构对照用。 */
export function fieldPaths(node: SchemaNode = schema, prefix = ''): string[] {
  const out: string[] = []
  const walk = (n: SchemaNode, at: string) => {
    if (n.fields) {
      for (const [k, c] of Object.entries(n.fields)) {
        const p = at ? `${at}.${k}` : k
        out.push(p)
        walk(c, p)
      }
    }
    if (n.kind === 'objMap' && n.map) walk(n.map, `${at}.*`)
    if (n.kind === 'objList' && n.item) walk(n.item, `${at}.[]`)
  }
  walk(node, prefix)
  return out.sort()
}
