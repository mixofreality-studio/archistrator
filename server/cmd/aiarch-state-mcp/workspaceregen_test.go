package main

// workspaceregen_test.go pins ruling C end to end over the real local gate: the module
// regenerations a project declares run in the gate, outside the agent, and what they write is
// committed by the job onto the activity branch (the own repo's and the workspace repo's) before
// the edit scope and the checks judge the moved head. The fake agent never writes a regenerated
// file itself: whatever lands, the gate's regeneration wrote.

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
)

// regenState is the workspace fixture's state declaring the project's own regeneration (ownArgv, in
// the module dir ".") and plat's (platArgv, in lib); an empty argv declares none.
func regenState(t *testing.T, ownScript, platScript string) []byte {
	t.Helper()
	return regenStateArgv(t, ownScript, platScript, func(script string) []string { return []string{"sh", "-c", script} })
}

// regenStateArgv is regenState with the declared argv built from each script by argv.
func regenStateArgv(t *testing.T, ownScript, platScript string, argv func(script string) []string) []byte {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(workspaceState(t, platRepos, wsOwned), &top); err != nil {
		t.Fatal(err)
	}
	decl := func(dir, script string) json.RawMessage {
		raw, err := json.Marshal([]map[string]any{{"dir": dir, "argv": argv(script)}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if ownScript != "" {
		top["regenerate"] = decl(".", ownScript)
	}
	if platScript != "" {
		top["workspaceRepos"] = json.RawMessage(`[{"id":"plat","relPath":"../plat","regenerate":` + string(decl("lib", platScript)) + `}]`)
	}
	state, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// regenFixture is the construction fixture over regenState, and the spec it derives.
func regenFixture(t *testing.T, ownScript, platScript string) (repo, plat string, access agenticjob.AgenticJobAccess, spec review.TaskSpec, ag agent) {
	t.Helper()
	ag = installAgent(t)
	repo, plat, _, access = workspaceFixtureOf(t, regenState(t, ownScript, platScript))
	spec = activitySpec(t, repo, freshActivity, "construction")
	return repo, plat, access, spec, ag
}

// The agent's edit is committed by itself; the regeneration's output is committed by the job, as
// its own `aiarch: module regeneration` commit on the activity branch of each repo it wrote in, and
// the checks run over the branch holding it.
func TestRegenerationIsRunByTheGateAndItsOutputCommittedOnTheBranch(t *testing.T) {
	repo, plat, access, spec, ag := regenFixture(t, "printf 'regenerated\\n' > go.sum", "printf 'package lib\\n\\nfunc Regen() {}\\n' > regen.go")
	if len(spec.Regenerate) != 2 {
		t.Fatalf("the spec carries %d regenerations, want the own repo's and plat's: %+v", len(spec.Regenerate), spec.Regenerate)
	}
	if !slices.Contains(globsOf(spec), "go.sum") && !slices.ContainsFunc(globsOf(spec), func(g string) bool { return strings.HasSuffix(g, "go.sum") }) {
		t.Fatalf("the fixture's scope does not admit go.sum: %v", globsOf(spec))
	}
	// The agent only edits plat's lib; neither regenerated file exists until the gate runs.
	ag.does(t, `printf 'package lib\n\nfunc A() {}\n' > "$PLAT/lib/a.go"; git -C "$PLAT" add lib/a.go; (cd "$PLAT" && commit)`)
	obs := constructionOf(t, access, spec, 1)

	branch := "activity/" + freshActivity
	if got := gitOut(t, repo, "show", branch+":go.sum"); got != "regenerated" {
		t.Errorf("the own repo's regeneration output is not on the activity branch: %q (run: %s)", got, obs.Diagnostic)
	}
	// The job's own CheckRun record commits after it, so the regeneration commit is on the branch
	// but is not its tip.
	if got := gitOut(t, repo, "log", "--format=%s", branch); !strings.Contains(got, "aiarch: module regeneration for "+branch) {
		t.Errorf("the own repo's branch holds no job regeneration commit: %q", got)
	}
	if got := gitOut(t, plat, "show", branch+":lib/regen.go"); !strings.Contains(got, "func Regen()") {
		t.Errorf("plat's regeneration output is not on its activity branch: %q (run: %s)", got, obs.Diagnostic)
	}
	if got := gitOut(t, plat, "log", "--format=%s", branch, "-1"); !strings.HasPrefix(got, "aiarch: module regeneration for "+branch) {
		t.Errorf("plat's tip is not the job's regeneration commit: %q", got)
	}
	if got := gitOut(t, plat, "show", branch+":lib/a.go"); !strings.Contains(got, "func A()") {
		t.Errorf("the regeneration commit displaced the agent's own commit: %q", got)
	}
	// The checks judged the moved head: the checks over plat's lib saw the regenerated file.
	if got := resultOn(t, repo, "command:build-ws-plat-lib"); got != "pass" {
		t.Errorf("check build-ws-plat-lib over the regenerated branch: %q, want pass (run: %s)", got, obs.Diagnostic)
	}
}

// What the regeneration writes is judged by the edit scope like any change on the branch: output
// outside the task's scope is refused and named, not waved through because the job wrote it.
func TestRegenerationOutputIsJudgedByTheEditScope(t *testing.T) {
	_, _, access, spec, ag := regenFixture(t, "mkdir -p stray && printf 'x\\n' > stray/out.txt", "")
	ag.does(t, `printf 'package lib\n\nfunc A() {}\n' > "$PLAT/lib/a.go"; git -C "$PLAT" add lib/a.go; (cd "$PLAT" && commit)`)
	obs := constructionOf(t, access, spec, 1)
	if obs.Phase != agenticjob.PhaseFailed || !strings.Contains(obs.Diagnostic, "stray/out.txt") {
		t.Fatalf("regeneration output outside the scope was not refused by name: %+v", obs)
	}
}

// A regeneration that fails fails the run, naming it, and commits nothing: the branch keeps only
// the agent's own commits.
func TestAFailingRegenerationFailsTheRunAndCommitsNothing(t *testing.T) {
	repo, plat, access, spec, ag := regenFixture(t, "printf 'half\\n' > go.sum; echo boom-from-regen >&2; exit 3", "")
	ag.does(t, `printf 'package lib\n\nfunc A() {}\n' > "$PLAT/lib/a.go"; git -C "$PLAT" add lib/a.go; (cd "$PLAT" && commit)`)
	obs := constructionOf(t, access, spec, 1)
	if obs.Phase != agenticjob.PhaseFailed || !strings.Contains(obs.Diagnostic, "module regeneration") || !strings.Contains(obs.Diagnostic, "boom-from-regen") {
		t.Fatalf("a failing regeneration did not fail the run with its output: %+v", obs)
	}
	branch := "activity/" + freshActivity
	for name, dir := range map[string]string{"own": repo, "plat": plat} {
		if got := gitOut(t, dir, "log", "--format=%s", branch); strings.Contains(got, "aiarch: module regeneration") {
			t.Errorf("%s: a failed regeneration was committed: %q", name, got)
		}
	}
	if got := gitOut(t, repo, "show", branch+":go.sum"); strings.Contains(got, "half") {
		t.Errorf("the failed regeneration's partial output is on the branch: %q", got)
	}
}

// A regeneration's binary is a bare command name resolved on the server's own PATH. One named by a
// path would resolve inside a worktree the agent writes, so the job refuses the run at dispatch,
// naming it, and nothing the agent wrote runs.
func TestRegenerationNamedByAPathIsRefusedAtDispatch(t *testing.T) {
	for name, bin := range map[string]string{"relative path": "./gen.sh", "parent path": "../gen.sh", "absolute path": "/bin/sh", "not on PATH": "no-such-regen-tool-xyz"} {
		t.Run(name, func(t *testing.T) {
			ag := installAgent(t)
			state := regenStateArgv(t, "", "printf 'ran\\n' > ran.txt", func(script string) []string { return []string{bin, "-c", script} })
			repo, _, _, access := workspaceFixtureOf(t, state)
			spec := activitySpec(t, repo, freshActivity, "construction")
			ag.does(t, `printf '#!/bin/sh\nprintf ran > ran.txt\n' > "$PLAT/lib/gen.sh"; chmod +x "$PLAT/lib/gen.sh"; git -C "$PLAT" add lib/gen.sh; (cd "$PLAT" && commit)`)
			obs := constructionOf(t, access, spec, 1)
			if obs.Phase != agenticjob.PhaseFailed || !strings.Contains(obs.Diagnostic, "launch refused") || !strings.Contains(obs.Diagnostic, bin) {
				t.Fatalf("a regeneration launching %q was not refused by name: %+v", bin, obs)
			}
		})
	}
}
