package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/captain/ferry/internal/proto"
)

// UnitProps systemctl show 的几个属性。systemd 219 没有 --value，也没有 NRestarts。
type UnitProps struct {
	Load   string // loaded / not-found
	Active string // active / activating / deactivating / inactive / failed
	Sub    string // running / auto-restart / dead / exited ...
	PID    int
	Since  string
	// Enabled 开机自启：enabled / disabled / static …（UnitFileState）
	Enabled string
	// FragmentPath 是服务文件的位置，DropInPaths 是 systemd 加载的覆盖配置。
	FragmentPath, DropInPaths string
	// Restart 重启方式（on-failure / always / no）、RestartSec 等多久（如 5s）、Restarts 这次启动后自动重启过几次（systemd 235 起才有）
	Restart, RestartSec string
	Restarts            int
	Result              string
	ExecMainStatus      int
	// ExecStart 单元启动命令的原始属性（systemctl 的 { path=... ; argv[]=... }）
	ExecStart string
	// NextElapse 定时器单元下次触发时间（NextElapseUSecRealtime，兼容 systemd 219）
	NextElapse    string
	NextMonotonic string // OnUnitActiveSec 等相对定时器
}

// System 对操作系统的全部依赖。真实实现见 realSystem；测试用假实现。
type System interface {
	Systemctl(args ...string) error
	UnitProps(unit string) UnitProps
	// UnitPropsMany 一次 systemctl show 读多个单元（应用状态、软件列表用，省掉每单元一个进程）。
	UnitPropsMany(units []string) map[string]UnitProps
	Journal(unit string, n int, since time.Time) []string
	LookupUser(name string) (uid, gid int, err error)
	// AccessAs 以 user 的身份测试 path 有没有 flag（'r' / 'w' / 'x'）权限
	AccessAs(user, path string, flag byte) (bool, error)
	// Ownership 文件的属主、组与权限（说明访问不了的原因）
	Ownership(path string) (Ownership, error)
	// UserGroups 用户的 uid 与所属的全部组
	UserGroups(name string) (uid int, gids []int, err error)
	// Chmod 修改权限（自动修正权限时）
	Chmod(path string, mode os.FileMode) error
	// SetFACL 用 ACL 给 user 加上 flag 权限；不支持 ACL（没有 setfacl 或文件系统不支持）时 supported 为 false
	SetFACL(user, path string, flag byte) (supported bool, err error)
	// Listening 进程 pid 及其子进程正在监听的 TCP 地址（127.0.0.1:9201、*:8080 …，按端口排序）
	Listening(pid int) []string
	// ProcArgs 进程 pid 及其子进程的命令行参数（识别附加端口的用途）
	ProcArgs(pid int) [][]string
	// Processes 按主进程、子进程顺序读取运行详情，不读取进程的环境变量值。
	Processes(pid int) []ProcessSnapshot
	// NginxDump nginx -T 的输出（完整配置）；没有 nginx 时返回 ErrNoNginx
	NginxDump() (string, error)
	// JavaVersion 运行 <java> -version 的输出
	JavaVersion(java string) (string, error)
	Lchown(path string, uid, gid int) error
	Shell(cmd string, timeout time.Duration) (string, error)
	// Pipe 执行 sh -c cmd（以 root）：env 追加到环境变量里，stdin、stdout 接上，stderr 最后一段放进错误里；超时结束整组进程
	Pipe(cmd string, env []string, stdin io.Reader, stdout io.Writer, timeout time.Duration) error
	// RunHook 执行部署钩子：以 h 里的用户身份、在 h.Dir 里执行 sh -c，每输出一行调用一次 line；超时结束整组进程
	RunHook(h HookExec, line func(string)) error
	Probe(h proto.Health) error
	SwitchLink(link, target string) error
	ReadLink(link string) (string, error)
	RemoveLink(link string) error
	Lock(path string, wait time.Duration) (func(), error)
	UnitDir() string
	Now() time.Time
	Sleep(d time.Duration)
}

// Ownership 文件的属主、组与权限。
type Ownership struct {
	UID, GID    int
	User, Group string // 名字；查不到时为数字
	Perm        os.FileMode
}

// ErrLocked 另一个操作持有锁。
var ErrLocked = errors.New("另一个部署/回滚/启停正在进行")

type realSystem struct{}

// NewSystem 真实的 Linux 系统。
func NewSystem() System { return realSystem{} }

func (realSystem) Systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s：%v %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (realSystem) AccessAs(name, path string, flag byte) (bool, error) {
	return (realSystem{}).AccessAsContext(context.Background(), name, path, flag)
}

func (realSystem) AccessAsContext(ctx context.Context, name, path string, flag byte) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false, errCanceled
	}
	runuser, err := exec.LookPath("runuser")
	if err != nil {
		return false, errors.New("服务器上没有 runuser 命令")
	}
	test, err := exec.LookPath("test")
	if err != nil {
		test = "test"
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(tctx, runuser, "-u", name, "--", test, "-"+string(flag), path)
	cmd.Stderr = &stderr
	setPgid(cmd)
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, errCanceled
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
		return false, nil
	}
	return false, fmt.Errorf("runuser：%v %s", err, strings.TrimSpace(stderr.String()))
}

func (realSystem) Ownership(path string) (Ownership, error) { return ownershipOf(path) }

