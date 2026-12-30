package ai

import (
	"fmt"
	"strings"
)

// 对话越来越长：每次请求都会把前面的内容全发过去，费用变高，超过模型的上限还会报错。
// 发给模型之前做精简（存下来的对话和界面上的不变）：
//   - 最近两轮（两句用户的话以来）的内容优先原样保留；
//   - 更早的工具输出保留头尾片段（避免丢失末尾报错）；更早的回复不再带回思考内容（模型只需要当前这轮的）；更早的图片换成一句说明；
//   - 还是太长就省略最早的几轮，并把省略提示并入保留的首条用户消息（避免连续两条 user 消息导致严格 API 报错）；
//   - 即使单轮内发生多步工具调用超长，也会逐步压缩本轮较早的工具输出与历史思考块，保留最近两步的完整现场。

const (
	keepTurns           = 2          // 最近几轮原样保留
	oldResultMax        = 800        // 更早的工具输出保留多少字节（头尾各留一段）
	activeToolMax       = 2000       // 活跃窗口超长时，压缩较早工具输出到多少字节
	contextMax          = 240 * 1024 // 发给模型的内容大约不超过这么多字节
	imageWeight         = 8 * 1024   // 每张图片在上下文预算中的等效字节数（约 2k tokens）
	maxActiveImageBytes = 8 << 20    // 活跃窗口内附带图片的 base64 原始字节上限
)

// compactForModel 返回精简后的副本。
func compactForModel(msgs []Message) []Message {
	cut := cutIndex(msgs)
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := 0; i < cut; i++ {
		m := out[i]
		switch m.Role {
		case "tool":
			if len(m.Text) > oldResultMax {
				m.Text = Clip(m.Text, oldResultMax) + "\n…（早先的输出太长，已省略；需要的话重新查看）"
			}
		case "assistant":
			if len(m.Raw) > 0 && strings.TrimSpace(m.Text) == "" && len(m.Calls) == 0 {
				m.Text = "（无回复内容）"
			}
			m.Raw = nil // 不再带回思考内容，用文字和工具调用重建
		case "user":
			if n := len(m.Images); n > 0 {
				m.Images = nil
				m.Text = strings.TrimSpace(fmt.Sprintf("（这里附过 %d 张图片，为了节省已经省略）\n%s", n, m.Text))
			}
		}
		out[i] = m
	}
	// 还是太长：从最早的一轮开始整轮省略（一轮 = 一句用户的话到下一句之前），至少留最近两轮
	omitted := false
	for size(out) > contextMax {
		first, next := -1, -1
		for i := 0; i < len(out); i++ {
			if out[i].Role != "user" {
				continue
			}
			if first < 0 {
				first = i
			} else {
				next = i
				break
			}
		}
		if next < 0 || next > cutIndex(out) {
			break
		}
		out = out[next:]
		omitted = true
	}
	if omitted && len(out) > 0 && out[0].Role == "user" {
		if !strings.HasPrefix(out[0].Text, omittedNote) {
			if strings.TrimSpace(out[0].Text) == "" {
				out[0].Text = omittedNote
			} else {
				out[0].Text = omittedNote + "\n\n" + out[0].Text
			}
		}
	}
	// 活跃窗口内图片原始体积过大或上下文仍超限：保留最后一条用户消息的图片，省略更早轮次的图片
	if size(out) > contextMax || imageBytes(out) > maxActiveImageBytes {
		lastUser := lastRoleIndex(out, "user")
		for i := 0; i < lastUser; i++ {
			if out[i].Role == "user" && len(out[i].Images) > 0 {
				n := len(out[i].Images)
				out[i].Images = nil
				out[i].Text = strings.TrimSpace(fmt.Sprintf("（这里附过 %d 张图片，为了节省已经省略）\n%s", n, out[i].Text))
			}
		}
	}
	// 单轮或最近两轮内多步工具调用导致仍超限：逐步压缩较早的工具输出与历史思考块
	if size(out) > contextMax {
		compactActiveTools(out, activeToolMax, 2)
	}
	if size(out) > contextMax {
		lastAssistant := lastRoleIndex(out, "assistant")
		for i := 0; i < lastAssistant; i++ {
			if out[i].Role == "assistant" {
				if len(out[i].Raw) > 0 && strings.TrimSpace(out[i].Text) == "" && len(out[i].Calls) == 0 {
					out[i].Text = "（无回复内容）"
				}
				out[i].Raw = nil
			}
		}
	}
	if size(out) > contextMax {
		compactActiveTools(out, oldResultMax, 1)
	}
	return out
}

const omittedNote = "（更早的对话太长，已经省略。需要的信息请重新查看。）"

func compactActiveTools(msgs []Message, limit, keepLast int) {
	kept := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "tool" {
			continue
		}
		if kept < keepLast {
			kept++
			continue
		}
		if len(msgs[i].Text) > limit {
			msgs[i].Text = Clip(msgs[i].Text, limit) + "\n…（本轮早先的输出太长，已压缩；需要的话重新查看）"
		}
	}
}

func lastRoleIndex(msgs []Message, role string) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == role {
			return i
		}
	}
	return -1
}

func cutIndex(msgs []Message) int {
	n := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			n++
			if n == keepTurns {
				return i
			}
		}
	}
	return 0
}

func size(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Text) + len(m.Raw) + len(m.Images)*imageWeight
		for _, c := range m.Calls {
			n += len(c.Input)
		}
	}
	return n
}

func imageBytes(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		for _, im := range m.Images {
			n += len(im.Data)
		}
	}
	return n
}
