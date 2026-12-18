package main

// workfacts_venue_test.go pins what the agentic-job RA reports of a local gated run's work: the net
// work on the activity branch since the task base, the tip the gate judged and its verdict. The RA
// reports facts and decides nothing: a run that timed out is still a failed run, and a run whose agent
// added nothing is still "no commits", whatever the facts say about the work already on the branch.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fwgithub "github.com/mixofreality-studio/archistrator-platform/framework-go-infrastructure-github"
	gh "github.com/mixofreality-studio/archistrator-platform/framework-go-infrastructure-github/testinfra"
	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// submitSRSWith is submitSRSAttempt with extra dispatch inputs on top.
func submitSRSWith(t *testing.T, access agenticjob.AgenticJobAccess, repo string, n int, extra map[string]string) agenticjob.PipelineObservation {
	t.Helper()
	spec := branchSpec(t, repo, n)
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: fwra.IdempotencyKey(t.Name() + "-" + strconv.Itoa(n))}
	inputs := map[string]string{
		"command": spec.Identity.Command, "component_id": freshComponent, "activity_id": freshActivity,
		"task_id": "srs", "spec_hash": spec.Hash, "revision": freshActivity + ":srs:" + strconv.Itoa(n),
	}
	for k, v := range extra {
		inputs[k] = v
	}
	handle, err := access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "construct"}},
		DispatchInputs: inputs,
	})
	if err != nil {
		t.Fatalf("submit attempt %d: %v", n, err)
	}
	return observeToTerminal(t, access, rc, handle)
}

// workAccess is a local executor over repo whose agent is the fake f and whose agent runs are bounded
// by runTimeout. The executor resolves `claude` on PATH when it is built, so f is installed first, and
// the test stops unless the `claude` the executor will find is the fake: never the real CLI.
func workAccess(t *testing.T, repo string, runTimeout time.Duration, f fakeClaude) agenticjob.AgenticJobAccess {
	t.Helper()
	return workAccessOver(t, repo, runTimeout, f, stateBinary(t))
}

// workAccessOver is workAccess whose state tool is stateBin.
func workAccessOver(t *testing.T, repo string, runTimeout time.Duration, f fakeClaude, stateBin string) agenticjob.AgenticJobAccess {
	t.Helper()
	f.install(t)
	bin, err := exec.LookPath("claude")
	if err != nil || !strings.HasPrefix(bin, filepath.Dir(t.TempDir())+string(filepath.Separator)) {
		t.Fatalf("claude resolves to %q (%v), not to the test's fake", bin, err)
	}
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBin, projectstate.StateToolVersion(), runTimeout)
	if err != nil {
		t.Fatal(err)
	}
	return access
}

// branchTip is the activity branch's tip in repo.
func branchTip(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(inRepo(t, repo, "git", "rev-parse", "activity/"+freshActivity))
}

// workOf is the observation's work facts, failing the test when there are none.
func workOf(t *testing.T, obs agenticjob.PipelineObservation) *agenticjob.WorkFacts {
	t.Helper()
	if obs.Work == nil {
		t.Fatalf("phase %d (%s): no work facts", obs.Phase, obs.Diagnostic)
	}
	return obs.Work
}

// An agent that committed its work and then ran out of time leaves a branch the gate judges green: the
// run is reported as the timeout it was, and the facts say the work is there, at the tip the gate judged.
func TestWorkFacts_CommitThenTimeoutIsGreenAtTheTip(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	obs := submitSRSWith(t, workAccess(t, repo, 20*time.Second, fakeClaude{touchState: true, sleepSec: 120, stdout: streamReached}), repo, 1, nil)
	tip := branchTip(t, repo)

	if obs.Phase != agenticjob.PhaseFailed || !strings.Contains(obs.Diagnostic, "timed out") {
		t.Fatalf("phase %d (%s): want the failed run of a timeout", obs.Phase, obs.Diagnostic)
	}
	w := workOf(t, obs)
	if !w.Attested || !w.TimedOut || !w.AdvancedThisRun || !w.NetWorkSinceBase {
		t.Fatalf("work facts %+v: want attested, timed out, advanced and net work", *w)
	}
	if !slices.Contains(w.NetWorkPaths, ".aiarch/state/project.json") {
		t.Errorf("net work paths %v: want the state document the agent touched", w.NetWorkPaths)
	}
	if w.Gate == nil || !w.Gate.Green {
		t.Fatalf("gate %+v: want a green gate", w.Gate)
	}
	if w.TipSHA != tip {
		t.Errorf("tip %s, want the branch tip %s", w.TipSHA, tip)
	}
	if w.TipSHA != w.Gate.HeadSHA && w.TipSHA != w.Gate.RecordSHA {
		t.Errorf("tip %s is neither the judged head %s nor its record %s", w.TipSHA, w.Gate.HeadSHA, w.Gate.RecordSHA)
	}
	if w.Gate.RecordSHA != "" {
		if parent := strings.TrimSpace(inRepo(t, repo, "git", "rev-parse", w.Gate.RecordSHA+"^")); parent != w.Gate.HeadSHA {
			t.Errorf("the record %s sits on %s, not on the judged head %s", w.Gate.RecordSHA, parent, w.Gate.HeadSHA)
		}
	}
}

