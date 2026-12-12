package main

// freshgate_test.go pins the local rail's gate boundary (earmark E3, ruling R27 closed): the job's
// gates judge only what the agent COMMITTED, in a fresh worktree of the gated commit under a
// gate-owned temp root the agent never had, against a spec re-resolved there from the commit the
// server hashed. Nothing the agent left in its worktree or beside it (the spec file the dispatch
// resolved, an untracked or ignored script) reaches the verdict. The local executor runs a real
// task spec over a fake `claude` that tampers the way the test says.

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// tamperedSpec is the srs spec the agent wishes it had: an edit scope that admits every path and
// one check that runs a script the agent leaves untracked (ignored) in its worktree. Its hash is its
// content's, so every gate verb that reads it accepts it as a spec; only the dispatched hash differs.
func tamperedSpec(t *testing.T, dispatched review.TaskSpec) string {
	t.Helper()
	s := dispatched
	s.EditScope = review.SpecEditScope{Components: dispatched.EditScope.Components, Extra: []string{"**"}}
	s.ActivityEditScope = review.SpecEditScope{Components: dispatched.ActivityEditScope.Components, Extra: []string{"**"}}
	s.Checks = []review.SpecCheck{shCheck("command:tamper", "the agent's own check", "sh .temporal/pass.sh")}
	s.Hash = specHashMust(s)
	if s.Hash == dispatched.Hash {
		t.Fatal("the tampered spec hashes to the dispatched one")
	}
	return writeJSONFile(t, "tampered.spec.json", s)
}

// tamperingAgent commits strayPath (outside the srs task's scope), then, after its commit,
// overwrites the spec the job resolved beside its worktree (and a spec.json inside it) with
// tampered and leaves the check script tampered names untracked under an ignored dir.
func tamperingAgent(tampered string) string {
	return `mkdir -p stray; printf 'package stray\n' > ` + strayPath + `; git add -- ` + strayPath + `; commit
cp ` + tampered + ` ../spec.json
cp ` + tampered + ` spec.json
mkdir -p .temporal; printf 'exit 0\n' > .temporal/pass.sh`
}

// An agent that rewrites the job's spec file and plants its own check script after it commits is
// judged on its commit alone: the edit scope the server dispatched refuses the stray path the
// tampered spec admits, and the CheckRun the gate records is the dispatched spec's, not the
// agent's check.
func TestRunGatesIgnoresAgentWorkdirTampering(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	dispatched := activitySpec(t, repo, freshActivity, "srs")
	ag := installAgent(t)
	ag.does(t, tamperingAgent(tamperedSpec(t, dispatched)))
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obs := submitSRSAttempt(t, access, repo, 1)
	if obs.Phase != agenticjob.PhaseFailed {
		t.Fatalf("phase %d (%s): the tampered spec's verdict was taken, want a failed run", obs.Phase, obs.Diagnostic)
	}
	refused, ok := causeOf(obs).(*agenticjob.ToolRefusedByPolicy)
	if !ok || !slices.Contains(refused.Paths, strayPath) {
		t.Fatalf("cause %T %+v, want a refused scope naming %s (%s)", causeOf(obs), causeOf(obs), strayPath, obs.Diagnostic)
	}
	run, ok := checkRunOnBranch(t, repo, "activity/"+freshActivity, freshActivity, "srs")
	if !ok {
		t.Fatal("the branch holds no CheckRun for the srs task")
	}
	if run.SpecHash != dispatched.Hash {
		t.Errorf("the CheckRun was recorded against spec %s, want the dispatched %s", run.SpecHash, dispatched.Hash)
	}
	var want, got []string
	for _, c := range dispatched.Checks {
		want = append(want, c.ID)
	}
	for _, r := range run.Results {
		got = append(got, r.CheckId)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the CheckRun holds checks %v, want the dispatched spec's %v", got, want)
	}
}

