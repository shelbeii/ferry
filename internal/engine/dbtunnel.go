package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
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

	// 优先用 sqlite3 .backup 生成 WAL 安全的一致性快照；未装 sqlite3 CLI 时回退只读拷贝
	ownerFix := ""
	if useSudo && tn.s.t.User != "" {
		ownerFix = fmt.Sprintf("chown -R %s -- %s && chmod 700 %s && chmod 600 %s", shQuote(tn.s.t.User), shQuote(remoteDir), shQuote(remoteDir), shQuote(remoteSnap))
	} else {
		ownerFix = fmt.Sprintf("chmod 700 %s && chmod 600 %s", shQuote(remoteDir), shQuote(remoteSnap))
	}
	script := fmt.Sprintf(
		`set -e
umask 077
src=%s
dir=%s
dst=%s
[ -f "$src" ] || { echo "文件不存在：$src" >&2; exit 1; }
mkdir -m 700 -p "$dir"
if command -v sqlite3 >/dev/null 2>&1; then
  sqlite3 -readonly "$src" ".timeout 5000" ".backup '$dst'" 2>/dev/null || sqlite3 "$src" ".timeout 5000" ".backup '$dst'"
else
  cp -f -- "$src" "$dst"
fi
%s`,
		shQuote(remotePath), shQuote(remoteDir), shQuote(remoteSnap), ownerFix,
	)
	res, err := run(ctx, "sh -c "+shQuote(script), nil, nil)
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
	defer os.RemoveAll(dlDir)

	if err := tn.s.c.Files().DownloadTree(ctx, []string{remoteSnap}, dlDir, nil); err != nil {
		return fmt.Errorf("下载服务器 SQLite 快照失败：%w", err)
	}
	downloaded := filepath.Join(dlDir, "snapshot.db")
	if err := os.Rename(downloaded, localDest); err != nil {
		// 跨卷时回退拷贝
		data, rerr := os.ReadFile(downloaded)
		if rerr != nil {
			return rerr
		}
		if werr := os.WriteFile(localDest, data, 0o600); werr != nil {
			return werr
		}
	}
	return nil
}
