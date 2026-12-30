package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// python、node、dotnet：上传的是目录，解压进版本目录；依赖在服务器上装（python 的 venv、node 的 node_modules），
// 放在 apps/<app>/deps/<种类>-<依赖文件的哈希>/，版本目录里的 .venv、node_modules 链接过去：依赖文件没变的部署直接复用。

const (
	dirDeps = "deps"
	// servicePath systemd 给服务的 PATH（ExecStart 里的 node、python3 在这里找）
	servicePath   = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	depsTimeout   = 30 * time.Minute
	depsMaxLines  = 80
	depsReadyMark = ".ferry-ok"
)

func (a *Agent) depsDir(app string) string { return filepath.Join(a.appDir(app), dirDeps) }

// placeDirApp 解压上传的目录，标上可执行，装依赖。
func (a *Agent) placeDirApp(s *proto.AppSpec, src, release string, gid int) error {
	if err := extractTarGz(src, release); err != nil {
		return fmt.Errorf("解压失败：%v", err)
	}
	if s.Deps != nil {
		if err := a.installDeps(s, release, gid); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(release)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, x := range s.Executables {
		rel := path.Clean(strings.TrimPrefix(filepath.ToSlash(x), "./"))
		if !runtimeArchivePath(rel) {
			return fmt.Errorf("可执行文件不在版本目录里：%s", x)
		}
		st, err := root.Lstat(rel)
		if err != nil {
			return fmt.Errorf("上传的目录里没有启动程序 %s", x)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("启动程序不是普通文件（拒绝符号链接）：%s", x)
		}
		if err := root.Chmod(rel, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// installDeps 装依赖（或复用上次装好的），把版本目录里的 .venv / node_modules 链接过去。
// 应用配置了非 root 运行用户时，以降权后的 runAs 身份执行 pip / npm / pnpm / yarn，避免第三方包生命周期脚本具备 root 权限。
func (a *Agent) installDeps(s *proto.AppSpec, release string, gid int) error {
	d := s.Deps
	var key []byte
	var link, cmd, label string
	env := setEnvVar(os.Environ(), "PATH", servicePath)
	env = setEnvVar(env, "HOME", "/root")
	nodePath := servicePath
	if d.Node != "" {
		nodePath = filepath.Dir(d.Node) + ":" + servicePath
		env = setEnvVar(env, "PATH", nodePath)
	}
	switch d.Kind {
	case proto.TypePython:
		req, err := os.ReadFile(filepath.Join(release, "requirements.txt"))
		hasRequirements := err == nil
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err != nil && d.Python == "" {
			a.info(proto.EvInfo, s.Name, "没有 requirements.txt：不装依赖")
			return nil
		}
		if exists(filepath.Join(release, ".venv")) {
			return nil
		}
		py := d.Python
		if py == "" {
			py = "python3"
		}
		ver, err := a.probeRuntimeShell(s, servicePath, shellQuote(py)+" -c 'import sys; print(sys.version)'", []string{py}, 30*time.Second)
		if err != nil {
			return fmt.Errorf("服务器上没有 %s（建 venv 用）：装上 Python 3，或在 deps.python 里写用哪个", py)
		}
		key = append(append(req, '\n'), []byte(py+"\n"+ver+d.Registry)...)
		link, label = ".venv", "Python 依赖"
		pip := "{venv}/bin/pip install --disable-pip-version-check --no-input"
		if d.Registry != "" {
			pip += " --index-url " + shellQuote(d.Registry)
		}
		cmd = shellQuote(py) + " -m venv {venv}"
		if hasRequirements {
			cmd += " && " + pip + " -r requirements.txt"
		}
	case proto.TypeNode:
		pj, err := os.ReadFile(filepath.Join(release, "package.json"))
		if err != nil || exists(filepath.Join(release, "node_modules")) {
			return nil // 依赖已经在上传的目录里（如 Next.js standalone）
		}
		var pkg map[string]json.RawMessage
		if json.Unmarshal(pj, &pkg) != nil {
			return fmt.Errorf("package.json 不是有效的 JSON")
		}
		if deps := strings.TrimSpace(string(pkg["dependencies"])); deps == "" || deps == "{}" || deps == "null" {
			return nil
		}
		for _, k := range []string{"dependencies", "optionalDependencies", "overrides", "resolutions", "pnpm"} {
			key = append(append(key, k...), pkg[k]...)
		}
		mgr := "npm install --no-audit --no-fund --no-package-lock"
		for _, l := range []struct{ file, cmd string }{
			{"package-lock.json", "npm ci --no-audit --no-fund"},
			{"npm-shrinkwrap.json", "npm ci --no-audit --no-fund"},
			{"pnpm-lock.yaml", "pnpm install --frozen-lockfile --prod"},
			{"yarn.lock", "yarn install --frozen-lockfile --production --non-interactive"},
		} {
			if b, err := os.ReadFile(filepath.Join(release, l.file)); err == nil {
				key, mgr = append(key, b...), l.cmd
				break
			}
		}
		tool := strings.Fields(mgr)[0]
		nodeBin := or(d.Node, "node")
		ver, err := a.probeRuntimeShell(s, nodePath, shellQuote(nodeBin)+" -v && "+shellQuote(tool)+" -v", []string{nodeBin, tool}, 30*time.Second)
		if err != nil {
			return fmt.Errorf("服务器上没有 node 或 %s（装依赖用）：装上 Node.js（%s）", tool, strings.TrimSpace(ver))
		}
		key = append(key, []byte(d.Node+ver+d.Registry)...)
		link, label, cmd = "node_modules", "Node 依赖", mgr
		env = setEnvVar(env, "NODE_ENV", "production")
		env = setEnvVar(env, "npm_config_update_notifier", "false")
		if d.Registry != "" {
			env = setEnvVar(env, "npm_config_registry", d.Registry)
		}
	default:
		return nil
	}
	sum := sha256.Sum256(key)
	dir := filepath.Join(a.depsDir(s.Name), d.Kind+"-"+hex.EncodeToString(sum[:8]))
	target := dir // 链接指向的
	if d.Kind == proto.TypeNode {
		target = filepath.Join(dir, "node_modules")
	}
	if !exists(filepath.Join(dir, depsReadyMark)) {
		os.RemoveAll(dir)
		depsDone := false
		defer func() {
			if !depsDone {
				_ = os.RemoveAll(dir)
			}
		}()
		nodeHardened := false
		if err := os.MkdirAll(a.depsDir(s.Name), 0o750); err != nil {
			return err
		}
		if err := a.Sys.Lchown(a.depsDir(s.Name), 0, gid); err != nil {
			return err
		}
		var runUID, runGID int
		var runGroups []int
		if s.User != "" && s.User != "root" {
			uid, ugid, err := a.Sys.LookupUser(s.User)
			if err != nil {
				return err
			}
			_, groups, err := a.Sys.UserGroups(s.User)
			if err != nil {
				groups = []int{ugid}
			}
			runUID, runGID, runGroups = uid, ugid, groups
			tmpHome, err := os.MkdirTemp(a.depsDir(s.Name), ".home-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tmpHome)
			_ = os.Chmod(tmpHome, 0o700)
			if err := a.Sys.Lchown(tmpHome, runUID, runGID); err != nil {
				return err
			}
			env = setEnvVar(env, "HOME", tmpHome)
			env = setEnvVar(env, "USER", s.User)
			env = setEnvVar(env, "LOGNAME", s.User)
			env = setEnvVar(env, "XDG_CACHE_HOME", filepath.Join(tmpHome, ".cache"))
			env = setEnvVar(env, "PIP_CACHE_DIR", filepath.Join(tmpHome, ".pip"))
			env = setEnvVar(env, "npm_config_cache", filepath.Join(tmpHome, ".npm"))
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return err
			}
			if err := a.Sys.Lchown(dir, runUID, runGID); err != nil {
				return err
			}
			if d.Kind == proto.TypeNode {
				// npm/pnpm/yarn 需要在版本目录内写入 node_modules，装完立即递归改回 root:<gid> 只读权限
				if err := a.Sys.Lchown(release, runUID, runGID); err != nil {
					return err
				}
				defer func() {
					if !nodeHardened {
						_ = hardenReadOnlyTree(a.Sys, release, 0, gid)
					}
				}()
			} else {
				// 让 runAs 用户可进入版本目录读取 requirements.txt
				_ = a.Sys.Lchown(release, 0, gid)
			}
		} else if d.Kind == proto.TypePython {
			env = setEnvVar(env, "PIP_ROOT_USER_ACTION", "ignore")
		}
		if runUID != 0 {
			a.info(proto.EvInfo, s.Name, "依赖有变化，以 %s 身份在服务器上装%s…", s.User, label)
		} else {
			a.info(proto.EvInfo, s.Name, "依赖有变化，在服务器上装%s…", label)
		}
		run := strings.ReplaceAll(cmd, "{venv}", shellQuote(dir))
		var tail []string
		n := 0
		start := a.Sys.Now()
		err := a.Sys.RunHook(HookExec{
			Cmd:     run,
			Dir:     release,
			UID:     runUID,
			GID:     runGID,
			Groups:  runGroups,
			Env:     env,
			Timeout: depsTimeout,
		}, func(l string) {
			if n++; n <= depsMaxLines {
				a.info(proto.EvInfo, s.Name, "  %s", l)
			}
			if tail = append(tail, l); len(tail) > 15 {
				tail = tail[1:]
			}
		})
		if err != nil {
			os.RemoveAll(dir)
			os.RemoveAll(filepath.Join(release, "node_modules"))
			msg := fmt.Sprintf("装%s失败（%v）", label, err)
			if n > depsMaxLines {
				msg += "：\n" + strings.Join(tail, "\n")
			}
			return fmt.Errorf("%s。看看 registry（镜像源）能不能连上，或在 deps.registry 里换一个", msg)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if d.Kind == proto.TypeNode {
			if err := os.Rename(filepath.Join(release, "node_modules"), target); err != nil {
				return err
			}
			if runUID != 0 {
				if err := hardenReadOnlyTree(a.Sys, release, 0, gid); err != nil {
					return err
				}
				nodeHardened = true
			}
		}
		if runUID != 0 {
			// 先把依赖目录彻底改为 root:<gid> 只读布局并剥离组/其他写权限，再写 .ferry-ok 标记，防止失败时缓存未加固目录
			if err := os.Chmod(dir, 0o755); err != nil {
				return err
			}
			if err := hardenReadOnlyTree(a.Sys, dir, 0, gid); err != nil {
				return err
			}
		}
		dirRoot, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		markFile, err := dirRoot.OpenFile(depsReadyMark, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		dirRoot.Close()
		if err != nil {
			return fmt.Errorf("写入依赖就绪标记失败：%w", err)
		}
		if err := markFile.Close(); err != nil {
			return err
		}
		if runUID != 0 {
			if err := a.Sys.Lchown(filepath.Join(dir, depsReadyMark), 0, gid); err != nil {
				return err
			}
		}
		depsDone = true
		a.info(proto.EvInfo, s.Name, "已装好%s（%.0f 秒）", label, a.Sys.Now().Sub(start).Seconds())
	} else {
		a.info(proto.EvInfo, s.Name, "%s没有变化：用上次装好的", label)
	}
	if err := os.Symlink(target, filepath.Join(release, link)); err != nil {
		return err
	}
	return nil
}

// hardenReadOnlyTree 递归把 root 下所有条目（不跟随符号链接）属主改为 uid:gid，
// 并在 Lchown 后重新 Lstat 剥离组/其他用户的写权限位（0o022），消除 WalkDir 预缓存 FileInfo 竞态。
func hardenReadOnlyTree(sys System, root string, uid, gid int) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := sys.Lchown(p, uid, gid); err != nil {
			return err
		}
		info, lerr := os.Lstat(p)
		if lerr != nil {
			return lerr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		perm := info.Mode().Perm()
		if stripped := perm &^ 0o022; stripped != perm {
			if cerr := os.Chmod(p, stripped); cerr != nil {
				return cerr
			}
		}
		return nil
	})
}

// chownTree 递归把 root 下所有条目（不跟随符号链接）属主改为 uid:gid。
func chownTree(sys System, root string, uid, gid int) error {
	return filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return sys.Lchown(p, uid, gid)
	})
}

// pruneDeps 去掉没有版本在用的依赖目录。
func (a *Agent) pruneDeps(app string) {
	ents, err := os.ReadDir(a.depsDir(app))
	if err != nil {
		return
	}
	used := map[string]bool{}
	for _, id := range a.listReleases(app) {
		for _, l := range []string{".venv", "node_modules"} {
			if t, err := os.Readlink(filepath.Join(a.releaseDir(app, id), l)); err == nil {
				used[filepath.Clean(t)] = true
				used[filepath.Dir(filepath.Clean(t))] = true
			}
		}
	}
	for _, e := range ents {
		p := filepath.Join(a.depsDir(app), e.Name())
		if !used[p] {
			os.RemoveAll(p)
		}
	}
}

// execCommand 单元文件 ExecStart 里用 /usr/bin/env 找的命令（node、python3、dotnet）；绝对路径的为空。
func execCommand(unitText string) string {
	for _, l := range strings.Split(unitText, "\n") {
		if v, ok := strings.CutPrefix(l, "ExecStart=/usr/bin/env "); ok {
			if f := strings.Fields(v); len(f) > 0 {
				return strings.Trim(f[0], `"`)
			}
		}
	}
	return ""
}

var (
	probeRuntimeBinsRootOwned = func(sys System, pathEnv string, checkBins []string) bool {
		return isRealSystem(sys) && allRuntimeBinsRootOwned(pathEnv, checkBins)
	}
	safeRuntimePathDirCheck = isSafeRootOwnedPathDir
)

// probeRuntimeShell 安全探测 python/node/npm 等运行环境版本或 venv 能力：
// 绝不以 root 身份执行非 root 所有或位于用户可写目录中的二进制（如 ~/.pyenv、~/.nvm、~/.local/share/fnm），
// 优先降权为应用运行用户 s.User 执行；若运行用户尚不存在，仅在所有待执行程序均通过 root 属主路径链校验时直接执行，否则降权为 nobody。
func (a *Agent) probeRuntimeShell(s *proto.AppSpec, pathEnv, subCmd string, checkBins []string, timeout time.Duration) (string, error) {
	inner := "env -i PATH=" + shellQuote(pathEnv) + " HOME=/nonexistent LANG=C.UTF-8 /bin/sh -c " + shellQuote(subCmd)
	if s != nil && s.User != "" && s.User != "root" && reUserName.MatchString(s.User) {
		if _, _, err := a.Sys.LookupUser(s.User); err == nil {
			return a.Sys.Shell("runuser -u "+shellQuote(s.User)+" -- "+inner, timeout)
		}
	}
	if probeRuntimeBinsRootOwned(a.Sys, pathEnv, checkBins) {
		safePath := safeRootOwnedPath(pathEnv)
		safeInner := "env -i PATH=" + shellQuote(safePath) + " HOME=/nonexistent LANG=C.UTF-8 /bin/sh -c " + shellQuote(subCmd)
		return a.Sys.Shell(safeInner, timeout)
	}
	return a.Sys.Shell("runuser -u nobody -- "+inner, timeout)
}

// safeRootOwnedPath 仅保留 pathEnv 中通过 root 属主路径链校验的绝对目录（保留原有顺序与自定义目录优先级，如 /opt/node-v20/bin），
// 过滤掉任何用户可写、非 root 所有或相对路径条目；若过滤后为空则回退到 servicePath。
func safeRootOwnedPath(pathEnv string) string {
	seen := map[string]bool{}
	var kept []string
	for _, raw := range strings.Split(pathEnv, ":") {
		if raw == "" {
			continue
		}
		dir := path.Clean(raw)
		if !path.IsAbs(dir) || seen[dir] {
			continue
		}
		if !safeRuntimePathDirCheck(dir) {
			continue
		}
		seen[dir] = true
		kept = append(kept, dir)
	}
	if len(kept) == 0 {
		return servicePath
	}
	return strings.Join(kept, ":")
}

func isSafeRootOwnedPathDir(dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	if err := checkRootOwnedChain(dir); err != nil {
		return false
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	if err := checkRootOwnedRealChain(realDir); err != nil {
		return false
	}
	fi, err := os.Lstat(realDir)
	return err == nil && fi.IsDir()
}

func allRuntimeBinsRootOwned(pathEnv string, bins []string) bool {
	if len(bins) == 0 {
		return false
	}
	for _, bin := range bins {
		if bin == "" {
			return false
		}
		target := bin
		if !filepath.IsAbs(target) {
			found := ""
			for _, dir := range strings.Split(pathEnv, ":") {
				if dir == "" {
					continue
				}
				cand := filepath.Join(dir, target)
				if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
					found = cand
					break
				}
			}
			if found == "" {
				return false
			}
			target = found
		}
		if _, err := resolveRootOwnedExec(target); err != nil {
			return false
		}
	}
	return true
}

// checkDirRuntimes 预检：python、node、dotnet 启动、装依赖要用的命令服务器上有没有。
func (a *Agent) checkDirRuntimes(p *proto.Preflight) {
	has := func(c string) bool {
		_, err := a.Sys.Shell("PATH="+servicePath+" command -v "+shellQuote(c), 10*time.Second)
		return err == nil
	}
	hint := map[string]string{"node": "Node.js", "npm": "Node.js（带 npm）", "python3": "Python 3", "dotnet": ".NET 运行时（或用自带运行时的方式发布：dotnet publish --self-contained）"}
	for i := range a.req.Apps {
		s := &a.req.Apps[i]
		if !proto.DirService(s.Type) {
			continue
		}
		if c := execCommand(s.UnitText); c != "" && !has(c) {
			p.Problems = append(p.Problems, fmt.Sprintf("%s 用 %s 启动，服务器上没有（systemd 的 PATH 里找不到）：装上 %s，或在 service.exec 里写完整路径", s.Name, c, or(hint[c], c)))
		}
		if s.Deps == nil {
			continue
		}
		switch s.Deps.Kind {
		case proto.TypePython:
			py := or(s.Deps.Python, "python3")
			if _, err := a.probeRuntimeShell(s, servicePath, shellQuote(py)+" -c 'import venv, ensurepip'", []string{py}, 20*time.Second); err != nil {
				p.Problems = append(p.Problems, fmt.Sprintf("%s 要在服务器上建 venv 装依赖，但 %s 不能用（没装 Python 3，或 Debian / Ubuntu 上缺 python3-venv）", s.Name, py))
			}
		case proto.TypeNode:
			npm := "npm"
			if s.Deps.Node != "" {
				npm = filepath.Join(filepath.Dir(s.Deps.Node), "npm")
			}
			if !has(npm) {
				p.Warnings = append(p.Warnings, fmt.Sprintf("%s 要在服务器上装依赖，服务器上没有 npm（用 yarn、pnpm 的话装上它们）", s.Name))
			}
		}
	}
}