func (realSystem) Chmod(path string, mode os.FileMode) error { return safeChmodNoFollow(path, mode) }

func (realSystem) SetFACL(user, path string, flag byte) (bool, error) {
	return safeSetFACLNoFollow(user, path, flag)
}

func (realSystem) JavaVersion(java string) (string, error) {
	return (realSystem{}).JavaVersionContext(context.Background(), java)
}

func (realSystem) JavaVersionContext(parent context.Context, java string) (string, error) {
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return "", errCanceled
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	target := java
	if !filepath.IsAbs(target) {
		if found, err := exec.LookPath(target); err == nil {
			target = found
		}
	}
	if realBin, err := resolveRootOwnedExec(target); err == nil {
		cmd := exec.CommandContext(ctx, realBin, "-version")
		setPgid(cmd)
		out, err := cmd.CombinedOutput()
		if parent.Err() != nil {
			return "", errCanceled
		}
		return string(out), err
	}
	// 非 root 所有或位于用户可写目录的 JDK 绝不以 root 执行：降权为 nobody 探测版本。
	runuser, err := exec.LookPath("runuser")
	if err != nil {
		return "", errors.New("拒绝以 root 执行非受信任路径的 java（且系统缺少 runuser）")
	}
	cmd := exec.CommandContext(ctx, runuser, "-u", "nobody", "--", target, "-version")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LANG=C"}
	setPgid(cmd)
	out, err := cmd.CombinedOutput()
	if parent.Err() != nil {
		return "", errCanceled
	}
	return string(out), err
}

func (realSystem) UserGroups(name string) (int, []int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, nil, err
	}
	uid, _ := strconv.Atoi(u.Uid)
	ids, err := u.GroupIds()
	if err != nil {
		return 0, nil, err
	}
	var gids []int
	for _, g := range ids {
		if n, err := strconv.Atoi(g); err == nil {
			gids = append(gids, n)
		}
	}
	return uid, gids, nil
}

// unitPropsTimeout systemctl show 最多等多久：D-Bus 卡住时不能让查看一直挂着。
const unitPropsTimeout = 5 * time.Second

// unitPropsFields systemctl show 读的属性；单个和批量共用一份列表。
var unitPropsFields = []string{
	"Id", "LoadState", "ActiveState", "SubState", "MainPID", "ActiveEnterTimestamp",
	"UnitFileState", "Restart", "RestartUSec", "NRestarts", "Result", "ExecMainStatus",
	"FragmentPath", "DropInPaths", "ExecStart", "NextElapseUSecRealtime", "NextElapseUSecMonotonic",
}

// systemctlShow 读这些单元的属性；多个单元的输出按空行分段。
func systemctlShow(units []string) string {
	ctx, cancel := context.WithTimeout(context.Background(), unitPropsTimeout)
	defer cancel()
	args := []string{"show", "--no-pager"}
	for _, f := range unitPropsFields {
		args = append(args, "-p", f)
	}
	out, _ := exec.CommandContext(ctx, "systemctl", append(args, units...)...).Output()
	return string(out)
}

func (realSystem) UnitProps(unit string) UnitProps {
	return parseProps(systemctlShow([]string{unit}))
}

// UnitPropsMany 一次读多个单元：应用状态、软件列表是每台服务器十几个单元，逐个起 systemctl 太费。
func (realSystem) UnitPropsMany(units []string) map[string]UnitProps {
	out := map[string]UnitProps{}
	if len(units) == 0 {
		return out
	}
	text := systemctlShow(units)
	for id, p := range parsePropsBlocks(text) {
		out[id] = p
	}
	if len(out) == 0 && strings.TrimSpace(text) == "" {
		// 完全读不到（没有 systemctl、卡住超时）：和逐个查失败一样，不再一个个重试
		for _, u := range units {
			out[u] = UnitProps{}
		}
		return out
	}
	// 没读到的（systemd 太旧、输出格式不同、D-Bus 出错）逐个补，和以前一样
	for _, u := range units {
		if _, ok := out[u]; ok {
			continue
		}
		if p := (realSystem{}).UnitProps(u); p.Load != "" {
			out[u] = p
		}
	}
	return out
}

// parsePropsBlocks 多个单元的输出按空行分段，每段的 Id= 是单元名。
func parsePropsBlocks(text string) map[string]UnitProps {
	out := map[string]UnitProps{}
	for _, block := range strings.Split(text, "\n\n") {
		id := ""
		for _, line := range strings.Split(block, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Id="); ok {
				id = strings.TrimSpace(v)
				break
			}
		}
		if id == "" {
			continue
		}
		out[id] = parseProps(block)
	}
	return out
}

func parseProps(s string) UnitProps {
	var p UnitProps
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "LoadState":
			p.Load = v
		case "ActiveState":
			p.Active = v
		case "SubState":
			p.Sub = v
		case "MainPID":
			p.PID, _ = strconv.Atoi(v)
		case "ActiveEnterTimestamp":
			p.Since = v
		case "UnitFileState":
			p.Enabled = v
		case "FragmentPath":
			p.FragmentPath = v
		case "DropInPaths":
			p.DropInPaths = v
		case "Restart":
			p.Restart = v
		case "RestartUSec":
			p.RestartSec = v
		case "NRestarts":
			p.Restarts, _ = strconv.Atoi(v)
		case "Result":
			p.Result = v
		case "ExecMainStatus":
			p.ExecMainStatus, _ = strconv.Atoi(v)
		case "ExecStart":
			p.ExecStart = v
		case "NextElapseUSecRealtime":
			p.NextElapse = v
		case "NextElapseUSecMonotonic":
			p.NextMonotonic = v
		}
	}
	return p
}

