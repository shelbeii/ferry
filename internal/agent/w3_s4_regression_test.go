package agent

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// buildSyntheticELF64 构造用于单元测试的最小 64 位小端 ELF 文件（不依赖外部编译器，全平台可运行），
// 支持 PT_INTERP、DT_NEEDED、DT_RPATH、DT_RUNPATH、SHT_GNU_VERNEED 与 SHT_GNU_VERDEF。
type syntheticELFSpec struct {
	machine elf.Machine
	interp  string
	needed  []string
	rpath   string
	runpath string
	verneed map[string][]string // lib -> required versions
	verdef  []string            // provided versions
	elfType elf.Type            // default ET_EXEC / ET_DYN
}

func buildSyntheticELF64(spec syntheticELFSpec) []byte {
	if spec.machine == 0 {
		spec.machine = elf.EM_X86_64
	}
	if spec.elfType == 0 {
		spec.elfType = elf.ET_DYN
	}

	// 1. 构造 .dynstr 与 .shstrtab
	var dynstr bytes.Buffer
	dynstr.WriteByte(0)
	addDynStr := func(s string) uint32 {
		off := uint32(dynstr.Len())
		dynstr.WriteString(s)
		dynstr.WriteByte(0)
		return off
	}

	type dynEntry struct {
		tag int64
		val uint64
	}
	var dyns []dynEntry
	for _, lib := range spec.needed {
		dyns = append(dyns, dynEntry{int64(elf.DT_NEEDED), uint64(addDynStr(lib))})
	}
	if spec.rpath != "" {
		dyns = append(dyns, dynEntry{int64(elf.DT_RPATH), uint64(addDynStr(spec.rpath))})
	}
	if spec.runpath != "" {
		dyns = append(dyns, dynEntry{int64(elf.DT_RUNPATH), uint64(addDynStr(spec.runpath))})
	}
	if len(dyns) > 0 {
		dyns = append(dyns, dynEntry{int64(elf.DT_NULL), 0})
	}

	var dynBuf bytes.Buffer
	for _, d := range dyns {
		_ = binary.Write(&dynBuf, binary.LittleEndian, d.tag)
		_ = binary.Write(&dynBuf, binary.LittleEndian, d.val)
	}

	var verneedBuf bytes.Buffer
	if len(spec.verneed) > 0 {
		libs := make([]string, 0, len(spec.verneed))
		for lib := range spec.verneed {
			libs = append(libs, lib)
		}
		for li, lib := range libs {
			vers := spec.verneed[lib]
			entrySize := uint32(16 + len(vers)*16)
			nextDelta := uint32(0)
			if li < len(libs)-1 {
				nextDelta = entrySize
			}
			_ = binary.Write(&verneedBuf, binary.LittleEndian, uint16(1))
			_ = binary.Write(&verneedBuf, binary.LittleEndian, uint16(len(vers)))
			_ = binary.Write(&verneedBuf, binary.LittleEndian, addDynStr(lib))
			_ = binary.Write(&verneedBuf, binary.LittleEndian, uint32(16))
			_ = binary.Write(&verneedBuf, binary.LittleEndian, nextDelta)
			for vi, v := range vers {
				vnaNext := uint32(0)
				if vi < len(vers)-1 {
					vnaNext = 16
				}
				_ = binary.Write(&verneedBuf, binary.LittleEndian, uint32(0)) // hash
				_ = binary.Write(&verneedBuf, binary.LittleEndian, uint16(0)) // flags
				_ = binary.Write(&verneedBuf, binary.LittleEndian, uint16(vi+2))
				_ = binary.Write(&verneedBuf, binary.LittleEndian, addDynStr(v))
				_ = binary.Write(&verneedBuf, binary.LittleEndian, vnaNext)
			}
		}
	}

	var verdefBuf bytes.Buffer
	if len(spec.verdef) > 0 {
		for vi, v := range spec.verdef {
			nextDelta := uint32(0)
			if vi < len(spec.verdef)-1 {
				nextDelta = 28 // 20 + 8
			}
			_ = binary.Write(&verdefBuf, binary.LittleEndian, uint16(1)) // version
			_ = binary.Write(&verdefBuf, binary.LittleEndian, uint16(0)) // flags
			_ = binary.Write(&verdefBuf, binary.LittleEndian, uint16(vi+2))
			_ = binary.Write(&verdefBuf, binary.LittleEndian, uint16(1))  // cnt
			_ = binary.Write(&verdefBuf, binary.LittleEndian, uint32(0))  // hash
			_ = binary.Write(&verdefBuf, binary.LittleEndian, uint32(20)) // aux
			_ = binary.Write(&verdefBuf, binary.LittleEndian, nextDelta)
			_ = binary.Write(&verdefBuf, binary.LittleEndian, addDynStr(v))
			_ = binary.Write(&verdefBuf, binary.LittleEndian, uint32(0))
		}
	}

	var shstr bytes.Buffer
	shstr.WriteByte(0)
	addShStr := func(s string) uint32 {
		off := uint32(shstr.Len())
		shstr.WriteString(s)
		shstr.WriteByte(0)
		return off
	}

	type secDef struct {
		name    uint32
		typ     elf.SectionType
		link    uint32
		entsize uint64
		data    []byte
	}
	secs := []secDef{{}} // index 0: SHT_NULL
	// index 1: .dynstr
	dynstrIdx := uint32(len(secs))
	secs = append(secs, secDef{name: addShStr(".dynstr"), typ: elf.SHT_STRTAB, data: dynstr.Bytes()})
	if dynBuf.Len() > 0 {
		secs = append(secs, secDef{name: addShStr(".dynamic"), typ: elf.SHT_DYNAMIC, link: dynstrIdx, entsize: 16, data: dynBuf.Bytes()})
	}
	if verneedBuf.Len() > 0 {
		secs = append(secs, secDef{name: addShStr(".gnu.version_r"), typ: elf.SHT_GNU_VERNEED, link: dynstrIdx, data: verneedBuf.Bytes()})
	}
	if verdefBuf.Len() > 0 {
		secs = append(secs, secDef{name: addShStr(".gnu.version_d"), typ: elf.SHT_GNU_VERDEF, link: dynstrIdx, data: verdefBuf.Bytes()})
	}
	var interpBytes []byte
	if spec.interp != "" {
		interpBytes = append([]byte(spec.interp), 0)
		secs = append(secs, secDef{name: addShStr(".interp"), typ: elf.SHT_PROGBITS, data: interpBytes})
	}
	shstrIdx := uint16(len(secs))
	shstrName := addShStr(".shstrtab")
	secs = append(secs, secDef{name: shstrName, typ: elf.SHT_STRTAB, data: shstr.Bytes()})

	const ehdrSize = 64
	const phdrSize = 56
	const shdrSize = 64
	phnum := uint16(0)
	phoff := uint64(0)
	if len(interpBytes) > 0 {
		phnum = 1
		phoff = ehdrSize
	}

	var body bytes.Buffer
	body.Write(make([]byte, ehdrSize+int(phnum)*phdrSize))
	offsets := make([]uint64, len(secs))
	var interpOff uint64
	for i := 1; i < len(secs); i++ {
		for body.Len()%8 != 0 {
			body.WriteByte(0)
		}
		offsets[i] = uint64(body.Len())
		if len(interpBytes) > 0 && bytes.Equal(secs[i].data, interpBytes) {
			interpOff = offsets[i]
		}
		body.Write(secs[i].data)
	}
	for body.Len()%8 != 0 {
		body.WriteByte(0)
	}
	shoff := uint64(body.Len())
	for i, s := range secs {
		sh := elf.Section64{
			Name:      s.name,
			Type:      uint32(s.typ),
			Off:       offsets[i],
			Size:      uint64(len(s.data)),
			Link:      s.link,
			Addralign: 1,
			Entsize:   s.entsize,
		}
		_ = binary.Write(&body, binary.LittleEndian, sh)
	}

	out := body.Bytes()
	ehdr := elf.Header64{
		Ident:     [16]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:      uint16(spec.elfType),
		Machine:   uint16(spec.machine),
		Version:   uint32(elf.EV_CURRENT),
		Phoff:     phoff,
		Shoff:     shoff,
		Ehsize:    ehdrSize,
		Phentsize: phdrSize,
		Phnum:     phnum,
		Shentsize: shdrSize,
		Shnum:     uint16(len(secs)),
		Shstrndx:  shstrIdx,
	}
	var ehBuf bytes.Buffer
	_ = binary.Write(&ehBuf, binary.LittleEndian, ehdr)
	copy(out[:ehdrSize], ehBuf.Bytes())
	if phnum == 1 {
		ph := elf.Prog64{
			Type:   uint32(elf.PT_INTERP),
			Flags:  uint32(elf.PF_R),
			Off:    interpOff,
			Filesz: uint64(len(interpBytes)),
			Memsz:  uint64(len(interpBytes)),
			Align:  1,
		}
		var phBuf bytes.Buffer
		_ = binary.Write(&phBuf, binary.LittleEndian, ph)
		copy(out[ehdrSize:ehdrSize+phdrSize], phBuf.Bytes())
	}
	return out
}

