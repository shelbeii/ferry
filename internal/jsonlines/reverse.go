// Package jsonlines provides bounded reverse iteration over append-only logs.
package jsonlines

import (
	"bytes"
	"context"
	"io"
)

// Reverse visits non-empty lines newest first. The callback must not keep the
// slice after returning. A false callback stops normally. Cancellation returns
// context.Canceled, including cancellation while visiting the final block.
func Reverse(r io.ReaderAt, size int64, backChunk, backMaxLine int, canceled func() bool, fn func(line []byte) bool) error {
	check := func() error {
		if canceled != nil && canceled() {
			return context.Canceled
		}
		return nil
	}
	buf := make([]byte, 0, backChunk)
	var rest []byte // 右边读过、还没找到行首的那一截
	long := false   // 正在跳过一行太长的：下一个换行右边那截也是它的
	pos := size
	for pos > 0 {
		if err := check(); err != nil {
			return err
		}
		n := int64(backChunk)
		if pos < n {
			n = pos
		}
		pos -= n
		need := int(n) + len(rest)
		if cap(buf) < need {
			buf = make([]byte, 0, need*2)
		}
		data := buf[:need]
		copy(data[n:], rest) // rest 可能就在 buf 开头：copy 处理重叠
		if _, err := r.ReadAt(data[:n], pos); err != nil {
			return err
		}
		end := len(data)
		for i := end - 1; i >= 0; i-- {
			if data[i] != '\n' {
				continue
			}
			line := bytes.TrimSuffix(data[i+1:end], []byte{'\r'})
			end = i
			if long {
				long = false
				continue
			}
			if len(line) == 0 || len(line) > backMaxLine {
				continue
			}
			if err := check(); err != nil {
				return err
			}
			if !fn(line) {
				return check()
			}
		}
		rest = data[:end]
		if len(rest) > backMaxLine {
			rest, long = rest[:0], true
		}
		buf = data
	}
	if err := check(); err != nil {
		return err
	}
	if line := bytes.TrimSuffix(rest, []byte{'\r'}); len(line) > 0 && !long {
		fn(line)
	}
	return check()
}
