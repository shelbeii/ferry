package engine

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/gitinfo"
	"github.com/captain/ferry/internal/notify"
	"github.com/captain/ferry/internal/proto"
	"github.com/captain/ferry/internal/settings"
)

func TestBuildDeployNotifyJobsMergesPerChannel(t *testing.T) {
	f := &config.File{
		Project: "gztunnel",
		Targets: map[string]*config.Target{
			"test-1": {Name: "test-1", Host: "10.0.0.1", Production: false},
			"prod-1": {Name: "prod-1", Host: "10.0.0.2", Production: true},
			"prod-2": {Name: "prod-2", Host: "10.0.0.3", Production: true},
			"prod-3": {Name: "prod-3", Host: "10.0.0.4", Production: true},
		},
	}
	e := &Engine{File: f, Rep: &logRep{}, Settings: settings.Settings{Team: settings.Team{Name: "alice"}}}
	git := gitinfo.Info{Commit: "abcdef123456", Branch: "main"}

	channels := []notify.Target{
		{Channel: settings.NotifyChannel{ID: "all", Name: "全员钉钉", Kind: "dingtalk"}, URL: "https://example.invalid/all"},
		{Channel: settings.NotifyChannel{ID: "prod-fail", Name: "生产告警", Kind: "dingtalk", ProductionOnly: true, On: []string{"failure"}}, URL: "https://example.invalid/prod"},
		{Channel: settings.NotifyChannel{ID: "only-test", Name: "测试群", Kind: "dingtalk", Scope: []string{"gztunnel/test-1"}}, URL: "https://example.invalid/test"},
	}

	// 场景 1：4 台全部部署成功
	allOKReports := []*DeployReport{
		{Target: "test-1", Release: "r1", Git: git, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}, Elapsed: 10 * time.Second},
		{Target: "prod-1", Release: "r1", Git: git, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}, Elapsed: 12 * time.Second},
		{Target: "prod-2", Release: "r1", Git: git, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}, Elapsed: 14 * time.Second},
		{Target: "prod-3", Release: "r1", Git: git, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}, Elapsed: 15 * time.Second},
	}
	jobs := e.buildDeployNotifyJobs([]string{"test-1", "prod-1", "prod-2", "prod-3"}, allOKReports, 20*time.Second, nil, channels)
	if len(jobs) != 2 {
		t.Fatalf("应仅命中 2 个渠道（all + only-test，生产告警不发），实际 %d 条", len(jobs))
	}
	if jobs[0].target.Channel.ID != "all" || len(jobs[0].event.Targets) != 4 || !jobs[0].event.OK || !jobs[0].event.Production {
		t.Fatalf("all 渠道应合并为 1 条含 4 台的成功消息：%+v", jobs[0].event)
	}
	if jobs[1].target.Channel.ID != "only-test" || len(jobs[1].event.Targets) != 0 || jobs[1].event.Target != "test-1" {
		t.Fatalf("only-test 仅命中 1 台应保持单台格式：%+v", jobs[1].event)
	}

	// 场景 2：prod-2 失败导致 prod-3 未部署（stop），test-1 和 prod-1 成功
	partialReports := []*DeployReport{
		{Target: "test-1", Release: "r2", Git: git, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}, Elapsed: 8 * time.Second},
		{Target: "prod-1", Release: "r2", Git: git, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}, Elapsed: 9 * time.Second},
		{Target: "prod-2", Release: "r2", Git: git, Apps: []proto.AppOutcome{{App: "api", Result: "ROLLED_BACK", Msg: "启动超时"}}, Error: "api 没有就绪", Elapsed: 25 * time.Second},
	}
	jobs = e.buildDeployNotifyJobs([]string{"test-1", "prod-1", "prod-2", "prod-3"}, partialReports, 45*time.Second, errors.New("prod-2：api 没有就绪"), channels)
	if len(jobs) != 3 {
		t.Fatalf("应命中 3 个渠道且每渠道只发 1 条，实际 %d 条", len(jobs))
	}
	byID := map[string]notify.Event{}
	for _, j := range jobs {
		byID[j.target.Channel.ID] = j.event
	}
	if ev := byID["all"]; ev.OK || len(ev.Targets) != 4 || !ev.Targets[3].Skipped {
		t.Fatalf("all 渠道应含 4 台（含未部署的 prod-3）：%+v", ev)
	}
	if ev := byID["prod-fail"]; ev.OK || len(ev.Targets) != 3 || ev.Targets[0].Target != "prod-1" || !ev.Targets[2].Skipped {
		t.Fatalf("prod-fail 渠道应仅含 3 台生产服务器（不含 test-1）：%+v", ev)
	}
	if ev := byID["only-test"]; !ev.OK || ev.Target != "test-1" {
		t.Fatalf("only-test 关注的 test-1 本身成功，应标为 OK：%+v", ev)
	}
}

