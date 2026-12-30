package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/dbx"
	"github.com/captain/ferry/internal/engine"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/safe"
	"github.com/captain/ferry/internal/secret"
	"github.com/captain/ferry/internal/settings"
	"github.com/captain/ferry/internal/ui"
)

var bgAuditWG sync.WaitGroup

func waitBgAudit(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		bgAuditWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// 「数据库」：保存的数据库连接，浏览、查询、改数据、建表改表、导出（桌面版左下角）。
//
//	ferry db list | cleanup-credentials | save | remove <连接> | test | close [<连接>] | creds（从服务器上读数据库的账号密码）
//	ferry db info|databases <连接>
//	ferry db tables <连接> <库>
//	ferry db table|rows|count|apply|design|op|exec|query|export|dump|migrate-plan|migrate-run <连接> <库>
//	ferry db redis-keys|redis-get|redis-edit|redis-cmd <连接> <库编号>（Redis）
//	ferry db mongo-find|mongo-export <连接> <库>（MongoDB）
//	ferry db routines|routine|routine-save|triggers|trigger|trigger-save|backup <连接> <库>（函数、存储过程、触发器；备份整个库）
//	ferry db queries|query-load|query-save|query-rename|query-delete|backups|backup-delete <连接> <库>（这台电脑上存的查询、备份）
//
// 其余参数（表名、条件、SQL、改动……）放在环境变量 FERRY_DB_REQ 里（JSON），连接本身（save、test）放在 FERRY_DB_CONN 里。
// 新填的密码在 FERRY_DB_NEW_PASSWORD；已保存的连接没记住的密码在 FERRY_DB_PASSWORD_<连接 ID>。

type dbReq struct {
	Schema          string       `json:"schema"`
	Table           string       `json:"table"`
	Where           string       `json:"where"`
	Filters         []dbx.Filter `json:"filters"`
	Sorts           []dbx.Sort   `json:"sorts"`
	LiteralTables   bool         `json:"literalTables"`
	Tables          []string     `json:"tables"` // dump：导出哪些表（空 = 全部）
	Data            bool         `json:"data"`   // dump：也导出数据
	Detail          bool         `json:"detail"` // tables：多读自增值、修改时间等（「对象」列表）
	Offset          int          `json:"offset"`
	Limit           int          `json:"limit"`
	Session         string       `json:"session"`
	SQL             string       `json:"sql"`
	Stmts           []string     `json:"stmts"`
	Transactional   bool         `json:"transactional"`
	DBCheck         string       `json:"dbCheck"` // 审批时展示的连接配置
	Changes         []dbx.Change `json:"changes"`
	Design          *dbx.Design  `json:"design"`
	Op              string       `json:"op"`
	Args            []string     `json:"args"`
	Format          string       `json:"format"`
	NullMarker      bool         `json:"nullMarker"`
	Out             string       `json:"out"`
	Preview         bool         `json:"preview"`
	Max             int          `json:"max"`
	Stop            bool         `json:"stop"`
	ContinueOnError bool         `json:"continueOnError"`
	// Redis
	Scan       *dbx.RedisScan       `json:"scan"`
	Get        *dbx.RedisGet        `json:"get"`
	Edit       *dbx.RedisEdit       `json:"edit"`
	Line       string               `json:"line"`    // redis-cmd：一行命令
	Confirm    bool                 `json:"confirm"` // redis-cmd：用户已经确认了危险的命令
	Mongo      dbx.MongoFindOptions `json:"mongo"`
	MongoWrite *dbx.MongoWriteReq   `json:"mongoWrite"`
	// 导入
	File              string         `json:"file"`         // import-sql：SQL 文件
	Continue          bool           `json:"continue"`     // import-sql：出错后接着执行
	BatchInserts      bool           `json:"batchInserts"` // import-sql：合并连续的单行 INSERT
	StartOffset       int64          `json:"startOffset"`
	AllowExternalDeps bool           `json:"allowExternalDeps"` // import-sql：显式确认忽略外部依赖后继续还原
	SessionRev        uint64         `json:"sessionRev"`        // export：查询会话状态版本
	CSV               *dbx.CSVImport `json:"csv"`               // csv-preview、import-csv
	Migration         *struct {
		TargetConn string `json:"targetConn"`
		dbx.MigrationOptions
	} `json:"migration"`
	NativeMigration *struct {
		Worker            dbx.Via                 `json:"worker"`
		Relay             bool                    `json:"relay"`
		AllowLocalInfile  bool                    `json:"allowLocalInfile"`
		AllowDumpFallback bool                    `json:"allowDumpFallback"`
		CreateTargetDB    bool                    `json:"createTargetDb"`
		TargetConn        string                  `json:"targetConn"`
		TargetDB          string                  `json:"targetDb"`
		Scope             string                  `json:"scope"`
		Tables            []proto.DBTransferTable `json:"tables"`
		Threads           int                     `json:"threads"`
		Directory         string                  `json:"directory"`
		TempDir           string                  `json:"tempDir"`
		SourceSSH         string                  `json:"sourceSsh"`
	} `json:"nativeMigration"`
	// creds：从服务器上读数据库的账号密码（「软件」页连数据库时替用户填好）
	Via  *dbx.Via            `json:"via"`
	Cred *engine.DBCredQuery `json:"cred"`

	// 函数、存储过程、触发器
	Routine *dbx.RoutineRef `json:"routine"`
	Trigger *dbx.TriggerRef `json:"trigger"`
	// 保存的查询：名称、原来的名称（改名）、覆盖同名的
	Name      string `json:"name"`
	Old       string `json:"old"`
	Overwrite bool   `json:"overwrite"`
}

func dbCmd(c *cli, cio *cliIO, js *ui.JSON, con *ui.Console, st settings.Settings, fail func(error) int) int {
	if len(c.pos) == 0 {
		return fail(errors.New("用法：ferry db list | cleanup-credentials | save | remove | test | info | databases | tables | table | rows | count | query | apply | design | op | exec | export | close | redis-keys | redis-get | redis-edit | redis-cmd"))
	}
	sub := c.pos[0]
	args := c.pos[1:]
	// 只给桌面版用：编程软件能执行命令，不这样的话它直接 ferry db exec 就绕过了「允许 AI 查询 / 修改」和确认
	if !cio.served && sub != "list" && sub != "close" && sub != "cleanup-credentials" {
		return fail(errors.New("ferry db 只能由 Ferry 桌面版调用：请在 Ferry 左下角的「数据库」里操作（编程软件请用 Ferry 的 MCP 工具 db_query、db_execute 等，改动要用户确认）"))
	}
	out := func(data any) int {
		if js != nil {
			js.Result(true, data, nil)
			return 0
		}
		b, _ := json.MarshalIndent(data, "", "  ")
		fmt.Fprintln(cio.stdout, string(b))
		return 0
	}
	var req dbReq
	if s := cio.getenv("FERRY_DB_REQ"); s != "" {
		if err := json.Unmarshal([]byte(s), &req); err != nil {
			return fail(fmt.Errorf("FERRY_DB_REQ 格式不对：%w", err))
		}
	}
	var rep engine.Reporter = con
	if js != nil {
		rep = js
	}
	// 经服务器连：用那个项目（或「新建连接」）的配置连服务器，连接池里的连接和终端、部署共用
	newEngine := func(v *dbx.Via) (*engine.Engine, error) {
		f, err := config.LoadWithLocal(v.Config)
		if err != nil {
			return nil, annotateViaErr(v, err)
		}
		return &engine.Engine{File: f, Rep: rep, Settings: st, AcceptNewHostKey: st.Connect.AcceptNewHostKey,
			Pool: cio.pool, Ctx: cio.ctx, Getenv: cio.getenv}, nil
	}
	openTunnel := func(v *dbx.Via) (dbx.Tunnel, error) {
		e, err := newEngine(v)
		if err != nil {
			return nil, err
		}
		tn, err := e.OpenTunnel(v.Target)
		if err != nil {
			return nil, annotateViaErr(v, err)
		}
		return tn, nil
	}
	// 密码：刚填的 → 这次运行里填过的 → 凭据库 → Ferry 装这个软件时保存的
	password := func(cn *dbx.Conn, fresh bool) (string, bool, error) {
		if cn.Kind == dbx.SQLite {
			return "", false, nil
		}
		if fresh {
			if v := cio.getenv("FERRY_DB_NEW_PASSWORD"); v != "" {
				return v, true, nil
			}
		}
		if cn.ID != "" {
			if v := cio.getenv(dbx.PasswordEnv(cn.ID)); v != "" {
				return v, true, nil
			}
			if cn.SavePassword {
				v, ok, err := dbx.StoredPassword(cn.ID, false)
				if err != nil {
					return "", false, err
				}
				if ok {
					return v, true, nil
				}
			}
		}
		if cn.Software != "" && cn.Via != nil {
			e, err := newEngine(cn.Via)
			if err == nil {
				if v, err := e.SoftwarePassword(cn.Via.Target, cn.Software); err == nil {
					return v, true, nil
				}
			}
		}
		return "", false, nil
	}
	open := func(cn *dbx.Conn, fresh bool) (*dbx.Client, func(), error) {
		// 热路径：已打开且配置未变的连接直接复用，避免每次翻页/刷新都串行查系统凭据库或读配置；
		// 经 SSH 隧道的连接同步复核探活，休眠/VPN 断线后透明回退新建隧道。
		if !fresh && cn != nil && cn.ID != "" {
			if cl, release, ok := dbx.Default.OpenCachedContext(cio.ctx, cn, cio.getenv(dbx.PasswordEnv(cn.ID))); ok {
				return cl, release, nil
			}
		}
		pw, have, err := password(cn, fresh)
		if err != nil {
			return nil, nil, err
		}
		cl, release, err := dbx.Default.Open(cio.ctx, cn, pw, openTunnel)
		if err != nil && cn != nil {
			err = annotateViaErr(cn.Via, err)
		}
		var ne *dbx.NeedPasswordError
		if errors.As(err, &ne) && !have {
			ne.Rejected = false // 没填过密码（试了空密码）：请用户填
		}
		return cl, release, err
	}
	connArg := func() (*dbx.Conn, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("用法：ferry db %s <连接 ID> …", sub)
		}
		return dbx.Get(args[0])
	}
	dbArg := func() string {
		if len(args) > 1 {
			return args[1]
		}
		return ""
	}
	connFromEnv := func() (*dbx.Conn, error) {
		var cn dbx.Conn
		if err := json.Unmarshal([]byte(cio.getenv("FERRY_DB_CONN")), &cn); err != nil {
			return nil, fmt.Errorf("FERRY_DB_CONN 格式不对：%w", err)
		}
		return &cn, nil
	}

	switch sub {
	case "native-install-tools":
		if len(args) != 2 || c.flags["config"] == "" {
			return fail(errors.New("请选择执行服务器和要安装的迁移工具"))
		}
		workerVia := &dbx.Via{Config: c.flags["config"], Target: args[0]}
		worker, err := newEngine(workerVia)
		if err != nil {
			return fail(err)
		}
		if err := worker.InstallDBTransferTools(args[0], args[1]); err != nil {
			return fail(annotateViaErr(workerVia, err))
		}
		return out(nil)
	case "native-plan", "native-run":
		m := req.NativeMigration
		if m == nil || m.Worker.Config == "" || m.Worker.Target == "" {
			return fail(errors.New("请选择执行迁移的 SSH 服务器"))
		}
		src, err := connArg()
		if err != nil {
			return fail(err)
		}
		if src.Kind != dbx.Postgres && src.Kind != dbx.MySQL {
			return fail(errors.New("服务器端迁移支持 MySQL、MariaDB 和 PostgreSQL"))
		}
		canRelay := m.Scope != "instance" || src.Kind == dbx.Postgres
		if m.Relay && !canRelay {
			return fail(errors.New("通过本机中转支持整库、指定表和 PostgreSQL 实例克隆"))
		}
		worker, err := newEngine(&m.Worker)
		if err != nil {
			return fail(err)
		}
		var tunnels []dbx.Tunnel
		defer func() {
			for _, tunnel := range tunnels {
				tunnel.Close()
			}
		}()
		endpoint := func(cn *dbx.Conn, database string, dial *engine.DBTransferDial) (proto.DBEndpoint, error) {
			host, port := cn.Host, cn.Port
			sameVia := cn.Via != nil && filepath.Clean(cn.Via.Config) == filepath.Clean(m.Worker.Config) && cn.Via.Target == m.Worker.Target
			useRelay := m.Relay && !sameVia
			if cn.Via != nil && !sameVia && !useRelay && (cn.Container != "" || strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()) {
				if canRelay {
					return proto.DBEndpoint{}, &proto.DBTransferProblem{Code: "relay-required", Message: "执行服务器无法直接连接另一台 SSH 主机的本地地址或容器。请启用通过本机中转，或选择执行服务器能直接访问的数据库连接"}
				}
				return proto.DBEndpoint{}, errors.New("经 SSH 使用本地地址或容器的数据库需要从同一台服务器执行，请选择执行服务器可直接访问的连接")
			}
			if useRelay && cn.TLS == "verify" {
				return proto.DBEndpoint{}, fmt.Errorf("%s 启用了 TLS 主机名校验，原生工具无法通过中转端口校验原主机名，请使用服务器直连", cn.Name)
			}
			var tunnel dbx.Tunnel
			if cn.Via != nil && (useRelay || cn.Container != "") {
				var err error
				tunnel, err = openTunnel(cn.Via)
				if err != nil {
					return proto.DBEndpoint{}, err
				}
				tunnels = append(tunnels, tunnel)
			}
			if tunnel != nil && cn.Container != "" {
				addr, err := tunnel.ContainerAddr(cio.ctx, cn.Container, port)
				if err != nil {
					return proto.DBEndpoint{}, annotateViaErr(cn.Via, err)
				}
				var rawPort string
				host, rawPort, err = net.SplitHostPort(addr)
				if err != nil {
					return proto.DBEndpoint{}, err
				}
				port, _ = strconv.Atoi(rawPort)
			}
			if useRelay {
				addr := net.JoinHostPort(host, strconv.Itoa(port))
				if tunnel != nil {
					*dial = func(ctx context.Context) (net.Conn, error) { return tunnel.Dial(ctx, addr) }
				} else {
					direct := &net.Dialer{}
					*dial = func(ctx context.Context) (net.Conn, error) { return direct.DialContext(ctx, "tcp", addr) }
				}
			}
			pw, _, err := password(cn, false)
			return proto.DBEndpoint{Host: host, Port: port, User: cn.User, Password: pw, Database: database, TLS: cn.TLS}, err
		}
		sourceDB := dbArg()
		if m.Scope == "instance" {
			sourceDB = ""
		}
		var sourceDial, targetDial engine.DBTransferDial
		source, err := endpoint(src, sourceDB, &sourceDial)
		if err != nil {
			return fail(err)
		}
		var target proto.DBEndpoint
		var targetName string
		if m.TargetConn != "" {
			dst, err := dbx.Get(m.TargetConn)
			if err != nil {
				return fail(err)
			}
			if dst.Kind != src.Kind || dst.ReadOnly {
				return fail(errors.New("请选择同引擎且可写的目标连接"))
			}
			if src.ID == dst.ID && sourceDB == m.TargetDB {
				return fail(errors.New("源和目标相同"))
			}
			target, err = endpoint(dst, m.TargetDB, &targetDial)
			if err != nil {
				return fail(err)
			}
			targetName = dst.Name
		}
		request := proto.DBTransfer{Plan: sub == "native-plan", Engine: src.Kind, Scope: m.Scope, Source: source, Target: target,
			Tables: m.Tables, Threads: m.Threads, Directory: m.Directory, TempDir: m.TempDir, SourceSSH: m.SourceSSH,
			AllowLocalInfile: m.AllowLocalInfile, AllowDumpFallback: m.AllowDumpFallback, CreateTargetDB: m.CreateTargetDB}
		result, err := worker.DBTransfer(m.Worker.Target, request, sourceDial, targetDial)
		if err != nil {
			err = annotateViaErr(&m.Worker, err)
		}
		if !request.Plan {
			object := targetName
			if m.Directory != "" {
				object += " / " + m.Directory
			} else {
				object += " / " + m.TargetDB
			}
			auditErr := err
			if auditErr != nil {
				auditErr = errors.New("数据库原生迁移失败，详见本次执行结果")
			}
			worker.Audit(m.Worker.Target, "db-native-migration", strings.TrimPrefix(object, " / "), "源连接 "+src.Name+"，范围 "+m.Scope, auditErr)
		}
		if err != nil {
			return fail(err)
		}
		if !request.Plan && result.Directory != "" {
			rep.Info("克隆数据目录 %s", result.Directory)
		}
		return out(result)
	case "migrate-plan", "migrate-run":
		if req.Migration == nil || req.Migration.TargetConn == "" || req.Migration.TargetDB == "" || dbArg() == "" {
			return fail(errors.New("请选择源库和目标库"))
		}
		source, err := connArg()
		if err != nil {
			return fail(err)
		}
		dest, err := dbx.Get(req.Migration.TargetConn)
		if err != nil {
			return fail(err)
		}
		if source.Kind != dest.Kind || (source.Kind != dbx.Postgres && source.Kind != dbx.MySQL) {
			return fail(errors.New("请选择同引擎的 MySQL 或 PostgreSQL 连接"))
		}
		if source.ID == dest.ID && dbArg() == req.Migration.TargetDB {
			return fail(errors.New("源库和目标库相同"))
		}
		if dest.ReadOnly {
			return fail(errors.New("目标数据库连接是只读的"))
		}
		src, closeSrc, err := open(source, false)
		if err != nil {
			return fail(err)
		}
		defer closeSrc()
		dst, closeDst, err := open(dest, false)
		if err != nil {
			return fail(err)
		}
		defer closeDst()
		o := req.Migration.MigrationOptions
		ctx, db := cio.ctx, dbArg()
		if sub == "migrate-plan" {
			plan, err := src.PlanMigration(ctx, db, dst, o)
			if err != nil {
				return fail(err)
			}
			return out(plan)
		}
		rep.Step("检查 %s / %s → %s / %s", source.Name, db, dest.Name, o.TargetDB)
		r, err := src.Migrate(ctx, db, dst, o, func(s string) { rep.Step("%s", s) }, func(n int64) { rep.Progress("已传输", n, 0) })
		const kind = "db-migrate"
		object := dest.Name + " / " + o.TargetDB
		detail := "从 " + source.Name + " / " + db + " 迁移数据库"
		if r != nil {
			summary := fmt.Sprintf("已提交 %d 张表、%d 行，跳过 %d 张非空表", len(r.Completed), r.Rows, len(r.Skipped))
			detail += "，" + summary
			if err == nil {
				rep.Info("迁移完成，%s", summary)
			} else {
				rep.Warn("%s，已建表 %d 张。请根据任务结果检查目标库。", summary, len(r.Created))
				if len(r.Created) > 0 {
					rep.Warn("已建表 %v", r.Created)
				}
				if len(r.Completed) > 0 {
					rep.Warn("已提交的表 %v", r.Completed)
				}
			}
		}
		var remoteAudit *engine.Engine
		if dest.Via != nil {
			remoteAudit, _ = newEngine(dest.Via)
		}
		auditErr := err
		if auditErr != nil {
			auditErr = errors.New("数据库迁移失败，详见本次执行结果")
		}
		if remoteAudit == nil {
			engine.AuditLocal((&engine.Engine{Settings: st, Getenv: cio.getenv}).Actor(), kind, object, detail, auditErr)
		} else {
			remoteAudit.Audit(dest.Via.Target, kind, object, detail, auditErr)
		}
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "list":
		cs, status, err := dbx.ListWithCleanup()
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"connections": cs, "opened": dbx.Default.Opened(), "pendingCount": status.PendingCount})
	case "cleanup-credentials":
		status, err := dbx.RetryCredentialCleanup()
		if err != nil {
			return fail(err)
		}
		return out(status)
	case "save":
		cn, err := connFromEnv()
		if err != nil {
			return fail(err)
		}
		var pw, aiPw *string
		if v := cio.getenv("FERRY_DB_NEW_PASSWORD"); v != "" {
			pw = &v
		}
		if v := cio.getenv("FERRY_DB_NEW_AI_PASSWORD"); v != "" {
			aiPw = &v
		}
		saved, err := dbx.SaveWithStatus(*cn, pw, aiPw)
		if err != nil {
			return fail(err)
		}
		dbx.Default.Close(saved.ID)
		return out(saved)
	case "remove":
		if len(args) == 0 {
			return fail(errors.New("用法：ferry db remove <连接 ID>"))
		}
		status, err := dbx.RemoveWithStatus(args[0])
		if err != nil {
			return fail(err)
		}
		dbx.Default.Close(args[0])
		return out(struct {
			Removed string `json:"removed"`
			dbx.CleanupStatus
		}{args[0], status})
	case "creds":
		if req.Via == nil || req.Cred == nil {
			return fail(errors.New("FERRY_DB_REQ 里要有 via、cred"))
		}
		e, err := newEngine(req.Via)
		if err != nil {
			return fail(err)
		}
		cred, err := e.DBCredentials(req.Via.Target, *req.Cred)
		if err != nil {
			return fail(annotateViaErr(req.Via, err))
		}
		return out(cred)
	case "close":
		if len(args) > 0 && req.Session != "" {
			dbx.Default.CloseSession(args[0], req.Session)
		} else if len(args) > 0 {
			dbx.Default.Close(args[0])
		} else {
			dbx.Default.Close("")
		}
		return out(map[string]any{})
	case "test":
		cn, err := connFromEnv()
		if err != nil {
			return fail(err)
		}
		if err := cn.Check(); err != nil {
			return fail(err)
		}
		probe := *cn
		probe.ID = "test" // 单独的 Manager：不进打开着的连接表，用完就关
		pw, _, err := password(cn, true)
		if err != nil {
			return fail(err)
		}
		m := &dbx.Manager{}
		cl, release, err := m.Open(cio.ctx, &probe, pw, openTunnel)
		if err != nil {
			err = annotateViaErr(cn.Via, err)
			var ne *dbx.NeedPasswordError
			if errors.As(err, &ne) {
				return fail(fmt.Errorf("密码不对：%s", ne.Msg))
			}
			return fail(err)
		}
		defer release()
		dbs, err := cl.Databases(cio.ctx)
		if err != nil {
			return fail(err)
		}
		// AI 用的账号也试一下
		if cn.AI && cn.AIUser != "" {
			aiPw := cio.getenv("FERRY_DB_NEW_AI_PASSWORD")
			if aiPw == "" && cn.ID != "" {
				if v, ok, err := dbx.StoredPassword(cn.ID, true); err == nil && ok {
					aiPw = v
				}
			}
			ai := *cn.ForAI()
			ai.ID = "test-ai"
			_, arelease, err := m.Open(cio.ctx, &ai, aiPw, openTunnel)
			if err != nil {
				err = annotateViaErr(cn.Via, err)
				var ne *dbx.NeedPasswordError
				if errors.As(err, &ne) {
					return fail(fmt.Errorf("AI 用的账号 %s 连不上，密码不对：%s", cn.AIUser, ne.Msg))
				}
				return fail(fmt.Errorf("AI 用的账号 %s 连不上：%w", cn.AIUser, err))
			}
			arelease()
		}
		return out(map[string]any{"version": cl.Version, "databases": dbs, "encrypted": cl.Encrypted, "viaSSH": cn.Via != nil})
	case "csv-preview": // 导入 CSV 前看前几行（不连数据库）
		if req.CSV == nil {
			return fail(errors.New("没有选 CSV 文件"))
		}
		p, err := dbx.PreviewCSV(req.CSV.CSVOptions)
		if err != nil {
			return fail(err)
		}
		return out(p)
	case "queries", "query-load", "query-save", "query-rename", "query-delete", "backups", "backup-delete": // 这台电脑上存的查询、备份（不连数据库）
		cn, err := connArg()
		if err != nil {
			return fail(err)
		}
		db := dbArg()
		switch sub {
		case "queries":
			items, err := dbx.ListQueries(cn.ID, db)
			if err != nil {
				return fail(err)
			}
			return out(map[string]any{"items": items, "dir": dbx.QueriesDir(cn.ID, db)})
		case "query-load":
			text, err := dbx.ReadQuery(cn.ID, db, req.Name)
			if err != nil {
				return fail(err)
			}
			return out(map[string]any{"name": req.Name, "sql": text})
		case "query-save":
			name, err := dbx.SaveQuery(cn.ID, db, req.Name, req.Old, req.SQL, req.Overwrite)
			if err != nil {
				return fail(err)
			}
			return out(map[string]any{"name": name})
		case "query-rename":
			name, err := dbx.RenameQuery(cn.ID, db, req.Old, req.Name)
			if err != nil {
				return fail(err)
			}
			return out(map[string]any{"name": name})
		case "query-delete":
			if err := dbx.DeleteQuery(cn.ID, db, req.Name); err != nil {
				return fail(err)
			}
			return out(map[string]any{})
		case "backups":
			items, err := dbx.ListBackups(cn.ID, db)
			if err != nil {
				return fail(err)
			}
			return out(map[string]any{"items": items, "dir": dbx.BackupsDir(cn.ID, db)})
		default: // backup-delete
			if err := dbx.DeleteBackup(cn.ID, db, req.Name); err != nil {
				return fail(err)
			}
			return out(map[string]any{})
		}
	case "danger": // 执行前看哪些语句危险（查询窗口、确认框用；不连数据库）
		cn, err := connArg()
		if err != nil {
			return fail(err)
		}
		// 每段都按语法再拆一遍：查询窗口把整段 SQL 当一条传来，一行里也可能写了几条
		var stmts []string
		for _, s := range append(req.Stmts, req.SQL) {
			stmts = append(stmts, dbx.Split(cn.Kind, s)...)
		}
		dangers := []string{}
		if cn.Kind != dbx.Redis {
			dangers = dbx.Dangers(cn.Kind, stmts, false)
		}
		return out(map[string]any{"dangers": dangers, "count": len(stmts)})
	}

	cn, err := connArg()
	if err != nil {
		return fail(err)
	}
	if cn.LimitedDesktop() && !limitedDBCommand(cn, sub) {
		return fail(fmt.Errorf("这个数据库连接不支持 %s", sub))
	}
	if sub == "ai-exec" {
		if strings.TrimSpace(req.DBCheck) == "" {
			return fail(errors.New("缺少数据库连接确认快照，请重新请求"))
		}
		if req.DBCheck != cn.ApprovalKey() {
			return fail(errors.New("数据库连接设置在确认后发生变化，请重新请求"))
		}
		if err := engine.AIDBWriteAllowed(cn); err != nil {
			return fail(err)
		}
		db := dbArg()
		if db == "" {
			db = cn.Database
		}
		if err := dbx.CheckAIWriteStmts(cn.Kind, db, req.Stmts); err != nil {
			return fail(err)
		}
	}
	var cl *dbx.Client
	var release func()
	if sub == "ai-exec" || sub == "estimate" {
		// AI 的改动：和 AI 查询一样的账号（设了 AI 用的账号时用那个）
		e := &engine.Engine{Rep: rep, Settings: st, AcceptNewHostKey: st.Connect.AcceptNewHostKey, Pool: cio.pool, Ctx: cio.ctx, Getenv: cio.getenv}
		cl, release, err = e.OpenAIDB(cn)
		if err != nil {
			err = annotateViaErr(cn.Via, err)
		}
	} else {
		cl, release, err = open(cn, false)
	}
	if err != nil {
		return fail(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	ctx := cio.ctx
	db := dbArg()
	// 严格只读操作遇 SSH 隧道突发断开时自动淘汰死连接并无感重连 1 次（绝不重试写操作）。
	canRetryRead := func() bool {
		if sub == "ai-exec" || sub == "estimate" || cn.Via == nil || ctx.Err() != nil || cl.TunnelAlive() {
			return false
		}
		dbx.Default.Retire(cn.ID, cl)
		if release != nil {
			release()
			release = nil
		}
		cl2, rel2, oerr := open(cn, false)
		if oerr != nil {
			return false
		}
		cl, release = cl2, rel2
		return true
	}
	// auditDB 改动数据库：记审计（经服务器连的记到那台服务器上和这台电脑上，直接连的只记这台电脑上）
	auditDB := func(detail string, err error) {
		kind, obj := "db-exec", cn.Name
		if cn.Kind == dbx.Redis {
			kind = "redis-exec"
		}
		if err != nil {
			// 数据库/Redis/MongoDB 原始错误可能回显口令、命令值、文档片段或冲突字段值；原错误只给当前调用方。
			err = sanitizeAuditDBError(cn.Kind)
		}
		if db != "" {
			obj += " / " + db
		}
		if cn.Via != nil {
			// 常驻 serve 模式下走 SSH 写远程审计放到后台执行，避免保存改动 / 执行写语句时卡住界面刷新。
			if cio.served {
				via := *cn.Via
				settingsCopy := st
				pool := cio.pool
				getenv := cio.getenv
				bgAuditWG.Add(1)
				safe.Go("记录数据库审计", func() {
					defer bgAuditWG.Done()
					bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					if f, ferr := config.LoadWithLocal(via.Config); ferr == nil {
						e := &engine.Engine{
							File:             f,
							Rep:              ui.NewConsoleTo(io.Discard, false),
							Settings:         settingsCopy,
							AcceptNewHostKey: settingsCopy.Connect.AcceptNewHostKey,
							Pool:             pool,
							Ctx:              bgCtx,
							Getenv:           getenv,
						}
						e.Audit(via.Target, kind, obj, detail, err)
						return
					}
					e := &engine.Engine{Settings: settingsCopy, Getenv: getenv}
					engine.AuditLocal(e.Actor(), kind, obj, detail, err)
				})
				return
			}
			if e, eerr := newEngine(cn.Via); eerr == nil {
				e.Audit(cn.Via.Target, kind, obj, detail, err)
				return
			}
		}
		e := &engine.Engine{Settings: st, Getenv: cio.getenv}
		engine.AuditLocal(e.Actor(), kind, obj, detail, err)
	}
	needRedis := func() error {
		if cn.Kind != dbx.Redis {
			return fmt.Errorf("db %s 只能用在 Redis 连接上", sub)
		}
		return nil
	}
	needDB := func() error {
		if db == "" && cn.Kind == dbx.MySQL {
			return fmt.Errorf("用法：ferry db %s <连接> <库>", sub)
		}
		return nil
	}
	needTable := func() error {
		if err := needDB(); err != nil {
			return err
		}
		if req.Table == "" {
			return errors.New("没有指定表")
		}
		return nil
	}

	for attempt := 0; attempt < 2; attempt++ {
		switch sub {
		case "info", "databases":
			dbs, err := cl.Databases(ctx)
			if err != nil {
				if attempt == 0 && canRetryRead() {
					continue
				}
				return fail(err)
			}
			return out(map[string]any{"version": cl.Version, "kind": cn.Kind, "readOnly": cn.ReadOnly, "databases": dbs})
		case "tables":
			if err := needDB(); err != nil {
				return fail(err)
			}
			get := cl.Tables
			if req.Detail {
				get = cl.TablesDetail
			}
			ts, err := get(ctx, db)
			if err != nil {
				if attempt == 0 && canRetryRead() {
					continue
				}
				return fail(err)
			}
			return out(map[string]any{"tables": ts})
		case "columns":
			if err := needDB(); err != nil {
				return fail(err)
			}
			cols, err := cl.SchemaColumns(ctx, db)
			if err != nil {
				if attempt == 0 && canRetryRead() {
					continue
				}
				return fail(err)
			}
			return out(map[string]any{"columns": cols})
		case "table":
			if err := needTable(); err != nil {
				return fail(err)
			}
			ti, err := cl.TableInfo(ctx, db, req.Schema, req.Table)
			if err != nil {
				if attempt == 0 && canRetryRead() {
					continue
				}
				return fail(err)
			}
			return out(ti)
		case "rows":
			if err := needTable(); err != nil {
				return fail(err)
			}
			r, err := cl.Rows(ctx, db, req.Schema, req.Table, req.browse())
			if err != nil {
				if attempt == 0 && canRetryRead() {
					continue
				}
				return fail(err)
			}
			return out(r)
		case "count":
			if err := needTable(); err != nil {
				return fail(err)
			}
			n, err := cl.Count(ctx, db, req.Schema, req.Table, req.browse())
			if err != nil {
				if attempt == 0 && canRetryRead() {
					continue
				}
				return fail(err)
			}
			return out(map[string]any{"count": n})
		default:
			goto nonRetrySwitch
		}
	}
nonRetrySwitch:
	switch sub {
	case "query":
		rs, err := cl.Query(ctx, db, req.SQL, dbx.QueryOptions{Session: req.Session, Max: req.Max, Stop: req.Stop, ContinueOnError: req.ContinueOnError})
		if !cn.ReadOnly {
			if detail := dbx.QueryAudit(cn.Kind, rs); detail != "" {
				auditDB(detail, err)
			}
		}
		if err != nil {
			if js != nil && len(rs) > 0 {
				js.Result(false, map[string]any{"results": rs}, err)
				return 1
			}
			return fail(err)
		}
		return out(map[string]any{"results": rs})
	case "apply":
		if err := needTable(); err != nil {
			return fail(err)
		}
		ti, err := cl.TableInfoCached(ctx, db, req.Schema, req.Table, 30*time.Second)
		if err != nil {
			return fail(err)
		}
		stmts, err := dbx.ChangeSQL(cn.Kind, db, ti, req.Changes)
		if err != nil {
			return fail(err)
		}
		if req.Preview {
			sqls := []string{}
			for _, s := range stmts {
				sqls = append(sqls, s.Preview(cn.Kind))
			}
			return out(map[string]any{
				"sql":           sqls,
				"transactional": dbx.IsTransactionalEngine(cn.Kind, ti.Engine),
				"engine":        ti.Engine,
			})
		}
		r, err := cl.ApplyTable(ctx, db, ti, stmts)
		sqls := []string{}
		for _, s := range stmts {
			sqls = append(sqls, s.Preview(cn.Kind))
		}
		detail := dbx.SQLSummary(cn.Kind, sqls)
		if err == nil {
			detail = fmt.Sprintf("已提交 rows=%d\n%s", r.Affected, detail)
		}
		auditDB(detail, err)
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "design":
		if err := needDB(); err != nil {
			return fail(err)
		}
		if req.Design == nil {
			return fail(errors.New("没有表的设计"))
		}
		var orig *dbx.TableInfo
		if req.Design.Orig != "" {
			if orig, err = cl.TableInfo(ctx, db, req.Design.Schema, req.Design.Orig); err != nil {
				return fail(err)
			}
		}
		stmts, err := dbx.DesignSQL(cn.Kind, db, *req.Design, orig)
		if err != nil {
			return fail(err)
		}
		if stmts == nil {
			stmts = []string{} // 没有改动
		}
		return out(map[string]any{"sql": stmts})
	case "op":
		stmts, err := dbx.OpSQL(cn.Kind, db, req.Schema, req.Op, req.Args)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"sql": stmts})
	case "exec":
		if len(req.Stmts) == 0 {
			return fail(errors.New("没有要执行的语句"))
		}
		if req.Transactional && cn.Kind == dbx.Postgres {
			rs, rolledBack, err := cl.ExecTx(ctx, db, req.Stmts)
			auditDetail, auditErr := dbx.ExecAudit(cn.Kind, req.Stmts, rs, err)
			if rolledBack {
				if auditDetail == "" {
					auditDetail = "事务已回滚"
				} else {
					auditDetail = "事务已回滚；" + auditDetail
				}
				if auditErr == nil {
					auditErr = errors.New("SQL 事务已回滚")
				}
			}
			auditDB(auditDetail, auditErr)
			if err != nil {
				if js != nil && (len(rs) > 0 || rolledBack) {
					js.Result(false, map[string]any{"results": rs, "rolledBack": rolledBack}, err)
					return 1
				}
				return fail(err)
			}
			return out(map[string]any{"results": rs, "rolledBack": rolledBack})
		}
		rs, err := cl.Exec(ctx, db, req.Stmts)
		auditDB(dbx.ExecAudit(cn.Kind, req.Stmts, rs, err))
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"results": rs})
	case "estimate": // 确认框里估算 UPDATE、DELETE 会影响多少行（EXPLAIN，不执行）
		est, err := cl.EstimateRows(ctx, db, req.Stmts)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"estimates": est, "text": dbx.EstimateText(req.Stmts, est), "candidates": len(dbx.EstimateCandidates(cn.Kind, req.Stmts))})
	case "ai-exec": // 执行编程软件请求、用户在桌面版同意了的改动。
		unit := "语句"
		if cn.Kind == dbx.Redis {
			unit = "命令"
		} else if cn.Kind == dbx.MongoDB {
			unit = "操作"
		}
		rep.Step("在 %s 执行 %d 条%s", cn.Name, len(req.Stmts), unit)
		r, err := cl.AIExec(ctx, db, req.Stmts)
		if err == nil && !r.OK {
			err = engine.AIExecError(r)
		}
		switch cn.Kind {
		case dbx.Redis:
			auditDB(redisBatchAuditSummary(req.Stmts), err)
		case dbx.MongoDB:
			auditDB(mongoBatchAuditSummary(req.Stmts), err)
		default:
			auditDB(dbx.SQLSummary(cn.Kind, req.Stmts), err)
		}
		if err != nil {
			return fail(err)
		}
		for i, x := range r.Results {
			switch {
			case x.Affected != nil:
				rep.Info("第 %d 条：影响 %d 行", i+1, *x.Affected)
			case x.ReplyText != "":
				rep.Info("第 %d 条 %s：%s", i+1, x.SQL, strings.SplitN(x.ReplyText, "\n", 2)[0])
			}
		}
		return out(r)
	case "export":
		if strings.TrimSpace(req.Out) == "" {
			return fail(errors.New("没有选保存到哪里"))
		}
		r, err := cl.Export(ctx, db, dbx.ExportOptions{Format: req.Format, NullMarker: req.NullMarker, Session: req.Session, SessionRev: req.SessionRev, Out: req.Out, Schema: req.Schema, Table: req.Table, Query: req.SQL, Browse: req.browse()},
			func(n int64) { rep.Info("已导出 %d 行", n) })
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "backup-check":
		if strings.TrimSpace(req.File) == "" {
			return fail(errors.New("没有选 SQL 文件"))
		}
		r, err := cl.CheckRestoreSQLWithProgress(ctx, db, req.File, func(done, total int64) {
			rep.Progress("预检 SQL 文件", done, total)
		})
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "explain":
		r, err := cl.Explain(ctx, db, req.SQL)
		if err != nil && canRetryRead() {
			r, err = cl.Explain(ctx, db, req.SQL)
		}
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "sqlite-refresh":
		if cn.Kind != dbx.SQLite || cn.Via == nil {
			return fail(errors.New("只有经 SSH 连接的远程 SQLite 支持刷新快照"))
		}
		if err := cl.RefreshSQLite(ctx); err != nil {
			return fail(annotateViaErr(cn.Via, err))
		}
		return out(map[string]any{"version": cl.Version, "refreshed": true})
	case "mongo-find":
		r, err := cl.MongoDocuments(ctx, db, req.Table, req.Mongo)
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "mongo-indexes":
		r, err := cl.MongoIndexes(ctx, db, req.Table)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"indexes": r})
	case "mongo-write":
		if req.MongoWrite == nil {
			return fail(errors.New("缺少 MongoDB 写操作参数"))
		}
		r, err := cl.MongoWrite(ctx, db, req.Table, *req.MongoWrite)
		auditDB(mongoWriteAuditSummary(req.Table, *req.MongoWrite, r), err)
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "mongo-export":
		if strings.TrimSpace(req.Out) == "" {
			return fail(errors.New("没有选保存到哪里"))
		}
		r, err := cl.MongoExport(ctx, db, req.Table, req.Mongo.Filter, req.Out,
			func(n int64) { rep.Info("已导出 %d 个文档", n) })
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "redis-stats":
		if err := needRedis(); err != nil {
			return fail(err)
		}
		r, err := cl.RedisStats(ctx, req.Limit)
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "redis-keys":
		if err := needRedis(); err != nil {
			return fail(err)
		}
		var o dbx.RedisScan
		if req.Scan != nil {
			o = *req.Scan
		}
		r, err := cl.RedisKeys(ctx, db, o)
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "redis-get":
		if err := needRedis(); err != nil {
			return fail(err)
		}
		if req.Get == nil {
			return fail(errors.New("没有指定键"))
		}
		r, err := cl.RedisGet(ctx, db, *req.Get)
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "redis-edit":
		if err := needRedis(); err != nil {
			return fail(err)
		}
		if req.Edit == nil {
			return fail(errors.New("没有要做的改动"))
		}
		r, err := cl.RedisApply(ctx, db, *req.Edit)
		auditDB(redisEditAuditSummary(*req.Edit), err)
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "redis-cmd":
		if err := needRedis(); err != nil {
			return fail(err)
		}
		n, err := dbx.ParseRedisDB(db)
		if err != nil {
			return fail(err)
		}
		if db == "" {
			n, _ = dbx.ParseRedisDB(cn.Database)
		}
		r, err := cl.RedisCommand(ctx, req.Session, n, req.Line, req.Confirm)
		if err == nil && r.Write {
			var rerr error
			if r.Reply != nil && r.Reply.T == "err" {
				rerr = fmt.Errorf("%v", r.Reply.V)
			}
			auditDB(redisCommandAuditSummary(req.Line), rerr)
		}
		if err != nil {
			return fail(err)
		}
		return out(r)
	case "import-sql": // 执行 SQL 文件（边读边执行，同一条连接）
		if strings.TrimSpace(req.File) == "" {
			return fail(errors.New("没有选 SQL 文件"))
		}
		if cn.Kind == dbx.Postgres || cn.Kind == dbx.MySQL {
			rep.Step("预检 SQL 文件依赖…")
		}
		startedExec := false
		opts := dbx.ImportSQLOptions{
			File:              req.File,
			Continue:          req.Continue,
			BatchInserts:      req.BatchInserts,
			StartOffset:       req.StartOffset,
			AllowExternalDeps: req.AllowExternalDeps,
			OnPreflight: func(done, total int64) {
				rep.Progress("预检 SQL 文件", done, total)
			},
		}
		r, err := cl.ImportSQL(ctx, db, opts, func(done, total, n int64) {
			if !startedExec {
				startedExec = true
				rep.Step("在 %s 执行 %s", cn.Name, req.File)
			}
			rep.Progress(fmt.Sprintf("已执行 %d 条语句", n), done, total)
		})
		if r != nil {
			for _, e := range r.Errors {
				rep.Warn("%s执行失败", e.StatementLabel())
			}
			if err == nil && (r.Failed > 0 || r.Stopped) {
				err = &dbx.ImportSQLStoppedError{Result: *r}
			}
		}
		auditDB("执行 SQL 文件 "+req.File, err)
		if err != nil {
			return fail(err)
		}
		rep.Info("执行了 %d 条语句，提交结果以数据库为准", r.Stmts)
		return out(r)
	case "import-csv": // 把 CSV 导进一张表（一个事务，失败全部撤回）
		if req.CSV == nil || req.CSV.File == "" {
			return fail(errors.New("没有选 CSV 文件"))
		}
		rep.Step("把 %s 导进 %s", req.CSV.File, req.CSV.Table)
		r, err := cl.ImportCSV(ctx, db, *req.CSV, func(done, total, n int64) {
			rep.Progress(fmt.Sprintf("已处理 %d 行", n), done, total)
		})
		auditDB(fmt.Sprintf("把 CSV %s 导进表 %s", req.CSV.File, req.CSV.Table), err)
		if err != nil {
			return fail(err)
		}
		rep.Info("%s", r.CSVSummary())
		return out(r)
	case "routines":
		rs, err := cl.Routines(ctx, db)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"routines": rs})
	case "routine":
		if req.Routine == nil {
			return fail(errors.New("没有指定函数"))
		}
		def, err := cl.RoutineDef(ctx, db, *req.Routine)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"sql": def})
	case "routine-save": // routine 为空是新建
		err := cl.SaveRoutine(ctx, db, req.Routine, req.SQL)
		auditDB(dbx.SQLSummary(cn.Kind, []string{req.SQL}), err)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{})
	case "triggers":
		ts, err := cl.Triggers(ctx, db, req.Schema, req.Table)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"triggers": ts})
	case "trigger":
		if req.Trigger == nil {
			return fail(errors.New("没有指定触发器"))
		}
		def, err := cl.TriggerDef(ctx, db, *req.Trigger)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"sql": def})
	case "trigger-save": // trigger 为空是新建
		err := cl.SaveTrigger(ctx, db, req.Trigger, req.SQL)
		auditDB(dbx.SQLSummary(cn.Kind, []string{req.SQL}), err)
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{})
	case "backup": // 备份整个库：导出结构和数据到这台电脑上的备份目录
		if err := needDB(); err != nil {
			return fail(err)
		}
		p, err := dbx.NewBackupPath(cn.ID, db, time.Now())
		if err != nil {
			return fail(err)
		}
		rep.Step("备份 %s / %s 到 %s", cn.Name, db, p)
		r, err := cl.Dump(ctx, db, dbx.DumpOptions{Out: p, Data: true, Backup: true}, func(msg string) { rep.Info("%s", msg) })
		if err != nil {
			return fail(err)
		}
		return out(map[string]any{"path": p, "result": r})
	case "dump": // 导出结构（Data 为 true 时连数据一起）成 SQL 文件
		if strings.TrimSpace(req.Out) == "" {
			return fail(errors.New("没有选保存到哪里"))
		}
		if err := needDB(); err != nil {
			return fail(err)
		}
		r, err := cl.Dump(ctx, db, dbx.DumpOptions{Out: req.Out, Schema: req.Schema, Tables: req.Tables, LiteralTables: req.LiteralTables, Data: req.Data}, func(msg string) { rep.Info("%s", msg) })
		if err != nil {
			return fail(err)
		}
		for _, n := range r.Omissions {
			rep.Warn("未导出 %s", n)
		}
		return out(r)
	}
	return fail(fmt.Errorf("不认识的子命令 db %s", sub))
}