// B139: checkELFSharedLibs 严禁调用 ldd，必须用纯 Go debug/elf 解析 DT_NEEDED、RPATH/RUNPATH、LD_LIBRARY_PATH、ldconfig -p 与 GLIBC 版本。
func TestB139PureGoELFDependencyCheck(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	libDir := filepath.Join(tmp, "lib")
	cacheLibDir := filepath.Join(tmp, "cachelib")
	for _, d := range []string{binDir, libDir, cacheLibDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 创建合法 x86_64 .so 与错误架构 aarch64 .so
	libOK := filepath.Join(libDir, "libfoo.so.1")
	if err := os.WriteFile(libOK, buildSyntheticELF64(syntheticELFSpec{machine: elf.EM_X86_64}), 0o644); err != nil {
		t.Fatal(err)
	}
	libWrongArch := filepath.Join(libDir, "libarm.so.1")
	if err := os.WriteFile(libWrongArch, buildSyntheticELF64(syntheticELFSpec{machine: elf.EM_AARCH64}), 0o644); err != nil {
		t.Fatal(err)
	}
	libCache := filepath.Join(cacheLibDir, "libbar.so.2")
	if err := os.WriteFile(libCache, buildSyntheticELF64(syntheticELFSpec{machine: elf.EM_X86_64}), 0o644); err != nil {
		t.Fatal(err)
	}
	libcOld := filepath.Join(cacheLibDir, "libc.so.6")
	if err := os.WriteFile(libcOld, buildSyntheticELF64(syntheticELFSpec{
		machine: elf.EM_X86_64,
		verdef:  []string{"GLIBC_2.2.5", "GLIBC_2.31"},
	}), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 自定义 PT_INTERP（模拟恶意加载器）+ 缺失依赖库 -> 必须纯静态报错且绝不执行 ldd
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard}
	maliciousInterp := "/tmp/ferry-b139-evil-interp"
	missingBin := filepath.Join(binDir, "missing-app")
	if err := os.WriteFile(missingBin, buildSyntheticELF64(syntheticELFSpec{
		machine: elf.EM_X86_64,
		interp:  maliciousInterp,
		needed:  []string{"libdefinitely_missing_b139.so.9"},
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	err := a.checkELFSharedLibs(missingBin, nil)
	if err == nil || !strings.Contains(err.Error(), "libdefinitely_missing_b139.so.9") {
		t.Fatalf("应静态检出缺失动态库：%v", err)
	}
	for _, call := range f.calls {
		if strings.Contains(call, "ldd") || strings.Contains(call, missingBin) || strings.Contains(call, maliciousInterp) {
			t.Fatalf("严禁执行 ldd 或目标 ELF/PT_INTERP：%s", call)
		}
	}

	// 2. DT_RUNPATH ($ORIGIN/../lib) + LD_LIBRARY_PATH + ldconfig -p 联合解析通过
	f2 := newFake(t)
	ldCmd := "LC_ALL=C ldconfig -p 2>/dev/null || LC_ALL=C /sbin/ldconfig -p 2>/dev/null || true"
	f2.shellOut = map[string]string{
		ldCmd: "\tlibbar.so.2 (libc6,x86-64) => " + libCache + "\n\tlibc.so.6 (libc6,x86-64) => " + libcOld + "\n",
	}
	a2 := &Agent{Sys: f2, Out: io.Discard}
	okBin := filepath.Join(binDir, "ok-app")
	if err := os.WriteFile(okBin, buildSyntheticELF64(syntheticELFSpec{
		machine: elf.EM_X86_64,
		interp:  maliciousInterp,
		runpath: "$ORIGIN/../lib",
		needed:  []string{"libfoo.so.1", "libbar.so.2", "libc.so.6", "linux-vdso.so.1"},
		verneed: map[string][]string{"libc.so.6": {"GLIBC_2.2.5", "GLIBC_2.31"}},
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a2.checkELFSharedLibs(okBin, nil); err != nil {
		t.Fatalf("合法 RPATH + ldconfig 依赖应通过：%v", err)
	}

	// 3. 架构不匹配的 .so 不能冒充满足依赖
	wrongArchBin := filepath.Join(binDir, "wrong-arch-lib")
	if err := os.WriteFile(wrongArchBin, buildSyntheticELF64(syntheticELFSpec{
		machine: elf.EM_X86_64,
		interp:  maliciousInterp,
		runpath: "$ORIGIN/../lib",
		needed:  []string{"libarm.so.1"},
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a2.checkELFSharedLibs(wrongArchBin, nil); err == nil || !strings.Contains(err.Error(), "libarm.so.1") {
		t.Fatalf("架构不匹配的 .so 不应被误认为满足依赖：%v", err)
	}

	// 4. GLIBC 版本不兼容（要求 GLIBC_2.38，而 libc.so.6 仅提供 GLIBC_2.31）
	glibcBin := filepath.Join(binDir, "glibc-too-new")
	if err := os.WriteFile(glibcBin, buildSyntheticELF64(syntheticELFSpec{
		machine: elf.EM_X86_64,
		interp:  maliciousInterp,
		needed:  []string{"libc.so.6"},
		verneed: map[string][]string{"libc.so.6": {"GLIBC_2.38"}},
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a2.checkELFSharedLibs(glibcBin, nil); err == nil || !strings.Contains(err.Error(), "GLIBC_2.38") {
		t.Fatalf("应静态检出 GLIBC_2.38 不兼容：%v", err)
	}

	// 5. LD_LIBRARY_PATH 可满足目录外自定义库
	envBin := filepath.Join(binDir, "env-app")
	if err := os.WriteFile(envBin, buildSyntheticELF64(syntheticELFSpec{
		machine: elf.EM_X86_64,
		interp:  maliciousInterp,
		needed:  []string{"libfoo.so.1"},
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.checkELFSharedLibs(envBin, map[string]string{"LD_LIBRARY_PATH": libDir}); err != nil {
		t.Fatalf("LD_LIBRARY_PATH 应满足依赖：%v", err)
	}

	// 6. 静态 ELF（无 PT_INTERP）直接跳过，不调用任何外部命令
	f3 := newFake(t)
	a3 := &Agent{Sys: f3, Out: io.Discard}
	staticBin := filepath.Join(binDir, "static-app")
	if err := os.WriteFile(staticBin, buildSyntheticELF64(syntheticELFSpec{machine: elf.EM_X86_64}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a3.checkELFSharedLibs(staticBin, nil); err != nil || len(f3.calls) != 0 {
		t.Fatalf("静态 ELF 应直接放行且零命令执行：err=%v calls=%v", err, f3.calls)
	}
}

// B140: 拒绝 !AllowRoot 时的 systemd +/!/!! 特权前缀，并确保 lockUnitRuntimes 不跳过带特权前缀的命令。
func TestB140PrivilegedExecPrefixAndRuntimeLock(t *testing.T) {
	basePlan := func(execCmd string, allowRoot bool) *proto.SoftwarePlan {
		u := "myapp"
		if allowRoot {
			u = "root"
		}
		return &proto.SoftwarePlan{
			Template: "myapp", Title: "MyApp", Name: "myapp", Dir: "/opt/ferry-software/myapp",
			User: u, AllowRoot: allowRoot, Exec: execCmd, ReadyMode: "process",
			Package: &proto.PlanPackage{File: "app", SHA256: strings.Repeat("a", 64), Format: "binary"},
		}
	}
	for _, bad := range []string{
		"+/opt/ferry-software/myapp/app",
		"!/opt/ferry-software/myapp/app",
		"!!/opt/ferry-software/myapp/app",
		"-+/opt/ferry-software/myapp/app",
		"@!/opt/ferry-software/myapp/app",
		`"+/opt/ferry-software/myapp/app"`,
	} {
		if err := validatePlan(basePlan(bad, false)); err == nil {
			t.Errorf("AllowRoot=false 时应拒绝特权前缀 %q", bad)
		}
		if err := validatePlan(basePlan(bad, true)); err != nil {
			t.Errorf("AllowRoot=true 时应允许 %q：%v", bad, err)
		}
	}

	// swservice save 对非 root 实例拒绝 + / ! / !!
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()
	f := newFake(t)
	ferry := filepath.Join(f.root, "ferry")
	dir := "/opt/ferry-software/svc"
	in := proto.SoftwareInstance{Name: "svc", Kind: "svc", Title: "Svc", Dir: dir, Unit: swUnit("svc"), User: "svc", ReadyMode: "process"}
	b, _ := json.Marshal(in)
	os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
	os.WriteFile(filepath.Join(ferry, "software", "svc.json"), b, 0o644)

	for _, bad := range []string{"+" + dir + "/app", "!" + dir + "/app", "!!" + dir + "/app"} {
		r := exec1(t, f, "swservice", &proto.Request{
			FerryDir: ferry, Instance: "svc", Action: "save",
			SwServiceEdit: &proto.SwServiceEdit{Exec: bad, ReadyMode: "process"},
		})
		if r.result.RC != proto.CodeBadInput || !strings.Contains(r.result.Msg, "特权前缀") {
			t.Fatalf("swservice save 应拒绝 %q：rc=%d msg=%s", bad, r.result.RC, r.result.Msg)
		}
	}

	// lockUnitRuntimes 不得跳过带 + / ! / !! 前缀的 ExecStart 中的 Ferry 运行环境
	// Windows 上切换至临时目录所在盘并去掉盘符，使路径以 / 开头匹配 unitAccessNeedsAll 的 plainPath 规则
	t.Chdir(ferry)
	ferryPosix := filepath.ToSlash(strings.TrimPrefix(ferry, filepath.VolumeName(ferry)))
	runtimes := filepath.Join(ferry, "runtimes")
	javaPath := filepath.Join(runtimes, "java-17", "bin", "java")
	os.MkdirAll(filepath.Dir(javaPath), 0o755)
	os.WriteFile(javaPath, []byte("#!/bin/sh\n"), 0o755)
	javaPosix := filepath.ToSlash(strings.TrimPrefix(javaPath, filepath.VolumeName(javaPath)))
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{FerryDir: ferryPosix}}
	lockPath := filepath.Join(filepath.Clean(ferryPosix), "runtimes", ".lock")
	f.namedLocks = map[string]bool{lockPath: true}
	for _, prefix := range []string{"+", "!", "!!"} {
		unit := ManagedMarker + "\n[Service]\nExecStart=" + prefix + javaPosix + " -jar /opt/app.jar\n"
		if _, err := a.lockUnitRuntimes([]byte(unit)); err == nil || !strings.Contains(err.Error(), "锁定运行环境") {
			t.Fatalf("前缀 %q 的 ExecStart 必须锁定运行环境：%v", prefix, err)
		}
	}
}

// B142: checkSoftwareExec 与 fixScriptCRLFInDir 对真实目录内脚本自动修复 CRLF，且拒绝目录外/不存在或非法脚本。
func TestB142CheckSoftwareExecSafeRootAndCRLF(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard}
	instDir := t.TempDir()
	script := filepath.Join(instDir, "start.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\r\necho ok\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.fixScriptCRLFInDir("app", instDir, script)
	data, err := os.ReadFile(script)
	if err != nil || bytes.Contains(data, []byte("\r")) {
		t.Fatalf("真实目录内脚本应被安全转换为 LF：%q %v", string(data), err)
	}
	// 目录外文件绝不能经 fixScriptCRLFInDir 被修改
	outside := filepath.Join(t.TempDir(), "outside.sh")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\r\necho keep\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.fixScriptCRLFInDir("app", instDir, outside)
	outData, _ := os.ReadFile(outside)
	if !bytes.Contains(outData, []byte("\r\n")) {
		t.Fatal("fixScriptCRLFInDir 不得修改安装目录外的文件")
	}
}

// B141: swupgrade 在回滚 Keep 数据 Rename 失败时绝不 RemoveAll(cur)，并拒绝符号链接逃逸。
func TestB141SwUpgradeRollbackPreservesDataOnRenameError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("需要 POSIX 绝对路径")
	}
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	f := newFake(t)
	f.users = map[string]bool{"nacos": true}
	ferry := filepath.Join(f.root, "ferry")
	dir := filepath.ToSlash(filepath.Join(f.root, "opt", "nacos"))
	os.MkdirAll(filepath.Join(dir, "nacos", "data"), 0o755)
	os.WriteFile(filepath.Join(dir, "nacos", "data", "important.db"), []byte("user-secret-data"), 0o644)

	in := proto.SoftwareInstance{Name: "nacos", Kind: "nacos", Title: "Nacos", Version: "1.0", Dir: dir, Unit: swUnit("nacos"), User: "nacos", ReadyMode: "process"}
	b, _ := json.Marshal(in)
	os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
	os.WriteFile(filepath.Join(ferry, "software", "nacos.json"), b, 0o644)
	os.WriteFile(filepath.Join(f.unitDir, swUnit("nacos")), []byte(ManagedMarker+"\n[Service]\nExecStart=/bin/true\n"), 0o644)

	// 构造新版本 tar.gz（但服务启动会失败触发回滚）
	stage := filepath.Join(f.root, ".ferry", "incoming", "u1")
	os.MkdirAll(stage, 0o755)
	pkgPath := filepath.Join(stage, "nacos-2.0.tar.gz")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "nacos/bin/run", Typeflag: tar.TypeReg, Mode: 0o755, Size: 2})
	tw.Write([]byte("ok"))
	tw.Close()
	gz.Close()
	os.WriteFile(pkgPath, buf.Bytes(), 0o644)
	sum := sha256.Sum256(buf.Bytes())

	// 正常回滚（无 Rename 错误）：保留数据必须完整移回旧版本
	f.unitBad[swUnit("nacos")] = true
	r := exec1(t, f, "swupgrade", &proto.Request{
		Root: f.root, FerryDir: ferry, Stage: stage,
		Install: &proto.SoftwarePlan{
			Name: "nacos", Version: "2.0", Keep: []string{"nacos/data"},
			Package: &proto.PlanPackage{File: "nacos-2.0.tar.gz", SHA256: hex.EncodeToString(sum[:]), Size: int64(buf.Len()), Format: "tar.gz", Strip: 1, Into: "nacos"},
		},
	})
	if r.result.RC == proto.CodeOK {
		t.Fatal("新版本启动失败时应触发回滚并返回失败")
	}
	got, err := os.ReadFile(filepath.Join(dir, "nacos", "data", "important.db"))
	if err != nil || string(got) != "user-secret-data" {
		t.Fatalf("回滚后保留数据应完整恢复：%q err=%v", string(got), err)
	}

	// 回滚期间 Rename 失败（例如旧位置出现非空冲突目录）：绝不能执行 RemoveAll(cur) 销毁保留数据
	stage2 := filepath.Join(f.root, ".ferry", "incoming", "u2")
	os.MkdirAll(stage2, 0o755)
	os.WriteFile(filepath.Join(stage2, "nacos-2.0.tar.gz"), buf.Bytes(), 0o644)
	conflictSys := &upgradeConflictSys{
		fakeSys:      f,
		conflictPath: filepath.Join(dir, ".ferry-old", "nacos", "data", "blocker"),
	}
	a := &Agent{Sys: conflictSys, Out: io.Discard}
	var out bytes.Buffer
	a.Out = &out
	rc := a.Run("swupgrade", &proto.Request{
		Proto: proto.Version, Root: f.root, FerryDir: ferry, Stage: stage2,
		Install: &proto.SoftwarePlan{
			Name: "nacos", Version: "2.0", Keep: []string{"nacos/data"},
			Package: &proto.PlanPackage{File: "nacos-2.0.tar.gz", SHA256: hex.EncodeToString(sum[:]), Size: int64(buf.Len()), Format: "tar.gz", Strip: 1, Into: "nacos"},
		},
	})
	if rc == proto.CodeOK || !strings.Contains(out.String(), "为避免丢失数据未删除") {
		t.Fatalf("回滚 Rename 失败时应中止删除 cur 并提示手工恢复：rc=%d out=%s", rc, out.String())
	}
	got2, err := os.ReadFile(filepath.Join(dir, "nacos", "data", "important.db"))
	if err != nil || string(got2) != "user-secret-data" {
		t.Fatalf("回滚 Rename 失败后必须保留 cur 内的用户数据：%q err=%v", string(got2), err)
	}
}

type upgradeConflictSys struct {
	*fakeSys
	conflictPath string
}

func (s *upgradeConflictSys) Systemctl(args ...string) error {
	if len(args) >= 2 && args[0] == "start" && s.conflictPath != "" {
		_ = os.MkdirAll(filepath.Dir(s.conflictPath), 0o755)
		_ = os.WriteFile(s.conflictPath, []byte("block-rename"), 0o644)
	}
	return s.fakeSys.Systemctl(args...)
}

// B143 + B151: ferry.env 的 systemd EnvironmentFile 规范转义/解析往返一致，防止行尾反斜杠吞并下一变量，且 writeFileAtomic 原子安全写入。
func TestB143AndB151SwEnvEscapingAndAtomicWrite(t *testing.T) {
	in := map[string]string{
		"A_TRAIL_BS": `foo\`,
		"B_NEXT":     "secret-value",
		"C_QUOTES":   `hello "world" \ 'single'`,
		"D_SPACES":   "  leading and trailing  ",
		"E_PLAIN":    "plain123",
		"F_EMPTY":    "",
	}
	encoded := formatSwEnvContent(in)
	if strings.Contains(string(encoded), "A_TRAIL_BS=foo\\\n") {
		t.Fatalf("行尾反斜杠未转义会导致 systemd 续行吞并下一变量：\n%s", string(encoded))
	}
	parsed := parseSwEnvContent(string(encoded))
	for k, want := range in {
		if parsed[k] != want {
			t.Errorf("键 %s 往返失真：got=%q want=%q\nencoded:\n%s", k, parsed[k], want, string(encoded))
		}
	}

	// formatInstallSwEnv 不应二次转义已由 swtpl.EnvValue 编码的双引号值，但要转义原生未编码的末尾反斜杠
	installEncoded := formatInstallSwEnv(map[string]string{
		"PRE_QUOTED": `"a\"b"`,
		"RAW_BS":     `end\`,
	})
	installParsed := parseSwEnvContent(string(installEncoded))
	if installParsed["PRE_QUOTED"] != `a"b` || installParsed["RAW_BS"] != `end\` {
		t.Fatalf("install env 解析不对：%#v\nraw:\n%s", installParsed, string(installEncoded))
	}

	// 解析 systemd 续行、单引号字面量与分号/井号注释
	rawSystemd := "# comment\n; semicolon comment\nCONT=hello\\\nworld\nSINGLE='a\\b\"c'\nUNQUOTED=foo\\ bar  \n"
	got := parseSwEnvContent(rawSystemd)
	if got["CONT"] != "helloworld" || got["SINGLE"] != `a\b"c` || got["UNQUOTED"] != "foo bar" {
		t.Fatalf("systemd EnvironmentFile 解析结果不对：%#v", got)
	}

	// writeFileAtomic 正常写入且不留临时文件
	dir := t.TempDir()
	dst := filepath.Join(dir, "target.conf")
	if err := writeFileAtomic(dst, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "hello" {
		t.Fatalf("writeFileAtomic 内容不对：%q %v", string(data), err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != "target.conf" {
		t.Fatalf("不应残留临时文件：%v", ents)
	}
}

// B144: 限制 /proc/<pid>/root 路径边界与读取大小上限，阻断 ../ 越界读取宿主机文件与大文件 OOM。
func TestB144ProcRootConfinementAndBoundedRead(t *testing.T) {
	outer := t.TempDir()
	hostSecret := filepath.Join(outer, "host-secret.properties")
	if err := os.WriteFile(hostSecret, []byte("server.port=9999\nnacos.console.port=19999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 同时构造一个宿主机 JAR，验证 manifestVersionInRoot 无法通过 ../ 逃逸读取
	hostJar := filepath.Join(outer, "host.jar")
	{
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("META-INF/MANIFEST.MF")
		w.Write([]byte("Implementation-Version: 9.9.9-host\n"))
		zw.Close()
		os.WriteFile(hostJar, buf.Bytes(), 0o644)
	}

	procRoot := filepath.Join(outer, "proc", "42", "root")
	os.MkdirAll(filepath.Join(procRoot, "opt", "nacos", "conf"), 0o755)
	os.WriteFile(filepath.Join(procRoot, "opt", "nacos", "conf", "application.properties"), []byte("server.port=8848\n"), 0o644)

	s := webSrc{root: procRoot, env: func() map[string]string { return nil }}

	// 1. ../../../../ 路径穿越不得逃逸出 procRoot 读取宿主机 host-secret.properties
	escaped := s.at("/../../../../host-secret.properties")
	if !strings.HasPrefix(filepath.Clean(escaped), filepath.Clean(procRoot)) {
		t.Fatalf("webSrc.at 发生路径逃逸：%s（root=%s）", escaped, procRoot)
	}
	props := s.readProps([]string{"/../../../../host-secret.properties"})
	if props["server.port"] != "" || props["nacos.console.port"] != "" {
		t.Fatalf("readProps 不得通过 ../ 逃逸读取宿主机文件：%v", props)
	}

	// 2. manifestVersionInRoot 不得通过 ../ 逃逸读取宿主机 JAR
	if ver := manifestVersionInRoot(procRoot, "/../../../../host.jar"); ver != "" {
		t.Fatalf("manifestVersionInRoot 不得通过 ../ 逃逸读取宿主机 JAR：%q", ver)
	}

	// 3. 合法 procRoot 内文件可正常读取
	propsOK := s.readProps([]string{"/opt/nacos/conf/application.properties"})
	if propsOK["server.port"] != "8848" {
		t.Fatalf("合法容器内配置应正常读取：%v", propsOK)
	}

	// 4. 超过 64 KiB 的文件被 readFile 拒绝（且使用 LimitReader 不无界分配）
	bigPath := filepath.Join(procRoot, "www", "server", "panel", "data", "port.pl")
	os.MkdirAll(filepath.Dir(bigPath), 0o755)
	os.WriteFile(bigPath, bytes.Repeat([]byte("8"), maxWebReadBytes+1024), 0o644)
	if got := s.readFile("/www/server/panel/data/port.pl"); got != "" {
		t.Fatalf("超过 64 KiB 的文件应返回空：%d bytes", len(got))
	}

	// 5. readProps 条目数上限保护（不超过 maxWebPropsEntries）
	var manyProps strings.Builder
	for i := 0; i < maxWebPropsEntries+200; i++ {
		manyProps.WriteString("k")
		manyProps.WriteString(strconv.Itoa(i))
		manyProps.WriteString("=v\n")
	}
	os.WriteFile(filepath.Join(procRoot, "opt", "nacos", "conf", "huge.properties"), []byte(manyProps.String()), 0o644)
	capped := s.readProps([]string{"/opt/nacos/conf/huge.properties"})
	if len(capped) > maxWebPropsEntries {
		t.Fatalf("readProps 条目数超过上限：%d > %d", len(capped), maxWebPropsEntries)
	}
}

// buildForgedHeaderZip 构造标准 deflate ZIP（无 data descriptor），但故意将本地头与中央目录的 UncompressedSize 伪造为 forgedSize，
// 真实压缩流展开为完整 payload（典型 ZIP 炸弹绕过手法）。
func buildForgedHeaderZip(t *testing.T, name string, payload []byte, forgedSize uint32) []byte {
	t.Helper()
	var comp bytes.Buffer
	fw, err := flate.NewWriter(&comp, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	crc := crc32.ChecksumIEEE(payload)
	compBytes := comp.Bytes()

	var out bytes.Buffer
	// Local File Header (30 bytes + name)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x04034b50))
	_ = binary.Write(&out, binary.LittleEndian, uint16(20)) // version needed
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))  // flags (no data descriptor)
	_ = binary.Write(&out, binary.LittleEndian, uint16(8))  // deflate
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))  // mod time
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))  // mod date
	_ = binary.Write(&out, binary.LittleEndian, crc)
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(compBytes)))
	_ = binary.Write(&out, binary.LittleEndian, forgedSize)
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(name)))
	_ = binary.Write(&out, binary.LittleEndian, uint16(0)) // extra len
	out.WriteString(name)
	out.Write(compBytes)

	cdOffset := uint32(out.Len())
	// Central Directory Header (46 bytes + name)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x02014b50))
	_ = binary.Write(&out, binary.LittleEndian, uint16(0x0314)) // version made by: Unix 2.0
	_ = binary.Write(&out, binary.LittleEndian, uint16(20))     // version needed
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))      // flags
	_ = binary.Write(&out, binary.LittleEndian, uint16(8))      // deflate
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))      // mod time
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))      // mod date
	_ = binary.Write(&out, binary.LittleEndian, crc)
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(compBytes)))
	_ = binary.Write(&out, binary.LittleEndian, forgedSize)
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(name)))
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))            // extra len
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))            // comment len
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))            // disk start
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))            // internal attrs
	_ = binary.Write(&out, binary.LittleEndian, uint32(0o100644<<16)) // external attrs (regular file)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))            // local header offset
	out.WriteString(name)

	cdSize := uint32(out.Len()) - cdOffset
	// End of Central Directory Record (22 bytes)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x06054b50))
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))
	_ = binary.Write(&out, binary.LittleEndian, cdSize)
	_ = binary.Write(&out, binary.LittleEndian, cdOffset)
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))
	return out.Bytes()
}

