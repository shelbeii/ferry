package remote

import (
	"bufio"
	"context"
	"io"
	"strconv"
	"strings"
	"sync"
)

const idMapMaxBytes = 512 << 10

// ReadUserGroups 尽最大努力经 SFTP 并发读取 /etc/passwd 与 /etc/group，返回 UID/GID 到名称的映射。
// 任一文件不可读或受限时返回空映射而不报错，调用方平滑退回数字 UID/GID。
func (c *FileClient) ReadUserGroups(ctx context.Context) (users map[uint32]string, groups map[uint32]string) {
	if ctx.Err() != nil {
		return nil, nil
	}
	s, err := c.sftp(ctx)
	if err != nil {
		return nil, nil
	}
	stopScan := c.watchScan(ctx, s)
	defer stopScan()
	readMap := func(p string) map[uint32]string {
		if ctx.Err() != nil {
			return nil
		}
		f, err := s.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		return parseIDMap(io.LimitReader(ctxReader{ctx: ctx, r: f}, idMapMaxBytes))
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); users = readMap("/etc/passwd") }()
	go func() { defer wg.Done(); groups = readMap("/etc/group") }()
	wg.Wait()
	return users, groups
}

// parseIDMap 解析 /etc/passwd 或 /etc/group（两者均为 name:x:id:... 格式）。
func parseIDMap(r io.Reader) map[uint32]string {
	out := map[uint32]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 4)
		if len(parts) < 3 || parts[0] == "" {
			continue
		}
		id, err := strconv.ParseUint(parts[2], 10, 32)
		if err != nil {
			continue
		}
		u := uint32(id)
		if _, exists := out[u]; !exists {
			out[u] = parts[0]
		}
	}
	return out
}
