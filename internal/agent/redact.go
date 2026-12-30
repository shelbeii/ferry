package agent

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/captain/ferry/internal/proto"
)

const minRedactLen = 4

// secretRedactor 将已知应用密钥（原文、base64、URL 编码形式）精准替换为 ******。
type secretRedactor struct {
	replacer *strings.Replacer
}

// newSecretRedactor 根据密钥键值对构造最长优先匹配替换器。
func newSecretRedactor(values map[string]string) *secretRedactor {
	if len(values) == 0 {
		return nil
	}
	list := make([]string, 0, len(values))
	for _, v := range values {
		list = append(list, v)
	}
	return newSecretRedactorValues(list)
}

// newSecretRedactorValues 根据一组密钥值（允许同名键在轮换前后的多版本值共存）构造最长优先匹配替换器。
func newSecretRedactorValues(values []string) *secretRedactor {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	add := func(s string) {
		if len(s) >= minRedactLen {
			seen[s] = struct{}{}
		}
	}
	for _, v := range values {
		if len(v) < minRedactLen {
			continue
		}
		add(v)
		add(base64.StdEncoding.EncodeToString([]byte(v)))
		add(base64.RawStdEncoding.EncodeToString([]byte(v)))
		add(url.QueryEscape(v))
		add(url.PathEscape(v))
	}
	if len(seen) == 0 {
		return nil
	}
	patterns := make([]string, 0, len(seen))
	for p := range seen {
		patterns = append(patterns, p)
	}
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})
	pairs := make([]string, 0, len(patterns)*2)
	for _, p := range patterns {
		pairs = append(pairs, p, "******")
	}
	return &secretRedactor{replacer: strings.NewReplacer(pairs...)}
}

// Active 是否存在需要脱敏的已知密钥。
func (r *secretRedactor) Active() bool { return r != nil && r.replacer != nil }

// Redact 将字符串中的已知密钥值替换为 ******。
func (r *secretRedactor) Redact(s string) string {
	if r == nil || r.replacer == nil || s == "" {
		return s
	}
	return r.replacer.Replace(s)
}

var (
	systemdEnvUnescape = strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\$`, `$`, "\\`", "`")
	composeEnvUnescape = strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\$`, `$`)
)

// parseAppSecretsData 解析 Ferry 生成的 .ferry-secrets.env 或 .ferry-compose-runtime.env 内容。
func parseAppSecretsData(data []byte, unescapeBacktick bool) map[string]string {
	out := map[string]string{}
	unesc := composeEnvUnescape
	if unescapeBacktick {
		unesc = systemdEnvUnescape
	}
	for _, raw := range bytes.Split(data, []byte("\n")) {
		line := strings.TrimRight(string(raw), "\r")
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !proto.ValidAppSecretName(k) {
			continue
		}
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = unesc.Replace(v[1 : len(v)-1])
		}
		out[k] = v
	}
	return out
}

func readSecretsFileForAgent(file string, unescapeBacktick bool) (map[string]string, bool) {
	f, err := safeOpenRegular(file)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return nil, false
	}
	return parseAppSecretsData(b, unescapeBacktick), true
}

func appSecretsFileMeta(s *proto.AppSpec) (fileName string, unescapeBacktick bool) {
	if s.Type == proto.TypeCompose {
		return proto.ComposeRuntimeEnvFile, false
	}
	return proto.AppSecretsFile, true
}

// loadReleaseSecrets 仅读取指定 release 版本自身的 Ferry 应用密钥（供部署/回滚钩子环境变量注入），
// 绝不跨版本回退读取 running/、其他槽位或请求中的 s.Secrets，防止向无密钥的历史版本误注入新版本密钥。
func (a *Agent) loadReleaseSecrets(s *proto.AppSpec, release string) map[string]string {
	if s == nil || release == "" || release == LegacyID {
		return nil
	}
	fileName, unescapeBacktick := appSecretsFileMeta(s)
	p := filepath.Join(a.releaseDir(s.Name, release), fileName)
	if m, ok := readSecretsFileForAgent(p, unescapeBacktick); ok {
		return m
	}
	return nil
}

// loadSecretsForRedaction 收集应用跨版本、双槽位、已安装单元与当前请求中的全部密钥值集合（不按 key 覆盖、不提前 break），
// 确保密钥轮换后发生部署失败回滚或双槽切换诊断时，新旧密钥值都能被完整脱敏而不泄露明文。
func (a *Agent) loadSecretsForRedaction(s *proto.AppSpec, releases ...string) []string {
	if s == nil {
		return nil
	}
	fileName, unescapeBacktick := appSecretsFileMeta(s)
	var candidates []string
	for _, release := range releases {
		if release != "" && release != LegacyID {
			candidates = append(candidates, filepath.Join(a.releaseDir(s.Name, release), fileName))
		}
	}
	if cur := a.current(s.Name); cur != "" {
		candidates = append(candidates, filepath.Join(a.releaseDir(s.Name, cur), fileName))
	}
	candidates = append(candidates, filepath.Join(a.runningDir(s.Name), fileName))
	var units []string
	if s.Unit != "" {
		units = append(units, s.Unit)
	}
	if s.ZD != nil {
		candidates = append(candidates,
			filepath.Join(a.slotDir(s.Name, "a"), fileName),
			filepath.Join(a.slotDir(s.Name, "b"), fileName),
		)
		for _, sl := range s.ZD.Slots {
			if sl.Unit != "" {
				units = append(units, sl.Unit)
			}
		}
	}
	seenUnit := map[string]bool{}
	for _, u := range units {
		if seenUnit[u] {
			continue
		}
		seenUnit[u] = true
		if text, err := os.ReadFile(a.unitPath(u)); err == nil {
			for _, f := range unitValues(string(text), "EnvironmentFile") {
				f = strings.TrimPrefix(f, "-")
				if proto.IsAppSecretsPath(f) {
					candidates = append(candidates, filepath.FromSlash(f))
				}
			}
		}
	}
	var values []string
	seen := map[string]bool{}
	for _, p := range candidates {
		clean := filepath.Clean(p)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if m, ok := readSecretsFileForAgent(clean, unescapeBacktick); ok {
			for _, v := range m {
				values = append(values, v)
			}
		}
	}
	if s.Secrets != nil {
		for _, v := range *s.Secrets {
			values = append(values, v)
		}
	}
	return values
}

// appSecretRedactor 为指定应用构造日志脱敏器。
func (a *Agent) appSecretRedactor(s *proto.AppSpec, releases ...string) *secretRedactor {
	return newSecretRedactorValues(a.loadSecretsForRedaction(s, releases...))
}