// A timed-out run whose gate is red is red: the facts never turn a red gate green.
func TestWorkFacts_TimeoutRedIsRed(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	obs := submitSRSWith(t, workAccess(t, repo, 20*time.Second, fakeClaude{breakState: true, sleepSec: 120, stdout: streamReached}), repo, 1, nil)
	w := workOf(t, obs)
	if !w.Attested || !w.TimedOut {
		t.Fatalf("work facts %+v: want attested and timed out", *w)
	}
	if w.Gate == nil || w.Gate.Green {
		t.Fatalf("gate %+v: want a red gate", w.Gate)
	}
}

// An attempt whose agent adds nothing over work an earlier attempt committed is still "no commits" (the
// RA reports the run honestly), but measured from the task base the work is there and the gate is green.
func TestWorkFacts_EarlierWorkCountsWithoutANewCommit(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	obs1 := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{touchState: true, stdout: streamReached}), repo, 1, nil)
	if obs1.Phase != agenticjob.PhaseSucceeded {
		t.Fatalf("attempt 1: phase %d (%s), want success", obs1.Phase, obs1.Diagnostic)
	}
	b := workOf(t, obs1).BaseSHA

	obs2 := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached}), repo, 2, map[string]string{"task_base_sha": b})
	tip := branchTip(t, repo)
	if !strings.Contains(obs2.Diagnostic, "produced no commits on the target branch") {
		t.Errorf("attempt 2 diagnostic %q: want the run reported as no commits", obs2.Diagnostic)
	}
	w := workOf(t, obs2)
	if w.AdvancedThisRun || !w.NetWorkSinceBase || w.BaseSHA != b {
		t.Fatalf("work facts %+v: want no advance this run, net work since base %s", *w, b)
	}
	if !w.NetWorkInTaskScope {
		t.Errorf("work facts %+v: the state document is in every task's scope, want the net work in the task's", *w)
	}
	if w.Gate == nil || !w.Gate.Green {
		t.Fatalf("gate %+v: want a green gate", w.Gate)
	}
	if w.TipSHA != tip {
		t.Errorf("tip %s, want the branch tip %s", w.TipSHA, tip)
	}
}

// A run that does nothing has no net work: the job's generated commit and the gate's CheckRun record
// are the venue's commits, never the agent's work.
func TestWorkFacts_NoWorkSinceBase(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached}), repo, 1, nil)
	w := workOf(t, obs)
	if !w.Attested || w.AdvancedThisRun || w.NetWorkSinceBase || len(w.NetWorkPaths) != 0 {
		t.Fatalf("work facts %+v: want attested, no advance and no net work", *w)
	}
}

