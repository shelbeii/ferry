# 11. CI 动态变量、发布占位符、多环境域名参数化与安全/CLI 补丁

## 现状

- **变量展开与占位符**：`internal/config/vars.go` 已将 `release` 写入 `BuiltinNames`，但 `internal/engine/render.go` 的 `remoteScope` / `localScope` 从未赋值 `${release}`，也没有 `${git.commit}` / `${git.short}` / `${git.branch}` / `${git.tag}`。
- **临时变量覆盖**：`cmd/ferry/main.go` 尚无 `--var k=v` 与 `FERRY_VAR_*` 注入；`ferry local var` 会持久化改写 `local.json` 且仅支持预声明变量。
- **HTTPS 域名与实例参数化**：`internal/config/https.go` 在 YAML 校验期直接用 `reDomain` 校对 `domains`，未允许 `${...}`，且 `app.https.nginxInstance` 禁止 `${...}`（而 `static.nginxInstance` 已支持展开）。
- **CI 密钥目标维度**：`internal/engine/appsecrets.go` 仅读取 `FERRY_SECRET_<APP>_<VAR>`，缺少按目标区分的环境变量。
- **穿插修复的小缺陷**：
  - `cmd/ferry/main.go` 中 `ferry preflight <t> --json` 存在问题时仍返回退出码 `0`（仅非 JSON 模式返回 `1`），CI 门禁容易误放行；
  - `internal/engine/engine.go` 与 `internal/engine/docker.go` 构建子进程环境变量剥离遗漏 `FERRY_DNS_*`、`FERRY_NOTIFY`、`FERRY_NOTIFY_SECRET`；
  - `internal/secret/index.go` 未将 `ferry-secret/...` 归类为 `KindApp`；
  - `internal/engine/audit.go` 的 `LocalAuditLog` 仅读取当前 `audit.jsonl`，忽略轮转后的 `audit-*.jsonl`；`internal/proto/audit.go` 漏记 `ssh-kick` 与软件配置 `apply`/`associate`；
  - `internal/update/sig.go` + `scripts/signsums` 的 `ferry-sig v1` 未绑定可选 `version:` 字段（向后兼容旧签名，新签名可防 Linux 同名产物回放降级）。

## 目标与不做

**目标**：
1. 支持 CLI `--var k=v`（可多次传入）与环境变量 `FERRY_VAR_<KEY>`，在不修改 `ferry.yaml` 和 `local.json` 的前提下覆盖或新增变量（优先级：CLI `--var` > `FERRY_VAR_*` > 本机设置 `local.json` > `targets.<t>.vars` > 顶层 `vars`）。
2. 在部署与预览阶段向变量作用域注入真实可用的内置变量：`${release}`（本次发布 ID，预览期使用确定性占位或最新 ID）、`${git.commit}`、`${git.short}`、`${git.branch}`、`${git.tag}`。
3. 允许 `static.https.domains`、`app.https.domains`、`app.https.nginxInstance`、`app.https.upstream`、`app.https.cert`/`key` 使用 `${var}` 并在渲染期展开后再校验域名与实例格式。
4. 支持 `FERRY_SECRET_<TARGET>_<APP>_<VAR>` 优先于 `FERRY_SECRET_<APP>_<VAR>`。
5. 一次性修复上述 5 项安全/CLI/审计/签名小补丁。

**不做**：
- 不引入复杂模板引擎（保持 Ferry 简洁的 `${name}` 替换语法，避免配置变成编程语言）；
- 不破坏旧版本 `ferry-sig v1` 签名文件（无 `version:` 头时沿用既有验签逻辑）。

## 配置与命令行

```yaml
vars:
  image_tag: latest
  domain: staging.example.com

targets:
  staging:
    vars: { domain: staging.example.com, nginx_inst: shared }
  prod:
    vars: { domain: api.example.com, nginx_inst: prod-nginx }

apps:
  - name: api
    type: docker
    docker:
      image: registry.example.com/team/api:${image_tag}
    https:
      domains: ["${domain}"]
      nginxInstance: "${nginx_inst}"
```

