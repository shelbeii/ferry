# 7. 部署 Docker / Compose 应用

> 本计划在 2026-11 深度评审后修订：结合 Ferry 当前代码库（0.19.x，已完成应用密钥、团队共享密钥、后端 HTTPS、多台分批发布、定时任务、MCP / AI 助手、端口防绕过等能力）与 Docker / OCI / systemd 真实运行机制，修正了原方案在增量层传输、journald 日志归属、密钥格式与权限、单元生命周期、端口冲突/软件页误报、Compose 守护模型等方面的设计缺陷，并补齐协议、安全、桌面版与测试方案。

## 现状

- 应用类型只有 `java | binary | static | python | node | dotnet`（`internal/config/config.go`、`internal/proto/proto.go`），且 `config/load.go` 强制所有应用填写 `artifact.path`、所有非 `static` 应用必须有非 `root` 的运行用户（`agent.go` `validateApp`）。
- Docker 在 Ferry 里仅用于：
  - 识别服务器上已有容器软件（`internal/agent/software.go` 的 `dockerFetch` / `docker` / `dockerLocations`，目前会列出全部容器）；
  - 端口页识别容器映射端口及 `DOCKER-USER` 拦截（`internal/agent/firewall.go`、`internal/agent/dockerguard.go`）；
  - 已有容器的启停与日志查看（`swunit`）。不能作为 Ferry 应用构建和部署。
- 现有部署流水线与能力（必须最大限度复用，而不是另起炉灶）：
  - `engine`：连接与预检（`preflight`）→ 改动对比（`changes` / `unitDiff` / `portcheck`）→ 用户确认 → 本机构建（`build.Runner`，含日志、锁、取消、敏感环境变量剥离）→ 产物检查 → 并发上传（`uploadAll`，切片断点续传）→ 分批/金丝雀切换（`rollout`）→ 通知；
  - `agent`：独立上传目录（`prepare` / `uploadcache.go`）→ 校验与放置（`verifyStage` / `placeRelease`）→ 钩子（`beforeSwitch` / `afterSwitch`）→ 切换与回滚（`switchService` / `zdSwitch` / `rollbackService`）→ 就绪与诊断（`waitReady` / `diag`）→ 后端 HTTPS 代理与证书自动续期（`backendhttps.go` / `acme.go`）→ 应用密钥与轮换（`appsecrets.go` / `secretset`）→ 定时任务（`job.go`）→ 监控告警（`monitor.go` / `monitorhealth.go`）→ 日志查看（`logtail.go` / `logs.go`）→ 版本清理（`pruneReleases`）。

## 目标与范围

分两期实施：

- **第一期 `type: docker`**：单个容器应用由 systemd 前台托管运行。支持：
  - 本地 `Dockerfile` 构建并**无需镜像仓库**按层增量传输到服务器（兼容 Docker 19.03～28+ 与 OCI / 传统 tar 格式）；
  - 或推/拉用户已有镜像仓库（`transfer: registry`），纯拉取现成镜像时**本机无需安装 Docker**；
  - 完整融入 Ferry 的版本管理、健康检查、失败自动回滚、日志页、错误行统计、监控告警、应用密钥（含「只更新密钥并重启」）、后端 HTTPS、不停机发布（双槽位）、定时任务（`job`）、部署钩子与多台分批发布。
- **第二期 `type: compose`**：一个 Docker Compose 栈（多服务）作为一个应用部署。上传 Compose 文件（与附带配置文件）及本地构建服务的镜像（复用第一期按层增量传输），生成不可变覆盖文件 `.ferry-compose.yaml` 锁定各服务镜像 ID 并打上 Ferry 管理标签，由 systemd 托管；支持按服务状态判断就绪、监控、密钥注入与版本回滚。

**不做**：
- Kubernetes、Docker Swarm 编排；
- 帮用户搭建或管理私有镜像仓库（用户可自行 `docker login` 后使用 `transfer: registry`）；
- 在目标服务器上远程执行 `docker build`（构建始终在本机或 CI 完成，保持 Ferry「本机构建、服务器只跑产物」的安全与资源边界）。

---

## 配置设计

### 第一期：`type: docker`

```yaml
apps:
  - name: api
    type: docker
    # build: frontend-assets        # 可选：若镜像构建前需先执行普通本机构建（如 mvn/npm），可共存，先跑 app.build 再跑 docker build
    # artifact:
    #   files:                      # 可选：随版本上传配置文件到 ${running}/，供下方 volumes 只读挂载并随版本回滚
    #     - from: deploy/${target}/app.yaml
    #       to: config/app.yaml
    docker:
      build: .                      # 本机 docker build 的上下文目录（相对 ferry.yaml）；与 image 至少填其一
      dockerfile: Dockerfile        # 相对 build 目录（或 ferry.yaml），默认 Dockerfile
      target: prod                  # 可选：多阶段构建的 --target
      args: { APP_ENV: prod }       # 可选：--build-arg（不要放运行时密钥）
      platform: linux/amd64         # 可选：不写 = 按目标服务器架构（linux/<s.arch>）
      image: registry.example.com/team/api:${release} # 现成镜像；或 build + transfer: registry 时要推送的目标仓库名
      transfer: save                # save | registry；默认规则：有 build 时默认 save，仅写 image 时默认 registry
      pull: always                  # transfer: registry 或本机拉取 image 时的策略：always（默认）| missing | never
      ports:                        # -p；不写监听 IP（如 "8080:8080"）时 Ferry 默认补 127.0.0.1，防绕过防火墙
        - "127.0.0.1:8080:8080"     # 对外需显式写 "0.0.0.0:8080:8080"（预检提示），或配合应用级 https
      volumes:                      # -v；允许 ${data}[/子路径]、${running}[/子路径]、绝对路径或命名卷，支持 :ro/:rw/:z/:Z
        - "${data}/uploads:/app/uploads"
        - "${running}/config/app.yaml:/app/config.yaml:ro"
      network: ""                   # 可选：--network（bridge | host | 已有自定义网络名，如 1panel-network）
      extraHosts:                   # 可选：--add-host，如 ["host.docker.internal:host-gateway"]
        - "host.docker.internal:host-gateway"
      user: ""                      # 可选：容器内运行用户（--user，如 "1000:1000"）；不写按镜像默认 USER
      entrypoint: []                # 可选：覆盖 --entrypoint
      command: []                   # 可选：覆盖容器 CMD 参数（放在镜像 ID 之后）
      stopTimeout: 30s              # 可选：docker stop 优雅等待时长（默认 30s，单元 TimeoutStopSec 自动取其 +15s）
      logMaxSize: 20m               # 可选：json-file 驱动单文件上限（默认 20m，配合 max-file=3 防止撑满磁盘）
      run: [--memory=1g, --cpus=1]  # 可选：透传给 docker run 的额外安全参数（禁止冲突项）
    service:
      env: { SPRING_PROFILES_ACTIVE: prod }
      envFile: /etc/api/api.env     # 传给 docker run --env-file（Docker 格式，不支持 - 前缀，预检检查存在）
      secrets: [DB_PASSWORD, JWT_SECRET]
      health: { http: "http://127.0.0.1:8080/health" }
      # zeroDowntime:
      #   ports: [9201, 19201]      # 开启时 docker.ports 须写 "127.0.0.1:${port}:8080"（host 网络除外）
      #   listen: "127.0.0.1:8080"
    # https:                        # 现有后端 HTTPS 直接复用
    #   domains: [api.example.com]
    # job:                          # 现有定时任务直接复用（到点 docker run 一次即退出）
    #   schedule: daily
```