func (realSystem) Journal(unit string, n int, since time.Time) []string {
	return (realSystem{}).JournalContext(context.Background(), unit, n, since)
}

func (realSystem) JournalContext(parent context.Context, unit string, n int, since time.Time) []string {
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "journalctl", journalArgs(unit, n, since)...)
	setPgid(cmd)
	out, _ := cmd.Output()
	if parent.Err() != nil {
		return nil
	}
	return keepLast(splitLines(string(out)), n)
}

// journalArgs 取服务最后 n 条输出的参数。老版本的 systemd（如 219）同时给 --since 和 -n 时
// 从 --since 往后取 n 条，不是最后 n 条：有 since 时不给 -n，读完再留最后 n 条（since 都是不久前，不会太多）。
func journalArgs(unit string, n int, since time.Time) []string {
	args := []string{"-u", unit, "--no-pager", "-o", "cat"}
	if since.IsZero() {
		return append(args, "-n", strconv.Itoa(n))
	}
	return append(args, "--since", since.Format("2006-01-02 15:04:05"))
}

func keepLast(lines []string, n int) []string {
	if n >= 0 && len(lines) > n {
		return lines[len(lines)-n:]
	}
	return lines
}

func (realSystem) LookupUser(name string) (int, int, error) {
	if reNumericUID.MatchString(name) {
		if u, err := user.LookupId(name); err == nil {
			uid, _ := strconv.Atoi(u.Uid)
			gid, _ := strconv.Atoi(u.Gid)
			return uid, gid, nil
		}
	} else if u, err := user.Lookup(name); err == nil {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		return uid, gid, nil
	}
	// 静态编译的 os/user 只读 /etc/passwd；LDAP 等账号用 getent
	out, err := exec.Command("getent", "passwd", name).Output()
	if err != nil {
		return 0, 0, fmt.Errorf("用户 %s 不存在", name)
	}
	f := strings.Split(strings.TrimSpace(string(out)), ":")
	if len(f) < 4 {
		return 0, 0, fmt.Errorf("用户 %s 信息无法解析", name)
	}
	uid, err1 := strconv.Atoi(f[2])
	gid, err2 := strconv.Atoi(f[3])
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("用户 %s 信息无法解析", name)
	}
	return uid, gid, nil
}

func (realSystem) Lchown(path string, uid, gid int) error { return os.Lchown(path, uid, gid) }

// shellOutputMax 命令输出最多留多少（留最后这些）：输出没完没了的命令不能把 agent 的内存撑满
// （内存用完时进程直接被杀，撤销步骤来不及执行，会留下装了一半的东西）。
const shellOutputMax = 8 << 20

func (realSystem) Shell(cmd string, timeout time.Duration) (string, error) {
	return shellContext(context.Background(), cmd, timeout)
}

// ShellContext 同 Shell；parent 取消时（常驻 agent 收到本机的取消）连子进程一起杀掉。
func (realSystem) ShellContext(parent context.Context, cmd string, timeout time.Duration) (string, error) {
	return shellContext(parent, cmd, timeout)
}

