package dbx

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ExportOptions 导出数据（CSV 或 INSERT 语句）。
type ExportOptions struct {
	Format     string // csv | tsv | sql
	Out        string // 文件路径
	NullMarker bool
	// Table 导出的表（SQL 格式的 INSERT 写这个表名）；Query 为空时导出这张表（按 Browse 的条件、排序）
	Schema, Table string
	Query         string
	Browse        BrowseOptions
}

// ExportResult 导出的结果。
type ExportResult struct {
	Rows      int64    `json:"rows"`
	Tables    int      `json:"tables,omitempty"`
	Bytes     int64    `json:"bytes"`
	Ms        int64    `json:"ms"`
	Out       string   `json:"out"`
	Omissions []string `json:"omissions,omitempty"`
}

// outFile 先写同目录下的临时文件，成功后替换目标；文件名以 .gz 结尾时自动透明 gzip 压缩。
type outFile struct {
	f         *os.File
	bw        *bufio.Writer
	gz        *gzip.Writer
	w         io.Writer
	out       string
	exclusive bool
}

func createOut(out string) (*outFile, error) {
	f, err := os.CreateTemp(filepath.Dir(out), ".ferry-db-*.part")
	if err != nil {
		return nil, err
	}
	bw := bufio.NewWriterSize(f, 256<<10)
	of := &outFile{f: f, bw: bw, w: bw, out: out}
	if strings.HasSuffix(strings.ToLower(out), ".gz") {
		of.gz = gzip.NewWriter(bw)
		of.w = of.gz
	}
	return of, nil
}

func (o *outFile) abort() {
	if o.gz != nil {
		_ = o.gz.Close()
	}
	o.f.Close()
	os.Remove(o.f.Name())
}

func (o *outFile) finish() (int64, error) {
	if o.gz != nil {
		if err := o.gz.Close(); err != nil {
			o.f.Close()
			os.Remove(o.f.Name())
			return 0, err
		}
		o.gz = nil
	}
	if err := o.bw.Flush(); err != nil {
		o.abort()
		return 0, err
	}
	st, _ := o.f.Stat()
	if err := o.f.Close(); err != nil {
		os.Remove(o.f.Name())
		return 0, err
	}
	var err error
	if o.exclusive {
		err = os.Link(o.f.Name(), o.out)
		_ = os.Remove(o.f.Name())
	} else {
		err = os.Rename(o.f.Name(), o.out)
	}
	if err != nil {
		os.Remove(o.f.Name())
		return 0, err
	}
	if st == nil {
		return 0, nil
	}
	return st.Size(), nil
}

// Export 把查询结果全部写进文件（不限行数，边读边写）。只读事务里执行。
func (cl *Client) Export(ctx context.Context, dbName string, o ExportOptions, progress func(rows int64)) (*ExportResult, error) {
	kind := cl.Conn.Kind
	if adapterSQL(kind) && kind != Kingbase {
		return cl.readOnlySQLExport(ctx, dbName, o, progress)
	}
	q := strings.TrimSpace(o.Query)
	var args []any
	if q == "" {
		if o.Table == "" {
			return nil, errors.New("没有要导出的内容")
		}
		var err error
		if q, args, err = selectSQL(kind, dbName, o.Schema, o.Table, o.Browse); err != nil {
			return nil, err
		}
	} else {
		stmts := Split(kind, q)
		if len(stmts) != 1 {
			return nil, errors.New("导出只能是一条查询")
		}
		q = stmts[0]
		if !stoppable(kind, q) || queryWrite(kind, q) {
			return nil, errors.New("导出只能是查询（SELECT）")
		}
	}
	switch o.Format {
	case "", "csv", "tsv", "sql":
	default:
		return nil, fmt.Errorf("不支持的格式 %q", o.Format)
	}
	if cl.isTiDB() {
		if err := checkTiDBRead(cl.databaseName(dbName), q); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	tx, release, err := cl.readSession(ctx, dbName)
	if err != nil {
		return nil, cl.explain(err)
	}
	defer release()
	of, err := createOut(o.Out)
	if err != nil {
		return nil, err
	}
	var n int64
	if o.Format == "sql" {
		table := o.Table
		if table == "" {
			table = "导出"
		}
		n, err = cl.writeInserts(ctx, tx, of.w, q, args, TableName(kind, "", o.Schema, table), "", progress)
	} else {
		n, err = writeCSV(ctx, tx, of.w, q, args, o.Format == "tsv", o.NullMarker, progress)
	}
	if err != nil {
		of.abort()
		return nil, cl.explain(err)
	}
	size, err := of.finish()
	if err != nil {
		return nil, err
	}
	return &ExportResult{Rows: n, Bytes: size, Ms: time.Since(start).Milliseconds(), Out: o.Out}, nil
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func scanAll(rows *sql.Rows) ([]string, []string, []any, []any, error) {
	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	names := make([]string, len(cts))
	types := make([]string, len(cts))
	for i, ct := range cts {
		names[i] = ct.Name()
		types[i] = strings.ToUpper(ct.DatabaseTypeName())
	}
	vals := make([]any, len(cts))
	ptrs := make([]any, len(cts))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	return names, types, vals, ptrs, nil
}

func writeCSV(ctx context.Context, q querier, w io.Writer, query string, args []any, tsv, marker bool, progress func(int64)) (int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	names, types, vals, ptrs, err := scanAll(rows)
	if err != nil {
		return 0, err
	}
	io.WriteString(w, "\xEF\xBB\xBF") // Excel 按 UTF-8 打开
	cw := csv.NewWriter(w)
	if tsv {
		cw.Comma = '\t'
	}
	cw.Write(names)
	rec := make([]string, len(names))
	var n int64
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		for i, v := range vals {
			rec[i] = exportText(v, types[i], false, "")
			if marker {
				if v == nil {
					rec[i] = "\\N"
				} else if strings.HasPrefix(rec[i], "\\") {
					rec[i] = "\\" + rec[i]
				}
			}
		}
		// encoding/csv 会把单列空字符串写成无法重读的空行。
		if len(rec) == 1 && rec[0] == "" {
			cw.Flush()
			if err := cw.Error(); err != nil {
				return n, err
			}
			if _, err := io.WriteString(w, "\"\"\n"); err != nil {
				return n, err
			}
		} else if err := cw.Write(rec); err != nil {
			return n, err
		}
		n++
		if progress != nil && n%10000 == 0 {
			progress(n)
		}
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	cw.Flush()
	return n, cw.Error()
}
