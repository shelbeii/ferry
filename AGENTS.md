# Ferry 项目协作规范

## 代码格式与交付前自检

1. **Go 代码格式化（强制）**：
   - 新增或修改任何 `.go` 文件后，必须对其运行 `gofmt -w`（或在交付前对 `internal`、`cmd`、`scripts` 目录统一检查 `gofmt -l internal cmd scripts` 确保输出为空）。
   - 修改 Go 代码后，至少运行 `go vet ./...` 与相关包的 `go test -count=1`。
2. **桌面端前端自检**：
   - 修改 `desktop/src/` 下的 `.ts` / `.vue` 文件后，在 `desktop/` 目录运行 `npx vitest run` 与 `npx vue-tsc --noEmit`。
3. **打包脚本说明**：
   - `scripts/package.ps1` 本地打包默认会对未格式化的 Go 文件自动执行 `gofmt -w`；如需严格阻断模式可传 `-StrictFmt`。CI（`.github/workflows/test.yml`）中始终严格校验 `gofmt -l`。