func shellContext(parent context.Context, cmd string, timeout time.Duration) (string, error) {
	if parent.Err() != nil {
		return "", errCanceled
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	c.Env = shellEnvWithSbin(os.Environ())
	out := &cappedBuffer{max: shellOutputMax}
	c.Stdout, c.Stderr = out, out
	// 超时时连它启动的子进程一起杀掉；命令结束后，留在后台的子进程还占着输出也最多再等 5 秒，不会一直卡住
	setPgid(c)
	c.WaitDelay = 5 * time.Second
	err := c.Run()
	if parent.Err() != nil {
		return out.String(), errCanceled
	}
	if ctx.Err() != nil {
		return out.String(), fmt.Errorf("超时（%s）", timeout)
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // 命令本身成功结束了，只是后台还有进程开着输出
	}
	return out.String(), err
}

// shellEnvWithSbin 确保非登录 SSH / sudo 环境下也能找到位于 /usr/sbin、/sbin 的系统命令（如 ufw、iptables、nft）。
func shellEnvWithSbin(env []string) []string {
	extra := []string{"/usr/local/sbin", "/usr/sbin", "/sbin"}
	out := make([]string, 0, len(env)+1)
	found := false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			found = true
			parts := strings.Split(v, ":")
			seen := map[string]bool{}
			for _, p := range parts {
				seen[p] = true
			}
			for _, d := range extra {
				if !seen[d] {
					parts = append(parts, d)
				}
			}
			out = append(out, "PATH="+strings.Join(parts, ":"))
			continue
		}
		out = append(out, kv)
	}
	if !found {
		out = append(out, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	return out
}

// cappedBuffer 只留最后 max 字节的输出，前面省略的在开头注明。
type cappedBuffer struct {
	b       []byte
	max     int
	dropped int64
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.b = append(c.b, p...)
	if len(c.b) > 2*c.max { // 攒到两倍再裁，不用每次都搬
		cut := len(c.b) - c.max
		c.dropped += int64(cut)
		c.b = append(c.b[:0], c.b[cut:]...)
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	b := c.b
	dropped := c.dropped
	if len(b) > c.max {
		dropped += int64(len(b) - c.max)
		b = b[len(b)-c.max:]
	}
	if dropped > 0 {
		return fmt.Sprintf("（前面 %d 字节的输出太多，省略了）\n%s", dropped, b)
	}
	return string(b)
}

func (realSystem) Pipe(cmd string, env []string, stdin io.Reader, stdout io.Writer, timeout time.Duration) error {
	return (realSystem{}).PipeContext(context.Background(), cmd, env, stdin, stdout, timeout)
}

func (realSystem) PipeContext(parent context.Context, cmd string, env []string, stdin io.Reader, stdout io.Writer, timeout time.Duration) error {
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return errCanceled
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	c.Env = append(os.Environ(), env...)
	c.Stdin, c.Stdout = stdin, stdout
	var stderr tailBuffer
	c.Stderr = &stderr
	setPgid(c)
	err := c.Run()
	if parent.Err() != nil {
		return errCanceled
	}
	if ctx.Err() != nil {
		return fmt.Errorf("超时（%s）", timeout)
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%v：%s", err, msg)
		}
	}
	return err
}

// tailBuffer 只留最后 4KB（命令的错误输出）。
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

// 健康检查在常驻 agent 中反复执行：共用连接池，避免每次新建 Transport 后留下无法复用的空闲连接。
// 90 秒覆盖默认的一分钟状态刷新间隔；不再检查的地址会自动回收，并限制跨地址和每个地址的空闲连接数。
var healthHTTPClient = newHealthHTTPClient()

func newHealthHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			// 健康检查只访问本机，自签名证书很常见。
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
			Proxy:               nil,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (realSystem) Probe(h proto.Health) error {
	return (realSystem{}).ProbeContext(context.Background(), h)
}

func (realSystem) ProbeContext(ctx context.Context, h proto.Health) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return errCanceled
	}
	if h.TCP != "" {
		c, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", h.TCP)
		if err != nil {
			if ctx.Err() != nil {
				return errCanceled
			}
			return fmt.Errorf("%s 未监听", h.TCP)
		}
		c.Close()
	}
	if h.HTTP != "" {
		return probeHTTPContext(ctx, healthHTTPClient, h)
	}
	return nil
}

func probeHTTP(client *http.Client, h proto.Health) error {
	return probeHTTPContext(context.Background(), client, h)
}

func probeHTTPContext(ctx context.Context, client *http.Client, h proto.Health) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.HTTP, nil)
	if err != nil {
		return err
	}
	if h.Host != "" {
		req.Host = h.Host
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return errCanceled
		}
		return fmt.Errorf("%s：%v", h.HTTP, shortErr(err))
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if !statusOK(resp.StatusCode, h.Status) {
		return fmt.Errorf("%s 返回 %d", h.HTTP, resp.StatusCode)
	}
	if h.Contains != "" && !bytes.Contains(body, []byte(h.Contains)) {
		return fmt.Errorf("%s 响应中没有 %q", h.HTTP, h.Contains)
	}
	return nil
}

func statusOK(code int, want []int) bool {
	if len(want) == 0 {
		return code >= 200 && code < 400
	}
	for _, w := range want {
		if w == code {
			return true
		}
	}
	return false
}

func shortErr(err error) string {
	s := err.Error()
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() || strings.Contains(s, "Client.Timeout exceeded"):
		return "超时，没有响应"
	case strings.Contains(s, "connection refused"):
		return "连不上（没有程序在监听这个端口）"
	case strings.Contains(s, "connection reset"):
		return "连接被对方断开"
	case strings.Contains(s, "no such host"):
		return "域名解析不了"
	}
	if i := strings.LastIndex(s, ": "); i >= 0 {
		return s[i+2:]
	}
	return s
}

// SwitchLink 原子替换符号链接：先建临时链接，再 rename 覆盖。link 是真实目录或文件时拒绝。
func (realSystem) SwitchLink(link, target string) error {
	if fi, err := os.Lstat(link); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s 已存在且不是符号链接，请先移走", link)
	}
	tmp := fmt.Sprintf("%s.tmp-%d", link, time.Now().UnixNano())
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (realSystem) ReadLink(link string) (string, error) { return os.Readlink(link) }

// RemoveLink 删除符号链接（不是链接时不动）。
func (realSystem) RemoveLink(link string) error {
	fi, err := os.Lstat(link)
	if err != nil {
		return nil
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s 不是符号链接", link)
	}
	return os.Remove(link)
}

func (realSystem) Lock(path string, wait time.Duration) (func(), error) { return flockFile(path, wait) }

func (realSystem) UnitDir() string {
	if d := os.Getenv("FERRY_SYSTEMD_UNIT_DIR"); d != "" {
		return d
	}
	return "/etc/systemd/system"
}

func (realSystem) Now() time.Time        { return time.Now() }
func (realSystem) Sleep(d time.Duration) { time.Sleep(d) }

func splitLines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

