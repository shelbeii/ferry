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

	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

func makeComposeBundle(t *testing.T, dir, name string, files map[string]string) (string, string, int64) {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for rel, body := range files {
		b := []byte(body)
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	sha, sz, err := zipx.FileSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	return name, sha, sz
}

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestParseComposePSBothFormats(t *testing.T) {
	// v2.21+ NDJSON
	ndjson := "{\"Name\":\"shop-api-1\",\"Service\":\"api\",\"State\":\"running\",\"Health\":\"healthy\",\"ExitCode\":0,\"Image\":\"sha256:111\",\"Publishers\":[{\"URL\":\"127.0.0.1\",\"PublishedPort\":8080,\"TargetPort\":8080,\"Protocol\":\"tcp\"}]}\n" +
		"{\"Name\":\"shop-migrate-1\",\"Service\":\"migrate\",\"State\":\"exited\",\"Health\":\"\",\"ExitCode\":0,\"Image\":\"sha256:222\",\"Publishers\":[]}\n"
	svcs, err := parseComposePS(ndjson)
	if err != nil || len(svcs) != 2 {
		t.Fatalf("NDJSON 解析失败：svcs=%+v err=%v", svcs, err)
	}
	if svcs[0].Service != "api" || svcs[0].State != "running" || svcs[0].Health != "healthy" || len(svcs[0].Ports) != 1 || svcs[0].Ports[0] != "127.0.0.1:8080" {
		t.Fatalf("api 状态异常：%+v", svcs[0])
	}
	if svcs[1].Service != "migrate" || svcs[1].State != "exited" || svcs[1].ExitCode != 0 {
		t.Fatalf("migrate 状态异常：%+v", svcs[1])
	}

	// v2.0-v2.20 JSON array
	arr := `[{"Name":"shop-db-1","Service":"db","State":"running","Health":"unhealthy","ExitCode":0,"Image":"postgres:16","Publishers":[{"URL":"0.0.0.0","PublishedPort":5432,"TargetPort":5432,"Protocol":"tcp"}]}]`
	svcs2, err := parseComposePS(arr)
	if err != nil || len(svcs2) != 1 {
		t.Fatalf("JSON 数组解析失败：svcs=%+v err=%v", svcs2, err)
	}
	if svcs2[0].Health != "unhealthy" || len(svcs2[0].Ports) != 1 || svcs2[0].Ports[0] != "*:5432" {
		t.Fatalf("db 状态异常：%+v", svcs2[0])
	}
}

func TestComposeDeployHealthSecretsMonitorAndRollback(t *testing.T) {
	f := newFake(t)
	f.appOf["shop-stack.service"] = "stack"

	layerRaw := []byte("fake-layer-tar-bytes")
	diffID := sha256HexBytes(layerRaw)
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	gw.Write(layerRaw)
	gw.Close()

	cfgBytes := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":["sha256:` + diffID + `"]}}`)
	imgID := "sha256:" + sha256HexBytes(cfgBytes)

	inspectCmd := func(ref string) string {
		return "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' " + shellQuote(ref) + " 2>&1"
	}
	psCmd := "docker compose -p 'shop-stack' ps --all --format json 2>/dev/null"
	f.shellFail = map[string]bool{inspectCmd(imgID): true}
	f.shellOut = map[string]string{
		psCmd: "{\"Name\":\"shop-stack-api-1\",\"Service\":\"api\",\"State\":\"running\",\"Health\":\"healthy\",\"ExitCode\":0,\"Image\":\"" + imgID + "\",\"Publishers\":[{\"URL\":\"127.0.0.1\",\"PublishedPort\":8080,\"TargetPort\":8080,\"Protocol\":\"tcp\"}]}\n" +
			"{\"Name\":\"shop-stack-migrate-1\",\"Service\":\"migrate\",\"State\":\"exited\",\"Health\":\"\",\"ExitCode\":0,\"Image\":\"alpine:3.20\",\"Publishers\":[]}\n",
		"systemctl is-enabled 'shop-stack.service' 2>/dev/null": "enabled\n",
	}

	sysWrap := &dockerPipeSys{fakeSys: f, onLoad: func() {
		delete(f.shellFail, inspectCmd(imgID))
		f.shellOut[inspectCmd(imgID)] = imgID + "\t4096\tamd64\tlinux\n"
	}}

	unitText := ManagedMarker + " — test\n# project=shop app=stack target=prod type=compose composeProject=shop-stack oneShot=migrate\n[Unit]\nDescription=shop stack\n[Service]\nType=simple\nExecStart=/usr/bin/env docker compose -p shop-stack up --no-build\n"
	secrets := proto.AppSecretValues{"DB_PASSWORD": "s3cr$t=val"}
	spec := proto.AppSpec{
		Name:         "stack",
		Type:         proto.TypeCompose,
		Unit:         "shop-stack.service",
		UnitText:     unitText,
		KeepReleases: 2,
		Health:       proto.Health{TimeoutSec: 5, StableSec: 0},
		Secrets:      &secrets,
		Compose: &proto.ComposeSpec{
			Project:         "shop-stack",
			Files:           []string{"compose.yaml"},
			Transfer:        proto.DockerTransferSave,
			Pull:            proto.DockerPullMissing,
			StopTimeoutSec:  30,
			SecretsServices: []string{"api"},
			OneShotServices: []string{"migrate"},
			AllServices:     []string{"api", "migrate"},
			BuildServices:   []string{"api"},
			Env:             map[string]string{"TAG": "v1", "DOLLAR": "a$b"},
		},
	}

	f.shellOut[buildComposeCommand(spec.Compose, appPath(f, "stack", "running"))+" config --format json 2>/dev/null"] = "{\"services\":{\"api\":{},\"migrate\":{}}}"
	rc, prepRes, _ := runAgentJSON(t, sysWrap, "prepare", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec},
		DockerImages: []string{imgID}, DockerLayers: true,
	})
	if rc != proto.CodeOK {
		t.Fatalf("prepare 失败：%d %s", rc, prepRes.Msg)
	}
	var prep proto.Prepared
	_ = json.Unmarshal(prepRes.Data, &prep)

	if err := os.MkdirAll(filepath.Join(prep.Stage, "docker-layers"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundleName, bundleSHA, bundleSz := makeComposeBundle(t, prep.Stage, "stack.compose.tar.gz", map[string]string{
		"compose.yaml": "services:\n  api:\n    build: ./api\n  migrate:\n    image: alpine:3.20\n",
	})
	layerPath := filepath.Join(prep.Stage, "docker-layers", diffID+".tar.gz")
	if err := os.WriteFile(layerPath, gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	layerBlobSHA, layerSize, _ := zipx.FileSHA256(layerPath)

	cfgName := "stack-api.config.json"
	if err := os.WriteFile(filepath.Join(prep.Stage, cfgName), cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	cfgSHA, cfgSize, _ := zipx.FileSHA256(filepath.Join(prep.Stage, cfgName))

	plan := proto.DockerPlan{
		ImageID:      imgID,
		SourceTag:    "ferry-build/shop-stack-api:amd64",
		Arch:         "amd64",
		ConfigFile:   cfgName,
		ConfigSHA256: cfgSHA,
		ConfigSize:   cfgSize,
		ImageSize:    4096,
		Layers:       []proto.DockerPlanLayer{{DiffID: diffID, BlobSHA256: layerBlobSHA, Size: layerSize}},
	}
	pb, _ := json.Marshal(plan)
	planName := "stack-api.docker-plan.json"
	if err := os.WriteFile(filepath.Join(prep.Stage, planName), pb, 0o644); err != nil {
		t.Fatal(err)
	}
	planSHA, _, _ := zipx.FileSHA256(filepath.Join(prep.Stage, planName))

	rc, resp, _ := runAgentJSON(t, sysWrap, "deploy", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Stage: prep.Stage,
		Apps: []proto.AppSpec{spec},
		Releases: []proto.ReleaseSpec{{
			App: "stack",
			ID:  "20261015-100001-aaaa",
			Compose: &proto.ComposeRelease{
				Bundle:       bundleName,
				BundleSHA256: bundleSHA,
				BundleSize:   bundleSz,
				Services: map[string]proto.DockerRelease{
					"api": {
						ImageID:     imgID,
						SourceImage: plan.SourceTag,
						Transfer:    proto.DockerTransferSave,
						Arch:        "amd64",
						Plan:        planName,
						PlanSHA256:  planSHA,
						Layers:      1,
						ImageSize:   4096,
					},
				},
			},
		}},
	})
	if rc != proto.CodeOK {
		t.Fatalf("Compose 部署失败：rc=%d msg=%s data=%s", rc, resp.Msg, string(resp.Data))
	}

	// 检查版本目录里的 .ferry-compose.yaml / .ferry-compose.env / .ferry-compose-runtime.env
	relDir := filepath.Join(f.root, "apps", "stack", "running")
	overrideRaw, err := os.ReadFile(filepath.Join(relDir, proto.ComposeOverrideFile))
	if err != nil {
		t.Fatalf("读取 override 失败：%v", err)
	}
	override := string(overrideRaw)
	for _, want := range []string{
		"image: " + imgID,
		"dev.ferry.managed: \"true\"",
		"dev.ferry.unit: shop-stack.service",
		"max-size: 20m",
		proto.ComposeRuntimeEnvFile,
	} {
		if !strings.Contains(override, want) {
			t.Errorf("override 缺少 %q：\n%s", want, override)
		}
	}
	if strings.Count(override, proto.ComposeRuntimeEnvFile) != 1 {
		t.Errorf("只有 secretsServices 中的 api 应挂载 runtime env：\n%s", override)
	}
	envRaw, err := os.ReadFile(filepath.Join(relDir, proto.ComposeEnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envRaw), `DOLLAR="a\$b"`) || !strings.Contains(string(envRaw), `FERRY_DATA_DIR="`) {
		t.Errorf(".ferry-compose.env 转义或内置变量异常：\n%s", string(envRaw))
	}
	rtRaw, err := os.ReadFile(filepath.Join(relDir, proto.ComposeRuntimeEnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(rtRaw) != "DB_PASSWORD=\"s3cr\\$t=val\"\n" {
		t.Errorf(".ferry-compose-runtime.env 内容异常：%q", string(rtRaw))
	}

	// 验证 status 读取 ComposeServices 与监听地址，且 oneShot=migrate exit 0 不报错
	rc, stResp, _ := runAgentJSON(t, sysWrap, "status", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
	if rc != proto.CodeOK {
		t.Fatalf("status 失败：%s", stResp.Msg)
	}
	var statuses []proto.AppStatus
	_ = json.Unmarshal(stResp.Data, &statuses)
	if len(statuses) != 1 || len(statuses[0].ComposeServices) != 2 || statuses[0].Problem != "" {
		t.Fatalf("status 异常：%+v", statuses)
	}
	if len(statuses[0].Listen) != 1 || statuses[0].Listen[0] != "127.0.0.1:8080" {
		t.Fatalf("listen 异常：%v", statuses[0].Listen)
	}

	// 模拟子服务 unhealthy：status 和 monitor 均应立即检出问题
	f.shellOut[psCmd] = "{\"Name\":\"shop-stack-api-1\",\"Service\":\"api\",\"State\":\"running\",\"Health\":\"unhealthy\",\"ExitCode\":0,\"Image\":\"" + imgID + "\",\"Publishers\":[]}\n" +
		"{\"Name\":\"shop-stack-migrate-1\",\"Service\":\"migrate\",\"State\":\"exited\",\"Health\":\"\",\"ExitCode\":0,\"Image\":\"alpine:3.20\",\"Publishers\":[]}\n"
	_, stResp2, _ := runAgentJSON(t, sysWrap, "status", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}})
	var statuses2 []proto.AppStatus
	_ = json.Unmarshal(stResp2.Data, &statuses2)
	if statuses2[0].Healthy == nil || *statuses2[0].Healthy || !strings.Contains(statuses2[0].Problem, "unhealthy") {
		t.Fatalf("子服务 unhealthy 应反映在 status 中：%+v", statuses2[0])
	}

	// monitorCheck 应报告 compose 子服务异常
	monAgent := &Agent{Sys: sysWrap, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}}
	probs, _ := monAgent.monitorCheck([]monitorEntry{{
		MonitorSpec: proto.MonitorSpec{Project: "shop", Target: "prod", DiskPct: 99, CertDays: 14},
		Root:        f.root,
	}}, &monitorState{UnitSince: map[string]string{}})
	foundComposeAlert := false
	for _, p := range probs {
		if p.Key == "compose:shop-stack.service" && strings.Contains(p.Text, "unhealthy") {
			foundComposeAlert = true
		}
	}
	if !foundComposeAlert {
		t.Fatalf("monitorCheck 应报告 Compose 子服务 unhealthy，got: %+v", probs)
	}

	// 恢复 healthy，测试 secretset（非 Windows，因 NTFS 无 0600 权限位）
	f.shellOut[psCmd] = "{\"Name\":\"shop-stack-api-1\",\"Service\":\"api\",\"State\":\"running\",\"Health\":\"healthy\",\"ExitCode\":0,\"Image\":\"" + imgID + "\",\"Publishers\":[]}\n{\"Service\":\"migrate\",\"State\":\"exited\",\"ExitCode\":0}\n"
	if runtime.GOOS != "windows" {
		rotated := proto.AppSecretValues{"DB_PASSWORD": "new$secret"}
		rotSpec := spec
		rotSpec.Secrets = &rotated
		rc, secResp, _ := runAgentJSON(t, sysWrap, "secretset", &proto.Request{
			Root: f.root, Project: "shop", Target: "prod",
			Apps: []proto.AppSpec{rotSpec}, RestartSecrets: true,
		})
		if rc != proto.CodeOK {
			t.Fatalf("Compose secretset 失败：%s", secResp.Msg)
		}
		got, _ := os.ReadFile(filepath.Join(relDir, proto.ComposeRuntimeEnvFile))
		if string(got) != "DB_PASSWORD=\"new\\$secret\"\n" {
			t.Fatalf("secretset 未更新 runtime env：%q", string(got))
		}
	}

	// 测试 Compose 按子服务读取日志，并校验 .ferry-compose-runtime.env 不可被当作日志文件读取
	rc, badLogResp, _ := runAgentJSON(t, sysWrap, "logtail", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec},
		LogJournal: false, LogFile: proto.ComposeRuntimeEnvFile, Lines: 50,
	})
	if rc != proto.CodeBadInput {
		t.Fatalf("不得允许读取 .ferry-compose-runtime.env 作为日志：rc=%d msg=%s", rc, badLogResp.Msg)
	}
	rc, badSvcResp, _ := runAgentJSON(t, sysWrap, "logtail", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec},
		LogJournal: true, LogService: "nope", Lines: 50,
	})
	if rc != proto.CodeBadInput || !strings.Contains(badSvcResp.Msg, "没有子服务") {
		t.Fatalf("未知 Compose 子服务应拒绝：rc=%d msg=%s", rc, badSvcResp.Msg)
	}
	// 清空 run.json 起始时间以获得确定性命令匹配，校验正常子服务日志读取
	_ = os.Remove(filepath.Join(f.root, ".ferry", "apps", "stack", "run.json"))
	f.shellOut["docker compose -p 'shop-stack' logs --no-color --timestamps --tail 50 -- 'api' 2>&1"] = "2026-10-15T10:00:01Z api ready\n"
	rc, svcLogResp, _ := runAgentJSON(t, sysWrap, "logtail", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec},
		LogJournal: true, LogService: "api", Lines: 50,
	})
	if rc != proto.CodeOK || !strings.Contains(string(svcLogResp.Data), "api ready") {
		t.Fatalf("读取 Compose 子服务 api 日志失败：rc=%d msg=%s data=%s", rc, svcLogResp.Msg, string(svcLogResp.Data))
	}

	// 测试 pruneDockerRelease 对 Compose 服务锚定标签的精准清理
	f.calls = nil
	monAgent.pruneDockerRelease(&spec, "20261015-100001-aaaa")
	wantTag := proto.ComposeAnchorTag("shop", "stack", "api", "20261015-100001-aaaa")
	foundRmi := false
	for _, c := range f.calls {
		if strings.Contains(c, "docker rmi") && strings.Contains(c, wantTag) {
			foundRmi = true
		}
	}
	if !foundRmi {
		t.Fatalf("pruneDockerRelease 应按 Compose 锚定标签清理 %s，实际命令：%v", wantTag, f.calls)
	}
}

