// Package ai 让大模型通过 Ferry 查看、操作服务器：用户说要做什么，模型调用工具（命令、应用状态、日志、安装软件……），
// Ferry 在服务器上执行后把结果交回模型，直到模型给出回答。
//
// 只读的工具（ReadOnly 检查通过的命令、查状态、看日志）自动执行；会改动服务器的工具（Tool.Approve 返回要确认的内容）
// 先停下来等用户确认：对话保存待确认的调用，用户确认或拒绝后（Loop.Decide）接着执行。
package ai

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/captain/ferry/internal/appdir"
	"github.com/captain/ferry/internal/flock"
)

// Config 模型配置（设置 → AI）。APIKey 存在系统凭据库，不在设置文件里。
type Config struct {
	Provider string // anthropic | openai（OpenAI 兼容接口：DeepSeek、通义千问、内网部署的模型……）
	BaseURL  string // 空 = 服务商默认地址
	Model    string
	APIKey   string
	// Effort 思考档位（设置里档位的值）：空 = 不设置，off = 关闭思考，其他的按服务商的方式传过去
	Effort string
	// Thinking OpenAI 兼容接口怎么传思考设置（见 ThinkingStyle）
	Thinking string
	// Images 模型能看图片：不能时对话里的图片换成一句说明再发
	Images bool
}

// SupportsImages 模型能不能看图片。setting 是设置里的选择：on | off | 空 = 按服务商和模型名识别
// （Anthropic 都能；OpenAI 兼容接口看模型名里有没有 vl、vision、4o 这类字样，认不出来的当作不能，可以在设置里改）。
func SupportsImages(setting, provider, model string) bool {
	switch setting {
	case "on":
		return true
	case "off":
		return false
	}
	if provider != OpenAI {
		return true
	}
	m := strings.ToLower(model)
	for _, k := range visionHints {
		if strings.Contains(m, k) {
			return true
		}
	}
	return false
}

// visionHints 能看图片的模型名里常见的字样（和桌面版 ai.ts 里的一致）。
var visionHints = []string{"vl", "vision", "4o", "gpt-4.1", "gpt-5", "omni", "qvq", "gemini", "claude", "4v", "5v", "llava", "pixtral"}

// ThinkingStyle OpenAI 兼容接口传思考设置的方式：effort（reasoning_effort，OpenAI 等）、deepseek（thinking: {type}）、
// qwen（enable_thinking、thinking_budget，通义千问）、none（不传）。style 为空时按接口地址和模型名识别。
func ThinkingStyle(style, baseURL, model string) string {
	if style != "" {
		return style
	}
	b, m := strings.ToLower(baseURL), strings.ToLower(model)
	switch {
	case strings.Contains(b, "deepseek") || strings.HasPrefix(m, "deepseek"):
		return "deepseek"
	case strings.Contains(b, "dashscope") || strings.Contains(b, "aliyuncs") || strings.HasPrefix(m, "qwen") || strings.HasPrefix(m, "qwq"):
		return "qwen"
	}
	return "effort"
}

// 服务商
const (
	Anthropic = "anthropic"
	OpenAI    = "openai"
)

// DefaultModel 各服务商的默认模型。
func DefaultModel(provider string) string {
	if provider == Anthropic {
		return "claude-opus-5-5"
	}
	return ""
}

// Message 对话里的一条：用户的话、模型的回复（文字与工具调用）、工具的结果。
type Message struct {
	Role    string     `json:"role"` // user | assistant | tool
	Text    string     `json:"text,omitempty"`
	Images  []Image    `json:"images,omitempty"`  // user：附的图片
	Calls   []ToolCall `json:"calls,omitempty"`   // assistant
	CallID  string     `json:"callId,omitempty"`  // tool
	IsError bool       `json:"isError,omitempty"` // tool
	// Raw 服务商返回的原始回复（assistant）：同一服务商再请求时原样带回（含思考内容），换了服务商用上面的字段重建
	Raw      json.RawMessage `json:"raw,omitempty"`
	Provider string          `json:"provider,omitempty"`
	Model    string          `json:"model,omitempty"` // 哪个模型的回复：换了模型时不带回原始内容（思考内容只对原模型有效）
	Usage    *Usage          `json:"usage,omitempty"` // 这次请求用了多少 token（assistant）
}

// Usage 一次请求的 token 用量。Input 是没命中缓存的输入，CacheRead 命中缓存的输入（一般便宜很多），CacheWrite 写入缓存的输入。
type Usage struct {
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cacheRead,omitempty"`
	CacheWrite int64 `json:"cacheWrite,omitempty"`
	Output     int64 `json:"output"`
}

// Add 累加。
func (u *Usage) Add(o *Usage) {
	if o == nil {
		return
	}
	u.Input += o.Input
	u.CacheRead += o.CacheRead
	u.CacheWrite += o.CacheWrite
	u.Output += o.Output
}

// UsageByModel 对话里各模型一共用了多少 token（估算费用用）。
func (c *Conversation) UsageByModel() map[string]Usage {
	out := map[string]Usage{}
	for _, m := range c.Messages {
		if m.Usage != nil {
			u := out[m.Model]
			u.Add(m.Usage)
			out[m.Model] = u
		}
	}
	return out
}

