package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestApprovalDoesNotRunWhenPersistenceFails(t *testing.T) {
	conv := &Conversation{
		ID: "approval-test",
		Pending: &Pending{
			Calls:    []ToolCall{{ID: "one", Name: "test", Input: json.RawMessage("{}")}},
			Approval: Approval{ID: "pinned", State: "preview"},
			Scope:    "scope",
		},
	}
	ran := false
	loop := Loop{
		Scope:      "scope",
		ApprovalID: "pinned",
		Tools: []Tool{{Name: "test", Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
			ran = true
			return ApprovedState(ctx), nil
		}}},
		Emit: func(Event) {},
		Save: func() error { return errors.New("storage unavailable") },
	}
	if err := loop.Decide(context.Background(), conv, Approve); err == nil || !strings.Contains(err.Error(), "storage unavailable") {
		t.Fatalf("approve error = %v", err)
	}
	if ran {
		t.Fatal("tool ran before its approval was recorded")
	}
}

func TestActiveConversationRetainedDuringCleanup(t *testing.T) {
	dir := t.TempDir()
	conv := &Conversation{ID: "approval-test"}
	if err := conv.Save(dir); err != nil {
		t.Fatal(err)
	}
	release, err := LockConversation(dir, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if n := CleanAll(dir); n != 0 {
		t.Fatalf("removed %d conversations, want 0", n)
	}
	if loaded, err := Load(dir, conv.ID); err != nil || loaded.Updated.IsZero() {
		t.Fatalf("active conversation lost: %v", err)
	}
}

func TestAutomaticApprovalRecordsDecisionBeforeRunning(t *testing.T) {
	conv := &Conversation{ID: "automatic-test"}
	call := ToolCall{ID: "app", Name: "app_control", Input: json.RawMessage(`{"apps":["api"],"action":"start"}`)}
	var emitted Event
	var ran bool
	loop := Loop{
		AutoApprove: func(ToolCall, *Approval) bool { return true },
		Tools: []Tool{{Name: call.Name,
			Approve: func(context.Context, json.RawMessage) *Approval { return &Approval{State: "checked"} },
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				ran = true
				if ApprovedState(ctx) != "checked" {
					t.Error("automatic approval must pass the approved state to the tool")
				}
				return "started", nil
			},
		}},
		Emit: func(ev Event) {
			if ev.Type == "call" {
				emitted = ev
			}
		},
		Save: func() error {
			if d := conv.Decisions[call.ID]; !ran && (d.Decision != AutoApproved || len(conv.Executing) != 1) {
				t.Error("automatic approval must be recorded before execution")
			}
			return nil
		},
	}
	paused, err := loop.runCalls(context.Background(), conv, []ToolCall{call}, nil, "")
	if err != nil || paused || !ran || !emitted.AutoApproved || conv.Pending != nil || conv.Decisions[call.ID].Decision != AutoApproved {
		t.Fatalf("automatic approval did not execute and record: paused=%v ran=%v event=%+v error=%v", paused, ran, emitted, err)
	}
}

