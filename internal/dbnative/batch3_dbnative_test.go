package dbnative

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

func TestBatch3PGPassFileAndFilter(t *testing.T) {
	work := t.TempDir()
	e := proto.DBEndpoint{Host: "10.0.0.2", Port: 5432, User: "pg:user", Password: `p@ss:w\rd`}
	p, err := pgPassFile(work, "source.pgpass", e)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := `10.0.0.2:5432:*:pg\:user:p@ss\:w\\rd` + "\n"
	if string(b) != want {
		t.Fatalf("pgpass 内容不符：\ngot:  %q\nwant: %q", string(b), want)
	}
	if filepath.Dir(p) != work {
		t.Fatalf("pgpass 路径不在 work 内：%s", p)
	}

	tr := transfer{spec: proto.DBTransfer{
		Source: proto.DBEndpoint{Password: "s3cr3t!"},
		Target: proto.DBEndpoint{Password: "t@rg3t#"},
	}}
	if got := tr.filter("connect failed with s3cr3t! and t@rg3t#"); strings.Contains(got, "s3cr3t!") || strings.Contains(got, "t@rg3t#") {
		t.Fatalf("filter 未脱敏密码：%s", got)
	}
}