### 第二期：`type: compose`

```yaml
apps:
  - name: stack
    type: compose
    # artifact:
    #   files:                      # 随版本上传 compose 引用的只读配置文件（如 nginx.conf）
    #     - from: deploy/nginx.conf
    #       to: nginx.conf
    compose:
      file: compose.yaml            # 或列表 [compose.yaml, compose.prod.yaml]，相对 ferry.yaml
      project: ""                   # 可选：docker compose -p 项目名，默认跟随 service.unit 去 .service 后缀
      profiles: []                  # 可选：--profile
      transfer: save                # 本地含 build: 的服务镜像传输方式：save（默认）| registry
      pull: missing                 # 纯 image: 服务在服务器上的拉取策略：always | missing（默认）| never
      stopTimeout: 30s              # 可选：docker compose down --timeout（默认 30s）
      secretsServices: []           # 可选：把 service.secrets 通过 env_file 注入哪些服务；空 = 全部服务（同时提供 --env-file 供 ${VAR} 插值）
      oneShotServices: []           # 可选：允许正常退出（exit 0）的一次性初始化服务名（如 migrate）
    service:
      secrets: [DB_PASSWORD, REDIS_PASSWORD]
      health: { http: "http://127.0.0.1:8080/health" }
    # https:
    #   domains: [app.example.com]
    #   upstream: 127.0.0.1:8080
```

### 配置校验与规则矩阵

1. **`build` / `image` / `transfer` 组合规则（消除二义性）**：
   - `docker.build` 与 `docker.image` 至少填其一。
   - 仅填 `build`：`transfer` 默认 `save`；若显式写 `transfer: registry` 则报错，要求同时填 `image` 指定推送目标。
   - 同填 `build` + `image`：
     - `transfer: registry`：本机按 `image` 标签构建 → `docker push` → 服务器 `docker pull`；
     - `transfer: save`：本机构建（可附带 `image` 作为可读标签）→ 按层增量上传。
   - 仅填 `image`（无 `build`）：
     - `transfer` 默认 **`registry`**（服务器直接 `docker pull`，本机不要求装 Docker）；
     - 显式写 `transfer: save`：适用于服务器无外网/离线场景，本机按 `pull` 策略拉取或复用本地镜像后再按层传给服务器。
2. **`artifact` 字段放宽与约束**：
   - `artifact.path` 仅对 `java | binary | static | python | node | dotnet` 必填；`docker | compose` 不可填 `artifact.path`、`artifact.exclude`、`artifact.verify`、`artifact.keep`（容器内部文件系统不可变，持久化请用 `docker.volumes`）。
   - `artifact.files` 对 `docker | compose` 开放，用于随版本发布配置文件并支持 `changes` diff 与回滚。
3. **`service.user` / `targets.<t>.runAs` 要求**：
   - `type: docker | compose` 的 systemd 单元以 `root` 执行 `docker` CLI（原因见 4.2），不再强制要求目标设置 `runAs`；
   - 仅当开启独立 Nginx 的 `https`（未设 `nginxInstance`）、`zeroDowntime.listen`，或配置了未指定 `user` 的 `hooks` 时，才要求 `service.user` 或 `targets.<t>.runAs`。
4. **端口默认值与安全校验**：
   - `docker.ports` 支持 `[ip:]hostPort:containerPort[/tcp|udp]`；
   - 未写监听 IP（如 `8080:8080`）时，配置归一化阶段自动补全为 `127.0.0.1:8080:8080`（并在 schema / 文档 / 变更审阅中明确说明）；
   - 显式监听 `0.0.0.0`、`[::]` 或非回环 IP 时，`preflight` 输出警告「Docker 映射端口绕过 firewalld/ufw，可用端口页关闭（DOCKER-USER）」；
   - `network: host` 时禁止同时配置 `docker.ports`。
5. **`docker.run` 安全边界**：
   - 禁止传入与 Ferry 托管冲突或危险的参数：`-d` / `--detach`、`--name`、`--rm`、`--restart`、`-i` / `-t` / `-it` / `--interactive` / `--tty`、`--env-file`（请用 `service.envFile` / `secrets`）、`--label dev.ferry.*`；
   - 禁止控制字符 / 换行符（防止 systemd 单元注入）。
6. **`volumes` 校验**：
   - 解析为 `source:target[:options]`；禁止包含 `..` 路径穿越；禁止直接挂载 `.ferry-secrets.env`；
   - 允许的 `source`：`${data}` 及其子路径、`${running}` 及其子路径、合法绝对路径、合法命名卷名（`^[A-Za-z0-9][A-Za-z0-9_.-]*$`）；
   - `target` 必须为容器内绝对路径（`/` 开头）。
7. **环境变量保留名**：
   - `type: docker` 禁止在 `service.env` 与 `service.secrets` 中声明 `FERRY_IMAGE`（单元内部占位变量）。
8. **与 `zeroDowntime` / `job` / `https` 的组合约束**：
   - `type: docker` 支持 `zeroDowntime`、`https`、`job`（`job` 与 `zeroDowntime`/`https` 互斥，沿用现有规则）；
   - `type: docker` 开启 `zeroDowntime` 且非 `network: host` 时：`docker.ports` 中必须有且至少有一项宿主机端口使用 `${port}`，且不得包含固定宿主机端口（防止双槽位端口冲突）；
   - `type: compose` 不支持 `zeroDowntime` 与 `job`（多容器栈通过 `compose` 自身编排管理，不支持双槽位），支持 `https`（需填 `upstream` 或 `service.health`）。

---

## 核心架构设计

### 4.1 构建、镜像格式兼容与按层增量传输

原方案假设「`docker image inspect` 查 `RootFS.Layers` + 复用 `zipx` 逐字节拼回 `docker save` tar」存在根本缺陷：
1. `docker image inspect` 只能得到 `DiffID`，无法从 `dockerd` 取出原始层文件，且不同 Docker 版本（<25 传统 tar vs 25+ OCI archive / containerd image store）导出的 tar 结构与压缩方式各异；
2. 逐字节拼装未压缩 `docker save` tar 会浪费 3x～5x 上传带宽，并在服务器端额外占用双倍磁盘空间。

**改进设计（`diffID` 内容寻址 + Gzip 标准化 + 服务端零落盘流式 `docker load`）**：