func TestApproveBatchSameTurnOnly(t *testing.T) {
	type dbIn struct {
		Conn   string `json:"conn"`
		SQL    string `json:"sql"`
		Danger string `json:"danger,omitempty"`
	}
	var ran []string
	tool := Tool{
		Name: "db_execute",
		Approve: func(_ context.Context, raw json.RawMessage) *Approval {
			var in dbIn
			_ = json.Unmarshal(raw, &in)
			return &Approval{
				Kind:     "db_execute",
				Title:    "改数据库 " + in.Conn,
				Once:     "修改数据库每次都要确认",
				Danger:   in.Danger,
				BatchKey: "db:" + in.SQL,
				State:    "state:" + in.Conn,
			}
		},
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in dbIn
			_ = json.Unmarshal(raw, &in)
			if ApprovedState(ctx) != "state:"+in.Conn {
				t.Errorf("call %s got wrong ApprovedState %q", in.Conn, ApprovedState(ctx))
			}
			ran = append(ran, in.Conn)
			return "ok:" + in.Conn, nil
		},
	}

	conv := &Conversation{ID: "batch-test"}
	calls := []ToolCall{
		{ID: "c1", Name: "db_execute", Input: json.RawMessage(`{"conn":"db1","sql":"UPDATE t SET v=1 WHERE id=1"}`)},
		{ID: "c2", Name: "db_execute", Input: json.RawMessage(`{"conn":"db2","sql":"UPDATE t SET v=1 WHERE id=1"}`)},
		{ID: "c3", Name: "db_execute", Input: json.RawMessage(`{"conn":"db3","sql":"UPDATE t SET v=2 WHERE id=1"}`)},
	}
	loop := Loop{Scope: "s1", Tools: []Tool{tool}, Emit: func(Event) {}}

	// 首轮暂停在 c1，并自动探测到本轮有 2 个相同 BatchKey 的调用
	paused, err := loop.runCalls(context.Background(), conv, calls, nil, "")
	if err != nil || !paused || conv.Pending == nil {
		t.Fatalf("expected pause on c1: paused=%v err=%v pending=%+v", paused, err, conv.Pending)
	}
	if conv.Pending.Approval.BatchCount != 2 || len(conv.Pending.Approval.BatchTargets) != 2 {
		t.Fatalf("expected BatchCount=2, got %+v", conv.Pending.Approval)
	}

	// 用户选择 ApproveBatch：执行 c1 与 c2，但停在 SQL 不同的 c3
	first := conv.Pending.Approval
	pendingCalls := conv.Pending.Calls
	conv.Pending = nil
	paused, err = loop.runCalls(context.Background(), conv, pendingCalls, &first, ApproveBatch)
	if err != nil || !paused || conv.Pending == nil {
		t.Fatalf("expected pause on c3: paused=%v err=%v pending=%+v", paused, err, conv.Pending)
	}
	if strings.Join(ran, ",") != "db1,db2" {
		t.Fatalf("expected db1,db2 to run, got %v", ran)
	}
	if conv.Pending.Calls[0].ID != "c3" || conv.Pending.Approval.BatchCount != 0 {
		t.Fatalf("expected pending c3 without batch, got %+v", conv.Pending)
	}
	if conv.Decisions["c1"].Decision != ApproveBatch || conv.Decisions["c2"].Decision != ApproveBatch {
		t.Fatalf("decisions=%+v", conv.Decisions)
	}
	// ApproveBatch 不写入 ExactAllowed：后续轮次再来相同 SQL 仍需确认
	if len(conv.ExactAllowed) != 0 {
		t.Fatalf("ApproveBatch must not persist ExactAllowed: %+v", conv.ExactAllowed)
	}
	conv.Pending = nil
	paused, err = loop.runCalls(context.Background(), conv, []ToolCall{
		{ID: "c4", Name: "db_execute", Input: json.RawMessage(`{"conn":"db4","sql":"UPDATE t SET v=1 WHERE id=1"}`)},
	}, nil, "")
	if err != nil || !paused || conv.Pending == nil || conv.Pending.Calls[0].ID != "c4" {
		t.Fatalf("next turn same SQL must still require approval after ApproveBatch: paused=%v err=%v", paused, err)
	}
}