```bash
ferry deploy prod --var image_tag=v1.4.2 --yes
FERRY_VAR_IMAGE_TAG=v1.4.2 ferry plan prod --units
FERRY_SECRET_PROD_API_DB_PASSWORD=xxx ferry deploy staging,prod --yes
```

## 各层改动

- **`internal/config`**：
  - `vars.go`：`BuiltinNames` 补充 `git.commit`、`git.short`、`git.branch`、`git.tag`；提供 `ApplyRuntimeVars(f *File, overrides map[string]string)`（同时支持按环境变量名大小写不敏感匹配已有 `vars` 键）；
  - `https.go`：`domains`、`app.https.nginxInstance` 允许包含 `${...}`（加载期检查变量语法，展开后复用 `reDomain` 严格校验）。
- **`internal/gitinfo`**：补充 `Tag` 字段（`git describe --tags --exact-match` 或空）。
- **`internal/engine`**：
  - `render.go`：`remoteScope` / `localScope` 注入 `release`、`git.commit`、`git.short`、`git.branch`、`git.tag`；`backendhttps.go`、`nginxconf.go` 展开 `domains`、`nginxInstance`、`cert`、`key` 后二次校验；
  - `appsecrets.go`：CI 密钥优先查 `secret.TargetAppEnv(target, app, name)`，回退 `secret.AppEnv(app, name)`；
  - `engine.go` / `docker.go`：构建子进程剥离增加 `FERRY_DNS_`、`FERRY_NOTIFY` 前缀；
  - `audit.go`：`LocalAuditLog` 按时间倒序合并读取 `audit.jsonl` 与轮转文件 `audit-*.jsonl`。
- **`internal/secret` / `internal/proto` / `internal/update` / `scripts/signsums`**：
  - `secret/index.go`：识别 `ferry-secret/` 前缀归类为 `KindApp`；`secret.TargetAppEnv`；
  - `proto/audit.go`：补全 `ssh-kick`、`swconfig-apply`、`swconfig-associate`；
  - `update/sig.go` + `update/update.go` + `scripts/signsums`：支持可选 `version: <tag>` 行并校验目标版本匹配。
- **`cmd/ferry`**：
  - 解析重复 `--var k=v` 与 `FERRY_VAR_*`，传入 `config.ApplyRuntimeVars`；
  - `preflight --json` 在 `len(p.Problems) > 0` 时返回退出码 `1`（仍正常输出 JSON 结果）。
- **桌面版 & Schema**：同步 `desktop/src/editor/schema.ts`、`internal/config/schema.json`、`internal/config/testdata/fields.txt` 与文档。

## 兼容与边界

- 不传 `--var` 且不写 `${domain}` 时行为 100% 不变；
- `FERRY_VAR_FOO_BAR` 若 `vars` 中已存在不区分大小写的键（如 `foo_bar` / `fooBar` 对应 `foo_bar`），优先覆盖同名键，否则以小写键写入；
- `https.domains` 展开后若为空或含非法字符/协议头，在 `Spec()` / `plan` / `preflight` 即报错拦截，绝不生成损坏的 nginx 配置；
- 非 git 仓库目录部署时 `${git.*}` 展开为空字符串（若引用了它则明确返回空或由校验拦截空镜像 tag）。

## 测试与验收

- 单元测试：
  - `internal/config`：`--var` 优先级、大小写匹配、`domains` / `nginxInstance` 变量校验与非法展开拦截；
  - `internal/engine`：`${release}` 与 `${git.*}` 渲染、多目标不同 `domain` 展开、`FERRY_SECRET_<TARGET>_<APP>_<VAR>` 优先级、构建剥离 `FERRY_DNS_*`/`FERRY_NOTIFY*`、`LocalAuditLog` 跨轮转读取；
  - `internal/secret`：`ferry-secret/` 索引归类；
  - `internal/update`：带 `version:` 签名的正常验签与版本回放拒绝、兼容无 `version:` 旧签名；
  - `cmd/ferry`：`preflight --json` 有问题时退出码为 `1`、`--var` 重复参数解析。
- 验收：`go vet ./... && go test ./...` 全绿，文档链接检查 0 错误。
