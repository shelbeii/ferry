package dbnative

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/captain/ferry/internal/proto"
)

const (
	pgPhysical       = "pg_basebackup"
	myPhysical       = "MySQL Clone Plugin"
	maPhysical       = "mariadb-backup"
	mariaSourceQuery = "SELECT SHA2(CONCAT_WS(CHAR(0), @@hostname, @@port, @@datadir, @@version), 256)"
)

var (
	sshTargetPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:-]*$`)
	versionSeries    = regexp.MustCompile(`^[0-9]+\.[0-9]+`)
)

func (t *transfer) planPhysical(ctx context.Context) error {
	t.result.Directory = t.spec.Directory
	if t.spec.Engine == "postgres" || t.isMaria() {
		if t.target != nil {
			return errors.New("此引擎的物理克隆写入执行服务器上的新数据目录，请清空目标数据库连接")
		}
		if err := newDestination(t.spec.Directory); err != nil {
			return err
		}
		t.result.Warnings = append(t.result.Warnings, "克隆完成后，可用兼容的数据库版本从新目录启动实例。")
	}
	switch {
	case t.spec.Engine == "postgres":
		if t.spec.SourceSSH != "" {
			return errors.New("PostgreSQL 物理克隆通过数据库复制连接读取源实例")
		}
		t.result.Method = pgPhysical
		if err := requireTools(pgPhysical, "pg_verifybackup"); err != nil {
			return &proto.DBTransferProblem{Code: "missing-tools", Install: []string{"postgresql-client"}, Message: err.Error()}
		}
		return nil
	case t.isMaria():
		t.result.Method = maPhysical
		if err := requireTools(maPhysical, "mbstream"); err != nil {
			return err
		}
		if t.spec.SourceSSH != "" {
			if !sshTargetPattern.MatchString(t.spec.SourceSSH) {
				return errors.New("MariaDB 源 SSH 别名无效")
			}
			if err := requireTools("ssh"); err != nil {
				return err
			}
			if err := t.source.QueryRowContext(ctx, mariaSourceQuery).Scan(&t.mariaSourceID); err != nil {
				return err
			}
			return t.command(ctx, nil, "ssh", mariaSSHArgs(t.spec.SourceSSH, "command -v mariadb-backup >/dev/null && command -v mariadb >/dev/null")...)
		}
		if !localDBHost(t.spec.Source.Host) {
			return errors.New("MariaDB 物理备份需要在源数据库主机读取数据目录。请填写执行服务器已配置的源 SSH 别名")
		}
		return nil
	default:
		t.result.Method = myPhysical
		return t.mysqlCloneCheck(ctx)
	}
}

func localDBHost(s string) bool {
	return strings.EqualFold(s, "localhost") || net.ParseIP(s).IsLoopback()
}

func (t *transfer) mysqlCloneCheck(ctx context.Context) error {
	if t.target == nil {
		return errors.New("请选择已安装 Clone Plugin 的兼容目标 MySQL 实例")
	}
	if t.spec.SourceSSH != "" {
		return errors.New("MySQL 由接收实例直连源库，请清空源 SSH 别名")
	}
	if t.spec.Source.TLS == "verify" {
		return errors.New("MySQL Clone 的身份验证由接收实例的 clone_ssl_ca 等变量配置，请先配置接收实例，再在源连接选择要求加密")
	}
	if a, b := versionSeries.FindString(t.result.SourceVersion), versionSeries.FindString(t.result.TargetVersion); a == "" || a != b {
		return errors.New("源与目标 MySQL 须使用相同版本系列，具体兼容性由 Clone Plugin 校验")
	}
	if strings.Contains(t.spec.Source.Host, ":") {
		return errors.New("MySQL Clone 的源地址须使用域名或 IPv4")
	}
	var sourceID, targetID string
	for i, db := range []*sql.DB{t.source, t.target} {
		var enabled bool
		q := `SELECT EXISTS(SELECT 1 FROM information_schema.PLUGINS WHERE PLUGIN_NAME='clone' AND PLUGIN_STATUS='ACTIVE')`
		if err := db.QueryRowContext(ctx, q).Scan(&enabled); err != nil {
			return err
		}
		if !enabled {
			return fmt.Errorf("%s MySQL 实例需要启用 Clone Plugin", []string{"源", "目标"}[i])
		}
		id := &sourceID
		if i == 1 {
			id = &targetID
		}
		if err := db.QueryRowContext(ctx, "SELECT @@server_uuid").Scan(id); err != nil {
			return err
		}
	}
	if sourceID == targetID {
		return errors.New("源和目标是同一个 MySQL 实例")
	}
	var allowed string
	var currentDirectory string
	if err := t.target.QueryRowContext(ctx, "SELECT @@global.clone_valid_donor_list, @@datadir").Scan(&allowed, &currentDirectory); err != nil {
		return err
	}
	currentDirectory = path.Clean(currentDirectory)
	if t.spec.Directory == currentDirectory || strings.HasPrefix(t.spec.Directory, currentDirectory+"/") {
		return errors.New("新目录必须在接收实例正在使用的数据目录之外")
	}
	donor := net.JoinHostPort(t.spec.Source.Host, strconv.Itoa(t.spec.Source.Port))
	for _, entry := range strings.Split(allowed, ",") {
		if strings.EqualFold(strings.TrimSpace(entry), donor) {
			t.result.Warnings = append(t.result.Warnings, "目标 MySQL 写入指定的新目录，完成后可从新目录启动兼容实例。现有服务继续使用原数据目录。")
			return nil
		}
	}
	return fmt.Errorf("请在接收实例的 clone_valid_donor_list 中配置 %s", donor)
}

func (t *transfer) physical(ctx context.Context) error {
	if t.result.Method == myPhysical {
		return t.mysqlClone(ctx)
	}
	if err := os.Mkdir(t.spec.Directory, 0o700); err != nil {
		return fmt.Errorf("创建新目标目录：%w", err)
	}
	if t.result.Method == pgPhysical {
		work, err := os.MkdirTemp("", "ferry-pg-basebackup-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(work)
		passFile, err := pgPassFile(work, "source.pgpass", t.spec.Source)
		if err != nil {
			return err
		}
		t.stage("流式复制 PostgreSQL 实例文件和 WAL")
		if err := t.command(ctx, []string{"PGPASSFILE=" + passFile}, pgPhysical, "--dbname="+pgURL(t.spec.Source).String(),
			"--pgdata="+t.spec.Directory, "--wal-method=stream", "--checkpoint=fast", "--progress", "--verbose", "--no-password"); err != nil {
			return fmt.Errorf("克隆未完成，部分文件所在目录 %s：%w", t.spec.Directory, err)
		}
		t.stage("校验 PostgreSQL 物理备份清单")
		return t.command(ctx, nil, "pg_verifybackup", t.spec.Directory)
	}
	if err := t.mariaStream(ctx); err != nil {
		if os.Remove(t.spec.Directory) == nil {
			return err
		}
		return fmt.Errorf("克隆未完成，部分文件所在目录 %s：%w", t.spec.Directory, err)
	}
	t.stage("准备 MariaDB 数据文件")
	return t.command(ctx, nil, maPhysical, "--prepare", "--target-dir="+t.spec.Directory)
}

func (t *transfer) mysqlClone(ctx context.Context) error {
	t.stage("接收实例开始克隆 InnoDB 数据文件")
	dst, err := t.target.Conn(ctx)
	if err != nil {
		return err
	}
	defer dst.Close()
	var connID uint64
	if err := dst.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&connID); err == nil && connID > 0 {
		stopKill := context.AfterFunc(ctx, func() {
			kctx, kcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer kcancel()
			_, _ = t.target.ExecContext(kctx, "KILL QUERY "+strconv.FormatUint(connID, 10))
		})
		defer stopKill()
	}
	if _, err := dst.ExecContext(ctx, "SET SESSION sql_mode = 'NO_BACKSLASH_ESCAPES'"); err != nil {
		return err
	}
	pollEvery := t.clonePollInterval
	if pollEvery <= 0 {
		pollEvery = 2 * time.Second
	}
	pollCtx, stopPoll := context.WithCancel(ctx)
	pollExited := make(chan struct{})
	go func() {
		defer close(pollExited)
		tk := time.NewTicker(pollEvery)
		defer tk.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-tk.C:
			}
			pctx, pcancel := context.WithTimeout(pollCtx, 2*time.Second)
			rows, qerr := t.target.QueryContext(pctx, `SELECT STAGE, STATE, COALESCE(ESTIMATE, 0), COALESCE(DATA, 0) FROM performance_schema.clone_progress`)
			if qerr == nil {
				var curStage string
				var curEst, curData int64
				for rows.Next() {
					var stage, state string
					var est, data int64
					if rows.Scan(&stage, &state, &est, &data) == nil && (state == "In Progress" || curStage == "") {
						curStage, curEst, curData = stage, est, data
					}
				}
				rows.Close()
				if curStage != "" && (curData > 0 || curEst > 0) && pollCtx.Err() == nil {
					t.progress("MySQL 克隆 · "+curStage, curData, curEst)
				}
			}
			pcancel()
		}
	}()
	defer func() {
		stopPoll()
		<-pollExited
	}()

	e := t.spec.Source
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	ssl := " REQUIRE SSL"
	if e.TLS == "off" {
		ssl = " REQUIRE NO SSL"
	} else if e.TLS == "" {
		ssl = ""
	}
	query := fmt.Sprintf("CLONE INSTANCE FROM %s@%s:%d IDENTIFIED BY %s DATA DIRECTORY = %s%s", quote(e.User), quote(e.Host), e.Port, quote(e.Password), quote(t.spec.Directory), ssl)
	if _, err := dst.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("MySQL 克隆失败，请检查目标实例的 clone_status 和新数据目录：%s", t.filter(err.Error()))
	}
	return nil
}

func mariaSSHArgs(host, command string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"--", host, command,
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'" }

func mariaHost(source proto.DBEndpoint, remote bool) string {
	if remote {
		if source.TLS == "verify" && source.Host != "" {
			return source.Host
		}
		return "127.0.0.1"
	}
	if source.Host == "" || (strings.EqualFold(source.Host, "localhost") && source.TLS != "verify") {
		return "127.0.0.1"
	}
	return source.Host
}

func mariaRemoteScript(host string, port, threads int, tlsMode, sourceID string) string {
	needProto := "0"
	if strings.EqualFold(host, "localhost") {
		needProto = "1"
	}
	return `set -eu
