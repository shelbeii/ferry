package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

func runAgentJSON(t *testing.T, sys System, cmd string, req *proto.Request) (int, proto.Result, []proto.Event) {
	t.Helper()
	if req.Proto == 0 {
		req.Proto = proto.Version
	}
	var buf bytes.Buffer
	ag := &Agent{Sys: sys, Out: &buf}
	rc := ag.Run(cmd, req)
	var res proto.Result
	var evs []proto.Event
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var probe struct {
			T string `json:"t"`
		}
		if json.Unmarshal([]byte(line), &probe) != nil {
			continue
		}
		if probe.T == "result" {
			_ = json.Unmarshal([]byte(line), &res)
		} else if probe.T == "ev" {
			var ev proto.Event
			if json.Unmarshal([]byte(line), &ev) == nil {
				evs = append(evs, ev)
			}
		}
	}
	return rc, res, evs
}

func sampleDockerSpec(root, app string) proto.AppSpec {
	runDir := filepath.ToSlash(filepath.Join(root, "apps", app, "running"))
	dataDir := filepath.ToSlash(filepath.Join(root, "apps", app, "data"))
	unit := ManagedMarker + "\n# project=shop app=" + app + " target=prod\n[Unit]\nAfter=network-online.target docker.service\nRequires=docker.service\n[Service]\nType=simple\nWorkingDirectory=" + runDir + "\nEnvironmentFile=" + runDir + "/.ferry-image.env\nExecStart=/usr/bin/env docker run --rm --name shop-" + app + " -v " + dataDir + "/uploads:/app/uploads ${FERRY_IMAGE}\n[Install]\nWantedBy=multi-user.target\n"
	return proto.AppSpec{
		Name:         app,
		Type:         proto.TypeDocker,
		Unit:         "shop-" + app + ".service",
		UnitText:     unit,
		KeepReleases: 2,
		Docker: &proto.DockerSpec{
			Container:      "shop-" + app,
			Image:          "myapp:v1",
			Transfer:       proto.DockerTransferRegistry,
			Pull:           proto.DockerPullAlways,
			Ports:          []string{"127.0.0.1:8080:8080"},
			Volumes:        []string{dataDir + "/uploads:/app/uploads:rw"},
			User:           "1000:1000",
			StopTimeoutSec: 30,
		},
	}
}

