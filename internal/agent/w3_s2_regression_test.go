package agent

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/zipx"
)

// B103: docker-guard.json 损坏或读取失败时绝不可静默视为空（fail-open），必须失败中止并保留既有 DOCKER-USER 规则。
func TestB103DockerGuardCorruptFailClosed(t *testing.T) {
	dir := t.TempDir()
	// 1. 文件不存在时视为合法空状态
	if st, err := loadGuard(dir); err != nil || len(st.Ports) != 0 {
		t.Fatalf("missing docker-guard.json should return empty state, got st=%+v err=%v", st, err)
	}

	// 2. 损坏内容（截断 JSON / null / 非法端口条目）均返回明确错误
	for name, body := range map[string]string{
		"truncated":    `{"iface":"eth0","ports":[{"port":3306`,
		"null":         `null`,
		"invalid-port": `{"iface":"eth0","ports":[{"port":0,"proto":"tcp"}]}`,
		"invalid-prot": `{"iface":"eth0","ports":[{"port":3306,"proto":"icmp"}]}`,
	} {
		t.Run("corrupt_"+name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.WriteFile(guardFile(d), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadGuard(d); err == nil {
				t.Fatalf("loadGuard(%s) must return error", name)
			}
		})
	}

	// 3. setGuard 与 dockerPortSet 读到损坏文件时必须立即中止：不执行 iptables、不改写脚本、不删/覆写 docker-guard.json
	corruptRaw := []byte(`{"iface":"eth0","ports":[{"port":3306`)
	origScript := []byte("#!/bin/sh\n# existing guard rules for 3306 and 6379\n")
	if err := os.WriteFile(guardFile(dir), corruptRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guardScript(dir), origScript, 0o700); err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: dir, Actor: "admin"}}
	for _, block := range []bool{true, false} {
		err := a.setGuard([]string{"eth0"}, guardEntry{Port: 27017, Proto: "tcp"}, block)
		if err == nil {
			t.Fatalf("setGuard(block=%v) must fail on corrupt docker-guard.json", block)
		}
		if len(f.calls) != 0 {
			t.Fatalf("setGuard(block=%v) must not invoke shell/systemctl on corrupt state: %v", block, f.calls)
		}
	}
	if got, _ := os.ReadFile(guardFile(dir)); !bytes.Equal(got, corruptRaw) {
		t.Fatalf("corrupt docker-guard.json must remain untouched, got %q", got)
	}
	if got, _ := os.ReadFile(guardScript(dir)); !bytes.Equal(got, origScript) {
		t.Fatalf("existing docker-guard.sh must remain untouched, got %q", got)
	}

	// 4. dockerGuard 扫描报告应保留实时规则并在 Notes 提醒状态文件损坏
	proc := t.TempDir()
	_ = os.MkdirAll(filepath.Join(proc, "net"), 0o755)
	_ = os.WriteFile(filepath.Join(proc, "net", "route"), []byte("Iface\tDestination\tGateway\neth0\t00000000\t0101A8C0\n"), 0o644)
	sc := &fwScan{proc: proc, ferryDir: dir, run: fakeRun(map[string]string{
		"firewall-cmd": "none", "command -v ufw": "none", "iptables -S INPUT": "", "nft list ruleset": "",
		"iptables -S DOCKER-USER": dockerUser,
		"docker ps":               "aaaa\tmysql\t0.0.0.0:3306->3306/tcp\t\n",
	})}
	rep, _ := sc.report()
	foundNote := false
	for _, n := range rep.Notes {
		if strings.Contains(n, "Docker 端口防护记录") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("dockerGuard scan should warn about corrupt guard file in rep.Notes, got: %v", rep.Notes)
	}
	// dockerPortSet 放行 3306 也必须失败中止
	var p3306 *proto.PortInfo
	for i := range rep.Ports {
		if rep.Ports[i].Port == 3306 && rep.Ports[i].Proto == "tcp" {
			p3306 = &rep.Ports[i]
		}
	}
	if p3306 == nil || !p3306.Guard {
		t.Fatalf("expected live guarded port 3306/tcp in report: %+v", rep.Ports)
	}
	if rc := a.dockerPortSet(sc, rep, p3306, "open"); rc != proto.CodeFailed {
		t.Fatalf("dockerPortSet(open) must fail on corrupt guard file, got rc=%d", rc)
	}
	if len(f.calls) != 0 {
		t.Fatalf("dockerPortSet must not execute any shell commands on corrupt guard file: %v", f.calls)
	}
}