// tailFile 读文件最后 n 行（最多读末尾 256KB）。
func tailFile(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const max = 256 << 10
	off := int64(0)
	if st.Size() > max {
		off = st.Size() - max
	}
	buf, err := io.ReadAll(io.NewSectionReader(f, off, st.Size()-off))
	if err != nil {
		return nil, err
	}
	lines := splitLines(string(buf))
	if off > 0 && len(lines) > 0 {
		lines = lines[1:] // 第一行可能不完整
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// isStackLine Java 堆栈行，诊断输出时去掉。
func isStackLine(s string) bool {
	t := strings.TrimLeft(s, " \t")
	if len(t) == len(s) {
		return false
	}
	return strings.HasPrefix(t, "at ") || (strings.HasPrefix(t, "... ") && (strings.HasSuffix(t, "more") || strings.Contains(t, "common frames")))
}

// sameFile 内容是否一致（目标不存在视为不同）。
func sameFile(path string, data []byte) bool {
	old, err := os.ReadFile(path)
	return err == nil && bytes.Equal(old, data)
}

// writeFileAtomic 使用加密随机名 + O_CREATE|O_EXCL 创建临时文件、通过 fd 设置权限再原子改名，
// 消除可预测临时文件名与符号链接跟随风险。
func writeFileAtomic(p string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	var (
		f   *os.File
		tmp string
		err error
	)
	for range 32 {
		tok, rerr := safeRandToken()
		if rerr != nil {
			return rerr
		}
		cand := filepath.Join(dir, "."+base+".tmp-"+tok)
		f, err = os.OpenFile(cand, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err == nil {
			tmp = cand
			break
		}
		if !os.IsExist(err) {
			return err
		}
	}
	if f == nil {
		return errors.New("创建临时文件失败：重试次数耗尽")
	}
	cleanup := func(cause error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return cause
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Chmod(mode); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// writeFileAtomicSync 使用唯一临时文件写入、fchmod、fsync、原子改名并同步父目录，
// 避免断电截断与并发固定临时名冲突。
func writeFileAtomicSync(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func(cause error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return cause
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Chmod(mode); err != nil {
		return cleanup(err)
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncBackupDir(dir)
}

// moveFile 安全移动普通文件（拒绝符号链接与特殊文件；若存在外部硬链接或非 root 属主，或跨分区，
// 则使用新 inode 流式复制、fsync 并原子替换目标后删除源文件）。
func moveFile(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("拒绝移动非普通文件：%s", src)
	}
	_, multiLink := configMetadata(fi)
	foreignOwner := false
	if uid, _, ok := fileOwner(fi); ok && os.Geteuid() == 0 && uid != 0 {
		foreignOwner = true
	}
	if !multiLink && !foreignOwner {
		if err := os.Rename(src, dst); err == nil {
			return nil
		}
	}
	in, err := safeOpenRegular(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	cleanup := func(cause error) error {
		_ = out.Close()
		_ = os.Remove(tmp)
		return cause
	}
	if _, err := io.Copy(out, in); err != nil {
		return cleanup(err)
	}
	if err := out.Sync(); err != nil {
		return cleanup(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if runtime.GOOS == "windows" {
		_ = os.Remove(dst)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = in.Close()
	return os.Remove(src)
}

// moveTree 移动文件或目录：同一分区内改名；跨分区时复制（保留权限、属主、修改时间）后删除原来的。
func moveTree(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil || !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyTree(src, dst); err != nil {
		os.RemoveAll(dst)
		return err
	}
	return os.RemoveAll(src)
}

func copyTree(src, dst string) error {
	type copiedDir struct {
		path     string
		perm     os.FileMode
		uid, gid int
		hasOwner bool
		mtime    time.Time
	}
	var dirs []copiedDir
	err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		switch {
		case fi.IsDir():
			if err := os.Mkdir(to, fi.Mode().Perm()|0o700); err != nil {
				return err
			}
			uid, gid, ok := fileOwner(fi)
			dirs = append(dirs, copiedDir{
				path:     to,
				perm:     fi.Mode().Perm(),
				uid:      uid,
				gid:      gid,
				hasOwner: ok,
				mtime:    fi.ModTime(),
			})
		case fi.Mode()&os.ModeSymlink != 0:
			t, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := os.Symlink(t, to); err != nil {
				return err
			}
			if uid, gid, ok := fileOwner(fi); ok {
				_ = os.Lchown(to, uid, gid)
			}
		case fi.Mode().IsRegular():
			in, err := safeOpenRegular(p)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fi.Mode().Perm())
			if err != nil {
				in.Close()
				return err
			}
			_, err = io.Copy(out, in)
			in.Close()
			if err == nil {
				err = out.Chmod(fi.Mode().Perm())
			}
			if err == nil {
				if uid, gid, ok := fileOwner(fi); ok {
					_ = out.Chown(uid, gid)
				}
			}
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if st, lerr := os.Lstat(to); lerr == nil && st.Mode().IsRegular() {
				_ = os.Chtimes(to, fi.ModTime(), fi.ModTime())
			}
		default:
			return nil // 设备文件等：不复制
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		_ = safeChtimesNoFollow(d.path, d.mtime, d.mtime)
		if d.hasOwner {
			_ = safeChownNoFollow(d.path, d.uid, d.gid)
		}
		_ = safeChmodNoFollow(d.path, d.perm)
	}
	return nil
}

// mergeTree 把 src 里的东西并进 dst：dst 里没有的移过去，两边都是目录的往下合并，重名的文件留在 src。返回留下的个数。
func mergeTree(src, dst string) (int, error) {
	if !exists(dst) {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return 0, err
		}
		return 0, moveTree(src, dst)
	}
	ents, err := os.ReadDir(src)
	if err != nil {
		return 0, err
	}
	left := 0
	for _, e := range ents {
		s, d := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		switch {
		case !exists(d):
			if err := moveTree(s, d); err != nil {
				return left, err
			}
		case realDir(s) && realDir(d):
			n, err := mergeTree(s, d)
			left += n
			if err != nil {
				return left, err
			}
		default:
			left++
		}
	}
	os.Remove(src) // 空了才删得掉
	return left, nil
}

// within 判断 p 是否在 dir 下（都已 Clean）。
func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)
}

// ---------------------------------------------------------------- 监听端口（读 /proc）

func (realSystem) Listening(pid int) []string { return listeningFromProc("/proc", pid) }

// listeningFromProc 找出 pid 及其子孙进程的 socket，再到 net/tcp、tcp6 里查哪些处于监听状态。
func listeningFromProc(proc string, pid int) []string {
	if pid <= 0 {
		return nil
	}
	return listeningOf(proc, pid, procTree(proc, pid))
}

// listeningOf pids（pid 及其子孙进程）的 socket 里处于监听状态的地址；按 pid 所在的网络查 net/tcp、tcp6。
// 先读网络表里的 LISTEN socket inode，再扫进程的 fd：没有监听端口时零次 fd 遍历，找齐后立即提前结束。
func listeningOf(proc string, pid int, pids map[int]bool) []string {
	var tables [][]byte
	want := map[string]bool{}
	for _, name := range []string{"tcp", "tcp6"} {
		b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "net", name))
		if err != nil {
			continue
		}
		tables = append(tables, b)
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) >= 10 && f[3] == "0A" && f[9] != "0" {
				want[f[9]] = true
			}
		}
	}
	if len(want) == 0 {
		return nil
	}
	found := map[string]bool{}
	for p := range pids {
		fds, _ := os.ReadDir(filepath.Join(proc, strconv.Itoa(p), "fd"))
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(proc, strconv.Itoa(p), "fd", fd.Name()))
			if err == nil && strings.HasPrefix(link, "socket:[") {
				ino := strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")
				if want[ino] {
					found[ino] = true
					if len(found) == len(want) {
						return listenAddrs(tables, found)
					}
				}
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	return listenAddrs(tables, found)
}

func (realSystem) ProcArgs(pid int) [][]string {
	if pid <= 0 {
		return nil
	}
	return procArgs("/proc", procTree("/proc", pid))
}

// procArgs 这些进程的命令行。
func procArgs(proc string, pids map[int]bool) [][]string {
	var out [][]string
	for p := range pids {
		b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(p), "cmdline"))
		if err == nil && len(b) > 0 {
			out = append(out, strings.Split(strings.TrimRight(string(b), "\x00"), "\x00"))
		}
	}
	return out
}

// procTree 进程 pid 及其子孙进程（包装脚本、fork 出的工作进程）。
// 要把全部进程读一遍：同一次查看里要找多个进程的，用 procTable 共用一份。
func procTree(proc string, pid int) map[int]bool {
	return descendants(readChildren(proc), pid)
}

// readChildren 全部进程的子进程（父进程号 → 子进程号）。
func readChildren(proc string) map[int][]int {
	children := map[int][]int{}
	ents, _ := os.ReadDir(proc)
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(proc, e.Name(), "stat"))
		if err != nil {
			continue
		}
		// stat：pid (comm) state ppid …；comm 里可能有空格和括号，取最后一个 ) 之后
		if f := statFields(string(b)); len(f) >= 2 {
			if pp, err := strconv.Atoi(f[1]); err == nil {
				children[pp] = append(children[pp], n)
			}
		}
	}
	return children
}

