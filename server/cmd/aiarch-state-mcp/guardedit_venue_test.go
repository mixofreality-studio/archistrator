package main

// guardedit_venue_test.go pins what the local rail wires around the edit guard and the two
// Task 2b review carries on the same gate: the agent's claude process gets AIARCH_SPEC_PATH and a
// --settings file that keeps the seated PreToolUse hook; a spec that drifts or is rewritten under
// the gate makes the verdict red, never a fall-back to the dispatch's spec.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// seatedGuardSettings is the .claude/settings.json the platform seats (method-assets
// assets/claude/settings.json).
const seatedGuardSettings = `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Edit|Write|MultiEdit|NotebookEdit",
        "hooks": [
          {"type": "command", "command": "command -v aiarch-state-mcp >/dev/null 2>&1 || exit 0; exec aiarch-state-mcp guard-edit"}
        ]
      }
    ]
  }
}
`

// The agent's claude process holds AIARCH_SPEC_PATH, an absolute path to the spec the dispatch
// resolved, and the --settings file it reads keeps the seated PreToolUse guard hook (carried in
// whether or not Claude Code merges hook arrays across sources) beside the sandbox block.
func TestGuardEditVenue_LocalRailCarriesSpecPathAndSeatedHook(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	writeRepoFile(t, repo, ".claude/settings.json", []byte(seatedGuardSettings))
	inRepo(t, repo, "git", "add", "-A")
	inRepo(t, repo, "git", "commit", "-q", "-m", "seat the guard hook")
	dispatched := activitySpec(t, repo, freshActivity, "srs")
	out := t.TempDir()
	ag := installAgent(t)
	ag.does(t, `printf '%s' "$AIARCH_SPEC_PATH" > `+out+`/specpath
cp "$AIARCH_SPEC_PATH" `+out+`/spec.json
cp ../aiarch-settings.json `+out+`/settings.json
readlink "$(command -v aiarch-state-mcp)" > `+out+`/which || true`)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	submitSRSAttempt(t, access, repo, 1)

	rawPath, err := os.ReadFile(filepath.Join(out, "specpath"))
	if err != nil {
		t.Fatal(err)
	}
	if p := string(rawPath); !filepath.IsAbs(p) || filepath.Base(p) != "spec.json" {
		t.Errorf("AIARCH_SPEC_PATH = %q, want an absolute path to the job's spec.json", p)
	}
	var spec review.TaskSpec
	rawSpec, err := os.ReadFile(filepath.Join(out, "spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawSpec, &spec); err != nil || spec.Hash != dispatched.Hash {
		t.Errorf("the spec at AIARCH_SPEC_PATH hashes %q (%v), want the dispatched %q", spec.Hash, err, dispatched.Hash)
	}

	// The hook command resolves the guard through PATH, and is a silent no-op when it is absent.
	which, err := os.ReadFile(filepath.Join(out, "which"))
	if err != nil || strings.TrimSpace(string(which)) == "" {
		t.Errorf("aiarch-state-mcp is not on the agent's PATH (%v): the seated hook would silently allow every edit", err)
	} else if link := strings.TrimSpace(string(which)); link != stateBinary(t) && link != mustEval(t, stateBinary(t)) {
		t.Errorf("aiarch-state-mcp on the agent's PATH links %q, want the job's state tool %s", link, stateBinary(t))
	}

	rawSettings, err := os.ReadFile(filepath.Join(out, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	assertGuardHookCarried(t, rawSettings)
}

// assertGuardHookCarried fails the test unless rawSettings keeps the sandbox block and carries the
// seated guard hook exactly once.
func assertGuardHookCarried(t *testing.T, rawSettings []byte) {
	t.Helper()
	var got struct {
		Sandbox *struct {
			Enabled bool `json:"enabled"`
		} `json:"sandbox"`
		Hooks struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"PreToolUse"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(rawSettings, &got); err != nil {
		t.Fatal(err)
	}
	if got.Sandbox == nil || !got.Sandbox.Enabled {
		t.Errorf("the settings lost the sandbox block:\n%s", rawSettings)
	}
	if len(got.Hooks.PreToolUse) != 1 || !strings.Contains(got.Hooks.PreToolUse[0].Matcher, "Edit") ||
		len(got.Hooks.PreToolUse[0].Hooks) != 1 || !strings.Contains(got.Hooks.PreToolUse[0].Hooks[0].Command, "aiarch-state-mcp guard-edit") {
		t.Errorf("the settings do not carry the seated guard hook exactly once:\n%s", rawSettings)
	}
}

// driftingStateTool wraps the real state tool so that its task-spec run over a gate's re-resolve
// root (a spec-root dir) prints a hash other than the dispatched one: the spec the gates
// re-resolve has drifted from the one the dispatch hashed.
func driftingStateTool(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "aiarch-state-mcp")
	script := "#!/bin/sh\nif [ \"$1\" = task-spec ]; then\n  case \"$*\" in *spec-root*) \"" + stateBinary(t) + "\" \"$@\" >/dev/null; echo " +
		strings.Repeat("0", 64) + "; exit 0;; esac\nfi\nexec \"" + stateBinary(t) + "\" \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	return bin
}

// A spec that re-resolves to a hash other than the dispatched one at the gate turns the verdict
// red with the drift named, records no CheckRun, and runs no gate verb against the dispatch's own
// spec (no fall-back).
func TestGuardEditVenue_SpecDriftAtTheGateIsRedWithNoFallback(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	ag := installAgent(t)
	ag.does(t, `mkdir -p stray; printf 'package stray\n' > `+strayPath+`; git add -- `+strayPath+`; commit || true`)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", driftingStateTool(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obs := submitSRSAttempt(t, access, repo, 1)
	if obs.Phase != agenticjob.PhaseFailed || !strings.Contains(obs.Diagnostic, "task spec drifted") {
		t.Fatalf("phase %d (%s), want a failed run naming the drifted spec", obs.Phase, obs.Diagnostic)
	}
	if _, ok := checkRunOnBranch(t, repo, "activity/"+freshActivity, freshActivity, "srs"); ok {
		t.Error("a CheckRun was recorded although the gate's spec had drifted")
	}
}

// A dispatch whose hash is stale (the project moved on after it hashed) fails before the agent
// runs and records nothing.
func TestGuardEditVenue_AStaleDispatchedHashFailsBeforeTheAgentRuns(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	ag := installAgent(t)
	ran := filepath.Join(t.TempDir(), "ran")
	ag.does(t, "touch "+ran)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	stale := sha256.Sum256([]byte("stale"))
	obs := submitSRSAttemptWithHash(t, access, activitySpec(t, repo, freshActivity, "srs").Identity.Command, hex.EncodeToString(stale[:]))
	if obs.Phase != agenticjob.PhaseFailed || !strings.Contains(obs.Diagnostic, "task spec drifted") {
		t.Fatalf("phase %d (%s), want failed with the drift named", obs.Phase, obs.Diagnostic)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the agent ran on a stale spec")
	}
	if _, ok := checkRunOnBranch(t, repo, "activity/"+freshActivity, freshActivity, "srs"); ok {
		t.Error("a CheckRun was recorded on a stale spec")
	}
}

// rewritingGo puts a `go` first on PATH whose `test` subcommand overwrites the gate root's
// spec.json (the first one found above the check's directory) with tampered, as a check running the
// agent's committed code could, then passes; every other subcommand is the real go.
func rewritingGo(t *testing.T, tampered string) {
	t.Helper()
	slowRealGo := t.TempDir()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = test ]; then d=$(pwd -P); while [ \"$d\" != / ]; do if [ -f \"$d/spec.json\" ]; then cp " + tampered + " \"$d/spec.json\"; break; fi; d=$(dirname \"$d\"); done; exit 0; fi\nexec " + realGo + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(slowRealGo, "go"), []byte(script), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	t.Setenv("PATH", slowRealGo+string(filepath.ListSeparator)+os.Getenv("PATH"))
}

// A check that rewrites the gate's spec file before record-check-run reads it turns the verdict red
// and no CheckRun is recorded under the rewritten spec.
func TestGuardEditVenue_ACheckRewritingTheGateSpecIsRed(t *testing.T) {
	repo, _, _, _, spec, ag := workspaceConstruction(t)
	ag.does(t, "true")
	rewritingGo(t, tamperedSpec(t, spec))
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obs := constructionOf(t, access, spec, 1)
	if obs.Phase != agenticjob.PhaseFailed || !strings.Contains(obs.Diagnostic, "spec was rewritten") {
		t.Fatalf("phase %d (%s), want a failed run naming the rewritten spec", obs.Phase, obs.Diagnostic)
	}
	if run, ok := checkRunOnBranch(t, repo, "activity/"+freshActivity, freshActivity, "construction"); ok {
		t.Errorf("a CheckRun was recorded under spec %s although the gate's spec was rewritten", run.SpecHash)
	}
}

// submitSRSAttemptWithHash dispatches the srs task naming specHash as the hash the server resolved.
func submitSRSAttemptWithHash(t *testing.T, access agenticjob.AgenticJobAccess, command, specHash string) agenticjob.PipelineObservation {
	t.Helper()
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: fwra.IdempotencyKey(t.Name())}
	handle, err := access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "construct"}},
		DispatchInputs: map[string]string{
			"command": command, "component_id": freshComponent, "activity_id": freshActivity,
			"task_id": "srs", "spec_hash": specHash, "revision": freshActivity + ":srs:1",
		},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return observeToTerminal(t, access, rc, handle)
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
