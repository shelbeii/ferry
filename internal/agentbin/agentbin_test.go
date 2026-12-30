package agentbin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestStatOpenGetFromAgentDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FERRY_AGENT_DIR", dir)

	payload1 := bytes.Repeat([]byte("ferry-agent-v1-payload\n"), 4096)
	p := filepath.Join(dir, "ferry-agent-linux-amd64")
	if err := os.WriteFile(p, payload1, 0o600); err != nil {
		t.Fatal(err)
	}
	want1 := sha256.Sum256(payload1)
	wantHex1 := hex.EncodeToString(want1[:])

	m1, err := Stat("amd64")
	if err != nil {
		t.Fatalf("Stat 失败：%v", err)
	}
	if m1.Arch != "amd64" || m1.Size != int64(len(payload1)) || m1.SHA256 != wantHex1 {
		t.Fatalf("Stat 结果不符合预期：%+v", m1)
	}

	rc, om1, err := Open("amd64")
	if err != nil {
		t.Fatalf("Open 失败：%v", err)
	}
	got1, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll 失败：%v", err)
	}
	if om1.SHA256 != wantHex1 || om1.Size != int64(len(payload1)) || !bytes.Equal(got1, payload1) {
		t.Fatalf("Open 读取结果不一致：meta=%+v len=%d", om1, len(got1))
	}

	// FERRY_AGENT_DIR 下的文件更新后必须立即生效，不得命中缓存
	payload2 := bytes.Repeat([]byte("ferry-agent-v2-updated\n"), 512)
	if err := os.WriteFile(p, payload2, 0o600); err != nil {
		t.Fatal(err)
	}
	want2 := sha256.Sum256(payload2)
	wantHex2 := hex.EncodeToString(want2[:])

	m2, err := Stat("amd64")
	if err != nil {
		t.Fatalf("更新后 Stat 失败：%v", err)
	}
	if m2.Size != int64(len(payload2)) || m2.SHA256 != wantHex2 {
		t.Fatalf("FERRY_AGENT_DIR 不应缓存旧结果：got=%+v want=%s", m2, wantHex2)
	}

	b2, err := Get("amd64")
	if err != nil {
		t.Fatalf("Get 失败：%v", err)
	}
	if b2.SHA256 != wantHex2 || !bytes.Equal(b2.Data, payload2) {
		t.Fatalf("Get 内容不一致：sha=%s len=%d", b2.SHA256, len(b2.Data))
	}
}

func TestInvalidAndMissingArch(t *testing.T) {
	t.Setenv("FERRY_AGENT_DIR", t.TempDir())
	for _, bad := range []string{"", "../amd64", `a\b`} {
		if _, err := Stat(bad); err == nil {
			t.Fatalf("非法架构 %q 应报错", bad)
		}
		if _, _, err := Open(bad); err == nil {
			t.Fatalf("Open 非法架构 %q 应报错", bad)
		}
	}
	if _, err := Stat("riscv64"); err == nil {
		t.Fatal("缺失架构应报错")
	}
}

func TestEmbeddedStatDoesNotPinWholeBinaryInHeap(t *testing.T) {
	t.Setenv("FERRY_AGENT_DIR", "")
	// 若本机已构建并内嵌了真实 agent，验证 Stat 并发安全且不在堆上常驻整包副本
	metaCache.Delete("ferry-agent-linux-amd64")

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	var wg sync.WaitGroup
	results := make([]*Meta, 8)
	errs := make([]error, 8)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = Stat("amd64")
		}(i)
	}
	wg.Wait()

	if errs[0] != nil {
		t.Skipf("当前构建未内嵌 amd64 agent，跳过内嵌堆占用验证：%v", errs[0])
	}
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("并发 Stat[%d] 失败：%v", i, errs[i])
		}
		if results[i].SHA256 != results[0].SHA256 || results[i].Size != results[0].Size {
			t.Fatalf("并发 Stat[%d] 结果不一致：%+v vs %+v", i, results[i], results[0])
		}
	}

	// 验证返回副本的外部修改不会污染缓存
	origSHA := results[0].SHA256
	results[0].SHA256 = "mutated"
	again, err := Stat("amd64")
	if err != nil || again.SHA256 != origSHA {
		t.Fatalf("Stat 缓存被外部修改污染：got=%+v err=%v", again, err)
	}

	// Open 流式读取应与 Stat 元数据严格一致
	rc, openMeta, err := Open("amd64")
	if err != nil {
		t.Fatalf("内嵌 Open 失败：%v", err)
	}
	n, sum, err := hashReader(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("流式哈希失败：%v", err)
	}
	if n != again.Size || sum != again.SHA256 || openMeta.SHA256 != again.SHA256 {
		t.Fatalf("Open 流与 Stat 不一致：n=%d/%d sum=%s/%s", n, again.Size, sum, again.SHA256)
	}

	runtime.GC()
	runtime.ReadMemStats(&after)
	if again.Size > 4<<20 {
		// 即使内嵌 agent 超过 20 MB，Stat+Open 完成后堆净增长也应远小于单份二进制大小
		var delta int64
		if after.HeapAlloc > before.HeapAlloc {
			delta = int64(after.HeapAlloc - before.HeapAlloc)
		}
		if delta > again.Size/2 {
			t.Fatalf("Stat/Open 不应在堆上常驻整包二进制：agent=%.2fMB, heapDelta=%.2fMB",
				float64(again.Size)/(1<<20), float64(delta)/(1<<20))
		}
		t.Logf("内嵌 amd64 agent=%.2f MB，并发 Stat + 流式 Open 后堆净增=%.3f MB",
			float64(again.Size)/(1<<20), float64(delta)/(1<<20))
	}
}