// descendants pid 及其子孙进程：按父进程号一层层往下找。
func descendants(children map[int][]int, pid int) map[int]bool {
	pids := map[int]bool{pid: true}
	for stack := []int{pid}; len(stack) > 0; {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, c := range children[p] {
			if !pids[c] {
				pids[c] = true
				stack = append(stack, c)
			}
		}
	}
	return pids
}

// procTable 同一次查看里共用的进程父子关系与宿主机监听表：第一次用到时各读一遍，之后不再重读。
// 进程很多的服务器（上万个没回收的僵尸进程）上，每找一个进程都读一遍全部进程要好几秒。
type procTable struct {
	proc     string
	once     sync.Once
	children map[int][]int

	ssOnce  sync.Once
	ssPids  map[int][]string
	hostNet string
	run     func(cmd string, timeout time.Duration) (string, error)
}

func (t *procTable) tree(pid int) map[int]bool {
	t.once.Do(func() { t.children = readChildren(t.proc) })
	return descendants(t.children, pid)
}

func (t *procTable) ssFor(pid int) ([]string, bool) {
	t.ssOnce.Do(func() {
		if t.run == nil {
			return
		}
		t.hostNet, _ = os.Readlink(filepath.Join(t.proc, "1", "ns", "net"))
		if out, err := t.run("ss -lntp 2>/dev/null", 10*time.Second); err == nil {
			t.ssPids = parseSSListeners(out)
		}
	})
	if t.ssPids == nil {
		return nil, false
	}
	if t.hostNet != "" {
		ns, err := os.Readlink(filepath.Join(t.proc, strconv.Itoa(pid), "ns", "net"))
		if err != nil || ns != t.hostNet {
			return nil, false
		}
	}
	var addrs []string
	for p := range t.tree(pid) {
		addrs = append(addrs, t.ssPids[p]...)
	}
	return mergeListenAddrs(addrs), true
}

