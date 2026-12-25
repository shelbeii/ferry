# ferry.yaml 配置说明

[English configuration reference](en/config.md) · [5 分钟上手](quickstart.md)

ferry 从当前目录向上查找 `ferry.yaml`，也可以 `-c` 指定。未知字段、未定义的变量、重名应用、重复的单元名都会在 `ferry validate` 时报错。
写在用不到它的应用上的项（如 java 应用写了 `static.port`、binary 写了 `jvmArgs`）不报错、也不起作用：`ferry validate`、部署时会提示，桌面版表单里标出「用不到这项」。
本机路径（产物、构建目录、私钥）相对配置文件所在目录，支持 `~`。

每一项的意思、写法在桌面版的表单和编辑器补全里都有说明；Ferry 的 AI 助手和编程软件（MCP 的 `config_schema`、`ferry config-schema`）查的是同一份。
让 AI 改配置时（`config_edit`）只改要改的那几行，注释和写法照旧，改完校验、你看过差异同意后才写入。

## 变量

字符串里可以写 `${名字}`，查找顺序：

1. 内置变量（部署时按目标、应用计算，不能在 vars 里重新定义）

   | 变量 | 值 |
   | --- | --- |
   | `project` `target` `app` | 项目名、目标名、应用名 |
   | `root` | 目标的部署根目录 |
   | `appDir` | `<应用的部署根目录>/apps/<应用>`（应用设置了 `root` 时用它，否则用目标的） |
   | `running` | `<appDir>/running`：运行中的版本（真实目录，里面只有程序和它的日志）。以前叫 `current`，仍可用 |
   | `logs` | `<running>/logs`：运行中版本的日志目录，日志和程序放在一起（见下文） |
   | `versions` `data` | `<appDir>/versions`（各版本）、`<appDir>/data`（不随版本变化的目录）；以前的名字 `releases` `shared` 仍可用 |
   | `artifact` | `<running>/<产物文件名>`（java / binary） |
   | `java` | `service.java` 的值 |
   | `user` `host` | 运行用户、目标主机 |
   | `configDir` | 配置文件目录（只在本机路径和构建命令里） |
   | `release` | 当前部署版本号（如 `20261202-010000`，仅部署渲染时可用） |
   | `git.sha` `git.short` `git.branch` `git.tag` | 当前构建仓库的 Git 提交完整/短 SHA、分支与标签 |

2. 命令行 `--var 名字=值`（可重复指定）与环境变量 `FERRY_VAR_<名字>`（CI 动态覆盖，优先级最高）
3. 应用的 `vars` → 目标的 `vars` → 项目的 `vars`（变量的值里还可以引用变量）
4. `${env:NAME}`：本机环境变量（未设置时报错）
5. `${each:名字}`：只在构建命令里，同一条构建的各应用的值，去重后逗号连接
6. `$${` 输出字面的 `${`

YAML 的 `[ ]`、`{ }` 里，带 `${…}` 的值要加引号：`args: ["--profile=${profile}"]`。

YAML 锚点与合并键可以复用公共配置（见 `examples/shop/ferry.yaml`）：

```yaml
apps:
  - name: a
    service: &svc {java: /opt/jdk/bin/java, health: {tcp: "${port}"}}
  - name: b
    service:
      <<: *svc
      unit: b-svc
```

合并是浅合并：`env` 这类 map 在应用里重写时整体替换。

## 顶层

| 字段 | 说明 |
| --- | --- |
| `version` | 固定为 `1` |
| `project` | 项目名：小写字母、数字、`. _ -`；默认单元名、部署根目录会用到 |
| `vars` | 项目变量 |
| `git.requireClean` | 开启后，所选应用的构建目录、产物、附带文件、Docker 构建目录和每份 Compose 文件都要能核实 Git 状态。未提交修改、未忽略的新文件或无法核实的来源都会阻止部署。默认关闭，仅提示风险。 |
| `builds` | 命名的构建 |
| `targets` | 目标服务器 |
| `apps` | 应用（列表） |
| `backups` | 数据备份（列表）：数据库、目录、自己写的备份命令。见文末「数据备份」 |
| `rollout` | 一次部署到几台服务器时怎么切换：分批、先发几台、失败时回滚。见「部署到多台（rollout）」 |

部署记录和通知按应用记录主提交、分支和工作区状态，优先使用构建目录的提交。配置文件所在的仓库不会自动作为应用来源。其他来源有未提交修改或无法核实，也会标记该应用。仅拉取现成镜像且没有本地构建步骤，或把产物输出到 Git 仓库之外时，严格模式会拒绝部署。需要严格核验时请使用可检查的本地构建目录，并将产物放在仓库内，可用 `.gitignore` 排除生成文件。Git 状态检查不能证明镜像或产物由该提交生成。

## builds.\<名字\>

| 字段 | 说明 |
| --- | --- |
| `command` | 构建命令。Windows 默认用 `cmd`，其余用 `sh` |
| `workdir` | 工作目录，默认配置目录 |
| `shell` | `cmd` / `powershell` / `pwsh` / `bash` / `sh` |
| `env` | 额外环境变量 |
| `lock` | 构建锁名：同名构建跨进程串行（不同项目也可以共用）。默认按工作目录 |

多个应用引用同一条构建时，一次部署只执行一次。构建日志保存在 Ferry 数据目录的 `projects/<项目名及路径摘要>/logs/` 下，失败时显示最后 40 行，`-v` 实时显示。

构建和流量管理只展示执行阶段，日志中省略展开后的命令。脚本尽量通过环境变量或凭据引用取值，避免把口令直接写在命令行中。Ferry 会过滤已知敏感值和常见的口令、令牌、认证头及私钥格式。自定义编码、拆分回显等情况可能无法识别，请关闭脚本的命令跟踪并避免打印凭据。历史日志不会自动重写。

## targets.\<名字\>

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `host` | | 必填 |
| `port` | 22 | |
| `user` | root | SSH 用户 |
| `sudo` | false | 非 root 登录时，为部署等管理操作启用 sudo |
| `sudoAuth` | nopasswd | `nopasswd` 使用免密 sudo，`password` 使用独立的 sudo 凭据，`disabled` 禁用提权（普通连接可以使用） |
| `auth` | key | `key`：私钥 / ssh-agent；`password`：密码登录（同时支持 keyboard-interactive）。密码不写在配置里，见下方「登录凭据」 |
| `identityFile` | `~/.ssh/id_ed25519` 等 | 私钥（`auth: key`）。私钥有密码时按「登录凭据」的顺序取。也会用 ssh-agent（Windows 为 OpenSSH 代理） |
| `jump` | | SSH 跳板机（ProxyJump）：可写 `targets` 里的另一个目标名、`user@host:port` 字符串，或 `{host, port, user, auth, identityFile, hostKey, proxy}` 对象（支持多级链式跳板） |
| `proxy` | | 连接 SSH 时使用的代理地址，支持 `socks5://`、`http://`、`https://` |
| `hostKey` | | 固定主机公钥指纹 `SHA256:…`；不设置时用 `~/.ferry/known_hosts` 与 `~/.ssh/known_hosts` |
| `root` | `/opt/<project>` | 部署根目录。必须归 root 且他人不可写（含上级目录），不能是系统目录 |
| `runAs` | | 服务默认运行用户（不能是 root；服务器上没有时部署会自动创建） |
| `arch` | 自动 | `amd64` / `arm64`；与服务器不符时报错 |
| `keepReleases` | 5 | 每个应用保留的版本数（当前版本和上一个可用版本始终保留） |
| `ferryDir` | `/usr/local/lib/ferry` | ferry 组件在服务器上的目录：agent 与 Ferry 提供的 JDK（`runtimes/`）。同一台服务器上的项目共用；它及其上级必须归 root 且他人不可写（agent 以 root 运行，执行前会检查） |
| `uploadStreams` | 设置里的值（默认 6） | 上传并行连接数 1～32：一次上传 8 MB 以上时切成 4 MB 的片，多条 SSH 连接同时写；VPN 等对单条连接限速时调大 |
| `secretsFrom` | `keyring` | 应用密钥来源，取 `keyring`（本机凭据库）或 `file:secrets/prod.age`（项目内的团队加密文件）。CI 环境变量优先 |
| `confirm` | true | 部署、回滚前确认（`-y` 跳过） |
| `production` | false | 生产服务器：部署、回滚、停止、重启要输入服务器名确认（命令行加 `--yes` 跳过，CI 用）；AI 助手禁用自动确认与 5 分钟免确认/批量合并，每个改动都须逐项确认，打开时总是从「只读」开始；编程软件经 MCP 不能改动它；界面上标出「生产」；部署通知可以设成只发生产服务器的 |
| `aiChanges` | true | 允许 AI 助手申请改动这台服务器。非生产目标可在桌面助手中设置单个应用启停自动确认；false = 只能查看。也管编程软件经 MCP 请求的部署、启停、回滚 |
| `deployers` | 谁都可以 | 只有这些人能部署、回滚、启停这台服务器：写各人在桌面版「设置 → 部署 → 你的名字」里填的名字，或 `用户@电脑名`、电脑上的用户名；CI 里是 `github:<用户>`、`gitlab:<用户>`，或环境变量 `FERRY_ACTOR`。见文末「团队协作」 |
| `apps` | 全部 | 只允许部署这些应用 |
| `vars` | | 目标变量 |

## 登录凭据

密码 sudo 使用单独的凭据。项目目标配置 `sudo: true` 和 `sudoAuth: password`。独立连接可在「修改连接」里选择「sudo 认证 → 使用密码」。桌面首次提权时会提示输入，可只在当前会话使用或保存到系统凭据库。命令行可用 `ferry secret set --sudo <目标>` 保存，CI 可用 `FERRY_SUDO_PASSWORD_<目标名大写>`，目标名中的非字母数字换成下划线。服务器仍需授权该账号执行对应的 sudo 操作。终端中手动输入的命令沿用服务器的交互式 sudo。

终端、普通文件浏览和 SSH 转发只需要 SSH 登录。部署、软件安装等管理操作在使用时检查 sudo 和服务器组件。

文件管理器默认使用登录账号。在文件面板中切换「以 sudo 操作」后，浏览和同一面板发起的文件操作使用独立提权会话。界面显示当前身份，删除和上传覆盖时也会显示它；关闭面板后结束该模式。右键可以检查当前身份的实际读、写、进入或执行权限。需要把新目录交给登录用户或目标默认运行用户时，从提权模式的右键菜单选择对应选项。对不可信的可写上级目录，Ferry 会拒绝代设属主。

命令行可用 `ferry files ... --as-sudo`、`ferry files access <目标> <路径>` 和 `ferry files mkdir <目标> <路径> --as-sudo --owner login|run-as`。连接保留原有的普通创建失败后尝试 sudo 的行为。使用提权文件模式需要服务器有外置 OpenSSH `sftp-server`，以及 sudoers 授权。