// B104: MemAvailable < 1 MB（甚至 0 kB）时必须继续触发高内存告警，绝不能误判字段缺失而发送虚假「已恢复」通知。
func TestB104MemAvailableUnder1MBTriggersAlertNotRecovery(t *testing.T) {
	proc := t.TempDir()
	oldProc, oldCPU := procDir, cpuCount
	procDir, cpuCount = proc, func() int { return 2 }
	defer func() { procDir, cpuCount = oldProc, oldCPU }()

	memFile := filepath.Join(proc, "meminfo")
	// 1. 核对 memInfoKB 区分 0 kB / 512 kB / 缺失字段
	_ = os.WriteFile(memFile, []byte("MemTotal:        8000000 kB\nMemFree:             512 kB\nMemAvailable:        512 kB\n"), 0o644)
	if tot, av, ok := memInfoKB(memFile); !ok || tot != 8000000 || av != 512 {
		t.Fatalf("memInfoKB(512kB) = (%d, %d, %v)", tot, av, ok)
	}
	_ = os.WriteFile(memFile, []byte("MemTotal:        8000000 kB\nMemFree:               0 kB\nMemAvailable:          0 kB\n"), 0o644)
	if tot, av, ok := memInfoKB(memFile); !ok || tot != 8000000 || av != 0 {
		t.Fatalf("memInfoKB(0kB) = (%d, %d, %v)", tot, av, ok)
	}
	_ = os.WriteFile(memFile, []byte("MemTotal:        8000000 kB\nMemFree:          100000 kB\n"), 0o644)
	if tot, av, ok := memInfoKB(memFile); ok || tot != 8000000 || av != 0 {
		t.Fatalf("memInfoKB(missing MemAvailable) = (%d, %d, %v)", tot, av, ok)
	}
	// 缺少 MemAvailable 时 collectMetricSample 也不应伪造 100%
	sampleMissing, _, _, _ := collectMetricSample(proc, &monitorState{}, time.Now(), 0, 0)
	if sampleMissing.MemPct != 0 {
		t.Fatalf("missing MemAvailable must not fabricate MemPct=100, got %.1f", sampleMissing.MemPct)
	}

	// 2. 完整 monitorRun 多轮测试：95% -> 512 kB -> 0 kB 全程维持告警，绝不误发 recovered
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: t.TempDir()}}
	a.req.Monitor = &proto.MonitorSpec{
		Action: "on", Project: "shop", Target: "prod", MemPct: 90, DiskPct: 99,
		Channels: []proto.MonitorChannel{{Name: "群", Kind: "webhook", URL: "http://x"}},
	}
	if rc := a.monitor(); rc != 0 {
		t.Fatal("开启监控失败")
	}
	var sent []notify.Event
	send := func(_ []proto.MonitorChannel, ev notify.Event) map[string]string {
		sent = append(sent, ev)
		return map[string]string{"群": ""}
	}

	// 第 1 轮：95% 告警
	_ = os.WriteFile(memFile, []byte("MemTotal:        8000000 kB\nMemAvailable:     400000 kB\n"), 0o644)
	a.monitorRun(send)
	if len(sent) != 1 || sent[0].Action != "alert" || !strings.Contains(strings.Join(sent[0].Lines, "\n"), "内存用了 95%") {
		t.Fatalf("第 1 轮应发出 95%% 内存告警：%+v", sent)
	}

	// 第 2 轮：跌破 1 MB（512 kB）—— mem 键仍在，绝不发 recovered！
	f.now = f.now.Add(5 * time.Minute)
	_ = os.WriteFile(memFile, []byte("MemTotal:        8000000 kB\nMemAvailable:        512 kB\n"), 0o644)
	a.monitorRun(send)
	for _, ev := range sent {
		if ev.Action == "recovered" {
			t.Fatalf("MemAvailable=512 kB 时绝不能发送虚假恢复通知：%+v", sent)
		}
	}
	got512 := a.resourceFindings([]monitorEntry{{MonitorSpec: proto.MonitorSpec{MemPct: 99}}}, f.now)
	if len(got512) != 1 || got512[0].Key != "mem" || !strings.Contains(got512[0].Text, "512.0 KB") {
		t.Fatalf("MemAvailable=512 kB 应触发 mem 告警并显示精确剩余量：%+v", got512)
	}

	// 第 3 轮：完全耗尽（0 kB）—— mem 键仍在，metrics 为 100%，绝不发 recovered！
	f.now = f.now.Add(5 * time.Minute)
	_ = os.WriteFile(memFile, []byte("MemTotal:        8000000 kB\nMemAvailable:          0 kB\n"), 0o644)
	a.monitorRun(send)
	for _, ev := range sent {
		if ev.Action == "recovered" {
			t.Fatalf("MemAvailable=0 kB 时绝不能发送虚假恢复通知：%+v", sent)
		}
	}
	got0 := a.resourceFindings([]monitorEntry{{MonitorSpec: proto.MonitorSpec{MemPct: 99}}}, f.now)
	if len(got0) != 1 || got0[0].Key != "mem" || !strings.Contains(got0[0].Text, "100%") {
		t.Fatalf("MemAvailable=0 kB 应触发 100%% mem 告警：%+v", got0)
	}
	sample0, _, _, _ := collectMetricSample(proc, &monitorState{}, f.now, 0, 1)
	if sample0.MemPct != 100.0 {
		t.Fatalf("MemAvailable=0 kB 指标应为 100.0，实际 %.1f", sample0.MemPct)
	}
}

