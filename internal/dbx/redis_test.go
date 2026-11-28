package dbx

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestSplitRedisArgs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		bad  bool
	}{
		{in: "GET a", want: []string{"GET", "a"}},
		{in: "  set   k  v  ", want: []string{"set", "k", "v"}},
		{in: `SET k "hello world"`, want: []string{"SET", "k", "hello world"}},
		{in: `SET k "a\nb\t\"c\"\\"`, want: []string{"SET", "k", "a\nb\t\"c\"\\"}},
		{in: `SET k "\x00\xff"`, want: []string{"SET", "k", "\x00\xff"}},
		{in: `SET k 'it\'s \n'`, want: []string{"SET", "k", `it's \n`}},
		{in: `SET k ""`, want: []string{"SET", "k", ""}},
		{in: `SET k a"b`, want: []string{"SET", "k", `a"b`}},
		{in: "", want: nil},
		{in: `SET k "abc`, bad: true},
		{in: `SET k "abc"def`, bad: true},
		{in: `SET k 'abc`, bad: true},
	}
	for _, c := range cases {
		got, err := SplitRedisArgs(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("%q: 应该报错，得到 %q", c.in, got)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: 得到 %q, %v；应为 %q", c.in, got, err, c.want)
		}
	}
}

func TestRangeLen(t *testing.T) {
	for _, c := range []struct {
		n           int64
		start, stop string
		want        int64
	}{
		{100, "0", "-1", 100}, {100, "0", "9", 10}, {100, "-10", "-1", 10}, {100, "90", "200", 10},
		{100, "50", "10", 0}, {0, "0", "-1", 0}, {100, "x", "1", 0}, {100, "-500", "-1", 100},
	} {
		if got := rangeLen(c.n, c.start, c.stop); got != c.want {
			t.Errorf("rangeLen(%d, %s, %s) = %d，要 %d", c.n, c.start, c.stop, got, c.want)
		}
	}
}

func TestRedisDanger(t *testing.T) {
	for _, line := range []string{"FLUSHALL", "flushdb async", "KEYS *", "CONFIG SET maxmemory 1", "shutdown nosave", "ACL SETUSER x on", "CLIENT KILL ID 3", "DEBUG SLEEP 1", "SWAPDB 0 1"} {
		args, _ := SplitRedisArgs(line)
		if RedisDanger(args) == "" {
			t.Errorf("%s 应该要确认", line)
		}
	}
	for _, line := range []string{"GET a", "SET a b", "DEL a", "CONFIG GET *", "ACL WHOAMI", "CLIENT LIST", "SCAN 0", "INFO"} {
		args, _ := SplitRedisArgs(line)
		if d := RedisDanger(args); d != "" {
			t.Errorf("%s 不用确认，得到 %q", line, d)
		}
	}
}

func TestRval(t *testing.T) {
	v := rval("你好 world\n", 100)
	if v.T != "你好 world\n" || v.Bin || v.Size != 0 || v.B64 != "" {
		t.Errorf("文字：%+v", v)
	}
	v = rval("a\x00b\xff", 100)
	if !v.Bin || v.T != `a\x00b\xff` || v.B64 != "YQBi/w==" {
		t.Errorf("二进制：%+v", v)
	}
	// 截在一个字中间：去掉残缺的尾巴，不当成二进制
	v = rval("你好你好", 4)
	if v.T != "你" || v.Bin || v.Size != len("你好你好") {
		t.Errorf("截断：%+v", v)
	}
	k := rkey("user:1", "string")
	if k.Name != "user:1" || k.B64 != "" {
		t.Errorf("键：%+v", k)
	}
	k = rkey("a\nb", "string")
	if k.Name != `a\nb` || k.B64 == "" {
		t.Errorf("带换行的键：%+v", k)
	}
	s, err := RStr{B64: k.B64}.raw()
	if err != nil || s != "a\nb" {
		t.Errorf("base64 还原：%q %v", s, err)
	}
}