1. **本机构建（`internal/build` + `internal/artifact/docker.go`）**：
   - **前置预检**：仅当本次部署包含需要本机 Docker 的应用（有 `build` 或 `transfer: save`）时，先在本机执行 `docker info` 检查 Docker CLI 可用且守护进程运行中；未运行则立即提示启动 Docker Desktop / dockerd。
   - **多目标架构去重**：先连接全部目标拿到各目标 `s.arch`，按 `(buildDir, dockerfile, target, platform, args)` 分组去重；部署到多台同架构服务器只构建、导出一次，跨架构（如一台 `amd64` + 一台 `arm64`）分别构建。
   - **复用构建基础设施**：通过 `build.Runner` 同等机制执行 `docker build`（写入项目 `logs/build-*.log`、加目录构建锁、实时输出到 `Rep.BuildOutput()`、响应 `Ctx` 取消终止进程树、剥离敏感环境变量 `OmitEnv`）。
   - **构建命令**：
     - 镜像仓库名强制小写规范化：`ferry.local/<project>/<lowerApp>:<releaseID>`（规避 `App.Name` 含大写字母导致 Docker 报错）。
     - 若检测到 `docker buildx`，按需传 `--load`（确保载入本地 image store）；未指定 `platform` 时显式传 `--platform linux/<targetArch>`。
     - 若应用同时配置了普通 `app.build` 和 `docker.build`，先执行 `app.build`，再执行 `docker build`。
   - **架构校验**：无论本地构建还是本地现成镜像，上传前读取镜像 config JSON 的 `os`/`architecture`，必须为 `linux/<targetArch>`，否则在上传前拦截（避免把 ARM64 镜像误传到 AMD64 服务器导致 `exec format error`）。

2. **零字节快路径与服务端层缓存（`prepare` + `upload`）**：
   - 服务器端在 `<root>/.ferry/cache/docker-layers/` 下按**层解压摘要 `diffID`** 缓存标准化压缩层：`<diffID>.tar.gz`（属主 `root:root 0700`）。
   - `prepare` 命令新增 `Req.DockerImages []string`（本次待部署镜像 ID 列表）与 `Req.DockerLayers bool`：
     - Agent 返回：
       - `Prepared.DockerHaveImages []string`：已在服务器 `dockerd` 中存在的 `imageID`（通过 `docker image inspect` 确认）；
       - `Prepared.DockerLayers []string`：服务器层缓存目录中已有的 `diffID` 列表。
   - **零字节快路径**：若 `imageID` 已在 `Prepared.DockerHaveImages` 中（例如仅改了环境变量、端口、挂载卷或重复部署），**跳过 `docker save` 与镜像层上传（上传 0 字节）**，服务器直接对已有 `imageID` 打新版本锚定标签！

3. **双格式解析与标准化拆层（`internal/artifact/docker.go`）**：
   - 当需要传输镜像时，本机运行 `docker save -o <tmp>/<app>.save.tar <ref>`（单次导出后即删，且多台同架构目标共用同一份已拆层结果）。
   - **Pass 1（`Seek` 毫秒级索引扫描）**：利用 `archive/tar` 对 `*os.File` 的 `io.Seeker` 跳过数据体，记录每个 tar 条目的 `(name, offset, size)`，不读大文件字节：
     - 若存在 `manifest.json` 且对应目标单平台 config（`os == "linux"` 且 `architecture == targetArch`），直接取出 `Config` 路径与有序 `Layers` 路径列表；
     - 否则解析 OCI `index.json` → 过滤掉 `unknown/unknown` attestation manifest → 匹配 `linux/<targetArch>` 的 manifest → 取出 `config` 与 `layers` blob 路径；
     - 读取 `config.json`，拿到 `rootfs.diff_ids`（与 `Layers` 严格一一对应），并计算标准 `imageID`（`sha256(config.json)`）。
   - **Pass 2（仅提取缺失层，统一为 gzip）**：
     - 对每个 `i`，检查 `diffID = config.rootfs.diff_ids[i]`：
       - 若 `have[diffID]` 为真（服务器缓存已有）且未开启 `--full`：直接跳过（0 字节读取、0 CPU 压缩）；
       - 否则 `Seek` 到该层 `(offset, size)`，检查前 4 字节魔数：
         - 已是 gzip（`1f 8b`）：直接拷贝到 `<stageTmp>/docker-layers/<diffID>.tar.gz`；
         - 未压缩 tar：用 `gzip.BestSpeed` 压缩写出；
         - zstd（`28 b5 2f fd`）：流式转码为 `gzip.BestSpeed`（确保 Docker 20.10/24.0 等老守护进程 100% 可加载！）；
         - 写入同时计算传输校验 `blobSHA256` 与文件大小。
     - 写出轻量级 `docker-plan.json`（包含 `imageID`、`sourceTag`、`arch`、`configFile`、`configSHA256`、`uncompressedSize`、`layers: [{diffID, blobSHA256, size, reused}]`）与 `config.json`。
     - 上报层复用率统计（供终端、桌面版任务输出与 `release.json` 保存）。
   - 上传阶段完全复用 `engine.uploadAll` / `uploadItems`（支持多路并行与断点续传）：新层传到 `<stage>/docker-layers/<diffID>.tar.gz`，配置文件与计划传到 `<stage>/`。

4. **服务端校验、原子入库与零落盘流式 `docker load`（`agent`）**：
   - `verifyStage`（锁内，不动线上应用）：
     - 校验每个新上传层的 `blobSHA256` 与大小，验证合法后以临时文件 + `os.Rename` 原子移入 `<root>/.ferry/cache/docker-layers/<diffID>.tar.gz`（内容寻址，幂等安全）；
     - 校验 `docker-plan.json` 中所有引用的 `diffID` 在层缓存中均存在，且验证其为有效 gzip；若某个已有缓存层缺失或损坏，立即删除该损坏缓存并返回 `proto.CodeVerify`，由 `engine` 现有机制自动降级为 `--full` 全量重传一次！
   - `placeRelease`：
     - 先检查 `docker image inspect <imageID>`，若已存在则跳过 load；
     - 否则开启 `io.Pipe()`：
       - 写端 goroutine 使用 `tar.Writer` 按标准 Docker Save v1.2 格式依次写入：`config.json`、每个层（命名为 `layers/000-<diffID>.tar.gz`，避免重复 diffID 同名冲突）、`manifest.json`（`Config: "config.json"`, `RepoTags: ["ferry.local/<project>/<lowerApp>:<releaseID>"]`, `Layers: [...]`）；
       - 读端直接作为 `docker load` 的 `stdin`！
       - **服务器全程零完整 tar 落盘**（1GB 镜像不在 `/opt` 额外吃 1GB 临时空间）。
     - 加载后执行 `docker image inspect --format '{{.Id}} {{.Size}}' <anchorTag>` 确认实际镜像 ID 与镜像大小（同时兼容 classic graphdriver 与 containerd image store 的 ID 表现），写入版本目录。

5. **层缓存空间治理**：
   - 每次部署成功执行 `pruneReleases` 后，扫描当前 `root` 下所有 Docker/Compose 应用的**所有仍保留版本**的 `image.json`，汇总仍在使用的 `diffID` 集合；
   - 保留所有活跃引用层，对未被引用的缓存层按访问/修改时间 LRU 淘汰至配额上限（默认 2GB，可在配置或设置调整），防止长期部署占满部署分区。