// snapSys 共用一份进程表的 System：只读的查看（应用状态）里，Listening、ProcArgs 不再每次读全部进程。
type snapSys struct {
	System
	t *procTable
}

func (s snapSys) Listening(pid int) []string {
	if pid <= 0 {
		return nil
	}
	if out, ok := s.t.ssFor(pid); ok {
		return out
	}
	return listeningOf(s.t.proc, pid, s.t.tree(pid))
}

func (s snapSys) ProcArgs(pid int) [][]string {
	if pid <= 0 {
		return nil
	}
	return procArgs(s.t.proc, s.t.tree(pid))
}

// ShellContext 透传到底层 System（如 realSystem），避免 shareProcs 包一层 snapSys 后丢掉 ctxSys 的取消能力。
func (s snapSys) ShellContext(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
	if sc, ok := s.System.(interface {
		ShellContext(context.Context, string, time.Duration) (string, error)
	}); ok {
		return sc.ShellContext(ctx, cmd, timeout)
	}
	if ctx != nil && ctx.Err() != nil {
		return "", errCanceled
	}
	return s.System.Shell(cmd, timeout)
}

// NginxDumpContext 透传到底层 System，确保 status() 中 nginx -T 也能响应取消。
func (s snapSys) NginxDumpContext(ctx context.Context) (string, error) {
	if nc, ok := s.System.(interface {
		NginxDumpContext(context.Context) (string, error)
	}); ok {
		return nc.NginxDumpContext(ctx)
	}
	if ctx != nil && ctx.Err() != nil {
		return "", errCanceled
	}
	return s.System.NginxDump()
}

// isRealSystem 递归解包 ctxSys / snapSys，判断底层是否为真实宿主机系统实现，
// 避免 ferry-agent serve 包装 ctxSys 后裸写 a.Sys.(realSystem) 恒为 false 而跳过安全校验。
func isRealSystem(sys System) bool {
	for {
		switch s := sys.(type) {
		case realSystem:
			return true
		case ctxSys:
			sys = s.System
		case snapSys:
			sys = s.System
		default:
			return false
		}
	}
}

// shareProcs 这次查看里共用一份进程表（只在真实系统上；测试的假系统不变）；返回恢复原样的函数。
// 只用于只读的查看：部署、启停时进程在变，要读最新的。
func (a *Agent) shareProcs() func() {
	saved := a.Sys
	switch s := a.Sys.(type) {
	case realSystem:
		a.Sys = snapSys{System: s, t: &procTable{proc: "/proc", run: s.Shell}}
	case ctxSys: // 常驻 agent 里：取消照样生效
		if _, ok := s.System.(realSystem); !ok {
			return func() {}
		}
		a.Sys = ctxSys{System: snapSys{System: s.System, t: &procTable{proc: "/proc", run: s.Shell}}, ctx: s.ctx}
	default:
		return func() {}
	}
	return func() { a.Sys = saved }
}

// errCanceled 本机取消了这次查看（常驻 agent 收到取消）。
var errCanceled = errors.New("已取消")

// ctxSys 常驻 agent 里一个请求用的系统：本机取消时，正在运行的命令连子进程一起杀掉，之后的命令不再运行。
type ctxSys struct {
	System
	ctx context.Context
}

func (s ctxSys) Shell(cmd string, timeout time.Duration) (string, error) {
	if sc, ok := s.System.(interface {
		ShellContext(context.Context, string, time.Duration) (string, error)
	}); ok {
		return sc.ShellContext(s.ctx, cmd, timeout)
	}
	if s.ctx.Err() != nil {
		return "", errCanceled
	}
	return s.System.Shell(cmd, timeout)
}

func (s ctxSys) NginxDump() (string, error) {
	if nc, ok := s.System.(interface {
		NginxDumpContext(context.Context) (string, error)
	}); ok {
		return nc.NginxDumpContext(s.ctx)
	}
	if s.ctx.Err() != nil {
		return "", errCanceled
	}
	return s.System.NginxDump()
}

func (s ctxSys) AccessAs(name, path string, flag byte) (bool, error) {
	if ac, ok := s.System.(interface {
		AccessAsContext(context.Context, string, string, byte) (bool, error)
	}); ok {
		return ac.AccessAsContext(s.ctx, name, path, flag)
	}
	if s.ctx.Err() != nil {
		return false, errCanceled
	}
	return s.System.AccessAs(name, path, flag)
}

func (s ctxSys) JavaVersion(java string) (string, error) {
	if jc, ok := s.System.(interface {
		JavaVersionContext(context.Context, string) (string, error)
	}); ok {
		return jc.JavaVersionContext(s.ctx, java)
	}
	if s.ctx.Err() != nil {
		return "", errCanceled
	}
	return s.System.JavaVersion(java)
}

