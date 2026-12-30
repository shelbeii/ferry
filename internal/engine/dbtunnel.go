package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/captain/ferry/internal/remote"
	"golang.org/x/crypto/ssh"
)

// Tunnel 经一台服务器连数据库：占着到服务器的连接（连接池里的连接不会因空闲被断开），
// 从服务器那边连数据库的端口（SSH 本地端口转发），不用在防火墙上放行数据库端口。
type Tunnel struct {
	s *session
}

// OpenTunnel 连上目标，返回经它转发的通道；用完调用 Close。
func (e *Engine) OpenTunnel(target string) (*Tunnel, error) {
	t, err := e.File.Target(target)
	if err != nil {
		return nil, err
	}
	s, err := e.connectSSH(t)
	if err != nil {
		return nil, err
	}
	return &Tunnel{s: s}, nil
}

// Dial 从服务器那边连 addr。
func (tn *Tunnel) Dial(ctx context.Context, addr string) (net.Conn, error) {
	c, err := tn.s.c.DialTCP(ctx, addr)
	if err != nil {
		if !tn.s.c.Alive() {
			return nil, fmt.Errorf("到服务器 %s 的连接已断开：%w", tn.s.label, err)
		}
		var oe *ssh.OpenChannelError
		if errors.As(err, &oe) && oe.Reason == ssh.Prohibited {
			return nil, fmt.Errorf("服务器 %s 不允许 SSH 端口转发（要在 /etc/ssh/sshd_config 里把 AllowTcpForwarding 设成 yes，再重启 sshd）：%w", tn.s.label, err)
		}
		// 非 sshd 明确拒绝且调用方未取消时，复核底层 SSH 是否已半开失联，避免把 SSH 断线误报成数据库未启动。
		if oe == nil && ctx.Err() == nil && !tn.s.c.OKWithin(5*time.Second) {
			perr := tn.s.c.PingContext(ctx, 2*time.Second)
			if perr != nil && !errors.Is(perr, remote.ErrSlow) && ctx.Err() == nil {
				return nil, fmt.Errorf("到服务器 %s 的连接已断开：%w", tn.s.label, net.ErrClosed)
			}
		}
		return nil, fmt.Errorf("从服务器 %s 上连不上 %s（程序没在运行，或地址、端口不对）：%w", tn.s.label, addr, err)
	}
	return c, nil
}

// ListenRemote 在服务器上监听 addr（反向端口转发 -R）。
func (tn *Tunnel) ListenRemote(addr string) (net.Listener, error) {
	ln, err := tn.s.c.ListenRemote(addr)
	if err != nil {
		if !tn.s.c.Alive() {
			return nil, fmt.Errorf("到服务器 %s 的连接已断开：%w", tn.s.label, err)
		}
		return nil, fmt.Errorf("在服务器 %s 上监听 %s 失败（检查 sshd_config 的 AllowTcpForwarding / 端口是否被占用）：%w", tn.s.label, addr, err)
	}
	return ln, nil
}

// Alive 到服务器的连接还在。
func (tn *Tunnel) Alive() bool { return tn.s.c.Alive() }

// EnsureAlive 复核底层 SSH 隧道是否仍可用：10 秒内刚确认过活跃时零开销放行；否则发一次 3 秒探活（慢速活跃 VPN 返回 ErrSlow 视为存活）。
func (tn *Tunnel) EnsureAlive(ctx context.Context) bool {
	if !tn.s.c.Alive() {
		return false
	}
	if tn.s.c.OKWithin(10 * time.Second) {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	err := tn.s.c.PingContext(ctx, 3*time.Second)
	if err == nil || errors.Is(err, remote.ErrSlow) {
		return true
	}
	if ctx.Err() != nil {
		return true
	}
	return false
}

// Label user@host:port
func (tn *Tunnel) Label() string { return tn.s.label }

// Close 不再使用（连接池里的连接留着给别的操作用）。
func (tn *Tunnel) Close() { tn.s.close() }

// ContainerAddr Docker 容器在服务器上的 IP（数据库端口没有映射到主机时，从服务器上直接连容器）。
func (tn *Tunnel) ContainerAddr(ctx context.Context, container string, port int) (string, error) {
	if strings.ContainsAny(container, "'\"\\ $`;&|<>") {
		return "", fmt.Errorf("容器名 %q 不合法", container)
	}
	cmd := "docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' " + shQuote(container)
	var lines []string
	run := tn.s.c.RunContext
	if tn.s.allowsSudo() {
		run = tn.s.runPriv
	}
	r, err := run(ctx, cmd, nil, func(line string) { lines = append(lines, line) })
	out := strings.Join(lines, "\n")
	if err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", fmt.Errorf("查不到容器 %s 的地址：%s", container, strings.TrimSpace(r.Stderr+" "+out))
	}
	for _, ip := range strings.Fields(out) {
		if net.ParseIP(ip) != nil {
			return net.JoinHostPort(ip, strconv.Itoa(port)), nil
		}
	}
	return "", fmt.Errorf("容器 %s 没有可以连的 IP（可能用的是 host 网络，请直接填 127.0.0.1）", container)
}

