package main

// launcherbins_test.go pins that the binaries the local executor launches are absolute, so neither
// can ever be exec'd relative to a worktree the agent controls.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// A claude found only through a relative PATH entry is refused as not found: the dispatch fails
// before spawning anything, naming the relative path.
func TestLocalExecRefusesARelativeClaude(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	ran := filepath.Join(t.TempDir(), "ran")
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "bin", "claude"), []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	bin := stateBinary(t)
	t.Setenv("PATH", "bin"+string(filepath.ListSeparator)+pathWithout(t, "claude"))
	t.Chdir(cwd)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", bin, projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	spec := branchSpec(t, repo, 1)
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: "relative-claude"}
	_, err = access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "construct"}},
		DispatchInputs: map[string]string{
			"command": spec.Identity.Command, "component_id": freshComponent, "activity_id": freshActivity,
			"task_id": "srs", "spec_hash": spec.Hash, "revision": freshActivity + ":srs:1",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "failed to start claude subprocess") {
		t.Fatalf("submit err = %v, want a refusal to start claude", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("a relative claude was exec'd")
	}
}

// A relative state tool path is made absolute at construction: the agent's worktree is not where
// it resolves.
func TestLocalExecAcceptsARelativeStateToolAsAbsolute(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	bin := stateBinary(t)
	t.Chdir(filepath.Dir(bin))
	if _, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", "./"+filepath.Base(bin), projectstate.StateToolVersion(), 10*time.Minute); err != nil {
		t.Fatalf("a relative state tool path that exists must be accepted (made absolute): %v", err)
	}
}
