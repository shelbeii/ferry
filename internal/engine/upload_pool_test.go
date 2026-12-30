package engine

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/ssh"

	"github.com/captain/ferry/internal/agentbin"
	"github.com/captain/ferry/internal/remote"
)

func startTinySSH(t *testing.T) (*net.TCPAddr, ssh.PublicKey) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					ch.Reject(ssh.UnknownChannelType, "")
				}
			}(nc)
		}
	}()
	return ln.Addr().(*net.TCPAddr), signer.PublicKey()
}

func TestUploadPreflightFailureReturnsActiveConnection(t *testing.T) {
	addr, key := startTinySSH(t) // 主连接允许登录但不提供 SFTP
	dial := func() *remote.Client {
		c, err := remote.Dial(remote.Options{Host: "127.0.0.1", Port: addr.Port, User: "root", Auth: "password",
			Password: func() (string, error) { return "p", nil }, HostKey: ssh.FingerprintSHA256(key), Timeout: 3 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	primary, extra := dial(), dial()
	cn := &conn{c: primary, uploadPool: []*remote.Client{extra}}
	defer cn.closeUploadPool()
	clients := cn.takeUploadExtras(1)
	if len(clients) != 1 || len(cn.uploadActive) != 1 {
		t.Fatal("not borrowed")
	}
	err := remote.UploadParallelWithOptions(t.Context(), primary, remote.UploadOptions{Extra: clients, OnExtraDone: cn.releaseUploadExtra}, nil, nil, nil)
	if err == nil || len(cn.uploadActive) != 0 || len(cn.uploadPool) != 1 || cn.uploadPool[0] != extra {
		t.Fatalf("err=%v active=%d idle=%d", err, len(cn.uploadActive), len(cn.uploadPool))
	}
}

func TestConnUploadPoolReuseIdleAndPorts(t *testing.T) {
	addr, key := startTinySSH(t)
	dial := func() *remote.Client {
		c, err := remote.Dial(remote.Options{
			Host:     "127.0.0.1",
			Port:     addr.Port,
			User:     "root",
			Auth:     "password",
			Password: func() (string, error) { return "p", nil },
			HostKey:  ssh.FingerprintSHA256(key),
			Timeout:  3 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	primary := dial()
	defer primary.Close()
	ex1 := dial()
	ex2 := dial()

	cn := &conn{c: primary, uploadPoolIdle: 80 * time.Millisecond}
	cn.trackUploadExtra(ex1)
	cn.trackUploadExtra(ex2)

	// 活跃期间 uploadExtraLocalPorts 应返回全部额外连接端口
	if ports := cn.uploadExtraLocalPorts(); len(ports) != 2 {
		t.Fatalf("活跃额外连接端口应为 2 个，实际 %v", ports)
	}

	// 归还时 keep=true 缓存在池里；keep=false 直接关闭
	cn.releaseUploadExtra(ex1, true)
	cn.releaseUploadExtra(ex2, false)
	if ex2.Alive() {
		t.Fatal("keep=false 的连接应立即关闭")
	}
	if !ex1.Alive() {
		t.Fatal("keep=true 的连接应保持存活供复用")
	}
	if ports := cn.uploadExtraLocalPorts(); len(ports) != 1 || ports[0] != ex1.LocalPort() {
		t.Fatalf("缓存中的额外连接应被 uploadExtraLocalPorts 识别：%v", ports)
	}

	// 下次上传 0 握手直接取回 ex1
	got := cn.takeUploadExtras(2)
	if len(got) != 1 || got[0] != ex1 {
		t.Fatalf("应复用 ex1，实际 %v", got)
	}
	// 再次归还并等待空闲超时自动关闭
	cn.releaseUploadExtra(ex1, true)
	deadline := time.Now().Add(time.Second)
	for ex1.Alive() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if ex1.Alive() {
		t.Fatal("空闲超时后缓存的额外上传连接应自动关闭")
	}

	// conn.close 也必须关闭缓存的额外连接
	ex3 := dial()
	cn.uploadPoolIdle = time.Minute
	cn.trackUploadExtra(ex3)
	cn.releaseUploadExtra(ex3, true)
	cn.close()
	if ex3.Alive() {
		t.Fatal("conn.close 应关闭缓存的额外上传连接")
	}
}

// TestEnrichSSHReportRecognizesCurrentConnUploadAndSpeedExtras 验证当前连接的并行上传与网络测速辅助连接
// 通过真实 enrichSSHReport 路径能直接归类为 ferry-pool（本机 Ferry），不会误落入「同 IP 其他设备」或「本机其他进程」。
func TestEnrichSSHReportRecognizesCurrentConnUploadAndSpeedExtras(t *testing.T) {
	addr, key := startTinySSH(t)
	dial := func() *remote.Client {
		c, err := remote.Dial(remote.Options{
			Host:     "127.0.0.1",
			Port:     addr.Port,
			User:     "root",
			Auth:     "password",
			Password: func() (string, error) { return "p", nil },
			HostKey:  ssh.FingerprintSHA256(key),
			Timeout:  3 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}

	primary := dial()
	upEx := dial()
	spEx := dial()

	cn := &conn{c: primary, uploadPoolIdle: time.Minute}
	defer cn.closeUploadPool()
	cn.trackUploadExtra(upEx)
	cn.releaseUploadExtra(upEx, true)
	cn.trackSpeedExtra(spEx)
	defer cn.untrackSpeedExtras([]*remote.Client{spEx})

	// 即使本机 TCP 反查返回空表，只要端口已登记在当前连接的 uploadPool / speedActive，仍应准确归类为 ferry-pool
	origLookup := localTCPLookup
	localTCPLookup = func(string, int) (map[int]localTCPProc, bool) {
		return map[int]localTCPProc{}, true
	}
	t.Cleanup(func() { localTCPLookup = origLookup })

	s := &session{conn: cn}
	rep := &SSHReport{
		Priv: "root",
		Me:   "root",
		Now:  time.Now().Unix(),
		Sessions: []SSHSession{
			{PID: 100, User: "root", From: "10.92.2.1", FromPort: primary.LocalPort(), Kind: "ferry", Self: true},
			{PID: 200, User: "root", From: "10.92.2.1", FromPort: upEx.LocalPort(), Kind: "sftp", Kick: true},
			{PID: 300, User: "root", From: "10.92.2.1", FromPort: spEx.LocalPort(), Kind: "sftp", Kick: true},
		},
	}
	enrichSSHReport(s, rep, map[int]int{})

	by := map[int]SSHSession{}
	for _, item := range rep.Sessions {
		by[item.PID] = item
	}
	if got := by[200]; got.Origin != "ferry-pool" || got.OriginLabel != "本机 Ferry（并行上传）" {
		t.Fatalf("当前连接的并行上传连接归属识别错误：%+v", got)
	}
	if got := by[300]; got.Origin != "ferry-pool" || got.OriginLabel != "本机 Ferry（网络测速）" {
		t.Fatalf("当前连接的网络测速连接归属识别错误：%+v", got)
	}

	// untrackSpeedExtras 后端口应立即移除
	cn.untrackSpeedExtras([]*remote.Client{spEx})
	if ports := cn.speedExtraLocalPorts(); len(ports) != 0 {
		t.Fatalf("untrackSpeedExtras 后不应残留测速端口：%v", ports)
	}
}

func TestCompressAgentZstdAndGzip(t *testing.T) {
	// 若本机已构建真实 agent 二进制则直接实测，否则使用可压缩载荷验证往返正确性
	var raw []byte
	if b, err := os.ReadFile(filepath.Join("..", "agentbin", "bin", "ferry-agent-linux-amd64")); err == nil && len(b) > 0 {
		raw = b
	} else {
		raw = bytes.Repeat([]byte("ferry-agent-binary-sample-block-0123456789\n"), 20000)
	}
	sum := sha256.Sum256(raw)
	sha := hex.EncodeToString(sum[:])

	zData, zExt, zLabel := compressAgent("amd64", sha, "zstd", raw)
	if zExt != ".zst" || zLabel != "，已压缩（zstd）" {
		t.Fatalf("zstd 结果异常：ext=%q label=%q", zExt, zLabel)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	zPlain, err := dec.DecodeAll(zData, nil)
	if err != nil || !bytes.Equal(zPlain, raw) {
		t.Fatalf("zstd 解压后内容不一致：err=%v len=%d/%d", err, len(zPlain), len(raw))
	}

	gData, gExt, gLabel := compressAgent("amd64", sha, "gzip", raw)
	if gExt != ".gz" || gLabel != "，已压缩" {
		t.Fatalf("gzip 结果异常：ext=%q label=%q", gExt, gLabel)
	}
	gr, err := gzip.NewReader(bytes.NewReader(gData))
	if err != nil {
		t.Fatal(err)
	}
	gPlain, err := io.ReadAll(gr)
	gr.Close()
	if err != nil || !bytes.Equal(gPlain, raw) {
		t.Fatalf("gzip 解压后内容不一致：err=%v len=%d/%d", err, len(gPlain), len(raw))
	}

	if len(zData) >= len(gData) {
		t.Fatalf("zstd 压缩体积（%d）应小于 gzip（%d）", len(zData), len(gData))
	}
	t.Logf("agent 压缩对比：原始 %.2f MB → gzip %.2f MB → zstd %.2f MB（再减 %.1f%%）",
		float64(len(raw))/(1<<20), float64(len(gData))/(1<<20), float64(len(zData))/(1<<20),
		(1-float64(len(zData))/float64(len(gData)))*100)
}

func TestCompressedAgentCacheSingleflightAndTTL(t *testing.T) {
	c := &compressedAgentCache{ttl: 80 * time.Millisecond}
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	results := make([][]byte, 6)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = c.getOrCompute("amd64|sha|zstd", func() []byte {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return []byte("compressed-payload")
			})
		}(i)
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("并发请求应合并为 1 次压缩，实际 %d 次", got)
	}
	for i, r := range results {
		if string(r) != "compressed-payload" {
			t.Fatalf("并发返回[%d]异常：%q", i, string(r))
		}
	}

	// TTL 内命中并续期
	time.Sleep(45 * time.Millisecond)
	if got, ok := c.get("amd64|sha|zstd"); !ok || string(got) != "compressed-payload" {
		t.Fatalf("TTL 内应命中缓存：ok=%v got=%q", ok, string(got))
	}
	time.Sleep(45 * time.Millisecond)
	if _, ok := c.get("amd64|sha|zstd"); !ok {
		t.Fatal("续期后仍在 TTL 内，不应提前过期")
	}

	// 超过 TTL 空闲后应自动释放
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		_, exists := c.entries["amd64|sha|zstd"]
		c.mu.Unlock()
		if !exists {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("空闲超过 TTL 后压缩缓存应自动释放")
}

func TestPrepareAgentUploadPayloadStreaming(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FERRY_AGENT_DIR", dir)
	raw := bytes.Repeat([]byte("ferry-stream-agent-block-abcdefghij0123456789\n"), 8000)
	if err := os.WriteFile(filepath.Join(dir, "ferry-agent-linux-amd64"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := agentbin.Stat("amd64")
	if err != nil {
		t.Fatal(err)
	}

	zData, zExt, zLabel, zMeta, err := prepareAgentUploadPayload("amd64", meta, "zstd")
	if err != nil || zExt != ".zst" || zLabel != "，已压缩（zstd）" || zMeta.SHA256 != meta.SHA256 {
		t.Fatalf("zstd 流式准备失败：err=%v ext=%q label=%q", err, zExt, zLabel)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	plain, err := dec.DecodeAll(zData, nil)
	if err != nil || !bytes.Equal(plain, raw) {
		t.Fatalf("zstd 流式解压校验失败：err=%v len=%d/%d", err, len(plain), len(raw))
	}

	rawData, rawExt, rawLabel, rawMeta, err := prepareAgentUploadPayload("amd64", meta, "")
	if err != nil || rawExt != "" || rawLabel != "" || rawMeta.SHA256 != meta.SHA256 || !bytes.Equal(rawData, raw) {
		t.Fatalf("无压缩回退失败：err=%v ext=%q len=%d/%d", err, rawExt, len(rawData), len(raw))
	}
}
