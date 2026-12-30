package engine

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/captain/ferry/internal/ai"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/filetext"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
)

// patchFileMax 局部编辑允许读取与修改的最大文本文件体积（2 MiB，远高于整文件覆写 write_file 的 32 KiB）。
const patchFileMax = 2 << 20

var errAIReadUnprivilegedDenied = errors.New("目标文件对当前登录用户不可读")

const aiUnprivAccessCheckScript = `p="$f"
while [ "$p" != "/" ] && [ "$p" != "." ]; do
    if [ -L "$p" ]; then
        echo "文件路径经过符号链接" >&2
        exit 1
    fi
    d=$(dirname -- "$p")
    if [ -e "$d" ] && [ ! -x "$d" ]; then
        echo "FERRY_EACCES" >&2
        exit 13
    fi
    p="$d"
done
if [ -e "$f" ] && [ ! -r "$f" ]; then
    echo "FERRY_EACCES" >&2
    exit 13
fi
`

func isFerryManagedEnvPath(p string) bool {
	clean := path.Clean(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	if clean == "" || clean == "." {
		return false
	}
	low := strings.ToLower(clean)
	base := path.Base(low)
	if base == "ferry.env" || strings.HasPrefix(base, "ferry.env.") ||
		base == "ferry-backup.env" || strings.HasPrefix(base, "ferry-backup.env.") {
		return true
	}
	if strings.Contains(low, "/backup-env/") || strings.HasSuffix(low, "/backup-env") {
		return true
	}
	if strings.Contains(low, "/software/env/") || strings.HasSuffix(low, "/software/env") {
		return true
	}
	return false
}

func isSensitiveEnvFile(p string) bool {
	clean := path.Clean(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	if clean == "" || clean == "." {
		return false
	}
	base := strings.ToLower(path.Base(clean))
	if strings.HasSuffix(base, ".example") || strings.HasSuffix(base, ".sample") || strings.HasSuffix(base, ".template") {
		return false
	}
	return base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env")
}

// validateAIFileWritePath 在读取或修改远程文件之前统一拦截非法路径、Ferry 托管密钥文件与敏感凭据路径。
func validateAIFileWritePath(p string) error {
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\x00\r\n") {
		return errors.New("path 要使用规范的绝对文件路径")
	}
	if proto.IsAppSecretsPath(p) {
		return errors.New("此文件由 Ferry 管理，请在应用详情中更新密钥")
	}
	if isFerryManagedEnvPath(p) {
		return errors.New("此文件是 Ferry 管理的凭据环境变量文件，不能通过 AI 读取或修改")
	}
	if reason := ai.SensitiveRemotePath(p); reason != "" {
		return errors.New(reason)
	}
	return nil
}

func deferredPatchState(filePath, oldText, newText string, replaceAll bool) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "patch\x00%s\x00%t\x00%d:%s\x00%d:%s", filePath, replaceAll, len(oldText), oldText, len(newText), newText)
	return fmt.Sprintf("deferred-patch:%x", h.Sum(nil))
}

func deferredWriteState(filePath, content, mode string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "write\x00%s\x00%s\x00%d:%s", filePath, mode, len(content), content)
	return fmt.Sprintf("deferred-write:%x", h.Sum(nil))
}

func (s *session) outputUser(ctx context.Context, cmd string) (string, remote.RunResult, error) {
	var out strings.Builder
	res, err := s.c.RunContext(ctx, cmd, nil, func(line string) { out.WriteString(line); out.WriteByte('\n') })
	return out.String(), res, err
}

const aiPatchStateScript = `snapshot() {
    canonical=$(realpath -m -- "$f") || return 1
    [ "$canonical" = "$f" ] || { echo "文件路径经过符号链接" >&2; return 1; }
    [ -e "$f" ] || { echo "文件不存在" >&2; return 1; }
    [ -f "$f" ] || { echo "只支持普通文件" >&2; return 1; }
    meta=$(stat -c '%d:%i:%u:%g:%a:%s' -- "$f") || return 1
    [ "${meta##*:}" -le 2097152 ] || { echo "原文件超过 2 MiB，无法局部修改" >&2; return 1; }
    sum=$(head -c 2097153 -- "$f" | sha256sum) || return 1
    printf '%s:%s' "$meta" "${sum%% *}"
}
`