密码与私钥密码**从不写进 ferry.yaml**。需要时依次从这里取：

1. 环境变量：服务器密码 `FERRY_PASSWORD_<目标名大写，非字母数字换成 _>`（如目标 `prod-1` → `FERRY_PASSWORD_PROD_1`）；
   私钥密码 `FERRY_PASSPHRASE_<私钥绝对路径 sha256 前 12 位>`（`--json` 的错误信息里会给出变量名）
2. 系统凭据库（Windows 凭据管理器 / macOS 钥匙串 / Linux Secret Service）：`ferry secret set <目标>`、`ferry secret set --passphrase <私钥>`
3. 交互终端里询问；登录成功后问一次是否保存到系统凭据库

桌面版在需要时弹框询问，可选择记住到系统凭据库，或只在本次打开期间记住。

推荐用密钥：`ferry keygen <目标> --write` 生成 ed25519 密钥对（默认 `~/.ferry/keys/<项目>-<目标>_ed25519`，已有则复用），
用密码登录一次把公钥加入登录用户的 `~/.ssh/authorized_keys`（已有不重复，修正权限与 SELinux 上下文），
只用新密钥重新登录验证，再把 `identityFile` 写回配置并去掉 `auth: password`（按行修改，保留注释）。密码只用这一次，不保存。

## apps[]

| 字段 | 说明 |
| --- | --- |
| `name` | 应用名（不区分大小写，唯一） |
| `type` | `java`（可执行 JAR）、`binary`（Linux 可执行文件）、`static`（静态目录）、`python`、`node`（Node 服务端）、`dotnet`（.NET）、`docker`（单容器应用）、`compose`（Docker Compose 栈）。见下文「Python、Node 服务端、.NET」与「Docker 与 Docker Compose」 |
| `order` | 部署与启动顺序（小的先），相同按书写顺序；停止按逆序 |
| `build` | `builds` 里的名字，或直接写 `{command, workdir, …}`；不写则不构建 |
| `artifact.path` | 产物：java / binary 为文件（文件名即服务器上的文件名），static、python、node、dotnet 为目录 |
| `artifact.exclude` | 目录里不上传的：文件名或相对路径，可以用 `*` `?`（如 `tests`、`*.log`）。python 默认不传 `.venv`、`venv`、`__pycache__`、`.git`……，node 默认不传 `node_modules`、`.git`、`.next/cache`…… |
| `deps` | python、node：部署时在服务器上装依赖。`registry`：镜像源；`python`：建 venv 用的 Python（默认 `python3`）；`off: true`：不装 |
| `artifact.verify.springBoot` | `{}` 检查是 Spring Boot 可执行 JAR；`requireLibs`：BOOT-INF/lib 下必须有的依赖（通配符）；`nonEmptyLibs`：这些依赖必须包含 .class |
| `artifact.verify.static.index` | 静态目录必须有的文件，默认 `index.html` |
| `artifact.verify.minSize` | 最小字节数；目录产物按要上传的文件加起来算 |
| `artifact.files` | java / binary 的附带文件（配置文件、证书、启动脚本等）：和程序放在同一级目录，随版本走。见下文 |
| `keepReleases` | 覆盖目标的设置 |
| `root` | 应用自己的部署根目录，应用目录为 `<root>/apps/<应用>`；不设置 = 目标的 `root`。见下文 |
| `hooks` | 部署时在服务器上执行的命令：`beforeSwitch`（切换前，如数据库迁移）、`afterSwitch`（就绪后）。见下文 |
| `vars` | 应用变量 |

binary 总会检查是 ELF 且架构与服务器一致。

### 附带文件

程序要读的配置文件等，写在 `artifact.files` 里，部署时和程序放进同一个版本目录：

```yaml
apps:
  - name: api
    type: binary
    artifact:
      path: build/api
      files:
        - config.yaml                                   # 本机路径，放过去同名
        - deploy/certs/                                 # 目录：整个放过去（叫 certs）
        - {from: "deploy/${target}/app.yml", to: conf/app.yml}   # 每台服务器用各自的文件
        - {from: scripts/start.sh, exec: true}          # 要能执行的脚本
```

- `from`：本机路径（文件或目录），相对配置文件所在目录，可以用变量（`${target}` 等）。`to`：放到哪里，是程序所在目录下的相对路径，可以带子目录；不写就用 `from` 的文件名（文件名里有变量时必须写 `to`）。`exec`：可执行（本机文件本来有可执行位的也算）。
- 服务默认在程序所在的目录里运行（`WorkingDirectory=${running}`），程序用 `./config.yaml`、`conf/app.yml` 这样的相对路径就能读到；Spring Boot 会自动读当前目录下的 `application.yml`、`config/application.yml`。改了 `service.workdir` 时请在参数里写 `${running}/文件名`。
- 每次部署都重新上传（只改了配置也会生成一个新版本），回滚时跟着回到那个版本的文件。版本列表里能看到每个版本带了哪些附带文件。
- 文件归 root、组为运行用户的组：文件 640，目录和可执行文件 750，程序只能读、不能改。程序要改写的文件请放到 `data`（`sharedDirs`）里。
- 不能和程序文件同名，也不能用 `logs`（运行日志目录）、`www`、`.ferry` 等 Ferry 用的名字；几项放到的位置不能重叠。本机文件不存在时在上传前停下，服务器上不做任何改动。
- 附带文件会跟着版本留在服务器上（保留 `keepReleases` 个版本）。含密码的文件要不要放进代码仓库，自己决定；也可以放在仓库外，用本机设置的变量指过去。

### 部署时执行的命令（hooks）

部署时可以在服务器上执行自己的命令，比如切换前做数据库迁移、就绪后预热或刷新缓存：

```yaml
apps:
  - name: api
    type: java
    artifact:
      path: api/target/api.jar
      files: [db/migration/]                       # 迁移脚本随版本上传
    service:
      envFile: -/etc/myapp/api.env                 # 数据库密码放这里
    hooks:
      beforeSwitch:
        - java -jar flyway.jar -locations=filesystem:db/migration migrate
      afterSwitch:
        - {run: "curl -fsS http://127.0.0.1:8080/warmup", optional: true}
        - {run: "/usr/local/bin/notify-gateway.sh $FERRY_RELEASE", user: root, timeout: 30s}
```

| 时机 | 工作目录 | 失败时 |
| --- | --- | --- |
| `beforeSwitch`：新版本已经放到服务器上、旧版本还没停 | 新版本的目录（程序和附带文件都在） | 不切换，线上照旧；这个版本标成失败，后面的应用不再部署 |
| `afterSwitch`：新版本已经启动、健康检查通过 | `running/` | 回滚到原来的版本（和启动失败一样） |
| `beforeRollback`：手动回滚切换版本前 | `running/` | 中止回滚 |
| `afterRollback`：手动回滚切换并就绪后 | `running/` | 提示失败 |

- 每条可以只写命令，或写成 `{run, user, timeout, optional, once, secrets}`：
  - `user`：以谁的身份执行，默认是应用的运行用户，也可以写 `root`。
  - `timeout`：默认 `5m`，最多 `2h`，超时连同它启动的子进程一起结束。
  - `optional: true`：失败只提示，接着部署。
  - `once: true` 表示多目标部署时按应用仅在首个部署该应用的目标上执行。必需的 `beforeSwitch` 一次性任务只有确认全部完成后才会放行后续节点；首台准备失败、任务未开始、失败或结果未知时，即使设置 `onFailure: continue` 也会停止，断连后会尝试按发布 ID 核对首台历史，不自动重跑可能有副作用的命令。对于 `afterSwitch` 及 `optional: true` 的 `beforeSwitch` `once: true` 钩子，若首台在预检或上传阶段失败且启用了 `onFailure: continue`，该一次性钩子会自动移交到首个部署同一应用的存活目标执行并在部署日志中提示（若其余存活目标不含该应用也会明确提示）。
  - `secrets`：`true`（注入全部 `service.secrets`）或变量名列表（仅注入指定密钥）；钩子标准输出和错误会自动经过密钥脱敏（同时覆盖明文、Base64 与 URL 编码形式）。
- 命令用 `sh -c` 执行，按顺序一条一条来，输出显示在部署过程里（最多 200 行）。部署锁一直拿着，同一台服务器上不会有别的部署、回滚、启停同时进行。
- 环境变量：
  - java / binary 和服务一样拿到 `service.env`、`service.envFile`（数据库密码等不用写进命令）。
  - `PATH` 里最先是应用用的 java（`runtime: {java: N}` 时是 Ferry 提供的 JDK），直接写 `java` 就是同一个。
  - Ferry 给的：`FERRY_RELEASE`（这次的版本）、`FERRY_PREVIOUS`（原来的版本，第一次部署时为空）、`FERRY_PHASE`、`FERRY_APP`、`FERRY_TARGET`、`FERRY_PROJECT`、`FERRY_VERSION_DIR`（新版本的目录）、`FERRY_RUNNING_DIR`、`FERRY_APP_DIR`、`FERRY_DATA_DIR`、`FERRY_ACTOR`（谁部署的）。
- 命令里可以用 `${running}`、`${data}` 等变量（部署前就展开）；`${FERRY_RELEASE}` 这些原样交给 shell。其他 shell 变量写 `$HOME` 或 `$${HOME}`。
- 版本目录归 root，运行用户只能读：迁移工具要写文件时写到 `${data}` 里（用 `sharedDirs` 建好）。
- 手动回滚（`ferry rollback`）和启停时不执行。`beforeSwitch` 的数据库迁移要能兼容上一个版本，回滚才不会出问题。
- `ferry plan <目标>` 会列出要执行的命令；编程软件经 MCP 请求部署时，确认框里也会列出来。

### 应用单独的部署目录

服务器有多个分区、某个应用（如体积大的 Job）要放到数据盘时，给应用设置 `root`。可以用变量，每台服务器指向各自的分区：

```yaml
vars:
  bigDisk: /data/shop          # 默认
targets:
  prod-a:  {host: …, root: /opt/shop}
  prod-b: {host: …, root: /opt/shop, vars: {bigDisk: /home2/shop}}
apps:
  - name: Job
    root: ${bigDisk}               # 41 上是 /data/shop/apps/Job，172 上是 /home2/shop/apps/Job
```

- 规则与目标的 `root` 相同：绝对路径、至少两级、不在系统目录下；服务器上它及其上级都必须归 root 且他人不可写。挂载点的属主与权限是被挂载的文件系统自己的，预检不通过时 `chown root:root`、`chmod 755` 挂载点。
- 不能放在目标部署目录的 `apps/` 或 `.ferry/` 里，目标的部署目录也不能在它的 `apps/` 里。可用的变量：`project` `target` `app` `host` `root`（目标的部署目录）与各级 `vars`。
- 版本、`running`、`data` 都在新位置；依赖缓存、上传目录、锁和部署历史仍在目标的 `root/.ferry`（上传后跨分区复制一次进版本目录）。`${appDir}` `${running}` `${logs}` `${data}` `${artifact}` 随之指向新位置。
- 预检分别显示各部署目录所在分区的剩余空间。
- 已部署过的应用改了位置：新位置从头开始（第一次全量上传），原位置的版本不会搬过去，也不能回滚到它们；预检会提示，确认后手动删除原目录。

