package build

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// cmdFailFastLine 在多行批处理顶层语句失败后立即中止并返回真实退出码（同时兼容正数与负数退出码）。
const cmdFailFastLine = "if errorlevel 1 (exit /b %errorlevel%) else if not errorlevel 0 (exit /b %errorlevel%)"

// cmdResetErrorLevelLine 用零子进程的 cmd.exe 惯用法将已被 || 或 if errorlevel 处理过的非零 errorlevel 归零，
// 防止后续条件为假的 if exist 或带重定向的 echo 沿用旧 errorlevel 误触发 cmdFailFastLine。
const cmdResetErrorLevelLine = "(call )"

var defaultWinPathExt = []string{
	".com", ".exe", ".bat", ".cmd",
	".vbs", ".vbe", ".js", ".jse", ".wsf", ".wsh", ".msc",
}

// cmdBuiltins 为 cmd.exe 内置命令与批处理关键字（不依赖 PATHEXT，不应加 call）。
var cmdBuiltins = map[string]bool{
	"assoc":    true,
	"break":    true,
	"call":     true,
	"cd":       true,
	"chdir":    true,
	"cls":      true,
	"color":    true,
	"copy":     true,
	"date":     true,
	"del":      true,
	"dir":      true,
	"do":       true,
	"dpath":    true,
	"echo":     true,
	"else":     true,
	"endlocal": true,
	"erase":    true,
	"exit":     true,
	"for":      true,
	"ftype":    true,
	"goto":     true,
	"if":       true,
	"in":       true,
	"keys":     true,
	"md":       true,
	"mkdir":    true,
	"mklink":   true,
	"move":     true,
	"path":     true,
	"pause":    true,
	"popd":     true,
	"prompt":   true,
	"pushd":    true,
	"rd":       true,
	"rem":      true,
	"ren":      true,
	"rename":   true,
	"rmdir":    true,
	"set":      true,
	"setlocal": true,
	"shift":    true,
	"start":    true,
	"time":     true,
	"title":    true,
	"type":     true,
	"ver":      true,
	"verify":   true,
	"vol":      true,
}

// knownWindowsBatchTools 仅在 workdir 与 PATH 中均未找到对应文件时作为兜底，
// 覆盖 Windows 上以 .cmd/.bat 包装脚本分发的常见构建/包管理工具（如脚本内动态修改 PATH 的场景）。
var knownWindowsBatchTools = map[string]bool{
	"npm":      true,
	"npx":      true,
	"pnpm":     true,
	"pnpx":     true,
	"yarn":     true,
	"yarnpkg":  true,
	"corepack": true,
	"mvn":      true,
	"mvnw":     true,
	"gradle":   true,
	"gradlew":  true,
	"ant":      true,
	"sbt":      true,
	"flutter":  true,
	"az":       true,
	"gcloud":   true,
	"composer": true,
	"bundle":   true,
	"rake":     true,
	"tsc":      true,
	"vite":     true,
	"webpack":  true,
	"ng":       true,
	"vue":      true,
	"nuxt":     true,
	"next":     true,
	"eslint":   true,
	"prettier": true,
	"jest":     true,
	"vitest":   true,
	"turbo":    true,
	"nx":       true,
	"lerna":    true,
	"gulp":     true,
	"grunt":    true,
}

// trimCmdBlankLines 统一换行符并去掉首尾纯空白行（避免 YAML `|` 单行块末尾换行被误判为多行脚本）。
func trimCmdBlankLines(command string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(command, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[start:end], "\n")
}

// isMultiLineCmd 判断去除首尾空白行后是否仍包含多行命令。
func isMultiLineCmd(command string) bool {
	return strings.Contains(trimCmdBlankLines(command), "\n")
}

type cmdStmtKind int

const (
	stmtBlank cmdStmtKind = iota
	stmtCommentOrLabel
	stmtControlTransfer
	stmtBenign
	stmtNormal
)

type cmdStatement struct {
	text             string
	kind             cmdStmtKind
	hasTopOr         bool
	checksErrorLevel bool
}

