package jsonlines

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestReverseCancelAndNormalLimit(t *testing.T) {
	for _, chunk := range []int{2, 64} {
		for _, src := range []string{"", "first", "first\r\nsecond\nthird\n"} {
			for _, stop := range []bool{true, false} {
				calls := 0
				err := Reverse(strings.NewReader(src), int64(len(src)), chunk, 32,
					func() bool { return src == "" || calls == 1 },
					func([]byte) bool { calls++; return !stop })
				if !errors.Is(err, context.Canceled) || calls > 1 {
					t.Fatalf("chunk=%d src=%q stop=%t visits=%d err=%v", chunk, src, stop, calls, err)
				}
			}
		}
		const src = "first\r\nsecond\nthird\n"
		var rows []string
		err := Reverse(strings.NewReader(src), int64(len(src)), chunk, 32, func() bool { return false }, func(line []byte) bool {
			rows = append(rows, string(line))
			return len(rows) < 2
		})
		if err != nil || strings.Join(rows, ",") != "third,second" {
			t.Fatalf("正常提前结束 %q %v", rows, err)
		}
	}
}
