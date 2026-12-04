package main

import (
	"errors"
	"reflect"
	"testing"
)

func TestSplitTargets(t *testing.T) {
	got := splitTargets(" prod-a , prod-b,prod-a,, staging , ")
	want := []string{"prod-a", "prod-b", "staging"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitTargets = %v, want %v", got, want)
	}
	if single := splitTargets("prod"); !reflect.DeepEqual(single, []string{"prod"}) {
		t.Fatalf("single = %v", single)
	}
	if empty := splitTargets(" , "); len(empty) != 0 {
		t.Fatalf("empty = %v", empty)
	}
}

func TestRunMultiTargetsPreservesOrderAndErrors(t *testing.T) {
	targets := []string{"web-1", "web-2", "web-3"}
	res := runMultiTargets(targets, 2, func(target string) (string, error) {
		if target == "web-2" {
			return "", errors.New("connection refused")
		}
		return "ok:" + target, nil
	})
	if len(res) != 3 {
		t.Fatalf("len = %d, want 3", len(res))
	}
	if !res[0].OK || res[0].Target != "web-1" || res[0].Data != "ok:web-1" {
		t.Fatalf("res[0] = %+v", res[0])
	}
	if res[1].OK || res[1].Target != "web-2" || res[1].Error != "connection refused" {
		t.Fatalf("res[1] = %+v", res[1])
	}
	if !res[2].OK || res[2].Target != "web-3" || res[2].Data != "ok:web-3" {
		t.Fatalf("res[2] = %+v", res[2])
	}
}

func TestPlan17FlagsParsing(t *testing.T) {
	c, err := parseArgs([]string{"prod", "8080", "--local-port", "18080", "--host", "127.0.0.1"})
	if err != nil {
		t.Fatalf("parseArgs local-port failed: %v", err)
	}
	if c.flags["local-port"] != "18080" || c.flags["host"] != "127.0.0.1" {
		t.Fatalf("unexpected flags: %+v", c.flags)
	}

	c2, err := parseArgs([]string{"search", "prod", "/etc", "--q", "nginx", "--mode", "content", "--depth", "5", "--limit", "50", "--as-sudo"})
	if err != nil {
		t.Fatalf("parseArgs search failed: %v", err)
	}
	if c2.flags["q"] != "nginx" || c2.flags["mode"] != "content" || c2.flags["depth"] != "5" || c2.flags["limit"] != "50" || !c2.has("as-sudo") {
		t.Fatalf("unexpected search flags: %+v", c2.flags)
	}
}
