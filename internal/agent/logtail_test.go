package agent

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

// 从末尾往前读和从头读到尾的结果一样（有没有结尾换行、行数够不够、跨块、空行）
func TestTailEndSameAsTailLines(t *testing.T) {
	dir := t.TempDir()
	rnd := rand.New(rand.NewSource(1))
	cases := []string{"", "\n", "one", "one\n", "a\nb", "a\nb\n", "\n\n\n", "a\r\nb\r\n"}
	for i := 0; i < 30; i++ {
		var b strings.Builder
		lines := rnd.Intn(3000)
		for j := 0; j < lines; j++ {
			b.WriteString(strings.Repeat("x", rnd.Intn(200)))
			fmt.Fprintf(&b, " %d", j)
			if j < lines-1 || rnd.Intn(2) == 0 {
				b.WriteByte('\n')
			}
		}
		cases = append(cases, b.String())
	}
	for i, c := range cases {
		p := filepath.Join(dir, fmt.Sprintf("f%d.log", i))
		os.WriteFile(p, []byte(c), 0o644)
		for _, n := range []int{1, 2, 3, 300, 5000} {
			want := tailLines(strings.NewReader(c), n)
			f, _ := os.Open(p)
			got := tailOpenFile(f, n)
			f.Close()
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("文件 %d、n=%d：得到 %d 行（截断 %v），应为 %d 行（截断 %v）", i, n, len(got.Lines), got.Truncated, len(want.Lines), want.Truncated)
			}
		}
	}
}

// 大文件只读末尾：不用从头读
func TestTailEndReadsOnlyTheEnd(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200000; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	r := &countingReaderAt{s: b.String()}
	got := tailEnd(r, int64(len(r.s)), 3)
	if strings.Join(got.Lines, "|") != "line 199997|line 199998|line 199999" || !got.Truncated {
		t.Fatalf("%+v", got)
	}
	if r.read > 200<<10 {
		t.Fatalf("读了 %d 字节", r.read)
	}
}

type countingReaderAt struct {
	s    string
	read int
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n := copy(p, c.s[off:])
	c.read += n
	return n, nil
}

// logtail 查看当前运行日志时只读当前目录元数据，即使存在不可读/大量归档版本目录也不应受影响；
// 且 swlogs 读独立日志文件可突破 256KB 截断上限。
func TestLogTailCurrentSkipsArchivedReleasesAndSwLogsLargeFile(t *testing.T) {
	f := newFake(t)
	s := logApp()
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Job": []byte("v1")})); r.code != 0 {
		t.Fatalf("v1：\n%s", r.dump())
	}
	writeLog(t, f, "Job", "logs/app.log", "line-a\nline-b\nline-c\n")

	// logtail 查当前运行的日志文件：直接读取成功，且支持 AroundOffset
	r := exec1(t, f, "logtail", &proto.Request{
		Apps:         []proto.AppSpec{s},
		LogFile:      "logs/app.log",
		AroundOffset: int64(len("line-a\n")),
		Lines:        10,
	})
	if r.code != 0 {
		t.Fatalf("logtail AroundOffset 失败：%s", r.dump())
	}
	// swlogs 读 >300KB 日志文件末尾 500 行（超出旧 tailFile 256KB 限制）
	logDir := t.TempDir()
	bigLog := filepath.Join(logDir, "redis.log")
	var b strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&b, "2026-11-28 line %05d %s\n", i, strings.Repeat("x", 80))
	}
	os.WriteFile(bigLog, []byte(b.String()), 0o644)

	ferryDir := t.TempDir()
	in := proto.SoftwareInstance{Name: "redis", Kind: "redis", Dir: logDir, Unit: "ferry-redis.service", Logs: []string{bigLog}}
	a := &Agent{Sys: f, Out: &strings.Builder{}, req: &proto.Request{Root: f.root, FerryDir: ferryDir}, instanceLookup: func(name string) (*proto.SoftwareInstance, error) {
		if name == "redis" {
			return &in, nil
		}
		return nil, os.ErrNotExist
	}}
	os.MkdirAll(a.swDir(), 0o755)
	raw, _ := json.Marshal(in)
	os.WriteFile(a.instFile("redis"), raw, 0o644)

	r2 := execConfigured(t, a, "swlogs", &proto.Request{FerryDir: ferryDir, Instance: "redis", LogMain: true, Lines: 4000})
	var lt proto.LogText
	if r2.code != 0 || json.Unmarshal(r2.result.Data, &lt) != nil {
		t.Fatalf("swlogs 失败：%s", r2.dump())
	}
	if len(lt.Lines) != 4000 || !lt.Truncated || !strings.Contains(lt.Lines[3999], "05000") {
		t.Fatalf("swlogs 应完整读到 4000 行（>350KB）：len=%d trunc=%v last=%q", len(lt.Lines), lt.Truncated, lt.Lines[len(lt.Lines)-1])
	}
}

func TestCountArchivedRunsMatchesArchivedRuns(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, req: &proto.Request{Root: f.root}}
	app, rel := "Job", id1
	// 场景1：空目录
	if n := a.countArchivedRuns(app, rel); n != 0 {
		t.Fatalf("空目录应为 0，实际 %d", n)
	}
	// 场景2：runMetas + logsDir(.json + .pending-dir + 无效文件名)
	os.MkdirAll(a.releaseDir(app, rel), 0o755)
	os.MkdirAll(a.verMetaDir(app, rel), 0o755)
	os.MkdirAll(a.logsDir(app, rel), 0o755)
	a.writeRunMeta(app, rel, proto.LogRun{ID: "20261128-010000", Dir: "."})
	os.WriteFile(filepath.Join(a.logsDir(app, rel), "20261128-020000.json"), []byte(`{"id":"20261128-020000"}`), 0o644)
	os.MkdirAll(filepath.Join(a.logsDir(app, rel), ".pending-20261128-030000"), 0o755)
	os.WriteFile(filepath.Join(a.logsDir(app, rel), ".pending-20261128-030000", ".meta.json"), []byte(`{"id":"20261128-030000"}`), 0o644)
	os.WriteFile(filepath.Join(a.logsDir(app, rel), "ignored.txt"), []byte("x"), 0o644)

	want := len(a.archivedRuns(app, rel))
	got := a.countArchivedRuns(app, rel)
	if got != want || got != 3 {
		t.Fatalf("countArchivedRuns=%d，archivedRuns=%d（应为 3）", got, want)
	}
}
