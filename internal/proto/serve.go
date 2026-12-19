package proto

// 常驻的 agent（ferry-agent serve）：每条连接上开一个，只读的查看都交给它，不用每次新开会话、启动 agent（经 sudo 时还要再走一次 sudo）。
//
// 本机发：一行一个请求 {"id":"7","cmd":"status","req":{…}}（ServeRequest）。
// agent 回：每行前面加请求号和一个空格：「7 <原来一次性运行时输出的那一行>」；这个请求做完时「7 !end <退出码>」。
// 几个请求同时做，输出按行交错。

// ServeCmds 纯只读、可直接交给常驻 agent 的命令。
// 改动服务器的（部署、启停……）仍然每次单独运行：本机取消或连接断开后它们要在服务器上照常做完，
// 不能跟着常驻的 agent 一起结束。
var ServeCmds = map[string]bool{
	"status": true, "appinfo": true, "appruntimes": true, "releases": true, "history": true,
	"logruns": true, "logread": true, "logtail": true, "loggrep": true,
	"software": true, "ports": true, "portcheck": true, "keepscan": true,
	"swinfo": true, "swlogs": true, "swcheck": true, "swresolve": true, "repoprobe": true,
	"jdklist": true, "runtimelist": true, "runtimecheck": true,
	"swtask": true, "serverinfo": true, "who": true,
}

// ServeHeavy 其中费时的扫描（读很多文件、运行很多命令）：和很快的查看分开排队，占满了也不耽误后者。
var ServeHeavy = map[string]bool{
	"loggrep": true, "software": true, "ports": true, "portcheck": true, "keepscan": true,
	"appruntimes": true, "who": true, "preflight": true, "swcheck": true, "swresolve": true, "repoprobe": true,
}

// ServeEligible 判断一次命令调用是否严格只读、可安全路由至常驻 ferry-agent serve。
// 引擎（session.call）与服务端（agent.Serve）共用此函数，避免两端路由策略漂移。
func ServeEligible(cmd string, req *Request) bool {
	if ServeCmds[cmd] {
		return true
	}
	switch cmd {
	case "audit":
		// Audit == nil 为只读查询；Audit != nil 为追加写入
		return req != nil && req.Audit == nil
	case "swconfig":
		return req != nil && req.SoftwareConfig != nil &&
			(req.SoftwareConfig.Operation == "list" || req.SoftwareConfig.Operation == "read")
	case "backup":
		return req != nil && req.Backup != nil &&
			(req.Backup.Action == "" || req.Backup.Action == "status" || req.Backup.Action == "list" || req.Backup.Action == "verify")
	case "monitor":
		return req != nil && req.Monitor != nil &&
			(req.Monitor.Action == "" || req.Monitor.Action == "status" || req.Monitor.Action == "check" || req.Monitor.Action == "metrics")
	case "swunit":
		return req != nil && req.Action == "logs"
	case "swservice":
		return req != nil && (req.Action == "" || req.Action == "get")
	case "preflight":
		return req == nil || req.FixPerms != "apply"
	case "selinux":
		return req == nil || req.SELinux == nil || req.SELinux.Action == "" || req.SELinux.Action == "status"
	}
	return false
}

// IsServeHeavy 判断一次常驻请求是否属于耗时重扫描，应进入 heavy 并发槽位。
func IsServeHeavy(cmd string, req *Request) bool {
	if ServeHeavy[cmd] {
		return true
	}
	switch cmd {
	case "monitor":
		return req != nil && req.Monitor != nil && req.Monitor.Action == "check"
	case "backup":
		return req != nil && req.Backup != nil && req.Backup.Action == "verify"
	case "logread":
		// 无字节偏移、按行号从头扫定位时归入重队列；尾部读取和 AroundOffset 均为 O(1) 轻请求
		return req != nil && req.Around > 0 && req.AroundOffset == 0
	}
	return false
}

// ServeRequest 发给常驻 agent 的一个请求。
// Cancel 为 true 时是取消请求号为 ID 的那个请求（本机不等了）：还在排队的不做了，正在做的停下正在运行的命令；
// 它照常以「!end」结束。
type ServeRequest struct {
	ID     string   `json:"id"`
	Cmd    string   `json:"cmd,omitempty"`
	Req    *Request `json:"req,omitempty"`
	Cancel bool     `json:"cancel,omitempty"`
}

// ServeEnd 请求做完的那一行里，请求号后面的标记。
const ServeEnd = "!end "

// ServeHello 常驻 agent 启动时向本机通告自己在服务器上的 PID（请求号固定为 0，老引擎会自动忽略）。
const ServeHello = "!hello "