// buildSQLiteSnapshotScript 构造在远端安全生成 SQLite 只读快照的脚本：
//  1. 严禁以 root + umask 077 回退读写模式打开生产数据库（避免在业务目录遗留 root:root 0600 的 -wal/-shm 锁死非 root 业务进程）；
//  2. 以 root 运行且原库属主为非 root 时，保持最终快照目录 $dir 始终归 root 独占（0700），仅分配独立的隔离临时目录 $drop_dir 给降权子进程
//     （setpriv / runuser / su）生成快照并由同一非 root 身份流式输出到 root 独占的 $dst，根绝非 root 属主借 $dir 符号链接劫持 root cp/chmod/读取；
//     若无法降权或降权备份失败，绝不以 root 直接用 sqlite3/python3 打开原库，而是先在 root 独占的 $dir 内拷贝原库及伴生文件再本地生成快照；
//  3. 回退只读文件拷贝时一并拷贝 -wal / -shm / -journal 伴生文件，仅对已知非软链快照文件显式设置 0600 与目标属主（绝不对通配符执行 chmod）。
func buildSQLiteSnapshotScript(remotePath, remoteDir, remoteSnap, sudoOwner string) string {
	u := url.URL{Path: remotePath}
	roURI := "file:" + u.EscapedPath() + "?mode=ro"
	stageSrc := remoteDir + "/stage.db"
	su := url.URL{Path: stageSrc}
	stageROURI := "file:" + su.EscapedPath() + "?mode=ro"

	backupSh := `b_src=${1:-$FERRY_SQLITE_SRC}
b_uri=${2:-$FERRY_SQLITE_URI}
b_dst=${3:-$FERRY_SQLITE_DST}
ok=0
if command -v sqlite3 >/dev/null 2>&1; then
  if sqlite3 -readonly "$b_src" ".timeout 5000" ".backup '$b_dst'" >/dev/null 2>&1 && [ -f "$b_dst" ] && [ ! -L "$b_dst" ]; then
    ok=1
  else
    rm -f -- "$b_dst" "$b_dst-wal" "$b_dst-shm" "$b_dst-journal"
    if sqlite3 "$b_uri" ".timeout 5000" ".backup '$b_dst'" >/dev/null 2>&1 && [ -f "$b_dst" ] && [ ! -L "$b_dst" ]; then
      ok=1
    else
      rm -f -- "$b_dst" "$b_dst-wal" "$b_dst-shm" "$b_dst-journal"
    fi
  fi
fi
if [ "$ok" = 0 ] && command -v python3 >/dev/null 2>&1; then
  if python3 -c 'import sqlite3, sys
src = sqlite3.connect(sys.argv[1], uri=True, timeout=5.0)
dst = sqlite3.connect(sys.argv[2])
try:
    src.backup(dst)
finally:
    dst.close()
    src.close()
' "$b_uri" "$b_dst" >/dev/null 2>&1 && [ -f "$b_dst" ] && [ ! -L "$b_dst" ]; then
    ok=1
  else
    rm -f -- "$b_dst" "$b_dst-wal" "$b_dst-shm" "$b_dst-journal"
  fi
fi
[ "$ok" = 1 ]`

	dropBackupSh := backupSh + `
if [ "$ok" = 1 ] && [ -f "$b_dst" ] && [ ! -L "$b_dst" ]; then
  exec cat -- "$b_dst"
fi
exit 1`

	return fmt.Sprintf(
		`set -e
src=%s
ro_uri=%s
dir=%s
dst=%s
stage_src=%s
stage_uri=%s
sudo_owner=%s
backup_sh=%s
drop_backup_sh=%s
drop_dir=
trap '[ -n "$drop_dir" ] && rm -rf -- "$drop_dir" || :' EXIT
[ -f "$src" ] || { echo "文件不存在：$src" >&2; exit 1; }
mkdir -m 700 -p "$dir"
chmod -- 700 "$dir"
as_root=0
if [ "$(id -u 2>/dev/null || echo 1)" -eq 0 ]; then
  as_root=1
fi
non_root_src=0
src_uid=; src_gid=; src_user=
if [ "$as_root" = 1 ]; then
  src_owner=$(stat -c '%%u:%%g' -- "$src" 2>/dev/null || ls -nd -- "$src" 2>/dev/null | awk '{print $3":"$4}')
  src_uid=${src_owner%%%%:*}
  src_gid=${src_owner#*:}
  case "$src_uid" in
    ""|*[!0-9]*) src_uid=; src_gid=; non_root_src=1 ;;
    0) non_root_src=0 ;;
    *)
      case "$src_gid" in
        ""|*[!0-9]*) src_gid=; non_root_src=1 ;;
        *) non_root_src=1 ;;
      esac
      ;;
  esac
fi
ok=0
if [ "$non_root_src" = 0 ]; then
  if sh -c "$backup_sh" _ "$src" "$ro_uri" "$dst"; then
    ok=1
  fi
else
  if [ -n "$src_uid" ] && [ -n "$src_gid" ] && { command -v sqlite3 >/dev/null 2>&1 || command -v python3 >/dev/null 2>&1; }; then
    src_user=$(getent passwd "$src_uid" 2>/dev/null | awk -F: 'NR==1{print $1}')
    if [ -z "$src_user" ] && [ -r /etc/passwd ]; then
      src_user=$(awk -F: -v u="$src_uid" '$3==u{print $1; exit}' /etc/passwd 2>/dev/null)
    fi
    drop_tool=
    if command -v setpriv >/dev/null 2>&1 && setpriv --reuid="$src_uid" --regid="$src_gid" --clear-groups -- true >/dev/null 2>&1; then
      drop_tool=setpriv
    elif [ -n "$src_user" ] && command -v runuser >/dev/null 2>&1 && runuser -u "$src_user" -- true >/dev/null 2>&1; then
      drop_tool=runuser
    elif [ -n "$src_user" ] && command -v su >/dev/null 2>&1 && su -s /bin/sh "$src_user" -c true >/dev/null 2>&1; then
      drop_tool=su
    fi
    if [ -n "$drop_tool" ]; then
      drop_dir=$(mktemp -d /tmp/ferry-sqlite-drop.XXXXXXXX)
      chown -- "$src_uid:$src_gid" "$drop_dir"
      chmod -- 700 "$drop_dir"
      drop_dst="$drop_dir/snapshot.db"
      rm -f -- "$dst"
      case "$drop_tool" in
        setpriv)
          if setpriv --reuid="$src_uid" --regid="$src_gid" --clear-groups -- sh -c "$drop_backup_sh" _ "$src" "$ro_uri" "$drop_dst" > "$dst" && [ -f "$dst" ] && [ ! -L "$dst" ]; then ok=1; fi
          ;;
        runuser)
          if runuser -u "$src_user" -- sh -c "$drop_backup_sh" _ "$src" "$ro_uri" "$drop_dst" > "$dst" && [ -f "$dst" ] && [ ! -L "$dst" ]; then ok=1; fi
          ;;
        su)
          if FERRY_SQLITE_SRC="$src" FERRY_SQLITE_URI="$ro_uri" FERRY_SQLITE_DST="$drop_dst" su -s /bin/sh "$src_user" -c "$drop_backup_sh" > "$dst" && [ -f "$dst" ] && [ ! -L "$dst" ]; then ok=1; fi
          ;;
      esac
      rm -rf -- "$drop_dir"
      drop_dir=
      if [ "$ok" = 0 ]; then
        rm -f -- "$dst" "$dst-wal" "$dst-shm" "$dst-journal"
      fi
    fi
  fi
  if [ "$ok" = 0 ]; then
    rm -f -- "$stage_src" "$stage_src-wal" "$stage_src-shm" "$stage_src-journal"
    cp -f -- "$src" "$stage_src"
    chmod -- 600 "$stage_src"
    for suf in -wal -shm -journal; do
      if [ -f "$src$suf" ] && [ ! -L "$src$suf" ]; then
        cp -f -- "$src$suf" "$stage_src$suf"
        chmod -- 600 "$stage_src$suf"
      fi
    done
    if sh -c "$backup_sh" _ "$stage_src" "$stage_uri" "$dst"; then
      ok=1
      rm -f -- "$stage_src" "$stage_src-wal" "$stage_src-shm" "$stage_src-journal"
    else
      rm -f -- "$dst" "$dst-wal" "$dst-shm" "$dst-journal"
      mv -f -- "$stage_src" "$dst"
      for suf in -wal -shm -journal; do
        if [ -f "$stage_src$suf" ] && [ ! -L "$stage_src$suf" ]; then
          mv -f -- "$stage_src$suf" "$dst$suf"
          printf 'FERRY_SQLITE_SIDECAR %%s\n' "$suf"
        fi
      done
      ok=2
    fi
  fi
fi
if [ "$ok" = 0 ]; then
  rm -f -- "$dst" "$dst-wal" "$dst-shm" "$dst-journal"
  cp -f -- "$src" "$dst"
  for suf in -wal -shm -journal; do
    if [ -f "$src$suf" ] && [ ! -L "$src$suf" ]; then
      cp -f -- "$src$suf" "$dst$suf"
      printf 'FERRY_SQLITE_SIDECAR %%s\n' "$suf"
    fi
  done
fi
chmod -- 700 "$dir"
if [ -n "$sudo_owner" ]; then
  chown -- "$sudo_owner" "$dir"
elif [ "$as_root" = 1 ]; then
  chown -- 0:0 "$dir"
fi
for f in "$dst" "$dst-wal" "$dst-shm" "$dst-journal"; do
  if [ -f "$f" ] && [ ! -L "$f" ]; then
    chmod -- 600 "$f"
    if [ -n "$sudo_owner" ]; then
      chown -- "$sudo_owner" "$f"
    elif [ "$as_root" = 1 ]; then
      chown -- 0:0 "$f"
    fi
  fi
done`,
		shQuote(remotePath), shQuote(roURI), shQuote(remoteDir), shQuote(remoteSnap),
		shQuote(stageSrc), shQuote(stageROURI), shQuote(sudoOwner), shQuote(backupSh), shQuote(dropBackupSh),
	)
}