// prepareCmdScript 为 Windows 多行 cmd 构建命令生成可安全执行的临时 .cmd 脚本内容：
//  1. 对解析为 .cmd/.bat（显式后缀、workdir/PATH + PATHEXT 命中、node_modules\.bin 或常见批处理工具）
//     的命令自动补全 `call ` 前缀，防止子批处理永久转交控制权导致后续步骤被静默跳过并返回 0。
//  2. 保留内建命令、标签、注释、if/else/for 控制流、(...) 代码块、^ 续行与已有 call 的原貌。
//  3. 在每个顶层可执行语句后追加失败即停检查（显式使用 `||` 或下一条语句自行检查 errorlevel 时跳过）。
func prepareCmdScript(command, workdir string, env []string) string {
	src := trimCmdBlankLines(command)
	resolver := newCmdBatchResolver(workdir, env)
	stmts := parseAndRewriteCmdStatements(src, resolver)

	var out strings.Builder
	out.Grow(len(src)*2 + 64)
	out.WriteString("@echo off\r\n")

	for idx, st := range stmts {
		if st.kind == stmtBlank {
			continue
		}
		out.WriteString(strings.ReplaceAll(st.text, "\n", "\r\n"))
		out.WriteString("\r\n")
		if shouldEmitFailFast(stmts, idx) {
			out.WriteString(cmdFailFastLine)
			out.WriteString("\r\n")
		} else if shouldResetErrorLevel(stmts, idx) {
			out.WriteString(cmdResetErrorLevelLine)
			out.WriteString("\r\n")
		}
	}
	return out.String()
}

func nextEffectiveStmt(stmts []cmdStatement, idx int) (cmdStatement, bool) {
	for j := idx + 1; j < len(stmts); j++ {
		next := stmts[j]
		if next.kind == stmtBlank || next.kind == stmtCommentOrLabel {
			continue
		}
		return next, true
	}
	return cmdStatement{}, false
}

func shouldEmitFailFast(stmts []cmdStatement, idx int) bool {
	st := stmts[idx]
	if st.kind != stmtNormal || st.hasTopOr || st.checksErrorLevel {
		return false
	}
	// 如果紧随其后的下一条非空非注释语句显式检查了 errorlevel，则交由用户脚本自行处理。
	if next, ok := nextEffectiveStmt(stmts, idx); ok && next.checksErrorLevel {
		return false
	}
	return true
}

func shouldResetErrorLevel(stmts []cmdStatement, idx int) bool {
	st := stmts[idx]
	if st.kind != stmtNormal || (!st.hasTopOr && !st.checksErrorLevel) {
		return false
	}
	// 如果下一条非空非注释语句也在检查 errorlevel（如连续多个 if errorlevel 判断），不得在中间清零。
	if next, ok := nextEffectiveStmt(stmts, idx); ok && next.checksErrorLevel {
		return false
	}
	return true
}

type stmtAcc struct {
	buf              strings.Builder
	firstCmd         string
	hasTopCompound   bool
	hasTopRedirect   bool
	hasTopOr         bool
	hasTopGroup      bool
	checksErrorLevel bool
	isCommentOrLabel bool
}

func (a *stmtAcc) finalize() cmdStatement {
	text := a.buf.String()
	st := cmdStatement{
		text:             text,
		hasTopOr:         a.hasTopOr,
		checksErrorLevel: a.checksErrorLevel,
	}
	if strings.TrimSpace(text) == "" {
		st.kind = stmtBlank
		return st
	}
	if a.isCommentOrLabel {
		st.kind = stmtCommentOrLabel
		return st
	}
	if !a.hasTopCompound && !a.hasTopGroup {
		switch a.firstCmd {
		case "exit", "goto":
			st.kind = stmtControlTransfer
			return st
		case "setlocal", "endlocal", "title":
			st.kind = stmtBenign
			return st
		case "echo":
			if !a.hasTopRedirect {
				st.kind = stmtBenign
				return st
			}
		}
		if strings.HasPrefix(a.firstCmd, "echo") && isEchoVariant(a.firstCmd) && !a.hasTopRedirect {
			st.kind = stmtBenign
			return st
		}
	}
	st.kind = stmtNormal
	return st
}

