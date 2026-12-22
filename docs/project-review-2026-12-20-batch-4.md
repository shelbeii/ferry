# 第四批修复与回归复核

2026-12-20 · 接续[第三批记录](project-review-2026-12-20-batch-3.md)。[独立复核](project-review-2026-12-19-verification.md)在前三批之后按影响安排，本批将[原审计](project-review-2026-12-18-audit.md)中工作台和任务流程有关的 #30、#32、#28、#20、#31 一起处理。#31 另用实际浏览器验收。

## #30 任务取消、文件传输与关窗

[统一状态显示](../desktop/src/taskPolicy.ts)覆盖任务列表、详情、总览时间线和项目最近任务。请求取消时显示“正在取消”，本地任务停止后提示核对结果。取消任务从失败计数和失败筛选中排除，仍可在全部和已结束中查看。已确认成功的任务按成功处理。安装任务重查得到明确的远端结果后，以该结果更新记录。

- [任务状态](../desktop/src/state.ts)区分停止请求和最终退出。发送取消失败会恢复原步骤、修正持久化记录并允许重试。用户要求停止后到达的认证请求不会重新触发交互。
- [文件面板](../desktop/src/components/FilePanel.vue)和[预览下载](../desktop/src/components/FilePreviewDialog.vue)共享[传输状态](../desktop/src/fileTransfer.ts)。上传、下载、压缩、解压分别提示可能留下的内容。重复点击只发一次取消请求，传输结束后从活动列表移除。
- [主窗口](../desktop/src/App.vue)关闭前汇总正在执行的任务、独立文件操作和终端。部署按最近阶段说明，SQL、CSV、软件安装及本机运行环境下载分别说明影响。保留用户原有的关窗确认设置。

复核发现[通信层](../desktop/src/platform.ts)曾忽略取消发送失败，导致界面可能一直等待。主动停止现在可以收到失败反馈。覆盖见[任务取消测试](../desktop/src/state-cancel.test.ts)、[操作反馈测试](../desktop/src/taskFeedback.test.ts)和[模拟开发桥接](../desktop/src/transferCancel.test.ts)。验证了发送失败后发生传输错误仍保留真实原因、停止请求早于退出、成功与取消交错、迟到的认证和远端安装结果。

## #32 AI 确认条件

项目入口、设置、[助手空对话与开关提示](../desktop/src/components/AiDrawer.vue)和[英文首页](../README.en.md)已按现有审批规则说明。[提示逻辑](../desktop/src/aiAccess.ts)根据目标和所选等级区分启动、重启及停止，覆盖只读、生产目标和独立连接。[使用指南](guides/ai-mcp.md)列出测试环境重启、生产请求及数据库写入三个场景，并说明外部编辑器审批由 MCP 设置控制。本批未扩大 AI 执行权限。[回归测试](../desktop/src/aiAccess.test.ts)核对不同等级及切换目标后的限制。

## #28 项目状态统计与刷新

[总览](../desktop/src/components/OverviewView.vue)中只读过配置的项目保持“未检测”。[检测数](../desktop/src/overview.ts)只计算已有检查结果或明确失败的项目。部分检查、断连、失败、过期均不能判为全部正常。总览手动刷新继续仅复用本次成功读取过的活跃连接，最多并发三台。断开时提示跳过，保留旧读数并标出断开状态。进入项目可重新连接。

[侧栏](../desktop/src/projectCoverage.ts)在五分钟有效期结束后撤销完整状态，优先显示异常和过期信息。只为最近一次到期安排计时器。配置变化后重新计算，组件销毁时清理。[项目页](../desktop/src/components/ProjectView.vue)整页刷新期间，读取配置或应用状态超时均会登记失败。切换项目、替换请求和离开页面不计入失败。新请求完成后，旧请求不能覆盖新状态。

[项目页回归](../desktop/src/components/ProjectView.test.ts)覆盖超时、切页和重试，并保留冷启动场景。[统计测试](../desktop/src/reviewTasks.test.ts)覆盖零检查、部分成功、过期、换机、断连、恢复以及计时器释放。

## #20 历史记录与中断恢复

[任务清理](../internal/taskhist/taskhist.go)继续仅按已结束记录执行原清理策略。总占用计入受保护记录，超限不会强删运行中任务。[命令行](../cmd/ferry/tasks.go)返回实际字节、超限标记及提示。任务抽屉和设置展示提示，超限解除后清除。中断、已停止和取消请求中的未完结节点以静态“最后已知阶段”显示，保留各节点已经确认的终态。

[清理测试](../internal/taskhist/active_test.go)覆盖刚好达标、超一字节、不限大小、保护正在保存的文件和重启后释放空间。[命令行测试](../cmd/ferry/tasks_test.go)覆盖普通清理、清理全部、JSON 与文本提示。

## #31 总览键盘操作与焦点

项目、连接列表和卡片、隧道与任务的主操作改用原生按钮。快捷操作和重试与主操作分开，移除了外层按钮角色和手动按键转发。保留鼠标点击行内空白处进入的行为。焦点轮廓向内绘制，避免被滚动面板裁剪。

[组件测试](../desktop/src/components/OverviewKeys.test.ts)验证结构、主操作、重试及刷新。浏览器复核额外发现 Element Plus 提示框默认会拦截 Enter 和空格。总览按钮的提示框现在将这两个键留给浏览器。[浏览器回归脚本](../test/e2e/overview-keyboard.py)编译真实总览组件和 Element Plus，以模拟数据在离线 Chromium 中验证九个入口，每个入口分别按 Enter 和空格，检查只触发一次预期动作及焦点框样式。另用空格切换卡片视图。

## 验证结果

| 检查 | 结果 |
| --- | --- |
| `gofmt -l internal cmd scripts`、`go vet ./...`、`git diff --check` | 通过。Git 对少数文件提示换行符转换 |
| `go test -count=1 ./...` | 36 个包通过 |
| `go test -race -ldflags='-linkmode=external' -count=1` | taskhist、cmd/ferry、agent、engine、remote、dbx、auditpage 七个包通过 |
| desktop 下 `npx vitest run`、`npx vue-tsc --noEmit` | 94 个文件、611 项测试及类型检查通过 |
| Vite 生产配置内存构建 | 204 个输出，项目、总览、任务、文件、助手和设置入口均生成，未覆盖 dist |
| `python test/e2e/overview-keyboard.py` | 9 个入口各 2 种按键通过。需要 desktop 依赖、Python Playwright 及其 Chromium |

本机 Edge 启动后退出，浏览器测试使用已安装的 Chromium 无头环境。未在打包后的 Tauri 原生窗口或读屏软件中实测。服务器、通信错误及文件操作采用模拟数据，未连接生产服务器、传输业务文件或调用外部 AI。
