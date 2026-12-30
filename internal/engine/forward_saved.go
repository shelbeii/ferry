package engine

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/flock"
)

// SavedTunnel 本机保存的 SSH 隧道端口映射规则（存在数据目录 tunnels.json，不写进团队共享的 ferry.yaml）。
// 同时兼容「独立连接（connections.yaml）」与「项目目标（ferry.yaml）」。
type SavedTunnel struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`      // 可选备注，如「测试库 MySQL」「测试环境 Redis」
	Config    string `json:"config"`              // ferry.yaml 或 connections.yaml 的绝对路径
	Target    string `json:"target"`              // 目标服务器名
	Kind      string `json:"kind"`                // local | reverse | socks
	Host      string `json:"host,omitempty"`      // local：远端目标主机（默认 127.0.0.1）；reverse：服务器绑定地址（默认 127.0.0.1）
	Port      int    `json:"port,omitempty"`      // local：远端端口；reverse：服务器监听端口；socks：0
	LocalPort int    `json:"localPort,omitempty"` // local / socks：本机监听端口（0 = 自动分配）
	LocalAddr string `json:"localAddr,omitempty"` // reverse：本机目标地址（如 127.0.0.1:3000）
	Container string `json:"container,omitempty"` // local 可选：Docker 容器名（不暴露到主机时直连容器 IP）
	AutoStart bool   `json:"autoStart,omitempty"` // 连接该服务器时自动开启（默认关闭）
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type savedTunnelFile struct {
	Version int           `json:"version"`
	Tunnels []SavedTunnel `json:"tunnels"`
}

var savedTunnelsMu sync.Mutex

func savedTunnelsPath() string     { return appdir.Path("tunnels.json") }
func savedTunnelsLockPath() string { return appdir.Path("tunnels.lock") }

func sameSavedConfigPath(a, b string) bool {
	ca, cb := filepath.Clean(strings.TrimSpace(a)), filepath.Clean(strings.TrimSpace(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func normSavedConfigPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func newSavedTunnelID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("st-%x", time.Now().UnixNano())
	}
	return "st-" + hex.EncodeToString(b[:])
}

// ToForwardSpec 将已保存规则转换为持久运行态 ForwardSpec。
func (t SavedTunnel) ToForwardSpec() ForwardSpec {
	spec := ForwardSpec{
		Target:     t.Target,
		Kind:       t.Kind,
		Port:       t.Port,
		LocalPort:  t.LocalPort,
		LocalAddr:  t.LocalAddr,
		Container:  t.Container,
		PresetID:   t.ID,
		Persistent: true,
	}
	if t.Kind != "socks" && t.Container == "" {
		spec.Host = t.Host
	}
	return spec
}

func (t SavedTunnel) routeSignature() string {
	cfg := normSavedConfigPath(t.Config)
	if runtime.GOOS == "windows" {
		cfg = strings.ToLower(cfg)
	}
	kind := t.Kind
	if kind == "" {
		kind = "local"
	}
	switch kind {
	case "reverse":
		h := strings.TrimSpace(t.Host)
		if h == "" {
			h = "127.0.0.1"
		}
		return fmt.Sprintf("%s\n%s\nreverse\n%s:%d->%s", cfg, t.Target, strings.ToLower(h), t.Port, strings.TrimSpace(t.LocalAddr))
	case "socks":
		return fmt.Sprintf("%s\n%s\nsocks\n%d", cfg, t.Target, t.LocalPort)
	default:
		if c := strings.TrimSpace(t.Container); c != "" {
			return fmt.Sprintf("%s\n%s\nlocal\ncontainer:%s:%d\nlp:%d", cfg, t.Target, c, t.Port, t.LocalPort)
		}
		h := strings.TrimSpace(t.Host)
		if h == "" {
			h = "127.0.0.1"
		}
		return fmt.Sprintf("%s\n%s\nlocal\n%s:%d\nlp:%d", cfg, t.Target, strings.ToLower(h), t.Port, t.LocalPort)
	}
}

// NormalizeSavedTunnel 归一化并校验一条要保存的 SSH 隧道规则。
func NormalizeSavedTunnel(in SavedTunnel) (SavedTunnel, error) {
	t := in
	t.ID = strings.TrimSpace(t.ID)
	t.Name = strings.TrimSpace(t.Name)
	if utf8.RuneCountInString(t.Name) > 80 {
		return SavedTunnel{}, errors.New("规则名称不能超过 80 个字符")
	}
	t.Config = normSavedConfigPath(t.Config)
	if t.Config == "" {
		return SavedTunnel{}, errors.New("请选择隧道所属服务器")
	}
	t.Target = strings.TrimSpace(t.Target)
	if t.Target == "" {
		return SavedTunnel{}, errors.New("请选择目标服务器")
	}
	t.Kind = strings.ToLower(strings.TrimSpace(t.Kind))
	if t.Kind == "" {
		t.Kind = "local"
	}
	t.Host = strings.TrimSpace(t.Host)
	t.LocalAddr = strings.TrimSpace(t.LocalAddr)
	t.Container = strings.TrimSpace(t.Container)

	switch t.Kind {
	case "local":
		if t.Port <= 0 || t.Port > 65535 {
			return SavedTunnel{}, errors.New("远端端口应为 1～65535")
		}
		if t.LocalPort < 0 || t.LocalPort > 65535 {
			return SavedTunnel{}, errors.New("本机监听端口应为 0（自动分配）或 1～65535")
		}
		if t.Container != "" {
			if !reSafeName.MatchString(t.Container) {
				return SavedTunnel{}, fmt.Errorf("容器名 %q 不合法", t.Container)
			}
			if t.Host != "" && t.Host != "127.0.0.1" {
				return SavedTunnel{}, errors.New("远端主机和 Docker 容器名只能填一个")
			}
			t.Host = ""
		} else if t.Host == "" {
			t.Host = "127.0.0.1"
		}
		t.LocalAddr = ""
	case "reverse":
		if t.Port <= 0 || t.Port > 65535 {
			return SavedTunnel{}, errors.New("服务器监听端口应为 1～65535")
		}
		if t.Host == "" {
			t.Host = "127.0.0.1"
		}
		lh, lp, err := net.SplitHostPort(t.LocalAddr)
		if err != nil || strings.TrimSpace(lh) == "" {
			return SavedTunnel{}, errors.New("本机目标地址格式不对，应为 host:port（如 127.0.0.1:3000）")
		}
		p, err := strconv.Atoi(lp)
		if err != nil || p <= 0 || p > 65535 {
			return SavedTunnel{}, errors.New("本机目标端口应为 1～65535")
		}
		t.LocalPort = 0
		t.Container = ""
	case "socks":
		if t.LocalPort < 0 || t.LocalPort > 65535 {
			return SavedTunnel{}, errors.New("本机 SOCKS5 端口应为 0（自动分配）或 1～65535")
		}
		t.Host = ""
		t.Port = 0
		t.LocalAddr = ""
		t.Container = ""
	default:
		return SavedTunnel{}, fmt.Errorf("不支持的隧道模式：%s（支持 local / reverse / socks）", t.Kind)
	}
	return t, nil
}

func readSavedTunnelsLocked() (savedTunnelFile, error) {
	b, err := os.ReadFile(savedTunnelsPath())
	if errors.Is(err, os.ErrNotExist) {
		return savedTunnelFile{Version: 1, Tunnels: []SavedTunnel{}}, nil
	}
	if err != nil {
		return savedTunnelFile{}, err
	}
	var f savedTunnelFile
	if err := json.Unmarshal(b, &f); err != nil {
		return savedTunnelFile{}, fmt.Errorf("读取 %s 失败：%w", savedTunnelsPath(), err)
	}
	if f.Version == 0 {
		f.Version = 1
	}
	if f.Tunnels == nil {
		f.Tunnels = []SavedTunnel{}
	}
	sortSavedTunnels(f.Tunnels)
	return f, nil
}

func writeSavedTunnelsLocked(f savedTunnelFile) error {
	f.Version = 1
	if f.Tunnels == nil {
		f.Tunnels = []SavedTunnel{}
	}
	sortSavedTunnels(f.Tunnels)
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return appdir.WriteFileAtomic(savedTunnelsPath(), append(b, '\n'), 0o600)
}

func sortSavedTunnels(list []SavedTunnel) {
	sort.SliceStable(list, func(i, j int) bool {
		ci, cj := strings.ToLower(list[i].Config), strings.ToLower(list[j].Config)
		if ci != cj {
			return ci < cj
		}
		ti, tj := strings.ToLower(list[i].Target), strings.ToLower(list[j].Target)
		if ti != tj {
			return ti < tj
		}
		if list[i].CreatedAt != list[j].CreatedAt {
			return list[i].CreatedAt < list[j].CreatedAt
		}
		return list[i].ID < list[j].ID
	})
}

func withSavedTunnelsLock(write bool, fn func() error) error {
	savedTunnelsMu.Lock()
	defer savedTunnelsMu.Unlock()
	if write {
		unlock, err := flock.Lock(savedTunnelsLockPath(), 5*time.Second, nil)
		if err != nil {
			return fmt.Errorf("等待隧道配置锁超时：%w", err)
		}
		defer unlock()
	}
	return fn()
}

// canonicalSavedConfigPath 解析配置路径的规范真实路径（用于同源判定与去重，不改变落盘展示路径）：
// 依次解析文件本身或现存最近祖先目录的符号链接与 Windows 8.3 短路径，再拼回尚未创建的尾段。
func canonicalSavedConfigPath(p string) string {
	norm := normSavedConfigPath(p)
	if norm == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(norm); err == nil {
		return filepath.Clean(resolved)
	}
	cur := norm
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return norm
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
	}
}

// 相对路径、软链或 Windows 8.3 短路径下统一按规范真实路径与底层文件身份比对。
func matchesSavedConfigFilter(saved, filter string) bool {
	sNorm := normSavedConfigPath(saved)
	fNorm := normSavedConfigPath(filter)
	if sNorm == "" || fNorm == "" {
		return false
	}
	if sameSavedConfigPath(sNorm, fNorm) {
		return true
	}
	if si, err := os.Stat(sNorm); err == nil {
		if fi, err := os.Stat(fNorm); err == nil && os.SameFile(si, fi) {
			return true
		}
	}
	if sameSavedConfigPath(canonicalSavedConfigPath(sNorm), canonicalSavedConfigPath(fNorm)) {
		return true
	}
	if !sameSavedConfigPath(filepath.Base(sNorm), filepath.Base(fNorm)) {
		return false
	}
	parent, err := os.Stat(filepath.Dir(sNorm))
	if err != nil {
		return false
	}
	other, err := os.Stat(filepath.Dir(fNorm))
	return err == nil && os.SameFile(parent, other)
}

// ListSavedTunnels 读取本机已保存的 SSH 隧道规则；可按 config、target 过滤。
func ListSavedTunnels(configFilter, targetFilter string) ([]SavedTunnel, error) {
	var out []SavedTunnel
	err := withSavedTunnelsLock(false, func() error {
		f, err := readSavedTunnelsLocked()
		if err != nil {
			return err
		}
		cfg := normSavedConfigPath(configFilter)
		tgt := strings.TrimSpace(targetFilter)
		out = make([]SavedTunnel, 0, len(f.Tunnels))
		for _, item := range f.Tunnels {
			if cfg != "" && !matchesSavedConfigFilter(item.Config, cfg) {
				continue
			}
			if tgt != "" && item.Target != tgt {
				continue
			}
			out = append(out, item)
		}
		return nil
	})
	return out, err
}

// GetSavedTunnel 按 ID 或精确名称查找已保存的 SSH 隧道规则。
func GetSavedTunnel(idOrName string) (*SavedTunnel, error) {
	q := strings.TrimSpace(idOrName)
	if q == "" {
		return nil, errors.New("请指定已保存的隧道规则 ID 或名称")
	}
	list, err := ListSavedTunnels("", "")
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == q {
			cp := list[i]
			return &cp, nil
		}
	}
	var nameMatches []SavedTunnel
	for _, item := range list {
		if item.Name != "" && strings.EqualFold(item.Name, q) {
			nameMatches = append(nameMatches, item)
		}
	}
	if len(nameMatches) == 1 {
		cp := nameMatches[0]
		return &cp, nil
	}
	if len(nameMatches) > 1 {
		return nil, fmt.Errorf("存在 %d 条同名的隧道规则 %q，请改用规则 ID 指定", len(nameMatches), q)
	}
	return nil, fmt.Errorf("没有找到已保存的隧道规则：%s", q)
}

// SaveTunnelPreset 新建（ID 为空）或更新一条已保存的 SSH 隧道规则。
func SaveTunnelPreset(in SavedTunnel) (*SavedTunnel, error) {
	norm, err := NormalizeSavedTunnel(in)
	if err != nil {
		return nil, err
	}
	var saved SavedTunnel
	err = withSavedTunnelsLock(true, func() error {
		f, err := readSavedTunnelsLocked()
		if err != nil {
			return err
		}
		sig := norm.routeSignature()
		now := time.Now().UTC().Format(time.RFC3339)
		existingIdx := -1
		for i := range f.Tunnels {
			if norm.ID != "" && f.Tunnels[i].ID == norm.ID {
				existingIdx = i
				continue
			}
			cand := f.Tunnels[i]
			if matchesSavedConfigFilter(cand.Config, norm.Config) {
				cand.Config = norm.Config
			}
			if cand.routeSignature() == sig {
				label := f.Tunnels[i].Name
				if label == "" {
					label = f.Tunnels[i].ID
				}
				return fmt.Errorf("该服务器已存在相同的隧道规则（%s），请直接编辑已有规则", label)
			}
		}
		if existingIdx >= 0 {
			norm.CreatedAt = f.Tunnels[existingIdx].CreatedAt
			if norm.CreatedAt == "" {
				norm.CreatedAt = now
			}
			norm.UpdatedAt = now
			f.Tunnels[existingIdx] = norm
		} else {
			if norm.ID == "" {
				norm.ID = newSavedTunnelID()
			}
			norm.CreatedAt = now
			norm.UpdatedAt = now
			f.Tunnels = append(f.Tunnels, norm)
		}
		if err := writeSavedTunnelsLocked(f); err != nil {
			return err
		}
		saved = norm
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

// RemoveSavedTunnel 按 ID 删除一条已保存的 SSH 隧道规则。
func RemoveSavedTunnel(id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, errors.New("请提供要删除的隧道规则 ID")
	}
	removed := false
	err := withSavedTunnelsLock(true, func() error {
		f, err := readSavedTunnelsLocked()
		if err != nil {
			return err
		}
		next := make([]SavedTunnel, 0, len(f.Tunnels))
		for _, item := range f.Tunnels {
			if item.ID == id {
				removed = true
				continue
			}
			next = append(next, item)
		}
		if !removed {
			return nil
		}
		f.Tunnels = next
		return writeSavedTunnelsLocked(f)
	})
	return removed, err
}

// RemoveSavedTunnelsForTarget 删除绑定到指定 (config, target) 的全部已保存隧道规则（删除独立连接时联动清理）。
func RemoveSavedTunnelsForTarget(configPath, target string) (int, error) {
	cfg := normSavedConfigPath(configPath)
	tgt := strings.TrimSpace(target)
	if cfg == "" || tgt == "" {
		return 0, nil
	}
	removed := 0
	err := withSavedTunnelsLock(true, func() error {
		f, err := readSavedTunnelsLocked()
		if err != nil {
			return err
		}
		next := make([]SavedTunnel, 0, len(f.Tunnels))
		for _, item := range f.Tunnels {
			if matchesSavedConfigFilter(item.Config, cfg) && item.Target == tgt {
				removed++
				continue
			}
			next = append(next, item)
		}
		if removed == 0 {
			return nil
		}
		f.Tunnels = next
		return writeSavedTunnelsLocked(f)
	})
	return removed, err
}

// CheckSavedTunnelRelink 在移动配置文件前检查规则冲突。落盘时在写锁内重新检查。
func CheckSavedTunnelRelink(fromConfig, toConfig string) error {
	_, err := relinkSavedTunnels(fromConfig, toConfig, false, nil)
	return err
}

// RelinkSavedTunnels 将指向旧项目配置文件路径的已保存隧道规则迁移到新路径（ferry move-config 联动）。
func RelinkSavedTunnels(fromConfig, toConfig string) (int, error) {
	return relinkSavedTunnels(fromConfig, toConfig, true, nil)
}

// MoveWithSavedTunnels 在同一把写锁内检查冲突、移动项目并更新规则。
// move 只负责配置和项目数据，不能在回调内再次访问隧道规则。
func MoveWithSavedTunnels(fromConfig, toConfig string, move func() error) (int, error) {
	return relinkSavedTunnels(fromConfig, toConfig, true, move)
}

func relinkSavedTunnels(fromConfig, toConfig string, write bool, move func() error) (int, error) {
	from := normSavedConfigPath(fromConfig)
	to := normSavedConfigPath(toConfig)
	if from == "" || to == "" {
		if move != nil {
			return 0, errors.New("配置路径为空或相同")
		}
		return 0, nil
	}
	if matchesSavedConfigFilter(from, to) && move != nil {
		return 0, errors.New("配置路径为空或相同")
	}
	if sameSavedConfigPath(from, to) {
		return 0, nil
	}
	moved := 0
	err := withSavedTunnelsLock(write, func() error {
		f, err := readSavedTunnelsLocked()
		if err != nil {
			return err
		}
		routes := make(map[string]string)
		for _, rule := range f.Tunnels {
			if matchesSavedConfigFilter(rule.Config, from) {
				// 属于待迁移集合的规则不预先加入目标路由表，避免软链或 Windows 8.3 短路径别名触发自身冲突。
				continue
			}
			if matchesSavedConfigFilter(rule.Config, to) {
				// 目的目录可能通过软链或 Windows 短路径被引用，比较前统一路径部分。
				rule.Config = to
				routes[rule.routeSignature()] = rule.ID
			}
		}
		for i := range f.Tunnels {
			rule := &f.Tunnels[i]
			if !matchesSavedConfigFilter(rule.Config, from) {
				continue
			}
			if sameSavedConfigPath(rule.Config, to) {
				sig := rule.routeSignature()
				if other, exists := routes[sig]; exists && other != rule.ID {
					return fmt.Errorf("隧道规则 %s 与 %s 在新位置指向相同路由，请先编辑或移除重复规则", rule.ID, other)
				}
				routes[sig] = rule.ID
				continue
			}
			rule.Config = to
			sig := rule.routeSignature()
			if other, exists := routes[sig]; exists && other != rule.ID {
				return fmt.Errorf("隧道规则 %s 与 %s 在新位置指向相同路由，请先编辑或移除重复规则", rule.ID, other)
			}
			routes[sig] = rule.ID
			moved++
		}
		if move != nil {
			if err := move(); err != nil {
				return err
			}
		}
		if !write || moved == 0 {
			return nil
		}
		return writeSavedTunnelsLocked(f)
	})
	if err != nil {
		return 0, err
	}
	return moved, nil
}
