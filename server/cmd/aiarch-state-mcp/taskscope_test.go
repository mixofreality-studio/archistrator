package main

// taskscope_test.go pins task-scope's answer: exactly taskScopeAck on stdout with exit 0 when every
// path is in the task's edit scope, and never the ack otherwise. The venue reads only that ack as in
// scope (agenticjob taskScopeOf), so a stale binary's silent exit 0 is out of scope.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
)

// writePathList writes paths NUL-separated to a fresh temp file, the form the venue hands task-scope.
func writePathList(t *testing.T, paths ...string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "paths")
	if err := os.WriteFile(f, []byte(strings.Join(paths, "\x00")), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// taskScope runs task-scope over args and returns what it printed on stdout and its error.
func taskScope(args ...string) (string, error) {
	var out bytes.Buffer
	err := runTaskScope(args, &out)
	return out.String(), err
}

// A non-state path that a component glob admits, beside the state document, is in scope: the matcher
// admits it, and the command says so with exactly the ack line.
func TestTaskScope_AComponentPathIsInScopeAndAcked(t *testing.T) {
	spec := writeSpec(t, componentScope)
	out, err := taskScope("--spec", spec, "--paths", writePathList(t, "server/internal/billing/billing.go", ".aiarch/state/project.json", "server/go.mod"))
	if err != nil {
		t.Fatalf("task-scope: %v, want in scope", err)
	}
	if out != taskScopeAck+"\n" {
		t.Fatalf("stdout %q, want exactly %q", out, taskScopeAck+"\n")
	}
}

// One path outside the scope exits 1, names it, and prints no ack.
func TestTaskScope_APathOutsideExitsOneWithoutTheAck(t *testing.T) {
	spec := writeSpec(t, componentScope)
	out, err := taskScope("--spec", spec, "--paths", writePathList(t, "server/internal/billing/billing.go", "server/internal/other/other.go"))
	wantExit(t, err, 1, "server/internal/other/other.go", "outside the task's edit scope")
	if out != "" {
		t.Fatalf("stdout %q, want nothing", out)
	}
}

// A state-only task admits the state document and nothing else.
func TestTaskScope_StateOnlyAdmitsOnlyState(t *testing.T) {
	spec := writeSpec(t, review.SpecEditScope{StateOnly: true, Extra: []string{"**"}})
	if out, err := taskScope("--spec", spec, "--paths", writePathList(t, ".aiarch/state/project.json")); err != nil || out != taskScopeAck+"\n" {
		t.Fatalf("the state document: %v, stdout %q, want in scope", err, out)
	}
	out, err := taskScope("--spec", spec, "--paths", writePathList(t, "server/main.go"))
	wantExit(t, err, 1, "server/main.go")
	if out != "" {
		t.Fatalf("stdout %q, want nothing", out)
	}
}

// --expect-hash holds the spec to the caller's hash: a different valid spec (one that would admit the
// path) exits 2 and prints no ack; the expected hash judges as usual.
func TestTaskScope_ASpecOffTheExpectedHashExitsTwo(t *testing.T) {
	held := review.TaskSpec{Activity: "C-x", Task: "construction", EditScope: componentScope, ActivityEditScope: componentScope}
	held.Hash = specHashMust(held)
	swapped := writeSpec(t, review.SpecEditScope{Extra: []string{"**"}})
	list := writePathList(t, "server/internal/other/other.go")

	out, err := taskScope("--spec", swapped, "--paths", list, "--expect-hash", held.Hash)
	wantExit(t, err, 2, "--expect-hash")
	if out != "" {
		t.Fatalf("stdout %q, want nothing", out)
	}
	if out, err := taskScope("--spec", writeSpec(t, componentScope), "--paths", writePathList(t, "server/go.mod"), "--expect-hash", held.Hash); err != nil || out != taskScopeAck+"\n" {
		t.Fatalf("the held spec: %v, stdout %q, want in scope", err, out)
	}
}

// A spec edited after task-spec resolved it, a missing flag or an unreadable path list exits 2 and
// prints no ack.
func TestTaskScope_WhatCannotBeJudgedExitsTwoWithoutTheAck(t *testing.T) {
	spec := writeSpec(t, componentScope)
	raw, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	edited := filepath.Join(t.TempDir(), "spec.json")
	if err := os.WriteFile(edited, bytes.Replace(raw, []byte("server/go.mod"), []byte("**"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	list := writePathList(t, "server/internal/other/other.go")
	for name, args := range map[string][]string{
		"an edited spec":  {"--spec", edited, "--paths", list},
		"no path list":    {"--spec", spec},
		"no spec":         {"--paths", list},
		"a missing list":  {"--spec", spec, "--paths", filepath.Join(t.TempDir(), "absent")},
		"an unknown flag": {"--spec", spec, "--paths", list, "--base", "x"},
		"a missing spec":  {"--spec", filepath.Join(t.TempDir(), "absent.json"), "--paths", list},
	} {
		out, err := taskScope(args...)
		var code int
		if err != nil {
			code = exitCodeOf(err)
		}
		if code != 2 || out != "" {
			t.Errorf("%s: exit %d (%v), stdout %q; want exit 2 and no ack", name, code, err, out)
		}
	}
}

// The one-shot dispatcher routes task-scope to the command: it never falls through to the MCP server,
// whose silent exit 0 is what a binary without the subcommand answers.
func TestTaskScope_TheSubcommandIsHandled(t *testing.T) {
	handled, err := runOneShotCommand([]string{"task-scope"})
	if !handled {
		t.Fatal("task-scope was not handled: it would fall through to the MCP server")
	}
	if exitCodeOf(err) != 2 {
		t.Fatalf("task-scope without flags: %v, want exit 2", err)
	}
}