// B145: swbundle 解压离线系统包必须按实际解压字节限流，阻断伪造 UncompressedSize64 的 ZIP 炸弹。
func TestB145SwBundleBlocksForgedHeaderZipBomb(t *testing.T) {
	oldLimit := maxSystemBundleBytes
	maxSystemBundleBytes = 32 << 10 // 测试使用 32 KiB 限额
	defer func() { maxSystemBundleBytes = oldLimit }()

	// 构造含合法 RPM 魔数 + 128 KiB 零字节，但头部 UncompressedSize 伪造为 16 字节的 ZIP 炸弹
	payload := append([]byte{0xed, 0xab, 0xee, 0xdb}, make([]byte, 128<<10)...)
	zipData := buildForgedHeaderZip(t, "bomb-1.0.x86_64.rpm", payload, 16)

	src := filepath.Join(t.TempDir(), "bomb.zip")
	if err := os.WriteFile(src, zipData, 0o644); err != nil {
		t.Fatal(err)
	}
	// 确认 ZIP 头已被成功伪造为 16 字节（若无 LimitReader 将绕过配额检查）
	zr, err := zip.OpenReader(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 1 || zr.File[0].UncompressedSize64 != 16 {
		zr.Close()
		t.Fatalf("ZIP 头伪造失败：size=%d", zr.File[0].UncompressedSize64)
	}
	zr.Close()

	dst := t.TempDir()
	_, err = unpackSystemBundle(src, dst, "rpm")
	if err == nil {
		t.Fatal("伪造 UncompressedSize64 的 ZIP 炸弹必须被阻断")
	}
	if ents, _ := os.ReadDir(dst); len(ents) != 0 {
		t.Fatalf("超限失败后不应残留已解压文件：%v", ents)
	}

	// 直接验证 writeEntryLimit 的 io.LimitReader 按真实字节数严格截断并清理半成品（不依赖 Go 版本）
	limitDst := filepath.Join(t.TempDir(), "over.rpm")
	var consumed int64
	counting := io.TeeReader(bytes.NewReader(payload), &byteCounter{n: &consumed})
	_, err = writeEntryLimit(limitDst, counting, 0o600, 16<<10)
	if err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("writeEntryLimit 超限时应报超限错误：%v", err)
	}
	if consumed > (16<<10)+1 {
		t.Fatalf("writeEntryLimit 必须用 io.LimitReader 在 limit+1 字节处截断，实际读取=%d", consumed)
	}
	if _, serr := os.Stat(limitDst); !os.IsNotExist(serr) {
		t.Fatalf("writeEntryLimit 失败后必须删除临时文件：%v", serr)
	}
}

