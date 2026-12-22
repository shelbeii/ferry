package remote

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func testPipeSFTP(t *testing.T, dir string) (*Pipe, net.Conn) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server, err := sftp.NewServer(serverConn, sftp.WithServerWorkingDirectory(dir))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = server.Serve()
		close(done)
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
		_ = server.Close()
	})
	p := &Pipe{
		In:      clientConn,
		Out:     clientConn,
		done:    done,
		closeFn: func() error { return clientConn.Close() },
	}
	return p, serverConn
}

func TestFilesOverPipePooledSurvivesRequestCancel(t *testing.T) {
	origGrace := pipeCancelGrace
	pipeCancelGrace = 40 * time.Millisecond
	t.Cleanup(func() { pipeCancelGrace = origGrace })

	remoteDir := t.TempDir()
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(remoteDir, "treesync.env"), []byte("KEY=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	localUpload := filepath.Join(localDir, "upload.env")
	if err := os.WriteFile(localUpload, []byte("NEW=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Pooled 会话：首个请求（ListDir）结束并 cancel(req1Ctx) 后，等待超过 pipeCancelGrace，
	// 管道仍保持存活，后续 PreviewFile 与 UploadTree 均应直接成功，不会报 connection lost。
	pPooled, _ := testPipeSFTP(t, remoteDir)
	req1Ctx, cancel1 := context.WithCancel(context.Background())
	fc, closePooled, err := FilesOverPipePooled(req1Ctx, pPooled)
	if err != nil {
		t.Fatalf("FilesOverPipePooled failed: %v", err)
	}
	defer closePooled()

	if _, entries, err := fc.ListDirContext(req1Ctx, "."); err != nil || len(entries) != 1 {
		t.Fatalf("first ListDir failed: entries=%d err=%v", len(entries), err)
	}
	// 模拟 ferry serve 请求 1 结束时的 cancel()
	cancel1()
	time.Sleep(150 * time.Millisecond)

	if !fc.Alive() {
		t.Fatal("pooled sudo SFTP should stay alive after first request ctx is canceled")
	}
	if prev, err := fc.PreviewFile(context.Background(), "treesync.env"); err != nil || prev.Content != "KEY=1\n" {
		t.Fatalf("subsequent PreviewFile after req1 cancel failed: prev=%+v err=%v", prev, err)
	}
	if err := fc.UploadTree(context.Background(), []string{localUpload}, ".", true, nil); err != nil {
		t.Fatalf("subsequent UploadTree after req1 cancel failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(remoteDir, "upload.env"))
	if err != nil || string(got) != "NEW=2\n" {
		t.Fatalf("uploaded content mismatch: got=%q err=%v", string(got), err)
	}

	// 2. 一次性会话（FilesOverPipe）：ctx 取消并在宽限期后应自动关闭管道且 Alive() 变为 false。
	pOneShot, _ := testPipeSFTP(t, remoteDir)
	oneCtx, cancelOne := context.WithCancel(context.Background())
	fcOne, closeOne, err := FilesOverPipe(oneCtx, pOneShot)
	if err != nil {
		t.Fatalf("FilesOverPipe failed: %v", err)
	}
	defer closeOne()
	cancelOne()
	deadline := time.Now().Add(time.Second)
	for fcOne.Alive() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if fcOne.Alive() {
		t.Fatal("one-shot FilesOverPipe should close and mark Alive=false after ctx cancel + grace period")
	}
}

func TestFilesOverPipePooledDetectsRemoteDeathAndExistsRemoteErrors(t *testing.T) {
	remoteDir := t.TempDir()
	p, serverConn := testPipeSFTP(t, remoteDir)
	fc, closeFn, err := FilesOverPipePooled(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	if !fc.Alive() {
		t.Fatal("expected pooled FileClient to start alive")
	}
	// 模拟远端 sftp-server 意外退出
	_ = serverConn.Close()
	deadline := time.Now().Add(time.Second)
	for fc.Alive() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if fc.Alive() {
		t.Fatal("expected Alive() to flip false when remote sftp-server dies")
	}
	// ExistsRemote 遇到连接断开必须报错，不能静默吞错当成文件不存在
	if _, err := fc.ExistsRemote(context.Background(), []string{"treesync.env"}); err == nil {
		t.Fatal("expected ExistsRemote to return connection error on dead SFTP pipe, got nil")
	}
}
