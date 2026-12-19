package taskhist

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const csvPrivate = "SYNTHETIC_VALUE"

func rawCSVRecord() Record {
	return Record{ID: "import-csv-01", Title: "导入 CSV 到 demo / db / item", Status: Failed,
		Error: "Duplicate entry 'SYNTHETIC_VALUE'", Lines: json.RawMessage(`[{"msg":"COPY line 9: SYNTHETIC_VALUE"}]`),
		Progress: json.RawMessage(`{"label":"SYNTHETIC_VALUE"}`), Step: json.RawMessage(`{"text":"SYNTHETIC_VALUE"}`),
		TargetStates: json.RawMessage(`[{"msg":"SYNTHETIC_VALUE"}]`), Release: csvPrivate, InstallID: csvPrivate,
		Detail: json.RawMessage(`{"kind":"csv-write","firstRow":5,"lastRow":9,"error":"SYNTHETIC_VALUE"}`),
		Data:   json.RawMessage(`{"readRows":8,"rows":7,"skipped":1,"errors":[{"value":"SYNTHETIC_VALUE"}]}`)}
}

func checkCSVFiles(t *testing.T, dir, id string) {
	t.Helper()
	p, _ := path(dir, id)
	for _, file := range []string{p, summaryFile(dir, id)} {
		data, err := os.ReadFile(file)
		if err != nil || bytes.Contains(data, []byte(csvPrivate)) {
			t.Fatalf("unsafe %s: %v %s", file, err, data)
		}
	}
}

func TestCSVHistorySave(t *testing.T) {
	for _, status := range []string{Running, Failed, OK, Interrupted} {
		t.Run(status, func(t *testing.T) {
			dir := t.TempDir()
			r := rawCSVRecord()
			r.Operation = "db import-csv"
			r.Title = "自定义任务名"
			r.Status = status
			if err := Save(dir, &r); err != nil {
				t.Fatal(err)
			}
			checkCSVFiles(t, dir, r.ID)
			if !strings.Contains(r.Error, csvPrivate) {
				t.Fatal("mutated caller")
			}
			got, err := Load(dir, r.ID)
			if err != nil || got.Status != status || got.SQLFile || len(got.Lines) > 0 || len(got.TargetStates) > 0 {
				t.Fatalf("%+v %v", got, err)
			}
			if status == Failed && (!strings.Contains(got.Error, "5") || !strings.Contains(got.Error, "9") || !strings.Contains(got.Error, "CSV")) {
				t.Fatal(got.Error)
			}
			if status == OK && (got.Error != "" || !bytes.Contains(got.Data, []byte(`"readRows":8`)) || !bytes.Contains(got.Data, []byte(`"skipped":1`))) {
				t.Fatalf("%+v", got)
			}
			if scrubTaskData(got) {
				t.Fatal("non-idempotent scrub")
			}
		})
	}
}

// 模拟旧版已经写出正文和尺寸、时间戳均命中的 v1 缓存。三种读取入口都必须清理原件。
func TestCSVHistoryMigrateCached(t *testing.T) {
	for _, mode := range []string{"list", "interrupt", "show", "legacy-running", "stale-cache"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			r := rawCSVRecord()
			if mode == "legacy-running" {
				r.Status = Running
			}
			p, _ := path(dir, r.ID)
			if mode == "stale-cache" {
				scrubTaskData(&r)
			}
			b, _ := json.Marshal(r)
			if err := os.WriteFile(p, b, 0600); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(p, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			fi, _ := os.Stat(p)
			old := cachedTask{Version: 1, Modified: fi.ModTime().UnixNano(), Summary: summaryOf(&r, fi)}
			old.Error = csvPrivate
			b, _ = json.Marshal(old)
			file := summaryFile(dir, r.ID)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, b, 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "show" || mode == "stale-cache" {
				got, err := Load(dir, r.ID)
				if err != nil || strings.Contains(got.Error, csvPrivate) {
					t.Fatalf("%+v %v", got, err)
				}
			} else {
				list, err := List(dir, mode != "list")
				if err != nil || len(list) != 1 || strings.Contains(list[0].Error, csvPrivate) || list[0].Operation != "db import-csv" {
					t.Fatalf("%+v %v", list, err)
				}
				if mode == "legacy-running" && list[0].Status != Interrupted {
					t.Fatal(list)
				}
			}
			checkCSVFiles(t, dir, r.ID)
			if after, err := os.Stat(p); err != nil || !after.ModTime().Equal(fi.ModTime()) {
				t.Fatalf("migration reset retention time: %v", err)
			}
			list, err := List(dir, false)
			if err != nil || len(list) != 1 || strings.Contains(list[0].Error, csvPrivate) {
				t.Fatal(list, err)
			}
		})
	}
}

func TestCSVHistoryIgnoresUnknownFields(t *testing.T) {
	dir := t.TempDir()
	r := rawCSVRecord()
	r.Detail = json.RawMessage(`{"kind":"SYNTHETIC_VALUE","firstRow":"SYNTHETIC_VALUE"}`)
	r.Data = json.RawMessage(`{"rows":"SYNTHETIC_VALUE","other":"SYNTHETIC_VALUE"}`)
	if err := Save(dir, &r); err != nil {
		t.Fatal(err)
	}
	checkCSVFiles(t, dir, r.ID)
	r.Operation = "db export"
	r.Title = "导出 CSV 到本地"
	if err := Save(dir, &r); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(dir, r.ID); err != nil || got.Error != r.Error {
		t.Fatal("unrelated task changed", err)
	}
}
