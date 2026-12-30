package appdir

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// LegacyDir 旧版本的数据目录 ~/.ferry。
func LegacyDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".ferry")
}

// MigrateLegacy 首次使用新数据目录时，把旧 ~/.ferry 里的主机公钥记录合并过来（只做一次）。
// 旧目录里的私钥不搬：ferry.yaml 里的 identityFile 可能正指向它们，复制一份只会多一份私钥。
func MigrateLegacy() (string, error) {
	marker := Path(".migrated-v1")
	if _, err := os.Stat(marker); err == nil {
		return "", nil
	}
	defer os.WriteFile(marker, nil, 0o600)
	old := LegacyDir()
	if old == "" || samePath(old, Dir()) {
		return "", nil
	}
	n, err := mergeLines(filepath.Join(old, "known_hosts"), KnownHosts())
	if err != nil || n == 0 {
		return "", err
	}
	return fmt.Sprintf("已从 %s 合并 %d 条主机公钥记录", old, n), nil
}

// MigrateUserDir 默认位置改成安装目录后：把旧版本放在用户目录（%APPDATA%\Ferry 等）的全部数据搬过来，只做一次。
// 安装目录下已经有设置文件时不搬（两边都有数据，让用户自己决定）。
// 返回给人看的说明，以及真的搬了时的原目录（调用方据此更新指向旧位置的私钥路径）。
func MigrateUserDir() (msg, from string, err error) {
	cur := Current()
	if cur.Mode != ModeInstall {
		return "", "", nil
	}
	old := UserDir()
	if samePath(old, cur.Dir) {
		return "", "", nil
	}
	if !hasData(old) {
		removeBookkeeping(old) // 只剩记录文件（如开发版运行时留下的）：清掉，免得以后误以为有旧数据
		return "", "", nil
	}
	// 同一时刻可能有几个请求（桌面版启动时）：只让一个去搬，其余的等它搬完
	var unlock func()
	for i := 0; ; i++ {
		if unlock, err = lockFile(filepath.Join(cur.Dir, ".migrate.lock")); err == nil {
			break
		}
		if i >= 300 {
			return "", "", nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer unlock()
	if !hasData(old) { // 别的进程已经搬完
		return "", "", nil
	}
	if _, err := os.Stat(filepath.Join(cur.Dir, "settings.json")); err == nil {
		return fmt.Sprintf("%s 里还有旧版本的数据，安装目录下也已经有数据，没有自动合并；需要的话手动把它们搬到 %s", old, cur.Dir), "", nil
	}
	if err := Move(old, cur.Dir); err != nil {
		return "", "", fmt.Errorf("把数据从 %s 搬到安装目录失败：%w", old, err)
	}
	os.Remove(filepath.Join(old, "location.json"))
	os.Remove(old) // 空了就删掉
	return fmt.Sprintf("已把数据从 %s 搬到安装目录 %s", old, cur.Dir), old, nil
}

// bookkeeping 数据目录里的记录文件（不是用户数据）。
var bookkeeping = map[string]bool{"location.json": true, ".migrated-v1": true, ".migrate.lock": true}

// hasData 目录里有记录文件以外的东西（空目录不算）。
func hasData(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if bookkeeping[e.Name()] {
			continue
		}
		if e.IsDir() {
			if sub, err := os.ReadDir(filepath.Join(dir, e.Name())); err == nil && len(sub) == 0 {
				continue
			}
		}
		return true
	}
	return false
}

// removeBookkeeping 没有数据的旧目录：删掉其中的记录文件与空目录，目录空了就删掉它。
// location.json 不删（它指向用户自己选的数据目录）。
func removeBookkeeping(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		switch {
		case e.Name() == "location.json":
		case bookkeeping[e.Name()]:
			os.Remove(filepath.Join(dir, e.Name()))
		case e.IsDir():
			os.Remove(filepath.Join(dir, e.Name())) // 只删得掉空目录
		}
	}
	os.Remove(dir)
}

