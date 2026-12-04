# 13. SSH 跳板机（ProxyJump）、代理、~/.ssh/config 导入与交互式 MFA

## 现状

- `internal/remote/ssh.go` 仅支持 TCP 直连（`net.Dialer.DialContext("tcp", addr)`），不支持跳板机（Bastion / ProxyJump）或 SOCKS5 / HTTP CONNECT 代理。
- `internal/config/config.go` 的 `Target` 无 `jump` / `proxy` 字段，也无导入本机 `~/.ssh/config` 主机配置的能力。
- `internal/remote/ssh.go` 的 `keyboard-interactive` 回调对所有非回显问题直接填入同一份 SSH 密码，在服务器启用 Google Authenticator / Duo / 堡垒机 OTP 二次验证时会认证失败。
- `internal/engine/netproxy.go` 的 HTTPS `CONNECT` 隧道直连上游，未遵守本机 `HTTP_PROXY`/`HTTPS_PROXY` 环境变量。

## 目标与不做

**目标**：
1. **SSH 跳板机（`jump`）**：支持 `targets.<t>.jump` 引用项目内/连接库中的另一台目标名，或直接内联对象 `{host, port, user, auth, identityFile, hostKey}`，支持最多 3 跳链式跳转（带环检测），跳板机同样严格校验主机公钥（`known_hosts` / `hostKey`）。
2. **SSH 代理（`proxy`）**：支持 `targets.<t>.proxy`（`socks5://[user:pass@]host:port` 或 `http://[user:pass@]host:port`），通过代理建立到目标或跳板机的 TCP 隧道（桌面端与 CLI、本机设置 `local.json` 均可覆盖）。
3. **导入 `~/.ssh/config`**：提供 `ferry ssh-config list` 与桌面端「从 ~/.ssh/config 导入」入口（解析 `Host`、`HostName`、`User`、`Port`、`IdentityFile`、`ProxyJump`，跳过通配符 `Host *` 仅继承默认项）。
4. **交互式 MFA / TOTP 挑战**：区分密码提示与动态验证码/OTP 提示，CLI 终端交互询问、桌面版通过认证队列弹窗询问（不落盘、不写入凭据库）。
5. **修复 `netproxy.go` HTTPS 隧道上游代理**：当本机配置了 `HTTPS_PROXY` 时，经上游 HTTP `CONNECT` 代理建立隧道。

**不做**：
- 不执行 `~/.ssh/config` 中任意 `ProxyCommand` shell 命令（避免配置文件夹带任意本机命令执行的安全隐患）；
- 不接管企业专有 Web 堡垒机 API（如 JumpServer 专属私有协议，标准 SSH 跳板协议直接可用）。

## 配置怎么写

```yaml
targets:
  bastion:
    host: 203.0.113.10
    user: ops
    hostKey: SHA256:...

  prod-a:
    host: 10.0.1.21
    user: deployer
    sudo: true
    jump: bastion              # 引用同配置的另一个目标，或写内联对象 / user@host:port
    # proxy: socks5://127.0.0.1:1080
```

同时支持内联写法与多跳列表：
```yaml
targets:
  prod-b:
    host: 10.0.2.30
    jump:
      host: 203.0.113.10
      port: 2222
      user: ops
      identityFile: ~/.ssh/bastion_ed25519
      hostKey: SHA256:...
```

本机设置 `local.json` 允许针对当前电脑覆盖 `proxy` 和 `jump` 认证私钥。

## 各层改动

- **`internal/config`**：
  - `Target` 与 `LocalTarget` 新增 `Jump *JumpSpec`（自定义 `UnmarshalYAML` 支持字符串 `"bastion"` / `"user@host:port"` 或结构体）和 `Proxy string`；
  - 校验跳板机引用存在性、防自环/多跳环（上限 3 跳）、代理 URL 协议白名单（`socks5` / `socks5h` / `http` / `https`）；
  - 更新 `schema.ts`、`schema.json`、`fields.txt`。
- **`internal/remote`**：
  - `proxy.go`：纯 Go 实现轻量 SOCKS5（无认证/用户名密码，RFC 1928/1929）与 HTTP `CONNECT` 拨号器，支持 `context` 取消与超时；
  - `ssh.go`：`Options` 新增 `Jump *Options`、`ProxyURL string`、`Challenge func(name, instruction string, questions []string, echos []bool) ([]string, error)`；`dialSSHContext` 递归拨号跳板机并经 `jumpClient.Dial("tcp", addr)` 创建 `ssh.NewClientConn`，`Client.Close()` 级联释放跳板连接；
  - `sshconfig.go`：纯 Go `~/.ssh/config` 只读解析器（支持 `Include`、`Host` 继承、展开 `~` 与 `%h`/`%p`/`%r`）。
- **`internal/engine`**：
  - `pool.go`：连接池 key 纳入 `Jump` 链与 `ProxyURL` 指纹，配置变更自动换连；
  - `session.go`：组装 `Jump` 链（支持环检测与每跳凭据/主机公钥回调）、接入 MFA 挑战回调；
  - `netproxy.go`：HTTPS `CONNECT` 隧道感知 `http.ProxyFromEnvironment` 上游代理。
- **`cmd/ferry` & 桌面端**：
  - 新增 `ferry ssh-config list [--file path] [--json]`；
  - 桌面端 `AddTargetDialog.vue`、`ConnectionDialog.vue`、`LocalDialog.vue` 支持配置跳板机、代理与一键从 `~/.ssh/config` 导入；`SecretDialog.vue` 适配一次性 MFA 验证码弹窗。

## 出错与边界

- 跳板机未知主机公钥时，返回明确的 `UnknownHostError`（标明是哪一台跳板机），避免与目标机指纹混淆；
- 跳板机断线时，目标连接的保活监视同步标记 `dead`，下次操作自动整链重建；
- `ferry serve` 传递代理地址中如含密码，在日志、连接池状态、审计中统一脱敏；
- `ProxyURL` 非法或跳板机形成环时，在配置校验阶段即拦截。

## 测试与验收

- 单元测试：
  - `internal/remote`：本地内置 mock SSH server 测试单跳/双跳 `ProxyJump`、跳板主机公钥校验失败、本地 mock SOCKS5 与 HTTP `CONNECT` 代理拨号、交互式 MFA 挑战问答、`~/.ssh/config` 解析器；
  - `internal/config`：`jump` 字符串/对象反序列化、环检测、代理协议校验；
  - `internal/engine`：连接池 key 变更失效、`netproxy` 经上游代理建立 HTTPS `CONNECT` 隧道测试。
- 验收：`go test ./...` 与前端测试全绿，通过内存/回环 SSH 服务器完成端到端跳板机命令执行与 SFTP 上传测试。