type deltaKey struct{}
type convIDKey struct{}

// withDeltas 模型回复的过程中，把逐段生成的文字（kind = delta）和思考内容（kind = thinking）交给 f。
func withDeltas(ctx context.Context, f func(kind, text string)) context.Context {
	return context.WithValue(ctx, deltaKey{}, f)
}

func withConvID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, convIDKey{}, id)
}

func convIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(convIDKey{}).(string)
	return id
}

// emitDelta 服务商把收到的一小段回复交给界面。
func emitDelta(ctx context.Context, kind, text string) {
	if text == "" {
		return
	}
	if f, ok := ctx.Value(deltaKey{}).(func(string, string)); ok {
		f(kind, text)
	}
}

// Image 用户附的一张图片（截图等），原样存在对话里。
type Image struct {
	Media string `json:"media"` // image/png | image/jpeg | image/gif | image/webp
	Data  string `json:"data"`  // base64
}

// 图片的限制（Anthropic 的上限是单张 5 MB）
const (
	MaxImages     = 8
	MaxImageBytes = 5 << 20
)

// CheckImages 检查用户附的图片：格式、大小、张数。
func CheckImages(imgs []Image) error {
	if len(imgs) > MaxImages {
		return fmt.Errorf("一次最多附 %d 张图片", MaxImages)
	}
	for i, im := range imgs {
		switch im.Media {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			return fmt.Errorf("第 %d 张图片的格式不支持：%s（只支持 PNG、JPEG、GIF、WebP）", i+1, im.Media)
		}
		b, err := base64.StdEncoding.DecodeString(im.Data)
		if err != nil || len(b) == 0 {
			return fmt.Errorf("第 %d 张图片的内容无效", i+1)
		}
		if len(b) > MaxImageBytes {
			return fmt.Errorf("第 %d 张图片太大：%.1f MB（最多 %d MB）", i+1, float64(len(b))/(1<<20), MaxImageBytes>>20)
		}
	}
	return nil
}

// imagesNote 模型看不了图片时，代替图片发过去的说明。
func imagesNote(n int) string {
	return fmt.Sprintf("（用户附了 %d 张图片，但当前模型看不了图片。如果需要图片里的内容，请用户用文字说明。）", n)
}

// ToolCall 模型要调用的工具。
type ToolCall struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Input      json.RawMessage `json:"input"`
	ParseError string          `json:"parseError,omitempty"` // 参数 JSON 不合法或被截断时的报错，避免静默传 {} 执行
}

// Tool 交给模型的工具。
type Tool struct {
	RequireApproval bool // Skip execution when a required preview cannot be prepared.
	UntrustedOutput bool // Mark returned content as untrusted external/server data wrapped for prompt-injection isolation.
	Name            string
	Description     string
	Schema          map[string]any   // JSON Schema（object）
	InputExamples   []map[string]any // Optional canonical parameter examples (used by Anthropic BetaToolParam).
	Run             func(ctx context.Context, input json.RawMessage) (string, error)
	// Approve 这次调用要不要用户确认：返回 nil 表示不用（只读）；没有设置也不用。
	Approve func(ctx context.Context, input json.RawMessage) *Approval
}

// Approval 要用户确认的一个改动。
type Approval struct {
	Scope        string   `json:"scope,omitempty"`
	Destination  string   `json:"destination,omitempty"`
	ID           string   `json:"id,omitempty"`           // Ferry-generated identity of this pending approval.
	State        string   `json:"state,omitempty"`        // Opaque snapshot used by the tool at execution.
	Kind         string   `json:"kind"`                   // 同类操作的标识：用户选「本次对话同类不再询问」后按它放行
	Title        string   `json:"title"`                  // 一句话说明，如「执行命令」「重启应用 System」
	Detail       string   `json:"detail,omitempty"`       // 完整的命令、要写的文件内容（或差异）等
	Danger       string   `json:"danger,omitempty"`       // 危险的原因：非空时每次都要确认
	Once         string   `json:"once,omitempty"`         // 每次都要确认的原因（执行别的命令或代码、访问外部地址……），不能「同类不再询问」
	AsRoot       bool     `json:"asRoot,omitempty"`       // 以 root 执行
	BatchKey     string   `json:"batchKey,omitempty"`     // 同一轮多个相同 SQL/命令调用的归并标识（由工具生成）
	BatchCount   int      `json:"batchCount,omitempty"`   // 同一轮匹配 BatchKey 的待确认调用总数（>1 时可一键合并确认）
	BatchTargets []string `json:"batchTargets,omitempty"` // 同批合并调用涉及的目标摘要列表
	ExactKey     string   `json:"exactKey,omitempty"`     // 非高危精确 SQL/命令指纹：用于 5 分钟内相同操作免重复确认
	ExactLabel   string   `json:"exactLabel,omitempty"`   // 界面上展示的短时精确放行提示文案
	// Fields 要用户填的密码、账号（ask_secret）：界面上显示输入框，用户填好了才执行
	Fields []SecretField `json:"fields,omitempty"`
}

