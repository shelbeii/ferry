# Ferry 五批修复独立复核

2026-12-19 · 对照 [最初评审](project-review-2026-12-15.md) 和 [Gemini 复核](project-review-2026-12-18-audit.md)。检查的是 `f7b5ed8` 之上的本地工作区。工作区已有后续修改，以下按当前文件定位。没有改动产品代码或原报告。

**Gemini 列为第一优先级的 7 个编号都有实质问题。最应提前的是 #02。** 在摘流发布场景，旧服务已经失败，版本核对仍可能通过并触发恢复流量命令。#18 的 CSV 错误落盘也应优先处理。原报告中“3 项完全完善、19 项基本完善、8 项部分修复”是主观分组，混合了原问题、回归、新发现和改进建议，不适合直接当成验收通过率。

本文中“复现”指用临时测试、模拟依赖或隔离数据库观测到了描述的行为。“代码确认”指调用链存在，没有实际操作生产服务器。测试复现的边界在文末列出。

## 1. 对 Gemini 第一优先级 7 项的判断

| 编号 | 判断和证据 | 修正范围与验收重点 |
|---|---|---|
| **09** | **成立，复现。** [AI 工具](../internal/engine/ai_patch.go#L443) 保存时带旧版本，随后生成的 apply 请求版本为空。[Agent](../internal/agent/softwareconfig.go#L87) 对空版本必然拒绝。另测得 [容器状态检查](../internal/agent/softwareconfig.go#L794) 对 `running starting` 和 `running unhealthy` 均报错，只有 healthy 或无探活的 running 能通过。 | “必败”限于这版 Agent 已走到 apply 的 AI/MCP 调用。保存可能已经完成，重复整次编辑有风险。[桌面端](../desktop/src/components/SoftwareConfigDialog.vue#L72) 会带版本。应绑定保存结果的新版本，透传实际反馈。Docker 的 [starting 是初始健康状态](https://docs.docker.com/reference/dockerfile/#healthcheck)，需要区分等待和失败。读取结果确为[扁平文档](../internal/agent/softwareconfig.go#L532)，[嵌套解析](../internal/engine/ai_patch.go#L315) 还会丢失路径和只读提示。 |
| **17** | **两处回归均复现。** 运行 [DeployDialog](../desktop/src/components/DeployDialog.vue#L60) 的真实响应式逻辑，模拟读取失败后按钮置灰，重新比较返回空数组后恢复。替换运行环境并刷新审阅，提交时 [旧快照](../desktop/src/components/DeployDialog.vue#L236) 导致弹窗关闭，未发起部署。 | “永久置灰”和“首次必败”过于绝对。应支持在审阅中完成认证、重读，在明确的环境切换后更新基准，继续拦截外部变更。直接放行读取失败会削弱审阅。[总览](../desktop/src/components/OverviewView.vue#L941) 也会给保留 retry 的成功备份显示“重跑”，但 [重做备份](../desktop/src/state.ts#L491) 不沿用还原回调。 |
| **19** | **成立，复现。** 用内存凭据库模拟旧凭据回收失败，再新建另一连接。磁盘已有一条新连接和一条待清理项，接口返回空结果和错误，原表单再次保存命中重名。[提交和清理](../internal/dbx/credentials.go#L54) 发生在不同阶段，[CLI](../cmd/ferry/db.go#L465) 跳过保存后的连接池关闭。 | [保存弹窗](../desktop/src/components/db/DbConnDialog.vue#L390) 会显示错误，仍停在新建态。[删除入口](../desktop/src/components/db/DbDrawer.vue#L1330) 缺少业务错误处理，[刷新与本地清理](../desktop/src/db.ts#L945) 可被跳过。是否呈现浏览器级未处理异常取决于 Vue 错误处理。应分别返回提交结果、待清理告警及重试入口。 |
| **29** | **成立，复现。** [多机报告器](../internal/engine/multi.go#L663) 经 [JSON 输出](../internal/ui/console.go#L326) 生成的普通错误只有带节点前缀的 msg。用同形数据运行 [诊断筛选](../desktop/src/taskPolicy.ts#L25)，普通错误被过滤，带 target 的 event 保留。中断时已有失败节点，其他未决节点不在选项内。 | 缺的是没有结构化 target 的普通行。逐机报告、阶段信息、带 target 的事件仍可用。应让后端标注所属目标，历史记录只匹配明确前缀，防止混入别台日志。 |
| **15** | **成立，有前提。** 在 PGlite 的 PostgreSQL 19 引擎用只读事务执行与 [序列读取](../internal/dbx/dump.go#L390) 和 [触发器读取](../internal/dbx/dump.go#L522) 相同的 SQL。无序列权限时先报 42501，随后报 25P02。回滚到保存点后第二条查询成功。 | 需要发生数据库语句错误且后续还有查询。普通导出可能整体失败。保护性备份仍在 [错误分支](../internal/dbx/dump.go#L130) 中止，受影响的是遗漏清单和诊断。只对允许降级的查询设置保存点，保留严格备份检查。参见 [PostgreSQL 事务说明](https://www.postgresql.org/docs/current/tutorial-transactions.html) 和 [错误码表](https://www.postgresql.org/docs/current/errcodes-appendix.html)。 |
| **18** | **CSV 路径成立，复现。** [导入失败](../cmd/ferry/db.go#L1054) 将错误交给 [JSON 输出](../internal/ui/console.go#L389)，[桌面保存](../desktop/src/state.ts#L672) 保留 error，[历史过滤](../internal/taskhist/taskhist.go#L124) 只识别 SQL 文件等场景。将模拟重复键错误交给真实 Save，任务正文和摘要文件都包含合成标记。 | 这是同类数据保护缺口，原 SQL 文件脱敏仍有效。实际内容取决于驱动回显，不能推断所有 CSV 错误都含原文。应覆盖正文、摘要缓存、旧记录及诊断导出，长期只留安全类别、阶段和计数。 |
| **24** | **成立，复现。** 用本机测试 SFTP 服务和已连接的额外客户端，分别模拟预先取消、本地文件缺失、零字节、空列表，四次回调计数均为 0。[注册位置](../internal/remote/parallel.go#L873) 在多处早退之后，且只走有任务分支。[连接池关闭](../internal/engine/session.go#L208) 只处理空闲池。 | 需实际借入额外连接。常规小文件走 [另一条上传路径](../internal/engine/engine.go#L1660)，不能说所有空文件都会泄漏。应保证每条借入连接恰好处置一次，并核对活跃表归零。没有测量连接在网络环境中会存活多久。 |

## 2. 第二优先级 6 项

| 编号 | 复核结果 | 影响边界 |
|---|---|---|
| **02** | **建议最先修，复现双向误判。** 以旧版本 ID 一致为前提，模拟旧常驻服务处于 failed 且有 Problem，新配置为 job，[复核函数](../internal/engine/rollout.go#L822) 返回成功。改成旧服务 active 且没有探针，新配置带 HTTP 探针，则被拒绝。通过复核后会 [执行恢复流量命令](../internal/engine/rollout.go#L742)。 | [接管前服务](../internal/agent/ops.go#L287)、[冲突单元](../internal/agent/deploy.go#L1009) 仍沿用新探针。[独立静态站点](../internal/agent/ops.go#L846) 未读已保存的版本探针，端口变化时另有 [局部防护](../internal/agent/nginxmove.go#L64)。转 job 可能残留 health.json，但 [监控已有 job 分支](../internal/agent/monitor.go#L619)，不必然触发误告警。应区分无探针、应有探针、历史未知，恢复流量前以实装类型与版本为准。 |
| **08** | **成立，复现。** [投递队列](../internal/agent/monitor_delivery.go#L92) 没有保留问题键。静默期间恢复，解静默后只发送旧 alert，队列清空。另一组测试让 A 在退避、B 投递新问题成功，历史显示 Delivered=true，A 仍待发且 Attempts 加一。 | [监控采集](../internal/agent/monitor.go#L846) 已有问题键，转入待发队列时丢失。同一项目目标和渠道的不同问题会互相阻塞。单次退避上限 64 分钟，多次失败可能更久。需逐问题、逐渠道核对，恢复时保留同批未恢复问题。 |
| **06** | **保留本地的操作缺失，保护规则有效。** 用两个本地模拟 S3 端点测试 [补传](../internal/agent/backupupload.go#L201)。仅更换凭据成功。切换端点后连续两次不确认和更换前缀后的旧令牌均被拒绝，新端点对象为 0。用当前令牌后新端点对象为 1，队列清空。 | [取消确认](../desktop/src/components/BackupDialog.vue#L291) 只保留原队列。[定时重试](../internal/agent/backup.go#L1605) 按备份项过滤，影响的是对应项。应提供明确的放弃补传操作，记录原因并把本地归档保留策略说清楚。不能将放弃记作送达。 |
| **30** | **代码确认。** [任务列表和详情](../desktop/src/components/TaskDrawer.vue#L403) 对取消的表达不一致，[总览](../desktop/src/components/OverviewView.vue#L356) 只按失败状态标记。[文件管理器](../desktop/src/components/FilePanel.vue#L944) 独立执行传输，[关窗提示](../desktop/src/App.vue#L238) 仍偏重部署。 | 应区分已请求取消、操作已停止、远端结果待核对。现有提示不足以判断远端操作结果。 |
| **32** | **三处绝对表述成立，一处说明不完整。** [项目入口](../desktop/src/components/ProjectView.vue#L1380)、[设置](../desktop/src/components/SettingsDialog.vue#L1306)、[空对话](../desktop/src/components/AiDrawer.vue#L1449) 与 [自动确认条件](../desktop/src/components/AiDrawer.vue#L1419) 不一致。 | [英文首页](../README.en.md#L15) 只概述人工审批，未明说每一步都要确认，建议补充限制。不能据文案推断实际审批逻辑失效。 |
| **28** | **计数问题复现。** 一个刚读完配置的项目，目标检查数为 0，[健康统计](../desktop/src/overview.ts#L94) 却返回 detected=1、state=unknown。[总览](../desktop/src/components/OverviewView.vue#L541) 显示黄色 0/N，[侧栏](../desktop/src/App.vue#L498) 未校验过期。 | 总览未把该项目判为健康。手动刷新仍用已有连接，断连后会失败。[外层超时](../desktop/src/components/ProjectView.vue#L536) 可能跳过失败登记，不能将切页主动取消也记作失败。 |

## 3. 其余 14 项

| 编号 | 复核结果 |
|---|---|
| 11 | [无损 CSV 选项](../desktop/src/components/db/DbTableView.vue#L307) 只在一处提供，树、对象页、查询结果和通用表视图入口仍用普通 CSV。[分批提交后的格式错误](../internal/dbx/import.go#L537) 确实漏报此前已提交数量，优先修此项。unknown 和 mixed 共用“覆盖”说明也不够准确。采用 COPY 命令计数是补强建议。 |
| 12 | 构造带 COPY 中止原因的 [错误对象](../internal/dbx/import.go#L79)，显示结果仅有计数。应提供安全原因分类和最后成功语句编号，避免直接输出含业务值的原始 Cause。 |
| 13 | 用压缩后 74 字节的 SQL 测得 [解析器](../internal/dbx/import.go#L843) 读数为 10,000 字节，[前端百分比计算](../desktop/src/components/TaskDrawer.vue#L460) 可能超出范围。未验证组件最终绘制效果。[入口已拒绝非零偏移](../internal/dbx/import.go#L106)，内部 Seek 分支仍有测试调用。 |
| 03 | 模拟纯拉取镜像且无构建步骤，得到“找不到可核实的 Git 构建目录”。[严格模式](../internal/engine/engine.go#L286) 明确要求来源可核实，是否放行应由来源策略决定。[只取首份 Compose 文件、未遍历附带文件](../internal/engine/gitsource.go#L46) 属实。编辑器文案在 [editor/schema.ts](../desktop/src/editor/schema.ts#L516)。 |
| 05 | [定时器校验](../internal/agent/backup_schedule.go#L49) 接收模拟输出 `15:00:00 +08`，解析成 UTC 15 点，正确时间是 UTC 07 点。[监控关闭](../internal/agent/monitor.go#L241) 无匹配条目时不会处理残留定时器，清理前必须核实无其他项目共用。桌面缺下次触发时间，失败后未主动刷新。CLI 已显示 [汇总告警](../cmd/ferry/backup.go#L161)，其中 [包含项目名及异常](../internal/agent/backup.go#L639)，仅缺逐行展示。旧 systemd 兼容性未实测。 |
| 21 | [独立 CLI](../cmd/ferry/forward.go#L94) 等待命令上下文，监听退出后可能继续挂起。[HTTP 服务](../internal/engine/forward.go#L775) 未主动清理入站空闲连接，排空可能延长。总览没有排空标记。[真实 SSH 测试](../internal/engine/forward_ssh_test.go#L127) 验证存量可用后主动关闭，缺少拒绝新连接和自动收尾断言。 |
| 22 | [CLI](../cmd/ferry/main.go#L1365)、[AI](../internal/engine/ai_files.go#L290)、[MCP](../internal/mcpserver/files.go#L220) 未返回改名映射。[预检](../internal/engine/files.go#L811) 只看原名，但 [传输层](../internal/remote/files.go#L651) 仍按最终路径查冲突，不能推断同名下载还会静默覆盖。上传同名和无硬链接文件系统是独立边界。 |
| 33 | [探活协程](../internal/engine/agentserve.go#L291) 直接读取测试会改写的全局超时，建议启动前捕获。六包竞态检测和额外 15 次针对性复跑均未报告竞态。扩展 [CI](../.github/workflows/test.yml#L33) 有价值，不能据此判定竞态已经复现。 |
| 20 | [清理函数](../internal/taskhist/taskhist.go#L288) 未返回仍超限的提示。[目标芯片](../desktop/src/components/TaskDrawer.vue#L477) 只取阶段，中断后仍可能闪烁。这两处不表示运行中任务仍会被清理。 |
| 31 | [总览](../desktop/src/components/OverviewView.vue#L883) 已有键盘事件目标限制，外层按钮角色仍嵌套操作按钮。[外扩焦点轮廓](../desktop/src/style.css#L165) 存在裁切可能，未在真机和读屏环境确认。 |
| 07 | [手动备份](../desktop/src/components/BackupDialog.vue#L218) 混用了本次结果和目标全局积压，其他项的失败也可能触发警告。应把本次结果和历史积压分开显示，补齐 CLI 帮助。 |
| 16 | [迁移向导](../desktop/src/components/db/DbMigrate.vue#L530) 静态说明与“跳过非空表”冲突，[审计与任务完成日志](../cmd/ferry/db.go#L422) 未列跳过数。跳过功能本身仍存在。 |
| 26 | [反向读取](../internal/jsonlines/reverse.go#L17) 取消时可返回空错误，[预览回调](../internal/engine/audit.go#L285) 前未再查取消。旧日志接口未透传取消，预览也未重置读超时。存在多发一帧的可能，未证明一定显示过期结果。 |
| 27 | [扫描进度](../internal/remote/files.go#L841) 使用 0 总量，[普通终端](../internal/ui/console.go#L126) 直接忽略。JSON 事件仍存在，下载可补扫描完成提示。 |

## 4. 三项 P0 和其余三项

- **01**　[restoreEnabled](../internal/agent/job_rollback.go#L111) 遇到当前状态为 enabled-runtime 且需要清除时，仍调用普通 disable。上游 [systemd 的路径选择](https://github.com/systemd/systemd/blob/main/src/shared/install.c#L448-L450) 和 [disable 实现](https://github.com/systemd/systemd/blob/main/src/shared/install.c#L3793-L3815) 区分临时与持久配置。此边界值得修复，需用真实 systemd 验证。现有手动和自动回滚测试仍通过。
- **04、10**　现有 [备份监控防损测试](../internal/agent/monitor_backup_safety_test.go#L23) 与 [CSV 预览校验](../internal/dbx/import.go#L332) 未发现原问题复发。#05 属于监控定时器残留的处理。
- **14、23、25**　[备份唯一命名](../internal/dbx/saved.go#L228) 及 [文件提交](../internal/dbx/export.go#L90)、[SFTP 输入流写关顺序](../internal/remote/ssh.go#L1497)、[历史摘要缓存](../internal/taskhist/summary.go#L41) 与原修复目标相符。本次未发现反例。摘要仍可能包含 CSV 的错误原文，归入 #18。

## 5. 建议处理顺序和复核边界

1. **先防误恢复流量与业务数据落盘。** 修 #02、#18，补“切换失败 → 回滚 → 实装状态 → 是否执行恢复命令”的测试，核对 CSV 新旧正文和摘要均不含合成标记。同步覆盖 #01 的临时启用状态。
2. **再处理用户操作和运维故障。** 修 #09、#17、#19、#08、#24。分别覆盖保存后版本、合法切换与外部变更、凭据清理失败、静默恢复和多渠道、每条额外连接的归还次数。
3. **继续补数据处理和诊断链路。** 优先处理 #15、#29、#06、#05、#11，其余按表内影响安排。对 #03 的无 Git 策略、#31 的真机焦点和 #33 的潜在竞态单独验收。

本次重跑结果如下。

- `gofmt -l internal cmd scripts` 无输出，`go vet ./...` 通过，`go test -count=1 ./...` 有 36 个包报告通过。
- `go test -race -ldflags='-linkmode=external' -count=1` 检查 agent、engine、remote、dbx、taskhist、auditpage 六个包，均通过。另以相同竞态选项运行 `TestPoolHalfOpenImmediateRefreshAutoReconnects` 15 次，均通过。
- 桌面端 `npx --no-install vue-tsc --noEmit` 通过，`npx --no-install vitest run` 共 85 个文件、512 项通过。当前工作区测试数与 Gemini 当时记录不同。
- 额外用 Go overlay、Vue 组件逻辑测试、模拟凭据库、两个本机内存 S3 端点和本机 SFTP 测试服务验证上述情形。PostgreSQL 仅用隔离的 PGlite 复现权限和事务语义，未执行完整 Ferry 数据库导出。Docker 守护进程不可用，容器状态由假系统返回。未在真实 systemd、负载均衡、云存储或读屏环境操作。
- 临时测试仅用于复核，没有纳入仓库的回归套件。本文记录的是修复前的现状，未修改功能代码。
