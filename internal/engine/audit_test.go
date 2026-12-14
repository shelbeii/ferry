package engine

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/proto"
)

// 这台电脑上的那份：追加、新的在前、按类型 / 人 / 项目 / 目标筛
func TestLocalAudit(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)

	saveLocalAudit(proto.AuditEntry{Time: time.Now().Add(-time.Hour), Actor: "张三（zs@pc）", Project: "shop", Target: "prod", Kind: "terminal-open", Result: "ok"})
	saveLocalAudit(proto.AuditEntry{Time: time.Now(), Actor: "李四（ls@pc）", Project: "shop", Target: "test", Kind: "file-remove", Object: "/a", Result: "ok"})
	AuditLocal("王五（ww@pc）", "db-exec", "本机 MySQL / shop", "UPDATE t SET a=1", errors.New("拒绝"))

	all, err := LocalAuditLog(proto.AuditQuery{}, "", "")
	if err != nil || len(all) != 3 || all[0].Kind != "db-exec" || all[0].Result != "failed" || all[0].Error != "拒绝" || all[2].Kind != "terminal-open" {
		t.Fatalf("%+v %v", all, err)
	}
	if got, _ := LocalAuditLog(proto.AuditQuery{}, "shop", "prod"); len(got) != 1 || got[0].Kind != "terminal-open" {
		t.Fatalf("按目标：%+v", got)
	}
	if got, _ := LocalAuditLog(proto.AuditQuery{Kind: "file-"}, "", ""); len(got) != 1 {
		t.Fatalf("按类型：%+v", got)
	}
	if got, _ := LocalAuditLog(proto.AuditQuery{Actor: "李四"}, "", ""); len(got) != 1 || got[0].Object != "/a" {
		t.Fatalf("按人：%+v", got)
	}
	if got, _ := LocalAuditLog(proto.AuditQuery{Since: time.Now().Add(-time.Minute)}, "", ""); len(got) != 2 {
		t.Fatalf("按时间：%+v", got)
	}
}

// 改动服务器的 agent 命令：本机也按同样的规则记
func TestAuditOfShared(t *testing.T) {
	if k, _, _, ok := proto.AuditOf("deploy", &proto.Request{Apps: []proto.AppSpec{{Name: "api"}}}); !ok || k != "deploy" {
		t.Fatal(k, ok)
	}
	if _, _, _, ok := proto.AuditOf("status", &proto.Request{}); ok {
		t.Fatal("查看的不记")
	}
}

func TestAuditSnapshotAcrossRotation(t *testing.T) {
	t.Setenv("FERRY_HOME", t.TempDir())
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	old := localAuditRotateAt
	defer func() { localAuditRotateAt = old }()
	localAuditRotateAt = 1
	saveLocalAudit(proto.AuditEntry{Actor: "first"})
	files, err := localAuditSnapshot()
	if err != nil || len(files) != 1 {
		t.Fatal(err)
	}
	defer files.close()
	for _, name := range []string{"second", "third"} {
		saveLocalAudit(proto.AuditEntry{Actor: name})
	}
	b, _ := io.ReadAll(io.NewSectionReader(files[0].f, 0, files[0].size))
	if !strings.Contains(string(b), "first") || strings.Contains(string(b), "second") {
		t.Fatal(string(b))
	}
	all, err := LocalAuditLog(proto.AuditQuery{}, "", "")
	if err != nil || len(all) != 3 || all[0].Actor != "third" || all[2].Actor != "first" {
		t.Fatal(all, err)
	}
}

func BenchmarkAuditFirstPage(b *testing.B) {
	for _, n := range []int{40000, 400000} {
		for _, kind := range []string{"", "file-"} {
			b.Run(fmt.Sprintf("%d/%s", n, kind), func(b *testing.B) {
				b.Setenv("FERRY_HOME", b.TempDir())
				appdir.Reset()
				b.Cleanup(appdir.Reset)
				old := localAuditRotateAt
				defer func() { localAuditRotateAt = old }()
				localAuditRotateAt = 1 << 30
				f, err := os.Create(localAuditPath())
				if err != nil {
					b.Fatal(err)
				}
				w := bufio.NewWriter(f)
				for i := range n {
					if i%10 == 0 {
						fmt.Fprintln(w, `{"kind":"file-read"}`)
					} else {
						fmt.Fprintln(w, `{"kind":"tty"}`)
					}
				}
				w.Flush()
				f.Close()
				before, err := os.Stat(localAuditPath())
				if err != nil {
					b.Fatal(err)
				}
				var elapsed []int64
				done := make(chan struct{})
				stop := make(chan struct{})
				go func() {
					defer close(done)
					for {
						select {
						case <-stop:
							return
						default:
						}
						kind := "tty"
						if len(elapsed)%10 == 0 {
							kind = "file-write"
						}
						start := time.Now()
						saveLocalAudit(proto.AuditEntry{Kind: kind, Actor: "bench", Time: start, Detail: "audit append while reading"})
						elapsed = append(elapsed, time.Since(start).Nanoseconds())
						time.Sleep(2 * time.Millisecond)
					}
				}()
				for b.Loop() {
					if rows, err := LocalAuditLog(proto.AuditQuery{Kind: kind, Limit: 50}, "", ""); err != nil || len(rows) != 50 {
						b.Fatal(err)
					}
				}
				close(stop)
				<-done
				sort.Slice(elapsed, func(i, j int) bool { return elapsed[i] < elapsed[j] })
				if st, err := os.Stat(localAuditPath()); err != nil || st.Size() <= before.Size() {
					b.Fatal("missing appended records", err)
				}
				b.ReportMetric(float64(len(elapsed)), "samples")
				if len(elapsed) > 0 {
					b.ReportMetric(float64(elapsed[(len(elapsed)-1)*95/100])/1e3, "append-p95-us")
				}
			})
		}
	}
}
