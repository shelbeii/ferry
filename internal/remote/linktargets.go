package remote

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// linkInfo 链接指向的东西：是不是目录、多大、是否断链、链接目标字符串。
type linkInfo struct {
	dir       bool
	size      int64
	hasSize   bool
	broken    bool
	hasStat   bool
	target    string
	hasTarget bool
}

// linkTargetsCommand 一条命令同时采集：
//  1. find -L 跟随链接后的目标类型与大小（常规目录/文件/悬空断链）；
//  2. find -H 不跟随目录内子项，输出 %Y（跟随后的类型，含循环软链 'L' 与悬空断链 'N'）及 NUL 分隔的原始链接目标
//     （GNU findutils 4.9+ 对循环软链在 find -L 下会跳过 -printf，由 find -H 的 %Y 精确兜底）。
//
// 用 sh -c 包裹确保 sudo -n 在 Defaults env_reset 下不会因前置环境变量 LC_ALL=C 报错，同时把 2>/dev/null 留在子 shell 内。
func linkTargetsCommand(dir string) string {
	q := sudoQuote(dir)
	script := "find -L " + q + ` -maxdepth 1 -mindepth 1 -printf '%y\t%s\t%f\n' 2>/dev/null; ` +
		"find -H " + q + ` -maxdepth 1 -mindepth 1 -type l -printf 'Y\t%Y\t%f\0%l\n' 2>/dev/null`
	inner := "LC_ALL=C timeout -k 5s 60s sh -c " + sudoQuote(script)
	return "sh -c " + sudoQuote(inner)
}

// parseLinkTargets 解析上面那条命令的输出。
// 统计行（%y\t%s\t%f）只按前两个制表符切分；
// 目标行（Y\t%Y\t%f\0%l 或兼容格式 T\t%f\0%l）按 NUL 切分名称与目标，文件名含制表符也能无损解析。
func parseLinkTargets(lines []string) map[string]linkInfo {
	out := make(map[string]linkInfo, len(lines))
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "Y\t"); ok {
			targetType, payload, ok := strings.Cut(rest, "\t")
			if !ok {
				continue
			}
			name, target, ok := strings.Cut(payload, "\x00")
			if !ok || name == "" {
				continue
			}
			v := out[name]
			v.target = target
			v.hasTarget = true
			if targetType == "L" || targetType == "N" {
				v.broken = true
				v.hasStat = true
			}
			out[name] = v
			continue
		}
		if rest, ok := strings.CutPrefix(line, "T\t"); ok {
			name, target, ok := strings.Cut(rest, "\x00")
			if !ok || name == "" {
				continue
			}
			v := out[name]
			v.target = target
			v.hasTarget = true
			out[name] = v
			continue
		}
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}
		n, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		v := out[f[2]]
		v.dir = f[0] == "d"
		v.size = n
		v.hasSize = true
		// GNU find -L 对悬空软链输出 'l'，对循环软链（ELOOP）输出大写 'L'。
		v.broken = f[0] == "l" || f[0] == "L"
		v.hasStat = true
		out[f[2]] = v
	}
	return out
}

// linkTargets 用一条命令问清这些链接指向目录还是文件及链接目标，返回没问全的下标（调用方对这些再逐个 ReadLink/Stat）。
// 不能执行命令（提权的文件会话）、没有 find、没权限看这个目录时，全部退回逐个问，结果和以前一样。
func (c *FileClient) linkTargets(dir string, out []FileEntry, links []int) []int {
	return c.linkTargetsContext(context.Background(), dir, out, links)
}

func (c *FileClient) linkTargetsContext(parent context.Context, dir string, out []FileEntry, links []int) []int {
	if c.run == nil || len(links) == 0 || parent.Err() != nil {
		return links
	}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	var lines []string
	res, err := c.run(ctx, linkTargetsCommand(dir), nil, func(line string) { lines = append(lines, line) })
	if err != nil {
		return links
	}
	_ = res // 断链、没权限时 find 会返回非零，但已经列出来的照样用；没列到的下面逐个问
	got := parseLinkTargets(lines)
	var rest []int
	for _, i := range links {
		v, ok := got[out[i].Name]
		if !ok {
			rest = append(rest, i)
			continue
		}
		if v.hasStat {
			out[i].Dir, out[i].BrokenLink = v.dir, v.broken
			if v.hasSize {
				out[i].Size = v.size
			}
		}
		if v.hasTarget {
			out[i].LinkTarget = v.target
		}
		if !v.hasStat || !v.hasTarget {
			rest = append(rest, i)
		}
	}
	return rest
}