type byteCounter struct{ n *int64 }

func (c *byteCounter) Write(p []byte) (int, error) {
	*c.n += int64(len(p))
	return len(p), nil
}

// B146: proto.SwCheckSpec.AllowRoot 字段支持并在 swcheck 中放行 root 运行用户。
func TestB146SwCheckAllowRoot(t *testing.T) {
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	f := newFake(t)
	dir := filepath.ToSlash(filepath.Join(f.root, "opt", "sysapp"))
	if runtime.GOOS == "windows" {
		dir = "/opt/ferry-software/sysapp"
	}

	// AllowRoot=false 拒绝 root
	r1 := exec1(t, f, "swcheck", &proto.Request{
		FerryDir: filepath.Join(f.root, "ferry"),
		SwCheck:  &proto.SwCheckSpec{Dir: dir, User: "root", AllowRoot: false},
	})
	if r1.result.RC != proto.CodeBadInput {
		t.Fatalf("AllowRoot=false 时应拒绝 root：rc=%d msg=%s", r1.result.RC, r1.result.Msg)
	}

	// AllowRoot=true 放行 root 且不报 blockedDirs
	r2 := exec1(t, f, "swcheck", &proto.Request{
		FerryDir: filepath.Join(f.root, "ferry"),
		SwCheck:  &proto.SwCheckSpec{Dir: dir, User: "root", AllowRoot: true},
	})
	if r2.result.RC != proto.CodeOK {
		t.Fatalf("AllowRoot=true 时应通过预检：rc=%d msg=%s", r2.result.RC, r2.result.Msg)
	}
	var out proto.SwCheck
	if err := json.Unmarshal(r2.result.Data, &out); err != nil || len(out.Blocked) != 0 {
		t.Fatalf("AllowRoot=true 预检结果异常：out=%+v err=%v", out, err)
	}
}