func TestRedisConnCheck(t *testing.T) {
	c := Conn{Name: "r", Kind: Redis, Host: "127.0.0.1", Port: 6379, AI: true, AIWrite: true, Database: "db3"}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	if !c.AI || !c.AIWrite {
		t.Error("Redis 连接也能允许 AI 查询、修改")
	}
	c.Database = "x"
	if err := c.Check(); err == nil || !strings.Contains(err.Error(), "编号") {
		t.Errorf("库编号不对时应报错：%v", err)
	}
	if n, _ := ParseRedisDB("db3"); n != 3 {
		t.Errorf("db3 → %d", n)
	}
}

func TestAIRedisChecks(t *testing.T) {
	for _, ok := range []string{"GET a", "HGETALL user:1", "SCAN 0 MATCH x* COUNT 100", "XREAD COUNT 10 STREAMS s 0", "INFO memory"} {
		if _, err := CheckAIRedisRead(ok); err != nil {
			t.Errorf("%s 应能查：%v", ok, err)
		}
	}
	for _, bad := range []string{"KEYS *", "CONFIG GET requirepass", "ACL LIST", "CLIENT LIST", "SELECT 2", "EVAL \"return 1\" 0", "XREAD BLOCK 0 STREAMS s $", "GET a\nGET b", "MONITOR"} {
		if _, err := CheckAIRedisRead(bad); err == nil {
			t.Errorf("%q 不应能查", bad)
		}
	}
	lines, err := CheckAIRedisWrite("SET a 1\n\n  HSET h f v  \nDEL x\n")
	if err != nil || len(lines) != 3 || lines[1] != "HSET h f v" {
		t.Fatalf("改：%q %v", lines, err)
	}
	for _, bad := range []string{"FLUSHDB", "SET a 1\nFLUSHALL", "MULTI\nSET a 1\nEXEC", "BLPOP q 0", "COPY a b DB 2", "SET a \"x", strings.Repeat("SET a 1\n", 101)} {
		if _, err := CheckAIRedisWrite(bad); err == nil {
			t.Errorf("%q 不应能改", bad)
		}
	}
	if d := AIRedisDanger([]string{"SET a 1", "DEL a", "HDEL h f", "RENAME a b"}); !strings.Contains(d, "DEL") || !strings.Contains(d, "HDEL") || !strings.Contains(d, "RENAME") {
		t.Errorf("危险：%q", d)
	}
	if d := AIRedisDanger([]string{"SET a 1", "HSET h f v"}); d != "" {
		t.Errorf("不危险：%q", d)
	}
	if _, err := CheckAIWrite(Redis, "x", "SET a 1"); err == nil {
		t.Error("库编号不对应报错")
	}
}

func TestFormatRedisReply(t *testing.T) {
	r := &RedisReply{T: "arr", Items: []RedisReply{{T: "str", V: "name"}, {T: "str", V: `张"三`}, {T: "arr", Items: []RedisReply{{T: "int", V: "1"}, {T: "nil"}}}}}
	want := "1) \"name\"\n2) \"张\\\"三\"\n3) 1) (integer) 1\n   2) (nil)"
	if got := FormatRedisReply(r); got != want {
		t.Errorf("得到\n%s\n应为\n%s", got, want)
	}
	if got := FormatRedisReply(&RedisReply{T: "str", V: "OK"}); got != "OK" {
		t.Errorf("OK：%q", got)
	}
}

// ---------------------------------------------------------------- Pipeline / SCAN TYPE 协议级测试

type fakeRESPServer struct {
	addr    string
	mu      sync.Mutex
	batches [][]string // 每次客户端写来的一批命令（验证 Pipeline 合并次数）
	cmds    [][]string
	handle  func(args []string) string
}

func startFakeRESP(t *testing.T, handle func(args []string) string) *fakeRESPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeRESPServer{addr: ln.Addr().String(), handle: handle}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serveConn(c)
		}
	}()
	return s
}

