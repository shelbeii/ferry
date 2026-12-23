# Ferry 项目协作规范

## 代码格式与交付前自检

1. **Go 代码格式化与跨平台路径自检（强制）**：
   - 新增或修改任何 `.go` 文件后，必须对其运行 `gofmt -w`（或在交付前对 `internal`、`cmd`、`scripts` 目录统一检查 `gofmt -l internal cmd scripts` 确保输出为空）。
   - 修改 Go 代码后，至少运行 `go vet ./...` 与相关包的 `go test -count=1`。
   - 修改涉及路径解析、`filepath.EvalSymlinks`、符号链接或临时目录的逻辑后（以及发版前全量交付前），**必须在 Linux Docker 中使用软链 `TMPDIR` 模拟 macOS `/var -> /private/var` 与 GitHub `windows-latest` 8.3 短路径（`RUNNER~1`）**执行全量单测（`mkdir -p /private_tmp && ln -sfn /private_tmp /symlink_tmp && TMPDIR=/symlink_tmp go test -count=1 ./...`），避免本地 Windows 短用户名与 Ubuntu `/tmp` 掩盖跨平台路径规范化差异。
2. **桌面端前端自检**：
   - 修改 `desktop/src/` 下的 `.ts` / `.vue` 文件后，在 `desktop/` 目录运行 `npx vitest run` 与 `npx vue-tsc --noEmit`。
3. **打包与发版门禁说明**：
   - `scripts/package.ps1` 本地打包默认会对未格式化的 Go 文件自动执行 `gofmt -w`；如需严格阻断模式可传 `-StrictFmt`。CI（`.github/workflows/test.yml`）中始终严格校验 `gofmt -l`。
   - 发版前应先推送 `main` 并等待 GitHub Actions「Go 与桌面端门禁测试」（`ubuntu-latest` / `macos-latest` / `windows-latest`）全绿后再执行 `scripts/release.ps1` 打标签；`scripts/release.ps1` 默认会自动核验 `test.yml` 状态，未通过或运行中时自动阻断发版（可用 `-SkipCICheck` 显式绕过）。

## 产品演示视频制作规范