func (s ctxSys) Journal(unit string, n int, since time.Time) []string {
	if jc, ok := s.System.(interface {
		JournalContext(context.Context, string, int, time.Time) []string
	}); ok {
		return jc.JournalContext(s.ctx, unit, n, since)
	}
	if s.ctx.Err() != nil {
		return nil
	}
	return s.System.Journal(unit, n, since)
}

func (s ctxSys) Pipe(cmd string, env []string, stdin io.Reader, stdout io.Writer, timeout time.Duration) error {
	if pc, ok := s.System.(interface {
		PipeContext(context.Context, string, []string, io.Reader, io.Writer, time.Duration) error
	}); ok {
		return pc.PipeContext(s.ctx, cmd, env, stdin, stdout, timeout)
	}
	if s.ctx.Err() != nil {
		return errCanceled
	}
	return s.System.Pipe(cmd, env, stdin, stdout, timeout)
}

func (s ctxSys) Probe(h proto.Health) error {
	if pc, ok := s.System.(interface {
		ProbeContext(context.Context, proto.Health) error
	}); ok {
		return pc.ProbeContext(s.ctx, h)
	}
	if s.ctx.Err() != nil {
		return errCanceled
	}
	return s.System.Probe(h)
}

func (s ctxSys) Sleep(d time.Duration) {
	if d <= 0 || s.ctx.Err() != nil {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-s.ctx.Done():
	case <-timer.C:
	}
}

// canceled 本机已经不要这次的结果了（常驻 agent 收到取消）：长时间的扫描在合适的地方停下。
func (a *Agent) canceled() bool {
	cs, ok := a.Sys.(ctxSys)
	return ok && cs.ctx.Err() != nil
}

// ctxReader 读的时候发现取消了就报错（逐行扫描大文件时停下）。
type ctxReader struct {
	r   io.Reader
	ctx context.Context
}

func (c ctxReader) Read(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, errCanceled
	}
	return c.r.Read(p)
}

// Unwrap 返回被 ctxReader 包装的底层 io.Reader（供 logread 解包 *os.File 实现 O(1) Seek 定位）。
func (c ctxReader) Unwrap() io.Reader { return c.r }

// cancelable r 包一层：常驻 agent 里本机取消时停止读。
func (a *Agent) cancelable(r io.Reader) io.Reader {
	if cs, ok := a.Sys.(ctxSys); ok {
		return ctxReader{r: r, ctx: cs.ctx}
	}
	return r
}

// eachParallel 同时做 n 件互不相干的事（最多 limit 件一起），都做完才返回。
// 其中一件出现内部错误（panic）时，等其余的做完，再在调用方 panic，由 Run 统一处理。
func eachParallel(n, limit int, fn func(i int)) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed any
	sem := make(chan struct{}, limit)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					if failed == nil {
						failed = fmt.Sprintf("%v\n%s", r, debug.Stack())
					}
					mu.Unlock()
				}
			}()
			fn(i)
		}(i)
	}
	wg.Wait()
	if failed != nil {
		panic(failed)
	}
}

// listenAddrs 从 /proc/net/tcp、tcp6 的内容里找出属于这些 socket 的监听地址。
// 同一个端口监听了全部地址（0.0.0.0 / ::）时只写 *:端口，否则列出各个地址；按端口排序。
func listenAddrs(tables [][]byte, inodes map[string]bool) []string {
	hosts := map[int]map[string]bool{}
	for _, b := range tables {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "0A" || !inodes[f[9]] { // 0A = LISTEN
				continue
			}
			hostHex, portHex, ok := strings.Cut(f[1], ":")
			if !ok {
				continue
			}
			port, err := strconv.ParseInt(portHex, 16, 32)
			if err != nil {
				continue
			}
			if hosts[int(port)] == nil {
				hosts[int(port)] = map[string]bool{}
			}
			hosts[int(port)][hexHost(hostHex)] = true
		}
	}
	return formatListen(hosts)
}

// formatListen 端口 → 主机集合 → 排好序的「地址:端口」（同一端口有 * 时只留 *）。
func formatListen(hosts map[int]map[string]bool) []string {
	ports := make([]int, 0, len(hosts))
	for p := range hosts {
		ports = append(ports, p)
	}
	sort.Ints(ports)
	var out []string
	for _, p := range ports {
		if hosts[p]["*"] {
			out = append(out, "*:"+strconv.Itoa(p))
			continue
		}
		hs := make([]string, 0, len(hosts[p]))
		for h := range hosts[p] {
			hs = append(hs, h)
		}
		sort.Strings(hs)
		for _, h := range hs {
			out = append(out, h+":"+strconv.Itoa(p))
		}
	}
	return out
}

// hexHost /proc/net/tcp 里的地址（按 32 位小端存放）→ 127.0.0.1、::1；全 0 写成 *。
func hexHost(h string) string {
	raw, err := hex.DecodeString(h)
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return h
	}
	ip := make(net.IP, len(raw))
	for i := 0; i < len(raw); i += 4 {
		ip[i], ip[i+1], ip[i+2], ip[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	if ip.IsUnspecified() {
		return "*"
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return "[" + ip.String() + "]"
}