func TestExactAllowedTTLAndHighRiskRedline(t *testing.T) {
	type dbIn struct {
		Conn   string `json:"conn"`
		SQL    string `json:"sql"`
		Danger string `json:"danger,omitempty"`
	}
	var ran []string
	tool := Tool{
		Name: "db_execute",
		Approve: func(_ context.Context, raw json.RawMessage) *Approval {
			var in dbIn
			_ = json.Unmarshal(raw, &in)
			exact := ""
			if in.Danger == "" {
				exact = "exact:" + in.SQL
			}
			return &Approval{
				Kind:     "db_execute",
				Title:    "改数据库 " + in.Conn,
				Once:     "修改数据库每次都要确认",
				Danger:   in.Danger,
				ExactKey: exact,
				State:    "state:" + in.Conn,
			}
		},
		Run: func(_ context.Context, raw json.RawMessage) (string, error) {
			var in dbIn
			_ = json.Unmarshal(raw, &in)
			ran = append(ran, in.Conn)
			return "ok:" + in.Conn, nil
		},
	}

	conv := &Conversation{ID: "exact-test"}
	loop := Loop{Scope: "s1", Tools: []Tool{tool}, Emit: func(Event) {}}

	// 1. 高危调用即使传 Always 也绝不能写入 ExactAllowed
	dangerAp := &Approval{Kind: "db_execute", Once: "确认", Danger: "没写 WHERE", ExactKey: "exact:UPDATE t SET v=1"}
	paused, err := loop.runCalls(context.Background(), conv, []ToolCall{
		{ID: "d1", Name: "db_execute", Input: json.RawMessage(`{"conn":"db0","sql":"UPDATE t SET v=1","danger":"没写 WHERE"}`)},
	}, dangerAp, Always)
	if err != nil || paused {
		t.Fatalf("danger call run error: paused=%v err=%v", paused, err)
	}
	if len(conv.ExactAllowed) != 0 {
		t.Fatalf("high-risk call must never populate ExactAllowed: %+v", conv.ExactAllowed)
	}

	// 2. 非高危调用选 Always：写入 5 分钟 ExactAllowed，并自动放行本轮与下一轮相同 SQL
	safe1 := ToolCall{ID: "s1", Name: "db_execute", Input: json.RawMessage(`{"conn":"db1","sql":"UPDATE t SET v=1 WHERE id=1"}`)}
	safe2 := ToolCall{ID: "s2", Name: "db_execute", Input: json.RawMessage(`{"conn":"db2","sql":"UPDATE t SET v=1 WHERE id=1"}`)}
	ap1 := tool.Approve(context.Background(), safe1.Input)
	paused, err = loop.runCalls(context.Background(), conv, []ToolCall{safe1, safe2}, ap1, Always)
	if err != nil || paused {
		t.Fatalf("expected s1+s2 to run without pause: paused=%v err=%v", paused, err)
	}
	if !conv.HasExactAllowed("exact:UPDATE t SET v=1 WHERE id=1", time.Now()) {
		t.Fatal("expected ExactAllowed entry after Always")
	}

	// 下一轮同 SQL 自动放行
	safe3 := ToolCall{ID: "s3", Name: "db_execute", Input: json.RawMessage(`{"conn":"db3","sql":"UPDATE t SET v=1 WHERE id=1"}`)}
	paused, err = loop.runCalls(context.Background(), conv, []ToolCall{safe3}, nil, "")
	if err != nil || paused || conv.Decisions["s3"].Decision != "allowed" {
		t.Fatalf("expected s3 auto-allowed: paused=%v err=%v dec=%+v", paused, err, conv.Decisions["s3"])
	}

	// 不同 SQL 必须停下确认
	diff := ToolCall{ID: "s4", Name: "db_execute", Input: json.RawMessage(`{"conn":"db4","sql":"UPDATE t SET v=9 WHERE id=1"}`)}
	paused, err = loop.runCalls(context.Background(), conv, []ToolCall{diff}, nil, "")
	if err != nil || !paused || conv.Pending == nil || conv.Pending.Calls[0].ID != "s4" {
		t.Fatalf("different SQL must pause: paused=%v err=%v", paused, err)
	}
	conv.Pending = nil

	// 过期后必须停下确认
	conv.ExactAllowed["exact:UPDATE t SET v=1 WHERE id=1"] = time.Now().Add(-time.Second)
	safe5 := ToolCall{ID: "s5", Name: "db_execute", Input: json.RawMessage(`{"conn":"db5","sql":"UPDATE t SET v=1 WHERE id=1"}`)}
	paused, err = loop.runCalls(context.Background(), conv, []ToolCall{safe5}, nil, "")
	if err != nil || !paused || conv.Pending == nil || conv.Pending.Calls[0].ID != "s5" {
		t.Fatalf("expired ExactAllowed must pause: paused=%v err=%v", paused, err)
	}
	conv.Pending = nil

	// Rewind 清空 ExactAllowed（0-indexed）
	conv.ExactAllowed = map[string]time.Time{"exact:x": time.Now().Add(time.Minute)}
	conv.Messages = []Message{{Role: "user", Text: "hello"}}
	if err := conv.Rewind(0); err != nil {
		t.Fatalf("Rewind failed: %v", err)
	}
	if len(conv.ExactAllowed) != 0 {
		t.Fatalf("Rewind must clear ExactAllowed: %+v", conv.ExactAllowed)
	}
}