func parseAndRewriteCmdStatements(src string, resolver *cmdBatchResolver) []cmdStatement {
	var stmts []cmdStatement
	var cur stmtAcc
	var dirScopeStack []string

	i := 0
	n := len(src)
	parenDepth := 0
	atLineStart := true
	atCmdStart := true
	afterCloseParen := false
	inDouble := false

	flushStmt := func() {
		stmts = append(stmts, cur.finalize())
		cur = stmtAcc{}
	}

	for i < n {
		if atLineStart {
			for i < n && (src[i] == ' ' || src[i] == '\t') {
				cur.buf.WriteByte(src[i])
				i++
			}
			if i >= n {
				break
			}
			if src[i] == '\n' {
				i++
				if parenDepth > 0 {
					cur.buf.WriteByte('\n')
					atCmdStart = true
					afterCloseParen = false
				} else {
					flushStmt()
					atCmdStart = true
					afterCloseParen = false
				}
				continue
			}
			if src[i] == ':' {
				// 标签 (:label) 或注释 (::comment)：整行原样保留（cmd 标签不支持 ^ 续行）。
				lineStart := i
				for i < n && src[i] != '\n' {
					i++
				}
				cur.buf.WriteString(src[lineStart:i])
				if parenDepth == 0 {
					cur.isCommentOrLabel = true
					if i < n && src[i] == '\n' {
						i++
					}
					flushStmt()
					atLineStart = true
					atCmdStart = true
					afterCloseParen = false
				} else {
					if i < n && src[i] == '\n' {
						cur.buf.WriteByte('\n')
						i++
					}
					atLineStart = true
					atCmdStart = true
					afterCloseParen = false
				}
				continue
			}
			atLineStart = false
		}

		c := src[i]

		if inDouble {
			cur.buf.WriteByte(c)
			i++
			if c == '"' {
				inDouble = false
			} else if c == '\n' {
				inDouble = false
				if parenDepth == 0 {
					// 去掉未闭合引号末尾已经写入的 \n，再结束语句。
					s := strings.TrimSuffix(cur.buf.String(), "\n")
					cur.buf.Reset()
					cur.buf.WriteString(s)
					flushStmt()
				}
				atLineStart = true
				atCmdStart = true
				afterCloseParen = false
			}
			continue
		}

		// ^ 转义与行尾续行（双引号外）
		if c == '^' {
			if i+1 < n && src[i+1] == '\n' {
				cur.buf.WriteString("^\n")
				i += 2
				atLineStart = false
				continue
			}
			if i+1 < n {
				cur.buf.WriteByte(src[i])
				cur.buf.WriteByte(src[i+1])
				i += 2
				afterCloseParen = false
				continue
			}
			cur.buf.WriteByte(c)
			i++
			continue
		}

		if c == '\n' {
			i++
			if parenDepth > 0 {
				cur.buf.WriteByte('\n')
				atLineStart = true
				atCmdStart = true
				afterCloseParen = false
			} else {
				flushStmt()
				atLineStart = true
				atCmdStart = true
				afterCloseParen = false
			}
			continue
		}

		// 刚关闭 (...) 后识别 else 关键字
		if afterCloseParen {
			for i < n && (src[i] == ' ' || src[i] == '\t') {
				cur.buf.WriteByte(src[i])
				i++
			}
			if matchKeywordAt(src, i, "else") {
				cur.buf.WriteString(src[i : i+4])
				i += 4
				afterCloseParen = false
				atCmdStart = true
				continue
			}
			afterCloseParen = false
			continue
		}

		// 复合命令分隔符
		if c == '&' && i+1 < n && src[i+1] == '&' {
			cur.buf.WriteString("&&")
			i += 2
			atCmdStart = true
			if parenDepth == 0 {
				cur.hasTopCompound = true
			}
			continue
		}
		if c == '|' && i+1 < n && src[i+1] == '|' {
			cur.buf.WriteString("||")
			i += 2
			atCmdStart = true
			if parenDepth == 0 {
				cur.hasTopCompound = true
				cur.hasTopOr = true
			}
			continue
		}
		if c == '&' {
			cur.buf.WriteByte('&')
			isRedirDup := i > 0 && (src[i-1] == '>' || src[i-1] == '<')
			i++
			if !isRedirDup {
				atCmdStart = true
				if parenDepth == 0 {
					cur.hasTopCompound = true
				}
			}
			continue
		}
		if c == '|' {
			cur.buf.WriteByte('|')
			i++
			atCmdStart = true
			if parenDepth == 0 {
				cur.hasTopCompound = true
			}
			continue
		}
		if c == '(' && atCmdStart {
			cur.buf.WriteByte('(')
			i++
			dirScopeStack = append(dirScopeStack, resolver.curDir)
			parenDepth++
			if parenDepth == 1 {
				cur.hasTopGroup = true
			}
			atCmdStart = true
			continue
		}
		if c == ')' && parenDepth > 0 {
			cur.buf.WriteByte(')')
			i++
			parenDepth--
			if len(dirScopeStack) > 0 {
				resolver.curDir = dirScopeStack[len(dirScopeStack)-1]
				dirScopeStack = dirScopeStack[:len(dirScopeStack)-1]
			}
			atCmdStart = false
			afterCloseParen = true
			continue
		}

		if !atCmdStart {
			if c == '"' {
				inDouble = true
			} else if (c == '>' || c == '<') && parenDepth == 0 {
				cur.hasTopRedirect = true
			}
			cur.buf.WriteByte(c)
			i++
			continue
		}

		// --- 命令起始位置 (atCmdStart == true) ---
		if c == ' ' || c == '\t' {
			cur.buf.WriteByte(c)
			i++
			continue
		}
		if c == '@' {
			cur.buf.WriteByte('@')
			i++
			continue
		}
		if isLeadingRedirect(src, i) {
			if parenDepth == 0 {
				cur.hasTopRedirect = true
			}
			i = consumeLeadingRedirect(src, i, &cur.buf)
			continue
		}

		tokStart := i
		i = scanCmdToken(src, i)
		rawTok := src[tokStart:i]
		if rawTok == "" {
			cur.buf.WriteByte(src[i])
			i++
			continue
		}

		unquoted := unquoteCmdToken(rawTok)
		lowerTok := strings.ToLower(unquoted)
		if parenDepth == 0 && cur.firstCmd == "" {
			cur.firstCmd = lowerTok
		}

		// rem 注释（整行含 ^ 续行原样保留）
		if lowerTok == "rem" || isRemVariant(lowerTok) {
			cur.buf.WriteString(rawTok)
			if parenDepth == 0 && cur.firstCmd == lowerTok && !cur.hasTopCompound {
				cur.isCommentOrLabel = true
			}
			i = consumeToLogicalEOL(src, i, &cur.buf)
			atCmdStart = false
			continue
		}

		// 已有 call，不重复叠加
		if lowerTok == "call" {
			cur.buf.WriteString(rawTok)
			atCmdStart = false
			continue
		}

		// if 控制流：消费条件后保持 atCmdStart = true，从而正确处理 `if exist ... npm ci`
		if lowerTok == "if" {
			cur.buf.WriteString(rawTok)
			var checksErr bool
			i, checksErr = consumeIfCondition(src, i, &cur.buf)
			if parenDepth == 0 && checksErr && cur.firstCmd == "if" {
				cur.checksErrorLevel = true
			}
			atCmdStart = true
			continue
		}

		// for 控制流：原样消费选项、%%var、in (...) 与 do，之后进入命令起始位
		if lowerTok == "for" {
			cur.buf.WriteString(rawTok)
			i = consumeForHeader(src, i, &cur.buf)
			atCmdStart = true
			continue
		}

		// 跟踪工作目录变化，便于后续命令解析相对目录里的 .cmd/.bat
		if lowerTok == "cd" || lowerTok == "chdir" || lowerTok == "pushd" || lowerTok == "popd" {
			cur.buf.WriteString(rawTok)
			resolver.trackDirChange(lowerTok, peekSimpleLineRest(src, i))
			atCmdStart = false
			continue
		}

		if resolver.isBatchCommand(rawTok) {
			cur.buf.WriteString("call ")
		}
		cur.buf.WriteString(rawTok)
		atCmdStart = false
	}

	if cur.buf.Len() > 0 {
		flushStmt()
	}
	return stmts
}