// B105: Docker 应用在普通模式与 zeroDowntime 间切换及跨模式回滚时，installedRuntimeSpec 与 status 批量预查必须准确识别实装容器名。
func TestB105InstalledRuntimeSpecZeroDowntimeToggleAndRollback(t *testing.T) {
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}, appRoots: map[string]string{}}

	mkUnit := func(ctr string) string {
		return ManagedMarker + "\n[Service]\nExecStart=/usr/bin/env docker run --rm --name " + ctr + " ${FERRY_IMAGE}\n"
	}
	zdSpecFor := func(app, baseCtr string) *proto.ZeroDowntime {
		return &proto.ZeroDowntime{
			Slots: [2]proto.Slot{
				{Name: "a", Unit: "shop-" + app + ".service", UnitText: mkUnit(baseCtr + "-a"), Port: 18080},
				{Name: "b", Unit: "shop-" + app + "-b.service", UnitText: mkUnit(baseCtr + "-b"), Port: 18081},
			},
		}
	}
	setupVer := func(app, id, metaCtr, savedUnitCtr string) {
		_ = os.MkdirAll(a.releaseDir(app, id), 0o755)
		_ = os.MkdirAll(a.verMetaDir(app, id), 0o755)
		dm, _ := json.Marshal(&proto.ReleaseDockerMeta{ImageID: "sha256:1111", Container: metaCtr})
		_ = os.WriteFile(filepath.Join(a.verMetaDir(app, id), proto.DockerImageMetaFile), dm, 0o644)
		if savedUnitCtr != "" {
			_ = os.WriteFile(a.verFile(app, id, "unit.service"), []byte(mkUnit(savedUnitCtr)), 0o644)
		}
	}

	// 场景 1：当前普通部署运行 shop-api，本地配置开启 zeroDowntime 后未部署前查 status / appinfo
	setupVer("api", id1, "shop-api", "shop-api")
	_ = os.WriteFile(a.unitPath("shop-api.service"), []byte(mkUnit("shop-api")), 0o644)
	_ = a.writeRunning("api", id1)
	f.units["shop-api.service"] = &fakeUnit{active: "active", sub: "running", pid: 101, enabled: true}
	inspectNormal := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote("shop-api") + " 2>/dev/null"
	f.shellOut = map[string]string{
		inspectNormal: `{"id":"c1","name":"/shop-api","state":{"Status":"running","Running":true}}`,
	}

	specEnableZD := proto.AppSpec{
		Name: "api", Type: proto.TypeDocker, Unit: "shop-api.service", UnitText: mkUnit("shop-api-a"),
		Docker: &proto.DockerSpec{Container: "shop-api", Transfer: proto.DockerTransferRegistry},
		ZD:     zdSpecFor("api", "shop-api"),
	}
	resolved1, err := a.installedRuntimeSpec(&specEnableZD, id1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resolved1.ZD != nil || dockerContainerName(&resolved1) != "shop-api" {
		t.Fatalf("普通部署开启 ZD 未部署前，应解析为普通容器 shop-api 且 ZD=nil，实际 ctr=%q ZD=%v", dockerContainerName(&resolved1), resolved1.ZD)
	}
	rc, stRes, _ := runAgentJSON(t, f, "status", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{specEnableZD}})
	if rc != proto.CodeOK {
		t.Fatalf("status failed: %s", stRes.Msg)
	}
	var sts []proto.AppStatus
	_ = json.Unmarshal(stRes.Data, &sts)
	if len(sts) != 1 || sts[0].Container != "shop-api" || (sts[0].Healthy != nil && !*sts[0].Healthy) || sts[0].Problem != "" {
		t.Fatalf("开启 ZD 未部署前 status 不应误报不健康或拼出 shop-api-a：%+v", sts)
	}

	// 场景 2：当前 ZD 槽位 a 运行 shop-api-a，本地配置关闭 zeroDowntime 后未部署前查 status
	setupVer("api2", id1, "shop-api2", "shop-api2-a")
	_ = os.WriteFile(a.unitPath("shop-api2.service"), []byte(mkUnit("shop-api2-a")), 0o644)
	_ = a.writeRunning("api2", id1)
	slotA, _ := json.Marshal(zdState{Slot: "a", Units: []string{"shop-api2.service", "shop-api2-b.service"}})
	_ = os.WriteFile(a.zdFile("api2"), slotA, 0o644)
	f.units["shop-api2.service"] = &fakeUnit{active: "active", sub: "running", pid: 102, enabled: true}
	inspectSlotA := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote("shop-api2-a") + " 2>/dev/null"
	f.shellOut[inspectSlotA] = `{"id":"c2","name":"/shop-api2-a","state":{"Status":"running","Running":true}}`

	specDisableZD := proto.AppSpec{
		Name: "api2", Type: proto.TypeDocker, Unit: "shop-api2.service", UnitText: mkUnit("shop-api2"),
		Docker: &proto.DockerSpec{Container: "shop-api2", Transfer: proto.DockerTransferRegistry},
		ZD:     nil,
	}
	resolved2, err := a.installedRuntimeSpec(&specDisableZD, id1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dockerContainerName(&resolved2) != "shop-api2-a" {
		t.Fatalf("ZD 槽位 a 关闭 ZD 后应解析为实装容器 shop-api2-a，实际 %q", dockerContainerName(&resolved2))
	}
	// 同时验证 status 批量预查（2 个运行中 Docker 应用）拼出的是真实容器名 shop-api 和 shop-api2-a
	batchCmd := "docker inspect --type container --format " + shellQuote(dockerInspectTmpl) + " " + shellQuote("shop-api") + " " + shellQuote("shop-api2-a") + " 2>/dev/null"
	f.shellOut[batchCmd] = `{"id":"c1","name":"/shop-api","state":{"Status":"running","Running":true}}` + "\n" +
		`{"id":"c2","name":"/shop-api2-a","state":{"Status":"running","Running":true}}` + "\n"
	f.calls = nil
	rc, stRes2, _ := runAgentJSON(t, f, "status", &proto.Request{Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{specEnableZD, specDisableZD}})
	if rc != proto.CodeOK {
		t.Fatalf("batch status failed: %s", stRes2.Msg)
	}
	var sts2 []proto.AppStatus
	_ = json.Unmarshal(stRes2.Data, &sts2)
	if len(sts2) != 2 || sts2[0].Container != "shop-api" || sts2[1].Container != "shop-api2-a" || sts2[0].Problem != "" || sts2[1].Problem != "" {
		t.Fatalf("跨模式批量 status 容器名异常：%+v", sts2)
	}

	// 场景 3：ZD 槽位 b 运行中，versions/<id>/unit.service 存的是旧槽位 a，但实装 systemd 单元为 shop-api3-b.service（--name shop-api3-b）
	setupVer("api3", id2, "shop-api3", "shop-api3-a")
	_ = os.WriteFile(a.unitPath("shop-api3-b.service"), []byte(mkUnit("shop-api3-b")), 0o644)
	_ = a.writeRunning("api3", id2)
	slotB, _ := json.Marshal(zdState{Slot: "b", Units: []string{"shop-api3.service", "shop-api3-b.service"}})
	_ = os.WriteFile(a.zdFile("api3"), slotB, 0o644)
	specSlotB := proto.AppSpec{
		Name: "api3", Type: proto.TypeDocker, Unit: "shop-api3-b.service",
		Docker: &proto.DockerSpec{Container: "shop-api3", Transfer: proto.DockerTransferRegistry},
		ZD:     zdSpecFor("api3", "shop-api3"),
	}
	resolved3, err := a.installedRuntimeSpec(&specSlotB, id2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resolved3.ZD == nil || dockerContainerName(&resolved3) != "shop-api3-b" {
		t.Fatalf("ZD 槽位 b 运行中应读取实装单元得到 shop-api3-b 且保留 ZD，实际 ctr=%q ZD=%v", dockerContainerName(&resolved3), resolved3.ZD)
	}

	// 场景 4：基础容器名本身以 -a 结尾（my-app-a）的普通部署，开启 ZD 未部署前绝不误剥离 -a
	setupVer("api4", id1, "my-app-a", "my-app-a")
	_ = os.WriteFile(a.unitPath("shop-api4.service"), []byte(mkUnit("my-app-a")), 0o644)
	_ = a.writeRunning("api4", id1)
	specEndA := proto.AppSpec{
		Name: "api4", Type: proto.TypeDocker, Unit: "shop-api4.service",
		Docker: &proto.DockerSpec{Container: "my-app-a", Transfer: proto.DockerTransferRegistry},
		ZD:     zdSpecFor("api4", "my-app-a"),
	}
	resolved4, err := a.installedRuntimeSpec(&specEndA, id1, nil)
	if err != nil || resolved4.ZD != nil || dockerContainerName(&resolved4) != "my-app-a" {
		t.Fatalf("容器名自带 -a 后缀的普通部署不应误拼双 -a：ctr=%q ZD=%v err=%v", dockerContainerName(&resolved4), resolved4.ZD, err)
	}

	// 场景 5：关闭 ZD 部署普通版 v2 后，手工 rollback 回旧 ZD 版本 v1（传入 v1 的 unit.service bytes）
	resolved5, err := a.installedRuntimeSpec(&specDisableZD, id1, []byte(mkUnit("shop-api2-a")))
	if err != nil || dockerContainerName(&resolved5) != "shop-api2-a" {
		t.Fatalf("跨模式回滚到旧 ZD 版本应使用 unitBytes 中的真实容器名 shop-api2-a，实际 %q err=%v", dockerContainerName(&resolved5), err)
	}
}

// B106 & B107: Docker 层缓存须完整校验 gzip 流与解压 diffID、禁止 !Reused 缺失静默放行，并在 docker load 失败时自动剔除坏层。
func TestB106B107DockerLayerCacheIntegrityAndSelfHealing(t *testing.T) {
	f := newFake(t)
	spec := sampleDockerSpec(f.root, "api")
	spec.Docker.Transfer = proto.DockerTransferSave

	l1Gz, l1Diff, l1BlobSHA := makeTestGzipLayer(t, strings.Repeat("layer-one-content-", 80))
	cfgBytes := []byte(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":["sha256:` + l1Diff + `"]}}`)
	cfgSum := sha256.Sum256(cfgBytes)
	imgID := "sha256:" + hex.EncodeToString(cfgSum[:])

	prepareStage := func(t *testing.T, layers []proto.DockerPlanLayer, writeStaged func(stage string)) (string, proto.DockerRelease) {
		t.Helper()
		rc, res, _ := runAgentJSON(t, f, "prepare", &proto.Request{
			Root: f.root, Project: "shop", Target: "prod", Apps: []proto.AppSpec{spec}, DockerLayers: true,
		})
		if rc != proto.CodeOK {
			t.Fatalf("prepare failed: %s", res.Msg)
		}
		var prep proto.Prepared
		_ = json.Unmarshal(res.Data, &prep)
		_ = os.MkdirAll(filepath.Join(prep.Stage, "docker-layers"), 0o755)
		_ = os.WriteFile(filepath.Join(prep.Stage, "api.config.json"), cfgBytes, 0o644)
		if writeStaged != nil {
			writeStaged(prep.Stage)
		}
		plan := proto.DockerPlan{
			ImageID: imgID, Arch: "amd64", ConfigFile: "api.config.json",
			ConfigSHA256: hex.EncodeToString(cfgSum[:]), ConfigSize: int64(len(cfgBytes)),
			Layers: layers,
		}
		pb, _ := json.Marshal(plan)
		planPath := filepath.Join(prep.Stage, "api.docker-plan.json")
		_ = os.WriteFile(planPath, pb, 0o644)
		planSHA, _, _ := zipx.FileSHA256(planPath)
		return prep.Stage, proto.DockerRelease{
			ImageID: imgID, SourceImage: "myapp:v1", Transfer: proto.DockerTransferSave, Arch: "amd64",
			Plan: "api.docker-plan.json", PlanSHA256: planSHA, Layers: len(layers),
		}
	}

	ag := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}}
	if err := os.MkdirAll(ag.meta(), 0o755); err != nil {
		t.Fatal(err)
	}
	cacheDir, err := ag.ensureDockerLayerCache()
	if err != nil {
		t.Fatal(err)
	}

	// 1. 截断在第 10 字节 gzip 头之后的损坏缓存层（前 10 字节合法！）：复用校验必须检出并自动删除坏层
	truncatedAfterHeader := append([]byte(nil), l1Gz[:len(l1Gz)-6]...)
	if len(truncatedAfterHeader) <= 12 {
		t.Fatal("test layer unexpectedly tiny")
	}
	if err := os.WriteFile(filepath.Join(cacheDir, l1Diff+".tar.gz"), truncatedAfterHeader, 0o644); err != nil {
		t.Fatal(err)
	}
	stage1, dr1 := prepareStage(t, []proto.DockerPlanLayer{{DiffID: l1Diff, Reused: true}}, nil)
	if err := ag.verifyDockerStage(stage1, []proto.AppSpec{spec}, map[string]proto.ReleaseSpec{"api": {App: "api", ID: id1, Docker: &dr1}}); err == nil {
		t.Fatal("截断在 gzip 10 字节头之后的复用缓存层必须校验失败")
	}
	if _, err := os.Stat(filepath.Join(cacheDir, l1Diff+".tar.gz")); !os.IsNotExist(err) {
		t.Fatal("校验失败的损坏缓存层必须被自动清理")
	}

	// 2. 上传层 gzip 合法但解压后内容与 diffID 不匹配：必须拒绝
	wrongGz, _, wrongBlobSHA := makeTestGzipLayer(t, "different-content")
	stage2, dr2 := prepareStage(t, []proto.DockerPlanLayer{{DiffID: l1Diff, BlobSHA256: wrongBlobSHA, Size: int64(len(wrongGz)), Reused: false}}, func(stage string) {
		_ = os.WriteFile(filepath.Join(stage, "docker-layers", l1Diff+".tar.gz"), wrongGz, 0o644)
	})
	if err := ag.verifyDockerStage(stage2, []proto.AppSpec{spec}, map[string]proto.ReleaseSpec{"api": {App: "api", ID: id1, Docker: &dr2}}); err == nil || !strings.Contains(err.Error(), "diffID") {
		t.Fatalf("解压内容与 diffID 不匹配的上传层应被拒绝，实际 err=%v", err)
	}

	// 3. !layer.Reused 但 stagedPath 缺失时不得静默跳过，必须报错（即使缓存中已有旧文件）
	_ = os.WriteFile(filepath.Join(cacheDir, l1Diff+".tar.gz"), l1Gz, 0o644)
	stage3, dr3 := prepareStage(t, []proto.DockerPlanLayer{{DiffID: l1Diff, BlobSHA256: l1BlobSHA, Size: int64(len(l1Gz)), Reused: false}}, nil)
	if err := ag.verifyDockerStage(stage3, []proto.AppSpec{spec}, map[string]proto.ReleaseSpec{"api": {App: "api", ID: id1, Docker: &dr3}}); err == nil {
		t.Fatal("!layer.Reused 且缺失上传文件时必须报错，不得静默回退缓存")
	}

	// 4. 同一计划包含重复 diffID（两层均为 !Reused）：首次转正后移除 stage 文件，第二层复用已转正结果应顺利通过
	_ = os.Remove(filepath.Join(cacheDir, l1Diff+".tar.gz"))
	stage4, dr4 := prepareStage(t, []proto.DockerPlanLayer{
		{DiffID: l1Diff, BlobSHA256: l1BlobSHA, Size: int64(len(l1Gz)), Reused: false},
		{DiffID: l1Diff, BlobSHA256: l1BlobSHA, Size: int64(len(l1Gz)), Reused: false},
	}, func(stage string) {
		_ = os.WriteFile(filepath.Join(stage, "docker-layers", l1Diff+".tar.gz"), l1Gz, 0o644)
	})
	if err := ag.verifyDockerStage(stage4, []proto.AppSpec{spec}, map[string]proto.ReleaseSpec{"api": {App: "api", ID: id1, Docker: &dr4}}); err != nil {
		t.Fatalf("同一镜像重复 diffID 层转正应成功，实际 err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stage4, "docker-layers", l1Diff+".tar.gz")); !os.IsNotExist(err) {
		t.Fatal("转正完成后应清理 stage 中的上传层文件")
	}

	// 5. loadDockerImageStream 在 docker load 失败时自动复检并清理损坏的缓存层
	l2Gz, l2Diff, _ := makeTestGzipLayer(t, "good-second-layer")
	_ = os.WriteFile(filepath.Join(cacheDir, l1Diff+".tar.gz"), truncatedAfterHeader, 0o644)
	_ = os.WriteFile(filepath.Join(cacheDir, l2Diff+".tar.gz"), l2Gz, 0o644)
	stage5, dr5 := prepareStage(t, []proto.DockerPlanLayer{
		{DiffID: l1Diff, Reused: true},
		{DiffID: l2Diff, Reused: true},
	}, nil)
	inspectImg := "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' " + shellQuote(imgID) + " 2>&1"
	f.shellFail[inspectImg] = true
	f.pipeFail = map[string]string{"docker load": "unexpected EOF"}
	if _, _, err := ag.loadDockerImageStream("api", stage5, &dr5, "ferry/shop/api:v1"); err == nil || !strings.Contains(err.Error(), "已自动清理") {
		t.Fatalf("docker load 失败应报错并提示已自动清理损坏缓存层，实际 err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, l1Diff+".tar.gz")); !os.IsNotExist(err) {
		t.Fatal("docker load 失败后损坏层 l1 应已被自动剔除")
	}
	if _, err := os.Stat(filepath.Join(cacheDir, l2Diff+".tar.gz")); err != nil {
		t.Fatalf("健康的缓存层 l2 不应被误删：%v", err)
	}

	// 6. moveFile 拒绝移动目录等非普通文件
	subDir := filepath.Join(t.TempDir(), "not-a-file")
	_ = os.MkdirAll(subDir, 0o755)
	if err := moveFile(subDir, filepath.Join(t.TempDir(), "dst")); err == nil {
		t.Fatal("moveFile must reject non-regular directory")
	}
}

// B108: compose.pull: never 运行 docker compose config --images 时必须隔离 stderr，
// 防止 WARN[0000] 等警告混入镜像列表，同时失败时仍能获取完整错误诊断。
func TestB108ComposePullNeverIsolatesStderr(t *testing.T) {
	f := newFake(t)
	stage := t.TempDir()
	tmp := t.TempDir()
	metaDir := t.TempDir()
	bundleName, bundleSHA, bundleSz := makeComposeBundle(t, stage, "stack.compose.tar.gz", map[string]string{
		"compose.yaml": "version: '3.8'\nservices:\n  web:\n    image: nginx:1.27\n",
	})
	spec := &proto.AppSpec{
		Name: "stack", Type: proto.TypeCompose, Unit: "shop-stack.service",
		Compose: &proto.ComposeSpec{
			Project:     "shop-stack",
			Files:       []string{"compose.yaml"},
			Pull:        proto.DockerPullNever,
			AllServices: []string{"web"},
		},
	}
	rel := proto.ReleaseSpec{
		App: "stack", ID: id1,
		Compose: &proto.ComposeRelease{Bundle: bundleName, BundleSHA256: bundleSHA, BundleSize: bundleSz},
	}
	baseCmd := buildComposeCommand(spec.Compose, tmp)
	cleanCmd := baseCmd + " config --images 2>/dev/null"
	mergedCmd := baseCmd + " config --images 2>&1"
	inspectNginx := "docker image inspect --format '{{.Id}}\t{{.Size}}\t{{.Architecture}}\t{{.Os}}' 'nginx:1.27' 2>&1"

	// 模拟 2>&1 含 WARN 警告、2>/dev/null 仅返回干净镜像列表
	f.shellOut = map[string]string{
		mergedCmd:    "WARN[0000] /tmp/compose.yaml: the attribute `version` is obsolete\nnginx:1.27\n",
		cleanCmd:     "nginx:1.27\n",
		inspectNginx: "sha256:aaa\t1024\tamd64\tlinux\n",
	}
	ag := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, Project: "shop", Target: "prod"}}
	if _, err := ag.placeComposeRelease(spec, rel, stage, tmp, metaDir); err != nil {
		t.Fatalf("compose.pull: never 隔离 stderr 后应部署成功，实际 err=%v", err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "WARN[0000]") {
			t.Fatalf("绝不能将 stderr 警告当作镜像名传给 docker inspect：%s", c)
		}
	}

	// 命令失败时应补充读取 2>&1 诊断错误
	tmp2 := t.TempDir()
	metaDir2 := t.TempDir()
	baseCmd2 := buildComposeCommand(spec.Compose, tmp2)
	f.shellFail[baseCmd2+" config --images 2>/dev/null"] = true
	f.shellOut[baseCmd2+" config --images 2>&1"] = "yaml: line 2: mapping values are not allowed in this context\n"
	if _, err := ag.placeComposeRelease(spec, rel, stage, tmp2, metaDir2); err == nil || !strings.Contains(err.Error(), "mapping values are not allowed") {
		t.Fatalf("config --images 失败时应透出 stderr 诊断文本，实际 err=%v", err)
	}
}