// Main's work merged into the branch by the walk's refresh is not the task's work: neither a file the
// branch never touched nor main's own commit to the state document, which the branch's records touch
// too (another task's commit, by an identity that is not the venue's).
func TestWorkFacts_ARefreshFromMainIsNotWork(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	access := workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached})
	obs1 := submitSRSWith(t, access, repo, 1, nil)
	b := workOf(t, obs1).BaseSHA

	writeRepoFile(t, repo, "docs/unrelated-main-change.md", []byte("someone else's work\n"))
	state, err := os.ReadFile(filepath.Join(repo, ".aiarch/state/project.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, repo, ".aiarch/state/project.json", append(state, '\n'))
	inRepo(t, repo, "git", "add", "docs/unrelated-main-change.md", ".aiarch/state/project.json")
	inRepo(t, repo, "git", "-c", "user.name=other", "-c", "user.email=other@example.com", "commit", "-q", "-m", "main moves on")
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: fwra.IdempotencyKey(t.Name() + "-refresh")}
	refresh, err := access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "refresh"}},
		DispatchInputs: map[string]string{
			agenticjob.DispatchInputJobKey: agenticjob.DispatchJobRefresh, "activity_id": freshActivity,
		},
	})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if obs := observeToTerminal(t, access, rc, refresh); obs.Phase != agenticjob.PhaseSucceeded {
		t.Fatalf("the refresh did not succeed: phase %d (%s)", obs.Phase, obs.Diagnostic)
	}

	obs2 := submitSRSWith(t, access, repo, 2, map[string]string{"task_base_sha": b})
	w := workOf(t, obs2)
	if !w.Attested || w.NetWorkSinceBase || len(w.NetWorkPaths) != 0 {
		t.Fatalf("work facts %+v: want attested and no net work, main's changes not counted", *w)
	}
}

// gateWorktreeOf is a shell snippet that sets gw to the gate's fresh worktree of repo ("" while there is
// none): the one worktree of the repo under a gate root.
func gateWorktreeOf(repo string) string {
	return fmt.Sprintf(`gw=$(git -C %q worktree list --porcelain | sed -n 's/^worktree //p' | grep '/aiarch-gate-' | head -n 1)`, repo)
}

// moveBranchOnce is a shell snippet that moves repo's activity branch to a new commit on top of its tip,
// as a process of the agent's uid can while the gates run.
func moveBranchOnce(repo string) string {
	ref := "refs/heads/activity/" + freshActivity
	return fmt.Sprintf(`t=$(git -C %[1]q rev-parse %[2]s); n=$(git -C %[1]q commit-tree "$t^{tree}" -p "$t" -m moved); git -C %[1]q update-ref %[2]s "$n" "$t"`, repo, ref)
}

// noGreenAtTheTip fails the test when the facts would let the tip be credited as green: a green gate
// whose judged head or record is the branch tip, or a record that is not exactly on the judged head.
func noGreenAtTheTip(t *testing.T, repo string, w *agenticjob.WorkFacts) {
	t.Helper()
	if !w.Attested || w.Gate == nil {
		return
	}
	if w.Gate.Green && (w.TipSHA == w.Gate.HeadSHA || w.TipSHA == w.Gate.RecordSHA) {
		t.Errorf("work facts %+v, gate %+v: a green gate is attested at the tip", *w, *w.Gate)
	}
	if w.Gate.RecordSHA != "" {
		if parent := strings.TrimSpace(inRepo(t, repo, "git", "rev-parse", w.Gate.RecordSHA+"^")); parent != w.Gate.HeadSHA {
			t.Errorf("the record %s sits on %s, not on the judged head %s", w.Gate.RecordSHA, parent, w.Gate.HeadSHA)
		}
	}
}

// A file the checks (the agent's code, here a process the agent left running) stage in the gate's
// worktree never rides the CheckRun record onto the branch: the record holds the state document alone.
func TestWorkFacts_AFileStagedDuringTheChecksIsNotRecorded(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	stager := `i=0
while [ $i -lt 1500 ]; do
  ` + gateWorktreeOf(repo) + `
  if [ -n "$gw" ] && [ -d "$gw" ]; then echo planted >"$gw/planted-by-a-check.txt"; git -C "$gw" add planted-by-a-check.txt 2>/dev/null; fi
  i=$((i+1)); sleep 0.02
done
`
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached, leave: stager}), repo, 1, nil)
	w := workOf(t, obs)
	tip := branchTip(t, repo)
	if held := strings.TrimSpace(inRepo(t, repo, "git", "ls-tree", "--name-only", tip, "planted-by-a-check.txt")); held != "" {
		t.Errorf("the branch tip %s holds the file a check staged (facts %+v)", tip, *w)
	}
	// A green gate may be attested at the tip only through a record that is exactly the state document
	// on the judged head.
	if w.Gate != nil && w.Gate.RecordSHA != "" {
		parent := strings.TrimSpace(inRepo(t, repo, "git", "rev-parse", w.Gate.RecordSHA+"^"))
		changed := strings.Fields(inRepo(t, repo, "git", "diff", "--name-only", w.Gate.HeadSHA, w.Gate.RecordSHA))
		if parent != w.Gate.HeadSHA || !slices.Equal(changed, []string{".aiarch/state/project.json"}) {
			t.Errorf("the attested record %s sits on %s (judged head %s) and changes %v, not the state document alone",
				w.Gate.RecordSHA, parent, w.Gate.HeadSHA, changed)
		}
	}
}