---

### 4.2 容器生命周期、systemd 托管、权限与密钥安全注入

原方案存在 4 处硬伤：非 root `User=` 无法访问 `docker.sock` 与 `0600` 密钥文件、`--log-driver=journald` 导致 `journalctl -u <unit>` 读不到日志、`.ferry-secrets.env` 的 systemd 引号转义语法与 `docker run --env-file` 冲突、以及把镜像 ID 写死在 `unit.service` 导致构建前无法渲染 `UnitText`。

**改进设计**：

1. **进程用户与权限边界**：
   - systemd 单元中不写 `User=<非root>`（默认 `root` 执行 `/usr/bin/env docker` CLI），**严禁把普通业务用户加入 `docker` 组**（避免给业务用户等效 root 提权）；
   - 容器内业务进程仍按镜像自身的 `USER` 或 `docker.user`（`--user`）运行；
   - `validateApp` 放行 `type: docker | compose` 的 `s.User == ""`（不需要非 root 宿主机运行用户），同时禁止 `access.go` 把宿主机 `runuser` 文件权限探测误套在容器内路径上（改为专门校验 Docker 可用性、宿主机 `envFile` 存在性、`volumes` 宿主机路径合法性）。

2. **镜像 ID 与单元文件解耦（`.ferry-image.env` + `image.json`）**：
   - 版本目录与元数据目录存放：
     - `versions/<id>/.ferry-image.env`（`0640 root:root`）：仅一行 `FERRY_IMAGE=sha256:...`（采用 `.ferry-*` 命名且仅在容器应用中保留，绝不与现有 `java`/`binary` 应用的 `artifact.files` 冲突）；
     - `.ferry/apps/<app>/versions/<id>/image.json`：完整镜像元数据（`imageID`、`anchorTag`、`sourceImage`、`size`、`arch`、`layers`、`reusedLayers`、`reusedBytes`、`transfer`）。
   - systemd 单元通过 `EnvironmentFile=<running>/.ferry-image.env` 注入 `FERRY_IMAGE`，`ExecStart` 末尾使用 `${FERRY_IMAGE}`（systemd 219～256 原生作为单个参数展开，无 shell 注入风险）。
   - **收益**：`Spec()` 在构建前即可生成确定性的 `UnitText`；`changes` 的 `unitDiff` 无假变更；`zeroDowntime` 双槽位通过 `slots/a/.ferry-image.env` 与 `slots/b/.ferry-image.env` 无缝工作；`transfer: registry` 在远端 `docker pull` 后写 `.ferry-image.env` 即可；回滚切回旧版本目录自动使用旧版不可变 `sha256:...` 镜像 ID！

3. **日志收集（彻底修复 `journalctl -u` 失明问题）**：
   - **不使用 `--log-driver=journald`**（因为 `dockerd` 写 journald 归属 `_SYSTEMD_UNIT=docker.service`，`journalctl -u <app>.service` 查不到任何容器输出，且在无 journald socket 的容器化/受限环境中会直接报错失败）。
   - 改为前台运行 `docker run`（无 `-d`、无 `-t`）+ `--log-driver=json-file --log-opt max-size=20m --log-opt max-file=3`（大小可通过 `docker.logMaxSize` 配置）：
     - 容器 stdout/stderr 实时输出到 `docker run` 的 stdout/stderr，由 systemd 统一采集进 journald 并准确打上 `_SYSTEMD_UNIT=<unit>` → Ferry 日志页、实时跟随、关键字搜索、启动错误行统计、`diag()` **100% 原生可用**；
     - 同时保留有大小上限的 `json-file`，既防止磁盘被打满，又允许管理员上机执行 `docker logs` 排障。

4. **环境变量与密钥零泄露注入（无缝复用 `appsecrets.go` 与 `secretset`）**：
   - `service.env` 仍写入 systemd `[Service]` 的 `Environment="KEY=VAL"`；
   - `service.secrets` 仍由 `appsecrets.go` 写入 `<version>/.ferry-secrets.env`（`root:root 0600`，systemd 转义格式），并在 `[Service]` 末尾写 `EnvironmentFile=<running>/.ferry-secrets.env`；
   - `docker run` 命令行只传 **`-e KEY`（不带 `=VALUE`！）**：
     - systemd 加载 `Environment=` 与 `EnvironmentFile=.ferry-secrets.env`（正确剥离引号和转义）后传给 `docker` CLI 进程环境；
     - `docker` CLI 按 `-e KEY` 从自身进程环境读取原始精确值并经 docker socket 传给容器；未设置的 `optional` 密钥由 Docker CLI 自动跳过；
     - 用户的 `service.envFile` 放在 `-e` 之前，以 `--env-file <path>` 传入，严格保持 `envFile < env < secrets` 覆盖顺序！
   - **效果**：
     - 彻底消除 systemd 与 Docker `--env-file` 的引号/反斜杠语法冲突；
     - 命令行、`ps aux`、`systemctl show`、`appinfo` 中**零明文密钥**；
     - 现有的 `secretset`（「只更新密钥并重启」）、`slotSecretsUnit`、`hasAppSecrets`、`diag()` 自动脱敏、`checkServiceRequirements`（`requiredEnv`）全部原生复用！

5. **标准 systemd 单元模板（`internal/engine/render.go`）**：
   - 容器名默认取 `strings.TrimSuffix(s.Unit, ".service")`（自定义 `service.unit` 时容器名自动隔离，不会与同机多目标冲突）；不停机发布槽位使用 `<base>-a` / `<base>-b`。
   - 必须包含 `After=network-online.target docker.service` 与 `Requires=docker.service`。
   - 固定注入 Ferry 管理标签：
     `--label dev.ferry.managed=true --label dev.ferry.project=<p> --label dev.ferry.app=<a> --label dev.ferry.target=<t> --label dev.ferry.unit=<unit>`
   - `ExecStartPre=-/usr/bin/env docker rm -f <name>`
   - `ExecStart=/usr/bin/env docker run --rm --name <name> ... ${FERRY_IMAGE} [command...]`
   - `ExecStop=-/usr/bin/env docker stop -t <stopSec> <name>`（加 `-` 前缀，防止容器提前自退被 `--rm` 删除时 `docker stop` 返回 1 导致 `systemctl stop` 误报 failed）
   - `ExecStopPost=-/usr/bin/env docker rm -f <name>`（兜底清理残留容器，尤其保障 `job` 超时被 systemd 强杀后容器不会在后台孤儿运行！）
   - `TimeoutStopSec=<stopSec+15>`（保证大于 `docker stop -t` 等待时间）。
   - 不使用 `/usr/bin/docker` 硬编码路径，采用 `/usr/bin/env docker` 兼容 `/usr/local/bin/docker` 等安装路径。

---

### 4.3 镜像锚定标签、版本清理与回滚保护

