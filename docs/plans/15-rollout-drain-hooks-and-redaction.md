# 15. 多节点摘流量钩子、单次迁移钩子、钩子密钥注入、精准脱敏诊断与非 root 依赖安装

## 现状

- **多节点摘流量未做**：`docs/plans/04-multi-target-rollout.md` 的第 5 步 `rollout.drain` 尚未实现，未开双槽位不停机的应用在多台切换时会短暂丢请求。
- **钩子缺少多目标协调与密钥访问**：
  - `hooks.beforeSwitch` 在多台部署时每台都会重复执行，无法安全跑数据库迁移（Flyway/Prisma/Django/Alembic）；
  - `internal/agent/hook.go` 禁止读取 `.ferry-secrets.env`，使用 `service.secrets` 保管 `DB_PASSWORD` 的应用无法在迁移钩子中拿到凭据；
  - `hooks` 不支持手动回滚前后钩子（`beforeRollback` / `afterRollback`）。
- **启用应用密钥后诊断完全失明**：`internal/agent/deploy.go`（`diag()`）和 `internal/agent/job.go`（`run-job`）只要 `hasAppSecrets()` 为真就直接跳过全部日志输出，而不是把已知密钥值替换脱敏。
- **服务端依赖安装权限过高（安全补丁）**：`internal/agent/dirapp.go` 当前以 `root` 身份运行 `pip install`、`npm ci`、`pnpm`、`yarn`，第三方包生命周期脚本具备 root 权限。

## 目标与不做

**目标**：
1. **`rollout.drain`**：支持配置在指定负载均衡宿主机（`host: <target>`）或当前目标机上于切换前摘流（`before`）、等待排空（`wait`）、切换后恢复（`after`，即使失败也按策略尝试恢复或标明状态），命令中支持 `${target.name}`、`${target.host}`、`${project}`。
2. **`hooks` 增强**：
   - `once: true`：一次多目标部署中仅在**首个待切换目标**执行（其余目标自动跳过并输出日志），适合全集群共享的数据库迁移；
   - `secrets: true`（或列出需要注入的密钥名列表 `secrets: [DB_PASSWORD]`，默认 `false` 保持最小权限）：允许 `beforeSwitch`/`afterSwitch` 从版本目录 `.ferry-secrets.env` 读取显式声明的密钥环境变量；
   - 新增 `hooks.beforeRollback` 与 `hooks.afterRollback`，手动回滚时可选执行。
3. **精准密钥脱敏恢复诊断与任务输出**：
   - Agent 侧新增 `secretRedactor`：加载当前应用 `.ferry-secrets.env` 中的已知密钥值（长度 ≥ 4，含原文、base64、URL 编码形式），对 `diag()` 诊断日志、钩子输出和 `run-job` 实时输出做精准 `******` 替换，**不再因使用应用密钥就完全屏蔽故障日志**。
4. **服务端依赖安装降权（安全补丁）**：
   - `internal/agent/dirapp.go` 预先将依赖安装缓存目录与临时 HOME 属主交给应用 `runAs` 用户，再通过 `runuser -u <runAs>`（或指定 UID/GID）执行 `pip` / `npm` / `pnpm` / `yarn`，安装完成后改回 `root:<group>` 只读布局。

**不做**：
- 不做云厂商 SLB 私有 SDK 硬编码（通过通用 `rollout.drain.before`/`after` 脚本即可对接任意 Nginx/HAProxy/阿里云/腾讯云 CLI）；
- 不支持自动生成 SQL 逆向回滚脚本。

## 配置怎么写

```yaml
rollout:
  batch: 1
  onFailure: rollback
  drain:
    host: lb                                        # 可选：targets 里的目标名；不写则在当前切换的目标机执行
    before: "/opt/lb/drain.sh off ${target.host}"
    after:  "/opt/lb/drain.sh on  ${target.host}"
    wait: 10s
    timeout: 1m

apps:
  - name: api
    type: java
    service:
      secrets: [DB_PASSWORD, JWT_SECRET]
    hooks:
      beforeSwitch:
        - run: "./migrate.sh"
          once: true                # 多台部署时仅在第一台执行
          secrets: [DB_PASSWORD]    # 显式按需注入密钥（也可写 true 注入全部）
      afterRollback:
        - run: "/opt/scripts/notify-cache-clear.sh"
          optional: true
```

## 各层改动

- **`internal/config`**：
  - `rollout.go`：新增 `RolloutDrain{Host, Before, After, Wait, Timeout}` 与校验（`host` 若填须在 `targets` 中存在）；
  - `config.go`：`Hook` 新增 `Once bool` 与 `Secrets HookSecrets`（支持 `bool` 或 `[]string`）；`Hooks` 新增 `BeforeRollback`、`AfterRollback`；
  - 同步 `schema.ts`、`schema.json`、`fields.txt`。
- **`internal/proto`**：
  - `Hook` 新增 `Once bool`、`SecretsAll bool`、`SecretNames []string`；
  - `AppSpec` 新增 `BeforeRollback`、`AfterRollback`。
- **`internal/engine`**：
  - `rollout.go`：`switchAll` 集成 `drain.before` → `wait` → 切换 → `drain.after`（`defer` 或失败保护逻辑确保已摘流节点在回滚后能按配置挂回或给出明确告警）；多目标切换时标记首个目标执行 `Once` 钩子，其余目标从 `AppSpec` 过滤掉 `Once` 钩子并提示「已在首台执行，跳过」；
  - `render.go`：渲染新钩子字段。
- **`internal/agent`**：
  - `redact.go`（新）：从 `.ferry-secrets.env` 构造 `secretRedactor`，在 `diag()`、`hook.go`、`job.go` 中逐行脱敏后正常输出；
  - `hook.go`：按 `SecretsAll`/`SecretNames` 精准读取 `.ferry-secrets.env` 并注入钩子环境；
  - `ops.go`：`rollback` 支持执行 `BeforeRollback` / `AfterRollback`；
  - `dirapp.go`：以 `runAs` 非 root 身份执行 `pip`/`npm`/`pnpm`/`yarn`。

## 测试与验收

- 单元测试：
  - `internal/config`：`rollout.drain`、`hooks.once`、`hooks.secrets`（bool/列表）及回滚钩子校验；
  - `internal/engine`：多目标 `rollout.drain` 顺序（含切换失败恢复）、`hooks.once` 仅在首台执行；
  - `internal/agent`：`secretRedactor` 脱敏原文/base64/URL 编码、`diag()` 与 `run-job` 含密钥时正常输出且不泄露明文、`hookEnv` 按白名单注入密钥、`dirapp.go` 验证调用非 root 用户命令。
- 验收：`go test ./...` 与前端测试全绿。