func TestComposeCompletionAndReplicaGate(t *testing.T) {
	f := newFake(t)
	s := &proto.AppSpec{Name: "demo", Type: proto.TypeCompose, Health: proto.Health{HTTP: "http://early", TimeoutSec: 2}, Compose: &proto.ComposeSpec{Project: "test", Profiles: []string{"live"}, AllServices: []string{"web", "disabled", "seed", "optional"}, CompletionServices: []string{"seed"}, OptionalServices: []string{"optional"}}}
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
	ps := "docker compose -p 'test' ps --all --format json 2>/dev/null"
	f.shellOut = map[string]string{buildComposeCommand(s.Compose, a.runningDir("demo")) + " config --format json 2>/dev/null": `{"services":{"web":{"deploy":{"replicas":2}},"seed":{"scale":1},"optional":{}}}`}
	f.unit("stack").active = "active"
	web := `{"Service":"web","State":"running"}` + "\n"
	seed := `{"Service":"seed","State":"exited","ExitCode":0}`
	for _, body := range []string{web + web + `{"Service":"seed","State":"running"}`, web + web + `{"Service":"seed","State":"exited","ExitCode":1}`, web + web, web + seed, seed} {
		f.shellOut[ps] = body
		if err := a.waitReady(s, "stack"); err == nil {
			t.Fatalf("early readiness: %s", body)
		}
	}
	f.shellOut[ps] = web + web + seed
	if err := a.waitReady(s, "stack"); err != nil {
		t.Fatal(err)
	}
}