// B148: swlogs 支持安装目录内安全通配符展开（ZLMediaKit logs/*.log），选取最新普通文件且跳过符号链接。
func TestB148SwLogsGlobExpansion(t *testing.T) {
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	base := t.TempDir()
	instDir := filepath.Join(base, "opt", "zlm")
	logsDir := filepath.Join(instDir, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	older := filepath.Join(logsDir, "2026-12-27.log")
	newer := filepath.Join(logsDir, "2026-12-28.log")
	os.WriteFile(older, []byte("old-line\n"), 0o644)
	os.WriteFile(newer, []byte("new-line-1\nnew-line-2\n"), 0o644)
	t1 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	_ = os.Chtimes(older, t1, t1)
	_ = os.Chtimes(newer, t2, t2)

	// 直接验证核心辅助函数 newestGlobInDir（全平台无 POSIX 路径依赖）
	matched, err := newestGlobInDir(instDir, "logs/*.log")
	if err != nil || matched != "logs/2026-12-28.log" {
		t.Fatalf("newestGlobInDir 应匹配最新日志：matched=%q err=%v", matched, err)
	}
	if _, err := newestGlobInDir(instDir, "logs/*.missing"); err == nil {
		t.Fatal("无匹配日志时应返回错误")
	}

	// 若具备 POSIX 路径（Linux/macOS），端到端验证 swlogs 命令
	if runtime.GOOS != "windows" {
		f := newFake(t)
		ferry := filepath.Join(f.root, "ferry")
		dirSlash := filepath.ToSlash(instDir)
		in := proto.SoftwareInstance{
			Name: "zlm", Kind: "zlmediakit", Title: "ZLMediaKit",
			Dir: dirSlash, Unit: swUnit("zlm"), User: "zlm",
			Logs: []string{dirSlash + "/logs/*.log"},
		}
		os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
		b, _ := json.Marshal(in)
		os.WriteFile(filepath.Join(ferry, "software", "zlm.json"), b, 0o644)

		r := exec1(t, f, "swlogs", &proto.Request{FerryDir: ferry, Instance: "zlm", LogMain: true, Lines: 50})
		if r.result.RC != proto.CodeOK {
			t.Fatalf("swlogs 通配符应成功：rc=%d msg=%s", r.result.RC, r.result.Msg)
		}
		if r.result.Msg != dirSlash+"/logs/2026-12-28.log" {
			t.Fatalf("响应消息应为实际匹配的日志路径：%q", r.result.Msg)
		}
		var lt proto.LogText
		if err := json.Unmarshal(r.result.Data, &lt); err != nil || len(lt.Lines) != 2 || lt.Lines[1] != "new-line-2" {
			t.Fatalf("日志内容不对：%+v %v", lt, err)
		}
	}
}

// B149: validatePlan、archivePath、extractTarSafe、extractZipSafe 与 swupgrade 均拒绝负数及超大 Strip，绝不 panic。
func TestB149RejectNegativeAndExcessiveStrip(t *testing.T) {
	for _, bad := range []int{-1, -100, maxPackageStrip + 1, 999} {
		if _, err := archivePath("a/b/c", bad); err == nil {
			t.Errorf("archivePath(%d) 应返回错误而非 panic", bad)
		}
		pl := &proto.SoftwarePlan{
			Template: "demo", Title: "Demo", Name: "demo", Dir: "/opt/ferry-software/demo", User: "demo",
			Exec: "/opt/ferry-software/demo/app", ReadyMode: "process",
			Package: &proto.PlanPackage{File: "app.tar.gz", SHA256: strings.Repeat("a", 64), Format: "tar.gz", Strip: bad},
		}
		if err := validatePlan(pl); err == nil {
			t.Errorf("validatePlan(strip=%d) 应拒绝", bad)
		}
		if err := extractTarSafe(tar.NewReader(bytes.NewReader(nil)), t.TempDir(), safeExtractOptions{strip: bad}); err == nil {
			t.Errorf("extractTarSafe(strip=%d) 应拒绝", bad)
		}
		if err := extractZipSafe(filepath.Join(t.TempDir(), "nonexistent.zip"), t.TempDir(), safeExtractOptions{strip: bad}); err == nil || !strings.Contains(err.Error(), "剥离层数") {
			t.Errorf("extractZipSafe(strip=%d) 应先拒绝非法 strip：%v", bad, err)
		}
	}

	// swupgrade 拒绝负数 Strip
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()
	f := newFake(t)
	ferry := filepath.Join(f.root, "ferry")
	dir := "/opt/ferry-software/demo"
	os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
	in := proto.SoftwareInstance{Name: "demo", Kind: "demo", Dir: dir, Unit: swUnit("demo"), User: "demo"}
	b, _ := json.Marshal(in)
	os.WriteFile(filepath.Join(ferry, "software", "demo.json"), b, 0o644)
	r := exec1(t, f, "swupgrade", &proto.Request{
		FerryDir: ferry,
		Install: &proto.SoftwarePlan{
			Name: "demo", Version: "2.0",
			Package: &proto.PlanPackage{File: "demo.zip", SHA256: strings.Repeat("a", 64), Format: "zip", Strip: -1, Into: "app"},
		},
	})
	if r.result.RC != proto.CodeBadInput || !strings.Contains(r.result.Msg, "剥离层数") {
		t.Fatalf("swupgrade 应拒绝负 Strip：rc=%d msg=%s", r.result.RC, r.result.Msg)
	}
}

// B150: swrestore 与 swservice save 写 systemd 单元前必须获取 lockUnitRuntimes 防止与 removeJDK 并发竞态。
func TestB150SwRestoreAndSwServiceSaveLockRuntimes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("需要 POSIX 绝对路径")
	}
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	f := newFake(t)
	f.users = map[string]bool{"app": true}
	ferry := filepath.Join(f.root, "ferry")
	runtimes := filepath.Join(ferry, "runtimes")
	javaPath := filepath.ToSlash(filepath.Join(runtimes, "java-17", "bin", "java"))
	os.MkdirAll(filepath.Dir(javaPath), 0o755)
	os.WriteFile(javaPath, []byte("#!/bin/sh\n"), 0o755)

	dir := filepath.ToSlash(filepath.Join(f.root, "opt", "app"))
	os.MkdirAll(dir, 0o755)
	unitText := (&Agent{req: &proto.Request{FerryDir: ferry}}).swUnitText(&proto.SoftwarePlan{
		Name: "app", Title: "App", Dir: dir, User: "app",
		Exec: javaPath + " -jar " + dir + "/app.jar", Workdir: dir,
	})

	// 1. swrestore：当 runtimes/.lock 已被 removeJDK 持有时必须阻塞/报锁定错误，不得直接写单元
	kept := proto.KeptSoftware{
		SoftwareInstance: proto.SoftwareInstance{Name: "app", Kind: "app", Title: "App", Dir: dir, Unit: swUnit("app"), User: "app", ReadyMode: "process"},
		UnitText:         unitText,
	}
	os.MkdirAll(filepath.Join(ferry, "software", ".kept"), 0o755)
	kb, _ := json.Marshal(kept)
	os.WriteFile(filepath.Join(ferry, "software", ".kept", "app.json"), kb, 0o644)

	rtLock := filepath.Join(runtimes, ".lock")
	f.namedLocks = map[string]bool{rtLock: true}
	r := exec1(t, f, "swrestore", &proto.Request{FerryDir: ferry, Instance: "app"})
	if r.result.RC == proto.CodeOK || !strings.Contains(r.result.Msg, "锁定运行环境") {
		t.Fatalf("swrestore 写单元前必须获取 runtimes/.lock：rc=%d msg=%s", r.result.RC, r.result.Msg)
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, swUnit("app"))); err == nil {
		t.Fatal("未拿到 runtimes/.lock 时不得写入单元文件")
	}

	// 2. swservice save：当 runtimes/.lock 被持有时同样必须阻止写入
	ib, _ := json.Marshal(kept.SoftwareInstance)
	os.WriteFile(filepath.Join(ferry, "software", "app.json"), ib, 0o644)
	r2 := exec1(t, f, "swservice", &proto.Request{
		FerryDir: ferry, Instance: "app", Action: "save",
		SwServiceEdit: &proto.SwServiceEdit{Exec: javaPath + " -jar " + dir + "/app.jar", Workdir: dir, ReadyMode: "process"},
	})
	if r2.result.RC == proto.CodeOK || !strings.Contains(r2.result.Msg, "锁定运行环境") {
		t.Fatalf("swservice save 写单元前必须获取 runtimes/.lock：rc=%d msg=%s", r2.result.RC, r2.result.Msg)
	}
}