func TestDockerDeployRollbackPruneAndHooks(t *testing.T) {
	f := newFake(t)
	f.appOf["shop-api.service"] = "api"
	spec := sampleDockerSpec(f.root, "api")
	spec.Hooks = &proto.Hooks{
		AfterSwitch: []proto.Hook{{Run: "echo $FERRY_IMAGE $FERRY_IMAGE_TAG", User: "root"}},
	}
	sec := proto.AppSecretValues{"DB_PASS": "s3cr3t"}
	spec.Secrets = &sec
	spec.UnitText = strings.Replace(spec.UnitText, "[Install]", proto.AppSecretsDirective(filepath.ToSlash(filepath.Join(f.root, "apps", "api", "running")))+"\n\n[Install]", 1)

	imgV1 := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	imgV2 := "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	imgV3 := "sha256:3333333333333333333333333333333333333333333333333333333333333333"

	inspectCmd := func(ref string) string {
		return "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' " + shellQuote(ref) + " 2>&1"
	}
	inspectCtr := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote("shop-api") + " 2>/dev/null"
	f.shellOut = map[string]string{
		inspectCmd("myapp:v1"): imgV1 + "\t123456\tamd64\tlinux\n",
		inspectCmd(imgV1):      imgV1 + "\t123456\tamd64\tlinux\n",
		inspectCmd("myapp:v2"): imgV2 + "\t234567\tamd64\tlinux\n",
		inspectCmd(imgV2):      imgV2 + "\t234567\tamd64\tlinux\n",
		inspectCmd("myapp:v3"): imgV3 + "\t345678\tamd64\tlinux\n",
		inspectCmd(imgV3):      imgV3 + "\t345678\tamd64\tlinux\n",
		inspectCtr:             `{"id":"ctr1","name":"/shop-api","image":"` + imgV1 + `","state":{"Status":"running","Running":true}}`,
	}

	deployVer := func(id, image string) {
		t.Helper()
		rc, res, _ := runAgentJSON(t, f, "prepare", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
		if rc != proto.CodeOK {
			t.Fatalf("prepare 失败：%d %s", rc, res.Msg)
		}
		var prep proto.Prepared
		_ = json.Unmarshal(res.Data, &prep)
		sp := spec
		ds := *spec.Docker
		ds.Image = image
		sp.Docker = &ds
		rc, res, _ = runAgentJSON(t, f, "deploy", &proto.Request{
			Root: f.root, Project: "shop", Target: "prod", Stage: prep.Stage,
			Apps: []proto.AppSpec{sp},
			Releases: []proto.ReleaseSpec{{
				App: "api", ID: id,
				Docker: &proto.DockerRelease{SourceImage: image, Transfer: proto.DockerTransferRegistry, Pull: proto.DockerPullAlways, Arch: "amd64"},
			}},
		})
		if rc != proto.CodeOK {
			t.Fatalf("deploy %s 失败：%d %s", id, rc, res.Msg)
		}
	}

	// 部署 v1
	deployVer("20261015-100001-aaaa", "myapp:v1")

	// 验证 .ferry-image.env 和 image.json 及 data/uploads 目录
	envBytes, err := os.ReadFile(filepath.Join(f.root, "apps", "api", "running", proto.DockerImageEnvFile))
	if err != nil || strings.TrimSpace(string(envBytes)) != "FERRY_IMAGE="+imgV1 {
		t.Fatalf(".ferry-image.env 内容不对：%q err=%v", string(envBytes), err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "apps", "api", "data", "uploads")); err != nil {
		t.Fatalf("${data}/uploads 应已自动创建：%v", err)
	}
	// 验证钩子拿到 FERRY_IMAGE 和 FERRY_IMAGE_TAG
	if len(f.hooks) == 0 {
		t.Fatal("预期执行 afterSwitch 钩子")
	}
	hookEnvStr := strings.Join(f.hooks[len(f.hooks)-1].Env, "\n")
	if !strings.Contains(hookEnvStr, "FERRY_IMAGE="+imgV1) ||
		!strings.Contains(hookEnvStr, "FERRY_IMAGE_TAG="+proto.DockerAnchorTag("shop", "api", "20261015-100001-aaaa")) {
		t.Errorf("钩子环境变量缺少 FERRY_IMAGE / FERRY_IMAGE_TAG：\n%s", hookEnvStr)
	}

	// 验证初始部署已写出 .ferry-secrets.env
	initSecData, err := os.ReadFile(filepath.Join(f.root, "apps", "api", "running", proto.AppSecretsFile))
	if err != nil || !strings.Contains(string(initSecData), `DB_PASS="s3cr3t"`) {
		t.Fatalf("初始密钥文件未写入：%q err=%v", string(initSecData), err)
	}
	// 验证 secretset 更新密钥并重启容器服务（Windows NTFS 不支持 POSIX 0600 权限位，跳过权限校验相关的 secretset）
	if runtime.GOOS != "windows" {
		newSec := proto.AppSecretValues{"DB_PASS": "rotated-secret"}
		secSpec := spec
		secSpec.Secrets = &newSec
		rc, res, _ := runAgentJSON(t, f, "secretset", &proto.Request{
			Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{secSpec}, RestartSecrets: true,
		})
		if rc != proto.CodeOK {
			t.Fatalf("secretset 失败：%d %s", rc, res.Msg)
		}
		secData, _ := os.ReadFile(filepath.Join(f.root, "apps", "api", "running", proto.AppSecretsFile))
		if !strings.Contains(string(secData), `DB_PASS="rotated-secret"`) {
			t.Errorf("secretset 未更新密钥文件：%q", string(secData))
		}
	}

	// 部署 v2 与 v3（KeepReleases=2，v1 应被 prune 且只 rmi 锚定标签）
	deployVer("20261015-100002-bbbb", "myapp:v2")
	deployVer("20261015-100003-cccc", "myapp:v3")

	wantRmi := "sh docker rmi " + shellQuote(proto.DockerAnchorTag("shop", "api", "20261015-100001-aaaa")) + " 2>&1"
	foundRmi := false
	for _, c := range f.calls {
		if c == wantRmi {
			foundRmi = true
		}
		if strings.Contains(c, "docker rmi "+shellQuote(imgV1)) {
			t.Errorf("pruneReleases 不应直接 rmi 原始 ImageID：%s", c)
		}
	}
	if !foundRmi {
		t.Errorf("预期清理旧版本锚定标签 %s，实际调用：%v", wantRmi, f.calls)
	}

	// 回滚前镜像不存在保护：删除 v2 的 inspect 响应，回滚应拒绝且不停止当前 v3
	delete(f.shellOut, inspectCmd(imgV2))
	f.shellFail[inspectCmd(imgV2)] = true
	rc, res, _ := runAgentJSON(t, f, "rollback", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", To: "20261015-100002-bbbb", Apps: []proto.AppSpec{spec},
	})
	if rc == proto.CodeOK || !strings.Contains(res.Msg, "已不存在") {
		t.Fatalf("镜像丢失时应拒绝回滚，实际 rc=%d msg=%s", rc, res.Msg)
	}
	if cur := f.current("api"); cur != "20261015-100003-cccc" {
		t.Fatalf("拒绝回滚后当前版本不应改变，实际 %s", cur)
	}

	// 恢复 v2 镜像存在，回滚应成功
	delete(f.shellFail, inspectCmd(imgV2))
	f.shellOut[inspectCmd(imgV2)] = imgV2 + "\t234567\tamd64\tlinux\n"
	rc, res, _ = runAgentJSON(t, f, "rollback", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", To: "20261015-100002-bbbb", Apps: []proto.AppSpec{spec},
	})
	if rc != proto.CodeOK {
		t.Fatalf("回滚到 v2 失败：%d %s", rc, res.Msg)
	}
	if cur := f.current("api"); cur != "20261015-100002-bbbb" {
		t.Fatalf("回滚后当前版本应为 v2，实际 %s", cur)
	}
}