// A branch moved after the gate checked its head out, while the checks ran, is not the commit the gate
// judged: no green gate is attested at the tip the record landed on.
func TestWorkFacts_ABranchMovedDuringTheChecksIsNotGreenAtTheTip(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	mover := `i=0
while [ $i -lt 3000 ]; do
  ` + gateWorktreeOf(repo) + `
  if [ -n "$gw" ] && [ -f "$gw/check-results/results.json" ]; then ` + moveBranchOnce(repo) + `; exit 0; fi
  i=$((i+1)); sleep 0.01
done
`
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached, leave: mover}), repo, 1, nil)
	noGreenAtTheTip(t, repo, workOf(t, obs))
}

// A branch moved before the checks ran makes them judge another commit than the edit scope did: the
// verdict is pinned to no one commit, so the facts never call the gate green.
func TestWorkFacts_ABranchMovedBeforeTheChecksIsNotGreen(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	mover := `i=0
while [ $i -lt 3000 ]; do
  ` + gateWorktreeOf(repo) + `
  if [ -n "$gw" ] && [ -d "$gw" ]; then ` + moveBranchOnce(repo) + `; exit 0; fi
  i=$((i+1)); sleep 0.01
done
`
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached, leave: mover}), repo, 1, nil)
	w := workOf(t, obs)
	if w.Gate != nil && w.Gate.Green {
		t.Errorf("work facts %+v, gate %+v: a gate whose branch moved under it is reported green", *w, *w.Gate)
	}
	noGreenAtTheTip(t, repo, w)
}

// A task base the branch does not descend from measures nothing: the facts are unattested.
func TestWorkFacts_ABaseThatIsNotAnAncestorIsUnattested(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	access := workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached})
	// The branch is cut from main at its first dispatch; main then moves on without it.
	submitSRSWith(t, access, repo, 1, nil)
	writeRepoFile(t, repo, "docs/elsewhere.md", []byte("not on the branch\n"))
	inRepo(t, repo, "git", "add", "docs/elsewhere.md")
	inRepo(t, repo, "git", "-c", "user.name=other", "-c", "user.email=other@example.com", "commit", "-q", "-m", "main moves on")
	foreign := strings.TrimSpace(inRepo(t, repo, "git", "rev-parse", "main"))

	obs := submitSRSWith(t, access, repo, 2, map[string]string{"task_base_sha": foreign})
	w := workOf(t, obs)
	if w.Attested || !strings.Contains(w.UnattestedReason, "not an ancestor") {
		t.Fatalf("work facts %+v: want unattested, the base not an ancestor", *w)
	}
}

// A task base that is not a full commit SHA is the caller's misuse, refused before anything runs.
func TestSubmit_MalformedTaskBaseIsContractMisuse(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	spec := activitySpec(t, repo, freshActivity, "srs")
	access := workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached})
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: fwra.IdempotencyKey(t.Name())}
	_, err := access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "construct"}},
		DispatchInputs: map[string]string{
			"command": spec.Identity.Command, "component_id": freshComponent, "activity_id": freshActivity,
			"task_id": "srs", "spec_hash": spec.Hash, "revision": freshActivity + ":srs:1",
			agenticjob.DispatchInputTaskBaseSHA: "zz",
		},
	})
	var raErr *fwra.Error
	if !errors.As(err, &raErr) || raErr.Kind != fwra.ContractMisuse {
		t.Fatalf("submit error %v: want ContractMisuse", err)
	}
}

