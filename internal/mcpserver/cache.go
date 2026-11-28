package mcpserver

import (
	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/configcache"
	"github.com/captain/ferry/internal/settings"
)

// loadSettingsCached 委托共享的 configcache 按路径与 (ModTime, Size) 防竞态缓存读取全局设置。
func loadSettingsCached() (settings.Settings, error) {
	return configcache.LoadSettings()
}

// loadConfigCached 委托共享的 configcache 按 ferry.yaml 与本机 local 文件双签名防竞态缓存解析配置。
func loadConfigCached(cfgPath string) (*config.File, error) {
	return configcache.LoadConfig(cfgPath)
}