// lockFile 独占地创建锁文件（进程异常退出留下的超过 10 分钟的旧锁会被清掉）。
func lockFile(p string) (func(), error) {
	if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > 10*time.Minute {
		os.Remove(p)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	return func() { os.Remove(p) }, nil
}

// MigrateProject 把旧版本写在配置文件旁边 .ferry/ 里的构建日志与本机部署历史搬到项目目录，
// 搬完且旧目录里没有别的东西时删除它。
func MigrateProject(project, configPath string) (string, error) {
	old := filepath.Join(filepath.Dir(abs(configPath)), ".ferry")
	st, err := os.Stat(old)
	if err != nil || !st.IsDir() {
		return "", nil
	}
	dst := ProjectDir(project, configPath)
	moved := 0
	if logs, err := os.ReadDir(filepath.Join(old, "logs")); err == nil {
		os.MkdirAll(filepath.Join(dst, "logs"), 0o700)
		for _, e := range logs {
			if e.IsDir() {
				continue
			}
			from := filepath.Join(old, "logs", e.Name())
			to := filepath.Join(dst, "logs", e.Name())
			if _, err := os.Stat(to); err == nil {
				os.Remove(from)
				continue
			}
			if err := moveFile(from, to); err != nil {
				return "", err
			}
			moved++
		}
		os.Remove(filepath.Join(old, "logs"))
	}
	hist := filepath.Join(old, "history.jsonl")
	if _, err := os.Stat(hist); err == nil {
		if err := appendFile(hist, filepath.Join(dst, "history.jsonl")); err != nil {
			return "", err
		}
		os.Remove(hist)
		moved++
	}
	os.Remove(old) // 只有空目录才会删掉
	if moved == 0 {
		return "", nil
	}
	return fmt.Sprintf("已把 %s 里的构建日志与部署历史搬到 %s", old, dst), nil
}

// MoveProject 配置文件从 fromConfig 移到 toConfig 后，把项目目录（本机设置、本机部署历史、构建日志）跟着改名。
// 新位置已经有项目目录（以前在那里用过同名项目）时合并：部署历史接在后面，构建日志同名的保留新位置的，
// 本机设置新位置已有就不动。返回搬过去的项目目录；旧位置没有数据时返回空。
func MoveProject(project, fromConfig, toConfig string) (string, error) {
	from, to := ProjectPath(project, fromConfig), ProjectPath(project, toConfig)
	if samePath(from, to) {
		return "", nil
	}
	if _, err := os.Stat(from); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if _, err := os.Stat(to); errors.Is(err, os.ErrNotExist) {
		return to, os.Rename(from, to)
	}
	if ents, err := os.ReadDir(filepath.Join(from, "logs")); err == nil {
		os.MkdirAll(filepath.Join(to, "logs"), 0o700)
		for _, e := range ents {
			src, dst := filepath.Join(from, "logs", e.Name()), filepath.Join(to, "logs", e.Name())
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			if err := os.Rename(src, dst); err != nil {
				return "", err
			}
		}
	}
	if hist := filepath.Join(from, "history.jsonl"); fileExists(hist) {
		if err := appendFile(hist, filepath.Join(to, "history.jsonl")); err != nil {
			return "", err
		}
	}
	if local := filepath.Join(from, "local.json"); fileExists(local) && !fileExists(filepath.Join(to, "local.json")) {
		if err := os.Rename(local, filepath.Join(to, "local.json")); err != nil {
			return "", err
		}
	}
	return to, os.RemoveAll(from)
}

// MoveFile 移动一个文件；不在同一个盘上时复制后删除原文件。
func MoveFile(src, dst string) error { return moveFile(src, dst) }

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// Move 把数据从 from 复制到 to，全部成功后删除 from 里的数据。
// 目标目录已存在除 known_hosts / 内部标记文件外的同名文件或冲突条目时，立即报错中止且绝不删除任何源数据。
// 默认位置下的 location.json 保留（它记录数据目录在哪）。
func Move(from, to string) error {
	return MoveWithCommit(from, to, nil)
}

// MoveWithCommit 按「全量冲突预检 -> 复制到目标（不删源）-> 执行 commit（如 SetLocation）-> 仅清理已确认复制/合并的源条目」
// 的安全顺序搬迁数据目录。若预检、复制或 commit 任一步失败，自动回滚本次在目标新建的副本并完整保留源目录全部数据。
func MoveWithCommit(from, to string, commit func() error) error {
	if samePath(from, to) || samePath(resolveNearest(from), resolveNearest(to)) {
		if commit != nil {
			return commit()
		}
		return nil
	}
	if within(abs(to), abs(from)) {
		return errors.New("新位置不能在当前数据目录里面")
	}
	if _, err := os.Stat(from); errors.Is(err, os.ErrNotExist) {
		if commit != nil {
			return commit()
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("检查迁移源目录失败（原数据未删除）：%w", err)
	}
	// 迁移前先做全量冲突预检：严禁静默跳过已存在目标文件并在事后删光源目录，也避免半途失败在目标目录留下残缺副本。
	var conflicts []string
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		if rel == "." || rel == "location.json" || rel == ".migrate.lock" {
			return nil
		}
		// 界面缓存（WebView 正在用，会重新生成）与临时文件不搬
		if top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]; top == "webview" || top == "tmp" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(to, rel)
		st, statErr := os.Lstat(target)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		if statErr != nil {
			return statErr
		}
		if d.IsDir() {
			if !st.IsDir() {
				conflicts = append(conflicts, filepath.ToSlash(rel))
			}
			return nil
		}
		// known_hosts 采用按行去重合并、.migrated-v1 仅为无用户数据的迁移标记，其余同名文件一律视为冲突拒绝静默覆盖/跳过。
		if (rel == "known_hosts" || rel == ".migrated-v1") && !st.IsDir() {
			return nil
		}
		conflicts = append(conflicts, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return fmt.Errorf("检查迁移目标失败（原数据未删除）：%w", err)
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		shown := conflicts
		extra := ""
		if len(shown) > 5 {
			extra = fmt.Sprintf(" 等共 %d 项", len(conflicts))
			shown = shown[:5]
		}
		return fmt.Errorf("目标目录 %s 已存在同名数据文件，已中止迁移以防原数据丢失（冲突：%s%s）", to, strings.Join(shown, "、"), extra)
	}

	var (
		createdFiles   []string
		createdDirs    []string
		copiedSrcFiles []string
		srcDirs        []string
		hasTmp         bool
	)
	ensureDir := func(dir string) error {
		// 逐级记录本次新建的目录，失败回滚时仅删空目录，绝不误删目标目录原有内容。
		var missing []string
		cur := abs(dir)
		for {
			if _, statErr := os.Lstat(cur); statErr == nil {
				break
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
			missing = append(missing, cur)
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
		for i := len(missing) - 1; i >= 0; i-- {
			if mkErr := os.Mkdir(missing[i], 0o700); mkErr != nil {
				if !errors.Is(mkErr, os.ErrExist) {
					return mkErr
				}
				continue
			}
			createdDirs = append(createdDirs, missing[i])
		}
		return nil
	}
	rollback := func() {
		for i := len(createdFiles) - 1; i >= 0; i-- {
			_ = os.Remove(createdFiles[i])
		}
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = os.Remove(createdDirs[i])
		}
	}

	if err := ensureDir(to); err != nil {
		rollback()
		return err
	}
	err = filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		if rel == "." || rel == "location.json" || rel == ".migrate.lock" {
			return nil
		}
		// 界面缓存（WebView 正在用，会重新生成）与临时文件不搬
		if top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]; top == "webview" || top == "tmp" {
			if top == "tmp" {
				hasTmp = true
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(to, rel)
		if d.IsDir() {
			if err := ensureDir(target); err != nil {
				return err
			}
			srcDirs = append(srcDirs, p)
			return nil
		}
		if rel == "known_hosts" {
			if st, statErr := os.Lstat(target); statErr == nil {
				if st.IsDir() {
					return fmt.Errorf("目标路径 %s 是目录，无法合并 known_hosts", target)
				}
				if _, err := mergeLines(p, target); err != nil {
					return err
				}
				copiedSrcFiles = append(copiedSrcFiles, p)
				return nil
			}
		} else if rel == ".migrated-v1" {
			if st, statErr := os.Lstat(target); statErr == nil && !st.IsDir() {
				copiedSrcFiles = append(copiedSrcFiles, p)
				return nil
			}
		}
		// copyFile 使用 O_CREATE|O_EXCL，即使预检后并发出现同名文件也会立即失败并保留全部源数据。
		if err := copyFile(p, target); err != nil {
			return err
		}
		createdFiles = append(createdFiles, target)
		copiedSrcFiles = append(copiedSrcFiles, p)
		return nil
	})
	if err != nil {
		rollback()
		return fmt.Errorf("复制数据失败（原数据未删除）：%w", err)
	}
	if commit != nil {
		if err := commit(); err != nil {
			rollback()
			return fmt.Errorf("切换数据目录失败（原数据未删除）：%w", err)
		}
	}
	// 仅在复制与 commit 全部成功后，清理已确认复制/合并的源条目与临时目录（location.json 与 webview 始终保留）。
	for _, p := range copiedSrcFiles {
		_ = os.Remove(p)
	}
	if hasTmp {
		_ = os.RemoveAll(filepath.Join(from, "tmp"))
	}
	for i := len(srcDirs) - 1; i >= 0; i-- {
		_ = os.Remove(srcDirs[i])
	}
	return nil
}

func resolveNearest(p string) string {
	p = abs(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	// 目标尚不存在时解析最近的已存在祖先目录，防止通过祖先软链落回原目录内。
	var tail []string
	cur := p
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := []string{real}
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
}

func within(p, dir string) bool {
	rp, rd := resolveNearest(p), resolveNearest(dir)
	rel, err := filepath.Rel(rd, rp)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// mergeLines 把 src 里 dst 没有的行追加到 dst，返回追加的行数。
func mergeLines(src, dst string) (int, error) {
	in, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	have := map[string]bool{}
	if b, err := os.ReadFile(dst); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			have[strings.TrimSpace(l)] = true
		}
	}
	var add []string
	sc := bufio.NewScanner(strings.NewReader(string(in)))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l != "" && !have[l] {
			add = append(add, l)
			have[l] = true
		}
	}
	if len(add) == 0 {
		return 0, nil
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	_, err = f.WriteString(strings.Join(add, "\n") + "\n")
	return len(add), err
}

func appendFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFile(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}