// ApplyFilePatch 对原文本做精确局部替换；replaceAll 为 false 时要求精确唯一匹配。
func ApplyFilePatch(old, oldText, newText string, replaceAll bool) (string, int, error) {
	if oldText == "" {
		return "", 0, errors.New("old_text 不能为空")
	}
	if oldText == newText {
		return "", 0, errors.New("old_text 与 new_text 相同，没有需要修改的内容")
	}
	n := strings.Count(old, oldText)
	if n == 0 {
		return "", 0, errors.New("原文件中未找到匹配的 old_text（请核对缩进、换行符或先用 files_preview 确认原文）")
	}
	if n > 1 && !replaceAll {
		return "", n, fmt.Errorf("原文件中匹配到 %d 处 old_text，请提供更长的上下文使其唯一匹配，或设置 replace_all: true", n)
	}
	if replaceAll {
		return strings.ReplaceAll(old, oldText, newText), n, nil
	}
	return strings.Replace(old, oldText, newText, 1), 1, nil
}

func (e *Engine) aiPatchFile(s *session, t *config.Target, conv string) ai.Tool {
	type args struct {
		Path       string `json:"path"`
		OldText    string `json:"old_text"`
		NewText    string `json:"new_text"`
		ReplaceAll bool   `json:"replace_all"`
	}
	parse := func(in json.RawMessage) (args, error) {
		var a args
		if err := json.Unmarshal(in, &a); err != nil {
			return a, err
		}
		if err := validateAIFileWritePath(a.Path); err != nil {
			return a, err
		}
		if a.OldText == "" {
			return a, errors.New("old_text 不能为空")
		}
		if a.OldText == a.NewText {
			return a, errors.New("old_text 与 new_text 相同，没有需要修改的内容")
		}
		return a, nil
	}
	read := func(ctx context.Context, f string, privileged bool) (state, old string, err error) {
		if s == nil {
			return "", "", errors.New("尚未建立服务器连接")
		}
		prefix := "set -eu\nf=" + ai.ShellQuote(f) + "\n"
		if !privileged {
			prefix += aiUnprivAccessCheckScript
		}
		script := prefix + aiPatchStateScript + `before=$(snapshot)
printf '%s\n' "$before"
head -c 2097153 -- "$f" | base64 -w0
[ "$(snapshot)" = "$before" ]
`
		readCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		var out string
		var res remote.RunResult
		var runErr error
		if privileged {
			out, res, runErr = s.outputPriv(readCtx, "sh -c "+ai.ShellQuote(script))
		} else {
			out, res, runErr = s.outputUser(readCtx, "sh -c "+ai.ShellQuote(script))
		}
		if !privileged && (res.Code == 13 || strings.Contains(res.Stderr, "FERRY_EACCES") || strings.Contains(out, "FERRY_EACCES")) {
			return "", "", errAIReadUnprivilegedDenied
		}
		if runErr != nil || res.Code != 0 {
			msg := strings.TrimSpace(out)
			if msg == "" {
				msg = strings.TrimSpace(res.Stderr)
			}
			if msg == "" && runErr != nil {
				msg = runErr.Error()
			}
			if msg == "" {
				msg = "读取文件失败"
			}
			return "", "", errors.New(msg)
		}
		st, b64, ok := strings.Cut(out, "\n")
		if !ok || st == "" {
			return "", "", errors.New("读取文件状态失败")
		}
		data, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if derr != nil || len(data) > patchFileMax || !strings.HasSuffix(st, fmt.Sprintf(":%x", sha256.Sum256(data))) {
			return "", "", errors.New("文件读取校验失败或超过 2 MiB")
		}
		return st, string(data), nil
	}
	deferredApproval := func(a args, reason, danger string) *ai.Approval {
		mode := "仅替换唯一匹配"
		if a.ReplaceAll {
			mode = "替换全部匹配"
		}
		detail := fmt.Sprintf("目标文件：%s（%s）\n待替换片段（old_text）：\n%s\n替换为（new_text）：\n%s\n写入后权限：保留原权限",
			a.Path, mode, ai.Clip(a.OldText, 2000), ai.Clip(a.NewText, 2000))
		if ai.UsesSecrets(a.NewText) {
			detail += "\n写入时会把安全输入代号替换为实际值。"
		}
		once := reason
		dangers := []string{danger}
		if sw := ai.SensitiveWrite(a.Path); sw != "" {
			once = sw
			dangers = append([]string{sw + "，请核对运行和登录影响"}, dangers...)
		}
		return &ai.Approval{
			Kind:   "局部修改文件",
			Title:  fmt.Sprintf("局部修改文件 %s（确认后以 root 校验并替换）", a.Path),
			AsRoot: true,
			State:  deferredPatchState(a.Path, a.OldText, a.NewText, a.ReplaceAll),
			Once:   once,
			Danger: strings.Join(dangers, "；"),
			Detail: detail,
		}
	}
	return ai.Tool{
		Name: "patch_file",
		Description: "局部修改服务器上的文本文件（最大 2 MiB，远大于 write_file 的 32 KiB 限制）：用精确匹配的 old_text 替换为 new_text，" +
			"无需输出整份文件，保留原文件权限并自动备份为 <文件>.ferry-bak-*，以 root 写入。适合修改 nginx.conf、my.cnf、application.yml 等大型配置文件。",
		Schema: schema(map[string]any{
			"path":        str("规范的绝对文件路径"),
			"old_text":    str("原文件中待替换的精确片段（含足够上下文确保唯一匹配）"),
			"new_text":    str("替换后的新片段；可用 {{secret:名字}} 引用安全输入"),
			"replace_all": map[string]any{"type": "boolean", "description": "是否替换全部匹配项；默认 false（要求唯一匹配）"},
		}, "path", "old_text", "new_text"),
		Approve: func(ctx context.Context, in json.RawMessage) *ai.Approval {
			a, err := parse(in)
			if err != nil {
				return nil
			}
			if _, err := ai.FillSecrets(conv, a.NewText); err != nil {
				return nil
			}
			// 业务 .env 文件禁止确认前预读原文，防止盲读探测或在未同意前泄露凭据差异。
			if isSensitiveEnvFile(a.Path) {
				return deferredApproval(a, "修改环境变量文件（可能含密钥）", "目标文件可能是包含凭据的环境变量文件，已禁止确认前预读原文，请核对路径与替换内容")
			}
			// 确认前仅以当前登录用户权限读取（不静默提权到 root），杜绝 root 权限盲读预言机。
			privPreview := t != nil && t.User == "root"
			state, old, err := read(ctx, a.Path, privPreview)
			if errors.Is(err, errAIReadUnprivilegedDenied) {
				return deferredApproval(a, "目标文件仅 root 可读", "目标文件对当前登录用户不可读，确认前未以 root 读取原文，请核对路径与替换内容")
			}
			if err != nil {
				return nil
			}
			patched, count, err := ApplyFilePatch(old, a.OldText, a.NewText, a.ReplaceAll)
			if err != nil || len(patched) > patchFileMax {
				return nil
			}
			diff := ai.LineDiff(old, patched)
			if diff == "" {
				return nil
			}
			ap := &ai.Approval{
				Kind:   "局部修改文件",
				Title:  fmt.Sprintf("局部修改文件 %s（%d 处）", a.Path, count),
				AsRoot: true,
				State:  state,
				Detail: "文件内容差异：\n" + ai.Clip(diff, 6000) + "\n写入后权限：保留原权限",
			}
			if ai.UsesSecrets(a.NewText) {
				ap.Detail += "\n写入时会把安全输入代号替换为实际值。"
			}
			if once := ai.SensitiveWrite(a.Path); once != "" {
				ap.Once = once
				ap.Danger = once + "，请核对运行和登录影响"
			}
			return ap
		},
		Run: func(ctx context.Context, in json.RawMessage) (string, error) {
			a, err := parse(in)
			if err != nil {
				return "", err
			}
			expected := ai.ApprovedState(ctx)
			if expected == "" {
				return "", errors.New("没有已确认的文件预览，请重新查看差异")
			}
			deferred := expected == deferredPatchState(a.Path, a.OldText, a.NewText, a.ReplaceAll)
			state, old, err := read(ctx, a.Path, true)
			if err != nil {
				return "", err
			}
			if deferred {
				expected = state
			} else if state != expected {
				return "", errors.New("文件在确认期间发生变化，请重新查看差异并确认")
			}
			filledNew, err := ai.FillSecrets(conv, a.NewText)
			if err != nil {
				return "", err
			}
			patched, count, err := ApplyFilePatch(old, a.OldText, filledNew, a.ReplaceAll)
			if err != nil {
				return "", err
			}
			if len(patched) > patchFileMax {
				return "", errors.New("替换后文件超过 2 MiB 上限")
			}
			script := "set -eu\nf=" + ai.ShellQuote(a.Path) + "\nexpected=" + ai.ShellQuote(expected) + "\n" + aiPatchStateScript + `
check() {
    [ "$(snapshot)" = "$expected" ] || { echo "文件在确认期间发生变化，请重新查看差异并确认" >&2; exit 1; }
}
check
d=$(dirname -- "$f")
tmp=$(mktemp -- "$d/.ferry-patch.XXXXXXXX")
trap 'rm -f -- "$tmp"' EXIT
cp -a -- "$f" "$tmp"
cat > "$tmp"
chmod --reference="$f" -- "$tmp"
check
backup=$(mktemp -- "$f.ferry-bak-XXXXXXXX")
cp -a -- "$f" "$backup"
printf '原文件已备份为 %s\n' "$backup"
check
mv -fT -- "$tmp" "$f"
`
			serverLog(s, t, conv, "局部修改文件："+a.Path)
			out, code, err := runChangeWithCode(ctx, s, t, "sh -c "+ai.ShellQuote(script), []byte(patched), nil, true)
			if err != nil {
				return out, err
			}
			if code != 0 {
				return out, fmt.Errorf("局部修改 %s 失败（退出码 %d）：%s", a.Path, code, strings.TrimSpace(out))
			}
			return fmt.Sprintf("%s\n已局部修改 %s（替换 %d 处，现 %d 字节）", out, a.Path, count, len(patched)), nil
		},
	}
}