func scanCmdToken(src string, i int) int {
	n := len(src)
	quoted := false
	for i < n {
		ch := src[i]
		if quoted {
			if ch == '"' {
				quoted = false
			} else if ch == '\n' {
				break
			}
			i++
			continue
		}
		if ch == '"' {
			quoted = true
			i++
			continue
		}
		if ch == '^' && i+1 < n && src[i+1] != '\n' {
			i += 2
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' ||
			ch == '&' || ch == '|' || ch == '(' || ch == ')' ||
			ch == '<' || ch == '>' || ch == ';' || ch == ',' || ch == '=' {
			break
		}
		i++
	}
	return i
}

func isLeadingRedirect(src string, i int) bool {
	n := len(src)
	if i >= n {
		return false
	}
	if src[i] == '>' || src[i] == '<' {
		return true
	}
	if src[i] >= '0' && src[i] <= '9' && i+1 < n && (src[i+1] == '>' || src[i+1] == '<') {
		return true
	}
	return false
}

func consumeLeadingRedirect(src string, i int, out *strings.Builder) int {
	n := len(src)
	if i < n && src[i] >= '0' && src[i] <= '9' {
		out.WriteByte(src[i])
		i++
	}
	if i < n && (src[i] == '>' || src[i] == '<') {
		op := src[i]
		out.WriteByte(op)
		i++
		if op == '>' && i < n && src[i] == '>' {
			out.WriteByte('>')
			i++
		}
	}
	if i < n && src[i] == '&' {
		out.WriteByte('&')
		i++
		if i < n && src[i] >= '0' && src[i] <= '9' {
			out.WriteByte(src[i])
			i++
		}
		return i
	}
	for i < n && (src[i] == ' ' || src[i] == '\t') {
		out.WriteByte(src[i])
		i++
	}
	start := i
	i = scanCmdToken(src, i)
	out.WriteString(src[start:i])
	return i
}

func consumeToLogicalEOL(src string, i int, out *strings.Builder) int {
	n := len(src)
	for i < n {
		if src[i] == '^' && i+1 < n && src[i+1] == '\n' {
			out.WriteString("^\n")
			i += 2
			continue
		}
		if src[i] == '\n' {
			break
		}
		out.WriteByte(src[i])
		i++
	}
	return i
}

func consumeIfCondition(src string, i int, out *strings.Builder) (int, bool) {
	n := len(src)
	condStart := out.Len()
	checksErr := false

	skipWS := func() {
		for i < n {
			if src[i] == ' ' || src[i] == '\t' {
				out.WriteByte(src[i])
				i++
			} else if src[i] == '^' && i+1 < n && src[i+1] == '\n' {
				out.WriteString("^\n")
				i += 2
			} else {
				break
			}
		}
	}

	readArg := func(stopEq bool) string {
		start := i
		quoted := false
		for i < n {
			ch := src[i]
			if quoted {
				if ch == '"' {
					quoted = false
				} else if ch == '\n' {
					break
				}
				i++
				continue
			}
			if ch == '"' {
				quoted = true
				i++
				continue
			}
			if ch == '^' && i+1 < n && src[i+1] != '\n' {
				i += 2
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == '(' || ch == ')' || ch == '&' || ch == '|' {
				break
			}
			if stopEq && ch == '=' && i+1 < n && src[i+1] == '=' {
				break
			}
			i++
		}
		tok := src[start:i]
		out.WriteString(tok)
		return tok
	}

	// 可选 /i
	skipWS()
	if i+2 <= n && strings.EqualFold(src[i:i+2], "/i") && (i+2 == n || isWordBoundary(src[i+2])) {
		out.WriteString(src[i : i+2])
		i += 2
		skipWS()
	}

	// 可选 not
	if matchKeywordAt(src, i, "not") {
		out.WriteString(src[i : i+3])
		i += 3
		skipWS()
	}

	// 一元条件：errorlevel / exist / defined / cmdextversion
	for _, kw := range []string{"errorlevel", "exist", "defined", "cmdextversion"} {
		if matchKeywordAt(src, i, kw) {
			out.WriteString(src[i : i+len(kw)])
			i += len(kw)
			if kw == "errorlevel" {
				checksErr = true
			}
			skipWS()
			readArg(false)
			return i, checksErr || containsErrorLevelRef(out.String()[condStart:])
		}
	}

	// 比较条件：lhs == rhs 或 lhs equ/neq/lss/leq/gtr/geq rhs
	lhs := readArg(true)
	if lhs == "" {
		return i, checksErr
	}
	skipWS()
	if i+1 < n && src[i] == '=' && src[i+1] == '=' {
		out.WriteString("==")
		i += 2
		skipWS()
		readArg(false)
	} else {
		for _, op := range []string{"equ", "neq", "lss", "leq", "gtr", "geq"} {
			if matchKeywordAt(src, i, op) {
				out.WriteString(src[i : i+len(op)])
				i += len(op)
				skipWS()
				readArg(false)
				break
			}
		}
	}
	return i, checksErr || containsErrorLevelRef(out.String()[condStart:])
}

func containsErrorLevelRef(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "%errorlevel%") || strings.Contains(lower, "!errorlevel!")
}

func consumeForHeader(src string, i int, out *strings.Builder) int {
	n := len(src)
	quoted := false
	seenIn := false
	inSetDone := false
	setDepth := 0

	for i < n {
		ch := src[i]
		if quoted {
			out.WriteByte(ch)
			i++
			if ch == '"' {
				quoted = false
			} else if ch == '\n' {
				quoted = false
				if setDepth == 0 {
					return i
				}
			}
			continue
		}
		if ch == '"' {
			quoted = true
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '^' && i+1 < n {
			out.WriteByte(src[i])
			out.WriteByte(src[i+1])
			i += 2
			continue
		}
		if setDepth > 0 {
			out.WriteByte(ch)
			i++
			if ch == '(' {
				setDepth++
			} else if ch == ')' {
				setDepth--
				if setDepth == 0 {
					inSetDone = true
				}
			}
			continue
		}
		if ch == '\n' {
			return i
		}
		if seenIn && !inSetDone && ch == '(' {
			out.WriteByte('(')
			i++
			setDepth = 1
			continue
		}
		if !seenIn && matchKeywordAt(src, i, "in") && (i == 0 || isWordBoundary(src[i-1])) {
			out.WriteString(src[i : i+2])
			i += 2
			seenIn = true
			continue
		}
		if inSetDone && matchKeywordAt(src, i, "do") && (i == 0 || isWordBoundary(src[i-1])) {
			out.WriteString(src[i : i+2])
			i += 2
			return i
		}
		out.WriteByte(ch)
		i++
	}
	return i
}

func matchKeywordAt(src string, i int, kw string) bool {
	end := i + len(kw)
	if end > len(src) {
		return false
	}
	if !strings.EqualFold(src[i:end], kw) {
		return false
	}
	if end < len(src) && !isWordBoundary(src[end]) {
		return false
	}
	return true
}

func isWordBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' ||
		b == '(' || b == ')' || b == '&' || b == '|' ||
		b == ';' || b == ',' || b == '=' || b == '<' || b == '>'
}

func peekSimpleLineRest(src string, i int) string {
	start := i
	quoted := false
	for i < len(src) {
		ch := src[i]
		if quoted {
			if ch == '"' {
				quoted = false
			} else if ch == '\n' {
				break
			}
			i++
			continue
		}
		if ch == '"' {
			quoted = true
			i++
			continue
		}
		if ch == '\n' || ch == '&' || ch == '|' || ch == ')' || ch == '<' || ch == '>' {
			break
		}
		i++
	}
	return strings.TrimSpace(src[start:i])
}

type cmdBatchResolver struct {
	curDir   string
	dirStack []string
	pathDirs []string
	pathExt  []string
}

func newCmdBatchResolver(workdir string, env []string) *cmdBatchResolver {
	r := &cmdBatchResolver{
		curDir:  workdir,
		pathExt: parseWinPathExt(lookupEnvFold(env, "PATHEXT")),
	}
	pathVal := lookupEnvFold(env, "PATH")
	if pathVal != "" {
		sep := ";"
		if !strings.Contains(pathVal, ";") && strings.Contains(pathVal, ":") && runtime.GOOS != "windows" {
			sep = ":"
		}
		for _, item := range strings.Split(pathVal, sep) {
			item = strings.TrimSpace(strings.Trim(item, `"`))
			if item != "" {
				r.pathDirs = append(r.pathDirs, item)
			}
		}
	}
	return r
}

func (r *cmdBatchResolver) trackDirChange(cmd, rest string) {
	switch cmd {
	case "popd":
		if len(r.dirStack) > 0 {
			r.curDir = r.dirStack[len(r.dirStack)-1]
			r.dirStack = r.dirStack[:len(r.dirStack)-1]
		}
		return
	case "pushd":
		r.dirStack = append(r.dirStack, r.curDir)
	}
	arg := strings.TrimSpace(rest)
	if cmd == "cd" || cmd == "chdir" {
		if len(arg) >= 2 && strings.EqualFold(arg[:2], "/d") && (len(arg) == 2 || arg[2] == ' ' || arg[2] == '\t') {
			arg = strings.TrimSpace(arg[2:])
		}
	}
	arg = strings.TrimSpace(unquoteCmdToken(arg))
	if arg == "" || strings.Contains(arg, "%") || strings.HasPrefix(arg, "/") {
		return
	}
	cand := normalizePlatformPath(arg)
	if !isAbsOrWinDrive(cand) {
		if r.curDir == "" {
			return
		}
		cand = filepath.Join(r.curDir, cand)
	}
	if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
		r.curDir = cand
	}
}

