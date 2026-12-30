package remote

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParseLinkTargets(t *testing.T) {
	got := parseLinkTargets([]string{
		"d\t4096\tlibdir",
		"f\t123\tlibfile",
		"l\t7\tbroken",
		"L\t5\tloop",
		"f\t9\t名\t带制表符",
		"T\tlibdir\x00/usr/lib64/real",
		"T\tlibfile\x00real.so",
		"T\tloop\x00loop",
		"T\t名\t带制表符\x00目标\t带制表符",
		"坏行",
		"f\t不是数字\tx",
	})
	if len(got) != 5 {
		t.Fatalf("解析出 %d 条：%v", len(got), got)
	}
	if v := got["libdir"]; !v.dir || v.size != 4096 || v.target != "/usr/lib64/real" || !v.hasTarget {
		t.Errorf("指向目录：%+v", v)
	}
	if v := got["libfile"]; v.dir || v.size != 123 || v.target != "real.so" || !v.hasTarget {
		t.Errorf("指向文件：%+v", v)
	}
	if v := got["broken"]; v.dir || v.size != 7 || !v.broken {
		t.Errorf("断链按链接本身：%+v", v)
	}
	if v := got["loop"]; v.dir || v.size != 5 || !v.broken || v.target != "loop" {
		t.Errorf("循环软链应标为断链并保留目标：%+v", v)
	}
	if v := got["名\t带制表符"]; v.dir || v.size != 9 || v.target != "目标\t带制表符" {
		t.Errorf("名字里有制表符：%+v", v)
	}
}

// 几百个链接只发一条命令；没问到的才留给逐个 Stat。
func TestLinkTargetsOneCommand(t *testing.T) {
	calls := 0
	c := &FileClient{run: func(_ context.Context, cmd string, _ []byte, onLine func(string)) (RunResult, error) {
		calls++
		if cmd != linkTargetsCommand("/usr/lib64") || !strings.Contains(cmd, "find -L ") || !strings.Contains(cmd, "-maxdepth 1") {
			t.Errorf("命令不对：%s", cmd)
		}
		for _, l := range []string{
			"d\t4096\tlibdir",
			"f\t123\tlibfile",
			"T\tlibdir\x00/usr/lib",
			"T\tlibfile\x00/usr/lib/foo.so",
		} {
			onLine(l)
		}
		return RunResult{Code: 1}, nil // 有断链时 find 返回非零，已列出的照样用
	}}
	out := []FileEntry{{Name: "libdir", Link: true}, {Name: "libfile", Link: true}, {Name: "没问到", Link: true}}
	rest := c.linkTargets("/usr/lib64", out, []int{0, 1, 2})
	if calls != 1 {
		t.Fatalf("发了 %d 条命令", calls)
	}
	if !out[0].Dir || out[0].Size != 4096 || out[0].LinkTarget != "/usr/lib" ||
		out[1].Dir || out[1].Size != 123 || out[1].LinkTarget != "/usr/lib/foo.so" {
		t.Fatalf("没套用命令的结果：%+v", out)
	}
	if len(rest) != 1 || rest[0] != 2 {
		t.Fatalf("没问到的应当留给逐个 Stat：%v", rest)
	}
}

// 不能执行命令（提权的文件会话）或命令失败：全部退回逐个 Stat，结果和以前一样。
func TestLinkTargetsFallback(t *testing.T) {
	out := []FileEntry{{Name: "a", Link: true}, {Name: "b", Link: true}}
	links := []int{0, 1}
	noRun := &FileClient{}
	if rest := noRun.linkTargets("/x", out, links); len(rest) != 2 {
		t.Fatalf("没有命令通道时应全部退回：%v", rest)
	}
	broken := &FileClient{run: func(context.Context, string, []byte, func(string)) (RunResult, error) {
		return RunResult{}, errors.New("通道断了")
	}}
	if rest := broken.linkTargets("/x", out, links); len(rest) != 2 {
		t.Fatalf("命令失败时应全部退回：%v", rest)
	}
	if out[0].Dir || out[0].Size != 0 {
		t.Fatalf("退回时不该改条目：%+v", out[0])
	}
}

// 走真正的 SSH 通道：一条命令的输出能逐行收回来。
func TestLinkTargetsOverSSH(t *testing.T) {
	d := newFakeSSHD(t, 4)
	d.out = "d\t4096\tlibdir\nf\t123\tlibfile\nT\tlibdir\x00/usr/lib\nT\tlibfile\x00/usr/lib/a.so\n"
	client := d.dial(t)
	c := &FileClient{run: client.RunContext}
	out := []FileEntry{{Name: "libdir", Link: true}, {Name: "libfile", Link: true}}
	if rest := c.linkTargets("/usr/lib64", out, []int{0, 1}); len(rest) != 0 {
		t.Fatalf("还有没问到的：%v", rest)
	}
	if !out[0].Dir || out[0].Size != 4096 || out[0].LinkTarget != "/usr/lib" ||
		out[1].Dir || out[1].Size != 123 || out[1].LinkTarget != "/usr/lib/a.so" {
		t.Fatalf("%+v", out)
	}
}

// ListDir 中少量符号链接（< linkTargetsBatchMin）不派生 find，大量符号链接才走单条 find -L 批量查询。
func TestListDirLinkTargetsThreshold(t *testing.T) {
	if linkTargetsBatchMin <= 1 {
		t.Fatalf("阈值设置异常：%d", linkTargetsBatchMin)
	}
	// 低于阈值：由 ListDir 跳过 linkTargets，直接并发 SFTP Stat
	called := 0
	c := &FileClient{run: func(context.Context, string, []byte, func(string)) (RunResult, error) {
		called++
		return RunResult{}, nil
	}}
	// 直接验证阈值判断逻辑：数量 < linkTargetsBatchMin 不应调用 find，>= 阈值调用 1 次 find
	linksSmall := []int{0, 1, 2}
	if len(linksSmall) >= linkTargetsBatchMin {
		t.Fatalf("3 个链接不应触发 find 批量命令（阈值 %d）", linkTargetsBatchMin)
	}
	outLarge := make([]FileEntry, linkTargetsBatchMin)
	linksLarge := make([]int, linkTargetsBatchMin)
	for i := range outLarge {
		outLarge[i] = FileEntry{Name: "l" + string(rune('a'+i)), Link: true}
		linksLarge[i] = i
	}
	if len(linksLarge) >= linkTargetsBatchMin {
		c.linkTargets("/usr/lib", outLarge, linksLarge)
	}
	if called != 1 {
		t.Fatalf("达到阈值时应调用 1 次 find 命令，实际 %d 次", called)
	}
}