// B152: softwareconfig 对非 nginx 软件不再信任 systemd 服务的 /proc cmdline，也不对非 root 进程放行 root/敏感系统目录。
func TestB152SoftwareConfigTightensAllowedRoots(t *testing.T) {
	f, a, _ := configFixture(t)
	tmp := t.TempDir()
	realConf := filepath.Join(tmp, "redis.conf")
	injectedConf := filepath.Join(tmp, "injected.conf")
	os.WriteFile(realConf, []byte("port 6379\n"), 0o644)
	os.WriteFile(injectedConf, []byte("secret=1\n"), 0o644)

	// 1. 存在 systemd 单元的非 nginx 软件（如 redis.service）：仅采用 systemctl show，忽略 /proc/<pid>/cmdline 注入
	// （configArgPath 正则仅匹配 POSIX / 开头路径，在非 Windows 上验证端到端 discoverConfigs）
	if runtime.GOOS != "windows" {
		itUnit := proto.Software{Kind: "redis", Unit: "redis.service", PID: 55, Via: "systemd"}
		f.args = map[int][][]string{
			55: {{"/usr/bin/redis-server", "--config=" + injectedConf}},
		}
		f.shellOut = map[string]string{
			"systemctl show -p ExecStart -p EnvironmentFiles --no-pager 'redis.service'": "ExecStart={ path=/usr/bin/redis-server ; argv[]=/usr/bin/redis-server " + realConf + " ; ignore_errors=no ; }\n",
		}
		rep := a.discoverConfigs(itUnit, nil)
		for _, cf := range rep.Files {
			if cf.Path == injectedConf {
				t.Fatalf("有 systemd 单元时不得从 /proc/<pid>/cmdline 发现注入配置：%s", injectedConf)
			}
		}
		foundReal := false
		for _, cf := range rep.Files {
			if cf.Path == realConf {
				foundReal = true
			}
		}
		if !foundReal {
			t.Fatalf("应从 systemd ExecStart 发现真实配置 %s：%+v", realConf, rep.Files)
		}
	}

	// 2. 无 systemd 单元的独立非 root 进程（UID=1000）：不得放行 root 所有的目录或敏感系统目录
	rootOwnedDir := filepath.Join(t.TempDir(), "root-dir")
	userOwnedDir := filepath.Join(t.TempDir(), "user-dir")
	os.MkdirAll(rootOwnedDir, 0o755)
	os.MkdirAll(userOwnedDir, 0o755)
	rootFile := filepath.Join(rootOwnedDir, "daemon.json")
	userFile := filepath.Join(userOwnedDir, "redis.conf")
	os.WriteFile(rootFile, []byte("{}\n"), 0o644)
	os.WriteFile(userFile, []byte("port 6380\n"), 0o644)

	f.owners[rootOwnedDir] = Ownership{UID: 0, GID: 0, Perm: os.ModeDir | 0o755}
	f.owners[rootFile] = Ownership{UID: 0, GID: 0, Perm: 0o644}
	f.owners[userOwnedDir] = Ownership{UID: 1000, GID: 1000, Perm: os.ModeDir | 0o755}
	f.owners[userFile] = Ownership{UID: 1000, GID: 1000, Perm: 0o644}
	a.procUIDLookup = func(pid int) (int, bool) {
		if pid == 88 {
			return 1000, true
		}
		return 0, false
	}

	itProc := proto.Software{Kind: "redis", PID: 88, Via: "process"}
	// 全平台直接校验 configAllowedRoots 与 allowStandaloneProcConfigDir 策略
	if a.allowStandaloneProcConfigDir(itProc, rootOwnedDir, rootFile) {
		t.Fatalf("非 root 独立进程不得放行 root 所有目录：%s", rootOwnedDir)
	}
	if !a.allowStandaloneProcConfigDir(itProc, userOwnedDir, userFile) {
		t.Fatalf("非 root 独立进程应允许自身属主匹配的非敏感目录：%s", userOwnedDir)
	}
	rootsForRootFile := a.configAllowedRoots(itProc, nil, proto.SoftwareConfigFile{Path: rootFile, Source: "startup"})
	for _, r := range rootsForRootFile {
		if filepath.Clean(r) == filepath.Clean(rootOwnedDir) {
			t.Fatalf("configAllowedRoots 不得将 root 所有目录 %s 加入非 root 进程允许根：%v", rootOwnedDir, rootsForRootFile)
		}
	}
	if runtime.GOOS != "windows" {
		f.args[88] = [][]string{{"/usr/bin/redis-server", rootFile, userFile}}
		repProc := a.discoverConfigs(itProc, nil)
		for _, cf := range repProc.Files {
			if cf.Path == rootFile {
				t.Fatalf("非 root 独立进程不得将 root 所有目录/文件纳入允许列表：%s", rootFile)
			}
		}
		foundUser := false
		for _, cf := range repProc.Files {
			if cf.Path == userFile {
				foundUser = true
			}
		}
		if !foundUser {
			t.Fatalf("非 root 独立进程自身属主匹配的非敏感配置应允许：%s，got=%+v", userFile, repProc.Files)
		}
	}

	// 3. 敏感系统目录与文件一律拒绝
	for _, p := range []string{"/etc/docker/daemon.json", "/etc/ssh/sshd_config.d/99.conf", "/etc/ld.so.conf", "/root/prod.env", "/etc/ferry-backup.env"} {
		if !isSensitiveConfigDir(filepath.Dir(p), "redis") && !isSensitiveConfigFile(p) {
			t.Errorf("敏感路径 %s 必须被阻断", p)
		}
	}
}