type swConfigTargetArgs struct {
	Instance  string `json:"instance"`
	Unit      string `json:"unit"`
	Container string `json:"container"`
	ID        string `json:"id"`
}

func (a swConfigTargetArgs) toReq(op string) (*proto.SoftwareConfigRequest, string, error) {
	n := 0
	for _, v := range []string{a.Instance, a.Unit, a.Container} {
		if strings.TrimSpace(v) != "" {
			n++
		}
	}
	if n != 1 {
		return nil, "", errors.New("instance、unit、container 请填写其中一项")
	}
	if a.Instance != "" && !reSoftwareArg.MatchString(a.Instance) {
		return nil, "", fmt.Errorf("软件实例名不对：%q", a.Instance)
	}
	if strings.ContainsAny(a.Unit+a.Container, " /;&|$`'\"\\") {
		return nil, "", errors.New("unit、container 只能是名称")
	}
	label := a.Instance
	if label == "" {
		label = a.Unit
	}
	if label == "" {
		label = "容器 " + a.Container
	}
	return &proto.SoftwareConfigRequest{
		Instance:  strings.TrimSpace(a.Instance),
		Unit:      strings.TrimSpace(a.Unit),
		Container: strings.TrimSpace(a.Container),
		ID:        strings.TrimSpace(a.ID),
		Operation: op,
	}, label, nil
}