func TestComposeServiceTailFollowUsesResolvedProject(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
	if err := os.MkdirAll(a.verMetaDir("stack", id1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.releaseDir("stack", id1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.writeRunning("stack", id1); err != nil {
		t.Fatal(err)
	}
	chk, _ := json.Marshal(composeReleaseCheck{Project: "installed-proj", Files: []string{"docker-compose.yml"}})
	if err := os.WriteFile(a.verFile("stack", id1, composeCheckFile), chk, 0o644); err != nil {
		t.Fatal(err)
	}
	f.shellOut = map[string]string{
		"docker compose -p 'installed-proj' logs --no-color --timestamps --tail 20 -- 'web' 2>&1": "2026-12-22T01:00:00Z ok\n",
	}
	s := &proto.AppSpec{Name: "stack", Type: proto.TypeCompose, Unit: "demo-stack.service", Compose: &proto.ComposeSpec{Project: "next-proj"}}
	tail, err := a.composeServiceTail(s, "web", proto.LogRun{Current: true}, 20, true)
	if err != nil {
		t.Fatal(err)
	}
	wantFollow := "docker compose -p 'installed-proj' logs --no-color --timestamps -f --tail 0 -- 'web'"
	if tail.Follow != wantFollow {
		t.Fatalf("Follow=%q want=%q", tail.Follow, wantFollow)
	}
}
