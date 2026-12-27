package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHandoffVerifyDelegatesAndPreservesRefusal(t *testing.T) {
	d := t.TempDir()
	owner := filepath.Join(d, "owner")
	if err := os.WriteFile(owner, []byte("#!/bin/sh\n[ \"$1\" = verify ] && [ \"$2\" = --plan ] && [ \"$4\" = --bindings ] && [ \"$6\" = --output ] || exit 99\nprintf '%s\\n' '{\"monitor_exit\":3}'\nprintf '%s\\n' private-source-on-stderr >&2\nexit 3\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := handoffVerify(context.Background(), owner, d+"/plan", d+"/bindings", d+"/out")
	if err != nil || r["owner_exit"] != 3 || r["verdict"] != "REFUSED_OR_INCOMPLETE" {
		t.Fatalf("%v %v", r, err)
	}
	if strings.Contains(strings.TrimSpace(r["task_completion"].(string)), "private-source") {
		t.Fatal("stderr disclosed")
	}
	if _, err = handoffVerify(context.Background(), owner, "relative", d+"/bindings", d+"/out"); err == nil {
		t.Fatal("relative input accepted")
	}
	if _, err = handoffVerify(context.Background(), owner, d+"/plan", d+"/bindings", d+"/plan"); err == nil {
		t.Fatal("output replaces input")
	}
	if _, err = handoffVerify(context.Background(), d+"/missing", d+"/plan", d+"/bindings", d+"/out"); err == nil {
		t.Fatal("missing owner claimed supported")
	}
	slowOwner := filepath.Join(d, "slow-owner")
	if err := os.WriteFile(slowOwner, []byte("#!/bin/sh\nsleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	tctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err = handoffVerify(tctx, slowOwner, d+"/plan", d+"/bindings", d+"/out"); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error classification, got %v", err)
	}
}
