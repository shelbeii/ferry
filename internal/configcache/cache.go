package configcache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/settings"
)

func cloneSettings(st settings.Settings) settings.Settings {
	b, err := json.Marshal(st)
	if err != nil {
		return st
	}
	var out settings.Settings
	if err := json.Unmarshal(b, &out); err != nil {
		return st
	}
	return out
}

// racyStatAge 文件修改后至少过了这么久，才允许只凭 (ModTime, Size) 命中缓存（防同毫秒/同秒同字节覆盖导致读旧数据）。
var racyStatAge = 2 * time.Second

type fileSig struct {
	exists bool
	mod    time.Time
	size   int64
}

func statSig(p string) (fileSig, bool) {
	fi, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return fileSig{exists: false}, true
		}
		return fileSig{}, false
	}
	if fi.IsDir() {
		return fileSig{}, false
	}
	return fileSig{exists: true, mod: fi.ModTime(), size: fi.Size()}, true
}

func (a fileSig) equal(b fileSig) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return a.size == b.size && a.mod.Equal(b.mod)
}

// settled 判断文件在读取开始前就已稳定超过 racyStatAge，避免同秒/同大小并发覆写埋下「2 秒后命中脏缓存」隐患。
func (a fileSig) settled(at time.Time) bool {
	if !a.exists {
		return true
	}
	return at.Sub(a.mod) > racyStatAge
}

func (a fileSig) freshMatch(b fileSig, now time.Time) bool {
	if !a.equal(b) {
		return false
	}
	return b.settled(now)
}

var (
	// 仅用于单元测试确定性复现读后并发写入窗口，生产环境下始终为 nil。
	testAfterSettingsRead func()
	testAfterConfigRead   func()
	testAfterLocalRead    func()
)

var settingsCache struct {
	mu   sync.Mutex
	gen  uint64
	path string
	sig  fileSig
	val  settings.Settings
	ok   bool
}

// LoadSettings 按 settings.json 的路径 + (ModTime, Size) 做防竞态缓存；
// 仅在读前/读后签名一致、文件已过防竞态窗口且期间未触发 Invalidate 时写入缓存，杜绝并发写入导致的永久缓存投毒。
func LoadSettings() (settings.Settings, error) {
	settingsCache.mu.Lock()
	gen := settingsCache.gen
	settingsCache.mu.Unlock()

	p := appdir.SettingsFile()
	sig1, statOK := statSig(p)
	readStart := time.Now()
	if statOK {
		settingsCache.mu.Lock()
		if settingsCache.ok && settingsCache.path == p && settingsCache.sig.freshMatch(sig1, readStart) {
			v := cloneSettings(settingsCache.val)
			settingsCache.mu.Unlock()
			return v, nil
		}
		settingsCache.mu.Unlock()
	}
	st, err := settings.Load()
	if err != nil {
		return st, err
	}
	if fn := testAfterSettingsRead; fn != nil {
		fn()
	}
	if sig2, ok2 := statSig(p); statOK && ok2 && sig1.equal(sig2) && sig1.settled(readStart) && appdir.SettingsFile() == p {
		settingsCache.mu.Lock()
		if settingsCache.gen == gen {
			settingsCache.path = p
			settingsCache.sig = sig2
			settingsCache.val = cloneSettings(st)
			settingsCache.ok = true
		}
		settingsCache.mu.Unlock()
	}
	return st, nil
}

type cachedConfig struct {
	cfgSig    fileSig
	localPath string
	localSig  fileSig
	file      *config.File
}

var configCache struct {
	mu      sync.Mutex
	gen     uint64
	entries map[string]cachedConfig
}

// LoadConfig 按 ferry.yaml 与对应的 local 本机设置文件双签名做防竞态缓存：
// 任一文件发生变化、或修改时间在 2 秒以内、或路径变动，都会立即重新完整解析，保证数据完整不缺失；
// 仅在 ferry.yaml 与 local.json 读前/读后签名均保持一致、均已过防竞态窗口且期间未触发 Invalidate 时入缓存。
func LoadConfig(cfgPath string) (*config.File, error) {
	clean := filepath.Clean(cfgPath)
	key := clean
	if filepath.Separator == '\\' {
		key = strings.ToLower(clean)
	}
	configCache.mu.Lock()
	gen := configCache.gen
	configCache.mu.Unlock()

	sig1, statOK := statSig(clean)
	readStart := time.Now()
	if statOK && sig1.exists {
		configCache.mu.Lock()
		if ent, ok := configCache.entries[key]; ok && ent.cfgSig.freshMatch(sig1, readStart) {
			if ent.localPath == "" {
				f := ent.file
				configCache.mu.Unlock()
				return f, nil
			}
			if lsig, lok := statSig(ent.localPath); lok && ent.localSig.freshMatch(lsig, readStart) {
				f := ent.file
				configCache.mu.Unlock()
				return f, nil
			}
		}
		configCache.mu.Unlock()
	}
	f, err := config.Load(clean)
	if err != nil {
		return nil, err
	}
	if fn := testAfterConfigRead; fn != nil {
		fn()
	}
	sig2, ok2 := statSig(clean)

	var (
		lp          string
		lsig1       fileSig
		lsig2       fileSig
		lok1, lok2  bool
		localStart  time.Time
		localStable = true
	)
	if f.Kind != config.KindConnections {
		lp = config.LocalFile(f.Project, f.Path)
		lsig1, lok1 = statSig(lp)
		localStart = time.Now()
		l, err := config.ReadLocal(f.Project, f.Path)
		if err != nil {
			return nil, err
		}
		if fn := testAfterLocalRead; fn != nil {
			fn()
		}
		lsig2, lok2 = statSig(lp)
		localStable = lok1 && lok2 && lsig1.equal(lsig2) && lsig1.settled(localStart)
		f.ApplyLocal(l)
		if len(l.Targets) > 0 {
			if err := f.ValidateTargetJumps(); err != nil {
				return nil, fmt.Errorf("本机设置 %s 与配置合并后无效：\n%w", lp, err)
			}
		}
	}
	if statOK && ok2 && sig1.exists && sig1.equal(sig2) && sig1.settled(readStart) && localStable {
		configCache.mu.Lock()
		if configCache.gen == gen {
			if configCache.entries == nil {
				configCache.entries = map[string]cachedConfig{}
			}
			if len(configCache.entries) > 128 {
				clear(configCache.entries)
			}
			configCache.entries[key] = cachedConfig{
				cfgSig:    sig2,
				localPath: lp,
				localSig:  lsig2,
				file:      f,
			}
		}
		configCache.mu.Unlock()
	}
	return f, nil
}

// Invalidate 清空内存中的配置与设置缓存（主要供测试或数据目录切换后调用）。
func Invalidate() {
	settingsCache.mu.Lock()
	settingsCache.gen++
	settingsCache.ok = false
	settingsCache.path = ""
	settingsCache.mu.Unlock()

	configCache.mu.Lock()
	configCache.gen++
	clear(configCache.entries)
	configCache.mu.Unlock()
}
