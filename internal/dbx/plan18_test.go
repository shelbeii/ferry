package dbx

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

type fakeSQLiteTunnel struct {
	srcPath string
	calls   atomic.Int32
}

func (f *fakeSQLiteTunnel) Dial(ctx context.Context, addr string) (net.Conn, error) {
	return nil, os.ErrInvalid
}
func (f *fakeSQLiteTunnel) Alive() bool { return true }
func (f *fakeSQLiteTunnel) Close()      {}
func (f *fakeSQLiteTunnel) ContainerAddr(ctx context.Context, container string, port int) (string, error) {
	return "", os.ErrInvalid
}
func (f *fakeSQLiteTunnel) FetchSQLiteSnapshot(ctx context.Context, remotePath, localDest string) error {
	f.calls.Add(1)
	b, err := os.ReadFile(f.srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(localDest, b, 0o600)
}

func TestRemoteSQLiteConnCheck(t *testing.T) {
	c := Conn{
		Name: "remote-pb",
		Kind: SQLite,
		File: "/opt/pocketbase/pb_data/data.db",
		Via:  &Via{Config: "/tmp/ferry.yaml", Target: "prod"},
		AI:   true, AIWrite: true, ReadOnly: false,
	}
	if err := c.Check(); err != nil {
		t.Fatalf("valid remote sqlite rejected: %v", err)
	}
	if !c.ReadOnly || c.AIWrite {
		t.Fatalf("remote sqlite must force ReadOnly=true and AIWrite=false: %+v", c)
	}

	// Relative remote path rejected
	badRel := c
	badRel.File = "relative/data.db"
	if err := badRel.Check(); err == nil {
		t.Fatal("expected error for relative remote sqlite path")
	}

	// Missing via target rejected
	badVia := c
	badVia.Via = &Via{Config: "/tmp/ferry.yaml"}
	if err := badVia.Check(); err == nil {
		t.Fatal("expected error for missing via target")
	}

	// Container rejected
	badContainer := c
	badContainer.Container = "app"
	if err := badContainer.Check(); err == nil {
		t.Fatal("expected error for sqlite container")
	}
}

func TestRemoteSQLiteSnapshotQueryRefreshAndExplain(t *testing.T) {
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "remote.db")
	db, err := sqlitedriver.Open(sqliteURI(srcDB, "rwc"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE items (id INTEGER PRIMARY KEY, code TEXT, name TEXT);
		CREATE INDEX idx_items_code ON items(code);
		INSERT INTO items (id, code, name) VALUES (1, 'A1', 'alpha');
	`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	ft := &fakeSQLiteTunnel{srcPath: srcDB}
	conn := Conn{
		ID:   "remote-sqlite-1",
		Name: "remote",
		Kind: SQLite,
		File: "/var/lib/app/remote.db",
		Via:  &Via{Config: "/tmp/ferry.yaml", Target: "prod"},
	}
	if err := conn.Check(); err != nil {
		t.Fatal(err)
	}

	m := &Manager{}
	cl, release, err := m.Open(t.Context(), &conn, "", func(v *Via) (Tunnel, error) { return ft, nil })
	if err != nil {
		t.Fatalf("open remote sqlite failed: %v", err)
	}
	snapPath := cl.sqliteFile()
	if snapPath == conn.File || snapPath == "" {
		t.Fatalf("expected temp snapshot path, got %q", snapPath)
	}

	// Query initial row
	res, err := cl.Query(t.Context(), "main", "SELECT id, name FROM items", QueryOptions{})
	if err != nil || len(res) != 1 || len(res[0].Rows) != 1 || res[0].Rows[0][1] != "alpha" {
		t.Fatalf("initial query unexpected: %+v err=%v", res, err)
	}

	// Write must be blocked (forced read-only)
	if _, err := cl.Query(t.Context(), "main", "DELETE FROM items", QueryOptions{}); err == nil {
		t.Fatal("expected write query on remote sqlite to fail")
	}

	// EXPLAIN full scan vs indexed lookup
	fullScan, err := cl.Explain(t.Context(), "main", "SELECT * FROM items WHERE name = 'alpha'")
	if err != nil {
		t.Fatalf("explain full scan failed: %v", err)
	}
	if len(fullScan.Steps) == 0 || len(fullScan.Warnings) == 0 {
		t.Fatalf("expected full table scan warning on unindexed column, got %+v", fullScan)
	}

	idxScan, err := cl.Explain(t.Context(), "main", "SELECT * FROM items WHERE code = 'A1'")
	if err != nil {
		t.Fatalf("explain indexed failed: %v", err)
	}
	if len(idxScan.Steps) == 0 || len(idxScan.Warnings) != 0 {
		t.Fatalf("expected clean indexed search without warning, got %+v", idxScan)
	}

	// Reject multi-statement or DML EXPLAIN
	if _, err := cl.Explain(t.Context(), "main", "SELECT 1; SELECT 2"); err == nil {
		t.Fatal("expected error for multi-statement explain")
	}
	if _, err := cl.Explain(t.Context(), "main", "DELETE FROM items WHERE id = 1"); err == nil {
		t.Fatal("expected error for DML explain")
	}

	// Update remote source DB and call RefreshSQLite
	db2, err := sqlitedriver.Open(sqliteURI(srcDB, "rw"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db2.Exec(`INSERT INTO items (id, code, name) VALUES (2, 'B2', 'beta')`); err != nil {
		db2.Close()
		t.Fatal(err)
	}
	db2.Close()

	if err := cl.RefreshSQLite(t.Context()); err != nil {
		t.Fatalf("RefreshSQLite failed: %v", err)
	}
	if ft.calls.Load() != 2 {
		t.Fatalf("expected 2 snapshot fetches, got %d", ft.calls.Load())
	}
	res2, err := cl.Query(t.Context(), "main", "SELECT COUNT(*) FROM items", QueryOptions{})
	if err != nil || len(res2) != 1 || res2[0].Rows[0][0] != "2" {
		t.Fatalf("expected 2 rows after refresh, got %+v err=%v", res2, err)
	}

	newSnap := cl.sqliteFile()
	release()
	// Snapshot temp file should be cleaned up on close
	if _, err := os.Stat(newSnap); !os.IsNotExist(err) {
		t.Fatalf("expected snapshot temp file %s to be deleted on close", newSnap)
	}
}

func TestExplainParsersMySQLAndPostgres(t *testing.T) {
	mysqlJSON := `{
	  "query_block": {
	    "select_id": 1,
	    "ordering_operation": {
	      "using_filesort": true,
	      "table": {
	        "table_name": "orders",
	        "access_type": "ALL",
	        "rows_examined_per_scan": 125000,
	        "cost_info": { "read_cost": "12450.00" },
	        "attached_condition": "(orders.status = 'open')"
	      }
	    }
	  }
	}`
	steps := parseMySQLExplainJSON(mysqlJSON)
	if len(steps) < 2 {
		t.Fatalf("expected >=2 mysql explain steps, got %+v", steps)
	}
	hasAll, hasSort := false, false
	for _, s := range steps {
		if s.Relation == "orders" && s.Access == "ALL" && strings.Contains(s.Warning, "全表扫描") {
			hasAll = true
		}
		if strings.Contains(s.Warning, "filesort") {
			hasSort = true
		}
	}
	if !hasAll || !hasSort {
		t.Fatalf("missing expected mysql warnings: %+v", steps)
	}

	pgJSON := `[{
	  "Plan": {
	    "Node Type": "Sort",
	    "Plan Rows": 100,
	    "Total Cost": 45.25,
	    "Plans": [{
	      "Node Type": "Seq Scan",
	      "Relation Name": "users",
	      "Plan Rows": 5000,
	      "Total Cost": 32.1,
	      "Filter": "(active = true)"
	    }]
	  }
	}]`
	pgSteps := parsePostgresExplainJSON(pgJSON)
	if len(pgSteps) != 2 {
		t.Fatalf("expected 2 pg steps, got %+v", pgSteps)
	}
	if pgSteps[1].Relation != "users" || !strings.Contains(pgSteps[1].Warning, "Seq Scan") {
		t.Fatalf("unexpected pg step[1]: %+v", pgSteps[1])
	}
}

func TestMongoDocValidationAndReadOnlyGuard(t *testing.T) {
	if _, err := mongoDoc(`{"createdAt": -1}`, "排序条件", true); err != nil {
		t.Fatalf("valid sort doc rejected: %v", err)
	}
	if _, err := mongoDoc(`{}`, "定位条件", true); err == nil {
		t.Fatal("empty object must be rejected when required")
	}
	if _, err := mongoDoc(`[1,2]`, "文档内容", true); err == nil {
		t.Fatal("array must be rejected")
	}
	roClient := &Client{Conn: Conn{Kind: MongoDB, ReadOnly: true}}
	if _, err := roClient.MongoWrite(t.Context(), "app", "items", MongoWriteReq{Op: "insert", Document: `{"a":1}`}); err != ErrReadOnly {
		t.Fatalf("expected ErrReadOnly for read-only MongoWrite, got %v", err)
	}
}

func TestRedisStatsAndClientListParsers(t *testing.T) {
	info := `# Server
redis_version:7.2.4
redis_mode:cluster
uptime_in_seconds:86400

# Clients
connected_clients:18
blocked_clients:1

# Memory
used_memory:10485760
used_memory_human:10.00M
used_memory_peak_human:14.20M
maxmemory:1073741824
maxmemory_human:1.00G
mem_fragmentation_ratio:1.15

# Stats
total_commands_processed:50000
instantaneous_ops_per_sec:320
keyspace_hits:900
keyspace_misses:100
evicted_keys:0
expired_keys:42

# Replication
role:master
connected_slaves:2

# Keyspace
db0:keys=1234,expires=56,avg_ttl=1000
`
	st := parseRedisServerStats(info)
	if st.Version != "7.2.4" || st.Mode != "cluster" || st.ConnectedClients != 18 || st.OpsPerSec != 320 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.HitRate < 89.9 || st.HitRate > 90.1 {
		t.Fatalf("expected 90%% hit rate, got %.2f", st.HitRate)
	}
	if st.Keyspace["db0"] == "" {
		t.Fatalf("expected db0 keyspace info, got %+v", st.Keyspace)
	}

	rawClients := "id=12 addr=127.0.0.1:52100 fd=8 name=api-worker age=120 idle=3 flags=N db=0 cmd=get\nid=13 addr=10.0.0.5:41234 name= age=10 idle=0 flags=S db=0 cmd=replconf\n"
	clients := parseRedisClientList(rawClients)
	if len(clients) != 2 || clients[0].ID != "12" || clients[0].Name != "api-worker" || clients[0].Cmd != "get" || clients[1].Flags != "S" {
		t.Fatalf("unexpected clients: %+v", clients)
	}

	if !isRedisClusterRedirect(os.ErrInvalid) == false {
		t.Fatal("non-redirect error must return false")
	}
}

func TestKingbaseSelectSQLSupportsFilterAndSort(t *testing.T) {
	q, args, err := selectSQL(Kingbase, "test", "public", "orders", BrowseOptions{
		Filters: []Filter{{Col: "status", Op: "=", Value: "paid"}},
		Sorts:   []Sort{{Col: "id", Desc: true}},
	})
	if err != nil {
		t.Fatalf("kingbase selectSQL failed: %v", err)
	}
	if !strings.Contains(q, `WHERE "status" = $1`) || !strings.Contains(q, `ORDER BY "id" DESC`) || len(args) != 1 || args[0] != "paid" {
		t.Fatalf("unexpected kingbase selectSQL: %q args=%v", q, args)
	}
}
