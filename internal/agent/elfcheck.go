package agent

import (
	"debug/elf"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// 纯 Go 静态 ELF 校验与动态库依赖解析（B139）：
// 严禁对目标 ELF 可执行文件调用 ldd 或执行其 PT_INTERP，彻底杜绝以 root 权限执行不可信 ELF 载荷。

const (
	maxELFInterpBytes  = 4096
	maxELFSectionBytes = 4 << 20
	elfVerFlagWeak     = 0x2
	elfVerFlagBase     = 0x1
)

// elfInterp 读取 ELF 的动态链接器路径：优先读取内核实际使用的 PT_INTERP 程序头，
// 若无则回退检查 .interp 节。
func elfInterp(f *elf.File) string {
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP && p.Filesz > 0 && p.Filesz < maxELFInterpBytes {
			data, err := io.ReadAll(io.LimitReader(p.Open(), maxELFInterpBytes))
			if err == nil {
				return strings.TrimRight(string(data), "\x00")
			}
		}
	}
	if sec := f.Section(".interp"); sec != nil && sec.Size > 0 && sec.Size < maxELFInterpBytes {
		if data, err := sec.Data(); err == nil {
			return strings.TrimRight(string(data), "\x00")
		}
	}
	return ""
}

// checkELFExecutable 纯静态校验 ELF 架构与 PT_INTERP 动态加载器存在性。
func checkELFExecutable(executable, arch string) error {
	fh, _, err := openRegularFileNonBlocking(executable)
	if err != nil {
		return nil // 无法打开或非普通文件由上层处理
	}
	defer fh.Close()
	f, err := elf.NewFile(fh)
	if err != nil {
		return nil // 有些服务用脚本作为启动入口
	}
	defer f.Close()
	switch arch {
	case "amd64":
		if f.Machine != elf.EM_X86_64 && f.Machine != elf.EM_386 {
			return fmt.Errorf("启动程序 %s 的架构 %s 与服务器 %s 不匹配", executable, f.Machine, arch)
		}
	case "arm64":
		if f.Machine != elf.EM_AARCH64 && f.Machine != elf.EM_ARM {
			return fmt.Errorf("启动程序 %s 的架构 %s 与服务器 %s 不匹配", executable, f.Machine, arch)
		}
	}
	if loader := elfInterp(f); loader != "" {
		if !strings.HasPrefix(loader, "/") || path.Clean(loader) != loader {
			return fmt.Errorf("启动程序 %s 的动态加载器路径无效：%q", executable, loader)
		}
		st, err := os.Stat(loader)
		if err != nil {
			return fmt.Errorf("启动程序 %s 需要的动态加载器 %s 不可用：%w", executable, loader, err)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("启动程序 %s 需要的动态加载器 %s 不是普通文件", executable, loader)
		}
	}
	return nil
}

// checkELFSharedLibs 使用纯 Go debug/elf 解析 DT_NEEDED、DT_RPATH、DT_RUNPATH、PT_INTERP
// 与 GNU 符号版本需求（SHT_GNU_VERNEED），结合标准库目录、LD_LIBRARY_PATH 与 ldconfig -p 缓存完成检查，
// 绝不执行目标 ELF 或调用 ldd。
func (a *Agent) checkELFSharedLibs(executable string, env map[string]string) error {
	fh, _, err := openRegularFileNonBlocking(executable)
	if err != nil {
		return nil
	}
	defer fh.Close()
	f, err := elf.NewFile(fh)
	if err != nil {
		return nil // 非 ELF（如脚本）直接跳过
	}
	defer f.Close()
	loader := elfInterp(f)
	if loader == "" {
		return nil // 静态编译程序不需要动态库
	}
	needed, err := f.ImportedLibraries()
	if err != nil || len(needed) == 0 {
		return nil
	}
	realExec := executable
	if r, rerr := filepath.EvalSymlinks(executable); rerr == nil && r != "" {
		realExec = r
	}
	originDir := filepath.Dir(realExec)
	rpath, _ := f.DynString(elf.DT_RPATH)
	runpath, _ := f.DynString(elf.DT_RUNPATH)

	var searchDirs []string
	// 按 ELF 规范顺序组装搜索路径：无 DT_RUNPATH 时的 DT_RPATH -> LD_LIBRARY_PATH -> DT_RUNPATH
	if len(runpath) == 0 {
		searchDirs = append(searchDirs, expandELFSearchPaths(rpath, originDir, f.Class)...)
	}
	if env != nil {
		searchDirs = append(searchDirs, splitELFSearchPath(env["LD_LIBRARY_PATH"])...)
	}
	searchDirs = append(searchDirs, expandELFSearchPaths(runpath, originDir, f.Class)...)
	if len(runpath) > 0 && len(rpath) > 0 {
		searchDirs = append(searchDirs, expandELFSearchPaths(rpath, originDir, f.Class)...)
	}

	var ldCache map[string][]string
	if a != nil && a.Sys != nil {
		out, _ := a.Sys.Shell("LC_ALL=C ldconfig -p 2>/dev/null || LC_ALL=C /sbin/ldconfig -p 2>/dev/null || true", 5*time.Second)
		if strings.TrimSpace(out) != "" {
			ldCache = parseLDConfigCache(out, f.Class, f.Machine)
		}
	}
	stdDirs := standardELFLibDirs(f.Class, f.Machine)
	return checkELFDependencies(executable, f, loader, originDir, needed, searchDirs, ldCache, stdDirs)
}