- 每次制作、改版或策划 Ferry 产品演示/宣传视频前，**必须先完整读取 [videos/STYLE_GUIDE.md](videos/STYLE_GUIDE.md)（v4.4 旗舰真机拟人实操、确定性帧时钟与平台抗二压标准）**，先按模板生成当期 `brief.md` 再进入制作，并严格遵守以下硬规则：
  1. **画幅、平台抗二压母带与编码**：16:9 横屏真 4K `3840×2160 @ 30fps`（逻辑 `1920×1080 @ Retina 2×`），无损去重 PNG 直通单次**软件 `libx264` 平台抗二压母带档（默认 `platform_master=True`：`CRF 10` + 1 秒短 GOP `keyint=30` 抬至 `15–22 Mbps` 防平台低码率降档 + 亮度平面微锐化 `cas=strength=0.16:planes=1` 抵消二压去块发软 + `deblock=-2,-2` + 完整 BT.709 VUI + `-15 LUFS / AAC 256kbps`）**（严禁默认 NVENC、严禁低清录屏二次压缩、严禁 1× 低清截图放大；正文实操页背景须保持完全静止以把平台码率集中给前景 UI，关键特写 Auto-Zoom 推镜至 `1.28×–1.50×`；可用 `--archive` 导出紧凑本地归档版或 `video_renderer.py --master` 快速转换上传母带）。
  2. **真机拟人实操 + v4.3 确定性帧时钟 + 全真操作反馈（告别静态截图与“演示一闪而过”！）**：正文核心功能与教程环节，**必须使用 `videos/live_recorder.py` 直接驱动最新编译的 `desktop/dist` + 有状态 Mock Bridge 录制真实 Retina 2× 动态交互切片**（三次贝塞尔光标触发 `:hover`、逐字打字联动按钮状态、平滑触控板滚动）。**凡涉及流式 AI 出字、60fps 粒子特效、任务抽屉进度条、倒计时或实时日志，必须开启 v4.3 确定性帧时钟**（`install_virtual_clock(page)` + `LiveRecorder(..., on_frame=state.set_video_time, virtual_clock=True)` + Mock Bridge `state.wait_video(sec)` 替代 `time.sleep()` + `/events` `queue.Empty` 持续保活 + `rec.browser_iso_now()`），彻底杜绝 Retina 2× 无损截屏延迟把流式过程压成 ~12× 快进。并且**必须还原 Ferry 全真操作反馈**：默认保留真实 `.el-message` 成功反馈条（`hide_toasts=False`）；有状态 Bridge 维持真实因果闭环；任务抽屉严格按真实协议流式推送 `target-state`、`progress`（`>=2.0s` 连续进度驱动原生条纹进度条与 `MB/s + ETA` 实时测速）、官方 `EV_LABELS` 逐行输出及结构化 `DeployReport[]` / `AppOutcome[]` 终态总结表；使用 `rec.stream_until()` / `rec.stream_live()` 1:1 录齐完整过程并在切片后抽查半程过程帧。配合 `videos/live_stage.js` 的 Screen Studio 阻尼推镜（`1.0×–1.35×`）与 `bgm_mixer.merge_clip_sfx()` 真实微音效；静态高分截图仅用于暗黑开场/封面装饰与极短总览。
  3. **说到即实操展示与多元节奏**：暗黑极光液态玻璃开场/终幕 Bento Grid 墙 + 柔雾冰蓝白 `#EDF2F8`（或高光章节 Obsidian 暗色液态玻璃 / 外部生态模拟剧场）真机实操画布 + 暖米纸白 `#EFECE4` 便签印章原理剧场；六大版式 T1–T6 轮换；**台词点名到的每个功能、按钮或弹窗必须在同一秒真机实操切入**（严禁干讲、严禁用假界面或无关页面顶替；切片时长须严格核对章节播放窗口，严禁超时截断结尾）。
  4. **苹果发布会多人接力配音 + 16 首曲库 BGM + 逐字同源字幕 + 全量亲耳验收**：`videos/tts_engine.py` 已内置 **11 位带人名注册主讲人（`SPEAKER_CAST`：阿哲/陆远/陈默/顾川/许然/苏晴/林溪/夏知/小满/程野/简宁）**，支持单人或 3–6 位严格男女交替、高反差主讲人按章节像苹果发布会一样互点人名接力（配合转场 `whoosh`、Speaker Badge 身份胶囊与 `bgm_mixer.py` 自动逐人均响对齐）；`videos/bgm/` 与 `bgm_catalog.py` 内置 **16 首专业 BGM（`04`–`19`）** 按章节无缝切歌。单条 TTS 严控 **12–28 字自然短句**；深炭黑胶囊字幕（5–13 字单行 + MiniMax 真逐字毫秒同步）**必须与口播 100% 逐字同源，严禁改写删词**；英文技术词统一走 `SPOKEN_TERM_REPLACEMENTS`；**全部 `.mp3` 配音生成后必须逐条亲耳回放验收通过才允许录制切片与渲染成片**。
  5. **交付终检、三比例封面与仓库边界**：渲染前先 `--preview` 抽帧检视真机交互关键帧（悬停/弹框/打字/滚动/流式过程帧与进度条），渲染后直接从最终 MP4 抽帧做 100% 原生 4K 局部锐度与响度核验；同步独立排版产出 **`16:9`（`3840×2160`）/ 抖音横 `4:3`（`3200×2400`）/ 抖音竖 `3:4`（`2400×3200`）** 三套超清封面且逐张实图核验，并可配套提供 ≤30 字发布标题、带章节时间戳简介与话题标签。`videos/` 目录已整体写入 `.gitignore`，仅保存在本地工作区，不加入 Git 管理。
