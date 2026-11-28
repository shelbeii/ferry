package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/proto"
)

// 大文件默认只搜最近一段：行号仍是文件里的真实行号；只在前面出现的内容默认搜不到，要搜全部得明说。
func TestLogGrepTailWindow(t *testing.T) {
	f := newFake(t)
	s := logApp()
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Job": []byte("v1")})); r.code != 0 {
		t.Fatalf("部署：\n%s", r.dump())
	}
	var b strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&b, "第 %d 行\n", i)
	}
	b.WriteString("OLD-MARK 早期的错误\n") // 第 201 行
	for i := 202; i <= 400; i++ {
		fmt.Fprintf(&b, "第 %d 行\n", i)
	}
	b.WriteString("NEW-MARK 最近的错误\n") // 第 401 行
	writeLog(t, f, "Job", "logs/app.log", b.String())

	saved := maxGrepBytes
	maxGrepBytes = 300 // 只够最后二十来行
	defer func() { maxGrepBytes = saved }()

	res := grep(t, f, s, "", "", "logs/app.log", "NEW-MARK", 0)
	if len(res.Matches) != 1 || res.Matches[0].Line != 401 {
		t.Fatalf("最近一处的行号应当还是 401：%+v", res)
	}
	if res.TailBytes != 300 {
		t.Fatalf("应当说明只搜了最近一段：%+v", res)
	}

	if res := grep(t, f, s, "", "", "logs/app.log", "OLD-MARK", 0); len(res.Matches) != 0 || res.TailBytes != 300 {
		t.Fatalf("前面那段默认不搜：%+v", res)
	}

	// 搜全部：前面那段也能找到，行号正确，不再标「只搜了最近一段」
	r := exec1(t, f, "loggrep", &proto.Request{Apps: []proto.AppSpec{s}, LogFile: "logs/app.log", Grep: "OLD-MARK", GrepAll: true})
	var all proto.LogSearch
	if r.code != 0 || json.Unmarshal(r.result.Data, &all) != nil {
		t.Fatalf("搜全部：\n%s", r.dump())
	}
	if len(all.Matches) != 1 || all.Matches[0].Line != 201 || all.TailBytes != 0 {
		t.Fatalf("搜全部：%+v", all)
	}
}

// 文件没超过上限时照常整个搜，不标「只搜了最近一段」。
func TestLogGrepSmallFileWhole(t *testing.T) {
	f := newFake(t)
	s := logApp()
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Job": []byte("v1")})); r.code != 0 {
		t.Fatalf("部署：\n%s", r.dump())
	}
	writeLog(t, f, "Job", "logs/app.log", "第一行\n第二行 ERROR\n第三行\n")
	saved := maxGrepBytes
	maxGrepBytes = 300
	defer func() { maxGrepBytes = saved }()
	res := grep(t, f, s, "", "", "logs/app.log", "ERROR", 0)
	if len(res.Matches) != 1 || res.Matches[0].Line != 2 || res.TailBytes != 0 {
		t.Fatalf("%+v", res)
	}
	if res.Matches[0].Offset != int64(len("第一行\n")) {
		t.Fatalf("普通文件匹配应返回精确字节偏移：%+v", res.Matches[0])
	}
}

// 超大文件跳过的前缀超过 maxExactLinePrefix 时：跳过全前缀行数统计（Line=0），
// 但仍保留真实字节偏移 Offset，点击可通过 AroundOffset 实现 O(1) 上下文读取。
func TestLogGrepHugePrefixSkipsLineCountAndAroundOffsetReadsLocally(t *testing.T) {
	f := newFake(t)
	s := logApp()
	if r := exec1(t, f, "deploy", f.stage(t, []proto.AppSpec{s}, id1, map[string][]byte{"Job": []byte("v1")})); r.code != 0 {
		t.Fatalf("部署：\n%s", r.dump())
	}
	var b strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&b, "line-%04d padding payload text\n", i)
	}
	hitPos := int64(b.Len())
	b.WriteString("HUGE-HIT critical failure\n")
	for i := 502; i <= 530; i++ {
		fmt.Fprintf(&b, "line-%04d after payload text\n", i)
	}
	writeLog(t, f, "Job", "logs/huge.log", b.String())

	savedGrep, savedPrefix := maxGrepBytes, maxExactLinePrefix
	maxGrepBytes = 1500
	maxExactLinePrefix = 100 // 远小于 skip（约 15KB），触发跳过全前缀扫描
	defer func() {
		maxGrepBytes = savedGrep
		maxExactLinePrefix = savedPrefix
	}()

	res := grep(t, f, s, "", "", "logs/huge.log", "huge-hit", 1)
	if len(res.Matches) != 1 {
		t.Fatalf("应命中 1 条：%+v", res)
	}
	m := res.Matches[0]
	if m.Line != 0 {
		t.Fatalf("超大前缀应跳过 countLinesBefore（Line=0），得到 Line=%d", m.Line)
	}
	if m.Offset != hitPos {
		t.Fatalf("字节偏移不对：得到 %d，应为 %d", m.Offset, hitPos)
	}

	// 通过 AroundOffset 跳转读取上下文
	r := exec1(t, f, "logread", &proto.Request{
		Apps:         []proto.AppSpec{s},
		LogFile:      "logs/huge.log",
		AroundOffset: m.Offset,
		Lines:        40,
	})
	var text proto.LogText
	if r.code != 0 || json.Unmarshal(r.result.Data, &text) != nil {
		t.Fatalf("logread AroundOffset：%s", r.dump())
	}
	if text.Highlight <= 0 || text.Highlight > len(text.Lines) {
		t.Fatalf("高亮序号无效：%+v", text)
	}
	if got := text.Lines[text.Highlight-1]; got != "HUGE-HIT critical failure" {
		t.Fatalf("高亮行不对：%q（全部 %d 行，highlight=%d）", got, len(text.Lines), text.Highlight)
	}
	if !text.Truncated {
		t.Fatalf("中间偏移读取应标 Truncated=true：%+v", text)
	}
}

// aroundOffset 在大文件上仅读取偏移附近少量字节，不从文件头扫起。
func TestAroundOffsetReadsOnlyNearbyBytes(t *testing.T) {
	var b strings.Builder
	var targetOff int64
	for i := 1; i <= 100000; i++ {
		if i == 85000 {
			targetOff = int64(b.Len())
		}
		fmt.Fprintf(&b, "log-entry-%06d some detail\n", i)
	}
	r := &countingReaderAt{s: b.String()}
	got := aroundOffset(r, int64(len(r.s)), targetOff, 40)
	if got.Highlight <= 0 || got.Highlight > len(got.Lines) {
		t.Fatalf("highlight 无效：%+v", got)
	}
	if got.Lines[got.Highlight-1] != "log-entry-085000 some detail" {
		t.Fatalf("定位行不对：%q", got.Lines[got.Highlight-1])
	}
	if r.read > 256<<10 {
		t.Fatalf("读取字节过多（应当 O(1) 局部读取）：%d", r.read)
	}
}
