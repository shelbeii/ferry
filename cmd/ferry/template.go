package main

const initTemplate = `# ferry 部署配置。字段说明见 docs/config.md。
# 字符串里可以用 ${变量}：vars（项目 / 目标 / 应用三级）、内置变量（root appDir current running shared logs artifact java …）、
# ${env:NAME}（本机环境变量）、构建命令里的 ${each:变量}（同一条构建的各应用的值，逗号连接）。
version: 1
project: myapp

vars:
  profile: prod

# 构建：多个应用引用同一条构建时，一次部署只执行一次
builds:
  maven:
    command: mvn -pl ${each:module} -am clean package -DskipTests
    lock: maven            # 同名构建锁跨进程串行（避免两个部署同时打包）

targets:
  prod:
    host: 10.0.0.10
    port: 22
    user: root             # 非 root 时设置 sudo: true（需要密码时另设 sudoAuth: password）
    # identityFile: ~/.ssh/id_ed25519   # 留空默认使用 ~/.ssh 默认私钥 / ssh-agent，或在「本机设置」里单独指定
    root: /opt/myapp       # 部署根目录：部署时自动创建，必须归 root、其他用户不可写
    runAs: myapp           # 服务运行用户（非 root；服务器上没有时部署会自动创建）
    keepReleases: 5

apps:
  - name: api
    type: java             # java | binary | static | python | node | dotnet | docker | compose
    order: 10
    build: maven
    vars: {module: api, port: "8080"}
    artifact:
      path: api/target/api.jar
      verify:
        springBoot: {}
    service:
      runtime: {java: 17}  # 由 Ferry 自动提供 JDK 17；改用服务器已有 Java 时换成 java: /usr/bin/java
      jvmArgs: [-Xms256m, -Xmx512m, -Dfile.encoding=UTF-8, "-Dlogging.file.path=${logs}"]
      args: ["--spring.profiles.active=${profile}"]    # [ ] { } 里的 ${…} 要加引号
      envFile: -/etc/myapp/myapp.env          # - 开头：文件不存在也不报错
      diagLogs: ["${logs}/spring.log"]
      health: {tcp: "${port}", timeout: 180s}

  - name: web
    type: static
    order: 20
    build: {command: npm run build, workdir: web}
    artifact: {path: web/dist}
    static:
      port: 8081           # 由 Ferry 自动独立运行 nginx；共用已安装 nginx 时加 nginxInstance；接管已有站点改用 siteDir
      proxy:
        /api/: http://127.0.0.1:8080
`
