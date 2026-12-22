package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ReviewDigest 计算整份已合并生效配置（包含本机覆盖配置 local.json、builds、git.requireClean、
// hooks、rollout.drain、targets、apps 与 runtimeVars）的确定性 SHA-256 摘要。
// 仅输出不可逆哈希，不向任务历史或命令行暴露任何配置原文或凭据。
func (f *File) ReviewDigest() string {
	if f == nil {
		return ""
	}
	payload := struct {
		Version     int                `json:"version"`
		Kind        string             `json:"kind,omitempty"`
		Project     string             `json:"project"`
		Vars        map[string]string  `json:"vars,omitempty"`
		RuntimeVars map[string]string  `json:"runtimeVars,omitempty"`
		Git         GitPolicy          `json:"git"`
		Builds      map[string]*Build  `json:"builds,omitempty"`
		Targets     map[string]*Target `json:"targets,omitempty"`
		Apps        []*App             `json:"apps,omitempty"`
		Backups     []*Backup          `json:"backups,omitempty"`
		Rollout     *Rollout           `json:"rollout,omitempty"`
	}{
		Version:     f.Version,
		Kind:        f.Kind,
		Project:     f.Project,
		Vars:        f.Vars,
		RuntimeVars: f.RuntimeVars,
		Git:         f.Git,
		Builds:      f.Builds,
		Targets:     f.Targets,
		Apps:        f.Ordered(),
		Backups:     f.Backups,
		Rollout:     f.Rollout,
	}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