func checkELFDependencies(executable string, f *elf.File, loader, originDir string, needed, searchDirs []string, ldCache map[string][]string, stdDirs []string) error {
	verNeeds := parseELFVerneed(f)
	var missingLibs []string
	var missingGlibc []string
	seenLib := map[string]bool{}
	seenVer := map[string]bool{}

	for _, lib := range needed {
		if lib == "" || isVirtualELFLib(lib) {
			continue
		}
		resolved := resolveELFLibrary(lib, loader, originDir, f.Class, f.Machine, searchDirs, ldCache, stdDirs)
		if resolved == "" {
			if !seenLib[lib] {
				seenLib[lib] = true
				missingLibs = append(missingLibs, lib)
			}
			continue
		}
		if reqVers := verNeeds[lib]; len(reqVers) > 0 {
			avail := parseELFVerdefFromFile(resolved)
			if len(avail) > 0 {
				for _, ver := range reqVers {
					if !avail[ver] && (strings.HasPrefix(ver, "GLIBC_") || strings.HasPrefix(ver, "GLIBCXX_")) {
						if !seenVer[ver] {
							seenVer[ver] = true
							missingGlibc = append(missingGlibc, ver)
						}
					}
				}
			}
		}
	}
	if len(missingGlibc) > 0 {
		return fmt.Errorf("启动程序 %s 需要更高版本的系统基础库（%s），当前服务器系统版本不兼容；请更换低版本 glibc 编译包或静态编译包", executable, strings.Join(missingGlibc, "、"))
	}
	if len(missingLibs) > 0 {
		return fmt.Errorf("启动程序 %s 缺少系统动态库：%s（请先在服务器上安装对应依赖库，或检查 LD_LIBRARY_PATH 环境变量）", executable, strings.Join(missingLibs, "、"))
	}
	return nil
}

func isVirtualELFLib(name string) bool {
	switch name {
	case "linux-vdso.so.1", "linux-vdso64.so.1", "linux-vdso32.so.1", "linux-gate.so.1":
		return true
	}
	return false
}

