package dbx

import (
	"errors"
	"fmt"

	"github.com/captain/ferry/internal/secret"
)

type credentialRef struct {
	ID       string `json:"id"`
	Revision string `json:"revision,omitempty"`
	AI       bool   `json:"ai,omitempty"`
}

func (c Conn) ref(ai bool) credentialRef {
	v := c.PasswordRevision
	if ai {
		v = c.AIRevision
	}
	return credentialRef{c.ID, v, ai}
}
func (r credentialRef) account() string {
	key := PasswordAccount(r.ID)
	if r.AI {
		key = AIPasswordAccount(r.ID)
	}
	if r.Revision != "" {
		key += ":v:" + r.Revision
	}
	return key
}

// 从本机已提交的连接读取凭据引用，不信任编辑窗口带回的版本号。
func StoredPassword(id string, ai bool) (string, bool, error) {
	c, err := Get(id)
	if err != nil {
		return "", false, err
	}
	return secret.Get(c.ref(ai).account())
}

type stagedPassword struct {
	ref          credentialRef
	value, label string
}

var lookupDBPassword = secret.Get
var setDBPassword = secret.SetLabeled
var removeDBPassword = secret.Delete
var persistDBStore = writeStore

// CleanupStatus 仅传递计数与操作提示，不暴露凭据引用或系统凭据库的错误正文。
type CleanupStatus struct {
	PendingCount   int    `json:"pendingCount"`
	CleanupWarning string `json:"cleanupWarning,omitempty"`
}

func (s CleanupStatus) err() error {
	if s.CleanupWarning != "" {
		return errors.New(s.CleanupWarning)
	}
	return nil
}

func dedupCredentialRefs(refs []credentialRef) []credentialRef {
	if len(refs) <= 1 {
		return refs
	}
	seen := make(map[string]bool, len(refs))
	out := make([]credentialRef, 0, len(refs))
	for _, r := range refs {
		key := r.account()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

// 先登记待回收的引用，再写密码。中途退出也能在下次保存时清理。
// 提交时一次性将连接切到新引用，并把旧引用移入待回收列表。
func commitStore(old storeFile, cs []Conn, stage []stagedPassword, retire []credentialRef) (CleanupStatus, error) {
	next := storeFile{Connections: cs, Pending: dedupCredentialRefs(append(append([]credentialRef(nil), old.Pending...), retire...))}
	if len(stage) > 0 {
		for _, p := range stage {
			// 确认凭据库可用且新版本尚不存在，再登记清理日志。
			if _, exists, err := lookupDBPassword(p.ref.account()); err != nil {
				return CleanupStatus{}, err
			} else if exists {
				return CleanupStatus{}, errors.New("凭据版本已存在，请重试")
			}
			old.Pending = append(old.Pending, p.ref)
		}
		if err := persistDBStore(old); err != nil {
			return CleanupStatus{}, err
		}
		for i, p := range stage {
			if err := setDBPassword(p.ref.account(), p.value, p.label); err != nil {
				// 凭据后端可能已写入才报错，一并清理本次尝试的独立版本。
				old.Pending = old.Pending[:len(old.Pending)-len(stage)+i+1]
				return CleanupStatus{}, errors.Join(err, cleanupStore(old).err())
			}
		}
	}
	if err := persistDBStore(next); err != nil {
		if len(stage) > 0 {
			return CleanupStatus{}, errors.Join(err, cleanupStore(old).err())
		}
		return CleanupStatus{}, err
	}
	return cleanupStore(next), nil
}

func cleanupStore(f storeFile) CleanupStatus {
	f.Pending = dedupCredentialRefs(f.Pending)
	if len(f.Pending) == 0 {
		return CleanupStatus{}
	}
	// 保护仍被当前连接引用的版本。即使旧日志重复或异常，也不能删除在用密码。
	active := map[string]bool{}
	for _, c := range f.Connections {
		if c.SavePassword {
			active[c.ref(false).account()] = true
		}
		if c.AIUser != "" {
			active[c.ref(true).account()] = true
		}
	}
	count := len(f.Pending)
	var failed []credentialRef
	for _, ref := range f.Pending {
		if active[ref.account()] {
			continue
		}
		if err := removeDBPassword(ref.account()); err != nil {
			failed = append(failed, ref)
		}
	}
	f.Pending = failed
	if err := persistDBStore(f); err != nil {
		return CleanupStatus{count, "凭据清理进度未保存，请重试清理"}
	}
	if len(failed) > 0 {
		return CleanupStatus{len(failed), fmt.Sprintf("仍有 %d 项旧凭据未清理，请解锁系统凭据库后重试清理", len(failed))}
	}
	return CleanupStatus{}
}