原方案「仅用镜像 ID + 清理时 `docker rmi <id>`」存在两大隐患：
1. 无标签镜像在 Docker 中是 dangling image，管理员执行一次 `docker image prune` 会把所有历史回滚镜像全部删光；
2. 多版本或多应用（含定时任务、已停止应用）共享同一个镜像 ID 时，直接 `docker rmi <id>` 要么因多标签引用报错，要么误删其他应用仍在依赖的镜像。

**改进设计**：
- 每次部署（无论是 `save` 还是 `registry` 拉取）都在 `dockerd` 中为该版本打一个**专属锚定标签**：
  `ferry.local/<project>/<lowerApp>:<releaseID>`（`compose` 每个服务为 `ferry.local/<project>/<lowerApp>-<service>:<releaseID>`）；
- 运行仍通过 `.ferry-image.env` 里的不可变 `sha256:...` 镜像 ID 启动，防标签被覆盖；
- `pruneReleases` 删除超出 `keepReleases` 的旧版本目录时，**仅执行 `docker rmi ferry.local/<project>/<lowerApp>:<oldID>`**（摘除该版本的锚定标签）：
  - 若其他版本或其他应用仍有锚定标签指向同一镜像 ID，Docker 自动保留底层镜像（仅 Untag）；
  - 只有最后一个引用移除时，Docker 才真正回收镜像层；
  - 绝对不会被 `docker image prune` 误删！
- `rollback` 执行前预检：若目标版本目录下有 `image.json`，先检查 `docker image inspect <imageID>` 是否存在；若镜像已被人工 `docker system prune -a` 强制清除，立刻拒绝切换并明确报错（不会先停掉线上容器再失败）。若回滚目标是升级前由 `java`/`binary` 等原生类型部署的旧版本（无 `image.json`），则照常走原生回滚逻辑，确保应用迁移类型后仍可安全回退！

---

### 4.4 端口安全、防火墙、软件页与状态/详情集成

针对现有 Agent 代码对 Docker 容器「失明/误报」的 5 处关键冲突：

1. **`portowner.go`（修复二次部署误报端口占用）**：
   - Docker 端口映射由 `docker-proxy`（属于 `docker.service`）监听，不属于 `<app>.service`。
   - `portBusy` 当识别到监听者为 `docker.service` 或容器进程时，按映射端口反查容器名与标签 `dev.ferry.unit`；若该端口属于 `mine`（当前应用自身单元或其 `conflicts`）的容器，直接放行不报冲突；否则在报错中准确指出占用端口的容器名。
   - `portCheck` 对 `type: docker` 除了检查 `healthPorts`，同时检查配置的所有 `docker.ports` 宿主机端口。
2. **`software.go`（避免软件页重复展示与误操作）**：
   - `sc.docker()` 与进程扫描阶段识别带有 `dev.ferry.managed=true` 标签的容器：将其归类为 Ferry 部署的应用，不作为第三方服务器软件列入「软件」页，避免与「应用」页重复或被用户误停。
3. **`ops.go` `appStatus`（准确展示容器监听端口与健康状态）**：
   - 对 `type: docker`，`MainPID` 只是 `docker` 客户端进程，`a.Sys.Listening(p.PID)` 为空；
   - 改为读取运行中容器的端口映射（通过 `docker inspect` 的 `NetworkSettings.Ports` 与 `HostConfig.NetworkMode`，若为 `host` 网络则按容器 PID 读取监听端口），正确填充 `AppStatus.Listen` 与 `Extra`；
   - 若镜像定义了 Docker `HEALTHCHECK` 且状态为 `unhealthy`，在 `AppStatus.Problem` 中提示。
4. **`appinfo.go`（丰富容器运行详情且严守脱敏红线）**：
   - 新增 `proto.TypeDocker` / `proto.TypeCompose` 分支，调用 `docker inspect`（**严禁读取 `.Config.Env`**）采集并展示：
     - 「运行环境」区：镜像名称/标签、镜像 ID（短+完整）、镜像大小、目标架构、传输方式、本次部署层复用率（如「复用 7/8 层，节省 182 MB」）；
     - 「容器状态」区：容器名、容器 ID、容器状态/启动时间、重启次数、OOMKilled 标记、Docker 健康状态、网络模式与 IP；
     - 「挂载与端口」区：端口映射列表、宿主机数据卷路径（带 `Path: true` 支持一键跳转文件浏览器）。
5. **`diag()` 增强容器故障诊断**：
   - 当 `type: docker` 启动失败或 `waitReady` 超时，除 journald 尾部日志（受 `hasAppSecrets` 脱敏保护）外，补充检查容器退出状态：`OOMKilled=true`（提示内存超限，检查 `--memory` 或服务器内存）、`ExitCode=127/126`（入口命令不存在/无权限）、`ExitCode=137`（被杀）、端口未监听等，给出直白中文排障提示。

---

### 4.5 不停机发布、后端 HTTPS、定时任务与部署钩子联动

1. **不停机发布（`zeroDowntime`）**：
   - 放开 `agent/zd.go` `validateZD` 对 `proto.TypeDocker` 的支持；
   - 槽位 a/b 分别生成容器名 `<base>-a` / `<base>-b`、读取 `slots/a/.ferry-image.env` 与 `slots/b/.ferry-image.env`；
   - 宿主机端口通过 `docker.ports` 中的 `${port}`（如 `127.0.0.1:${port}:8080`）分别绑定两个槽位端口，容器内服务无需改端口；
   - 同步配合 `zeroDowntime.listen` 或 `https:` 自动切换前端 Nginx 流量并等待 `drain` 后停旧槽位容器；
   - `changes.go` `unitDiff` 归一化槽位容器名（`-b` → `-a`），避免产生假 diff。
2. **后端 HTTPS（`app.https`）**：
   - 直接复用 `internal/engine/backendhttps.go` 与 `internal/agent/backendhttps.go`；
   - `upstream` 默认从 `service.health` 推断；若未配 `health`，可进一步从唯一的 `127.0.0.1:<hostPort>:...` 端口映射自动推断！
3. **定时任务（`app.job`）**：
   - 复用 `jobSpec` 与 `internal/agent/job.go`；单元 `Type=oneshot`、`TimeoutStartSec` + `ExecStopPost=-/usr/bin/env docker rm -f <name>` 确保超时可靠停容器。
4. **部署钩子（`app.hooks`）**：
   - `beforeSwitch` 执行时新镜像已完成 `load`/`pull` 且 `.ferry-image.env` 已落盘，agent 额外向钩子进程注入环境变量 **`FERRY_IMAGE`**（新版本镜像 ID）与 **`FERRY_IMAGE_TAG`**（锚定标签），方便用户直接用新镜像跑数据库迁移等一次性容器任务（如 `docker run --rm --env-file ... $FERRY_IMAGE migrate`）。
5. **宿主机数据卷权限与 SELinux**：
   - `ensureShared` 扫描 `docker.volumes` 中位于 `${data}` 下的宿主机路径，自动 `MkdirAll` 预先创建（避免 `dockerd` 建出 `root:root` 目录）；
   - 当配置了 `docker.user`（纯数字 `uid:gid`）或 `service.user` 时同步设置属主；
   - 若服务器 `SELinux == Enforcing` 且 bind mount 未带 `:z` / `:Z`，在 `preflight` 中输出友好警告。