// B109: .ferry-compose.env 必须双引号转义并校验键名、保留内置变量与换行/控制字符。
func TestB109ComposeInterpolationEnvQuotingAndValidation(t *testing.T) {
	builtins := map[string]string{
		"data":           "/opt/shop/apps/stack/data",
		"running":        "/opt/shop/apps/stack/running",
		"FERRY_DATA_DIR": "/opt/shop/apps/stack/data",
	}
	env := map[string]string{
		"MSG":      "hello #world",
		"RAW":      "  padded  ",
		"JSON_CFG": `"unclosed`,
		"DOLLAR":   "a$b${c}",
		"BS":       `a\b`,
	}
	out, err := composeInterpolationEnvContent(builtins, env)
	if err != nil {
		t.Fatalf("valid env should succeed: %v", err)
	}
	text := string(out)
	for _, want := range []string{
		`MSG="hello #world"` + "\n",
		`RAW="  padded  "` + "\n",
		`JSON_CFG="\"unclosed"` + "\n",
		`DOLLAR="a\$b\${c}"` + "\n",
		`BS="a\\b"` + "\n",
		`data="/opt/shop/apps/stack/data"` + "\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf(".ferry-compose.env 缺少 %q：\n%s", want, text)
		}
	}

	// 拒绝换行注入、空字符、非法键名与保留内置键（composeInterpolationEnvContent 与 validateApp 双重拦截）
	badCases := []map[string]string{
		{"MULTI": "a\nrunning=/tmp/evil"},
		{"CR": "a\rb"},
		{"NUL": "a\x00b"},
		{"BAD KEY": "1"},
		{"1NUM": "1"},
		{"data": "/tmp/evil"},
		{"shared": "/tmp/evil"},
		{"running": "/tmp/evil"},
		{"FERRY_DATA_DIR": "/tmp/evil"},
		{"FERRY_CUSTOM": "1"},
	}
	for _, bad := range badCases {
		if _, err := composeInterpolationEnvContent(builtins, bad); err == nil {
			t.Errorf("composeInterpolationEnvContent must reject %+v", bad)
		}
		spec := proto.AppSpec{
			Name: "stack", Type: proto.TypeCompose, Unit: "shop-stack.service", UnitText: ManagedMarker + "\n",
			Compose: &proto.ComposeSpec{Project: "shop-stack", Files: []string{"compose.yaml"}, Env: bad},
		}
		if err := validateApp(&spec); err == nil {
			t.Errorf("validateApp must reject %+v", bad)
		}
	}
}

