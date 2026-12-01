package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/filetext"
	"github.com/captain/ferry/internal/proto"
)

func configFixture(t *testing.T) (*fakeSys, *Agent, proto.SoftwareConfigFile) {
	t.Helper()
	f := newFake(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(file, []byte("{\"port\":6379}\r\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	// 保存时按链接解析后的路径取权限（macOS 的临时目录 /var 是指向 /private/var 的链接）
	f.owners = map[string]Ownership{file: {UID: 1001, GID: 1001, Perm: 0o640}}
	if real, err := filepath.EvalSymlinks(file); err == nil {
		f.owners[real] = f.owners[file]
	}
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: filepath.Join(dir, "ferry")}}
	it := proto.Software{Kind: "redis", Instance: "cache", Unit: "ferry-cache.service", Dir: dir, Via: "systemd", Manager: "Ferry"}
	in := &proto.SoftwareInstance{Name: "cache", Kind: "redis", Dir: dir, Unit: it.Unit, Configs: []proto.SoftwareConfigFile{{Path: file, Label: "主配置", Format: "json", Apply: "restart"}}}
	a.instanceLookup = func(name string) (*proto.SoftwareInstance, error) {
		if name != in.Name {
			return nil, os.ErrNotExist
		}
		return in, nil
	}
	os.MkdirAll(a.swDir(), 0o755)
	b, _ := json.Marshal(in)
	os.WriteFile(a.instFile(in.Name), b, 0o644)
	r := a.discoverConfigs(it, in)
	if len(r.Files) != 1 {
		t.Fatalf("配置发现：%+v", r)
	}
	return f, a, r.Files[0]
}

func TestSoftwareConfigSaveRestoreConflict(t *testing.T) {
	_, a, c := configFixture(t)
	doc, _, _, err := a.readConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	newText := "{\"port\":6380}\n"
	q := &proto.SoftwareConfigRequest{Operation: "save", Revision: doc.Revision, Content: &newText}
	saved, err := a.saveConfig(c, q)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Backup || saved.LineEnding != "CRLF" {
		t.Fatalf("必须备份并保留换行：%+v", saved)
	}
	if got, _ := os.ReadFile(c.Path); string(got) != "{\"port\":6380}\r\n" {
		t.Fatal("文件没有正确保存")
	}
	if _, err := a.saveConfig(c, q); err == nil {
		t.Fatal("不能用旧版本覆盖文件")
	}
	restored, err := a.saveConfig(c, &proto.SoftwareConfigRequest{Operation: "restore", Revision: saved.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(restored.Content, "6379") {
		t.Fatal("恢复备份没有还原原内容")
	}
	invalid := "{"
	if _, err := a.saveConfig(c, &proto.SoftwareConfigRequest{Operation: "save", Revision: restored.Revision, Content: &invalid}); err == nil {
		t.Fatal("损坏的 JSON 不能写入")
	}
}

func TestSoftwareConfigControlCharsStayReadOnly(t *testing.T) {
	_, a, c := configFixture(t)
	raw := strings.Repeat("# config comment\n", 10) + "value=\x00\n"
	if err := os.WriteFile(c.Path, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}
	doc, _, _, err := a.readConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Unsupported != "" || doc.ReadOnly == "" || doc.Revision != "" || !strings.ContainsRune(doc.Content, '␀') {
		t.Fatalf("含偶发控制字符的配置应保留只读说明且不可编辑：%+v", doc)
	}
	edited := "value=ok\n"
	if _, err := a.saveConfig(c, &proto.SoftwareConfigRequest{Operation: "save", Revision: strings.Repeat("0", 64), Content: &edited}); err == nil {
		t.Fatal("含控制字符的只读配置不能被保存")
	}
}

func TestSoftwareConfigCommandRestrictsIdentity(t *testing.T) {
	_, a, c := configFixture(t)
	r := execConfigured(t, a, "swconfig", &proto.Request{FerryDir: a.req.FerryDir, SoftwareConfig: &proto.SoftwareConfigRequest{Instance: "cache", Operation: "read", ID: c.ID}})
	var doc filetext.Document
	if r.code != 0 || json.Unmarshal(r.result.Data, &doc) != nil || doc.Path != c.Path {
		t.Fatalf("读取：%s", r.dump())
	}
	r = execConfigured(t, a, "swconfig", &proto.Request{FerryDir: a.req.FerryDir, SoftwareConfig: &proto.SoftwareConfigRequest{Instance: "cache", Operation: "read", ID: "../../etc/shadow"}})
	if r.code == 0 {
		t.Fatal("不能提供任意路径读取 root 文件")
	}
}

type softwareConfigLockSystem struct{ System }

func (s softwareConfigLockSystem) Lock(file string, wait time.Duration) (func(), error) {
	if _, err := os.Stat(filepath.Dir(file)); err != nil {
		return nil, err
	}
	return s.System.Lock(file, wait)
}

func TestSoftwareConfigFirstSaveCreatesLockDirectory(t *testing.T) {
	f, a, c := configFixture(t)
	a.Sys = softwareConfigLockSystem{f}
	doc, _, _, err := a.readConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	content := "{\"port\":6380}\n"
	req := &proto.Request{
		FerryDir: filepath.Join(t.TempDir(), "ferry"),
		SoftwareConfig: &proto.SoftwareConfigRequest{
			Instance: "cache", Operation: "save", ID: c.ID, Revision: doc.Revision, Content: &content,
		},
	}
	r := execConfigured(t, a, "swconfig", req)
	if r.code != proto.CodeOK {
		t.Fatalf("首次保存：%s", r.dump())
	}
	if got, err := os.ReadFile(c.Path); err != nil || string(got) != "{\"port\":6380}\r\n" {
		t.Fatalf("首次保存后的配置：%q, %v", got, err)
	}

	f.locked = true
	r = execConfigured(t, a, "swconfig", req)
	if r.code != proto.CodeLocked {
		t.Fatalf("已有配置锁：%s", r.dump())
	}

	f.locked = false
	req.FerryDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(req.FerryDir, "software"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r = execConfigured(t, a, "swconfig", req)
	if r.code != proto.CodeFailed || !strings.Contains(r.result.Msg, "无法创建软件配置锁目录") {
		t.Fatalf("锁目录初始化失败不应报操作冲突：%s", r.dump())
	}
}

func TestContainerFileMountKeepsFileIdentity(t *testing.T) {
	f, a, c := configFixture(t)
	c.InPlace = true
	before, _ := os.Stat(c.Path)
	doc, _, _, _ := a.readConfig(c)
	content := "{\"port\":6381}\n"
	if _, err := a.saveConfig(c, &proto.SoftwareConfigRequest{Operation: "save", Revision: doc.Revision, Content: &content}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(c.Path)
	if !os.SameFile(before, after) {
		t.Fatal("单文件 bind mount 的保存必须保留 inode")
	}
	f.shellOut = map[string]string{}
	it := proto.Software{Kind: "mysql", Container: "db", Via: "docker"}
	f.shellOut["docker inspect 'db'"] = `[{"Mounts":[{"Type":"bind","Source":` + jsonString(c.Path) + `,"Destination":"/etc/mysql/my.cnf","RW":false}]}]`
	r := a.discoverConfigs(it, nil)
	if len(r.Files) != 1 || !r.Files[0].InPlace {
		t.Fatalf("应找到持久化挂载的配置：%+v", r)
	}
}
func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func execConfigured(t *testing.T, a *Agent, cmd string, req *proto.Request) run {
	t.Helper()
	req.Proto, req.Root = proto.Version, a.req.Root
	if req.FerryDir == "" {
		req.FerryDir = a.req.FerryDir
	}
	if req.Project == "" {
		req.Project = a.req.Project
	}
	var out bytes.Buffer
	a.Out = &out
	r := run{code: a.Run(cmd, req)}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var head struct{ T string }
		json.Unmarshal([]byte(line), &head)
		if head.T == "ev" {
			var e proto.Event
			json.Unmarshal([]byte(line), &e)
			r.events = append(r.events, e)
		} else {
			json.Unmarshal([]byte(line), &r.result)
		}
	}
	return r
}

func TestGeneratedConfigCannotBeEdited(t *testing.T) {
	f, a, c := configFixture(t)
	file := filepath.ToSlash(c.Path)
	os.WriteFile(c.Path, []byte("# 由 ferry 生成（project=demo app=web）\nhttp {}\n"), 0o644)
	it := proto.Software{Kind: "nginx", Manager: "Ferry", PID: 42, Path: "/usr/sbin/nginx", Unit: "project-web.service"}
	f.args = map[int][][]string{42: {{it.Path, "-c", file}}}
	f.shellOut = map[string]string{shellQuote(it.Path) + " -T -c " + shellQuote(file) + " 2>&1": "# configuration file " + file + ":\nhttp {}\n"}
	r := a.discoverConfigs(it, nil)
	if len(r.Files) != 1 || r.Files[0].ReadOnly == "" {
		t.Fatal("部署生成的配置应引导修改项目源配置")
	}
}

func TestSoftwareConfigAssociation(t *testing.T) {
	_, a, c := configFixture(t)
	it := proto.Software{Kind: "redis", Instance: "cache", Unit: "ferry-cache.service", Dir: filepath.Dir(c.Path), Via: "systemd"}
	file := filepath.Join(it.Dir, "custom-settings.txt")
	if err := os.WriteFile(file, []byte("port=6381\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := a.associateConfig(it, file); err != nil {
		t.Fatal(err)
	}
	report := a.discoverConfigs(it, nil)
	found := false
	for _, c := range report.Files {
		found = found || c.Path == file && c.Source == "manual"
	}
	if !found {
		t.Fatal("手工关联的文件应出现在配置列表")
	}
	other := filepath.Join(t.TempDir(), "outside.conf")
	os.WriteFile(other, []byte("secret\n"), 0o600)
	if err := a.associateConfig(it, other); err == nil {
		t.Fatal("不能关联此软件目录以外的文件")
	}
	processA := proto.Software{Kind: "redis", Path: "/opt/a/redis-server"}
	processB := proto.Software{Kind: "redis", Path: "/opt/b/redis-server"}
	if a.configLinksFile(processA) == a.configLinksFile(processB) {
		t.Fatal("不同进程实例不能混用关联列表")
	}
}

func TestConfigSoftwareTargetedAvoidsFullScan(t *testing.T) {
	f := newFake(t)
	f.units["nginx.service"] = &fakeUnit{active: "active", sub: "running", pid: 42, enabled: true, execStart: "{ path=/usr/sbin/nginx ; argv[]=/usr/sbin/nginx -g daemon off; }"}
	os.WriteFile(filepath.Join(f.unitDir, "nginx.service"), []byte("[Service]\n"), 0o644)
	f.args = map[int][][]string{
		42: {{"/usr/sbin/nginx", "-c", "/etc/nginx/nginx.conf"}},
		77: {{"/usr/bin/redis-server", "127.0.0.1:6379"}},
	}
	f.shellOut = map[string]string{
		"docker inspect --format '{{.Config.Image}}\t{{.State.Running}}\t{{.State.Pid}}' 'my-mysql' 2>/dev/null": "mysql:8.0\ttrue\t99\n",
	}
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: t.TempDir()}}

	// 1. 按 Unit 定向查询：不应触发 docker ps 或 list-unit-files
	it, in, err := a.configSoftware(&proto.SoftwareConfigRequest{Unit: "nginx.service"})
	if err != nil || in != nil || it.Kind != "nginx" || it.Unit != "nginx.service" || it.PID != 42 {
		t.Fatalf("按 unit 定向失败：it=%+v in=%v err=%v", it, in, err)
	}
	// 2. 按 Container 定向查询：只调用单容器 docker inspect
	it, _, err = a.configSoftware(&proto.SoftwareConfigRequest{Container: "my-mysql"})
	if err != nil || it.Kind != "mysql" || it.Container != "my-mysql" || it.PID != 99 {
		t.Fatalf("按 container 定向失败：it=%+v err=%v", it, err)
	}
	// 3. 按 PID 定向查询
	it, _, err = a.configSoftware(&proto.SoftwareConfigRequest{PID: 77})
	if err != nil || it.Kind != "redis" || it.PID != 77 {
		t.Fatalf("按 pid 定向失败：it=%+v err=%v", it, err)
	}
	// 确保完全没有走全量扫描（docker ps / systemctl list-unit-files）
	joined := strings.Join(f.calls, "\n")
	if strings.Contains(joined, "docker ps") || strings.Contains(joined, "list-unit-files") {
		t.Fatalf("定向查询不应触发全量扫描：%s", joined)
	}
}