---

### 4.6 第二期：`type: compose` 深度设计

原方案直接篡改用户 `compose.yaml`、忽略相对路径 bind mount、忽略 init 容器与子服务崩溃监控，存在严重生产隐患。

**改进设计**：

1. **只依赖 Docker Compose v2**：
   - `preflight` 检查 `docker compose version`（v2 插件），未安装时明确提示安装 `docker-compose-plugin`。
2. **不破坏原始文件：原生 Override（`.ferry-compose.yaml`）**：
   - 本机解析用户 `compose.file`（支持多文件）：
     - 识别含 `build:` 的服务：按第一期相同流程构建、按目标架构校验、按层增量传输；
     - 识别相对路径 `volumes:`：
       - 若指向数据类相对目录（如 `./data:/var/lib/mysql`），本机配置/部署预检**明确拦截并提示改用 `${data}/...`、绝对路径或命名卷**，杜绝版本切换导致数据丢失！
       - 若引用只读配置文件（如 `./nginx.conf`），检查其是否已纳入 `artifact.files`，避免服务器缺失文件被 Docker 建出空目录。
     - 注意：**不对 `compose.yaml` 全文执行 Ferry 的 `${var}` 展开**（防止把 Compose 自身的 `${DB_HOST:-localhost}` 误判为未定义变量），仅对 Ferry 明确约定的路径变量或由用户通过 `service.env` / `secrets` / Compose `.env` 传递的变量生效（支持在 `.ferry-compose.yaml` 或白名单占位中替换 `${data}` / `${running}`）。
   - agent 在版本目录保存原始 `compose.yaml`（及相关附带文件），并自动生成 **`.ferry-compose.yaml`**：
     - 对所有本地构建服务覆盖 `image: sha256:...`；
     - 对所有服务注入 `labels:`（`dev.ferry.managed=true`、`dev.ferry.project`、`dev.ferry.app`、`dev.ferry.target`、`dev.ferry.unit`）和 `logging:` 上限（`json-file` `max-size: 20m`, `max-file: 3`，用户未自设时）；
     - 启用 `service.secrets` 时，将密钥按 Compose `.env` 规则（将 `$` 转义为 `$$`，权限 `0600`）写入版本目录 `.ferry-compose.env`（供 `--env-file` 进行 `${VAR}` 插值），同时写入原始 Docker env 格式的 `.ferry-compose-runtime.env`（`0600`）并在 `.ferry-compose.yaml` 中为 `secretsServices`（空表示全部服务）附加 `env_file`；`secretset` 命令同步更新这两个文件并重启单元！
3. **systemd 单元与启停**：
   - `ExecStart=/usr/bin/env docker compose -p <proj> --project-directory <running> -f <running>/compose.yaml -f <running>/.ferry-compose.yaml [--env-file <running>/.ferry-compose.env] up --no-build --remove-orphans --no-color`
   - `ExecStop=-/usr/bin/env docker compose -p <proj> --project-directory <running> -f ... down --remove-orphans --timeout <stopSec>`（不带 `-v`，绝不删除命名卷！）
   - 日志经前台 `docker compose up` 自动带服务名前缀汇总到 `journalctl -u <unit>`。
4. **多服务就绪检查、状态与监控**：
   - `waitReady` / `appStatus` / `monitorCheck` 除了检查 systemd 单元和 `service.health` 外，额外调用 `docker compose -p <proj> ps --all --format json` 检查栈内每个服务：
     - 列在 `oneShotServices`（或 `restart: "no"`）的服务允许 `State == "exited" && ExitCode == 0`；
     - 其余常驻服务必须 `State == "running"` 且（若有 `HEALTHCHECK`）`Health == "healthy"`；
     - 任一常驻服务非零退出、`restarting` 或 `unhealthy` 时，`waitReady` 立即判失败触发回滚，`monitorCheck` 以 `compose:<unit>:<service>` 键触发告警！
5. **回滚与清理**：
   - 每个版本目录独立保存该版本的 `compose.yaml` + `.ferry-compose.yaml` + 各服务 `image.json`（及各自锚定标签 `ferry.local/<proj>/<app>-<svc>:<id>`）；
   - 回滚 = 切回旧版本目录 + 重启单元，旧版本全部服务的编排配置、附带配置、镜像 ID 与密钥全部一致恢复！

---

## 各层改动清单

### 1. `internal/proto`
- `proto.go`：新增 `TypeDocker = "docker"`、`TypeCompose = "compose"`、`IsContainer(t string) bool`；
- 新增结构：`DockerSpec`、`ComposeSpec`、`DockerRelease`、`DockerLayer`、`DockerPreflight`、`ReleaseDockerMeta`、`ComposeServiceStatus`；
- `Request` 新增 `DockerImages []string`、`DockerLayers bool`；`Prepared` 新增 `DockerHaveImages []string`、`DockerLayers []string`；
- `Preflight` 新增 `Docker *DockerPreflight`（版本、daemon 可达、compose v2 版本、`DockerRootDir` 剩余磁盘 MB）；
- `ReleaseMeta` 新增 `Docker *ReleaseDockerMeta`（镜像 ID、源标签、大小、架构、层数、复用层数、复用字节数）；
- `AppStatus` 新增 `Container` / `Image` / `ComposeServices` 摘要字段；
- 容器应用专用保留名（`.ferry-image.env`、`.ferry-compose.yaml`、`.ferry-compose.env`、`.ferry-compose-runtime.env`）仅对 `docker | compose` 生效，**不污染**现有 `java | binary` 的全局 `reservedFileNames`；
- 保持 `proto.Version` 不破坏老版本：协议只增 `omitempty` 可选字段，老服务器在 AI/MCP 只读（不自动更新 agent）模式下继续正常可用，正常连接后按内容自动更新 `internal/agentbin`。

### 2. `internal/config`
- 新增 `docker.go`：`Docker`、`Compose` 结构体、端口/卷/参数归一化与校验；
- `config.go` / `load.go`：`App.Type` 支持 `docker | compose`，放宽 `artifact.path` 与 `RequiresTargetRunAs()`；校验 `docker` / `compose` 与 `zeroDowntime` / `https` / `job` / `secrets` / `artifact.files` 组合规则；
- `https.go`：支持 `docker` 从唯一回环端口映射推断 `upstream`；
- `testdata/fields.txt`、`schema.json`（经 `desktop/src/editor/schema.ts` + `FERRY_UPDATE_SCHEMA=1` 重新生成）；
- `unused.go` 自动按 `schema.json` 的 `appTypes` 给出无用字段提醒。

### 3. `internal/artifact`
- 新增 `docker.go`：
  - 本机 Docker / Buildx 环境探测；
  - `docker build` / `docker pull` / `docker push` / `docker inspect` 封装（复用构建日志与取消）；
  - `docker save` 双格式（经典 Docker tar + OCI archive / Image Index）`Seek` 索引扫描、平台过滤、按 `diffID` 差量拆层、gzip/zstd 标准化压缩与 `docker-plan.json` 生成。