func moveFilePrivate(src, dst string) error {
	_ = os.Chmod(src, 0o600)
	if err := os.Rename(src, dst); err == nil {
		_ = os.Chmod(dst, 0o600)
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	_ = os.Chmod(dst, 0o600)
	_ = os.Remove(src)
	return nil
}

// FetchSQLiteSnapshot 经 SSH 在服务器上安全生成 SQLite 一致性只读快照并下载到本机 localDest（自动清理远端临时文件）。
func (tn *Tunnel) FetchSQLiteSnapshot(ctx context.Context, remotePath, localDest string) error {
	remotePath = path.Clean(strings.TrimSpace(remotePath))
	if !path.IsAbs(remotePath) || strings.ContainsRune(remotePath, 0) {
		return errors.New("服务器上的 SQLite 文件路径必须是绝对路径")
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tag := hex.EncodeToString(rnd[:])
	remoteDir := "/tmp/ferry-sqlite-" + tag
	remoteSnap := remoteDir + "/snapshot.db"

	useSudo := tn.s.allowsSudo() && tn.s.t.User != "root"
	run := tn.s.c.RunContext
	if useSudo {
		run = tn.s.runPriv
	}
	defer func() {
		if !tn.Alive() {
			return
		}
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = run(cctx, "rm -rf -- "+shQuote(remoteDir), nil, nil)
	}()

	sudoOwner := ""
	if useSudo && tn.s.t.User != "" {
		sudoOwner = tn.s.t.User
	}
	script := buildSQLiteSnapshotScript(remotePath, remoteDir, remoteSnap, sudoOwner)
	sidecarsSeen := map[string]bool{}
	var sidecars []string
	res, err := run(ctx, "sh -c "+shQuote(script), nil, func(line string) {
		suf, ok := strings.CutPrefix(strings.TrimSpace(line), "FERRY_SQLITE_SIDECAR ")
		if !ok {
			return
		}
		switch suf {
		case "-wal", "-shm", "-journal":
			if !sidecarsSeen[suf] {
				sidecarsSeen[suf] = true
				sidecars = append(sidecars, suf)
			}
		}
	})
	if err != nil {
		return fmt.Errorf("生成服务器 SQLite 快照失败：%w", err)
	}
	if res.Code != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = "退出码 " + strconv.Itoa(res.Code)
		}
		return fmt.Errorf("读取服务器 SQLite 文件 %s 失败：%s", remotePath, msg)
	}

	dlDir, err := os.MkdirTemp("", "ferry-sqlite-dl-*")
	if err != nil {
		return err
	}
	_ = os.Chmod(dlDir, 0o700)
	defer os.RemoveAll(dlDir)

	remoteFiles := make([]string, 0, 1+len(sidecars))
	remoteFiles = append(remoteFiles, remoteSnap)
	for _, suf := range sidecars {
		remoteFiles = append(remoteFiles, remoteSnap+suf)
	}
	if err := tn.s.c.Files().DownloadTree(ctx, remoteFiles, dlDir, nil); err != nil {
		return fmt.Errorf("下载服务器 SQLite 快照失败：%w", err)
	}
	// 先清理旧伴生文件，避免新快照（如在线 .backup 单文件）混入历史残余 -wal/-shm
	for _, suf := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(localDest + suf)
	}
	if err := moveFilePrivate(filepath.Join(dlDir, "snapshot.db"), localDest); err != nil {
		return err
	}
	for _, suf := range sidecars {
		if err := moveFilePrivate(filepath.Join(dlDir, "snapshot.db"+suf), localDest+suf); err != nil {
			for _, s := range []string{"", "-wal", "-shm", "-journal"} {
				_ = os.Remove(localDest + s)
			}
			return err
		}
	}
	return nil
}