### Python、Node 服务端、.NET

上传整个目录（源码目录，或构建输出的目录），由 `service.exec` 启动，和 java / binary 一样由 systemd 管理：健康检查、失败回滚、不停机发布、日志都一样用。

```yaml
- name: api
  type: python                     # FastAPI / Flask / Django
  artifact: {path: backend}        # 整个目录上传（.venv、__pycache__、.git 不传）
  deps: {registry: https://mirrors.aliyun.com/pypi/simple}
  service:
    exec: ["${running}/.venv/bin/uvicorn", "app.main:app", "--host", "127.0.0.1", "--port", "8000"]
    health: {tcp: 8000}

- name: web
  type: node                       # Next.js / NestJS / Express
  build: {command: npm ci && npm run build, workdir: web}
  artifact: {path: web, exclude: [src, test]}
  deps: {registry: https://registry.npmmirror.com}
  service:
    exec: [node, "${running}/dist/main.js"]
    env: {PORT: "3000"}
    health: {tcp: 3000}

- name: crm
  type: dotnet                     # ASP.NET Core：自带运行时发布，服务器上不用装 .NET
  build: {command: dotnet publish -c Release -r linux-x64 --self-contained true -o build/publish, workdir: crm}
  artifact: {path: crm/build/publish}
  service:
    exec: ["${running}/Crm.Web"]
    env: {ASPNETCORE_URLS: "http://127.0.0.1:5000"}
    health: {tcp: 5000}
```

- `${running}` 是服务器上运行中的版本目录（`${artifact}` 也是它）。`exec` 的第一项不带 `/` 时（`node`、`python3`、`dotnet`）在 systemd 的 PATH 里找（`/usr/local/bin:/usr/bin…`）；预检会检查服务器上有没有。
- **Python**：版本目录里有 `requirements.txt` 时，部署时在服务器上建 venv（`python3 -m venv` + `pip install -r requirements.txt`），版本目录里的 `.venv` 链接过去，启动命令写 `${running}/.venv/bin/…`。用 uv、poetry 的项目在构建命令里导出一份（`uv export --no-dev --no-hashes -o requirements.txt`）。Debian / Ubuntu 要装 `python3-venv`。默认加上 `PYTHONUNBUFFERED=1`（print 的输出马上进日志）。
- **Node**：`package.json` 有 `dependencies` 时，部署时在服务器上装（有 `package-lock.json` 用 `npm ci`，`pnpm-lock.yaml` 用 pnpm，`yarn.lock` 用 yarn；都只装运行要的依赖），版本目录里的 `node_modules` 链接过去。上传的目录里已经有 `node_modules`（如 Next.js 的 standalone 输出）就不装。默认加上 `NODE_ENV=production`。Next.js 用 `next start` 运行：`exec: [node, "${running}/node_modules/next/dist/bin/next", "start", "--port", "3000"]`。
- 依赖装在 `apps/<应用>/deps/<种类>-<依赖文件的哈希>/`：依赖文件（requirements.txt、package.json 的依赖、锁文件）和运行环境的版本都没变的部署直接用上次装好的，很快；回滚时各版本用各自的依赖。没有版本在用的依赖目录部署时自动删掉。装依赖在切换之前做，失败就不部署（不影响正在运行的版本），任务里显示 pip / npm 的输出。
- 依赖要从网上下载：国内服务器建议填 `deps.registry`（pip 的 index-url / npm 的 registry）。
- **.NET**：推荐自带运行时发布（`--self-contained true`），服务器上不用装 .NET；在 Windows 上构建的程序没有可执行权限，上传时自动标上。用服务器上的 .NET 运行时则写 `exec: [dotnet, "${running}/Crm.Web.dll"]`。
- 新建项目时会自动认出 FastAPI、Flask、Django、NestJS、Next.js、Express / Koa / Fastify、ASP.NET Core、.NET 后台服务，填好启动命令和端口。

### service（java / binary / python / node / dotnet）

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `unit` | `<project>-<应用小写>` | systemd 单元名（自动补 `.service`）。已存在且不是 ferry 生成的会被接管 |
| `description` | `<project> <应用>` | |
| `user` | 目标的 `runAs` | |
| `workdir` | `${running}` | 工作目录。默认是运行中的版本目录：程序按相对路径写的日志（如 logback 里写死的 `logs/xxx`）也落在 `running/logs/`，和程序在一起 |
| `java` | `/usr/bin/java` | java 可执行文件（绝对路径） |
| `jvmArgs` / `args` | | 生成 `java <jvmArgs> -jar ${artifact} <args>`；binary 为 `${artifact} <args>` |
| `exec` | | 完整命令行（列表，第一项必须是绝对路径；python、node、dotnet 可以写 `node` 这样的命令名），设置后忽略上面三项。python、node、dotnet 必填 |
| `env` | | `Environment=` |
| `envFile` | | 字符串或列表；`-` 开头表示文件不存在也不报错。密码等放这里，不要写进 ferry.yaml |
| `secrets` | | 应用密钥的环境变量名。值来自本机系统凭据库、团队加密文件或 CI 环境变量，随部署版本保存 |
| `execStartPre` | | 原样写入 `ExecStartPre=` |
| `conflicts` | | 同端口的其他单元：部署前停止，成功后取消其开机自启；失败回滚时恢复 |
| `sharedDirs` | | `data` 下要创建的目录（归运行用户，不随版本变化）；不写时不建 `data` |
| `diagLogs` | | 启动失败时显示其末尾，如 `${logs}/error.log`（相对路径为相对 `data`）；没有内容时看 journald |
| `preflight` | | 上传前检查服务所需的变量和目标服务器到外部依赖的连通性 |
| `runtime` | | `{java: 17}`：由 Ferry 提供 JDK（见下文），设置后不要再写 `java` |
| `archiveLogs` | `sharedDirs` 里有 `logs` 时为 `[logs]` | 以前把日志写在 `data` 下的配置用：切换版本时把这些目录（相对 `data`）移进离开的版本目录，见下文 |
| `health.tcp` | | `端口` 或 `主机:端口` |
| `health.http` | | URL；`status`（默认 2xx/3xx）、`contains` |
| `health.timeout` | 180s | |
| `health.stable` | 无健康检查时 10s | 健康检查通过后还要稳定运行多久 |
| `restart` | 出错退出时等 5 秒重启 | 意外退出后怎么重启，见下文「重启和开机自启」 |
| `autostart` | `true` | 开机自启 |
| `autostartDelay` | 不等 | 开机后等多久再启动（1s～1h），只影响开机 |
| `after` | | 开机时先等这些服务启动（如 `mysqld`、`redis`、`docker`，自动补 `.service`） |
| `zeroDowntime` | | 不停机发布：新版本在另一个端口启动、就绪后再停旧的。见下文 |
| `unitExtra.unit/service/install` | | 追加到单元文件各段末尾的原样行（systemd 中后出现的单值设置会覆盖前面的） |

`ExecStart` 中参数含空格等字符时自动加引号，`%` 写成 `%%`；`$NAME` 保留给 systemd 展开环境变量。

预检会以运行用户的身份（`runuser -u <用户> -- test …`，ACL 与安全模块的限制也算在内）检查单元里用到的路径：`ExecStartPre` / `ExecStart` / `ExecStartPost` 的程序要能执行（脚本还要能读），参数里已存在的文件要能读（可执行文件还要能执行）、目录要能进入和列出，`-Djava.io.tmpdir` 还要能写，`WorkingDirectory` 要存在且能进入；`ProtectHome=` 挡住 `/home` 下的路径也会指出。访问不了时说明卡在哪一级目录及其属主、权限。部署时默认**自动修正**这些权限（`--keep-perms` 或设置里关掉「部署时自动修正权限」则只报告）：要写入的交给运行用户（`chown`，不递归）；要读、进入、执行的只补缺的那一位——属主、同组用 `chmod u+ / g+`，其他用户优先 `setfacl` 只给运行用户开，ACL 不可用时提示管理员，只在明确允许扩大访问范围（设置或 `--allow-public-perms`）时才 `chmod o+`；部署目录本身属主不是 root 或他人可写时改回 `root`、去掉组和其他用户的写权限。系统目录（/etc、/usr…）、一级目录（/home、/data 这类挂载点）、别人的家目录、部署目录的上级都不会自动修改；权限位允许却仍被拒绝（ACL、麒麟 KYSEC、SELinux）的也不自动改。运行用户不存在时，部署时同样会自动创建（`useradd -r -m -s /sbin/nologin <用户>`）。单独的 `ferry preflight` 只列出「部署时会自动修正」的内容，不修改；部署时在确认之后、构建之前修改，并在任务里逐条列出。修正不了的问题会在改动服务器之前阻止部署；带 `-` 前缀（失败可忽略）的命令只提示。

