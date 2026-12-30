//go:build linux

package agent

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"
	"gopkg.in/yaml.v3"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

// B106: Linux 真实内核校验 —— Docker 层缓存转正必须拒绝符号链接与 FIFO、避免跟随软链 chmod，且与外部硬链接彻底脱离 inode。
func TestB106LinuxDockerLayerSymlinkHardlinkAndFIFO(t *testing.T) {
	f := newFake(t)
	ag := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}}
	if err := os.MkdirAll(ag.meta(), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := sampleDockerSpec(f.root, "api")
	spec.Docker.Transfer = proto.DockerTransferSave

	lGz, lDiff, lBlobSHA := makeTestGzipLayer(t, "linux-layer-payload")
	cfgBytes := []byte(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":["sha256:` + lDiff + `"]}}`)
	cfgSum := sha256.Sum256(cfgBytes)
	imgID := "sha256:" + hex.EncodeToString(cfgSum[:])

	mkStage := func(t *testing.T, layers []proto.DockerPlanLayer) (string, proto.DockerRelease) {
		t.Helper()
		stage := t.TempDir()
		_ = os.MkdirAll(filepath.Join(stage, "docker-layers"), 0o755)
		_ = os.WriteFile(filepath.Join(stage, "api.config.json"), cfgBytes, 0o644)
		plan := proto.DockerPlan{
			ImageID: imgID, Arch: "amd64", ConfigFile: "api.config.json",
			ConfigSHA256: hex.EncodeToString(cfgSum[:]), ConfigSize: int64(len(cfgBytes)),
			Layers: layers,
		}
		pb, _ := json.Marshal(plan)
		planPath := filepath.Join(stage, "api.docker-plan.json")
		_ = os.WriteFile(planPath, pb, 0o644)
		planSHA, _, _ := zipx.FileSHA256(planPath)
		return stage, proto.DockerRelease{
			ImageID: imgID, SourceImage: "myapp:v1", Transfer: proto.DockerTransferSave, Arch: "amd64",
			Plan: "api.docker-plan.json", PlanSHA256: planSHA, Layers: len(layers),
		}
	}

	// 1. stage/docker-layers/<diff>.tar.gz 是指向 0600 私有文件的符号链接：必须拒绝且目标权限保持 0600
	victim := filepath.Join(t.TempDir(), "root-secret.tar.gz")
	if err := os.WriteFile(victim, lGz, 0o600); err != nil {
		t.Fatal(err)
	}
	stage1, dr1 := mkStage(t, []proto.DockerPlanLayer{{DiffID: lDiff, BlobSHA256: lBlobSHA, Size: int64(len(lGz)), Reused: false}})
	if err := os.Symlink(victim, filepath.Join(stage1, "docker-layers", lDiff+".tar.gz")); err != nil {
		t.Fatal(err)
	}
	if err := ag.verifyDockerRelease("api", stage1, &dr1, map[string]bool{}, map[string]bool{}); err == nil {
		t.Fatal("verifyDockerRelease must reject symlink layer in stage")
	}
	if st, err := os.Lstat(victim); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("victim file permission must stay 0600, got %v err=%v", st.Mode().Perm(), err)
	}

	// 2. 外部硬链接隔离：stage 层有外部硬链接 keepLink，转正到 cacheDir 后修改 keepLink 不得影响缓存文件
	stage2, dr2 := mkStage(t, []proto.DockerPlanLayer{{DiffID: lDiff, BlobSHA256: lBlobSHA, Size: int64(len(lGz)), Reused: false}})
	stagedLayer := filepath.Join(stage2, "docker-layers", lDiff+".tar.gz")
	keepLink := filepath.Join(t.TempDir(), "attacker-hardlink")
	if err := os.WriteFile(stagedLayer, lGz, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(stagedLayer, keepLink); err != nil {
		t.Fatal(err)
	}
	if err := ag.verifyDockerRelease("api", stage2, &dr2, map[string]bool{}, map[string]bool{}); err != nil {
		t.Fatalf("valid layer with external hardlink should promote safely via new inode: %v", err)
	}
	cacheFile := filepath.Join(ag.dockerLayerCacheDir(), lDiff+".tar.gz")
	// 篡改外部硬链接
	if err := os.WriteFile(keepLink, []byte("POISONED"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotCache, err := os.ReadFile(cacheFile)
	if err != nil || !bytes.Equal(gotCache, lGz) {
		t.Fatalf("modifying external hardlink must NOT poison promoted cache layer (err=%v len=%d)", err, len(gotCache))
	}

	// 3. FIFO 管道在 stage 中（Plan 或 Layer）必须立即以 O_NONBLOCK 拒绝，不阻塞
	stage3, dr3 := mkStage(t, []proto.DockerPlanLayer{{DiffID: lDiff, BlobSHA256: lBlobSHA, Size: int64(len(lGz)), Reused: false}})
	fifoLayer := filepath.Join(stage3, "docker-layers", lDiff+".tar.gz")
	if err := syscall.Mkfifo(fifoLayer, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ag.verifyDockerRelease("api", stage3, &dr3, map[string]bool{}, map[string]bool{}); err == nil {
		t.Fatal("verifyDockerRelease must reject FIFO layer without blocking")
	}

	// 4. 缓存目录中的符号链接层在复用校验时也必须拒绝
	_ = os.Remove(cacheFile)
	_ = os.Symlink(victim, cacheFile)
	stage4, dr4 := mkStage(t, []proto.DockerPlanLayer{{DiffID: lDiff, Reused: true}})
	if err := ag.verifyDockerRelease("api", stage4, &dr4, map[string]bool{}, map[string]bool{}); err == nil {
		t.Fatal("verifyDockerRelease must reject symlink in cacheDir")
	}
	if st, err := os.Lstat(victim); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("victim must remain untouched, got %v err=%v", st.Mode().Perm(), err)
	}
}

// B111: Linux 真实内核校验 —— restoreSQLite 拒绝符号链接并保留目标权限。
func TestB111LinuxRestoreSQLiteRejectsSymlinkAndPreservesMode(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "src.db")
	db, err := sql.Open("sqlite3", srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(x); INSERT INTO t VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	validBytes, _ := os.ReadFile(srcPath)

	f, a := backupAgent(t)
	_ = f
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim.txt")
	_ = os.WriteFile(victim, []byte("untouched"), 0o600)
	linkDst := filepath.Join(dir, "app.db")
	if err := os.Symlink(victim, linkDst); err != nil {
		t.Fatal(err)
	}
	if err := a.restoreSQLite(bytes.NewReader(validBytes), proto.BackupItem{SQLitePath: linkDst}); err == nil {
		t.Fatal("restoreSQLite must reject symlink dst")
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched" {
		t.Fatalf("symlink target was modified: %q", got)
	}

	regDst := filepath.Join(dir, "real.db")
	_ = os.WriteFile(regDst, validBytes, 0o640)
	_ = os.Chmod(regDst, 0o640)
	if err := a.restoreSQLite(bytes.NewReader(validBytes), proto.BackupItem{SQLitePath: regDst}); err != nil {
		t.Fatalf("restoreSQLite regular failed: %v", err)
	}
	if st, err := os.Lstat(regDst); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("restored sqlite perm = %o, want 0640 (err=%v)", st.Mode().Perm(), err)
	}
}

// B112: Linux 真实 sh 执行校验 —— MongoDB --config 临时 YAML 权限 0600、完整保留特殊字符、argv 无明文、退出自动删除。
func TestB112LinuxMongoConfigShellExecutionNoSecretLeak(t *testing.T) {
	binDir := t.TempDir()
	captureDir := t.TempDir()
	fakeDump := filepath.Join(binDir, "mongodump")
	// 假 mongodump：记录 argv、记录 --config 文件的权限与内容、记录配置文件路径用于退后核验清理
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + captureDir + `/argv.txt"
prev=""
for arg in "$@"; do
  if [ "$prev" = "--config" ]; then
    printf '%s' "$arg" > "` + captureDir + `/cfgpath.txt"
    stat -c '%a' "$arg" > "` + captureDir + `/cfgmode.txt"
    cp "$arg" "` + captureDir + `/cfgcopy.yml"
  fi
  prev="$arg"
done
printf 'FAKE_ARCHIVE_DATA'
`
	if err := os.WriteFile(fakeDump, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	secretPass := `p'a$s"w\o#r d:1''2`
	it := proto.BackupItem{
		Kind: "mongodb", Database: "app", Host: "127.0.0.1", Port: 27017,
		User: "admin", AuthSource: "admin", Bin: binDir,
	}
	cmdStr := dumpCommand(it, []string{"MONGO_PASSWORD=" + secretPass}, false)
	cmd := exec.Command("/bin/sh", "-c", cmdStr)
	cmd.Env = append(os.Environ(), "MONGO_PASSWORD="+secretPass)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shell execution failed: %v\nout=%s\ncmd=%s", err, out, cmdStr)
	}
	if string(out) != "FAKE_ARCHIVE_DATA" {
		t.Fatalf("unexpected stdout: %q", string(out))
	}
	argvRaw, _ := os.ReadFile(filepath.Join(captureDir, "argv.txt"))
	if strings.Contains(string(argvRaw), secretPass) || strings.Contains(string(argvRaw), "--password") {
		t.Fatalf("secret leaked in mongodump argv: %q", string(argvRaw))
	}
	modeRaw, _ := os.ReadFile(filepath.Join(captureDir, "cfgmode.txt"))
	if strings.TrimSpace(string(modeRaw)) != "600" {
		t.Fatalf("temp mongo config must be 0600, got %q", strings.TrimSpace(string(modeRaw)))
	}
	cfgYAML, _ := os.ReadFile(filepath.Join(captureDir, "cfgcopy.yml"))
	var parsed struct {
		Password string `yaml:"password"`
	}
	if err := yaml.Unmarshal(cfgYAML, &parsed); err != nil || parsed.Password != secretPass {
		t.Fatalf("YAML config mismatch: got=%q want=%q err=%v raw=%q", parsed.Password, secretPass, err, string(cfgYAML))
	}
	cfgPathRaw, _ := os.ReadFile(filepath.Join(captureDir, "cfgpath.txt"))
	cfgPath := strings.TrimSpace(string(cfgPathRaw))
	if cfgPath == "" {
		t.Fatal("missing captured config path")
	}
	if _, err := os.Lstat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("temp mongo config %s must be removed on exit", cfgPath)
	}
}

// B114: Linux 真实 sh 执行校验 —— 容器 Redis 原子恢复保留权限、替换成功无残留，遇符号链接拒绝且不毁损原文件。
func TestB114LinuxRedisContainerRestoreShellExecutionAtomic(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "dump.rdb")
	if err := os.WriteFile(dst, []byte("REDIS0011old-data"), 0o640); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dst, 0o640)

	// 1. 正常原子替换并保留权限 0640，无残留临时文件
	script := redisContainerRestoreScript(dir)
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Stdin = bytes.NewReader([]byte("REDIS0011new-data"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("redis atomic restore failed: %v out=%s", err, out)
	}
	if got, _ := os.ReadFile(dst); string(got) != "REDIS0011new-data" {
		t.Fatalf("dump.rdb content = %q", got)
	}
	if st, err := os.Lstat(dst); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("dump.rdb perm = %o, want 0640", st.Mode().Perm())
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != "dump.rdb" {
		t.Fatalf("unexpected temp files left in redis data dir: %v", ents)
	}

	// 2. dump.rdb 为符号链接时必须拒绝且不篡改指向目标
	linkDir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim.rdb")
	_ = os.WriteFile(victim, []byte("keep-me"), 0o600)
	_ = os.Symlink(victim, filepath.Join(linkDir, "dump.rdb"))
	cmd2 := exec.Command("/bin/sh", "-c", redisContainerRestoreScript(linkDir))
	cmd2.Stdin = bytes.NewReader([]byte("REDIS0011evil"))
	if err := cmd2.Run(); err == nil {
		t.Fatal("redis atomic restore must reject symlink dump.rdb")
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep-me" {
		t.Fatalf("symlink victim modified: %q", got)
	}
}