func (r *cmdBatchResolver) isBatchCommand(rawTok string) bool {
	tok := unquoteCmdToken(rawTok)
	if tok == "" {
		return false
	}
	// 标签或盘符切换（如 D:）
	if strings.HasPrefix(tok, ":") {
		return false
	}
	if len(tok) == 2 && isASCIIAlpha(tok[0]) && tok[1] == ':' {
		return false
	}

	ext := strings.ToLower(winExt(tok))
	if isBatchExt(ext) {
		return true
	}

	// 内置命令的无空格变体（如 echo.、echo/、cd..、cd\、rem.、dir/b 等）
	lower := strings.ToLower(tok)
	if isCmdBuiltinNoSpaceVariant(lower) {
		return false
	}

	hasSep := strings.ContainsAny(tok, `\/`) || (len(tok) >= 2 && isASCIIAlpha(tok[0]) && tok[1] == ':')
	if !hasSep && cmdBuiltins[lower] {
		return false
	}

	// 显式指定了非批处理可执行后缀（如 .exe / .com / .ps1）
	if ext != "" && isKnownNonBatchExecExt(ext, r.pathExt) {
		return false
	}

	// 按 cmd.exe 搜索顺序（显式路径 或 curDir -> PATH，按 PATHEXT 优先级）查磁盘
	if !strings.Contains(tok, "%") {
		if res, found := r.resolveOnDisk(tok, ext, hasSep); found {
			return res
		}
	}

	// 磁盘未命中时的兜底（如尚未 npm ci 生成的 node_modules\.bin\* 或脚本内动态修改 PATH 的常见工具）
	if ext == "" {
		if isNodeModulesBinPath(tok) {
			return true
		}
		base := strings.ToLower(winBase(tok))
		if knownWindowsBatchTools[base] {
			return true
		}
	}
	return false
}