- 新增 `compose.go`（第二期）：Compose 文件解析（提取 `build:` 服务、校验相对路径挂载与 `env_file`、生成 `.ferry-compose.yaml` 模板）。

### 4. `internal/engine`
- `render.go`：`Spec` / `unitText` 新增 `docker` / `compose` 分支；
- `zd.go`：支持 `type: docker` 双槽位容器名与 `slots/<slot>/.ferry-image.env`；
- `gitsource.go`：`appGits` 支持从 `docker.build` 目录 / `compose.file` 目录识别 Git 仓库与提交；
- `engine.go` / `multi.go`：
  - 部署前本机 Docker 预检；
  - `readyTarget` 增加按架构去重的 Docker 构建、镜像架构校验、零字节快路径判断与差量拆层；
  - `upload` 支持上传 `docker-layers/`、`config.json`、`docker-plan.json`（及 `transfer: registry` 时的 `docker push`），`--full` 或 `CodeVerify` 自动降级全量重试；
- `changes.go`：`runtimeDesc` 显示镜像构建/拉取方式与目标架构，`unitDiff` 兼容双槽位容器名归一化；
- `ai*.go`：AI 助手系统提示词与排障上下文识别 `docker`/`compose` 应用。

### 5. `internal/agent`
- 新增 `docker.go`：
  - `preflight` 检查 Docker CLI、daemon 连通性、版本、`DockerRootDir` 剩余空间、`0.0.0.0` 端口绕过防火墙提醒、SELinux bind mount 提醒、Compose v2 版本；
  - `prepare` 查询已有镜像（`DockerHaveImages`）与层缓存（`DockerLayers`）；
  - `verifyStage` 校验上传层 SHA256 并原子移入 `<root>/.ferry/cache/docker-layers/`；
  - `placeRelease` 实现 `transfer: save` 的流式 `io.Pipe` → `docker load` 与 `transfer: registry` 的 `docker pull`，打锚定标签 `ferry.local/<project>/<lowerApp>:<releaseID>`，写入 `.ferry-image.env` + `image.json`；
  - `pruneReleases` 按锚定标签精准 `docker rmi` + 按引用计数与配额 LRU 清理层缓存；
  - `rollback` 回滚前检查旧镜像是否存在。
- 新增 `compose.go`（第二期）：Compose 文件放置、`.ferry-compose.yaml` 与密钥文件渲染、`docker compose ps` 状态解析与就绪/监控检查。
- 改造现有文件：
  - `agent.go`：`validateApp` 适配 `docker` / `compose`；
  - `deploy.go`：`isService` 包含 `docker` / `compose`；`ensureShared` 预创建 `${data}` 下挂载卷目录；`diag()` 补充容器退出码与 `OOMKilled` 诊断；
  - `hook.go`：为钩子注入 `FERRY_IMAGE` / `FERRY_IMAGE_TAG`；
  - `access.go` / `requirements.go`：适配 Docker `envFile` 存在性检查与 `requiredEnv` 提取，跳过容器内部路径权限探测；
  - `appsecrets.go`：适配 Compose 密钥文件同步更新（`secretset`）；
  - `ops.go` `appStatus`：通过容器 inspect 填充真实监听端口与健康状态；
  - `portowner.go`：`portBusy` 放行自身容器端口，准确识别占用容器名；
  - `software.go`：排除 `dev.ferry.managed=true` 的 Ferry 应用容器；
  - `appinfo.go`：展示镜像、层复用率、容器状态、挂载卷（可跳转文件浏览器）、网络与端口（严禁读 `.Config.Env`）；
  - `monitor.go`：第二期增加 `compose` 子服务存活/健康监控；
  - `zd.go`：`validateZD` 放开 `TypeDocker`。

### 6. `internal/scaffold`、桌面版、CLI、MCP 与文档
- `internal/scaffold/detect.go` / `generate.go` / `aidetect.go`：
  - 识别 `Dockerfile`（解析 `EXPOSE` 端口、检查 `.dockerignore`）与 `compose.yaml` / `docker-compose.yml`；
  - 当目录同时存在 `package.json`/`pom.xml`/`go.mod` 与 `Dockerfile` 时，保留原生识别并在建议中附带 Docker 备选（或向导一键切换「原生 / Docker 部署」），纯 Dockerfile 目录直接识别为 `type: docker`。
- 桌面版（`desktop/src/`）：
  - `editor/schema.ts`、`editor/appSetup.ts`、`components/config/AddAppDialog.vue`、`components/NewProjectDialog.vue`、`components/ProjectScene.vue`、`components/AppInfoDialog.vue`、`components/RuntimeSwitchDialog.vue`、`ferry.ts`；
  - 应用卡片显示镜像标签/容器状态，应用详情展示镜像 ID、大小、层复用率、容器与挂载卷信息；
  - 预检本机未装/未启动 Docker 时显示明确引导。
- MCP Server（`internal/mcpserver`）：
  - `list_projects`、`app_status`、`app_info`、`deploy_changes`、`app_releases`、`preflight`、`detect_project`、`create_project` 透出 Docker/Compose 字段；
  - `deploy` 确认卡片标明镜像来源、目标架构、传输方式与公网暴露端口提醒。
- 文档：更新中英文 `docs/config.md`、`docs/guides/` 与 `README*.md`，运行 `python3 scripts/checklinks`。

---

## 兼容、安全与出错边界

| 场景 | 处理策略 |
| --- | --- |
| 本机未装 Docker 或 Docker Desktop 未启动 | 有 `build` 或 `transfer: save` 时在连接服务器前即报错引导；纯 `image` + `transfer: registry` 完全不要求本机装 Docker |
| 跨架构构建（ARM Mac → AMD64 服务器） | 未指定 `platform` 自动加 `--platform linux/<s.arch>`；上传前核对镜像 `architecture`，不匹配直接拦截并提示启用 QEMU/buildx |
| 目标服务器 Docker 版本较老（20.10 / 24.0） | 传输层统一标准化为 gzip、服务端按经典 Docker Save v1.2 流式喂入 `docker load`，自动剥离 buildx attestation manifest |
| 服务器 `/var/lib/docker` 磁盘不足 | `preflight` 除检查部署目录分区外，额外检查 `DockerRootDir` 所在分区剩余空间并预警 |
| 服务器层缓存损坏或被外部删除 | `verifyStage` 校验失败时删除损坏缓存文件并返回 `CodeVerify`，`engine` 自动降级全量上传重试一次 |
| 历史版本镜像被人工 `docker system prune -a` 删掉 | `rollback` 切换前检查 `docker image inspect`，不存在时拒绝停掉线上服务并明确报错 |
| 原生应用（如 `java`）改造成 `type: docker` 后回滚 | 按版本目录有无 `image.json` 区分，回滚到旧版 `java` 版本仍能恢复旧的 `unit.service` 与 JAR |
| 同一镜像部署到多个应用（含定时任务） | 锚定标签 `ferry.local/<proj>/<app>:<rel>` 按版本独立打标，清理旧版本仅 `rmi` 该版本标签，永不误删共享镜像 |
| `service.secrets` 泄露防护 | 不入命令行参数、不入日志事件/调试输出/MCP 返回；`appinfo` 禁止读 `.Config.Env`；有密钥时 `diag()` 自动省略容器日志 |
| 多终端并发部署写入层缓存 | 新层先写入隔离 `stage/docker-layers/`，校验后原子 `rename` 到内容寻址缓存目录；缓存清理在部署 `flock` 锁内执行 |