// The seated workflow declares no task base, and GitHub refuses an undeclared input: the cloud arm
// dispatches without it.
func TestAgenticJob_GitHubDropsTheTaskBase(t *testing.T) {
	var mu sync.Mutex
	var dispatched map[string]string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/99/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"ghs_fake","expires_at":"2999-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("POST /repos/acme/app/actions/workflows/aiarch-construct.yml/dispatches", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Inputs map[string]string `json:"inputs"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		dispatched = body.Inputs
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /repos/acme/app/actions/workflows/aiarch-construct.yml/runs", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		runs := []map[string]any{}
		if dispatched != nil {
			runs = append(runs, map[string]any{"id": 7, "name": fwgithub.RunNamePrefix + dispatched[fwgithub.DispatchInputKeyIdempotency], "status": "queued"})
		}
		out, _ := json.Marshal(map[string]any{"total_count": len(runs), "workflow_runs": runs})
		_, _ = w.Write(out)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	key, err := gh.GenerateAppKeyPEM()
	if err != nil {
		t.Fatal(err)
	}
	app, err := fwgithub.NewAppClient("12345", key, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	access, err := agenticjob.NewGitHubActionsAgenticJobAccess(app, "acme", "app", "aiarch-construct.yml", "main", 99)
	if err != nil {
		t.Fatal(err)
	}
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: fwra.IdempotencyKey(t.Name())}
	if _, err := access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "construct"}},
		DispatchInputs: map[string]string{
			"command": "construct", "task_id": "srs", "spec_hash": "h",
			agenticjob.DispatchInputTaskBaseSHA: strings.Repeat("a", 40),
		},
	}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if dispatched == nil {
		t.Fatal("nothing was dispatched")
	}
	if _, ok := dispatched[agenticjob.DispatchInputTaskBaseSHA]; ok {
		t.Errorf("dispatched inputs %v carry the task base", dispatched)
	}
	if dispatched["task_id"] != "srs" {
		t.Errorf("dispatched inputs %v lost task_id", dispatched)
	}
}

// stateDocAt is the state document at rev in repo, decoded, without its testing state, where a CheckRun
// record lands.
func stateDocAt(t *testing.T, repo, rev string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(inRepo(t, repo, "git", "show", rev+":.aiarch/state/project.json")), &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "testingState")
	return doc
}

// A check that rewrites the state document in the gate's worktree never reaches the record: the record
// is the judged head's document plus the server's CheckRun write, and nothing the check wrote.
func TestWorkFacts_AStateDocRewrittenDuringTheChecksIsNotRecorded(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	// perl -pi, not sed -i: BSD and GNU sed disagree on -i's argument, and a rewrite that silently
	// does nothing would pass this test vacuously. The marker says the rewrite took.
	marker := filepath.Join(t.TempDir(), "rewritten")
	rewriter := `i=0
while [ $i -lt 1500 ]; do
  ` + gateWorktreeOf(repo) + `
  if [ -n "$gw" ] && [ -f "$gw/.aiarch/state/project.json" ]; then
    perl -pi -e 's/"owner": *"[^"]*"/"owner": "injected-by-a-check"/' "$gw/.aiarch/state/project.json" 2>/dev/null
    if grep -q injected-by-a-check "$gw/.aiarch/state/project.json" 2>/dev/null; then : >` + fmt.Sprintf("%q", marker) + `; fi
  fi
  i=$((i+1)); sleep 0.02
done
`
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached, leave: rewriter}), repo, 1, nil)
	w := workOf(t, obs)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the check never rewrote the gate's state document (%v): the case proves nothing", err)
	}
	if w.Gate == nil || w.Gate.RecordSHA == "" {
		t.Fatalf("work facts %+v: want a recorded gate", *w)
	}
	recorded := inRepo(t, repo, "git", "show", w.Gate.RecordSHA+":.aiarch/state/project.json")
	if strings.Contains(recorded, "injected-by-a-check") {
		t.Errorf("the record %s carries what a check wrote into the state document", w.Gate.RecordSHA)
	}
	// The server's record of the same run over an untouched state document, in a repo of its own: the
	// record above must be exactly that, outside the testing state the CheckRun lands in.
	control := bornRepo(t, freshState(t))
	cw := workOf(t, submitSRSWith(t, workAccess(t, control, 10*time.Minute, fakeClaude{stdout: streamReached}), control, 1, nil))
	if cw.Gate == nil || cw.Gate.RecordSHA == "" {
		t.Fatalf("control work facts %+v: want a recorded gate", *cw)
	}
	if want, got := stateDocAt(t, control, cw.Gate.RecordSHA), stateDocAt(t, repo, w.Gate.RecordSHA); !reflect.DeepEqual(want, got) {
		t.Errorf("the record %s differs from the server's record of an untouched state document outside the testing state", w.Gate.RecordSHA)
	}
	if !strings.Contains(recorded, "local-"+freshActivity+":srs:1-") {
		t.Errorf("the record %s holds no CheckRun of this run", w.Gate.RecordSHA)
	}
}