func (r *cmdBatchResolver) resolveOnDisk(tok, ext string, hasSep bool) (isBatch bool, found bool) {
	if hasSep {
		target := normalizePlatformPath(tok)
		if !isAbsOrWinDrive(target) && r.curDir != "" {
			target = filepath.Join(r.curDir, target)
		}
		if ext != "" && isRegularFile(target) {
			return isBatchExt(ext), true
		}
		for _, e := range r.pathExt {
			if hasFileWithExt(target, e) {
				return isBatchExt(e), true
			}
		}
		return false, false
	}

	dirs := make([]string, 0, 1+len(r.pathDirs))
	if r.curDir != "" {
		dirs = append(dirs, r.curDir)
	}
	dirs = append(dirs, r.pathDirs...)
	for _, dir := range dirs {
		base := filepath.Join(dir, tok)
		if ext != "" && isRegularFile(base) {
			return isBatchExt(ext), true
		}
		for _, e := range r.pathExt {
			if hasFileWithExt(base, e) {
				return isBatchExt(e), true
			}
		}
	}
	return false, false
}

func hasFileWithExt(base, ext string) bool {
	if isRegularFile(base + ext) {
		return true
	}
	if runtime.GOOS != "windows" {
		upper := strings.ToUpper(ext)
		if upper != ext && isRegularFile(base+upper) {
			return true
		}
	}
	return false
}