// B110: selfCopy 必须使用独占随机临时文件与原子改名，不写固定 <dst>.tmp，多项目并发同步无竞态无残留。
func TestB110SelfCopyUniqueTempAtomicAndConcurrent(t *testing.T) {
	dir := t.TempDir()
	f := newFake(t)
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root, FerryDir: dir}}

	// 预置旧内容以强制触发复制替换
	dst := filepath.Join(dir, "ferry-backup")
	if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 并发执行（Linux/Unix 下多项目同时 selfCopy；Windows 上 rename 覆盖被打开句柄可能受文件共享语义限制，故测顺序+独立目标并发）
	workers := 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := "ferry-backup"
			if runtime.GOOS == "windows" {
				name = fmt.Sprintf("ferry-backup-%d", i)
			}
			got, err := a.selfCopy(name)
			if err != nil {
				errs <- err
				return
			}
			exe, _ := os.Executable()
			if !sameContent(exe, got) {
				errs <- fmt.Errorf("copied binary mismatch for %s", got)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 确认没有任何固定 .tmp 或残留随机 .tmp-* 文件
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("selfCopy 不应残留临时文件：%s", e.Name())
		}
	}

	// 源不存在时失败且不残留临时文件
	errDir := t.TempDir()
	if err := copyFileAtomic(filepath.Join(errDir, "missing"), filepath.Join(errDir, "out"), 0o755); err == nil {
		t.Fatal("copyFileAtomic should fail on missing src")
	}
	if left, _ := os.ReadDir(errDir); len(left) != 0 {
		t.Fatalf("failed copyFileAtomic left files behind: %v", left)
	}
}