func (s *fakeRESPServer) serveConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		args, err := readRESPArray(r)
		if err != nil {
			return
		}
		batch := [][]string{args}
		// 同一批 Pipeline 写入的命令已经缓冲在 bufio.Reader 里，一并读出记录为一个 RTT 批次
		for r.Buffered() > 0 {
			more, err := readRESPArray(r)
			if err != nil {
				break
			}
			batch = append(batch, more)
		}
		var names []string
		var resp strings.Builder
		for _, cmd := range batch {
			names = append(names, strings.ToUpper(cmd[0]))
			resp.WriteString(s.handle(cmd))
		}
		// 跳过 go-redis 握手命令（HELLO / CLIENT / SELECT / PING），只统计业务命令批次
		isHandshake := true
		for _, n := range names {
			if n != "HELLO" && n != "CLIENT" && n != "SELECT" && n != "PING" {
				isHandshake = false
				break
			}
		}
		if !isHandshake {
			s.mu.Lock()
			s.batches = append(s.batches, names)
			s.cmds = append(s.cmds, batch...)
			s.mu.Unlock()
		}
		if _, err := io.WriteString(c, resp.String()); err != nil {
			return
		}
	}
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("bad resp: %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for range n {
		hlen, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		sz, err := strconv.Atoi(strings.TrimRight(strings.TrimPrefix(hlen, "$"), "\r\n"))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf[:sz]))
	}
	return out, nil
}

func respBulk(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }

func newTestRedisClient(t *testing.T, addr, version string) *Client {
	t.Helper()
	rc := redis.NewClient(&redis.Options{
		Addr:     addr,
		Protocol: 2,
		PoolSize: 1,
		// 禁用 client-info 额外命令干扰统计
		DisableIdentity: true,
	})
	t.Cleanup(func() { rc.Close() })
	return &Client{
		Conn:    Conn{Kind: Redis},
		Version: version,
		rdbs:    map[int]*redis.Client{0: rc},
	}
}

func TestRedisGetPipelinesIntoTwoRoundTrips(t *testing.T) {
	srv := startFakeRESP(t, func(args []string) string {
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "CLIENT", "PING", "SELECT":
			return "+OK\r\n"
		case "TYPE":
			switch args[1] {
			case "k:str":
				return "+string\r\n"
			case "k:list":
				return "+list\r\n"
			case "k:hash":
				return "+hash\r\n"
			case "k:zset":
				return "+zset\r\n"
			case "k:missing":
				return "+none\r\n"
			}
			return "+none\r\n"
		case "PTTL":
			return ":60000\r\n"
		case "MEMORY":
			// 验证 SAMPLES 5 被传递
			if len(args) < 5 || strings.ToUpper(args[3]) != "SAMPLES" || args[4] != "5" {
				return "-ERR missing SAMPLES 5\r\n"
			}
			return ":128\r\n"
		case "OBJECT":
			return respBulk("embstr")
		case "STRLEN":
			return ":5\r\n"
		case "GETRANGE":
			return respBulk("hello")
		case "LLEN":
			return ":2\r\n"
		case "LRANGE":
			return "*2\r\n" + respBulk("a") + respBulk("b")
		case "HLEN":
			return ":1\r\n"
		case "HSCAN":
			return "*2\r\n" + respBulk("0") + "*2\r\n" + respBulk("f1") + respBulk("v1")
		case "ZCARD":
			return ":1\r\n"
		case "ZRANGE":
			return "*2\r\n" + respBulk("m1") + respBulk("9.5")
		}
		return "-ERR unexpected " + cmd + "\r\n"
	})

	cl := newTestRedisClient(t, srv.addr, "7.2.4")
	ctx := context.Background()

	// 1. string: 2 批 Pipeline（元数据 4 命令 + STRLEN/GETRANGE 2 命令）
	v, err := cl.RedisGet(ctx, "0", RedisGet{Key: RStr{T: "k:str"}})
	if err != nil {
		t.Fatal(err)
	}
	if !v.Exists || v.Type != "string" || v.Memory != 128 || v.Encoding != "embstr" || v.Size != 5 || v.Value == nil || v.Value.T != "hello" {
		t.Fatalf("string 结果异常：%+v", v)
	}
	srv.mu.Lock()
	gotBatches := len(srv.batches)
	srv.batches = nil
	srv.mu.Unlock()
	if gotBatches > 2 {
		t.Fatalf("RedisGet(string) 应在 <= 2 批 Pipeline 内完成，实际 %d 批", gotBatches)
	}

	// 2. list / hash / zset 各自 <= 2 批
	for _, key := range []string{"k:list", "k:hash", "k:zset"} {
		res, err := cl.RedisGet(ctx, "0", RedisGet{Key: RStr{T: key}})
		if err != nil {
			t.Fatalf("%s 失败：%v", key, err)
		}
		if len(res.Items) == 0 || res.Size == 0 {
			t.Fatalf("%s 内容为空：%+v", key, res)
		}
		srv.mu.Lock()
		n := len(srv.batches)
		srv.batches = nil
		srv.mu.Unlock()
		if n > 2 {
			t.Fatalf("RedisGet(%s) 应在 <= 2 批 Pipeline 内完成，实际 %d 批", key, n)
		}
	}

	// 3. 不存在的键只需 1 批
	miss, err := cl.RedisGet(ctx, "0", RedisGet{Key: RStr{T: "k:missing"}})
	if err != nil || miss.Exists {
		t.Fatalf("不存在的键：%+v %v", miss, err)
	}
	srv.mu.Lock()
	nMiss := len(srv.batches)
	srv.mu.Unlock()
	if nMiss > 1 {
		t.Fatalf("不存在的键应在 1 批 Pipeline 内返回，实际 %d 批", nMiss)
	}
}

