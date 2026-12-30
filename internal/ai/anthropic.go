package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"
)

type anthropicProvider struct {
	client anthropic.Client
	model  string
	effort string
	images bool
}

func newAnthropic(c Config) *anthropicProvider {
	opts := []option.RequestOption{option.WithAPIKey(c.APIKey)}
	if c.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(c.BaseURL))
	}
	return &anthropicProvider{client: anthropic.NewClient(opts...), model: c.Model, effort: c.Effort, images: c.Images}
}

// 这些模型支持服务端的拒绝回退（被安全策略拒绝时由服务端换一个模型接着答）
func supportsFallback(model string) bool {
	for _, p := range []string{"claude-opus-5", "claude-fable-5", "claude-sonnet-5-5"} {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func anthropicMaxTokens(effort string) int64 {
	switch effort {
	case "off", "low":
		return 16384
	case "high":
		return 32768
	case "xhigh", "max":
		return 64000
	default:
		return 24576
	}
}

func schemaRequired(v any) []string {
	switch r := v.(type) {
	case []string:
		return r
	case []any:
		out := make([]string, 0, len(r))
		for _, item := range r {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (p *anthropicProvider) Step(ctx context.Context, system string, msgs []Message, tools []Tool) (Message, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(p.model),
		MaxTokens: anthropicMaxTokens(p.effort),
		System:    []anthropic.BetaTextBlockParam{{Text: system, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()}},
		Messages:  anthropicMessages(msgs, p.model, p.images),
	}
	switch p.effort {
	case "", "on":
	case "off": // 关闭思考
		d := anthropic.NewBetaThinkingConfigDisabledParam()
		params.Thinking = anthropic.BetaThinkingConfigParamUnion{OfDisabled: &d}
	default:
		params.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(p.effort)
	}
	for i, t := range tools {
		props, _ := t.Schema["properties"]
		tp := anthropic.BetaToolParam{
			Name:          t.Name,
			Description:   param.NewOpt(t.Description),
			InputSchema:   anthropic.BetaToolInputSchemaParam{Properties: props, Required: schemaRequired(t.Schema["required"])},
			InputExamples: t.InputExamples,
		}
		// 在最后一个工具定义上放置缓存断点，配合 System 和末尾消息断点实现 3 级 Prompt Caching
		if i == len(tools)-1 {
			tp.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
		}
		params.Tools = append(params.Tools, anthropic.BetaToolUnionParam{OfTool: &tp})
	}
	if supportsFallback(p.model) {
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		params.Fallbacks = anthropic.BetaFallbacksParamUnion{OfDefault: constant.ValueOf[constant.Default]()}
	}
	// 流式：文字和思考内容边生成边交给界面，最后拼成完整的回复
	stream := p.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	var resp anthropic.BetaMessage
	for stream.Next() {
		ev := stream.Current()
		if err := resp.Accumulate(ev); err != nil {
			return Message{}, fmt.Errorf("模型返回的内容不完整：%v", err)
		}
		if ev.Type == "content_block_delta" {
			switch ev.Delta.Type {
			case "text_delta":
				emitDelta(ctx, "delta", ev.Delta.Text)
			case "thinking_delta":
				emitDelta(ctx, "thinking", ev.Delta.Thinking)
			}
		}
	}
	if err := stream.Err(); err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			return Message{}, fmt.Errorf("模型接口返回 %d：%s", apiErr.StatusCode, shortBody(apiErr.RawJSON()))
		}
		return Message{}, fmt.Errorf("请求模型失败：%v", err)
	}
	out := Message{Role: "assistant", Raw: json.RawMessage(resp.RawJSON()), Provider: Anthropic, Model: p.model,
		Usage: &Usage{Input: resp.Usage.InputTokens, CacheRead: resp.Usage.CacheReadInputTokens,
			CacheWrite: resp.Usage.CacheCreationInputTokens, Output: resp.Usage.OutputTokens}}
	var texts []string
	for _, b := range resp.Content {
		switch v := b.AsAny().(type) {
		case anthropic.BetaTextBlock:
			texts = append(texts, v.Text)
		case anthropic.BetaToolUseBlock:
			raw := strings.TrimSpace(v.JSON.Input.Raw())
			tc := ToolCall{ID: v.ID, Name: v.Name, Input: json.RawMessage(raw)}
			if raw == "" {
				tc.Input = json.RawMessage("{}")
				out.Raw = nil
			} else if !json.Valid(tc.Input) {
				safe := Redact(MaskSecretsJSON(convIDFromContext(ctx), raw))
				tc.Input = json.RawMessage("{}")
				tc.ParseError = "参数 JSON 不完整：" + Clip(safe, 200)
				out.Raw = nil
			} else if !isJSONObject(tc.Input) {
				safe := Redact(MaskSecretsJSON(convIDFromContext(ctx), raw))
				tc.Input = json.RawMessage("{}")
				tc.ParseError = "工具参数必须是 JSON 对象：" + Clip(safe, 200)
				out.Raw = nil
			}
			out.Calls = append(out.Calls, tc)
		}
	}
	out.Text = strings.Join(texts, "\n")
	switch resp.StopReason {
	case anthropic.BetaStopReasonRefusal:
		out.Text = strings.TrimSpace(out.Text + "\n（模型拒绝回答这个请求：" + string(resp.StopDetails.Category) + "）")
		out.Calls = nil
		out.Raw = nil
	case anthropic.BetaStopReasonMaxTokens:
		if len(out.Calls) == 0 {
			out.Text += "\n（回答太长被截断了）"
		} else {
			last := &out.Calls[len(out.Calls)-1]
			if last.ParseError == "" {
				last.ParseError = "模型输出达到单次最大长度限制，工具参数可能被截断"
			}
			out.Raw = nil
		}
	}
	return out, nil
}

// anthropicMessages 对话 → Anthropic 的消息。模型自己的回复用原始内容带回（思考内容要原样保留）；
// 连续的工具结果与相邻 user 消息合并以严格维持 user/assistant 交替角色；用户附的图片放在文字前面；
// images 为 false（模型看不了图片）时换成一句说明；tool_use.input 始终保证为合法 JSON 对象。
func anthropicMessages(msgs []Message, model string, images bool) []anthropic.BetaMessageParam {
	var out []anthropic.BetaMessageParam
	var results []anthropic.BetaContentBlockParamUnion
	appendUser := func(blocks ...anthropic.BetaContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if len(out) > 0 && out[len(out)-1].Role == anthropic.BetaMessageParamRoleUser {
			out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			return
		}
		out = append(out, anthropic.NewBetaUserMessage(blocks...))
	}
	flush := func() {
		if len(results) > 0 {
			appendUser(results...)
			results = nil
		}
	}
	for _, m := range msgs {
		switch m.Role {
		case "tool":
			text := m.Text
			if text == "" {
				text = "（没有输出）"
			}
			results = append(results, anthropic.NewBetaToolResultBlock(m.CallID, text, m.IsError))
		case "user":
			flush()
			var blocks []anthropic.BetaContentBlockParamUnion
			text := m.Text
			if len(m.Images) > 0 && !images {
				text = strings.TrimSpace(imagesNote(len(m.Images)) + "\n" + text)
			} else {
				for _, im := range m.Images {
					blocks = append(blocks, anthropic.NewBetaImageBlock(anthropic.BetaBase64ImageSourceParam{
						Data: im.Data, MediaType: anthropic.BetaBase64ImageSourceMediaType(im.Media)}))
				}
			}
			if text != "" || len(blocks) == 0 {
				blocks = append(blocks, anthropic.NewBetaTextBlock(text))
			}
			appendUser(blocks...)
		case "assistant":
			flush()
			if m.Provider == Anthropic && len(m.Raw) > 0 && (m.Model == "" || m.Model == model) && !hasToolCallParseError(m.Calls) {
				var bm anthropic.BetaMessage
				if json.Unmarshal(m.Raw, &bm) == nil && len(bm.Content) > 0 && betaMessageToolInputsValid(&bm) {
					out = append(out, bm.ToParam())
					continue
				}
			}
			var blocks []anthropic.BetaContentBlockParamUnion
			if strings.TrimSpace(m.Text) != "" {
				blocks = append(blocks, anthropic.NewBetaTextBlock(m.Text))
			}
			for _, c := range m.Calls {
				var in map[string]any
				if err := json.Unmarshal(c.Input, &in); err != nil || in == nil {
					in = map[string]any{}
				}
				blocks = append(blocks, anthropic.NewBetaToolUseBlock(c.ID, in, c.Name))
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropic.NewBetaTextBlock("（无回复内容）"))
			}
			out = append(out, anthropic.BetaMessageParam{Role: anthropic.BetaMessageParamRoleAssistant, Content: blocks})
		}
	}
	flush()
	// 在最后一条 user 消息的最后一个块上挂缓存断点，让多步工具循环持续命中历史前缀缓存
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role == anthropic.BetaMessageParamRoleUser && len(out[i].Content) > 0 {
			last := &out[i].Content[len(out[i].Content)-1]
			cc := anthropic.NewBetaCacheControlEphemeralParam()
			switch {
			case last.OfText != nil:
				last.OfText.CacheControl = cc
			case last.OfToolResult != nil:
				last.OfToolResult.CacheControl = cc
			case last.OfImage != nil:
				last.OfImage.CacheControl = cc
			}
			break
		}
	}
	return out
}

