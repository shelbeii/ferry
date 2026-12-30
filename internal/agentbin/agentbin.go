// Package agentbin 内嵌各架构的 ferry-agent（由 scripts/build 先交叉编译到 bin/）。
package agentbin

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

//go:embed all:bin
var bins embed.FS

// Meta 某个架构 agent 的轻量元数据（不含二进制正文，便于常驻缓存）。
type Meta struct {
	Arch   string
	Size   int64
	SHA256 string
}

// Binary 某个架构的 agent 完整内容。
type Binary struct {
	Arch   string
	Data   []byte
	SHA256 string
}

// metaCache 仅缓存内嵌 agent 的校验和与字节数（每架构不足 200 字节），绝不在堆上常驻几十 MB 的正文拷贝；
// FERRY_AGENT_DIR 里的文件随时可能重新构建，不缓存。
var (
	metaCache sync.Map
	statMu    sync.Mutex
)

func agentFileName(arch string) (string, error) {
	if arch == "" || strings.ContainsAny(arch, `/\`) {
		return "", fmt.Errorf("无效的 agent 架构：%q", arch)
	}
	return "ferry-agent-linux-" + arch, nil
}

func missingErr(arch, name string) error {
	return fmt.Errorf("没有 %s 的 agent（%s）：先运行 scripts/build.ps1 或 scripts/build.sh 构建 ferry", arch, name)
}

func hashReader(r io.Reader) (int64, string, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// Stat 流式读取 linux/<arch> agent 的大小与 SHA-256，不在堆上分配整包副本。
// 环境变量 FERRY_AGENT_DIR 指向目录时优先从该目录读取且不缓存（开发调试用）。
func Stat(arch string) (*Meta, error) {
	name, err := agentFileName(arch)
	if err != nil {
		return nil, err
	}
	if dir := os.Getenv("FERRY_AGENT_DIR"); dir != "" {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return nil, missingErr(arch, name)
		}
		defer f.Close()
		n, sum, err := hashReader(f)
		if err != nil {
			return nil, fmt.Errorf("读取 %s 的 agent（%s）失败：%w", arch, name, err)
		}
		return &Meta{Arch: arch, Size: n, SHA256: sum}, nil
	}
	if v, ok := metaCache.Load(name); ok {
		m := *v.(*Meta)
		return &m, nil
	}
	statMu.Lock()
	defer statMu.Unlock()
	if v, ok := metaCache.Load(name); ok {
		m := *v.(*Meta)
		return &m, nil
	}
	f, err := bins.Open("bin/" + name)
	if err != nil {
		return nil, missingErr(arch, name)
	}
	defer f.Close()
	n, sum, err := hashReader(f)
	if err != nil {
		return nil, fmt.Errorf("读取内置 %s agent（%s）失败：%w", arch, name, err)
	}
	m := &Meta{Arch: arch, Size: n, SHA256: sum}
	metaCache.Store(name, m)
	cp := *m
	return &cp, nil
}

// Open 按流式打开 linux/<arch> agent 并返回与之严格一致的元数据；
// 内嵌模式直接从只读映像分段读取，零整包堆拷贝。调用方负责 Close。
func Open(arch string) (io.ReadCloser, *Meta, error) {
	name, err := agentFileName(arch)
	if err != nil {
		return nil, nil, err
	}
	if dir := os.Getenv("FERRY_AGENT_DIR"); dir != "" {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return nil, nil, missingErr(arch, name)
		}
		n, sum, err := hashReader(f)
		if err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("读取 %s 的 agent（%s）失败：%w", arch, name, err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("重置 %s 的 agent（%s）读取位置失败：%w", arch, name, err)
		}
		return f, &Meta{Arch: arch, Size: n, SHA256: sum}, nil
	}
	meta, err := Stat(arch)
	if err != nil {
		return nil, nil, err
	}
	f, err := bins.Open("bin/" + name)
	if err != nil {
		return nil, nil, missingErr(arch, name)
	}
	return f, meta, nil
}

// Get 按需读取 linux/<arch> 的完整 agent 字节切片（不常驻缓存 Data，使用完后由 GC 回收）。
// 仅需校验和/大小时优先使用 Stat；需流式上传或压缩时优先使用 Open。
func Get(arch string) (*Binary, error) {
	name, err := agentFileName(arch)
	if err != nil {
		return nil, err
	}
	if dir := os.Getenv("FERRY_AGENT_DIR"); dir != "" {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, missingErr(arch, name)
		}
		sum := sha256.Sum256(data)
		return &Binary{Arch: arch, Data: data, SHA256: hex.EncodeToString(sum[:])}, nil
	}
	meta, err := Stat(arch)
	if err != nil {
		return nil, err
	}
	data, err := bins.ReadFile("bin/" + name)
	if err != nil {
		return nil, missingErr(arch, name)
	}
	return &Binary{Arch: arch, Data: data, SHA256: meta.SHA256}, nil
}