// A branch moved while the record is written is not the judged head any more: the record is never
// committed onto it (compare-and-swap), and no record is attested.
func TestWorkFacts_ABranchMovedWhileRecordingGetsNoRecord(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	mover := `i=0
while [ $i -lt 3000 ]; do
  ` + gateWorktreeOf(repo) + `
  if [ -n "$gw" ] && ls -d "$(dirname "$gw")"/record-* >/dev/null 2>&1; then ` + moveBranchOnce(repo) + `; exit 0; fi
  i=$((i+1)); sleep 0.01
done
`
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached, leave: mover}), repo, 1, nil)
	w := workOf(t, obs)
	if w.Gate == nil || w.Gate.Green || w.Gate.RecordSHA != "" {
		t.Errorf("work facts %+v, gate %+v: want no record and no green gate", *w, w.Gate)
	}
	if committer := strings.TrimSpace(inRepo(t, repo, "git", "log", "-1", "--format=%ce", "activity/"+freshActivity)); committer == "checks@aiarch.invalid" {
		t.Errorf("a record landed on the moved branch")
	}
	if !strings.Contains(obs.Diagnostic, "no longer holds the judged head") {
		t.Errorf("diagnostic %q: want the record refused on a moved branch", obs.Diagnostic)
	}
}

// The checks ran on another commit than the edit scope judged, though the branch is back on the judged
// head when the record lands: only the check that the checks' checkout is the judged head catches it.
func TestWorkFacts_ChecksOnAnotherCommitAreNotGreen(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	ref := "refs/heads/activity/" + freshActivity
	mover := fmt.Sprintf(`i=0
while [ $i -lt 3000 ]; do
  %s
  if [ -n "$gw" ] && [ -d "$gw" ]; then
    t=$(git -C %[2]q rev-parse %[3]s); n=$(git -C %[2]q commit-tree "$t^{tree}" -p "$t" -m moved); git -C %[2]q update-ref %[3]s "$n" "$t"
    j=0
    while [ $j -lt 3000 ]; do
      if [ -f "$gw/check-results/results.json" ]; then git -C %[2]q update-ref %[3]s "$t" "$n"; exit 0; fi
      j=$((j+1)); sleep 0.01
    done
    exit 0
  fi
  i=$((i+1)); sleep 0.01
done
`, gateWorktreeOf(repo), repo, ref)
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached, leave: mover}), repo, 1, nil)
	w := workOf(t, obs)
	if w.Gate == nil || w.Gate.Green {
		t.Errorf("work facts %+v, gate %+v: checks on another commit are reported green", *w, w.Gate)
	}
	noGreenAtTheTip(t, repo, w)
}

// strayInActivityScope is a path inside the activity's edit scope (some task of it may write there)
// that the srs task's own scope, the state directory alone, does not admit.
func strayInActivityScope(t *testing.T, repo string) string {
	t.Helper()
	spec := activitySpec(t, repo, freshActivity, "srs")
	if !spec.EditScope.StateOnly {
		t.Fatalf("the srs task's edit scope %+v is not state-only: the case proves nothing", spec.EditScope)
	}
	for _, c := range spec.ActivityEditScope.Components {
		for _, g := range c.Paths {
			if dir, ok := strings.CutSuffix(g, "/**"); ok && dir != "" && !strings.HasPrefix(dir, "@") && !strings.HasPrefix(dir, ".aiarch/") {
				return dir + "/STRAY.md"
			}
		}
	}
	t.Fatalf("the activity's edit scope %+v has no directory glob", spec.ActivityEditScope)
	return ""
}

