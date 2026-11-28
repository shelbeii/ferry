package ai

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCompactForModel(t *testing.T) {
	big := strings.Repeat("日志行\n", 1000)
	turn := func(q string) []Message {
		return []Message{
			{Role: "user", Text: q},
			{Role: "assistant", Raw: json.RawMessage(`"思考"`), Calls: []ToolCall{{ID: q, Name: "cmd", Input: json.RawMessage(`{}`)}}},
			{Role: "tool", CallID: q, Text: big},
			{Role: "assistant", Text: "答：" + q},
		}
	}
	var msgs []Message
	for _, q := range []string{"一", "二", "三"} {
		msgs = append(msgs, turn(q)...)
	}
	out := compactForModel(msgs)
	if len(out) != len(msgs) || len(out[2].Text) > 1000 || out[1].Raw != nil {
		t.Fatalf("第一轮的输出应变短、不带思考：%d %d %v", len(out), len(out[2].Text), out[1].Raw)
	}
	if out[6].Text != big || out[10].Text != big || out[9].Raw == nil {
		t.Fatal("最近两轮应原样保留")
	}
	if msgs[2].Text != big {
		t.Fatal("不能改原来的对话")
	}
	// 很长的对话：省略最早的几轮，把省略说明并入首条保留的用户消息，避免产生连续两条 user 消息
	msgs = nil
	for i := 0; i < 40; i++ {
		ts := turn(strings.Repeat("问", i+1))
		ts[3].Text = strings.Repeat("长回答", 5000)
		msgs = append(msgs, ts...)
	}
	out = compactForModel(msgs)
	if size(out) > contextMax+200*1024 || out[0].Role != "user" || !strings.HasPrefix(out[0].Text, omittedNote) || out[1].Role != "assistant" || out[len(out)-1].Text != msgs[len(msgs)-1].Text {
		t.Fatalf("应省略最早的几轮且不产生连续 user：%d 条，%d 字节，开头 %q", len(out), size(out), out[0].Text)
	}
	for i := 1; i < len(out); i++ {
		if out[i].Role == "user" && out[i-1].Role == "user" {
			t.Fatalf("不应出现连续 user 消息：index %d", i)
		}
	}
}

func TestCompactPreservesTailErrorAndHandlesSingleTurnOverflow(t *testing.T) {
	// 早先轮次的工具输出应保留末尾报错，而不是只留开头
	logWithTailErr := strings.Repeat("INFO normal startup line\n", 100) + "FATAL: out of memory at exit"
	msgs := []Message{
		{Role: "user", Text: "第一轮"},
		{Role: "assistant", Calls: []ToolCall{{ID: "c1", Name: "app_logs", Input: json.RawMessage(`{}`)}}},
		{Role: "tool", CallID: "c1", Text: logWithTailErr},
		{Role: "assistant", Text: "看到了"},
		{Role: "user", Text: "第二轮"},
		{Role: "assistant", Text: "ok"},
		{Role: "user", Text: "第三轮"},
	}
	out := compactForModel(msgs)
	if !strings.Contains(out[2].Text, "FATAL: out of memory at exit") {
		t.Fatalf("压缩早先工具输出应保留末尾错误：%q", out[2].Text)
	}

	// 单轮内发生 20 次大输出工具调用超过 contextMax：应自动压缩较早工具输出并保留最近 2 次完整结果
	bigStep := strings.Repeat("line\n", 3600) + "TAIL_MARKER"
	single := []Message{{Role: "user", Text: "深度排查"}}
	for i := 0; i < 20; i++ {
		id := strings.Repeat("x", i+1)
		single = append(single,
			Message{Role: "assistant", Raw: json.RawMessage(`{"thinking":"t"}`), Calls: []ToolCall{{ID: id, Name: "cmd", Input: json.RawMessage(`{}`)}}},
			Message{Role: "tool", CallID: id, Text: bigStep},
		)
	}
	compacted := compactForModel(single)
	if size(compacted) > contextMax {
		t.Fatalf("单轮多步超限时应压缩到预算内：got %d > %d", size(compacted), contextMax)
	}
	if compacted[len(compacted)-1].Text != bigStep || compacted[len(compacted)-3].Text != bigStep {
		t.Fatal("最近两次工具输出应原样保留")
	}
	if len(compacted[2].Text) >= len(bigStep) || !strings.Contains(compacted[2].Text, "TAIL_MARKER") {
		t.Fatalf("较早工具输出应被压缩并保留尾部标记：len=%d", len(compacted[2].Text))
	}
	if compacted[len(compacted)-2].Raw == nil {
		t.Fatal("最后一条 assistant 的 Raw 应保留")
	}

	// 活跃窗口内图片总字节超过上限时，省略更早用户消息的图片但保留最新一轮图片
	bigImg := Image{Media: "image/png", Data: strings.Repeat("A", 5<<20)}
	imgMsgs := []Message{
		{Role: "user", Text: "旧图", Images: []Image{bigImg}},
		{Role: "assistant", Text: "收到"},
		{Role: "user", Text: "新图", Images: []Image{bigImg}},
	}
	imgOut := compactForModel(imgMsgs)
	if len(imgOut[0].Images) != 0 || len(imgOut[2].Images) != 1 {
		t.Fatalf("超大图时应省略较早图片、保留最新图片：old=%d new=%d", len(imgOut[0].Images), len(imgOut[2].Images))
	}
}
