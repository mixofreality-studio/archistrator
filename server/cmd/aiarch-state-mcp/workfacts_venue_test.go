package main

// workfacts_venue_test.go pins what the agentic-job RA reports of a local gated run's work: the net
// work on the activity branch since the task base, the tip the gate judged and its verdict. The RA
// reports facts and decides nothing: a run that timed out is still a failed run, and a run whose agent
// added nothing is still "no commits", whatever the facts say about the work already on the branch.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fwgithub "github.com/mixofreality-studio/archistrator-platform/framework-go-infrastructure-github"
	gh "github.com/mixofreality-studio/archistrator-platform/framework-go-infrastructure-github/testinfra"
	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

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

// workAccess is a local executor over repo whose agent runs are bounded by runTimeout. The executor
// resolves `claude` on PATH when it is built, so the fake agent is installed first.
func workAccess(t *testing.T, repo string, runTimeout time.Duration) agenticjob.AgenticJobAccess {
	t.Helper()
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), runTimeout)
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
	fakeClaude{touchState: true, sleepSec: 120, stdout: streamReached}.install(t)
	obs := submitSRSWith(t, workAccess(t, repo, 20*time.Second), repo, 1, nil)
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
	fakeClaude{breakState: true, sleepSec: 120, stdout: streamReached}.install(t)
	obs := submitSRSWith(t, workAccess(t, repo, 20*time.Second), repo, 1, nil)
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
	fakeClaude{touchState: true, stdout: streamReached}.install(t)
	obs1 := submitSRSWith(t, workAccess(t, repo, 10*time.Minute), repo, 1, nil)
	if obs1.Phase != agenticjob.PhaseSucceeded {
		t.Fatalf("attempt 1: phase %d (%s), want success", obs1.Phase, obs1.Diagnostic)
	}
	b := workOf(t, obs1).BaseSHA

	fakeClaude{stdout: streamReached}.install(t)
	obs2 := submitSRSWith(t, workAccess(t, repo, 10*time.Minute), repo, 2, map[string]string{"task_base_sha": b})
	tip := branchTip(t, repo)
	if !strings.Contains(obs2.Diagnostic, "produced no commits on the target branch") {
		t.Errorf("attempt 2 diagnostic %q: want the run reported as no commits", obs2.Diagnostic)
	}
	w := workOf(t, obs2)
	if w.AdvancedThisRun || !w.NetWorkSinceBase || w.BaseSHA != b {
		t.Fatalf("work facts %+v: want no advance this run, net work since base %s", *w, b)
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
	fakeClaude{stdout: streamReached}.install(t)
	obs := submitSRSWith(t, workAccess(t, repo, 10*time.Minute), repo, 1, nil)
	w := workOf(t, obs)
	if !w.Attested || w.AdvancedThisRun || w.NetWorkSinceBase || len(w.NetWorkPaths) != 0 {
		t.Fatalf("work facts %+v: want attested, no advance and no net work", *w)
	}
}

// Main's work merged into the branch by the walk's refresh is not the task's work.
func TestWorkFacts_ARefreshFromMainIsNotWork(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	fakeClaude{stdout: streamReached}.install(t)
	access := workAccess(t, repo, 10*time.Minute)
	obs1 := submitSRSWith(t, access, repo, 1, nil)
	b := workOf(t, obs1).BaseSHA

	writeRepoFile(t, repo, "docs/unrelated-main-change.md", []byte("someone else's work\n"))
	inRepo(t, repo, "git", "add", "docs/unrelated-main-change.md")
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
	if !w.Attested || w.NetWorkSinceBase || slices.Contains(w.NetWorkPaths, "docs/unrelated-main-change.md") {
		t.Fatalf("work facts %+v: want attested and no net work, main's change not counted", *w)
	}
}

// A task base the branch does not descend from measures nothing: the facts are unattested.
func TestWorkFacts_ABaseThatIsNotAnAncestorIsUnattested(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	fakeClaude{stdout: streamReached}.install(t)
	access := workAccess(t, repo, 10*time.Minute)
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
	fakeClaude{stdout: streamReached}.install(t)
	access := workAccess(t, repo, 10*time.Minute)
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