func isBatchExt(ext string) bool {
	return ext == ".cmd" || ext == ".bat"
}

func isKnownNonBatchExecExt(ext string, pathExt []string) bool {
	if ext == ".ps1" || ext == ".msi" {
		return true
	}
	for _, e := range pathExt {
		if e == ext && !isBatchExt(e) {
			return true
		}
	}
	return false
}

func isNodeModulesBinPath(tok string) bool {
	norm := strings.ToLower(strings.ReplaceAll(tok, `\`, "/"))
	if strings.HasPrefix(norm, "./") {
		norm = norm[2:]
	}
	return strings.HasPrefix(norm, "node_modules/.bin/") || strings.Contains(norm, "/node_modules/.bin/")
}

func isEchoVariant(lower string) bool {
	if len(lower) <= 4 || !strings.HasPrefix(lower, "echo") {
		return false
	}
	switch lower[4] {
	case '.', '/', ':', '(', '[', ']', '+', '\\', ',', ';', '=':
		return true
	}
	return false
}

func isRemVariant(lower string) bool {
	if len(lower) <= 3 || !strings.HasPrefix(lower, "rem") {
		return false
	}
	switch lower[3] {
	case '.', '/', ':', '\\', ',', ';', '=':
		return true
	}
	return false
}

func isCmdBuiltinNoSpaceVariant(lower string) bool {
	if isEchoVariant(lower) || isRemVariant(lower) {
		return true
	}
	for _, prefix := range []string{"cd", "chdir"} {
		if len(lower) > len(prefix) && strings.HasPrefix(lower, prefix) {
			switch lower[len(prefix)] {
			case '.', '\\', '/':
				return true
			}
		}
	}
	for _, prefix := range []string{"dir", "del", "rd", "rmdir", "md", "mkdir", "set", "cls", "exit", "type", "copy", "move", "ren", "rename"} {
		if len(lower) > len(prefix) && strings.HasPrefix(lower, prefix) && lower[len(prefix)] == '/' {
			return true
		}
	}
	return false
}

func parseWinPathExt(val string) []string {
	if strings.TrimSpace(val) == "" {
		return defaultWinPathExt
	}
	var out []string
	seen := map[string]bool{}
	for _, item := range strings.Split(val, ";") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if !strings.HasPrefix(item, ".") {
			item = "." + item
		}
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	if len(out) == 0 {
		return defaultWinPathExt
	}
	return out
}

func lookupEnvFold(env []string, key string) string {
	// 从后往前扫描，匹配 Windows/Go 环境变量“后写入覆盖先写入”的语义。
	for i := len(env) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(env[i], "=")
		if ok && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func unquoteCmdToken(s string) string {
	if !strings.ContainsRune(s, '"') {
		return s
	}
	return strings.ReplaceAll(s, `"`, "")
}

func winBase(p string) string {
	idx := strings.LastIndexAny(p, `\/`)
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

func winExt(p string) string {
	base := winBase(p)
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 {
		return ""
	}
	return base[dot:]
}

func normalizePlatformPath(p string) string {
	return filepath.FromSlash(strings.ReplaceAll(p, `\`, "/"))
}

func isAbsOrWinDrive(p string) bool {
	if filepath.IsAbs(p) {
		return true
	}
	return len(p) >= 3 && isASCIIAlpha(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