func limitedDBCommand(cn *dbx.Conn, sub string) bool {
	switch sub {
	case "info", "databases", "tables", "columns", "ai-exec", "estimate":
		return true
	case "table", "rows", "query", "export", "explain":
		return cn.Kind != dbx.MongoDB
	case "count":
		return cn.Kind == dbx.Kingbase
	case "sqlite-refresh":
		return cn.Kind == dbx.SQLite
	case "mongo-find", "mongo-export", "mongo-indexes", "mongo-write":
		return cn.Kind == dbx.MongoDB
	}
	return false
}

// annotateViaErr 为经 SSH 隧道或远端目标配置触发的未知主机与凭据错误补充来源配置路径与目标名，
// 使跨项目同名目标、多隧道迁移与跳板机场景能准确路由 TrustDialog / SecretDialog；
// 仅补齐空字段，绝不覆盖底层已填充的更具体信息（例如跳板机自身的目标名）。
func annotateViaErr(v *dbx.Via, err error) error {
	if err == nil || v == nil {
		return err
	}
	var uh *remote.UnknownHostError
	if errors.As(err, &uh) && uh != nil {
		if uh.Config == "" {
			uh.Config = v.Config
		}
		if uh.Target == "" {
			uh.Target = v.Target
		}
	}
	var ne *secret.NeedError
	if errors.As(err, &ne) && ne != nil {
		if ne.Config == "" {
			ne.Config = v.Config
		}
		if ne.Target == "" {
			ne.Target = v.Target
		}
	}
	return err
}

// browse 表数据的筛选、排序、翻页。
func (r *dbReq) browse() dbx.BrowseOptions {
	return dbx.BrowseOptions{Where: r.Where, Filters: r.Filters, Sorts: r.Sorts, Offset: r.Offset, Limit: r.Limit}
}
