# 第六批修复与回归复核

2026-12-21 · 接续[第五批记录](project-review-2026-12-20-batch-5.md)，处理[独立复核](project-review-2026-12-19-verification.md)剩余的 #03、#21、#22、#27、#33。另复现并修复[第一批记录](project-review-2026-12-19-batch-1.md)末尾的端口查询取消异常。

## #03 部署来源核验

[部署预览和执行](../internal/engine/gitsource.go)都核对构建步骤、产物、附带文件、Docker 构建目录和每份 Compose 文件。某项来源无法核实时，其他目录中的有效提交仍然保留，且不会消除风险提示。[变更清单](../internal/engine/changes.go)也会在首次部署时显示原因。[Git 命令缺失](../internal/gitinfo/gitinfo.go)会明确提示安装与 PATH 问题。

沿用[严格模式的约定](config.md)。默认仅警告。启用 `git.requireClean` 后，无法核实的来源仍阻止部署，包括仓库外产物和没有本地构建的现成镜像。核验范围是本地 Git 工作区，不能据此证明某个镜像或产物确实由该次提交生成。

[来源回归测试](../internal/engine/source_review_test.go)覆盖干净工作区、第二份 Compose 文件和附带文件所属仓库有变更、纯镜像、本地 Docker 构建、多个应用共享提交、仓库外产物及缺少 Git。复查时还复现了通知里的提交号混入提示文字。[通知](../internal/engine/notify.go)改用纯短提交号，[回归测试](../internal/engine/notify_merge_test.go)同时检查单台、多台和按应用记录的通知。

## #21 SSH 隧道退出与排空

[独立命令行](../cmd/ferry/forward.go)等待本次打开的隧道。监听异常时以错误退出，取消旧请求不会关闭同地址的新实例。[转发管理](../internal/engine/forward.go)默认仅列出活跃和排空中的隧道。`forward list --include-failed` 可查看当前进程最近 10 分钟内最多 32 条监听异常，重开同一隧道会清除其故障记录。[总览](../desktop/src/components/OverviewView.vue)和[隧道面板](../desktop/src/components/TunnelDrawer.vue)分开显示排空和监听异常，已关闭项不计入活跃数量。

[等待与重开测试](../internal/engine/forward_wait_test.go)主动中断监听并检查退出结果。[真实 OpenSSH 测试](../internal/engine/forward_ssh_test.go)覆盖本地转发、反向转发、SOCKS5 和网站转发。排空时拒绝新连接，在途请求可以完成，最后一条连接退出后自动释放。HTTP 排空时主动清理空闲连接，其他共享 SSH 会话仍可用。

## #22 上传和下载冲突

- [传输层](../internal/remote/files.go)在写入前检查同批上传的同名项，包含当前目录与另一条路径展开后重叠的情形。`--overwrite` 也不会让两份输入争写一个目标。
- 下载用同一份路径规划做重名编号、冲突检查和实际保存。按选择顺序列出根项，另列发生改名的子项。已有目录可以整棵跳过，覆盖时仍拒绝文件与目录类型冲突。Windows、Linux、macOS 优先使用禁止覆盖的移动操作，不能使用时尝试硬链接。两者都不可用就报错，避免破坏后来出现的文件。
- [CLI](cli.md)可选 `--keep-paths`、`--skip-existing`，后者与 `--overwrite` 互斥。[AI 和 MCP](guides/ai-mcp.md)每次独占一个下载目录，支持 `keepPaths`。三个入口均返回 `mappings` 中的实际路径。[桌面端](../desktop/src/components/FilePanel.vue)遇到冲突默认跳过已有项，只有明确选择覆盖才会覆盖，完成通知定位到实际保存路径。

[传输测试](../internal/remote/transfer_batch_test.go)检查自动编号、大小写、子目录、跳过、并发写入、链接目录和取消。[引擎测试](../internal/engine/files_batch_test.go)覆盖连接前拦截及 12 个并发请求创建独立目录。[文件面板测试](../desktop/src/components/FileDownload.test.ts)覆盖默认跳过、显式覆盖、取消和关闭面板。真实 SFTP 还核对了 CLI、AI 和 [MCP](../internal/mcpserver/download_ssh_test.go) 映射所指文件的内容。

## #27 大目录扫描反馈

[终端](../internal/ui/console.go)在总字节数未知时显示扫描进度。交互终端原地刷新，重定向时限制输出频率。上传、下载均发送扫描完成提示。[终端测试](../internal/ui/scan_test.go)覆盖空目录、连续任务和转入百分比进度。扫描完成时取消的测试检查了本机目录没有产生新文件。

## #33 并发检测与请求取消

[常驻连接](../internal/engine/agentserve.go)在启动协程前取得本次探活间隔和超时。[CI](../.github/workflows/test.yml)在全仓竞态检测前构建双架构 Agent，并加入隔离的 OpenSSH 与 SFTP 验收。原探活问题是预防性修改，复核期间未观测到该处的竞态报告。

加强[排队与取消测试](../internal/agent/serve_test.go)后，原代码中两个等待者出现内部错误，发起者取消却返回成功。[共享扫描](../internal/agent/firewallcache.go)现已丢弃取消后的不完整结果，有效的等待者会重新核对版本并合并扫描。[端口查询](../internal/agent/firewall.go)收到取消时明确返回已取消，避免读取空结果。[缓存测试](../internal/agent/firewallcache_test.go)分别验证端口页和应用状态两种缓存，确认仍在等待的请求取得新结果。

## 验证结果与边界

| 检查 | 本地结果 |
| --- | --- |
| `gofmt -l internal cmd scripts`、`go vet ./...`、`git diff --check` | 通过。Git 提示 4 个已有文件的换行符后续会转换 |
| `go test -count=1 ./...` | 重新编译 Linux amd64 和 arm64 内嵌 Agent 后，37 个有测试的包通过 |
| `go test -race -ldflags='-linkmode=external' -count=1 ./...` | Windows 全仓 37 个有测试的包通过 |
| 重复验证 | 探活重连、隧道生命周期和下载目录并发创建的竞态用例通过 15 轮。端口查询取消及缓存用例通过 Windows 竞态检测 10 轮和隔离 Linux 测试 12 轮 |
| 桌面端 | `npx vitest run` 通过 96 个文件、634 项测试，`npx vue-tsc --noEmit` 通过。Vite 生产配置内存构建得到 204 个输出，未覆盖 dist |
| [OpenSSH 与 SFTP 验收脚本](../test/e2e/forward-ssh.sh) | 在无外部网络的 Ubuntu 22.04 容器通过转发、排空、下载路径和文件内容检查。CLI 同时检查了 JSON 结果及普通终端的跳过、保留路径和扫描提示 |
| 文件保存 | Windows 并发落盘、迟到的同名文件和批量传输用例通过 8 轮，隔离 Linux 传输用例通过 3 轮。macOS arm64 远程文件包交叉编译通过 |

桌面交互采用 Vue 组件测试和模拟命令响应。未在打包的 Tauri 窗口、实体 FAT32/exFAT 卷或 macOS 真机上验证。CI 已更新，未触发远程 GitHub Actions。未连接生产服务器。

按[独立复核](project-review-2026-12-19-verification.md)编号统计，六批记录覆盖 28 个需要后续处理的编号。其余 #04、#10、#14、#23、#25 在独立复核中未发现原问题复发，未重复列作本轮修复。