// B153: 自定义目录 JDK 在 KeepDefault=false 时必须统一走 installCustomJDK，强制校验 root 目录链、登记到 .custom-jdks 并返回完整 Version。
func TestB153CustomJDKRegistersWithoutKeepDefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("自定义 JDK 路径需 POSIX 绝对路径（Linux agent 环境）")
	}
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()

	f := newFake(t)
	ferry := filepath.Join(f.root, "ferry")
	data := jdkTar(t, nil)
	sum := sha256.Sum256(data)
	prepStage := func() string {
		p := exec1(t, f, "prepare", &proto.Request{})
		var prep proto.Prepared
		json.Unmarshal(p.result.Data, &prep)
		os.WriteFile(filepath.Join(prep.Stage, "jdk.tar.gz"), data, 0o644)
		return prep.Stage
	}

	// 1. 构造其他用户可写（0777）的不安全目录：无论是否 root，KeepDefault=false 与 swcheck.JavaDir 都必须拒绝
	_ = os.MkdirAll(f.root, 0o755)
	realRoot, err := filepath.EvalSymlinks(f.root)
	if err != nil {
		realRoot = f.root
	}
	writableBase := filepath.Join(realRoot, "writable-parent")
	os.MkdirAll(writableBase, 0o755)
	_ = os.Chmod(writableBase, 0o777)
	unsafeDir := filepath.ToSlash(filepath.Join(writableBase, "jdks"))

	rBad := exec1(t, f, "runtime", &proto.Request{
		Stage: prepStage(), FerryDir: ferry,
		Runtime: &proto.RuntimeSpec{
			ID: "jdk-17.0.13_11-x64", Java: 17, Version: "17.0.13+11",
			Dir: unsafeDir, KeepDefault: false,
			File: "jdk.tar.gz", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
		},
	})
	if rBad.result.RC != proto.CodeBadInput || !strings.Contains(rBad.result.Msg, "root 所有") {
		t.Fatalf("不安全目录下 KeepDefault=false 必须被 checkJDKParents 拒绝：rc=%d msg=%s", rBad.result.RC, rBad.result.Msg)
	}
	rcBad := exec1(t, f, "swcheck", &proto.Request{
		FerryDir: ferry, SwCheck: &proto.SwCheckSpec{JavaDir: unsafeDir, Java: 17},
	})
	if rcBad.result.RC != proto.CodeBadInput || !strings.Contains(rcBad.result.Msg, "root 所有") {
		t.Fatalf("swcheck.JavaDir 也必须拒绝不安全目录：rc=%d msg=%s", rcBad.result.RC, rcBad.result.Msg)
	}

	// 2. 在 root 独占（0755 root:root、无软链）目录下，KeepDefault=false 应安装成功、返回完整 Version 并登记到 .custom-jdks
	if os.Geteuid() != 0 {
		return
	}
	// 确保祖先链权限收敛为 0755（兼容 TMPDIR=/symlink_tmp 解析后的真实目录）
	safeBase := filepath.Join(realRoot, "safe-jdks")
	os.MkdirAll(safeBase, 0o755)
	if checkJDKParents(safeBase) != nil {
		t.Skipf("当前测试临时目录祖先链非 root 独占不可写：%s", safeBase)
	}
	customDir := filepath.ToSlash(safeBase)
	r := exec1(t, f, "runtime", &proto.Request{
		Stage: prepStage(), FerryDir: ferry,
		Runtime: &proto.RuntimeSpec{
			ID: "jdk-17.0.13_11-x64", Java: 17, Version: "17.0.13+11",
			Dir: customDir, KeepDefault: false,
			File: "jdk.tar.gz", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
		},
	})
	if r.result.RC != proto.CodeOK {
		t.Fatalf("root 目录下自定义 JDK 应安装成功：rc=%d msg=%s", r.result.RC, r.result.Msg)
	}
	var rt proto.Runtime
	if err := json.Unmarshal(r.result.Data, &rt); err != nil || rt.Version != "17.0.13+11" {
		t.Fatalf("必须返回完整 Version：%+v %v", rt, err)
	}
	home := filepath.Join(customDir, "jdk-17.0.13_11-x64")
	reg := filepath.Join(ferry, "runtimes", ".custom-jdks", jdkLocationKey(home))
	if !sameFile(reg, []byte(home)) {
		t.Fatalf("KeepDefault=false 自定义 JDK 必须登记到 .custom-jdks：%s", reg)
	}
}