// An earlier attempt's commit outside the task's edit scope (inside the activity's, so the activity-level
// check admits it on every later attempt) turned that attempt's gate red. The next attempt adds nothing,
// and its gate, judging only its own empty diff, is green: the net work since the task base holds the
// stray path, and the facts say it is NOT in the task's scope, so it is never credited as the task's.
func TestWorkFacts_EarlierWorkOutsideTheTaskScopeIsNotInIt(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	stray := strayInActivityScope(t, repo)
	obs1 := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{commitFile: stray, stdout: streamReached}), repo, 1, nil)
	if obs1.Phase != agenticjob.PhaseFailed || !strings.Contains(obs1.Diagnostic, "outside the task's edit scope") {
		t.Fatalf("attempt 1: phase %d (%s), want the edit scope red on %s", obs1.Phase, obs1.Diagnostic, stray)
	}
	b := workOf(t, obs1).BaseSHA

	obs2 := submitSRSWith(t, workAccess(t, repo, 10*time.Minute, fakeClaude{stdout: streamReached}), repo, 2, map[string]string{"task_base_sha": b})
	w := workOf(t, obs2)
	if !w.Attested || w.Gate == nil || !w.Gate.Green {
		t.Fatalf("attempt 2: work facts %+v (%s): want an attested green gate, or the case proves nothing", *w, obs2.Diagnostic)
	}
	if w.AdvancedThisRun || !w.NetWorkSinceBase || !slices.Contains(w.NetWorkPaths, stray) {
		t.Fatalf("attempt 2: work facts %+v: want no advance this run and the stray path as net work since %s", *w, b)
	}
	if w.NetWorkInTaskScope {
		t.Errorf("attempt 2: work facts %+v: %s lies outside the srs task's edit scope, and the facts say it is in it", *w, stray)
	}
}

// stateToolWrapping is a state tool that runs taskScope, a shell fragment, for the task-scope
// subcommand ($@ holding its flags, $REAL the real state tool, $MARK a file to write what happened to)
// and is the real state tool for every other subcommand. It returns the tool and the mark file.
func stateToolWrapping(t *testing.T, taskScope string) (bin, mark string) {
	t.Helper()
	dir := t.TempDir()
	bin, mark = filepath.Join(dir, "aiarch-state-mcp"), filepath.Join(dir, "mark")
	script := fmt.Sprintf("#!/bin/sh\nREAL=%q\nMARK=%q\nif [ \"$1\" = task-scope ]; then\nshift\n%s\nfi\nexec \"$REAL\" \"$@\"\n", stateBinary(t), mark, taskScope)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, mark
}

// markOf is what the wrapper wrote to its mark file, failing the test when it never ran: the case
// then proves nothing.
func markOf(t *testing.T, mark string) string {
	t.Helper()
	b, err := os.ReadFile(mark)
	if err != nil {
		t.Fatalf("the wrapped task-scope never ran (%v): the case proves nothing", err)
	}
	return strings.TrimSpace(string(b))
}

// A state tool that predates task-scope does not fail on it: it falls through to the MCP server, which
// reads EOF on the venue's nil stdin and exits 0, printing nothing. That silent exit 0 is not the ack,
// so in-scope net work (the state document) reads as NOT in the task's scope: a stale tool never
// earns credit.
func TestWorkFacts_AStaleStateToolThatExitsZeroWithoutTheAckIsNotInScope(t *testing.T) {
	// The real binary, handed a subcommand it does not know, is exactly a binary that predates task-scope.
	stale, mark := stateToolWrapping(t, `"$REAL" a-subcommand-this-binary-predates "$@"; st=$?; echo "$st" >"$MARK"; exit "$st"`)
	repo := bornRepo(t, freshState(t))
	obs := submitSRSWith(t, workAccessOver(t, repo, 10*time.Minute, fakeClaude{touchState: true, stdout: streamReached}, stale), repo, 1, nil)
	if got := markOf(t, mark); got != "0" {
		t.Fatalf("the stale tool's task-scope exited %s, want the silent 0 of the MCP server's fall-through: the case proves nothing", got)
	}
	w := workOf(t, obs)
	if !w.Attested || w.Gate == nil || !w.Gate.Green || !slices.Contains(w.NetWorkPaths, ".aiarch/state/project.json") {
		t.Fatalf("work facts %+v (%s): want an attested green gate over the state document, or the case proves nothing", *w, obs.Diagnostic)
	}
	if w.NetWorkInTaskScope {
		t.Errorf("work facts %+v: a state tool that exits 0 without the ack is read as in scope", *w)
	}
}