---

## 测试方案

### 单元测试（含 `-race` 并发测试）
- `internal/config`：`docker` / `compose` 配置解析与校验（`build`/`image`/`transfer` 矩阵、端口默认补 `127.0.0.1`、`docker.run` 冲突参数拦截、`volumes` 越界与密钥文件拦截、`zeroDowntime` `${port}` 约束、`FERRY_IMAGE` 保留名）。
- `internal/artifact`：使用真实小型夹具覆盖 3 种 `docker save` 导出格式（经典 Docker tar、Docker 25+ OCI archive、含 attestation 的 multi-platform OCI index），验证拆层、zstd→gzip 转码、流式组装回标准 tar 后 DiffID 与 config 完整一致，以及并发读写安全性（`-race`）。
- `internal/engine`：`render.go` 单元渲染快照（普通容器、双槽位 ZD、定时任务 `job`、带 `secrets` + `env` + `envFile`、带 `https`、`compose` override）；`changes.go` `unitDiff` 槽位归一化；`gitsource.go` 目录识别。
- `internal/agent`：`verifyStage` 损坏层清理与回退、`pruneReleases` 锚定标签引用计数（共享镜像不误删）与层缓存 LRU 清理、`portBusy` 放行自身容器、`software.go` 过滤 `dev.ferry.managed=true`、`secretset` 对 `docker` / `compose` 生效、`monitor` 对 `compose` 子服务异常告警。
- `desktop`：`schema.test.ts`、`schemaExport.test.ts`（同步 `fields.txt` 与 `schema.json`）、`vue-tsc`、`vitest`。

### 端到端测试（e2e）
- **测试环境（真 Docker-in-Docker，不挂宿主机 `docker.sock`）**：
  - 挂载宿主机 `docker.sock` 会导致 bind mount 路径与 `127.0.0.1` 网络在 Windows/macOS 宿主机上错位，无法真实验证；
  - 在已有 `--privileged` + systemd 的 `test/e2e/Dockerfile`（或独立 `Dockerfile.docker`）中安装 `docker-ce` + `docker-compose-plugin` 并启用 `docker.service`，跑真实 DinD + systemd + `journalctl` + `DOCKER-USER`！
- **核心 e2e 用例**：
  1. `type: docker` + `transfer: registry`（本地私有测试 registry 容器）：首次部署 → 就绪 → 日志页可见容器输出 → 密钥注入与 `secretset` 轮换 → 后端 HTTPS 反代通；
  2. `type: docker` + `transfer: save` 按层增量：部署 v1 → 改一行代码部署 v2，**断言上传字节数远小于镜像总大小且日志显示层复用** → 仅改环境变量部署 v3，**断言 0 字节镜像上传快路径**；
  3. 故障自动回滚与手动回滚：部署故意崩溃/健康检查不通过的版本 → 自动回滚到旧镜像 ID，旧容器恢复服务；验证二次部署不误报端口冲突、软件页不误列该容器；
  4. 版本清理：连续部署超过 `keepReleases` 个版本 → 验证旧锚定标签与孤立镜像被清理，共享镜像的另一应用不受影响；
  5. `zeroDowntime` 双槽位不停机切换：压测循环请求期间零失败；
  6. `job` 定时容器任务：执行一次成功 + 超时自动清理容器；
  7. 第二期 `type: compose`：双服务栈（web + worker + oneShot migrate）部署 → 修改 web 增量更新 → `secretset` 轮换 → 故意破坏子服务触发回滚与告警检测。

---

## 分步实施路线

1. **Step 1：配置、协议与基础骨架**
   - `internal/config`（`docker` 结构与完整校验）、`internal/proto`、`desktop/src/editor/schema.ts`、`fields.txt`、`schema.json`。
2. **Step 2：`type: docker` + `transfer: registry` 最小闭环**
   - `render.go`（`.ferry-image.env` + `${FERRY_IMAGE}` + `Requires=docker.service` + secrets `-e KEY`）、`agent/docker.go`（`preflight`、`pull`、锚定标签、`pruneReleases`、回滚前镜像检查）、`portowner.go`、`software.go`、`appStatus`、`appinfo.go`、`diag()`；CLI + DinD e2e 跑通。
3. **Step 3：`transfer: save` 标准化拆层、按层增量传输与零字节快路径**
   - `artifact/docker.go`（构建、架构校验、双格式解析、gzip 标准化）、`prepare` 缓存协商、`verifyStage` 校验入库、服务端流式 `io.Pipe` → `docker load`、层缓存 LRU 清理与损坏回退；单元 + e2e 断言增量上传体积。
4. **Step 4：全生态联动（不停机发布、后端 HTTPS、定时任务、钩子、MCP / AI、桌面版）**
   - `zd` 双槽位容器、`https` upstream 推断、`job` 超时兜底清理、`hooks` 注入 `FERRY_IMAGE`、`scaffold` 识别 `Dockerfile`、桌面版向导/详情/卡片、MCP / AI 工具适配与中英文文档。
5. **Step 5：第二期 `type: compose`**
   - `compose` 配置解析与相对路径安全校验、`.ferry-compose.yaml` override 生成、本地 `build:` 服务复用增量层传输、`compose ps` 多服务就绪与监控、`secretset` 适配、桌面版/向导/MCP 支持与 DinD e2e。

---

## 验收标准

- 一个带 `Dockerfile` 的 Node / Go / Java 项目，向导可识别并生成 `type: docker` 配置，本机构建并无需镜像仓库部署成功，日志页能实时看到容器 stdout/stderr 输出，应用详情展示镜像 ID、大小、层复用率与挂载卷。
- 改一行业务代码再次部署，仅上传变更的顶层（几 MB），底层基础镜像层 100% 复用；仅改环境变量再次部署，镜像上传 0 字节。
- 应用配置 `service.secrets` 后，点击「只更新密钥并重启」生效，且命令行、日志与 MCP 输出中搜不到任何密钥明文。
- 新版本健康检查不通过或容器崩溃，自动回滚到上一版本不可变镜像 ID，旧容器恢复运行；开启 `zeroDowntime` + `https` 时发布期间请求零中断。
- 二次部署不会误报自身容器端口占用，服务器「软件」页不把 Ferry 部署的容器误当第三方软件；清理旧版本时不误删其他应用共享的镜像。
- 第二期：一个多服务 `compose.yaml`（含本地 `build:` 服务与初始化迁移容器）部署、增量更新、密钥轮换、子服务异常告警与一键回滚全部闭环。