type failingLchownSys struct {
	*fakeSys
	chownErr error
	chowned  []string
}

func (s *failingLchownSys) Lchown(p string, uid, gid int) error {
	s.chowned = append(s.chowned, fmt.Sprintf("%d:%d:%s", uid, gid, filepath.Base(p)))
	if s.chownErr != nil {
		return s.chownErr
	}
	return nil
}

type captureShellSys struct {
	*fakeSys
	seenCmd string
	out     string
	err     error
}

func (s *captureShellSys) Shell(cmd string, _ time.Duration) (string, error) {
	s.seenCmd = cmd
	return s.out, s.err
}

// B111: restoreSQLite 缺失重建继承父目录属主、不吞 Chown/Chmod 错误、拒非普通文件，checkSQLiteQuickCheck 用 immutable URI 且清理 WAL/SHM。
func TestB111RestoreSQLiteOwnerErrorsAndImmutableQuickCheck(t *testing.T) {
	// 生成合法 SQLite 数据库字节
	srcPath := filepath.Join(t.TempDir(), "src.db")
	db, err := sql.Open("sqlite3", srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t VALUES(1, 'ok')"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	validBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 原 .db 缺失重建时继承父目录属主并调用 Lchown
	parentDir := t.TempDir()
	dst := filepath.Join(parentDir, "app.db")
	f := newFake(t)
	f.owners = map[string]Ownership{parentDir: {UID: 1001, GID: 1002, User: "app", Group: "app"}}
	sys := &failingLchownSys{fakeSys: f}
	a := &Agent{Sys: sys, Out: io.Discard, req: &proto.Request{Root: f.root}}
	if err := a.restoreSQLite(bytes.NewReader(validBytes), proto.BackupItem{SQLitePath: dst}); err != nil {
		t.Fatalf("restoreSQLite rebuild failed: %v", err)
	}
	if len(sys.chowned) != 1 || !strings.HasPrefix(sys.chowned[0], "1001:1002:.ferry-sqlite-restore-") {
		t.Fatalf("重建缺失 SQLite 时应继承父目录属主 1001:1002，实际 %v", sys.chowned)
	}

	// 2. Lchown 失败绝不能被吞掉，且不残留临时文件
	sysFail := &failingLchownSys{fakeSys: f, chownErr: errors.New("eperm")}
	aFail := &Agent{Sys: sysFail, Out: io.Discard, req: &proto.Request{Root: f.root}}
	dst2 := filepath.Join(parentDir, "app2.db")
	if err := aFail.restoreSQLite(bytes.NewReader(validBytes), proto.BackupItem{SQLitePath: dst2}); err == nil || !strings.Contains(err.Error(), "属主失败") {
		t.Fatalf("Lchown 错误必须暴露返回，实际 err=%v", err)
	}
	if exists(dst2) {
		t.Fatal("Lchown 失败时不应落位目标文件")
	}

	// 3. 目标是目录（非普通文件）必须拒绝
	dirTarget := filepath.Join(t.TempDir(), "not-a-db")
	_ = os.MkdirAll(dirTarget, 0o755)
	if err := a.restoreSQLite(bytes.NewReader(validBytes), proto.BackupItem{SQLitePath: dirTarget}); err == nil || !strings.Contains(err.Error(), "拒绝覆盖") {
		t.Fatalf("非普通文件目标必须拒绝，实际 err=%v", err)
	}

	// 4. checkSQLiteQuickCheck 必须使用 immutable=1 URI 与 PRAGMA trusted_schema=OFF 并清理伴随文件
	checkDir := t.TempDir()
	dbCheck := filepath.Join(checkDir, "db #1.sqlite")
	_ = os.WriteFile(dbCheck, validBytes, 0o600)
	_ = os.WriteFile(dbCheck+"-wal", []byte("stale-wal"), 0o600)
	_ = os.WriteFile(dbCheck+"-shm", []byte("stale-shm"), 0o600)
	fCLI := &captureShellSys{fakeSys: newFake(t), out: "ok\n"}
	aCLI := &Agent{Sys: fCLI, Out: io.Discard, req: &proto.Request{Root: fCLI.root}}
	if err := aCLI.checkSQLiteQuickCheck("sqlite3", dbCheck); err != nil {
		t.Fatalf("checkSQLiteQuickCheck failed: %v", err)
	}
	seenCmd := fCLI.seenCmd
	for _, want := range []string{"file:", "?mode=ro&immutable=1", "db%20%231.sqlite", "PRAGMA trusted_schema=OFF; PRAGMA quick_check;"} {
		if !strings.Contains(seenCmd, want) {
			t.Errorf("checkSQLiteQuickCheck 命令缺少 %q：%s", want, seenCmd)
		}
	}
	if exists(dbCheck+"-wal") || exists(dbCheck+"-shm") {
		t.Fatal("checkSQLiteQuickCheck 结束后必须清理临时伴随 -wal/-shm 文件")
	}
}

// B112: MongoDB 备份/恢复绝不能在 CLI argv 中传递 --password 或 --uri，必须使用 0600 临时 --config YAML 文件并清理。
func TestB112MongoDBCredentialsViaConfigFileNotArgv(t *testing.T) {
	cases := []struct {
		name      string
		item      proto.BackupItem
		env       []string
		restore   bool
		wantCfg   bool
		wantKey   string
		wantNoArg []string
	}{
		{
			name:      "host password dump",
			item:      proto.BackupItem{Kind: "mongodb", Database: "app", Host: "127.0.0.1", Port: 27017, User: "admin", AuthSource: "admin"},
			env:       []string{"MONGO_PASSWORD=s3cr3t"},
			restore:   false,
			wantCfg:   true,
			wantKey:   "password: '",
			wantNoArg: []string{"--password", "s3cr3t"},
		},
		{
			name:      "host uri restore",
			item:      proto.BackupItem{Kind: "mongodb", Database: "app"},
			env:       []string{"MONGO_URI=mongodb://admin:s3cr3t@127.0.0.1:27017"},
			restore:   true,
			wantCfg:   true,
			wantKey:   "uri: '",
			wantNoArg: []string{"--uri", "s3cr3t"},
		},
		{
			name:      "container password dump",
			item:      proto.BackupItem{Kind: "mongodb", Database: "app", Container: "mg1", User: "root"},
			env:       []string{"MONGO_PASSWORD=pw"},
			restore:   false,
			wantCfg:   true,
			wantKey:   "password: '",
			wantNoArg: []string{"--password", "exec umask"},
		},
		{
			name:      "container implicit initdb password dump",
			item:      proto.BackupItem{Kind: "mongodb", Database: "app", Container: "mg1", User: "root"},
			env:       nil,
			restore:   false,
			wantCfg:   true,
			wantKey:   "password: '",
			wantNoArg: []string{"--password", "exec umask"},
		},
		{
			name:      "container uri restore",
			item:      proto.BackupItem{Kind: "mongodb", Database: "app", Container: "mg1"},
			env:       []string{"MONGO_URI=mongodb://u:p@127.0.0.1:27017"},
			restore:   true,
			wantCfg:   true,
			wantKey:   "uri: '",
			wantNoArg: []string{"--uri", "exec umask"},
		},
		{
			name:      "host unauthenticated",
			item:      proto.BackupItem{Kind: "mongodb", Database: "app", Host: "127.0.0.1", Port: 27017},
			env:       nil,
			restore:   false,
			wantCfg:   false,
			wantNoArg: []string{"--password", "--uri", "--config"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := dumpCommand(tc.item, tc.env, tc.restore)
			for _, forbid := range tc.wantNoArg {
				if strings.Contains(cmd, forbid) {
					t.Errorf("cmd must NOT contain %q: %s", forbid, cmd)
				}
			}
			if tc.wantCfg {
				for _, want := range []string{"umask 077", "mktemp", "trap ", "--config", tc.wantKey} {
					if !strings.Contains(cmd, want) {
						t.Errorf("cmd missing %q: %s", want, cmd)
					}
				}
			}
		})
	}
}

// B113: runBackup 在 os.Link 发布失败且目标不存在时，必须回滚 pending-uploads.json 登记，防止产生永久幽灵缺失告警。
func TestB113RunBackupLinkFailureRollsBackPendingUpload(t *testing.T) {
	f, a := backupAgent(t)
	data := t.TempDir()
	_ = os.WriteFile(filepath.Join(data, "a.txt"), []byte("payload"), 0o644)
	it := proto.BackupItem{
		Name: "files", Kind: "paths", Paths: []string{data}, Keep: 3,
		Upload: &proto.BackupUpload{Endpoint: "https://s3.example.com", Bucket: "bkt", Prefix: "ferry/p/t/", Encrypt: false, Keep: 2},
	}
	saveJSON0600(backupConfigPath(f.root), backupConfig{On: true, Project: "p", Target: "t", Items: []proto.BackupItem{it}})

	origLink := linkBackupFile
	linkBackupFile = func(oldname, newname string) error {
		return errors.New("operation not supported")
	}
	defer func() { linkBackupFile = origLink }()

	r := a.runBackup(f.root, it, "定时", "", "")
	if r.OK {
		t.Fatalf("os.Link 失败时 runBackup 必须返回失败：%+v", r)
	}
	list, err := loadPendingUploads(f.root)
	if err != nil {
		t.Fatalf("loadPendingUploads failed: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("os.Link 失败后必须回滚 pending-uploads.json，实际残留：%+v", list)
	}
	probs := backupProblems(f.root, "p", "t")
	for _, p := range probs {
		if strings.Contains(p.Text, "本地缺失") {
			t.Fatalf("回滚后不应出现幽灵本地缺失告警：%+v", probs)
		}
	}
	// 确认无残留 .part 文件
	if ents, _ := os.ReadDir(backupItemDir(f.root, "files")); len(ents) != 0 {
		t.Fatalf("失败后不应残留临时文件：%v", ents)
	}
}

// B114: 容器版 Redis 恢复必须先写入容器同目录随机临时文件并 sync + mv -f 原子替换，绝不可 cat > dump.rdb 原地截断。
func TestB114RedisContainerRestoreAtomicTempAndMv(t *testing.T) {
	it := proto.BackupItem{Name: "cache", Kind: "redis", Container: "rd1", DataDir: "/data"}
	cmd := dumpCommand(it, nil, true)
	for _, forbid := range []string{"cat > '/data/dump.rdb'", "exec set -e"} {
		if strings.Contains(cmd, forbid) {
			t.Fatalf("容器 Redis 恢复不应包含非原子写法 %q：%s", forbid, cmd)
		}
	}
	rawScript := redisContainerRestoreScript("/data")
	for _, want := range []string{
		`[ -L "$_dst" ]`,
		`mktemp "$_dir/.ferry-dump.rdb.XXXXXX"`,
		`trap 'rm -f "$_tmp"' EXIT HUP INT TERM`,
		`cat > "$_tmp"`,
		`sync`,
		`mv -f "$_tmp" "$_dst"`,
	} {
		if !strings.Contains(rawScript, want) {
			t.Errorf("redisContainerRestoreScript 缺少 %q：%s", want, rawScript)
		}
	}
	if !strings.HasPrefix(cmd, "docker exec -i 'rd1' sh -c ") {
		t.Errorf("容器 Redis 恢复命令前缀异常：%s", cmd)
	}
}

// B115: S3 Prefix 含 //、/./ 或前导 / 时上传、列举与远端轮换必须保持一致，且拒绝 .. 与控制字符。
func TestB115S3PrefixNormalizationAndListingPrune(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "",
		"/":                "",
		".":                "",
		"///./":            "",
		"ferry/shop/prod/": "ferry/shop/prod/",
		"ferry//prod/":     "ferry/prod/",
		"ferry/./prod/":    "ferry/prod/",
		"/ferry//./prod":   "ferry/prod/",
		"  /a//b/./c  ":    "a/b/c/",
	} {
		if got := normalizeS3Prefix(in); got != want {
			t.Errorf("normalizeS3Prefix(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"ferry/../evil/", "../a", "a/b\nc/", "a\x00b"} {
		if err := validateS3Prefix(bad); err == nil {
			t.Errorf("validateS3Prefix(%q) must return error", bad)
		}
	}

	// 端到端测试：使用含 //、/./ 和前导 / 的 dirty prefix 上传 3 份（Keep=2），验证列举不为空、轮换正常、嵌套目录不误匹配
	f := newFake(t)
	f.now = time.Date(2026, 12, 1, 3, 0, 0, 0, time.Local)
	s3 := &memS3{objs: map[string][]byte{
		"ferry/prod/files/nested/files-20261201-030000.tar.gz": []byte("nested-should-be-ignored"),
	}}
	srv := httptest.NewServer(s3)
	defer srv.Close()

	data := t.TempDir()
	_ = os.WriteFile(filepath.Join(data, "a.txt"), []byte("hello"), 0o644)
	env := filepath.Join(t.TempDir(), "s3.env")
	_ = os.WriteFile(env, []byte("S3_ACCESS_KEY_ID=AKID\nS3_SECRET_ACCESS_KEY=secret\n"), 0o600)
	it := proto.BackupItem{
		Name: "files", Kind: "paths", Paths: []string{data}, EnvFiles: []string{env}, Keep: 5,
		Upload: &proto.BackupUpload{Endpoint: srv.URL, Bucket: "bkt", Prefix: "/ferry//./prod/", Encrypt: false, Keep: 2},
	}
	a := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}

	var last proto.BackupRun
	for i := 0; i < 3; i++ {
		f.now = f.now.Add(time.Second)
		last = a.runBackup(f.root, it, "手动", "", "")
		if !last.OK || last.UploadError != "" {
			t.Fatalf("upload %d failed: %+v", i, last)
		}
		if !strings.HasPrefix(last.Uploaded, "s3://bkt/ferry/prod/files/") {
			t.Fatalf("expected normalized S3 key, got %s", last.Uploaded)
		}
	}
	// 2 份轮换留存 + 1 份未受影响的嵌套对象 = 3
	if len(s3.objs) != 3 {
		t.Fatalf("remote prune failed with dirty prefix: %v", keysOf(s3.objs))
	}
	files, err := a.remoteFiles(f.root, it)
	if err != nil || len(files) != 2 || files[0].Name != last.File {
		t.Fatalf("remoteFiles failed with dirty prefix: files=%+v err=%v", files, err)
	}
}

// B117: Compose 子服务镜像计划 r.Compose.Services[*].Plan 必须经过 reSafe 校验，杜绝 stage 目录穿越。
func TestB117ComposeServicePlanTraversalBlocked(t *testing.T) {
	f := newFake(t)
	rc, prepRes, _ := runAgentJSON(t, f, "prepare", &proto.Request{Root: f.root, Project: "shop", Target: "prod"})
	if rc != proto.CodeOK {
		t.Fatal(prepRes.Msg)
	}
	var prep proto.Prepared
	_ = json.Unmarshal(prepRes.Data, &prep)

	bundleName, bundleSHA, bundleSz := makeComposeBundle(t, prep.Stage, "stack.compose.tar.gz", map[string]string{
		"compose.yaml": "services:\n  api:\n    image: alpine\n",
	})
	spec := proto.AppSpec{
		Name: "stack", Type: proto.TypeCompose, Unit: "shop-stack.service", UnitText: ManagedMarker + "\n",
		Compose: &proto.ComposeSpec{Project: "shop-stack", Files: []string{"compose.yaml"}, Transfer: proto.DockerTransferSave},
	}
	badPlan := "../../../../../../etc/shadow"
	validHex := strings.Repeat("a", 64)
	rc, res, _ := runAgentJSON(t, f, "deploy", &proto.Request{
		Root: f.root, Project: "shop", Target: "prod", Stage: prep.Stage,
		Apps: []proto.AppSpec{spec},
		Releases: []proto.ReleaseSpec{{
			App: "stack", ID: id1,
			Compose: &proto.ComposeRelease{
				Bundle: bundleName, BundleSHA256: bundleSHA, BundleSize: bundleSz,
				Services: map[string]proto.DockerRelease{
					"api": {
						Transfer:   proto.DockerTransferSave,
						Plan:       badPlan,
						PlanSHA256: validHex,
					},
				},
			},
		}},
	})
	if rc != proto.CodeBadInput || !strings.Contains(res.Msg, "镜像计划信息无效") {
		t.Fatalf("deploy must reject traversal in r.Compose.Services[api].Plan with CodeBadInput, got rc=%d msg=%s", rc, res.Msg)
	}

	// 纵深防御：直接调用 verifyDockerRelease / loadDockerImageStream / verifyComposeStage 也必须拒绝穿越
	ag := &Agent{Sys: f, Out: io.Discard, req: &proto.Request{Root: f.root}}
	stage := t.TempDir()
	badDR := &proto.DockerRelease{Transfer: proto.DockerTransferSave, Plan: "../outside.json", PlanSHA256: validHex}
	if err := ag.verifyDockerRelease("stack/api", stage, badDR, map[string]bool{}, map[string]bool{}); err == nil {
		t.Fatal("verifyDockerRelease must reject traversal Plan")
	}
	if _, _, err := ag.loadDockerImageStream("stack/api", stage, badDR, "tag"); err == nil {
		t.Fatal("loadDockerImageStream must reject traversal Plan")
	}
	if err := ag.verifyComposeStage(stage, []proto.AppSpec{spec}, map[string]proto.ReleaseSpec{
		"stack": {App: "stack", ID: id1, Compose: &proto.ComposeRelease{Bundle: "../evil.tar.gz", BundleSHA256: validHex}},
	}); err == nil {
		t.Fatal("verifyComposeStage must reject traversal Bundle")
	}
}

// B118: backupFileSortKey 解析旧格式时间戳必须从右向左扫描并校验边界，避免备份项名含日期片段干扰轮换排序。
func TestB118BackupFileSortKeyRightToLeftLegacyTimestamp(t *testing.T) {
	item := "db-20240101-000000"
	newerLegacy := item + "-20261227-030000.sql.gz"
	newerLegacyPre := item + "-20261227-030000-pre-restore.sql.gz"
	olderNewFmtTime := time.Date(2026, 12, 20, 3, 0, 0, 0, time.Local)
	olderNewFmt := fmt.Sprintf("%s-20261220-030000_%019dabcd1234ef567890.sql.gz", item, olderNewFmtTime.UnixNano())

	wantLegacy := time.Date(2026, 12, 27, 3, 0, 0, 0, time.Local).UnixNano()
	if got := backupFileSortKey(newerLegacy, time.Time{}); got != wantLegacy {
		t.Fatalf("backupFileSortKey(%q) = %d, want %d (2026-12-27)", newerLegacy, got, wantLegacy)
	}
	if got := backupFileSortKey(newerLegacyPre, time.Time{}); got != wantLegacy {
		t.Fatalf("backupFileSortKey(%q) = %d, want %d (2026-12-27)", newerLegacyPre, got, wantLegacy)
	}
	kLegacy := backupFileSortKey(newerLegacy, time.Now())
	kOlderNew := backupFileSortKey(olderNewFmt, olderNewFmtTime)
	if kLegacy <= kOlderNew {
		t.Fatalf("较新的旧格式备份（2026-12-27）排序键必须大于较早的新格式备份（2026-12-20）：legacy=%d new=%d", kLegacy, kOlderNew)
	}

	// 端到端验证 pruneBackups(keep=1)：应保留 2026-12-27 的旧格式文件并删除 2026-12-20 的较早文件
	f := newFake(t)
	dir := backupItemDir(f.root, item)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, newerLegacy), []byte("newer"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, olderNewFmt), []byte("older"), 0o600)
	if err := pruneBackups(f.root, item, 1, "", ""); err != nil {
		t.Fatalf("pruneBackups failed: %v", err)
	}
	if !exists(filepath.Join(dir, newerLegacy)) {
		t.Fatal("轮换应保留较新的旧格式备份 20261227")
	}
	if exists(filepath.Join(dir, olderNewFmt)) {
		t.Fatal("轮换应删除较早的 20261220 备份")
	}
}

// 辅助确认：gzip 包引用保持整洁（供后续测试复用）
var _ = gzip.BestSpeed