type softwareConfigClient interface {
	SoftwareConfig(string, *proto.SoftwareConfigRequest) (json.RawMessage, error)
	CheckAIReadPath(string, string) error
}

type softwareConfigDocument struct {
	filetext.Document
	Apply string `json:"apply"`
}

func readSoftwareDocument(client softwareConfigClient, target string, raw json.RawMessage) (softwareConfigDocument, error) {
	var doc softwareConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Path == "" {
		return doc, errors.New("无法确认软件配置文件路径，请重新读取")
	}
	return doc, client.CheckAIReadPath(target, doc.Path)
}

func (e *Engine) aiSoftwareConfigGet(t *config.Target) ai.Tool {
	return ai.Tool{
		Name:            "software_config_get",
		UntrustedOutput: true,
		Description:     "查看服务器上软件（Nginx、MySQL、Redis、Nacos、Docker 容器等）的配置文件列表或读取指定配置内容（含 revision 版本哈希与生效方式）。不填 id 时列出全部已发现配置文件；填 id 时读取该文件内容。",
		Schema: schema(map[string]any{
			"instance":  str("Ferry 装的软件实例名（server_software 里的 instance）"),
			"unit":      str("非 Ferry 安装的 systemd 服务名，如 nginx.service"),
			"container": str("Docker 容器名"),
			"id":        str("配置文件 ID（先不填 id 列出再选取）"),
		}),
		Run: func(ctx context.Context, in json.RawMessage) (string, error) {
			var a swConfigTargetArgs
			if err := parseArgs(in, &a); err != nil {
				return "", err
			}
			op := "list"
			if strings.TrimSpace(a.ID) != "" {
				op = "read"
			}
			req, _, err := a.toReq(op)
			if err != nil {
				return "", err
			}
			raw, err := e.SoftwareConfig(t.Name, req)
			if err != nil {
				return "", err
			}
			if op == "read" {
				if _, err := readSoftwareDocument(e, t.Name, raw); err != nil {
					return "", err
				}
			}
			return string(raw), nil
		},
	}
}

