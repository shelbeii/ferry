package swtpl

import "testing"

func TestAuditTernaryWithEscapedDollarBrace(t *testing.T) {
	vs := Vars{"flag": "true"}
	got, err := vs.Expand("${flag?prefix $${foo} suffix|fallback}")
	if err != nil {
		t.Fatalf("Expand 失败：%v", err)
	}
	want := "prefix ${foo} suffix"
	if got != want {
		t.Fatalf("含转义 $${...} 的三元表达式展开错误：got %q, want %q", got, want)
	}
	vs["flag"] = "false"
	got2, err := vs.Expand("${flag?prefix $${foo}|other $${bar}}")
	if err != nil {
		t.Fatalf("Expand(false) 失败：%v", err)
	}
	if got2 != "other ${bar}" {
		t.Fatalf("false 分支展开错误：got %q", got2)
	}
}