umask 077
work=$(mktemp -d)
exec 3<&0 0</dev/null
child_pid=""
watcher_pid=""
use_setsid=0
if command -v setsid >/dev/null 2>&1; then
  use_setsid=1
fi
kill_child() {
  kc_sig="$1"
  kc_pid="$2"
  if [ "$use_setsid" -eq 1 ]; then
    kill -"$kc_sig" -"$kc_pid" 2>/dev/null || kill -"$kc_sig" "$kc_pid" 2>/dev/null || true
  else
    if ! (command -v pkill >/dev/null 2>&1 && pkill -"$kc_sig" -P "$kc_pid" 2>/dev/null); then
      if command -v ps >/dev/null 2>&1 && command -v awk >/dev/null 2>&1; then
        for kc_child in $(ps -e -o pid= -o ppid= 2>/dev/null | awk -v p="$kc_pid" '$2 == p { print $1 }' || true); do
          kill -"$kc_sig" "$kc_child" 2>/dev/null || true
        done
      fi
    fi
    kill -"$kc_sig" "$kc_pid" 2>/dev/null || true
  fi
}
child_alive() {
  pid="$1"
  if [ "$use_setsid" -eq 1 ]; then
    kill -0 -"$pid" 2>/dev/null || kill -0 "$pid" 2>/dev/null
  else
    kill -0 "$pid" 2>/dev/null
  fi
}
cleanup() {
  trap - EXIT HUP INT TERM
  if [ -n "$watcher_pid" ]; then
    kill -KILL "$watcher_pid" 2>/dev/null || true
    wait "$watcher_pid" 2>/dev/null || true
  fi
  if [ -z "$child_pid" ] && [ -f "$work/child.pid" ]; then
    child_pid=$(cat "$work/child.pid" 2>/dev/null || true)
  fi
  if [ -n "$child_pid" ]; then
    kill_child TERM "$child_pid"
    i=0
    while child_alive "$child_pid" && [ "$i" -lt 15 ]; do
      if sleep 0.1 2>/dev/null; then
        i=$((i + 1))
      else
        sleep 1
        i=$((i + 10))
      fi
    done
    kill_child KILL "$child_pid"
    wait "$child_pid" 2>/dev/null || true
  fi
  rm -rf -- "$work"
}
trap 'cleanup' EXIT
trap 'cleanup; exit 143' HUP INT TERM