func splitELFSearchPath(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, seg := range filepath.SplitList(raw) {
		seg = strings.TrimSpace(seg)
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func expandELFSearchPaths(entries []string, originDir string, class elf.Class) []string {
	libToken := "lib"
	if class == elf.ELFCLASS64 {
		libToken = "lib64"
	}
	repl := strings.NewReplacer(
		"${ORIGIN}", originDir,
		"$ORIGIN", originDir,
		"${LIB}", libToken,
		"$LIB", libToken,
	)
	var out []string
	seen := map[string]bool{}
	for _, entry := range entries {
		for _, seg := range strings.Split(entry, ":") {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			expanded := filepath.Clean(repl.Replace(seg))
			if expanded != "" && !seen[expanded] {
				seen[expanded] = true
				out = append(out, expanded)
			}
		}
	}
	return out
}

func standardELFLibDirs(class elf.Class, machine elf.Machine) []string {
	switch {
	case machine == elf.EM_X86_64:
		return []string{"/lib64", "/usr/lib64", "/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu", "/lib", "/usr/lib", "/usr/local/lib64", "/usr/local/lib"}
	case machine == elf.EM_AARCH64:
		return []string{"/lib64", "/usr/lib64", "/lib/aarch64-linux-gnu", "/usr/lib/aarch64-linux-gnu", "/lib", "/usr/lib", "/usr/local/lib64", "/usr/local/lib"}
	case machine == elf.EM_386:
		return []string{"/lib/i386-linux-gnu", "/usr/lib/i386-linux-gnu", "/lib", "/usr/lib", "/usr/local/lib"}
	case machine == elf.EM_ARM:
		return []string{"/lib/arm-linux-gnueabihf", "/usr/lib/arm-linux-gnueabihf", "/lib/arm-linux-gnueabi", "/usr/lib/arm-linux-gnueabi", "/lib", "/usr/lib", "/usr/local/lib"}
	case class == elf.ELFCLASS64:
		return []string{"/lib64", "/usr/lib64", "/lib", "/usr/lib", "/usr/local/lib64", "/usr/local/lib"}
	default:
		return []string{"/lib", "/usr/lib", "/usr/local/lib"}
	}
}

// parseLDConfigCache 解析 ldconfig -p 输出为 soname -> 候选路径列表（架构匹配的条目排在前面）。
func parseLDConfigCache(out string, class elf.Class, machine elf.Machine) map[string][]string {
	preferred := map[string][]string{}
	fallback := map[string][]string{}
	for _, line := range splitLines(out) {
		t := strings.TrimSpace(line)
		left, right, ok := strings.Cut(t, "=>")
		if !ok {
			continue
		}
		target := strings.TrimSpace(right)
		if target == "" {
			continue
		}
		left = strings.TrimSpace(left)
		soname, flags, _ := strings.Cut(left, " ")
		soname = strings.TrimSpace(soname)
		if soname == "" {
			continue
		}
		if ldConfigFlagsMatch(flags, class, machine) {
			preferred[soname] = append(preferred[soname], target)
		} else {
			fallback[soname] = append(fallback[soname], target)
		}
	}
	res := make(map[string][]string, len(preferred)+len(fallback))
	for k, v := range preferred {
		res[k] = append(res[k], v...)
	}
	for k, v := range fallback {
		res[k] = append(res[k], v...)
	}
	return res
}

func ldConfigFlagsMatch(flags string, class elf.Class, machine elf.Machine) bool {
	lower := strings.ToLower(flags)
	switch machine {
	case elf.EM_X86_64:
		return strings.Contains(lower, "x86-64")
	case elf.EM_AARCH64:
		return strings.Contains(lower, "aarch64")
	case elf.EM_386:
		return !strings.Contains(lower, "x86-64") && !strings.Contains(lower, "aarch64")
	default:
		if class == elf.ELFCLASS64 {
			return strings.Contains(lower, "64")
		}
		return true
	}
}

func resolveELFLibrary(lib, loader, originDir string, class elf.Class, machine elf.Machine, searchDirs []string, ldCache map[string][]string, stdDirs []string) string {
	if strings.Contains(lib, "/") {
		expanded := strings.NewReplacer("${ORIGIN}", originDir, "$ORIGIN", originDir).Replace(lib)
		if matchELFObject(expanded, class, machine) {
			return expanded
		}
		return ""
	}
	seen := map[string]bool{}
	tryPath := func(p string) bool {
		if p == "" || seen[p] {
			return false
		}
		seen[p] = true
		return matchELFObject(p, class, machine)
	}
	for _, dir := range searchDirs {
		cand := filepath.Join(dir, lib)
		if tryPath(cand) {
			return cand
		}
	}
	if ldCache != nil {
		for _, cand := range ldCache[lib] {
			if tryPath(cand) {
				return cand
			}
		}
	}
	for _, dir := range stdDirs {
		cand := filepath.Join(dir, lib)
		if tryPath(cand) {
			return cand
		}
	}
	if loader != "" && path.Base(loader) == lib && tryPath(loader) {
		return loader
	}
	return ""
}

func matchELFObject(p string, wantClass elf.Class, wantMachine elf.Machine) bool {
	fh, _, err := openRegularFileNonBlocking(p)
	if err != nil {
		return false
	}
	defer fh.Close()
	obj, err := elf.NewFile(fh)
	if err != nil {
		return false
	}
	defer obj.Close()
	return obj.Class == wantClass && obj.Machine == wantMachine
}

// parseELFVerneed 纯静态解析 ELF SHT_GNU_VERNEED (.gnu.version_r)，返回 library -> 必需的符号版本列表（跳过弱依赖）。
func parseELFVerneed(f *elf.File) map[string][]string {
	out := map[string][]string{}
	for _, sec := range f.Sections {
		if sec.Type != elf.SHT_GNU_VERNEED || sec.Size == 0 || sec.Size > maxELFSectionBytes {
			continue
		}
		if int(sec.Link) >= len(f.Sections) {
			continue
		}
		strSec := f.Sections[sec.Link]
		if strSec.Size > maxELFSectionBytes {
			continue
		}
		data, err := sec.Data()
		if err != nil {
			continue
		}
		strtab, err := strSec.Data()
		if err != nil {
			continue
		}
		bo := f.ByteOrder
		off := 0
		for steps := 0; steps < 4096 && off+16 <= len(data); steps++ {
			ver := bo.Uint16(data[off : off+2])
			cnt := int(bo.Uint16(data[off+2 : off+4]))
			fileIdx := bo.Uint32(data[off+4 : off+8])
			auxDelta := bo.Uint32(data[off+8 : off+12])
			nextDelta := bo.Uint32(data[off+12 : off+16])
			if ver == 1 {
				libName := elfCString(strtab, fileIdx)
				if libName != "" && uint64(off)+uint64(auxDelta) < uint64(len(data)) {
					auxOff := off + int(auxDelta)
					for i := 0; i < cnt && i < 4096 && auxOff+16 <= len(data); i++ {
						flags := bo.Uint16(data[auxOff+4 : auxOff+6])
						nameIdx := bo.Uint32(data[auxOff+8 : auxOff+12])
						vnaNext := bo.Uint32(data[auxOff+12 : auxOff+16])
						if flags&elfVerFlagWeak == 0 {
							if vname := elfCString(strtab, nameIdx); vname != "" {
								out[libName] = append(out[libName], vname)
							}
						}
						if vnaNext == 0 || uint64(auxOff)+uint64(vnaNext) >= uint64(len(data)) {
							break
						}
						auxOff += int(vnaNext)
					}
				}
			}
			if nextDelta == 0 || uint64(off)+uint64(nextDelta) >= uint64(len(data)) {
				break
			}
			off += int(nextDelta)
		}
	}
	return out
}

// parseELFVerdefFromFile 纯静态读取目标动态库的 SHT_GNU_VERDEF (.gnu.version_d) 版本集合。
func parseELFVerdefFromFile(p string) map[string]bool {
	fh, _, err := openRegularFileNonBlocking(p)
	if err != nil {
		return nil
	}
	defer fh.Close()
	f, err := elf.NewFile(fh)
	if err != nil {
		return nil
	}
	defer f.Close()
	return parseELFVerdef(f)
}

func parseELFVerdef(f *elf.File) map[string]bool {
	out := map[string]bool{}
	for _, sec := range f.Sections {
		if sec.Type != elf.SHT_GNU_VERDEF || sec.Size == 0 || sec.Size > maxELFSectionBytes {
			continue
		}
		if int(sec.Link) >= len(f.Sections) {
			continue
		}
		strSec := f.Sections[sec.Link]
		if strSec.Size > maxELFSectionBytes {
			continue
		}
		data, err := sec.Data()
		if err != nil {
			continue
		}
		strtab, err := strSec.Data()
		if err != nil {
			continue
		}
		bo := f.ByteOrder
		off := 0
		for steps := 0; steps < 4096 && off+20 <= len(data); steps++ {
			ver := bo.Uint16(data[off : off+2])
			flags := bo.Uint16(data[off+2 : off+4])
			cnt := int(bo.Uint16(data[off+6 : off+8]))
			auxDelta := bo.Uint32(data[off+12 : off+16])
			nextDelta := bo.Uint32(data[off+16 : off+20])
			if ver == 1 && flags&elfVerFlagBase == 0 && cnt > 0 && uint64(off)+uint64(auxDelta)+8 <= uint64(len(data)) {
				auxOff := off + int(auxDelta)
				nameIdx := bo.Uint32(data[auxOff : auxOff+4])
				if vname := elfCString(strtab, nameIdx); vname != "" {
					out[vname] = true
				}
			}
			if nextDelta == 0 || uint64(off)+uint64(nextDelta) >= uint64(len(data)) {
				break
			}
			off += int(nextDelta)
		}
	}
	return out
}

func elfCString(table []byte, offset uint32) string {
	if uint64(offset) >= uint64(len(table)) {
		return ""
	}
	rest := table[offset:]
	for i, b := range rest {
		if b == 0 {
			return string(rest[:i])
		}
	}
	return ""
}