func TestDockerStatusAppInfoNoSecretEnvLeak(t *testing.T) {
	f := newFake(t)
	f.appOf["shop-api.service"] = "api"
	spec := sampleDockerSpec(f.root, "api")
	imgV1 := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inspectImg := "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' " + shellQuote("myapp:v1") + " 2>&1"
	const ctrTmpl = `{"id":{{json .Id}},"name":{{json .Name}},"image":{{json .Image}},"configImage":{{json .Config.Image}},"state":{{json .State}},"restartCount":{{.RestartCount}},"networkMode":{{json .HostConfig.NetworkMode}},"ports":{{json .NetworkSettings.Ports}},"mounts":{{json .Mounts}}}`
	inspectCtr := "docker inspect --type container --format " + shellQuote(ctrTmpl) + " " + shellQuote("shop-api") + " 2>/dev/null"
	f.shellOut = map[string]string{
		inspectImg: imgV1 + "\t52428800\tamd64\tlinux\n",
		inspectCtr: `{"id":"abcdef1234567890","name":"/shop-api","image":"` + imgV1 + `","configImage":"` + imgV1 + `","state":{"Status":"running","Running":true,"OOMKilled":false,"ExitCode":0,"Health":{"Status":"healthy"}},"restartCount":0,"networkMode":"bridge","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"8080"}]},"mounts":[{"Type":"bind","Source":"/opt/shop/apps/api/data/uploads","Destination":"/app/uploads","RW":true}]}`,
	}

	rc, res, _ := runAgentJSON(t, f, "prepare", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
	if rc != proto.CodeOK {
		t.Fatal(res.Msg)
	}
	var prep proto.Prepared
	_ = json.Unmarshal(res.Data, &prep)
	rc, res, _ = runAgentJSON(t, f, "deploy", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Stage: prep.Stage,
		Apps: []proto.AppSpec{spec},
		Releases: []proto.ReleaseSpec{{
			App: "api", ID: "20261015-100001-aaaa",
			Docker: &proto.DockerRelease{SourceImage: "myapp:v1", Transfer: proto.DockerTransferRegistry, Pull: proto.DockerPullAlways, Arch: "amd64"},
		}},
	})
	if rc != proto.CodeOK {
		t.Fatalf("deploy 失败：%s", res.Msg)
	}

	// 部署完成后模拟容器运行期间健康检查变为 unhealthy
	f.shellOut[inspectCtr] = `{"id":"abcdef1234567890","name":"/shop-api","image":"` + imgV1 + `","configImage":"` + imgV1 + `","state":{"Status":"running","Running":true,"OOMKilled":false,"ExitCode":0,"Health":{"Status":"unhealthy"}},"restartCount":2,"networkMode":"bridge","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"8080"}]},"mounts":[{"Type":"bind","Source":"/opt/shop/apps/api/data/uploads","Destination":"/app/uploads","RW":true}]}`

	// 检查 status
	rc, res, _ = runAgentJSON(t, f, "status", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
	if rc != proto.CodeOK {
		t.Fatalf("status 失败：%s", res.Msg)
	}
	var statuses []proto.AppStatus
	_ = json.Unmarshal(res.Data, &statuses)
	if len(statuses) != 1 {
		t.Fatalf("预期 1 个状态，实际 %d", len(statuses))
	}
	st := statuses[0]
	if st.Container != "shop-api" || st.Image != "myapp:v1" {
		t.Errorf("Container/Image 异常：%+v", st)
	}
	if len(st.Listen) != 1 || st.Listen[0] != "127.0.0.1:8080" {
		t.Errorf("Listen 异常：%v", st.Listen)
	}
	if st.Healthy == nil || *st.Healthy != false || !strings.Contains(st.Problem, "unhealthy") {
		t.Errorf("容器 unhealthy 应体现在状态与问题中：%+v", st)
	}

	// 检查 appinfo 且断言从未查询 .Config.Env
	rc, res, _ = runAgentJSON(t, f, "appinfo", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
	if rc != proto.CodeOK {
		t.Fatalf("appinfo 失败：%s", res.Msg)
	}
	var info proto.AppInfo
	_ = json.Unmarshal(res.Data, &info)
	rawInfo := string(res.Data)
	for _, want := range []string{"Docker 容器", "shop-api", "abcdef123456", "/opt/shop/apps/api/data/uploads", "unhealthy"} {
		if !strings.Contains(rawInfo, want) {
			t.Errorf("appinfo 缺少 %q：%s", want, rawInfo)
		}
	}
	for _, c := range f.calls {
		if strings.Contains(c, ".Config.Env") {
			t.Fatalf("安全违规：不得通过 docker inspect 读取 .Config.Env：%s", c)
		}
	}

	// 检查 appruntimes 返回不可切换
	rc, res, _ = runAgentJSON(t, f, "appruntimes", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
	if rc != proto.CodeOK {
		t.Fatalf("appruntimes 失败：%s", res.Msg)
	}
	var choices proto.AppRuntimeChoices
	_ = json.Unmarshal(res.Data, &choices)
	if choices.CanSwitch {
		t.Errorf("Docker 应用不应支持切换宿主机解释器：%+v", choices)
	}
}

func TestDockerPortBusySelfExemptionAndSoftwareFilter(t *testing.T) {
	f := newFake(t)
	psCmd := `docker ps --filter "label=dev.ferry.managed=true" --no-trunc --format '{{.ID}}	{{.Label "dev.ferry.unit"}}	{{.Label "dev.ferry.project"}}	{{.Label "dev.ferry.app"}}	{{.Ports}}' 2>/dev/null`
	f.shellOut = map[string]string{
		psCmd: "aaaa1111bbbb2222\tshop-api.service\tshop\tapi\t127.0.0.1:8080->8080/tcp\ncccc3333dddd4444\tother-web.service\tother\tweb\t0.0.0.0:9090->80/tcp\n",
	}

	oldListen, oldOwner := listeningPorts, portOwner
	defer func() { listeningPorts, portOwner = oldListen, oldOwner }()
	listeningPorts = func() map[int]bool { return map[int]bool{8080: true, 9090: true, 3306: true} }
	portOwner = func(port int) (int, string, string) {
		switch port {
		case 8080:
			return 500, "docker.service", ""
		case 9090:
			return 501, "docker.service", ""
		case 3306:
			return 502, "", "eeee5555ffff6666"
		}
		return 0, "", ""
	}

	ag := &Agent{Sys: f}
	// 8080 属于自己的 shop-api.service：豁免，不报冲突
	if msg := ag.portBusy(8080, "shop-api.service"); msg != "" {
		t.Errorf("自身 Docker 容器映射端口不应误报冲突：%s", msg)
	}
	// 9090 属于另一个 Ferry 容器应用：应指出对方应用名与单元
	if msg := ag.portBusy(9090, "shop-api.service"); !strings.Contains(msg, "other-web.service") {
		t.Errorf("其他 Ferry 容器占用端口应明确指出：%q", msg)
	}
	// 3306 属于非 Ferry 第三方容器：正常报容器冲突
	if msg := ag.portBusy(3306, "shop-api.service"); !strings.Contains(msg, "Docker 容器") {
		t.Errorf("第三方容器占用端口应报错：%q", msg)
	}

	// 测试 software.go 过滤 dev.ferry.managed=true 容器及其容器内进程
	sc := &swScan{
		procs: map[int]*swProc{},
	}
	rep := &proto.SoftwareReport{
		Items: []proto.Software{
			{Kind: "nginx", Name: "Nginx", Via: "docker", Container: "aaaa1111bbbb"}, // 模拟从 /proc 扫到的 Ferry 容器内进程
			{Kind: "redis", Name: "Redis", Via: "docker", Container: "eeee5555ffff"}, // 非 Ferry 第三方 Redis 容器
		},
	}
	byCtr := map[string][]int{
		"aaaa1111bbbb2222": {0},
		"eeee5555ffff6666": {1},
	}
	dk := dockerList{
		status: "ok",
		containers: []dockerPS{
			{ID: "aaaa1111bbbb2222", Names: "/shop-api", Image: "nginx:1.27", State: "running", Ports: "127.0.0.1:8080->8080/tcp", Labels: "dev.ferry.managed=true,dev.ferry.app=api"},
			{ID: "eeee5555ffff6666", Names: "/my-redis", Image: "redis:7", State: "running", Ports: "127.0.0.1:6379->6379/tcp", Labels: "app=cache"},
			{ID: "ffff777788889999", Names: "/shop-worker", Image: "worker:v1", State: "running", Ports: "", Labels: "dev.ferry.managed=true,dev.ferry.app=worker"},
		},
		locations: map[string][]proto.SoftwareLocation{},
	}
	status, managedPorts := sc.docker(rep, byCtr, dk)
	if status != "ok" {
		t.Fatalf("status 异常：%s", status)
	}
	if len(rep.Items) != 1 || rep.Items[0].Container != "my-redis" {
		t.Fatalf("应过滤掉 Ferry 托管容器与进程，仅保留 my-redis，实际：%+v", rep.Items)
	}
	if len(managedPorts) != 1 || managedPorts[0] != "127.0.0.1:8080" {
		t.Errorf("应返回托管容器映射端口供 dockerd 剔除，实际：%v", managedPorts)
	}
}

func TestDockerPreflightChecks(t *testing.T) {
	f := newFake(t)
	spec := sampleDockerSpec(f.root, "api")
	spec.Docker.ExposeWarn = true
	f.shellOut = map[string]string{
		"command -v docker": "/usr/bin/docker\n",
		"docker version --format '{{.Server.Version}}' 2>&1":    "27.3.1\n",
		"docker info --format '{{.DockerRootDir}}' 2>/dev/null": t.TempDir() + "\n",
	}
	var p proto.Preflight
	ag := &Agent{Sys: f, req: &proto.Request{Root: f.root, Apps: []proto.AppSpec{spec}}}
	ag.checkDockerPreflight(&p)
	if p.Docker == nil || !p.Docker.Installed || !p.Docker.DaemonOK || p.Docker.Version != "27.3.1" {
		t.Fatalf("DockerPreflight 解析失败：%+v", p.Docker)
	}
	if len(p.Problems) > 0 {
		t.Errorf("预期无预检错误，实际：%v", p.Problems)
	}
	foundWarn := false
	for _, w := range p.Warnings {
		if strings.Contains(w, "iptables") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Errorf("ExposeWarn 应产生防火墙绕过警告，实际：%v", p.Warnings)
	}

	// 验证原生应用（非容器）的 validateApp 仍严格禁止空 User
	javaSpec := proto.AppSpec{Name: "web", Type: proto.TypeJava, FileName: "app.jar", Unit: "shop-web.service", UnitText: ManagedMarker + "\n", User: ""}
	if err := validateApp(&javaSpec); err == nil {
		t.Error("原生 Java 应用仍必须要求非 root 的 User")
	}
}

func makeTestGzipLayer(t *testing.T, payload string) ([]byte, string, string) {
	t.Helper()
	var rawBuf bytes.Buffer
	tw := tar.NewWriter(&rawBuf)
	_ = tw.WriteHeader(&tar.Header{Name: "f.txt", Mode: 0o644, Size: int64(len(payload)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(payload))
	_ = tw.Close()
	diffSum := sha256.Sum256(rawBuf.Bytes())
	diffID := hex.EncodeToString(diffSum[:])

	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(rawBuf.Bytes())
	_ = gw.Close()
	blobSum := sha256.Sum256(gzBuf.Bytes())
	return gzBuf.Bytes(), diffID, hex.EncodeToString(blobSum[:])
}

func TestDockerSaveIncrementalStreamLoadFastPathAndLRU(t *testing.T) {
	f := newFake(t)
	f.appOf["shop-api.service"] = "api"
	spec := sampleDockerSpec(f.root, "api")
	spec.Docker.Transfer = proto.DockerTransferSave

	l1Gz, l1Diff, l1BlobSHA := makeTestGzipLayer(t, strings.Repeat("base-", 300))
	l2Gz, l2Diff, l2BlobSHA := makeTestGzipLayer(t, strings.Repeat("app-v1-", 100))
	l3Gz, l3Diff, l3BlobSHA := makeTestGzipLayer(t, strings.Repeat("app-v2-", 100))

	cfgV1 := []byte(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":["sha256:` + l1Diff + `","sha256:` + l2Diff + `"]}}`)
	cfgV1Sum := sha256.Sum256(cfgV1)
	imgV1 := "sha256:" + hex.EncodeToString(cfgV1Sum[:])

	cfgV2 := []byte(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":["sha256:` + l1Diff + `","sha256:` + l3Diff + `"]}}`)
	cfgV2Sum := sha256.Sum256(cfgV2)
	imgV2 := "sha256:" + hex.EncodeToString(cfgV2Sum[:])

	inspectCmd := func(ref string) string {
		return "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' " + shellQuote(ref) + " 2>&1"
	}
	f.shellOut = map[string]string{}
	f.shellFail[inspectCmd(imgV1)] = true
	f.shellFail[inspectCmd(imgV2)] = true

	// 1. 首次 prepare + save 部署 v1（上传 l1、l2，通过 io.Pipe 流式喂给 docker load）
	rc, res, _ := runAgentJSON(t, f, "prepare", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec},
		DockerImages: []string{imgV1}, DockerLayers: true,
	})
	if rc != proto.CodeOK {
		t.Fatalf("prepare 失败：%s", res.Msg)
	}
	var prep proto.Prepared
	_ = json.Unmarshal(res.Data, &prep)
	if len(prep.DockerHaveImages) != 0 || len(prep.DockerLayers) != 0 {
		t.Fatalf("首次 prepare 不应有缓存：%+v", prep)
	}

	// 写入上传目录：config、plan、docker-layers/l1 & l2
	_ = os.MkdirAll(filepath.Join(prep.Stage, "docker-layers"), 0o755)
	_ = os.WriteFile(filepath.Join(prep.Stage, "api.config.json"), cfgV1, 0o644)
	_ = os.WriteFile(filepath.Join(prep.Stage, "docker-layers", l1Diff+".tar.gz"), l1Gz, 0o644)
	_ = os.WriteFile(filepath.Join(prep.Stage, "docker-layers", l2Diff+".tar.gz"), l2Gz, 0o644)
	planV1 := proto.DockerPlan{
		ImageID: imgV1, Arch: "amd64", ConfigFile: "api.config.json",
		ConfigSHA256: hex.EncodeToString(cfgV1Sum[:]), ConfigSize: int64(len(cfgV1)),
		Layers: []proto.DockerPlanLayer{
			{DiffID: l1Diff, BlobSHA256: l1BlobSHA, Size: int64(len(l1Gz)), Reused: false},
			{DiffID: l2Diff, BlobSHA256: l2BlobSHA, Size: int64(len(l2Gz)), Reused: false},
		},
	}
	planV1Bytes, _ := json.Marshal(planV1)
	planV1Path := filepath.Join(prep.Stage, "api.docker-plan.json")
	_ = os.WriteFile(planV1Path, planV1Bytes, 0o644)
	planV1SHA, _, _ := zipx.FileSHA256(planV1Path)

	// 模拟 docker load 成功后 inspect imgV1 可查到
	// 借助自定义 System 拦截 Pipe("docker load") 在收到流后将 imgV1 标记为已存在
	loadedImgs := map[string]bool{}
	origSys := f
	sysWrap := &dockerPipeSys{fakeSys: origSys, onLoad: func() {
		loadedImgs[imgV1] = true
		delete(origSys.shellFail, inspectCmd(imgV1))
		origSys.shellOut[inspectCmd(imgV1)] = imgV1 + "\t4096\tamd64\tlinux\n"
		if loadedImgs[imgV2] {
			return
		}
	}}

	inspectCtr := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote("shop-api") + " 2>/dev/null"
	f.shellOut[inspectCtr] = `{"id":"ctr-save","name":"/shop-api","image":"` + imgV1 + `","state":{"Status":"running","Running":true}}`
	rc, res, _ = runAgentJSON(t, sysWrap, "deploy", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Stage: prep.Stage,
		Apps: []proto.AppSpec{spec},
		Releases: []proto.ReleaseSpec{{
			App: "api", ID: "20261015-100001-aaaa",
			Docker: &proto.DockerRelease{
				ImageID: imgV1, LocalImageID: "sha256:9999999999999999999999999999999999999999999999999999999999999999",
				SourceImage: "myapp:v1", Transfer: proto.DockerTransferSave, Arch: "amd64",
				Plan: "api.docker-plan.json", PlanSHA256: planV1SHA, Layers: 2,
			},
		}},
	})
	if rc != proto.CodeOK {
		t.Fatalf("首次 save 部署失败：%d %s", rc, res.Msg)
	}
	// 验证喂给 docker load 的 tar 流合法且包含 config、2 个层、manifest.json
	streamBytes := []byte(f.pipeIn["docker load"])
	tr := tar.NewReader(bytes.NewReader(streamBytes))
	var entries []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("docker load 流不是合法 tar：%v", err)
		}
		entries = append(entries, h.Name)
	}
	if len(entries) != 4 || entries[3] != "manifest.json" || !strings.HasPrefix(entries[1], "layers/000-") {
		t.Fatalf("docker load 流条目异常：%v", entries)
	}

	// 2. 再次 prepare：检查 imgV1 和 containerd 侧 LocalImageID 均命中 DockerHaveImages（0 字节 FastPath），且 l1、l2 都在 DockerLayers
	ociLocalID := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	f.shellFail[inspectCmd(ociLocalID)] = true
	rc, res, _ = runAgentJSON(t, sysWrap, "prepare", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec},
		DockerImages: []string{imgV1, ociLocalID, imgV2}, DockerLayers: true,
	})
	if rc != proto.CodeOK {
		t.Fatalf("二次 prepare 失败：%s", res.Msg)
	}
	prep = proto.Prepared{}
	_ = json.Unmarshal(res.Data, &prep)
	if len(prep.DockerHaveImages) != 2 || prep.DockerHaveImages[0] != imgV1 || prep.DockerHaveImages[1] != ociLocalID {
		t.Fatalf("应识别服务器已有 imgV1 与映射后的 LocalImageID：%v", prep.DockerHaveImages)
	}
	if len(prep.DockerLayers) != 2 {
		t.Fatalf("应返回 2 个已缓存层：%v", prep.DockerLayers)
	}

	// 3. 测试跨存储后端 FastPath：通过 LocalImageID 0 字节部署同一镜像，不调用 docker load，且 .ferry-image.env 写入真实 imgV1 并继承 LayerDiffIDs
	f.pipeIn = map[string]string{}
	rc, res, _ = runAgentJSON(t, sysWrap, "deploy", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Stage: prep.Stage,
		Apps: []proto.AppSpec{spec},
		Releases: []proto.ReleaseSpec{{
			App: "api", ID: "20261015-100002-bbbb",
			Docker: &proto.DockerRelease{
				ImageID: ociLocalID, LocalImageID: ociLocalID, SourceImage: "myapp:v1", Transfer: proto.DockerTransferSave, Arch: "amd64", FastPath: true,
			},
		}},
	})
	if rc != proto.CodeOK {
		t.Fatalf("FastPath 部署失败：%d %s", rc, res.Msg)
	}
	if f.pipeIn["docker load"] != "" {
		t.Error("FastPath 不应调用 docker load")
	}
	if envB, err := os.ReadFile(filepath.Join(f.root, "apps", "api", "running", proto.DockerImageEnvFile)); err != nil || strings.TrimSpace(string(envB)) != "FERRY_IMAGE="+imgV1 {
		t.Errorf("FastPath 后 .ferry-image.env 应写入目标真实 ImageID：%q err=%v", string(envB), err)
	}
	if metaV2 := (&Agent{req: &proto.Request{Root: f.root}}).readDockerImageMeta("api", "20261015-100002-bbbb"); metaV2 == nil || metaV2.LocalImageID != ociLocalID || len(metaV2.LayerDiffIDs) != 2 {
		t.Errorf("FastPath 版本应继承 LocalImageID 与 LayerDiffIDs：%+v", metaV2)
	}

	// 4. 破坏缓存层 l1，部署增量 v2（仅传 l3，复用 l1）：verifyStage 应返回 CodeVerify 并删掉损坏的 l1
	cacheDir := filepath.Join(f.root, ".ferry", "cache", "docker-layers")
	_ = os.WriteFile(filepath.Join(cacheDir, l1Diff+".tar.gz"), []byte("corrupted-not-gzip"), 0o644)

	rc, res, _ = runAgentJSON(t, sysWrap, "prepare", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}, DockerLayers: true,
	})
	prep = proto.Prepared{}
	_ = json.Unmarshal(res.Data, &prep)
	_ = os.MkdirAll(filepath.Join(prep.Stage, "docker-layers"), 0o755)
	_ = os.WriteFile(filepath.Join(prep.Stage, "api.config.json"), cfgV2, 0o644)
	_ = os.WriteFile(filepath.Join(prep.Stage, "docker-layers", l3Diff+".tar.gz"), l3Gz, 0o644)
	planV2 := proto.DockerPlan{
		ImageID: imgV2, Arch: "amd64", ConfigFile: "api.config.json",
		ConfigSHA256: hex.EncodeToString(cfgV2Sum[:]), ConfigSize: int64(len(cfgV2)),
		Layers: []proto.DockerPlanLayer{
			{DiffID: l1Diff, Reused: true},
			{DiffID: l3Diff, BlobSHA256: l3BlobSHA, Size: int64(len(l3Gz)), Reused: false},
		},
	}
	planV2Bytes, _ := json.Marshal(planV2)
	planV2Path := filepath.Join(prep.Stage, "api.docker-plan.json")
	_ = os.WriteFile(planV2Path, planV2Bytes, 0o644)
	planV2SHA, _, _ := zipx.FileSHA256(planV2Path)

	rc, res, _ = runAgentJSON(t, sysWrap, "deploy", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Stage: prep.Stage,
		Apps: []proto.AppSpec{spec},
		Releases: []proto.ReleaseSpec{{
			App: "api", ID: "20261015-100003-cccc",
			Docker: &proto.DockerRelease{
				ImageID: imgV2, SourceImage: "myapp:v2", Transfer: proto.DockerTransferSave, Arch: "amd64",
				Plan: "api.docker-plan.json", PlanSHA256: planV2SHA, Layers: 2, ReusedLayers: 1,
			},
		}},
	})
	if rc != proto.CodeVerify {
		t.Fatalf("缓存层损坏时应返回 CodeVerify 触发全量重试，实际 rc=%d msg=%s", rc, res.Msg)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, l1Diff+".tar.gz")); err == nil {
		t.Error("损坏的缓存层 l1 应已被自动删除")
	}

	// 5. 测试 LRU 引用计数清理：创建未引用的孤立层并调低 cap，验证孤立层被清理、被引用的层保留
	orphanDiff := strings.Repeat("a", 64)
	orphanPath := filepath.Join(cacheDir, orphanDiff+".tar.gz")
	_ = os.WriteFile(orphanPath, l1Gz, 0o644)
	oldTime := time.Now().Add(-24 * time.Hour)
	_ = os.Chtimes(orphanPath, oldTime, oldTime)
	// l2Diff 仍被保留版本 20261015-100001-aaaa 的 image.json 引用
	prevCap := dockerLayerCacheCap
	dockerLayerCacheCap = 10 // 极小上限迫使清理所有未引用层
	defer func() { dockerLayerCacheCap = prevCap }()

	ag := &Agent{Sys: f, Out: &bytes.Buffer{}, req: &proto.Request{Root: f.root}}
	ag.pruneDockerLayerCache()
	if _, err := os.Stat(orphanPath); err == nil {
		t.Error("超限时未被引用的孤立缓存层应被 LRU 删除")
	}
	if _, err := os.Stat(filepath.Join(cacheDir, l2Diff+".tar.gz")); err != nil {
		t.Error("仍被保留版本引用的层 l2 绝不能被 LRU 删除")
	}
}

