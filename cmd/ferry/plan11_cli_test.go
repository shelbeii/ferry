package main

import (
	"testing"

	"github.com/captain/ferry/internal/config"
)

func TestParseRepeatVarFlag(t *testing.T) {
	c, err := parseArgs([]string{"deploy", "prod", "--var", "tag=v1", "--var=env=prod"})
	if err != nil {
		t.Fatal(err)
	}
	vars, err := config.ParseVarFlags(c.flags["var"])
	if err != nil {
		t.Fatal(err)
	}
	if vars["tag"] != "v1" || vars["env"] != "prod" {
		t.Fatalf("--var 重复解析结果错误：%v", vars)
	}
}
