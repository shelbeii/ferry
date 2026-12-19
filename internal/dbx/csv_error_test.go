package dbx

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestCSVImportSafeDetails(t *testing.T) {
	check := func(err error, kind string, first, last, committed int64) {
		t.Helper()
		var typed interface{ JSONDetail() map[string]any }
		if !errors.As(err, &typed) {
			t.Fatalf("missing details %v", err)
		}
		d := typed.JSONDetail()
		b, e := json.Marshal(d)
		if e != nil || strings.Contains(string(b), "SYNTHETIC_VALUE") || d["kind"] != kind || d["firstRow"] != first || d["lastRow"] != last || d["committedRows"] != committed {
			t.Fatalf("details=%s err=%v", b, e)
		}
	}
	for _, cause := range []error{
		&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'SYNTHETIC_VALUE'"},
		&pgconn.PgError{Code: "23505", Message: "COPY line 9: SYNTHETIC_VALUE", Detail: "Key=(SYNTHETIC_VALUE)"},
	} {
		err := csvWriteError(5, 9, 4, cause)
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "SYNTHETIC_VALUE") {
			t.Fatal("当前会话的原始诊断丢失")
		}
		check(err, "csv-write", 5, 9, 4)
		check(csvWriteError(0, 0, 0, cause), "csv-write", 0, 0, 0)
	}
	for _, mysqlMode := range []bool{false, true} {
		rr := csv.NewReader(strings.NewReader("title\nSYNTHETIC_VALUE,extra\n"))
		_, err := streamCSVAsTSV(t.Context(), rr, &countReader{}, 0, []int{0}, CSVImport{CSVOptions: CSVOptions{Header: true}}, mysqlMode, io.Discard, nil)
		check(err, "csv-format", 2, 2, 0)
	}
	check(csvFormatError(5002, 5000, errors.New("SYNTHETIC_VALUE")), "csv-format", 5002, 5002, 5000)
	auth := &NeedPasswordError{ID: "demo"}
	if csvWriteError(0, 0, 0, auth) != auth {
		t.Fatal("认证交互丢失")
	}
}