func TestRedisKeysUsesNativeScanTypeOnRedis6Plus(t *testing.T) {
	var sawScanType bool
	var sawTypeCmd bool
	srv := startFakeRESP(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "CLIENT", "PING", "SELECT":
			return "+OK\r\n"
		case "DBSIZE":
			return ":42\r\n"
		case "SCAN":
			for i := 0; i+1 < len(args); i++ {
				if strings.ToUpper(args[i]) == "TYPE" && args[i+1] == "hash" {
					sawScanType = true
				}
			}
			return "*2\r\n" + respBulk("0") + "*1\r\n" + respBulk("user:1")
		case "TYPE":
			sawTypeCmd = true
			return "+hash\r\n"
		}
		return "-ERR unexpected\r\n"
	})

	// Redis 7.2：下推 SCAN ... TYPE hash，无需二次 TYPE 命令
	cl7 := newTestRedisClient(t, srv.addr, "7.2.4")
	res, err := cl7.RedisKeys(context.Background(), "0", RedisScan{Pattern: "user:*", Type: "hash", Count: 100})
	if err != nil {
		t.Fatal(err)
	}
	if !sawScanType || sawTypeCmd {
		t.Fatalf("Redis 7 应下推 SCAN TYPE 且不再发 TYPE 命令：sawScanType=%v sawTypeCmd=%v", sawScanType, sawTypeCmd)
	}
	if res.Total != 42 || len(res.Keys) != 1 || res.Keys[0].Type != "hash" {
		t.Fatalf("RedisKeys 结果异常：%+v", res)
	}

	// Redis 5.0：不下推 TYPE，退回客户端 TYPE 过滤
	sawScanType, sawTypeCmd = false, false
	cl5 := newTestRedisClient(t, srv.addr, "5.0.14")
	res5, err := cl5.RedisKeys(context.Background(), "0", RedisScan{Pattern: "user:*", Type: "hash", Count: 100})
	if err != nil {
		t.Fatal(err)
	}
	if sawScanType || !sawTypeCmd {
		t.Fatalf("Redis 5 不应发 SCAN TYPE 而应走 TYPE 过滤：sawScanType=%v sawTypeCmd=%v", sawScanType, sawTypeCmd)
	}
	if len(res5.Keys) != 1 {
		t.Fatalf("Redis 5 结果异常：%+v", res5)
	}
}

func TestRedisMajorVersion(t *testing.T) {
	cases := map[string]int{
		"7.2.4": 7, "6.0.16": 6, "5.0.14": 5, "Valkey 8.0.1": 8, "": 0, "unknown": 0,
	}
	for in, want := range cases {
		if got := redisMajorVersion(in); got != want {
			t.Errorf("redisMajorVersion(%q) = %d, want %d", in, got, want)
		}
	}
}