// hasToolCallParseError 判断消息里的工具调用是否存在解析/截断错误，避免把不可回放的 Raw 原样发回服务端。
func hasToolCallParseError(calls []ToolCall) bool {
	for _, c := range calls {
		if c.ParseError != "" {
			return true
		}
	}
	return false
}

// betaMessageToolInputsValid 纵深校验 BetaMessage 内所有 tool_use 块的 input 均为合法 JSON 对象，
// 防止旧历史或异常代理响应中的非对象/空 input 经 bm.ToParam() 绕过兜底逻辑触发 HTTP 400。
func betaMessageToolInputsValid(bm *anthropic.BetaMessage) bool {
	for _, b := range bm.Content {
		if v, ok := b.AsAny().(anthropic.BetaToolUseBlock); ok {
			raw := strings.TrimSpace(v.JSON.Input.Raw())
			if raw == "" || !json.Valid([]byte(raw)) || !isJSONObject([]byte(raw)) {
				return false
			}
			if _, ok := v.Input.(map[string]any); !ok {
				return false
			}
		}
	}
	return true
}

// isJSONObject 检查 JSON 字节切片的顶层值是否为合法 JSON 对象（拒绝数组、原始值与 null）。
func isJSONObject(b []byte) bool {
	var obj map[string]json.RawMessage
	return json.Unmarshal(b, &obj) == nil && obj != nil
}

func shortBody(s string) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(s), &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return Clip(strings.TrimSpace(s), 400)
}