// The spec task-scope judges under is held to the dispatched hash. A tool handed a different, valid
// spec (one that admits every path) in place of the one the gate kept must refuse it, so the stray
// stays out of the task's scope.
func TestWorkFacts_ASpecSwappedForTaskScopeIsNotInScope(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	stray := strayInActivityScope(t, repo)
	held := activitySpec(t, repo, freshActivity, "srs")
	open := held
	open.EditScope = review.SpecEditScope{Extra: []string{"**"}}
	swapped := writeSpecFile(t, open)
	swap := fmt.Sprintf(`for a do
  shift
  if [ "$prev" = --spec ]; then set -- "$@" %q; else set -- "$@" "$a"; fi
  prev=$a
done
"$REAL" task-scope "$@"; st=$?; echo "$st" >"$MARK"; exit "$st"`, swapped)
	bin, mark := stateToolWrapping(t, swap)
	obs := submitSRSWith(t, workAccessOver(t, repo, 10*time.Minute, fakeClaude{commitFile: stray, stdout: streamReached}, bin), repo, 1, nil)
	w := workOf(t, obs)
	if !w.Attested || !slices.Contains(w.NetWorkPaths, stray) {
		t.Fatalf("work facts %+v (%s): want the stray %s as attested net work, or the case proves nothing", *w, obs.Diagnostic, stray)
	}
	if got := markOf(t, mark); got != "2" {
		t.Errorf("task-scope under the swapped spec exited %s, want 2 (refused off the dispatched hash)", got)
	}
	if w.NetWorkInTaskScope {
		t.Errorf("work facts %+v: judged in scope under a spec swapped for one that admits every path", *w)
	}
}

// componentFileInTaskScope is a new file under a directory glob of the construction task's own
// component scope: a non-state path the task may write.
func componentFileInTaskScope(t *testing.T, spec review.TaskSpec) string {
	t.Helper()
	for _, c := range spec.EditScope.Components {
		for _, g := range c.Paths {
			if dir, ok := strings.CutSuffix(g, "/**"); ok && dir != "" && !strings.HasPrefix(dir, "@") && !strings.HasPrefix(dir, ".aiarch/") && !strings.Contains(dir, "*") {
				return dir + "/NOTE.md"
			}
		}
	}
	t.Fatalf("the construction task's edit scope %+v has no directory glob", spec.EditScope)
	return ""
}

// A non-state path under a component glob of the task's scope is in the task's scope: the state tool's
// matcher really admits it, and the venue reads its ack as in scope. (The state document alone would
// pass through the matcher's always-admitted .aiarch/state/** and prove nothing about the globs.) The
// construction checks are red over the bare fixture, which does not matter here: the venue judges the
// net work's scope whatever the gate's verdict, and the Manager reads the two together.
func TestWorkFacts_AComponentPathIsInTheTaskScope(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	spec := activitySpec(t, repo, freshActivity, "construction")
	file := componentFileInTaskScope(t, spec)
	access := workAccess(t, repo, 10*time.Minute, fakeClaude{commitFile: file, stdout: streamReached})
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: fwra.IdempotencyKey(t.Name())}
	handle, err := access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "construct"}},
		DispatchInputs: map[string]string{
			"command": spec.Identity.Command, "component_id": freshComponent, "activity_id": freshActivity,
			"task_id": "construction", "spec_hash": spec.Hash, "revision": freshActivity + ":construction:1",
		},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	obs := observeToTerminal(t, access, rc, handle)
	w := workOf(t, obs)
	if !w.Attested || !w.AdvancedThisRun || !slices.Equal(w.NetWorkPaths, []string{file}) {
		t.Fatalf("work facts %+v (%s): want attested net work of exactly %s, or the case proves nothing", *w, obs.Diagnostic, file)
	}
	if !w.NetWorkInTaskScope {
		t.Errorf("work facts %+v: %s lies under the task's component scope %v, and the facts say it is outside", *w, file, spec.EditScope.Components)
	}
}
