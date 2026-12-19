package taskhist

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestSQLImportHistoryFiltered(t *testing.T) {
	dir := t.TempDir()
	r := Record{ID: "import-01", Title: "执行 SQL 文件：db", Status: OK, Error: "PRIVATE", Data: json.RawMessage(`{"stmts":3,"failed":1,"errors":[{"sql":"PRIVATE"}]}`), Lines: json.RawMessage(`[{"text":"PRIVATE"}]`)}
	if err := Save(dir, &r); err != nil {
		t.Fatal(err)
	}
	p, _ := path(dir, r.ID)
	data, err := os.ReadFile(p)
	if err != nil || bytes.Contains(data, []byte("PRIVATE")) {
		t.Fatal(string(data))
	}
	result, err := Load(dir, r.ID)
	if err != nil || result.Status != Failed || !bytes.Contains(result.Detail, []byte(`"attempted":3`)) {
		t.Fatal(result, err)
	}
}