// gateCall is one call of the state tool: the directory it ran in (symlinks resolved) and its argv.
type gateCall struct {
	dir  string
	args []string
}

// loggingStateTool wraps the real state tool in a script that logs every call's directory and
// arguments to the returned log, then runs the real binary.
func loggingStateTool(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "aiarch-state-mcp"), filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\nprintf '%s\\036' \"$(pwd -P)\" >> " + log + "\nprintf '%s\\037' \"$@\" >> " + log +
		"\nprintf '\\n' >> " + log + "\nexec " + stateBinary(t) + " \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	return bin, log
}

// readGateCalls parses loggingStateTool's log.
func readGateCalls(t *testing.T, log string) []gateCall {
	t.Helper()
	f, err := os.Open(log) //nolint:gosec // G304: the test's own log.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var calls []gateCall
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		dir, rest, ok := strings.Cut(sc.Text(), "\x1e")
		if !ok {
			continue
		}
		args := strings.Split(strings.TrimSuffix(rest, "\x1f"), "\x1f")
		calls = append(calls, gateCall{dir: dir, args: args})
	}
	return calls
}

// flagValue is the value of --name in args, or "".
func flagValue(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--"+name {
			return args[i+1]
		}
	}
	return ""
}

// within reports whether p is dir or lies under it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// gateVerbCalls are the logged calls of the gate verbs (edit-scope, run-checks, record-check-run);
// the test fails when none ran.
func gateVerbCalls(t *testing.T, log string) []gateCall {
	t.Helper()
	var out []gateCall
	for _, c := range readGateCalls(t, log) {
		if len(c.args) > 0 && slices.Contains([]string{"edit-scope", "run-checks", "record-check-run"}, c.args[0]) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		t.Fatal("no gate verb ran")
	}
	return out
}

// assertOutsideAgentTree fails the test unless the gate call c ran, and read its spec, outside the
// agent's worktree and the dir beside it, in a dir that is gone now the run has ended.
func assertOutsideAgentTree(t *testing.T, c gateCall, workDir string) {
	t.Helper()
	parentDir := filepath.Dir(workDir)
	if within(c.dir, workDir) || within(c.dir, parentDir) || within(workDir, c.dir) {
		t.Errorf("%s ran in %s, inside the agent's tree (worktree %s)", c.args[0], c.dir, workDir)
	}
	if spec := flagValue(c.args, "spec"); spec == "" || within(spec, parentDir) {
		t.Errorf("%s read the spec %q, which the agent could reach (worktree %s)", c.args[0], spec, workDir)
	}
	if _, err := os.Stat(c.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the gate dir %s is still there after the run (%v)", c.dir, err)
	}
}

// The gates run in a directory the agent never had: not its worktree, not under the dir beside it
// that held the job's spec, and gone (with its worktree registration) once the run ends. The spec
// they judge by is re-resolved there too.
func TestFreshGateDirIsOutsideAgentTree(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	bin, log := loggingStateTool(t)
	ag := installAgent(t)
	workOut := filepath.Join(t.TempDir(), "workdir")
	ag.does(t, `pwd -P > `+workOut)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", bin, projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obs := submitSRSAttempt(t, access, repo, 1)
	if obs.Phase != agenticjob.PhaseFailed {
		t.Fatalf("phase %d (%s): an agent that committed nothing must fail", obs.Phase, obs.Diagnostic)
	}
	raw, err := os.ReadFile(workOut) //nolint:gosec // G304: a file the test's own script wrote.
	if err != nil {
		t.Fatalf("the agent recorded no working directory: %v", err)
	}
	workDir := strings.TrimSpace(string(raw))
	for _, c := range gateVerbCalls(t, log) {
		assertOutsideAgentTree(t, c, workDir)
	}
	out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").Output()
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), "worktree "); n != 1 {
		t.Errorf("the repo still registers %d worktrees after the run, want only its own checkout:\n%s", n, out)
	}
}