cnf="$work/connection.cnf"
: > "$cnf"
cnf_done=0
while IFS= read -r line <&3; do
  if [ "$line" = "FERRY_CNF_END" ]; then
    cnf_done=1
    break
  fi
  printf '%s\n' "$line" >> "$cnf"
done
if [ "$cnf_done" -ne 1 ]; then
  printf '%s\n' '未收到完整的远端数据库连接凭据' >&2
  exit 1
fi

main_pid=$$
(
  while IFS= read -r _ <&3; do :; done
  if [ -f "$work/child.pid" ]; then
    cpid=$(cat "$work/child.pid" 2>/dev/null || true)
    if [ -n "$cpid" ]; then
      kill_child TERM "$cpid"
    fi
  fi
  kill -TERM "$main_pid" 2>/dev/null || true
) >/dev/null 2>&1 &
watcher_pid=$!
exec 3<&-

has_flag() {
  printf '%s\n' "$1" | grep -Eq "(^|[^A-Za-z0-9_-])$2([^A-Za-z0-9_-]|$)"
}

tls_args() {
  tool="$1"
  mode="$2"
  help="$3"
  if has_flag "$help" '--ssl-mode'; then
    case "$mode" in
      off)     printf '%s\n' '--ssl-mode=DISABLED' ;;
      require) printf '%s\n' '--ssl-mode=REQUIRED' ;;
      verify)  printf '%s\n' '--ssl-mode=VERIFY_IDENTITY' ;;
    esac
    return 0
  fi
  case "$mode" in
    off)
      if has_flag "$help" '--skip-ssl' || has_flag "$help" '--ssl'; then
        printf '%s\n' '--skip-ssl'
      fi
      ;;
    require)
      if ! has_flag "$help" '--ssl'; then
        printf '%s\n' "远端 $tool 不支持强制 TLS 加密（缺少 --ssl-mode 或 --ssl）" >&2
        return 1
      fi
      printf '%s\n' '--ssl'
      if has_flag "$help" '--ssl-verify-server-cert'; then
        printf '%s\n' '--skip-ssl-verify-server-cert'
      fi
      ;;
    verify)
      if ! has_flag "$help" '--ssl' || ! has_flag "$help" '--ssl-verify-server-cert'; then
        printf '%s\n' "远端 $tool 不支持严格校验证书与主机名（需要 --ssl-mode=VERIFY_IDENTITY 或 --ssl-verify-server-cert）" >&2
        return 1
      fi
      printf '%s\n' '--ssl' '--ssl-verify-server-cert'
      ;;
    '')
      if has_flag "$help" '--ssl-verify-server-cert'; then
        printf '%s\n' '--skip-ssl-verify-server-cert'
      fi
      ;;
  esac
}