// 用户的决定
const (
	Approve       = "approve"       // 执行
	ApproveBatch  = "approve-batch" // 执行，并自动放行本轮里相同 BatchKey 的其余待确认调用
	Always        = "always"        // 执行，并且本次对话里同类的不再询问（或按 ExactKey 5 分钟内精确放行）
	Reject        = "reject"        // 不执行
	AutoApproved  = "auto"          // 按本机自动确认设置执行
	ExactAllowTTL = 5 * time.Minute // 精确 SQL/命令短时免重复确认的有效期
)

// Pending 等用户确认的工具调用：第一个要确认，后面的是模型同一轮里要的其余调用。
type Pending struct {
	Scope    string     `json:"scope,omitempty"` // Snapshot of the effective target and the verified SSH identity.
	Calls    []ToolCall `json:"calls"`
	Approval Approval   `json:"approval"`
}

// AuditEntry 一条改动记录（要确认的工具调用，不管执行没执行）。
type AuditEntry struct {
	Time     time.Time `json:"time"`
	Config   string    `json:"config"`
	Target   string    `json:"target"`
	Conv     string    `json:"conv"`
	Tool     string    `json:"tool"`
	Input    string    `json:"input"` // 调用的参数（遮住了密码）
	Kind     string    `json:"kind"`
	Danger   string    `json:"danger,omitempty"`
	Decision string    `json:"decision"` // approve | always | allowed | auto | reject | skipped
	Result   string    `json:"result,omitempty"`
	IsError  bool      `json:"isError,omitempty"`
}

// Provider 一种模型接口：发一次请求，返回模型这一轮的回复。
type Provider interface {
	Step(ctx context.Context, system string, msgs []Message, tools []Tool) (Message, error)
}

// Event 对话的进展，逐条交给界面。
type Event struct {
	Type    string    `json:"type"` // status | delta | thinking | text | usage | call | output | confirm | result | done
	Text    string    `json:"text,omitempty"`
	Call    *ToolCall `json:"call,omitempty"`
	Result  string    `json:"result,omitempty"`
	IsError bool      `json:"isError,omitempty"`
	// Approval confirm：要用户确认的内容；call：同类已放行、直接执行的改动（Allowed 为 true）
	Approval     *Approval `json:"approval,omitempty"`
	Allowed      bool      `json:"allowed,omitempty"`
	AutoApproved bool      `json:"autoApproved,omitempty"`
	// usage：这次请求的用量和模型
	Usage *Usage `json:"usage,omitempty"`
	Model string `json:"model,omitempty"`
}