type dockerPipeSys struct {
	*fakeSys
	onLoad func()
}

func (d *dockerPipeSys) Pipe(cmd string, env []string, stdin io.Reader, stdout io.Writer, timeout time.Duration) error {
	err := d.fakeSys.Pipe(cmd, env, stdin, stdout, timeout)
	if err == nil && cmd == "docker load" && d.onLoad != nil {
		d.onLoad()
	}
	return err
}

func TestStatusBatchDockerInspect(t *testing.T) {
	f := newFake(t)
	s1 := sampleDockerSpec(f.root, "api")
	s2 := sampleDockerSpec(f.root, "worker")
	os.WriteFile(filepath.Join(f.unitDir, s1.Unit), []byte("[Service]\n"), 0o644)
	os.WriteFile(filepath.Join(f.unitDir, s2.Unit), []byte("[Service]\n"), 0o644)
	f.units[s1.Unit] = &fakeUnit{active: "active", sub: "running", pid: 101, enabled: true}
	f.units[s2.Unit] = &fakeUnit{active: "active", sub: "running", pid: 102, enabled: true}

	c1, c2 := dockerContainerName(&s1), dockerContainerName(&s2)
	batchCmd := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote(c1) + " " + shellQuote(c2) + " 2>/dev/null"
	f.shellOut = map[string]string{
		batchCmd: `{"id":"1","name":"/` + c1 + `","state":{"Status":"running","Running":true},"ports":{"8080/tcp":[{"HostIp":"0.0.0.0","HostPort":"8080"}]}}` + "\n" +
			`{"id":"2","name":"/` + c2 + `","state":{"Status":"running","Running":true,"Health":{"Status":"unhealthy"}},"ports":{"9090/tcp":[{"HostIp":"127.0.0.1","HostPort":"9090"}]}}` + "\n",
	}

	rc, res, _ := runAgentJSON(t, f, "status", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{s1, s2}})
	if rc != proto.CodeOK {
		t.Fatalf("status 失败：%s", res.Msg)
	}
	var out []proto.AppStatus
	if err := json.Unmarshal(res.Data, &out); err != nil || len(out) != 2 {
		t.Fatalf("解析状态失败：%v %s", err, res.Data)
	}
	if len(out[0].Listen) != 1 || out[0].Listen[0] != "*:8080" {
		t.Errorf("api 容器监听端口未命中批量预取：%+v", out[0])
	}
	if out[1].Healthy == nil || *out[1].Healthy || len(out[1].Listen) != 1 || out[1].Listen[0] != "127.0.0.1:9090" {
		t.Errorf("worker 容器健康与监听状态未命中批量预取：%+v", out[1])
	}
	inspectCalls := 0
	for _, c := range f.calls {
		if strings.Contains(c, "docker inspect") {
			inspectCalls++
		}
	}
	if inspectCalls != 1 {
		t.Fatalf("两个运行中 Docker 应用应合并为 1 次批量 docker inspect，实际 %d 次：%v", inspectCalls, f.calls)
	}
}
