package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/proto"
)

func TestAuditCLIPageAndCSV(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FERRY_HOME", home)
	appdir.Reset()
	t.Cleanup(appdir.Reset)
	source := filepath.Join(home, "audit.jsonl")
	var log bytes.Buffer
	at := time.Now()
	for i := range 4205 {
		kind := "deploy"
		if i >= 2105 {
			kind = "file-remove"
		}
		if err := json.NewEncoder(&log).Encode(proto.AuditEntry{Time: at, Kind: kind, Actor: "Alice", Object: fmt.Sprintf("o%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(source, log.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	runAudit := func(extra ...string) []byte {
		var out, stderr bytes.Buffer
		args := []string{"audit", "--local", "--page", "--kinds", "deploy,control", "--exact-actor", "Alice", "--since", "7d", "--json"}
		code := run(append(args, extra...), &cliIO{ctx: t.Context(), stdout: &out, stderr: &stderr, getenv: os.Getenv, served: true})
		if code != 0 {
			t.Fatalf("rc=%d out=%s err=%s", code, out.String(), stderr.String())
		}
		lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
		var event struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(lines[len(lines)-1], &event); err != nil {
			t.Fatal(err)
		}
		return event.Data
	}
	var page proto.AuditPage
	if err := json.Unmarshal(runAudit("--limit", "100"), &page); err != nil || len(page.Items) != 100 || page.Total != 2105 {
		t.Fatalf("first page: %v %d", err, page.Total)
	}
	if err := os.Rename(source, filepath.Join(home, "audit-rotated.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, log.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "out.csv")
	for _, n := range []int{100, 2001, 2105} {
		if n == 2105 {
			runAudit("--cursor", page.Start, "--limit", "100", "--all", "--out", path)
		} else {
			runAudit("--cursor", page.Start, "--limit", fmt.Sprint(n), "--out", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
		if err != nil || len(rows) != n+1 {
			t.Fatalf("n=%d got=%d %v", n, len(rows), err)
		}
		for i, row := range rows[1:] {
			if row[5] != fmt.Sprintf("o%d", 2104-i) || i < 100 && row[10] != page.Items[i].RecordID {
				t.Fatalf("row %d: %v", i, row)
			}
		}
	}
}

func TestAuditExportAbortKeepsDestination(t *testing.T) {
	p := filepath.Join(t.TempDir(), "out.csv")
	if err := os.WriteFile(p, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := streamAuditCSV(t.Context(), p, proto.AuditQuery{}, true, func(q proto.AuditQuery) (proto.AuditPage, error) {
		if q.Cursor != "" {
			return proto.AuditPage{}, errors.New("断开")
		}
		return proto.AuditPage{Items: []proto.AuditEntry{{Object: "row"}}, Next: "next", Total: 2}, nil
	})
	b, _ := os.ReadFile(p)
	if err == nil || string(b) != "original" {
		t.Fatalf("partial export: %q %v", b, err)
	}
}