func (e *Engine) aiSoftwareConfigEdit(t *config.Target, conv string) ai.Tool {
	return e.softwareConfigEditTool(t, conv, e)
}

func (e *Engine) softwareConfigEditTool(t *config.Target, conv string, client softwareConfigClient) ai.Tool {
	type args struct {
		swConfigTargetArgs
		Content    string `json:"content"`
		OldText    string `json:"old_text"`
		NewText    string `json:"new_text"`
		ReplaceAll bool   `json:"replace_all"`
		Apply      bool   `json:"apply"`
	}
	readCurrent := func(a args) (pathStr, content, revision, applyMode string, err error) {
		req, _, err := a.toReq("read")
		if err != nil {
			return "", "", "", "", err
		}
		if req.ID == "" {
			return "", "", "", "", errors.New("请填写配置文件 id（先用 software_config_get 列出）")
		}
		raw, err := client.SoftwareConfig(t.Name, req)
		if err != nil {
			return "", "", "", "", err
		}
		doc, err := readSoftwareDocument(client, t.Name, raw)
		if err != nil {
			return "", "", "", "", err
		}
		if doc.ReadOnly != "" {
			return "", "", "", "", fmt.Errorf("该配置文件为只读：%s", doc.ReadOnly)
		}
		if doc.Truncated || doc.Unsupported != "" || doc.Revision == "" {
			return "", "", "", "", errors.New("配置无法完整读取或缺少版本，不能编辑")
		}
		return doc.Path, doc.Content, doc.Revision, doc.Apply, nil
	}
	computeNext := func(old string, a args, fill bool) (string, error) {
		switch {
		case a.OldText != "" && a.Content != "":
			return "", errors.New("content 与 old_text/new_text 只能选一种方式")
		case a.OldText != "":
			nt := a.NewText
			if fill {
				var err error
				if nt, err = ai.FillSecrets(conv, nt); err != nil {
					return "", err
				}
			}
			next, _, err := ApplyFilePatch(old, a.OldText, nt, a.ReplaceAll)
			return next, err
		case a.Content != "":
			if fill {
				return ai.FillSecrets(conv, a.Content)
			}
			return a.Content, nil
		default:
			return "", errors.New("请提供 content（完整内容）或 old_text + new_text（局部替换）")
		}
	}
	return ai.Tool{
		Name: "software_config_edit",
		Description: "修改服务器上软件的配置文件（自动核对 revision、自动备份、校验 JSON/YAML/nginx -t，可选重载或重启并检查运行状态）。" +
			"先用 software_config_get 获取 id 与原文；优先传 old_text + new_text 做局部修改，也可传 content 整份替换。",
		Schema: schema(map[string]any{
			"instance":    str("Ferry 装的软件实例名"),
			"unit":        str("非 Ferry 安装的 systemd 服务名"),
			"container":   str("Docker 容器名"),
			"id":          str("配置文件 ID（software_config_get 返回的 id）"),
			"old_text":    str("局部修改：待替换的原文片段"),
			"new_text":    str("局部修改：替换后的新片段（支持 {{secret:名字}}）"),
			"replace_all": map[string]any{"type": "boolean", "description": "是否替换全部匹配项，默认 false"},
			"content":     str("完整替换：新配置文件完整内容（支持 {{secret:名字}}）"),
			"apply":       map[string]any{"type": "boolean", "description": "保存后尝试重载或重启软件，返回运行状态"},
		}, "id"),
		Approve: func(ctx context.Context, in json.RawMessage) *ai.Approval {
			var a args
			if parseArgs(in, &a) != nil {
				return nil
			}
			_, label, err := a.toReq("read")
			if err != nil || a.ID == "" {
				return nil
			}
			if a.Content != "" {
				if _, err := ai.FillSecrets(conv, a.Content); err != nil {
					return nil
				}
			}
			if a.NewText != "" {
				if _, err := ai.FillSecrets(conv, a.NewText); err != nil {
					return nil
				}
			}
			fp, old, rev, applyMode, err := readCurrent(a)
			if err != nil {
				return nil
			}
			next, err := computeNext(old, a, false)
			if err != nil {
				return nil
			}
			diff := ai.LineDiff(old, next)
			if diff == "" {
				return nil
			}
			detail := fmt.Sprintf("配置文件：%s\n差异：\n%s", fp, ai.Clip(diff, 6000))
			if a.Apply {
				verb := "重载/重启"
				if applyMode == "reload" {
					verb = "重载"
				} else if applyMode == "restart" {
					verb = "重启"
				}
				detail += "\n保存后将自动" + verb + "并检查运行状态，实际配置值仍需核实。"
			}
			ap := &ai.Approval{
				Kind:   "改软件配置",
				Title:  fmt.Sprintf("修改 %s 配置（%s）", label, path.Base(fp)),
				Detail: detail,
				AsRoot: true,
				State:  rev,
			}
			if a.Apply && applyMode == "restart" {
				ap.Danger = "保存后会重启该软件服务，可能短暂影响依赖它的应用"
			}
			return ap
		},
		Run: func(ctx context.Context, in json.RawMessage) (string, error) {
			var a args
			if err := parseArgs(in, &a); err != nil {
				return "", err
			}
			expectedRev := ai.ApprovedState(ctx)
			if expectedRev == "" {
				return "", errors.New("没有已确认的配置差异，请重新预览确认")
			}
			fp, old, rev, _, err := readCurrent(a)
			if err != nil {
				return "", err
			}
			if rev != expectedRev {
				return "", errors.New("配置文件在确认期间已发生变化，请重新查看差异并确认")
			}
			next, err := computeNext(old, a, true)
			if err != nil {
				return "", err
			}
			saveReq, _, err := a.toReq("save")
			if err != nil {
				return "", err
			}
			saveReq.Revision = rev
			saveReq.Content = &next
			saveRes, err := withProgress(e, ctx, func() (any, error) {
				return client.SoftwareConfig(t.Name, saveReq)
			})
			if err != nil {
				return "", err
			}
			msg := fmt.Sprintf("已保存软件配置 %s", fp)
			if !a.Apply {
				return msg, nil
			}
			// 不能重新读取后应用最新版本，它可能是其他操作者刚写入的配置。
			raw, _ := saveRes.(json.RawMessage)
			var saved filetext.Document
			if json.Unmarshal(raw, &saved) != nil || saved.Revision == "" || saved.Path != fp {
				return "", fmt.Errorf("%s，但无法确认保存后的版本，未执行重载或重启，请核对文件", msg)
			}
			applyReq, _, err := a.toReq("apply")
			if err != nil {
				return "", err
			}
			applyReq.Revision = saved.Revision
			res, err := withProgress(e, ctx, func() (any, error) {
				return client.SoftwareConfig(t.Name, applyReq)
			})
			if err != nil {
				return "", fmt.Errorf("%s，但重载或重启未确认成功，请勿重复编辑：%w", msg, err)
			}
			raw, _ = res.(json.RawMessage)
			var result struct {
				Message  string `json:"message"`
				Revision string `json:"revision"`
			}
			if json.Unmarshal(raw, &result) != nil || result.Message == "" || result.Revision != saved.Revision {
				return "", fmt.Errorf("%s，但无法核对命令结果或版本，请检查运行状态", msg)
			}
			return msg + "。" + result.Message, nil
		},
	}
}