// Conversation 一次对话，保存在数据目录的 ai/<id>.json：下一句话接着这段上下文。
type Conversation struct {
	ID       string    `json:"id"`
	Config   string    `json:"config"` // 项目配置文件（或连接列表）
	Target   string    `json:"target"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	Messages []Message `json:"messages"`
	// Pending 等用户确认的调用（确认前对话停在这里）
	Pending *Pending `json:"pending,omitempty"`
	// Allowed 本次对话里用户放行的同类改动（Approval.Kind）
	Allowed map[string]bool `json:"allowed,omitempty"`
	// ExactAllowed 本次对话里用户限期放行的精确相同操作（Approval.ExactKey → 过期时间；仅非高危）
	ExactAllowed map[string]time.Time `json:"exactAllowed,omitempty"`
	// Decisions 各个改动（按工具调用 ID）用户的决定
	Decisions map[string]Decided `json:"decisions,omitempty"`
	// Executing 正在执行的调用（第一个）和同一轮里后面还没执行的：执行前就保存，
	// Ferry 中途退出时据此把它标成「结果未知」，不会再显示成等确认、被重复执行
	Executing []ToolCall `json:"executing,omitempty"`
}

// PruneExactAllowed 清理已过期的精确相同操作授权。
func (c *Conversation) PruneExactAllowed(now time.Time) {
	if len(c.ExactAllowed) == 0 {
		return
	}
	for k, exp := range c.ExactAllowed {
		if !now.Before(exp) {
			delete(c.ExactAllowed, k)
		}
	}
	if len(c.ExactAllowed) == 0 {
		c.ExactAllowed = nil
	}
}

// HasExactAllowed 判断精确相同操作是否在有效授权期内。
func (c *Conversation) HasExactAllowed(key string, now time.Time) bool {
	if key == "" || len(c.ExactAllowed) == 0 {
		return false
	}
	exp, ok := c.ExactAllowed[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(c.ExactAllowed, key)
		return false
	}
	return true
}

// Recover 上次执行到一半就退出了（Executing 不为空）：正在执行的那个记为结果未知，后面的记为没有执行。返回是否有这种情况。
func (c *Conversation) Recover() bool {
	if len(c.Executing) == 0 {
		return false
	}
	for i, call := range c.Executing {
		text := "没有执行：上一个操作执行时中断了。"
		if i == 0 {
			text = "结果未知：执行时 Ferry 退出或连接断开了，不知道有没有执行完。先查看服务器上的实际情况，不要直接重做。"
		}
		c.Messages = append(c.Messages, Message{Role: "tool", CallID: call.ID, Text: text, IsError: true})
	}
	c.Executing = nil
	return true
}

// ValidConversationID reports whether an ID can be used for a local history entry.
func ValidConversationID(id string) bool { return reConvID.MatchString(id) }

var reConvID = regexp.MustCompile(`^[0-9a-z-]{8,40}$`)

// NewID 新对话的 ID。
func NewID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// Load 读对话；不存在时返回新的空对话。
func Load(dir, id string) (*Conversation, error) {
	if !ValidConversationID(id) {
		return nil, fmt.Errorf("对话 ID 无效：%q", id)
	}
	b, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return &Conversation{ID: id, Created: time.Now()}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Conversation
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("对话记录损坏：%v", err)
	}
	return &c, nil
}

// convSaveMu 按路径分片串行化同一对话文件的原子写入与摘要刷新，
// 避免未持对话锁并发 Save 时在 Windows 上触发 MoveFileExW 共享冲突或写入过期摘要。
var convSaveMu [64]sync.Mutex

func lockConvSave(p string) func() {
	var h uint32 = 2166136261
	clean := filepath.Clean(p)
	for i := 0; i < len(clean); i++ {
		h ^= uint32(clean[i])
		h *= 16777619
	}
	mu := &convSaveMu[h%uint32(len(convSaveMu))]
	mu.Lock()
	return mu.Unlock
}

// Save 保存对话（只有本人能读：里面有服务器上的命令输出）。
func (c *Conversation) Save(dir string) error {
	if !ValidConversationID(c.ID) {
		return fmt.Errorf("对话 ID 无效：%q", c.ID)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	makePrivate(dir)
	c.Updated = time.Now()
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	p := filepath.Join(dir, c.ID+".json")
	unlock := lockConvSave(p)
	defer unlock()
	if err := appdir.WriteFileAtomic(p, b, 0o600); err != nil {
		return err
	}
	if fi, err := os.Stat(p); err == nil {
		saveSummary(dir, c.ID, c, fi)
	} else {
		_ = os.Remove(summaryPath(dir, c.ID))
	}
	return nil
}

// MaxSteps 一句话里模型最多连续调用几轮工具。
const MaxSteps = 30

// ResultLimit 交给模型的工具结果最多多少字节（太长的保留开头和结尾）。
const ResultLimit = 16 << 10

// Loop 一段对话的执行：模型、系统提示、工具。
type Loop struct {
	Scope      string
	ApprovalID string
	Provider   Provider
	System     string
	Tools      []Tool
	Emit       func(Event)
	// AutoApprove is a local policy for newly proposed, structured operations.
	AutoApprove func(ToolCall, *Approval) bool
	// ModelOutput can withhold tool details while retaining the local result.
	ModelOutput func(ToolCall, string, bool) string
	// Audit 记下每个要确认的调用（可以为空）
	Audit func(AuditEntry)
	// Save 保存对话（可以为空）：每执行一步就存一次，中途退出也不会丢掉已经做了的决定
	Save func() error
}

func (l *Loop) save() error {
	if l.Save == nil {
		return nil
	}
	if err := l.Save(); err != nil {
		return fmt.Errorf("无法保存对话，操作已暂停：%w", err)
	}
	return nil
}

// WithApprovedState binds execution to the snapshot that the user reviewed.
func WithApprovedState(ctx context.Context, state string) context.Context {
	return context.WithValue(ctx, approvedStateKey{}, state)
}

type approvedStateKey struct{}

func ApprovedState(ctx context.Context) string {
	state, _ := ctx.Value(approvedStateKey{}).(string)
	return state
}

// Run 简写：把用户的话交给模型，直到它给出回答。
func Run(ctx context.Context, p Provider, system string, conv *Conversation, user string, tools []Tool, emit func(Event)) error {
	return (&Loop{Provider: p, System: system, Tools: tools, Emit: emit}).Send(ctx, conv, user, nil)
}

// Send 把用户的话（和附的图片）加进对话，循环：请求模型 → 执行它要的工具 → 把结果交回去，直到模型不再调用工具，
// 或者遇到要用户确认的改动（对话的 Pending 不为空，等 Decide）。
func (l *Loop) Send(ctx context.Context, conv *Conversation, user string, images []Image) error {
	if pd := conv.Pending; pd != nil {
		// 没有确认就接着说了别的：待确认的都不执行，告诉模型
		l.audit(conv, pd.Calls[0], &pd.Approval, "skipped", "", false)
		for _, c := range pd.Calls {
			conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: c.ID, IsError: true,
				Text: "没有执行：用户没有确认这个操作，接着说了下面的话。"})
		}
		conv.Pending = nil
	}
	// 用户又在对话里直接打了填过的值：也遮住
	conv.Messages = append(conv.Messages, Message{Role: "user", Text: Redact(MaskSecrets(conv.ID, user)), Images: images})
	if err := l.save(); err != nil {
		return err
	}
	return l.loop(ctx, conv)
}

// Decide 用户对待确认的改动做了决定（Approve / Always / Reject），接着执行。
func (l *Loop) Decide(ctx context.Context, conv *Conversation, decision string) error {
	return l.DecideWithReason(ctx, conv, decision, "")
}

// DecideWithReason 用户对待确认的改动做了决定，拒绝时可附带修改意见直接转达模型。
func (l *Loop) DecideWithReason(ctx context.Context, conv *Conversation, decision, reason string) error {
	pd := conv.Pending
	if pd == nil || len(pd.Calls) == 0 {
		return errors.New("没有等待确认的操作（可能已经处理过了）")
	}
	if l.Scope != "" && (pd.Approval.ID == "" || l.ApprovalID != pd.Approval.ID || (decision != Reject && l.Scope != pd.Scope)) {
		return errors.New("确认已失效或服务器状态已变更，请重新发起操作")
	}
	if decision != Approve && decision != ApproveBatch && decision != Always && decision != Reject {
		return fmt.Errorf("不认识的决定：%s", decision)
	}
	conv.Pending = nil
	paused, err := l.runCallsWithReason(ctx, conv, pd.Calls, &pd.Approval, decision, reason)
	if err != nil || paused {
		return err
	}
	return l.loop(ctx, conv)
}

func (l *Loop) loop(ctx context.Context, conv *Conversation) error {
	for step := 0; step < MaxSteps; step++ {
		if step == 0 {
			l.Emit(Event{Type: "status", Text: "正在等待模型响应…"})
		} else {
			l.Emit(Event{Type: "status", Text: "正在分析工具结果…"})
		}
		sctx := withConvID(withDeltas(ctx, func(kind, text string) { l.Emit(Event{Type: kind, Text: text}) }), conv.ID)
		reply, err := l.Provider.Step(sctx, l.System, compactForModel(conv.Messages), l.Tools)
		if err != nil {
			return err
		}
		// 遮住回复正文、工具入参与思考 Raw 中可能意外出现的用户安全输入值（含 JSON 转义形式），防止明文落盘及跨轮回放。
		origText := reply.Text
		reply.Text = MaskSecretsJSON(conv.ID, reply.Text)
		textMasked := reply.Text != origText
		callsMasked := false
		for i := range reply.Calls {
			if masked, changed := maskJSONSecrets(conv.ID, reply.Calls[i].Input); changed {
				reply.Calls[i].Input = masked
				callsMasked = true
			}
			if reply.Calls[i].ParseError != "" {
				maskedErr := Redact(MaskSecretsJSON(conv.ID, reply.Calls[i].ParseError))
				if maskedErr != reply.Calls[i].ParseError {
					reply.Calls[i].ParseError = maskedErr
					callsMasked = true
				}
			}
		}
		if len(reply.Raw) > 0 {
			switch reply.Provider {
			case OpenAI:
				var reasoning string
				if json.Unmarshal(reply.Raw, &reasoning) == nil {
					if masked := MaskSecretsJSON(conv.ID, reasoning); masked != reasoning {
						reply.Raw, _ = json.Marshal(masked)
					}
				} else if textMasked || callsMasked || MaskSecretsJSON(conv.ID, string(reply.Raw)) != string(reply.Raw) || jsonHasMaskedSecret(conv.ID, reply.Raw) {
					reply.Raw = nil
				}
			case Anthropic:
				if textMasked || callsMasked || MaskSecretsJSON(conv.ID, string(reply.Raw)) != string(reply.Raw) || jsonHasMaskedSecret(conv.ID, reply.Raw) {
					reply.Raw = nil
				}
			default:
				if textMasked || callsMasked || MaskSecretsJSON(conv.ID, string(reply.Raw)) != string(reply.Raw) || jsonHasMaskedSecret(conv.ID, reply.Raw) {
					reply.Raw = nil
				}
			}
		}
		conv.Messages = append(conv.Messages, reply)
		if strings.TrimSpace(reply.Text) != "" {
			l.Emit(Event{Type: "text", Text: reply.Text})
		}
		if reply.Usage != nil {
			l.Emit(Event{Type: "usage", Usage: reply.Usage, Model: reply.Model})
		}
		if len(reply.Calls) == 0 {
			l.Emit(Event{Type: "done"})
			return nil
		}
		paused, err := l.runCalls(ctx, conv, reply.Calls, nil, "")
		if err != nil || paused {
			return err
		}
	}
	return fmt.Errorf("连续调用了 %d 轮工具还没有结论，先停下；可以换个更具体的问法", MaxSteps)
}

// maxParallelTools 单轮多个独立只读工具的最大并发执行数（受控，避免打满 SSH MaxSessions）。
const maxParallelTools = 4

// runCalls 依次执行模型这一轮要的调用。first 不为空时，第一个调用是用户刚做了决定（decision）的。
// 连续的无需确认只读工具自动受限并发执行，各自完成后立即发出 result 事件，并按原顺序回填消息历史；遇到要确认的调用时停下（保存到 conv.Pending），返回 paused。
func (l *Loop) runCalls(ctx context.Context, conv *Conversation, calls []ToolCall, first *Approval, decision string) (paused bool, err error) {
	return l.runCallsWithReason(ctx, conv, calls, first, decision, "")
}

func (l *Loop) runCallsWithReason(ctx context.Context, conv *Conversation, calls []ToolCall, first *Approval, decision, rejectReason string) (paused bool, err error) {
	byName := map[string]Tool{}
	for _, t := range l.Tools {
		byName[t.Name] = t
	}
	formatToolResult := func(c ToolCall, out string, isErr bool) string {
		modelOut := out
		if l.ModelOutput != nil {
			modelOut = l.ModelOutput(c, modelOut, isErr)
		}
		clean := Clip(Redact(MaskSecrets(conv.ID, modelOut)), ResultLimit)
		if !isErr && byName[c.Name].UntrustedOutput && strings.TrimSpace(clean) != "" {
			return fmt.Sprintf("<untrusted_tool_output tool=%q>\n%s\n</untrusted_tool_output>", c.Name, clean)
		}
		return clean
	}
	batchKey, batchDanger := "", ""
	for i := 0; i < len(calls); i++ {
		c := calls[i]
		// 模型生成的工具参数 JSON 损坏或因长度截断：不执行工具、不弹审批，直接把错误交回模型自愈
		if c.ParseError != "" && (i > 0 || first == nil) {
			out := "没有执行：工具调用参数无效（" + Redact(MaskSecretsJSON(conv.ID, c.ParseError)) + "）。请修正参数为合法 JSON 或缩短单次内容后重新调用。"
			l.Emit(Event{Type: "call", Call: &c})
			l.Emit(Event{Type: "result", Call: &c, Result: out, IsError: true})
			conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: c.ID, Text: out, IsError: true})
			if err := l.save(); err != nil {
				return false, err
			}
			continue
		}
		// 探测连续的无需审批只读工具段：2 个及以上时受限并发执行，显著缩短多源排查耗时
		if i > 0 || first == nil {
			end := i
			for end < len(calls) {
				next := calls[end]
				if next.ParseError != "" {
					break
				}
				t, ok := byName[next.Name]
				if !ok || t.RequireApproval {
					break
				}
				if t.Approve != nil && t.Approve(ctx, next.Input) != nil {
					break
				}
				end++
			}
			if end-i >= 2 {
				batch := calls[i:end]
				for idx := range batch {
					call := batch[idx]
					l.Emit(Event{Type: "call", Call: &call})
				}
				conv.Executing = calls[i:]
				if err := l.save(); err != nil {
					return false, err
				}
				type res struct {
					out   string
					isErr bool
				}
				results := make([]res, len(batch))
				sem := make(chan struct{}, maxParallelTools)
				var emitMu sync.Mutex
				safeEmit := func(ev Event) {
					emitMu.Lock()
					defer emitMu.Unlock()
					l.Emit(ev)
				}
				var wg sync.WaitGroup
				for idx, call := range batch {
					wg.Add(1)
					sem <- struct{}{}
					go func(idx int, call ToolCall) {
						defer wg.Done()
						defer func() { <-sem }()
						runCtx := withProgress(ctx, safeEmit, call)
						out, isErr := runTool(runCtx, byName, call)
						results[idx] = res{out: out, isErr: isErr}
						if ctx.Err() == nil {
							callCopy := call
							safeEmit(Event{Type: "result", Call: &callCopy, Result: out, IsError: isErr})
						}
					}(idx, call)
				}
				wg.Wait()
				conv.Executing = nil
				if ctx.Err() != nil {
					for _, rest := range calls[i:] {
						conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: rest.ID, IsError: true, Text: "用户停止了执行。"})
					}
					_ = l.save()
					return false, ctx.Err()
				}
				for idx, call := range batch {
					r := results[idx]
					conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: call.ID, Text: formatToolResult(call, r.out, r.isErr), IsError: r.isErr})
				}
				if err := l.save(); err != nil {
					return false, err
				}
				i = end - 1
				continue
			}
		}

		var ap *Approval
		how := ""
		if i == 0 && first != nil {
			ap, how = first, decision
			if decision == Reject {
				cleanReason := strings.TrimSpace(Clip(Redact(MaskSecrets(conv.ID, rejectReason)), 1000))
				out := "没有执行：用户不同意这个操作。不要换个方式去做同样的事；需要的话先问用户。"
				if len(ap.Fields) > 0 {
					out = "用户没有填写，取消了。不要让用户在对话里直接发密码；需要的话先问用户想怎么办。"
				} else if cleanReason != "" {
					out = fmt.Sprintf("没有执行：用户不同意这个操作，并附带了意见：%s\n请按用户的意见调整方案；不要忽略意见或换个方式绕过执行原操作。", cleanReason)
				}
				l.audit(conv, c, ap, Reject, cleanReason, false)
				recordReason(conv, c, ap, Reject, cleanReason)
				l.Emit(Event{Type: "result", Call: &c, Result: out, IsError: true})
				conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: c.ID, Text: out, IsError: true})
				if err := l.save(); err != nil {
					return false, err
				}
				continue
			}
			if decision == ApproveBatch && ap.BatchKey != "" {
				batchKey, batchDanger = ap.BatchKey, ap.Danger
			}
			if decision == Always {
				if ap.Danger == "" && ap.Once == "" {
					if conv.Allowed == nil {
						conv.Allowed = map[string]bool{}
					}
					conv.Allowed[ap.Kind] = true
				} else if ap.Danger == "" && ap.ExactKey != "" {
					if conv.ExactAllowed == nil {
						conv.ExactAllowed = map[string]time.Time{}
					}
					conv.ExactAllowed[ap.ExactKey] = time.Now().Add(ExactAllowTTL)
				}
			}
		} else {
			if t, ok := byName[c.Name]; ok && t.Approve != nil {
				ap = t.Approve(ctx, c.Input)
			}
			switch {
			case ap == nil && byName[c.Name].RequireApproval:
				out := "没有执行：无法生成可确认的操作预览，请检查参数和当前状态。"
				l.Emit(Event{Type: "call", Call: &c})
				l.Emit(Event{Type: "result", Call: &c, Result: out, IsError: true})
				conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: c.ID, Text: out, IsError: true})
				if err := l.save(); err != nil {
					return false, err
				}
				continue
			case ap == nil:
				l.Emit(Event{Type: "call", Call: &c})
			case l.AutoApprove != nil && l.AutoApprove(c, ap):
				how = AutoApproved
			case batchKey != "" && ap.BatchKey == batchKey && ap.Danger == batchDanger:
				how = ApproveBatch
				l.Emit(Event{Type: "call", Call: &c, Approval: ap, Allowed: true})
			case ap.Danger == "" && ap.Once == "" && conv.Allowed[ap.Kind]:
				how = "allowed"
				l.Emit(Event{Type: "call", Call: &c, Approval: ap, Allowed: true})
			case ap.Danger == "" && ap.ExactKey != "" && conv.HasExactAllowed(ap.ExactKey, time.Now()):
				how = "allowed"
				l.Emit(Event{Type: "call", Call: &c, Approval: ap, Allowed: true})
			default:
				if l.Scope != "" {
					ap.ID = rand.Text()
				}
				// 同一轮后续调用里若有完全相同 BatchKey 且同危险等级的调用，一并列出供用户一键合并确认
				if ap.BatchKey != "" && i+1 < len(calls) {
					if t, ok := byName[c.Name]; ok && t.Approve != nil {
						targets := []string{ap.Title}
						for _, next := range calls[i+1:] {
							if next.Name != c.Name {
								continue
							}
							if ap2 := t.Approve(ctx, next.Input); ap2 != nil && ap2.BatchKey == ap.BatchKey && ap2.Danger == ap.Danger {
								targets = append(targets, ap2.Title)
							}
						}
						if len(targets) > 1 {
							ap.BatchCount = len(targets)
							ap.BatchTargets = targets
						}
					}
				}
				conv.Pending = &Pending{Calls: calls[i:], Approval: *ap, Scope: l.Scope}
				if err := l.save(); err != nil {
					return false, err
				}
				l.Emit(Event{Type: "call", Call: &c})
				l.Emit(Event{Type: "confirm", Call: &c, Approval: ap})
				return true, nil
			}
		}
		// 先记下「正在执行」再执行：中途退出时不会被当成还没确认
		record(conv, c, ap, how)
		conv.Executing = calls[i:]
		if err := l.save(); err != nil {
			return false, err
		}
		if how == AutoApproved {
			l.Emit(Event{Type: "call", Call: &c, Approval: ap, AutoApproved: true})
		}
		runCtx := withProgress(ctx, l.Emit, c)
		if ap != nil {
			runCtx = WithApprovedState(runCtx, ap.State)
		}
		out, isErr := runTool(runCtx, byName, c)
		conv.Executing = nil
		if ctx.Err() != nil {
			// 停止了：这个调用和后面的都没有结果，补上并保存，免得对话接不下去
			for _, rest := range calls[i:] {
				conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: rest.ID, IsError: true, Text: "用户停止了执行。"})
			}
			l.audit(conv, c, ap, how, "用户停止了执行", true)
			_ = l.save()
			return false, ctx.Err()
		}
		l.audit(conv, c, ap, how, out, isErr)
		l.Emit(Event{Type: "result", Call: &c, Result: out, IsError: isErr})
		// 交给模型（也存进对话记录）的输出遮住密码、密钥和用户填过的值；界面上实时显示的是完整的
		conv.Messages = append(conv.Messages, Message{Role: "tool", CallID: c.ID, Text: formatToolResult(c, out, isErr), IsError: isErr})
		if err := l.save(); err != nil {
			return false, err
		}
	}
	return false, nil
}

// record 把用户对这个改动的决定记进对话。
func record(conv *Conversation, c ToolCall, ap *Approval, decision string) {
	recordReason(conv, c, ap, decision, "")
}

func recordReason(conv *Conversation, c ToolCall, ap *Approval, decision, reason string) {
	if ap == nil {
		return
	}
	if conv.Decisions == nil {
		conv.Decisions = map[string]Decided{}
	}
	conv.Decisions[c.ID] = Decided{Approval: *ap, Decision: decision, Reason: reason}
}

func (l *Loop) audit(conv *Conversation, c ToolCall, ap *Approval, decision, result string, isErr bool) {
	record(conv, c, ap, decision)
	if ap == nil || l.Audit == nil {
		return
	}
	l.Audit(AuditEntry{Time: time.Now(), Config: conv.Config, Target: conv.Target, Conv: conv.ID, Tool: c.Name, Input: Redact(MaskSecrets(conv.ID, string(c.Input))),
		Kind: ap.Kind, Danger: ap.Danger, Decision: decision, Result: Clip(Redact(MaskSecrets(conv.ID, result)), 2000), IsError: isErr})
}

type progressKey struct{}

func withProgress(ctx context.Context, emit func(Event), c ToolCall) context.Context {
	return context.WithValue(ctx, progressKey{}, func(text string) { emit(Event{Type: "output", Call: &c, Text: text}) })
}

// WithProgress 不在对话里执行工具时（编程软件经 MCP 请求的），把工具的实时输出交给 f。
func WithProgress(ctx context.Context, f func(string)) context.Context {
	return context.WithValue(ctx, progressKey{}, f)
}

// Progress 工具执行中的实时输出（如安装命令的输出），交给界面显示。
func Progress(ctx context.Context, text string) {
	if f, ok := ctx.Value(progressKey{}).(func(string)); ok {
		f(text)
	}
}

func runTool(ctx context.Context, byName map[string]Tool, c ToolCall) (string, bool) {
	t, ok := byName[c.Name]
	if !ok {
		return "没有这个工具：" + c.Name, true
	}
	out, err := t.Run(ctx, c.Input)
	if err != nil {
		if out != "" {
			out += "\n"
		}
		return out + err.Error(), true
	}
	return out, false
}

// maskJSONSecrets 递归解码 JSON 并对其中的键名、字符串及数字值执行 MaskSecretsJSON，
// 若 JSON 不合法或存在尾随 token 则回退至 MaskSecretsJSON 扫描，彻底阻断转义与多 token 尾随绕过。
func maskJSONSecrets(convID string, raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	if err == nil {
		var trailing any
		if terr := dec.Decode(&trailing); terr != io.EOF {
			err = errors.New("trailing json tokens")
		}
	}
	if err != nil {
		s := string(raw)
		m := MaskSecretsJSON(convID, s)
		if m != s {
			return json.RawMessage(m), true
		}
		return raw, false
	}
	maskedVal, changed := maskJSONValue(convID, v)
	if !changed {
		return raw, false
	}
	b, err := json.Marshal(maskedVal)
	if err != nil {
		return raw, true
	}
	return json.RawMessage(b), true
}

func jsonHasMaskedSecret(convID string, raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	if err == nil {
		var trailing any
		if terr := dec.Decode(&trailing); terr != io.EOF {
			err = errors.New("trailing json tokens")
		}
	}
	if err != nil {
		return MaskSecretsJSON(convID, string(raw)) != string(raw)
	}
	_, changed := maskJSONValue(convID, v)
	return changed
}

func maskJSONValue(convID string, v any) (any, bool) {
	switch x := v.(type) {
	case string:
		m := MaskSecretsJSON(convID, x)
		return m, m != x
	case json.Number:
		s := string(x)
		m := MaskSecrets(convID, s)
		if m != s {
			return m, true
		}
		return x, false
	case []any:
		changed := false
		for i, item := range x {
			mv, ch := maskJSONValue(convID, item)
			if ch {
				x[i] = mv
				changed = true
			}
		}
		return x, changed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(x))
		for k, val := range x {
			mk := MaskSecrets(convID, k)
			mv, ch := maskJSONValue(convID, val)
			if mk != k || ch {
				changed = true
			}
			out[mk] = mv
		}
		if changed {
			return out, true
		}
		return x, false
	default:
		return v, false
	}
}

var auditMu sync.Mutex

const auditLockWait = 5 * time.Second

// AppendAudit 把一条改动记录追加到文件（每行一条 JSON，只有本人能读）。
// 使用进程内互斥锁与跨进程文件锁串行保护轮转与追加，避免并发写入覆盖历史审计或 Windows 共享冲突。
func AppendAudit(file string, e AuditEntry) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	makePrivate(dir)
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	auditMu.Lock()
	defer auditMu.Unlock()
	unlock, err := flock.Lock(file+".lock", auditLockWait, nil)
	if err != nil {
		return err
	}
	defer unlock()
	rotErr := rotateAudit(file)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return rotErr
}

// Clip 太长的文本保留开头和结尾。
func Clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head, tail := max*2/5, max*3/5
	h := s[:head]
	for !utf8.ValidString(h) && len(h) > 0 {
		h = h[:len(h)-1]
	}
	t := s[len(s)-tail:]
	for !utf8.ValidString(t) && len(t) > 0 {
		t = t[1:]
	}
	return fmt.Sprintf("%s\n…（中间省略 %d 字节）…\n%s", h, len(s)-len(h)-len(t), t)
}

// NewProvider 按配置创建模型接口。
func NewProvider(c Config) (Provider, error) {
	if c.APIKey == "" {
		return nil, errors.New("还没有设置 AI 模型的 API Key：在「设置 → AI」里填写")
	}
	if c.Model == "" {
		c.Model = DefaultModel(c.Provider)
	}
	if c.Model == "" {
		return nil, errors.New("还没有设置模型名：在「设置 → AI」里填写")
	}
	switch c.Provider {
	case Anthropic, "":
		return newAnthropic(c), nil
	case OpenAI:
		if c.BaseURL == "" {
			return nil, errors.New("OpenAI 兼容接口要填接口地址（如 https://api.deepseek.com/v1）")
		}
		return newOpenAI(c), nil
	}
	return nil, fmt.Errorf("不认识的服务商：%s", c.Provider)
}