// B156: swservice save 对未启用 logrotate 的软件（如 Nacos/Sentinel/ZLMediaKit）不得无条件生成 copytruncate 配置。
func TestB156SwServiceSaveDoesNotCreateUnwantedLogrotate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("需要 POSIX 绝对路径")
	}
	oldSysDirs := systemDirs
	systemDirs = nil
	defer func() { systemDirs = oldSysDirs }()
	oldLR := logrotateDir
	logrotateDir = t.TempDir()
	defer func() { logrotateDir = oldLR }()

	f := newFake(t)
	ferry := filepath.Join(f.root, "ferry")
	dir := filepath.ToSlash(filepath.Join(f.root, "opt", "nacos"))
	os.MkdirAll(dir, 0o755)
	bin := dir + "/run.sh"
	os.WriteFile(bin, []byte("#!/bin/sh\necho ok\n"), 0o755)
	logFile := dir + "/logs/nacos.log"

	// 1. 原实例 Logrotate == ""（自带日志轮转）：保存后不得创建 logrotate 文件
	in := proto.SoftwareInstance{Name: "nacos", Kind: "nacos", Title: "Nacos", Dir: dir, Unit: swUnit("nacos"), User: "nacos", ReadyMode: "process", Logs: []string{logFile}}
	os.MkdirAll(filepath.Join(ferry, "software"), 0o755)
	b, _ := json.Marshal(in)
	os.WriteFile(filepath.Join(ferry, "software", "nacos.json"), b, 0o644)
	os.WriteFile(filepath.Join(f.unitDir, swUnit("nacos")), []byte((&Agent{req: &proto.Request{FerryDir: ferry}}).swUnitText(&proto.SoftwarePlan{Name: "nacos", Dir: dir, User: "nacos", Exec: bin})), 0o644)

	r := exec1(t, f, "swservice", &proto.Request{
		FerryDir: ferry, Instance: "nacos", Action: "save",
		SwServiceEdit: &proto.SwServiceEdit{Exec: bin, Workdir: dir, ReadyMode: "process", Logs: []string{logFile}},
	})
	if r.result.RC != proto.CodeOK {
		t.Fatalf("swservice save 失败：%s", r.result.Msg)
	}
	if _, err := os.Stat(swLogrotateFile("nacos")); err == nil {
		t.Fatal("原实例未开启 logrotate 时，swservice save 不得自动创建 copytruncate 配置")
	}

	// 2. 原实例已启用 Logrotate != ""：保存后应正常更新 logrotate 文件
	in.Logrotate = swLogrotateFile("nacos")
	b2, _ := json.Marshal(in)
	os.WriteFile(filepath.Join(ferry, "software", "nacos.json"), b2, 0o644)
	r2 := exec1(t, f, "swservice", &proto.Request{
		FerryDir: ferry, Instance: "nacos", Action: "save",
		SwServiceEdit: &proto.SwServiceEdit{Exec: bin, Workdir: dir, ReadyMode: "process", Logs: []string{logFile}},
	})
	if r2.result.RC != proto.CodeOK {
		t.Fatalf("swservice save 失败：%s", r2.result.Msg)
	}
	if _, err := os.Stat(swLogrotateFile("nacos")); err != nil {
		t.Fatalf("原实例已启用 logrotate 时应更新配置：%v", err)
	}
}

// B157: KeepDefault=true 安装共享 JDK 时必须检测并修复悬空的 java-N 软链，同时保留有效的共享链接。
func TestB157KeepDefaultRepairsDanglingJavaSymlink(t *testing.T) {
	f := newFake(t)
	ferry := filepath.Join(f.root, "ferry")
	rtDir := filepath.Join(ferry, "runtimes")
	os.MkdirAll(rtDir, 0o755)
	link := filepath.Join(rtDir, "java-17")

	// 1. 构造悬空软链：java-17 -> jdk-17.0.9_9-x64（目标目录不存在）
	f.links[link] = "jdk-17.0.9_9-x64"
	data := jdkTar(t, nil)
	p := exec1(t, f, "prepare", &proto.Request{})
	var prep proto.Prepared
	json.Unmarshal(p.result.Data, &prep)
	os.WriteFile(filepath.Join(prep.Stage, "jdk.tar.gz"), data, 0o644)
	sum := sha256.Sum256(data)

	r := exec1(t, f, "runtime", &proto.Request{
		Stage: prep.Stage, FerryDir: ferry,
		Runtime: &proto.RuntimeSpec{
			ID: "jdk-17.0.13_11-x64", Java: 17, Version: "17.0.13+11", KeepDefault: true,
			File: "jdk.tar.gz", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
		},
	})
	if r.result.RC != proto.CodeOK {
		t.Fatalf("安装失败：%s", r.result.Msg)
	}
	if f.links[link] != "jdk-17.0.13_11-x64" {
		t.Fatalf("悬空 java-17 链接应被自动修复为 jdk-17.0.13_11-x64，实际=%q", f.links[link])
	}

	// 2. 当 java-17 指向有效 JDK（含 bin/java）时，KeepDefault=true 安装更新补丁不应篡改现有共享链接
	p2 := exec1(t, f, "prepare", &proto.Request{})
	var prep2 proto.Prepared
	json.Unmarshal(p2.result.Data, &prep2)
	os.WriteFile(filepath.Join(prep2.Stage, "jdk.tar.gz"), data, 0o644)
	r2 := exec1(t, f, "runtime", &proto.Request{
		Stage: prep2.Stage, FerryDir: ferry,
		Runtime: &proto.RuntimeSpec{
			ID: "jdk-17.0.14_7-x64", Java: 17, Version: "17.0.14+7", KeepDefault: true,
			File: "jdk.tar.gz", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
		},
	})
	if r2.result.RC != proto.CodeOK {
		t.Fatalf("二次安装失败：%s", r2.result.Msg)
	}
	if f.links[link] != "jdk-17.0.13_11-x64" {
		t.Fatalf("有效的共享链接在 KeepDefault=true 下不应被改动，实际=%q", f.links[link])
	}
}

// B158: repoprobe 仅扫描 .list/.sources（跳过 .save/.distUpgrade/.bak/*~ 备份文件）并处理 URIs 之后的 Enabled: no。
func TestB158RepoProbeAptBackupFilesAndTrailingEnabledNo(t *testing.T) {
	// 1. isAptSourceFile 过滤规则
	for _, good := range []string{"ubuntu.sources", "docker.list"} {
		if !isAptSourceFile(good) {
			t.Errorf("%q 应被识别为有效 APT 源文件", good)
		}
	}
	for _, bad := range []string{"ubuntu.sources.save", "docker.list.distUpgrade", "old.list.bak", "foo.list~", "old.sources.disabled", ".hidden.list", "README"} {
		if isAptSourceFile(bad) {
			t.Errorf("%q 属于备份/无效文件，应当跳过", bad)
		}
	}

	// 2. DEB822 段落中 Enabled: no 写在 URIs: 之后（以及多行折叠 URIs）
	deb822 := `Types: deb
URIs: https://dead-after.example/ubuntu
Suites: noble
Components: main
Enabled: no

Types: deb
URIs:
 https://alive-fold-1.example/ubuntu
 https://alive-fold-2.example/ubuntu
Suites: noble
Components: main

Types: deb
URIs:
 https://dead-fold.example/ubuntu
Enabled: false
`
	got := aptSourceURLs(deb822)
	want := []string{"https://alive-fold-1.example/ubuntu", "https://alive-fold-2.example/ubuntu"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("aptSourceURLs 结果不对：got=%v want=%v", got, want)
	}

	// 3. 端到端 repoprobe：sources.list.d 中包含备份文件，只探测有效 .sources/.list 中的启用地址
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	sourcesDir := t.TempDir()
	os.WriteFile(filepath.Join(sourcesDir, "active.sources"), []byte("Types: deb\nURIs: "+srv.URL+"/ubuntu\nEnabled: yes\n\nTypes: deb\nURIs: http://disabled.invalid/ubuntu\nEnabled: no\n"), 0o644)
	os.WriteFile(filepath.Join(sourcesDir, "old.list.save"), []byte("deb http://backup-save.invalid/ubuntu jammy main\n"), 0o644)
	os.WriteFile(filepath.Join(sourcesDir, "old.list.distUpgrade"), []byte("deb http://backup-dist.invalid/ubuntu jammy main\n"), 0o644)
	os.WriteFile(filepath.Join(sourcesDir, "old.sources~"), []byte("Types: deb\nURIs: http://backup-tilde.invalid/ubuntu\n"), 0o644)

	oldApt := aptSources
	aptSources = []string{sourcesDir}
	defer func() { aptSources = oldApt }()

	f := newFake(t)
	f.shellFail["command -v dnf"] = true
	f.shellFail["command -v yum"] = true
	r := exec1(t, f, "repoprobe", &proto.Request{})
	if r.result.RC != proto.CodeOK {
		t.Fatalf("repoprobe 失败：%s", r.result.Msg)
	}
	var rep proto.RepoProbe
	if err := json.Unmarshal(r.result.Data, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Hosts) != 1 || rep.Hosts[0].Host != u.Hostname() || !rep.Hosts[0].OK {
		t.Fatalf("应仅探测有效启用源 %s，忽略备份与 Enabled: no 段落：%+v", u.Hostname(), rep.Hosts)
	}
}