func TestDeployNotificationKeepsCommitMachineReadable(t *testing.T) {
	e := &Engine{File: &config.File{Project: "demo", Targets: map[string]*config.Target{
		"a": {Name: "a"}, "b": {Name: "b"},
	}}, Rep: &logRep{}}
	g := gitinfo.Info{Commit: "abcdef123456", Branch: "main", Dirty: true, Unverified: "附带文件"}
	channels := []notify.Target{{Channel: settings.NotifyChannel{ID: "all", Kind: "dingtalk"}}}
	a := &DeployReport{Target: "a", Git: g, Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}}
	b := &DeployReport{Target: "b", Git: g, Apps: a.Apps}
	event := func(reports ...*DeployReport) notify.Event {
		t.Helper()
		jobs := e.buildDeployNotifyJobs(nil, reports, time.Second, nil, channels)
		if len(jobs) != 1 {
			t.Fatalf("通知条数 %d", len(jobs))
		}
		return jobs[0].event
	}
	for _, ev := range []notify.Event{event(a), event(a, b)} {
		if ev.Commit != "abcdef12" || !ev.Dirty {
			t.Errorf("通知提交号 %q dirty=%v", ev.Commit, ev.Dirty)
		}
	}
	a.Git = gitinfo.Info{}
	a.AppGit = DeployGit{"api": g}
	if ev := event(a); len(ev.Apps) != 1 || ev.Apps[0].Commit != "abcdef12" || !ev.Apps[0].Dirty {
		t.Fatalf("应用提交号 %+v", ev.Apps)
	}
}

func TestNotifyDeploySendsSingleDingTalkRequestForMultiTargets(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		bodies = append(bodies, m)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer srv.Close()

	f := &config.File{
		Project: "gztunnel",
		Targets: map[string]*config.Target{
			"s1": {Name: "s1", Host: "41.68.17.217"},
			"s2": {Name: "s2", Host: "41.68.17.218"},
			"s3": {Name: "s3", Host: "41.68.171.201"},
		},
	}
	e := &Engine{
		File: f,
		Rep:  &logRep{},
		Getenv: func(k string) string {
			if k == "FERRY_NOTIFY" {
				return "dingtalk:" + srv.URL + "/robot/send?access_token=test"
			}
			return ""
		},
	}
	reports := []*DeployReport{
		{Target: "s1", Release: "r1", Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}},
		{Target: "s2", Release: "r1", Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}},
		{Target: "s3", Release: "r1", Apps: []proto.AppOutcome{{App: "api", Result: "OK"}}},
	}
	e.notifyDeploy([]string{"s1", "s2", "s3"}, reports, 18*time.Second, nil)

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("部署 3 台服务器应只发送 1 条钉钉消息，实际发送 %d 条", len(bodies))
	}
	md := bodies[0]["markdown"].(map[string]any)
	text := md["text"].(string)
	if !strings.Contains(text, "3 台服务器") || !strings.Contains(text, "s1、s2、s3") {
		t.Fatalf("汇总消息内容不完整：\n%s", text)
	}
}