db_host=` + shellQuote(host) + `
db_port=` + strconv.Itoa(port) + `
tls_mode=` + shellQuote(tlsMode) + `
need_proto=` + needProto + `

client_help=$(mariadb --help 2>&1 </dev/null || true)
client_tls=$(tls_args mariadb "$tls_mode" "$client_help")
client_proto=""
if [ "$need_proto" -eq 1 ] && has_flag "$client_help" '--protocol'; then
  client_proto='--protocol=TCP'
fi
if [ "$use_setsid" -eq 1 ]; then
  ( exec setsid mariadb --defaults-file="$cnf" $client_proto --host="$db_host" --port="$db_port" $client_tls --batch --skip-column-names --execute ` + shellQuote(mariaSourceQuery) + ` ) > "$work/source.id" </dev/null &
else
  mariadb --defaults-file="$cnf" $client_proto --host="$db_host" --port="$db_port" $client_tls --batch --skip-column-names --execute ` + shellQuote(mariaSourceQuery) + ` > "$work/source.id" </dev/null &
fi
child_pid=$!
printf '%s\n' "$child_pid" > "$work/child.pid"
set +e
wait "$child_pid"
rc=$?
set -e
child_pid=""
rm -f -- "$work/child.pid"
if [ "$rc" -ne 0 ]; then
  exit "$rc"
