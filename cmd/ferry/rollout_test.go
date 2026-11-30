package main

import (
	"testing"

	"github.com/captain/ferry/internal/config"
)

func TestRolloutFlags(t *testing.T) {
	o, err := rolloutFlags(map[string]string{"parallel": "true", "on-failure": "continue"})
	if err != nil {
		t.Fatalf("rolloutFlags(--parallel --on-failure continue): %v", err)
	}
	if !o.Parallel || o.Batch != 0 || o.OnFailure != config.OnFailureContinue {
		t.Fatalf("parsed = %+v", o)
	}

	o, err = rolloutFlags(map[string]string{"batch": "all"})
	if err != nil {
		t.Fatalf("rolloutFlags(--batch all): %v", err)
	}
	if !o.Parallel || o.Batch != 0 {
		t.Fatalf("parsed --batch all = %+v", o)
	}

	o, err = rolloutFlags(map[string]string{"batch": "ALL"})
	if err != nil || !o.Parallel {
		t.Fatalf("parsed --batch ALL = %+v, err=%v", o, err)
	}

	o, err = rolloutFlags(map[string]string{"batch": "3", "on-failure": "rollback"})
	if err != nil {
		t.Fatalf("rolloutFlags(--batch 3): %v", err)
	}
	if o.Parallel || o.Batch != 3 || o.OnFailure != config.OnFailureRollback {
		t.Fatalf("parsed --batch 3 = %+v", o)
	}

	if _, err := rolloutFlags(map[string]string{"batch": "0"}); err == nil {
		t.Fatal("expected error for --batch 0")
	}
	if _, err := rolloutFlags(map[string]string{"on-failure": "invalid"}); err == nil {
		t.Fatal("expected error for invalid --on-failure")
	}
}