Java 应用：预检读取 `service.java` 的版本，并找出服务器上常见位置（/usr/lib/jvm、/usr/java、/opt、/usr/local、/home/*/runtime…）已有的 JDK；构建之后、上传之前读取 jar 主类的 class 文件版本（61 = Java 17），服务器上的 java 不够新时直接停下（不上传、不动服务器），并列出可以改用的 JDK。本次部署的应用自己的目录、含变量或通配符的参数不检查，`EnvironmentFile` 由 systemd 以 root 读取，也不检查。

### 应用密钥

在 `service.secrets` 里声明变量名。名字以大写字母或下划线开头，可以包含大写字母、数字和下划线，不能重复或与 `service.env` 同名。默认必须有值，带 `optional: true` 的项可以留空。目标的 `secretsFrom` 默认为 `keyring`。

```yaml
service:
  secrets:
    - DB_PASSWORD
    - {name: SMS_KEY, optional: true, doc: 短信服务的访问密钥}
```

在桌面版的「查看运行情况 → 应用密钥」管理。CLI 用法如下。

```sh
ferry secrets prod list api
ferry secrets prod set api DB_PASSWORD
ferry secrets prod set api DB_PASSWORD --all-targets
ferry secrets prod unset api DB_PASSWORD
ferry secrets prod push api
ferry secrets prod push api --no-restart
```

`set` 在终端隐藏输入，也支持环境变量 `FERRY_SECRET_VALUE`。密钥值须是 UTF-8 单行。CI 环境变量优先。使用 `keyring` 时，Ferry 先查当前目标的凭据，再查所有目标的默认凭据。给多台机器使用同一个凭据时，在任一目标上勾选「所有目标的默认值」或用 `--all-targets`。

首次配置需发布一次。服务器把密钥放在当前版本的 `.ferry-secrets.env`，权限为 `root:root 0600`，systemd 在用户的 `envFile` 之后读取。回滚时使用目标版本各自保存的密钥。迁移时可以逐项从原有的 `envFile` 搬到 Ferry，部署验证后再从旧文件中删除该项。

`push` 只更新当前版本的密钥文件，默认重启正在运行的服务。重启失败时恢复原密钥并尝试重新启动。已停止的服务、定时任务，以及带 `--no-restart` 的服务，在下次启动时读新值。已填状态反映当前电脑的供值情况，已应用变量名反映服务器上的当前版本。

目标的 `deployers` 也控制谁能向服务器推送密钥。对生产目标，桌面版和交互式 CLI 要求输入目标名确认。

服务器上的文件和应用进程中的环境变量仍可被服务器管理员访问。应用应避免打印密钥。对于使用 Ferry 管理密钥的服务，部署失败诊断和定时任务的执行事件省略进程日志。密钥经 systemd 交给服务，部署钩子仍按原方式读取 `env` 和 `envFile`。

#### 团队共享

为目标配置项目内的相对路径，路径使用 `/` 分隔，文件名以 `.age` 结尾。

```yaml
targets:
  prod:
    host: 10.0.0.10
    secretsFrom: file:secrets/prod.age
```

1. 每位成员在「应用密钥 → 团队共享」生成自己的 age 公钥，也可以执行 `ferry secrets prod keygen`。Ferry 把私钥存在本机系统凭据库。
2. 由第一位成员点击「初始化团队文件」，或执行 `ferry secrets prod team init`。接着用「填写」或原有的 `ferry secrets prod set api DB_PASSWORD` 保存值。原先存在本机凭据库的值需要重新填写。
3. 已有访问权限的成员核对新成员的公钥后，在「团队共享」中点击「共享给成员」，或执行 `ferry secrets prod team add <公钥>`。将更新后的 `.age` 文件提交到团队仓库。新成员同步后就可以用自己的私钥部署或更新密钥。
4. 可用 `ferry secrets prod team status` 检查文件状态。移除成员时点击对应公钥的「移除」，或执行 `ferry secrets prod team remove <公钥>`，再提交更新后的文件。被移除的成员仍可解密自己有权访问的历史提交。需要撤销实际访问权限时，请轮换对应的密钥值并更新服务器。

仓库只需保存 `.age` 密文，私钥由每位成员保管。共享权限控制谁能解密，部署仍需目标的登录和部署权限。用 `file:` 的目标从指定文件读取值，`--all-targets` 适用于 `keyring`。团队文件无法读取时，仍依赖该文件的应用会在部署前提示原因。CI 可以用独立的 age 身份解密，或者直接通过环境变量提供该应用声明的所有值。

### 重启和开机自启

不写时：程序出错退出、被信号杀掉（`kill -9`、内存不够被系统杀掉）后等 5 秒重启，一直重启；部署后开机自启。

```yaml
apps:
  - name: System
    service:
      restart:
        when: always      # on-failure（默认）| always：任何退出都重启（含正常退出、被普通 kill 结束）| no：不重启
        delay: 10s        # 等多久再重启，默认 5s
        max: 5            # within 时间内最多重启几次（1～100），次数用完就不再重启（应用停着，服务器告警会报）；不写 = 一直重启
        within: 10m       # 在多长时间里数重启次数（1s～24h），默认 10m；要和 max 一起写
      # restart: always   # 也可以只写方式
      autostart: true     # 开机自启，默认 true
      autostartDelay: 60s # 开机后等 60 秒再启动（1s～1h），默认不等
      after: [mysqld, redis, docker]   # 开机时先等这些服务启动
```

- 用 Ferry、`systemctl stop` 停止的不会被重启。
- `max`、`within` 防止起不来的程序（配置写错、端口被占）一直被反复拉起：上面的例子是 10 分钟里要重启第 6 次时就停下。次数只在这段时间里算，过了从头算，一天崩一次的程序每次都会被拉起。停下后改好问题，在 Ferry 里点「启动」或重新部署。
- `autostartDelay`：开机后过这么久才启动应用，比如等数据库、注册中心先就绪。只影响开机，部署、重启、意外退出后的重启都不等。
  服务器上用 systemd 定时器做（和服务同名的 `.timer`，`OnBootSec`）：开机自启交给定时器，服务本身不 enable；定时器不是常驻进程，开机时触发一次，几乎不占资源。
  去掉这一项后下次部署删掉定时器，改回服务自己开机自启；服务器告警在开机后的等待时间里（再多留 2 分钟）不报「应用停了」。
- 在 Ferry 里「停止」的应用同时取消开机自启：服务器重启后不会自己起来，服务器告警也不报它停了；「启动」、部署、回滚后恢复（`autostart: false` 的应用一直不开机自启）。
- `after` 只管开机时的先后（`After=`），不会替你启动这些服务。Docker 里的数据库写 `docker`：只等到 Docker 起来，容器里的程序可能还没就绪，应用连不上时靠自动重启再连。
- `max` 同时写成新旧两种 systemd 都认的写法（CentOS 7 的 systemd 219 也有效）。
- 应用卡片上显示「自动重启过 N 次」（这次启动后被自动拉起的次数）、「手动停止」、「开机不自启」；悬停状态看重启方式。

### 不停机发布（zeroDowntime）

普通部署是「停旧版本 → 启动新版本」，中间有几秒到几十秒访问不了。设置 `zeroDowntime` 后改成两个端口轮流用：

```yaml
apps:
  - name: System                     # 经注册中心（Nacos 等）互相调用的服务
    service:
      args: ["--server.port=${port}"]                # 或者靠 Ferry 给的环境变量 SERVER_PORT
      health: {tcp: "${port}"}
      zeroDowntime: {ports: [9201, 19201]}

  - name: Gateway                    # 直接对外的服务：由 Ferry 的 nginx 在前面接住
    service:
      health: {http: "http://127.0.0.1:${port}/actuator/health"}
      zeroDowntime: {ports: [18080, 18081], listen: "0.0.0.0:8080"}
```

部署时：

1. 新版本在空着的那个端口上启动（旧版本照常在运行）。
2. 健康检查通过（经注册中心的服务这时已经注册上了）。
3. 设置了 `listen` 的：前面的 nginx 改为转发到新版本（重新加载，已有的连接照常做完）。
4. 切换后的命令（`hooks.afterSwitch`）。
5. 等 `drain`（默认 30 秒）：还在处理的请求做完，注册中心、调用方的缓存摘掉旧版本。
6. 停旧版本，取消它的开机自启。

切换失败时，Ferry 会先确认旧版本能接流量并检查入口切回结果。若看到「路由待核实」，两个槽位可能同时运行，请先核对入口和服务状态。若看到「版本已切换，记录待修复」，新版本可能已经在服务。请保留 `.ferry/apps/<应用>/slot-pending`，修复报错原因后使用原双槽配置重试。部署、回滚或启停前会先尝试核实并补全记录。状态有冲突时会停止操作，避免误停仍在服务的单元。

回滚（`ferry rollback`）同样先在空闲端口启动目标版本，确认接入后再停止当前版本。

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `ports` | | 两个端口，轮流用 |
| `listen` | | 直接对外的应用：Ferry 的 nginx 监听这个端口（`8080` 或 `0.0.0.0:8080`），转发到运行中的版本。部署时自动装 nginx（和 `static.port` 用的同一个） |
| `drain` | 30s | 新版本接上之后等多久再停旧版本，最多 10m。Spring Cloud LoadBalancer 默认缓存实例列表 35 秒，用它的调大到 40s，或把缓存时间调小 |
| `nginx` | | `listen` 用的 nginx 版本系列，如 `1.30` |

- 配置里的 `${port}` 是这次启动用的端口，`${slot}` 是槽位（`a` 或 `b`）；程序还会拿到环境变量 `SERVER_PORT`、`PORT`（配置的 `env` 里写了的以配置为准）。Spring Boot 会按 `SERVER_PORT` 监听，不用改代码。
- 程序里别的端口（如 Sentinel 的 `csp.sentinel.api.port`）两个版本同时运行时也会冲突：用 `${slot}` 区分，或用会自动换端口的组件。
- 切换时两个版本同时运行一会儿：内存要够两份。
- 两个槽位各有一个单元：`<unit>`（槽位 a）和 `<unit>-b`（槽位 b）；前面的 nginx 是 `<unit>-proxy`。状态、启停、日志都按正在用的那个；只有它开机自启。
- 程序在 `apps/<应用>/slots/a`、`slots/b` 下运行（指向版本目录的链接），`running` 是指向运行中的版本的链接；每个版本的日志在它自己的目录里。
- 已经按普通方式部署过的应用，加上 `zeroDowntime` 后第一次部署就不停机：旧版本在 `<unit>` 里，新版本用槽位 b。去掉 `zeroDowntime` 后下一次部署会停掉两个槽位、换回普通方式（会停机）。
- 重启（`ferry restart`）还是普通重启，会短暂中断；不能回到接管前（`--to legacy`），要先去掉 `zeroDowntime`。

### 后端 HTTPS（https）

Java、原生程序、Python、Node.js、.NET 以及 `docker` / `compose` 的常驻服务都可以配置。Ferry 会在后端就绪后配置 nginx、申请证书，并每天检查是否需要续期。HTTPS 配置和证书独立于应用版本。使用不停机发布时，入口随当前槽位切换。`type: docker` 未写 `https.upstream` 且只映射了一个回环端口时，会自动推断上游地址。

```yaml
apps:
  - name: api
    type: java
    artifact: {path: target/api.jar}
    service:
      health: {http: "http://127.0.0.1:8080/health"}
    https:
      domains: [api.example.com]
```

默认用 HTTP 验证。域名要指向部署服务器，公网需要能访问 80 和 443。80 用于域名验证，其余请求默认跳到 HTTPS。后端可只监听本机地址，让公网流量经 nginx 进入。

| 字段 | 含义 |
| --- | --- |
| `domains` | 证书域名，必填。通配符证书用 DNS 验证或自带证书。 |
| `upstream` | 后端的 HTTP 地址和端口，如 `127.0.0.1:8080`。留空时从健康检查推断。开启 `service.zeroDowntime` 时自动使用当前槽位。 |
| `nginxInstance` | 软件中安装的 nginx 实例名，或 `system:nginx.service`。多个应用可按域名共享实例的 80 和 443。留空时使用 Ferry 自带 nginx。 |
| `dns` | DNS 验证支持 `aliyun`、`dnspod`、`cloudflare`、`huaweicloud` 和 `route53`。密钥填在「设置 → 部署」，也可以用 `ferry dns-key set`。 |
| `port` | 默认 `443`。使用 DNS 验证或自带证书时可以改用其他端口。 |
| `cert`、`key` | 服务器上 PEM 证书链和私钥的绝对路径，两项一起填写。更新文件后重新部署即可重新加载证书。Ferry 会检查到期时间，由你替换证书。 |
| `redirect` | HTTP 验证时默认从 HTTP 跳到 HTTPS。设为 `false` 可保留 HTTP 转发。DNS 验证或自带证书默认只监听 HTTPS，可设为 `true` 开启 80 跳转。 |
| `email`、`ca` | 可选的证书联系邮箱和 ACME 服务。默认 Let's Encrypt，也可用 `letsencrypt-staging` 或 HTTPS 格式的 ACME 目录地址。 |
| `maxBody`、`websocket` | 请求体上限默认 `100m`，WebSocket 转发默认开启。 |

在应用的「运行情况 → HTTPS」里查看域名、证书到期时间和续期状态，也可以点「现在续期」或运行 `ferry https-renew <目标> <应用>`。首次申请失败时可以在状态页和告警里查看原因，自动续期任务会继续尝试。

删除应用的 `https` 并重新部署会移除 Ferry 管理的入口及续期记录。迁移已有的 `static + proxy` 时，先停止原站点以释放域名和端口，再部署配置了 `https` 的后端。换用其他 nginx 实例时可以先去掉 `https` 部署一次，再配置新实例。

### Ferry 提供的运行环境（JDK）

服务器上没有合适的 JDK、或不想依赖服务器上装的版本时，给 java 应用写 `service.runtime: {java: 17}`：

- 部署时 Ferry 检查服务器的 `<ferryDir>/runtimes/java-17` 是否已有；没有就从本机的 JDK 库上传（本机也没有时先下载），agent 校验 sha256、解开（保留可执行位与目录内的符号链接，拒绝越界）、原子改名后把 `java-17` 链接指向它。之后的部署直接复用，同一台服务器上的项目共用。
- 单元文件里用 `<ferryDir>/runtimes/java-17/bin/java`（固定的链接），换补丁版本不影响配置和已有版本的回滚。
- 本机的 JDK 库在数据目录的 `runtimes/`（设置 → 运行环境里可以改位置）。下载源默认 Adoptium（Eclipse Temurin）官方 API，可以改成兼容的 API，或含 `{java}`、`{arch}` 的镜像地址：以 `/` 结尾为目录列表（取其中最新的 `jdk_<arch>_linux` 压缩包，如 `https://mirrors.tuna.tsinghua.edu.cn/Adoptium/{java}/jdk/{arch}/linux/`），否则是压缩包本身。下载后校验 sha256（有的话）并读 JDK 自带的 `release` 文件确认版本与架构。本机不能上网时用「导入压缩包」或 `ferry runtime import`。
- 部署时 jar 需要的 Java 版本高于服务器上的 java（或 runtime 版本）时会在上传前停下；桌面版可以一键「改用 Ferry 提供的 JDK」（改写配置为 `runtime: {java: N}` 后重新部署），命令行用 `ferry runtime use <应用> --java N`。

### 运行日志和程序放在一起

日志写到 `${logs}`（`<running>/logs`，如 `-Dlogging.file.path=${logs}/myapp`）：每个版本有自己的 `logs/`，和程序在同一个目录里。

- 每次切换版本（部署、回滚、部署失败自动回滚、回到接管前）时，服务停下后把正在离开的版本的日志交给 root（只读）并记下这次运行的开始、结束时间与文件列表，版本连同日志一起从 `running/` 改名放回 `versions/<版本>/`；要运行的版本从 `versions/` 改名进 `running/`，从空的 `logs/` 开始。
- 回滚到以前的版本（它再次运行）时，它上一次运行的日志移到部署目录的 `.ferry/apps/<应用>/versions/<版本>/runs/<那次结束的时间>/logs/`，不会被覆盖。
- 部署失败时，失败版本那次启动写下的日志留在它的目录里，便于排查。
- 日志随版本一起清理（`keepReleases`）。同一个版本的启动、停止、重启不切分，仍写在同一个 `logs/` 里。
- 以前的配置把日志写在 `data`（`shared`）下（`sharedDirs: [logs]`、`${shared}/logs/…`）：切换版本时把 `archiveLogs` 里的目录（以及 `data/logs`）移进离开的版本目录，之后同上。0.12.14 及以前压缩成的 `.tar.gz` 仍然能看、能搜。
- 查看：`ferry logs <目标> <应用> --runs` 列出各次运行；`--release <版本> [--run <归档名>]` 看那次运行，加 `--file` 或 `--log <文件>` 看归档里的日志文件，不加则看 journald 在那次运行期间的输出。当前运行的 journald 也只显示从这次运行开始的部分。桌面版的「日志」窗口可以选择运行，「版本/回滚」里每个版本都有入口。
- 应用把日志写在应用目录之外的（如 `-DJM.LOG.PATH=/home/...`）不会和版本放在一起。

### Docker 与 Docker Compose（docker / compose）

Ferry 支持以 systemd 前台托管容器的方式部署单容器应用（`type: docker`）和多容器编排栈（`type: compose`），保留与其他应用一致的版本目录（`running/`、`versions/`、`data/`）、健康检查、失败自动回滚、历史版本回滚、应用密钥、日志归档、后端 HTTPS 与审计记录。目标服务器上全为容器或静态应用时，不需要填写 `runAs`。

**单容器应用（`type: docker`）**：

```yaml
apps:
  - name: api
    type: docker
    docker:
      build: .                            # 本机构建上下文（跨架构自动走 buildx --load）
      # image: ghcr.io/org/api:v1.2.3     # 拉现成镜像，或与 build 配合 transfer: registry 推送
      transfer: save                      # save（有 build 默认，增量层直传）| registry（仅 image 默认）
      ports: ["127.0.0.1:8080:8080"]      # 未写监听 IP 时默认补 127.0.0.1，防止绕过防火墙
      volumes:
        - "${data}:/data"
        - "${running}/config.yaml:/app/config.yaml:ro"
      stopTimeout: 30s
      logMaxSize: 20m
    artifact:
      files:
        - config.yaml
    service:
      env:
        APP_ENV: prod
      secrets: [DB_PASSWORD]
      health: {http: "http://127.0.0.1:8080/health"}
```

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `docker.build` | | 本机 `docker build` 上下文目录（相对 `ferry.yaml`）。跨架构构建（如 ARM 本机打 `linux/amd64` 镜像）自动调用 `docker buildx build --load` |
| `docker.dockerfile` / `target` / `args` / `platform` | | 自定义 Dockerfile、多阶段目标、`--build-arg`（不要放运行时密钥）和目标平台（不写自动跟随服务器架构） |
| `docker.image` | | 现成镜像引用，或 `build` + `transfer: registry` 的推送目标 |
| `docker.transfer` | 有 `build` 为 `save`，仅 `image` 为 `registry` | `save` 按镜像层（diffID）增量直传，通过流式管道 `docker load` 零落盘加载，目标机已存在同镜像时走 0 字节快路径；`registry` 经镜像仓库推送 / 拉取 |
| `docker.pull` | `always` | `transfer: registry` 时的拉取策略：`always` / `missing` / `never` |
| `docker.ports` | | 端口映射 `[ip:]宿主机端口:容器端口[/tcp\|udp]`。未写 IP 时默认补 `127.0.0.1`；开启 `zeroDowntime` 时写 `127.0.0.1:${port}:容器端口` |
| `docker.volumes` | | 挂载卷 `来源:容器路径[:ro\|rw\|z\|Z]`，支持 `${data}`、`${running}`、宿主机绝对路径和命名卷 |
| `docker.network` / `extraHosts` / `user` | | 容器网络（`bridge` / `host` / 自定义网络）、`--add-host`、容器内运行用户 `--user` |
| `docker.entrypoint` / `command` | | 覆盖镜像的 ENTRYPOINT / CMD |
| `docker.stopTimeout` / `logMaxSize` | `30s` / `20m` | `docker stop -t` 优雅停机超时与 `json-file` 日志单文件大小上限（保留 3 份） |
| `docker.run` | | 透传给 `docker run` 的额外参数（禁止 `-d`、`--name`、`--rm`、`--restart`、`-i/-t`、`--env-file` 及 `dev.ferry.*` 保留标签） |

- 每次部署都会按版本打内部锚定标签（`ferry-release/<project>-<app>:<release>`）并记录镜像 ID，避免旧版本镜像被覆盖或误清理；裁剪旧版本时自动移除对应锚定标签。
- 支持 `service.secrets`（通过 systemd `EnvironmentFile` 配合 `docker run -e KEY` 传递，单元文件、进程命令行与 `app-info` 均不泄露密钥明文）、`service.zeroDowntime`、`https`、`job` 与 `hooks`（钩子额外注入 `FERRY_IMAGE` 与 `FERRY_IMAGE_TAG`）。

**多容器编排（`type: compose`）**：

```yaml
apps:
  - name: stack
    type: compose
    compose:
      file: [compose.yaml, compose.prod.yaml]
      project: shop-stack                 # 可选，默认跟随 service.unit
      profiles: [worker]
      transfer: save                      # 含 build: 的子服务默认增量直传；也可设为 registry
      pull: missing                       # 纯 image: 子服务的拉取策略：always | missing | never
      secretsServices: [api, worker]      # 仅向指定子服务注入 service.secrets（不写 = 全部）
      oneShotServices: [migrate]          # 允许以退出码 0 正常退出的初始化服务
      completionServices: [seed]         # 须全部成功退出，运行中不放行
      optionalServices: [debug]          # 不参与就绪判断。三组须互斥，仅检查启用的服务及其副本
    service:
      env:
        TAG: v1
      secrets: [DB_PASSWORD]
      health: {http: "http://127.0.0.1:8080/health"}
```

- Compose 文件按原文打包进每个版本目录，保留 Compose 自身的 `${VAR}` 插值语义；`service.env` 写入 `.ferry-compose.env`（自动转义 `$`），`service.secrets` 写入独立 `.ferry-compose-runtime.env`（不经 Compose 插值、支持 `ferry secrets push` 独立轮换）。
- 为避免回滚和跨版本切换时数据丢失，Compose 文件中的相对路径挂载禁止逃逸项目目录或直接挂载数据目录：持久数据请改用 `${data}/...`、命名卷或宿主机绝对路径；相对路径配置文件需通过 `artifact.files` 随版本分发。
- Ferry 会自动生成 `.ferry-compose.yaml` 覆盖文件，为所有子服务加上 `dev.ferry.*` 托管标签与有界日志配置，并锁定本地构建服务的镜像 ID。
- 部署和状态查询通过 `docker compose config --format json` 获取当前启用的服务和副本数，跳过未启用的 profile、零副本和可选服务。常驻服务必须运行且健康检查不能处于 `starting` 或 `unhealthy`。至少保留一个参与检查的服务。
- 若应用必须等数据库迁移结束，请把迁移服务列入 `completionServices`，并为 `service.health.timeout` 预留足够的迁移时间。`oneShotServices` 仍接受运行中的任务，只有退出时才要求退出码为 0。以上三组名单中的服务不能重名。

### static

新建前端项目推荐先在「连接 → 软件」安装独立 nginx，再选择实例。完整操作见 [软件配置与前端 nginx](software-config.md)。

**使用已安装的 nginx 实例（`static.nginxInstance`）**：

```yaml
static:
  nginxInstance: edge             # 或 ${nginxInstance}，在各目标的 vars 中设置
  port: 80
  domains: [www.example.com]
  spa: true
  proxy: {/api/: "http://127.0.0.1:8080/"}
```

| 字段 | 说明 |
| --- | --- |
| `static.nginxInstance` | 软件中已安装的 nginx 实例名称；`system:nginx.service` 使用现有系统 nginx（需主配置 http 中的站点 include 目录）。不会在部署时安装或上传 nginx，不能同时设置 `static.nginx` 或 `service.unit` |
| `static.domains` | 站点域名；同一端口可配置不同域名。留空时成为该端口的默认站点，一个端口只能有一个默认站点 |

端口、SPA、代理、HTTPS 等设置仍使用下面的字段。部署只发布站点片段，经 nginx 校验后 reload；多个项目可共用实例，项目启停只影响自己的站点。文件在 `running/`，日志在 `data/logs/`。站点片段随版本保存在 `.ferry/apps/<应用>/versions/`，并发布到 `<软件目录>/sites/`；请通过项目配置修改。

以前自带 nginx 的站点（只设置了 `static.port`）加上 `nginxInstance` 后，下次部署会先停掉原来的服务（`<project>-<app>.service`，它占着同一个端口），站点在实例里起来后删掉这个服务；失败时恢复原来的服务。

以下两种方式继续兼容旧配置：

**独立运行环境（只设置 `static.port`，未设置 `static.nginxInstance`）**：站点成为一个 systemd 服务（`<project>-<app>.service`，运行用户同 `runAs`，不是 root），启停、日志、端口、回滚都和后端服务一样。

| 字段 | 说明 |
| --- | --- |
| `static.port` | 端口：`8081`，或 `127.0.0.1:8081` 只让本机访问；低于 1024 的端口自动给单元加 `CAP_NET_BIND_SERVICE` |
| `static.nginx` | nginx 版本系列，如 `1.30`；不写 = 服务器上 Ferry 已装的（没有就装最新稳定版） |
| `static.spa` | 前端路由（history 模式）：找不到的路径返回 `index.html`，默认 `true` |
| `static.proxy` | 接口转发：`路径前缀: 后端地址`，如 `/prod-api/: http://127.0.0.1:8080/`。后端地址带路径（末尾 `/`）时去掉前缀再转发，不带时原样转发。已关闭代理缓冲（SSE、流式输出可用），支持 WebSocket |
| `static.maxBody` | 请求体上限，默认 `100m` |
| `static.server` | 原样加到 server 块里的配置行 |
| `static.health` | 不写时检查 `http://127.0.0.1:<端口>/` 返回 200 |
| `static.https` | 自动申请、续期 HTTPS 证书（Let's Encrypt）。见下文 |
| `service.unit` / `user` / `description` | 可选，同后端服务 |

- nginx 用静态链接的单个程序（[nginx-binaries](https://github.com/jirutka/nginx-binaries)，任何 Linux 发行版都能直接运行），部署时服务器上没有就从本机上传（本机没有就先下载，见设置 → 运行环境，可换内网镜像或手动导入）。装在**部署根目录**下：`<root>/runtimes/nginx-1.30.5-x86_64/nginx`，链接 `nginx` 或 `nginx-1.30` 指向它；与服务器上已有的 nginx、其他项目互不影响。
- 站点文件在 `running/www/`，`access.log`、`error.log` 在 `running/logs/`（和这个版本放在一起，站点访问不到）。生成的 `nginx.conf` 随版本保存在部署目录的 `.ferry/apps/<应用>/versions/<版本>/`，切换、回滚时装到 `.ferry/apps/<应用>/nginx.conf`（配置一起回滚）。pid、临时文件在 `data/run`、`data/tmp`。

#### HTTPS 证书（static.https）

```yaml
static:
  port: 80
  proxy: {/prod-api/: "http://127.0.0.1:8080/"}
  https:
    domains: [www.example.com, example.com]
    email: ops@example.com          # 可以不填
    # dns: aliyun                   # 80 端口外网访问不了（国内没备案的服务器常见）、或要通配符证书时用 DNS 验证
```

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `domains` | | 证书里的域名；通配符（`*.example.com`）只能用 DNS 验证 |
| `email` | | 联系邮箱，证书服务发到期提醒 |
| `port` | 443 | https 端口 |
| `dns` | | `aliyun`（阿里云 DNS）、`dnspod`（腾讯云 DNSPod）、`cloudflare`、`huaweicloud`（华为云 DNS）、`route53`（AWS Route 53）：用 DNS 验证。不写 = HTTP 验证 |
| `redirect` | true | http 访问跳到 https |
| `ca` | letsencrypt | `letsencrypt-staging` 是测试用的（证书浏览器不认，没有次数限制），也可以写 ACME 目录地址 |

- 证书由**服务器上的 Ferry** 申请：站点第一次起来时先用一张自签名的临时证书（nginx 才能启动），站点起来之后申请正式证书、换上、重新加载 nginx（不中断访问）。
- 服务器上装一个每天运行的定时器 `ferry-acme.timer`：30 天内到期的证书自动续期（这台电脑不用开着）。`/usr/local/lib/ferry/ferry-acme acme-renew` 手动检查，加 `--force` 马上重新申请。
- **HTTP 验证**：域名要已经解析到这台服务器，外网能访问它的 80 端口（`static.port` 要是 80）；不用任何密钥。
- **DNS 验证**：在域名的 DNS 里临时加一条 TXT 记录 `_acme-challenge.<域名>`，验证完删掉。要 DNS 服务商的 API 密钥：在桌面版「设置 → 部署 → HTTPS 证书的 DNS 密钥」里填，或 `ferry dns-key set aliyun --id <AccessKey ID>`；CI 里用环境变量 `FERRY_DNS_ALIYUN_ID` / `FERRY_DNS_ALIYUN_SECRET`、`FERRY_DNS_DNSPOD_ID` / `FERRY_DNS_DNSPOD_SECRET`、`FERRY_DNS_CLOUDFLARE_TOKEN`、`FERRY_DNS_HUAWEICLOUD_ID` / `FERRY_DNS_HUAWEICLOUD_SECRET`、`FERRY_DNS_ROUTE53_ID` / `FERRY_DNS_ROUTE53_SECRET`。部署时带到服务器上存一份（`.ferry/acme/dns-<服务商>.json`，只有 root 能读），续期时用。只给改 DNS 记录的权限（阿里云 AliyunDNSFullAccess、腾讯云 QcloudDNSPodFullAccess、Cloudflare Zone · DNS · Edit、华为云 DNS FullAccess、AWS Route 53 ChangeResourceRecordSets）。
- 申请失败不影响部署：网站照常能用 http 访问，https 先用临时证书（浏览器提示不安全），任务里写明原因；服务器每天会再试。
- 证书在 `.ferry/apps/<应用>/tls/`（归 root、组为运行用户的组，私钥 640），不随版本走，回滚不影响它。Let's Encrypt 对同一组域名每周最多签发 5 次，调试时先用 `ca: letsencrypt-staging`。

**只放文件，由服务器上已有的 nginx 提供（不设置 `static.port`）**：

| 字段 | 说明 |
| --- | --- |
| `static.link` | 额外维护的符号链接，指向 `<appDir>/running`（例如 nginx 的 root）。该路径已存在且不是链接时报错。只放文件的静态站点没有服务可停，切换时用一次原子交换，访问不会中断 |
| `static.reload` | 切换后执行（`sh -c`），失败则切回上一版本并再执行一次 |
| `static.siteDir` | 服务器上已有站点的网站目录（服务器上的路径）：每次部署、回滚把那一版的文件换进去，不改 nginx 的配置、不重启它。不能和 `static.port`、`static.link` 一起用 |
| `static.health` | 可选，切换后检查 |

**只换已有站点的文件（`static.siteDir`）**：服务器上原来就有 nginx / OpenResty 在运行这个站点（1Panel、宝塔、手动启动的，Docker 容器里的也行）时用。

```yaml
static:
  siteDir: /opt/1panel/apps/openresty/openresty/www/sites/web/index   # 容器里的 /www/sites/web/index 挂载到这里
  health: {http: "http://127.0.0.1:8000/"}                            # 可选：部署后检查首页能打开
```

- 文件一个一个放（先写临时文件再改名），网页（`*.html`）最后放，放好后删掉这一版没有的；目录本身不换（容器挂载的目录照常有效），新文件的属主和目录一样。最上层的 `.well-known`、`.user.ini`、`.htaccess` 和 `artifact.keep` 里的不动。
- 第一次部署前，目录里原来的文件整个复制到 `<appDir>/site-before-ferry/`：第一次部署失败时自动换回去，以后也能在「版本」里「回到接管前的网站文件」。
- 不想改应用配置时，用「更多 → 切换运行环境」选「已有站点」：只写 `targets.<服务器>.appRuntimes.<应用>.siteDir`（和那个站点的端口，用来检查首页）。部署审阅里端口被已有的 nginx / OpenResty 占着时，也会直接给出「改成只换这个站点的文件」。

静态目录打成 tar.gz 上传，服务器解压时拒绝绝对路径、`..`、链接和设备文件。版本目录对所有用户可读（nginx 通常不是运行用户）。

## 部署到多台（rollout）

`ferry deploy a,b,c`（或桌面版部署对话框里勾几台）时：先全部预检、确认一次，构建一次，同时上传到各台，最后再切换。切换默认一台一台来，一台失败就停下，后面的不部署（已上传的文件删掉），前面已经切换好的保持新版本。

`rollout` 改切换的方式：

```yaml
rollout:
  batch: 2            # 一次同时切换几台（同一批同时切换，一批做完再做下一批），默认 1
  canary: 1           # 先切换几台，成功后暂停，确认了再部署其余的；默认 0（不暂停）
  observe: 2m         # 先切换的那几台上线后观察多久：这期间应用一直要在运行、健康检查一直要通过，默认不观察
  onFailure: rollback # 有一台失败时：stop 停下（默认）；rollback 再把这次已经切换的回滚到部署前的版本
```

| 字段 | 说明 |
| --- | --- |
| `batch` | 1～50。台数多、每台启动慢（Java 常要几十秒）时，同时切换省时间：4 台、`batch: 2` 用的时间约等于 2 台。同时切换的几台，输出里应用名后面带服务器名（`api@b`） |
| `canary` | 0～50。按选中顺序取前几台。设为 0 或不小于目标总数时没有独立灰度批次。灰度正常时，桌面版和交互终端会询问是否继续，命令行加 `--yes` 可自动继续 |
| `observe` | 0～1h，与 `canary` 一起使用。观察期间约每 10 秒核实一次本批版本、运行状态和已配置的健康检查。0 表示跳过观察，仍按灰度规则确认 |
| `onFailure` | `stop` 停止后续批次，保留已成功切换的版本。`rollback` 还会尝试把本次成功切换的应用恢复到各自的前序版本。`continue` 在普通节点失败后继续，最终仍报告失败。灰度异常时必须另行确认才能继续，非交互模式和仅有 `--yes` 时停止。明确选择停止后不会继续 |
| `drain` | 单机和多机均生效。`host` 留空时在当前切换的目标机上执行，非空时必须是 `targets` 中的目标名。`local` 也按目标名解析。至少配置 `before`、`after` 之一。单条命令 `timeout` 默认 1 分钟，范围 1 秒到 30 分钟 |

**摘流与恢复**　执行 `before` 后等待 `wait` 排空连接，默认 0 秒，最多 10 分钟。仅配置 `after` 时不等待。Ferry 核实版本、运行状态和健康检查后才执行 `after`。切换结果未知、首发失败、回滚未确认或健康检查失败时，已摘流的目标保持摘流。排空等待被取消时，Ferry 在独立的超时限制内核对原版本并尝试恢复流量。省略 `after` 时需自行恢复流量。

**多机回滚**　启用 `rollback` 时，读取部署前版本失败会阻止构建。实际回滚以 agent 在部署锁内记录的前序版本为准。首次部署没有旧版本、另一任务已切换版本、摘流失败或旧版本无法确认时，Ferry 会列出需人工处理的项目。只有所有待恢复应用和配置的流量操作都成功，才会标记整台已回滚。

**临时调整**　命令行可用 `ferry deploy a,b,c --batch 2 --canary 1 --observe 20s --on-failure rollback`。桌面审阅页只覆盖手动改动的字段，未改动的字段按项目配置和部署设置取值。只部署一台时不分批、不做灰度，仍执行配置的流量管理操作。

编程软件经 MCP 也能一次部署到几台（`deploy` 的 `targets`，和切换方式），同样要在 Ferry 里确认；先发的上线后也是在 Ferry 里弹窗问你。

## 定时任务（job）

每天跑的报表、清理脚本、数据同步这类「到点运行一次就结束」的程序，写成一个应用、加上 `job`：照常构建、部署、回滚、看日志，只是不常驻——到点由 systemd 定时器启动，运行完就结束。java、binary、python、node、dotnet 都可以。

```yaml
apps:
  - name: report
    type: java
    artifact: {path: report/target/report.jar}
    service:
      args: [--date=yesterday]
      envFile: /etc/shop/report.env
    job:
      schedule: "*-*-* 02:30:00"     # 什么时候运行，可以写几个：[daily, "Mon..Fri 12:00"]
      timeout: 1h                    # 一次最长运行多久，超过就停掉（算失败），默认 6h
      catchUp: true                  # 关机、停着时错过的那次，开机后补跑一次（默认）
      runOnDeploy: false             # 部署、回滚后马上运行一次，成功才算部署成功（数据迁移这类）
```

| 字段 | 说明 |
| --- | --- |
| `job.schedule` | `daily`（每天 0 点）、`hourly`、`weekly`、`minutely`，或 systemd 的 OnCalendar：`*-*-* 02:30:00`（每天 2:30）、`Mon..Fri 09:00`（工作日 9 点）、`*:0/15`（每 15 分钟）、`*-*-01 03:00`（每月 1 号 3 点） |
| `job.timeout` | 一次最长运行多久，1s～168h，默认 6h |
| `job.catchUp` | 错过的补跑一次，默认 true |
| `job.runOnDeploy` | 部署、回滚后马上运行一次，失败就回滚这次部署 |

- 服务器上：服务单元 `<项目>-<应用>.service` 是 `Type=oneshot`、不开机自启；定时器 `<项目>-<应用>-schedule.timer`（`systemctl list-timers` 能看到）。服务单元和定时器都**随版本保存**：回滚后用那个版本的程序和时间表。
- 不能和 `service.health`、`restart`、`autostart`、`autostartDelay`、`zeroDowntime` 一起写（运行完就退出，没有接口可查；成功与否看退出码，0 是成功）。
- **现在运行**：桌面版应用卡片「更多 → 现在运行」，或 `ferry run-job <目标> <应用>`：马上运行一次，输出实时显示，等它结束；不影响定时器，到点照样运行。
- **停止 / 启动**：在 Ferry 里「停止」= 关掉定时器（到点不再运行，正在运行的这次也停掉），「启动」= 打开。部署后定时器总是打开的。
- 应用卡片上显示下次运行的时间和上次运行的结果；「日志」里能看每次运行的输出。
- 开着服务器告警时：上次运行失败（退出码不是 0、超时、被杀）、定时器被关了（不是在 Ferry 里停的）会告警，下次成功后发恢复通知。

## 数据备份（backups）

备份数据库、应用的数据目录，或用自己写的命令备份。**写在配置里不会自动开始**：在桌面版的「数据备份」里打开（或 `ferry backup <目标> on`）后，服务器上按时备份；随时可以关掉，关掉后已有的备份文件留着。关着的时候「现在备份」、恢复、下载照样能用。

```yaml
backups:
  - name: db
    mysql: {database: shop}          # 数据库在 Docker 容器里（如 1Panel 装的）：加 container: 1Panel-mysql-xxxx
    envFile: /etc/shop/db.env        # 服务器上的文件，写 MYSQL_PWD=…（PostgreSQL 写 PGPASSWORD=…）
    schedule: daily                  # daily（每天 3 点，默认）| hourly | weekly | systemd 的 OnCalendar，如 "*-*-* 02:30:00"
    keep: 7                          # 保留最近几份，默认 7
    beforeDeploy: true               # 部署前先备份一次（失败就不部署）
    upload:                          # 每次定时、手动备份完，再加密传一份到对象存储（可以不写）
      s3:
        endpoint: https://oss-cn-hangzhou.aliyuncs.com   # 腾讯云 COS：https://cos.ap-guangzhou.myqcloud.com；MinIO：http://10.0.0.5:9000
        bucket: shop-backups         # 先在对象存储的控制台建好
      keep: 30                       # 那边留几份，默认和 keep 一样
  - name: pg
    postgres: {database: app, user: app, host: 127.0.0.1, port: 5432}
    envFile: /etc/app/pg.env
  - name: uploads
    paths: [/opt/shop/apps/api/data/uploads]   # 目录、文件：打成 tar.gz，保留属主、权限、链接
  - name: redis
    command: redis-cli --rdb -       # 输出就是备份内容的命令（以 root 执行）
    restore: "cat > /var/lib/redis/dump.rdb && systemctl restart redis"   # 恢复：备份的内容从标准输入进来
    targets: [prod]                  # 只在这些目标上；不写 = 全部
```

| 字段 | 说明 |
| --- | --- |
| `name` | 名字：小写字母、数字、横线 |
| `mysql` / `postgres` | `database`（必填，`*` 为全部库）、`host`（默认 127.0.0.1）、`port`（3306 / 5432）、`user`（root / postgres）、`container`（在这个 Docker 容器里执行 mysqldump / pg_dump；不写 host 时在容器里连本机，没写密码时用容器自己的 `MYSQL_ROOT_PASSWORD` / `POSTGRES_PASSWORD`）、`bin`（mysqldump / pg_dump 所在的目录，不在 PATH 里时写）；MySQL 自动探测并安全处理 GTID |
| `redis` | Redis 原生备份：`host`（默认 127.0.0.1）、`port`（6379）、`container`、`dataDir`（宿主机恢复目标目录）、`bin`；密码放在 `envFile` 的 `REDISCLI_AUTH` |
| `mongodb` | MongoDB 原生备份（`mongodump` / `mongorestore`）：`database`（`*` 为全部库）、`host`（127.0.0.1）、`port`（27017）、`user`、`authSource`（默认 `admin`）、`container`、`bin`；密码放在 `envFile` 的 `MONGO_PASSWORD`（或完整连接串 `MONGO_URI`） |
| `sqlite` | SQLite 原生备份：`path`（服务器上的绝对路径）；优先用 `sqlite3 .backup` 在线一致性备份，恢复时原子替换并清理 `-wal`/`-shm` |
| `paths` | 要打包的目录、文件（服务器上的绝对路径，可以用 `${变量}`） |
| `command` / `restore` | 自己写的备份命令（输出就是备份内容）和恢复命令（备份内容从标准输入进来） |
| `envFile` | 执行时读的环境变量文件（服务器上），数据库密码放这里，不写进 ferry.yaml |
| `schedule` | 什么时候备份 |
| `keep` | 本地最近保留的普通副本数。待补传副本单独保留，实际文件数可能超过该值 |
| `beforeDeploy` | 部署前备份一次；失败就不部署 |
| `targets` | 只在这些目标上 |
| `upload` | 传到异地（见下面，支持 `age` X25519 公钥防勒索加密、`appendOnly` 只追加模式与失败自动重试队列） |

- 文件保存在服务器的 `<root>/backups/<名字>/`，默认只允许 root 读取。新文件名在日期和秒级时间后附加唯一编号，同一秒内可以备份多次。已有的旧名称仍可列出、取回、下载和恢复。每项使用独立的 systemd 定时器，电脑关机后服务器仍然按计划备份。MySQL 和 PostgreSQL 分别使用 `mysqldump --single-transaction` 和 `pg_dump --clean`，归档使用 gzip 压缩。
- **校验**　运行 `ferry backup <目标> verify` 或点击「全部校验」。有摘要时逐份比较 SHA-256 并读完整个 gzip。缺少原摘要时只能确认可读性。摘要不符、元数据损坏或 gzip 损坏时显示失败。桌面端「只看异常和缺摘要」可筛出需要处理的文件。新备份写入摘要失败会报错，已写出的归档保留。
- **恢复**　选择文件或运行 `ferry backup <目标> restore <名字> <文件>`。先停止相关应用写入，核对目标和文件。Ferry 校验源文件后会创建带 `pre-restore` 的当前数据快照。快照失败时默认停止。桌面端的强制恢复确认绑定本次失败的目标、配置、文件和内容摘要。取消、切换文件或刷新后需要重新操作。生产目标上的删除、恢复和强制恢复都要输入服务器名称确认。
- **多目录恢复**　Ferry 检查归档清单和各分区空间，在每个目标旁暂存全部新内容，保留旧目录直到整批提交。切换中失败时按逆序退回。进程中断时，`<root>/.ferry/backup/restore-paths.json` 记录进度。下次取得备份锁时会先回退未提交的更改，已提交的批次只清理暂存文件。若自动处理失败，请保持相关应用停写，保留记录和暂存目录并核对磁盘状态。多个目录依次切换，业务进程在此期间可能看到不同时间点的数据。
- **下载到本机**　点击「下载」或运行 `ferry backup <目标> download <名字> <文件> [本机目录]`。Ferry 在传输中核对大小和已有的 SHA-256，不匹配时不发布下载文件。
- 定时备份失败了：开着服务器告警（`ferry monitor`）时会发告警，恢复后发恢复通知；「数据备份」里也能看到每项上次的结果。
- 改了配置里的 backups：重新打开一次，或部署一次（开着的话部署时会同步到服务器）。

### 传到异地（upload）

**补传与空间**　上传前先持久化队列。上传失败的归档保留在服务器上，不参与普通轮换。下次定时上传成功后自动补传，也可运行 `ferry backup <目标> retry-upload [名字]`。队列损坏时暂停自动轮换。停用上传、删除配置或手动删除未送达的本地文件都不会消除未送达记录。

**更换存储或收件人**　先用 `ferry backup <目标> status` 查看旧归档涉及的策略变化。仅轮换访问凭据可直接重试。目的地或加密策略变化时，未确认的旧归档会继续留在队列中。桌面版「数据备份」和命令行均提供以下操作。

- 确认允许迁移后，执行 `ferry backup <目标> retry-upload [名字] --retry-policy <策略令牌>`，按当前策略发送相应的待补传归档。
- 确定不再补传某一份时，执行 `ferry backup <目标> keep-local <名字> <文件> --confirm-local <文件令牌>`。此操作只移出这份队列记录，不上传、不删除文件，也不计为异地成功。**现有文件恢复正常轮换，将来可能被删除。** 如果状态显示本地文件缺失，放弃前应先确认是否还有可恢复的副本。

两种令牌各自从最新状态获取，不能混用。令牌失效时请刷新状态，重新核对文件和策略。取消操作会保留原队列。

「数据备份」和 `ferry backup <目标> status` 显示最近送达时间、积压数量、最早积压时间、占用空间及缺失文件。分区使用率达到 90% 或剩余空间不足以容纳一份平均大小的积压副本时会提示。长时间离线时请及时补传或扩容。已缺失的文件需要先找回原副本，避免把错误内容补传到原对象名。

备份和数据放在同一台服务器上，服务器磁盘坏了、被误删、被勒索软件加密、云主机欠费释放时会一起没。写上 `upload` 后，每次**定时、手动**备份成功，Ferry 再把这一份**加密**后传到 S3 兼容的对象存储（阿里云 OSS、腾讯云 COS、七牛、MinIO、AWS S3……），并删掉那边多出来的旧备份。部署前、恢复前自动做的那份不传（不拖慢部署、恢复）。

| 字段 | 说明 |
| --- | --- |
| `s3.endpoint` | 对象存储的地址：`https://oss-cn-hangzhou.aliyuncs.com`、`https://cos.ap-guangzhou.myqcloud.com`、`http://10.0.0.5:9000` |
| `s3.bucket` | 桶（先在控制台建好） |
| `s3.region` | 签名用的区域；不写时按地址猜（OSS、COS、AWS 能猜出来），猜不到用 `us-east-1` |
| `s3.prefix` | 放在桶里的哪个目录，默认 `ferry/<项目>/<目标>/` |
| `s3.pathStyle` | 用 `http://地址/桶/文件` 的形式（MinIO 常用）；地址是 IP 或带端口时自动用 |
| `encrypt` | 上传前加密，默认 `true` |
| `publicKey` / `recipients` | 一个或多个 `age1…` X25519 公钥。取回时在本机解密，私钥不发往目标服务器 |
| `appendOnly` | 默认 `false`。开启后 Ferry 不主动轮换远端历史备份。删除和覆盖保护依赖存储端权限、版本控制和对象锁，Ferry 未核验这些设置 |
| `keep` | 那边留几份，默认和 `keep` 一样（`appendOnly: true` 时跳过删除） |

公钥模式下，取回前在运行 Ferry 的电脑上设置 `FERRY_BACKUP_AGE_IDENTITY`，值为单行 age 私钥。兼容显式设置的 `FERRY_AGE_IDENTITY`，不自动读取团队凭据库。请使用备份专用身份，不要把私钥写入服务器的 `envFile`。本机临时目录需要容纳一份密文，传输期间请保持连接。目标服务器会收到解密后的 gzip 文件。

服务器的 `envFile` 保存对象存储访问密钥。只有使用口令加密时才需要填写下面的密码。该文件应仅允许 root 读取。

```
S3_ACCESS_KEY_ID=…            # 也认 AWS_ACCESS_KEY_ID
S3_SECRET_ACCESS_KEY=…        # 也认 AWS_SECRET_ACCESS_KEY
FERRY_BACKUP_PASSWORD=…       # 仅口令加密需要。请另行安全保存
```

- 那边的文件是 `<prefix><名字>/<名字>-20261112-030000.sql.gz.age`。加密用的是 [age](https://age-encryption.org) 格式（密码方式），没有 Ferry 也能解开：`age -d -o db.sql.gz db-20261112-030000.sql.gz.age`，输入密码。
- 建议给 Ferry 用一个只能读写这个桶的子账号（阿里云 RAM、腾讯云 CAM）的密钥，不要用主账号的。
- 地址、密钥或网络有问题导致上传失败时，本地备份仍然保留。「数据备份」显示当次上传异常和当前积压。开着服务器告警时会发告警。
- **取回**：新服务器上配好同样的 ferry.yaml 和 envFile，在「数据备份 → 异地的备份」里点「列出」，选一份「取回服务器」（下载、解密、检查是完整的 gzip），然后在「备份文件」里恢复。命令行：

```
ferry backup <目标> remote <名字>          列出异地的备份
ferry backup <目标> fetch <名字> <文件>    取回服务器（之后用 restore 恢复）
```

```
ferry backup <目标>                      查看：开没开、各项上次的结果、有几份
ferry backup <目标> on | off             打开 / 关闭
ferry backup <目标> run [名字] [--require-upload]   现在备份（--require-upload：任一项未送达异地即返回非零退出码）
ferry backup <目标> list [名字]          列出备份文件
ferry backup <目标> verify [名字 [文件]]  校验本地归档和已有摘要
ferry backup <目标> retry-upload [名字] [--retry-policy <策略令牌>]   补传尚未送达的副本
ferry backup <目标> keep-local <名字> <文件> --confirm-local <文件令牌>   放弃这份文件的补传
ferry backup <目标> restore <名字> <文件> [--force]   恢复（--force：恢复前备份现在的数据失败了也恢复）
ferry backup <目标> delete <名字> <文件>
ferry backup <目标> download <名字> <文件> [本机目录]
ferry backup <目标> remote <名字>                 列出传到异地的备份
ferry backup <目标> fetch <名字> <文件>           把异地的一份取回服务器
```

## 服务器告警（ferry monitor）

服务器上的 Ferry 每隔几分钟检查一次。问题出现和恢复时，会向「设置 → 通知」中选定的渠道发送消息，支持企业微信、钉钉、飞书、Slack、Telegram、SMTP 邮件和自定义接口。每条事件仅重试未送达的渠道，待发状态保存在服务器的 `monitor/state.json` 中。静默期间继续检查，暂停外发和重试。静默期间新增且仍未恢复的问题会在解除静默后通知。重试间隔、过期和静默规则见[监控与备份指南](guides/monitor-backup.md)。

检查范围包括应用停止、启动失败反复重启、健康检查失败、部署之外的重启，以及 Ferry 安装的软件停止或频繁重启（在 Ferry 里主动停止的除外）。还会检查内存不足、负载过高、OOM、各真实挂载分区的磁盘空间与 inode 使用率、HTTPS 证书即将到期或仍使用临时证书、防火墙关闭、新开放的端口、数据备份失败和异地补传积压。可在桌面版「服务器告警」中打开或关闭，也可使用以下命令。

```
ferry monitor <目标> on [--notify ID,…] [--interval 5] [--disk 90] [--inode 90] [--cert-days 14] [--mem 90] [--load 2] [--ping URL]
ferry monitor <目标> [status | off | check | test | metrics [--range 24h|7d] | silence <时长> [--reason 原因] | unsilence]
```

- **健康检查**：应用的 `service.health`（HTTP / TCP）平时也探：进程在、接口不通（线程池满、Full GC、连不上数据库……）时告警。每轮探 3 次（隔 5 秒），都不通才算。部署成功时服务器上记下这个应用当前用的单元和健康检查（不停机发布时是运行中的槽位）；还没用新版 Ferry 部署过的应用，用打开告警时传过去的。
- **资源与历史曲线**：**内存**（`--mem`，默认 90）按可用内存（MemAvailable）算使用率并附占内存最多的 3 个进程；**负载**（`--load`，默认 2）按 15 分钟平均负载相对 CPU 核数的倍数判断；**磁盘与 inode**（`--disk` / `--inode`，默认 90）覆盖全部真实挂载分区；**OOM** 检查 `journalctl -k` 里的内核杀进程记录。每次检查同时写入轻量本地采样（保留 7 天），可在桌面端「服务器信息」查看 24h / 7d 曲线或运行 `ferry monitor <目标> metrics`。
- **心跳**（`--ping URL`）：服务器整台宕机、断网、定时器跑不起来时，它自己发不出告警。在 [Healthchecks.io](https://healthchecks.io) 或 Uptime Kuma（Push 类型的监控）建一个检查，把它给的地址填上：每次检查完访问一下这个地址，那边超过周期没收到就由那边告警（那边的周期设得比检查间隔长一些，如间隔 5 分钟设 10 分钟）。访问失败时「服务器告警」里显示原因。

## 团队协作

- **你的名字**：桌面版「设置 → 部署 → 你的名字」（如 张三）。部署记录的操作人、部署通知里显示「张三（zhangsan@PC）」；CI 里自动用 GitHub / GitLab 触发的人（`github:zhangsan`），或环境变量 `FERRY_ACTOR`。
- **谁正在部署**：部署、回滚、启停时服务器上记下是谁在做；别人这时打开这个项目会看到「张三（zhangsan@PC）正在部署 api（3 分钟前开始）」，这时再部署会等对方做完（命令行里说明在等谁）。
- **部署记录在服务器上**：「部署历史」读的是服务器上的记录，团队里每个人的部署、回滚、启停都在，可以按人、应用、操作筛。
- **部署名单**：目标写 `deployers: [张三, 李四]` 后只有他们能部署、回滚、启停这台服务器（生产服务器常用）。这是防止误操作的简单名单，不是权限控制：能登录服务器的人都能绕过。