fi
actual=$(cat "$work/source.id")
if [ "$actual" != ` + shellQuote(sourceID) + ` ]; then
  printf '%s\n' '源 SSH 别名下的 MariaDB 与所选源连接不一致' >&2
  exit 1
fi

backup_help=$(mariadb-backup --help 2>&1 </dev/null || true)
backup_tls=$(tls_args mariadb-backup "$tls_mode" "$backup_help")
backup_proto=""
if [ "$need_proto" -eq 1 ] && has_flag "$backup_help" '--protocol'; then
  backup_proto='--protocol=TCP'
fi
if [ "$use_setsid" -eq 1 ]; then
  ( exec setsid mariadb-backup --defaults-file="$cnf" $backup_proto --host="$db_host" --port="$db_port" $backup_tls --backup --stream=xbstream --target-dir="$work/backup" --parallel=` + strconv.Itoa(threads) + ` ) </dev/null &
else
  mariadb-backup --defaults-file="$cnf" $backup_proto --host="$db_host" --port="$db_port" $backup_tls --backup --stream=xbstream --target-dir="$work/backup" --parallel=` + strconv.Itoa(threads) + ` </dev/null &
fi
child_pid=$!
printf '%s\n' "$child_pid" > "$work/child.pid"
set +e
wait "$child_pid"
rc=$?
set -e
child_pid=""
rm -f -- "$work/child.pid"
exit "$rc"
`
}

func (t *transfer) mariaStream(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mbstreamBin, err := findTool("mbstream")
	if err != nil {
		return fmt.Errorf("执行服务器缺少 mbstream：%w", err)
	}
	var prodBin string
	if t.spec.SourceSSH != "" {
		prodBin, err = findTool("ssh")
		if err != nil {
			return fmt.Errorf("执行服务器缺少 ssh：%w", err)
		}
	} else {
		prodBin, err = findTool(maPhysical)
		if err != nil {
			return fmt.Errorf("执行服务器缺少 %s：%w", maPhysical, err)
		}
	}
	work, err := os.MkdirTemp("", "ferry-mariadb-backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	env := append(os.Environ(), toolPathEnv()...)
	consCtx, consCancel := context.WithCancel(ctx)
	defer consCancel()

	var prodCtx context.Context
	var prodCancel context.CancelFunc
	if t.spec.SourceSSH != "" {
		// 远程 SSH 取消时先关闭控制 stdin 通知远端终止 mariadb-backup 并清理凭据文件，
		// 仅在宽限期结束后再强制终止本地 ssh 进程组。
		prodCtx, prodCancel = context.WithCancel(context.Background())
	} else {
		prodCtx, prodCancel = context.WithCancel(ctx)
	}
	defer prodCancel()

	var producer *exec.Cmd
	var sshInR, sshInW *os.File
	var cnfPayload string
	source := t.spec.Source
	if t.spec.SourceSSH != "" {
		// The source-side process reads its own data files. Its stdout is only
		// the xbstream archive, sent over the worker's verified SSH connection.
		host := mariaHost(source, true)
		script := mariaRemoteScript(host, source.Port, t.spec.Threads, source.TLS, t.mariaSourceID)
		producer = nativeCommand(prodCtx, prodBin, mariaSSHArgs(t.spec.SourceSSH, "sh -c "+shellQuote(script))...)
		producer.Env = env
		sshInR, sshInW, err = os.Pipe()
		if err != nil {
			return err
		}
		producer.Stdin = sshInR
		cnfPayload = fmt.Sprintf("[client]\nuser=%s\npassword=%s\nFERRY_CNF_END\n", mysqlOptionValue(source.User), mysqlOptionValue(source.Password))
	} else {
		credentials, err := credentialsFile(work, "source.cnf", source)
		if err != nil {
			return err
		}
		helpCmd := nativeCommand(ctx, prodBin, "--help")
		helpCmd.Env = env
		helpOut, _ := helpCmd.CombinedOutput()
		helpStr := string(helpOut)
		tlsArgs, err := mysqlClientTLSArgs(source.TLS, helpStr, true)
		if err != nil {
			return err
		}
		host := mariaHost(source, false)
		args := []string{"--defaults-file=" + credentials}
		if strings.EqualFold(host, "localhost") && hasCLIFlag(helpStr, "--protocol") {
			args = append(args, "--protocol=TCP")
		}
		args = append(args, "--host="+host, "--port="+strconv.Itoa(source.Port))
		args = append(args, tlsArgs...)
		args = append(args, "--backup", "--stream=xbstream", "--target-dir="+work+"/backup", "--parallel="+strconv.Itoa(t.spec.Threads))
		producer = nativeCommand(prodCtx, prodBin, args...)
		producer.Env = env
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		if sshInR != nil {
			_ = sshInR.Close()
			_ = sshInW.Close()
		}
		return err
	}
	consumer := nativeCommand(consCtx, mbstreamBin, "-x", "-C", t.spec.Directory)
	consumer.Env = env
	out := &commandOutput{log: func(line string) { t.emit(proto.DBTransferEvent{Kind: "info", Text: t.filter(line)}) }}
	producer.Stdout, producer.Stderr = pw, out
	consumer.Stdin, consumer.Stderr, consumer.Stdout = pr, out, out

	t.stage("流式复制 MariaDB 实例文件")
	if err := consumer.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		if sshInR != nil {
			_ = sshInR.Close()
			_ = sshInW.Close()
		}
		return err
	}
	_ = pr.Close()
	if err := producer.Start(); err != nil {
		_ = pw.Close()
		if sshInR != nil {
			_ = sshInR.Close()
			_ = sshInW.Close()
		}
		consCancel()
		_ = consumer.Wait()
		return err
	}
	_ = pw.Close()

	stopSSHIn := make(chan struct{})
	var stopSSHInOnce sync.Once
	signalRemoteStop := func() {
		stopSSHInOnce.Do(func() { close(stopSSHIn) })
	}
	var sshInDone chan struct{}
	if sshInR != nil {
		_ = sshInR.Close()
		sshInDone = make(chan struct{})
		go func() {
			defer close(sshInDone)
			defer sshInW.Close()
			_, _ = io.WriteString(sshInW, cnfPayload)
			<-stopSSHIn
		}()
		defer func() {
			signalRemoteStop()
			<-sshInDone
		}()
	}

	prodDone := make(chan error, 1)
	prodExited := make(chan struct{})
	go func() {
		err := producer.Wait()
		prodDone <- err
		close(prodExited)
	}()
	consDone := make(chan error, 1)
	go func() { consDone <- consumer.Wait() }()

	grace := t.sshStopGrace
	if grace <= 0 {
		grace = 3 * time.Second
	}
	stopProducerGracefully := func() {
		if t.spec.SourceSSH != "" {
			signalRemoteStop()
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-prodExited:
				return
			case <-timer.C:
			}
		}
		prodCancel()
	}

	if t.spec.SourceSSH != "" {
		cancelWatcherDone := make(chan struct{})
		stopAfter := context.AfterFunc(ctx, func() {
			defer close(cancelWatcherDone)
			stopProducerGracefully()
		})
		defer func() {
			if !stopAfter() {
				<-cancelWatcherDone
			}
		}()
	}

	var readErr, writeErr error
	producerFailedFirst := false
	select {
	case readErr = <-consDone:
		if readErr != nil {
			stopProducerGracefully()
		}
		writeErr = <-prodDone
	case writeErr = <-prodDone:
		if writeErr != nil {
			producerFailedFirst = true
			consCancel()
		}
		readErr = <-consDone
	}
	if sshInDone != nil {
		signalRemoteStop()
		<-sshInDone
	}
	out.flush()
	if ctx.Err() != nil && (readErr != nil || writeErr != nil) {
		return ctx.Err()
	}
	if producerFailedFirst && writeErr != nil {
		return fmt.Errorf("mariadb-backup：%w", writeErr)
	}
	if readErr != nil {
		return fmt.Errorf("mbstream：%w", readErr)
	}
	if writeErr != nil {
		return fmt.Errorf("mariadb-backup：%w", writeErr)
	}
	return nil
}
