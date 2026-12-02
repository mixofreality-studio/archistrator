package main

// gatetimeout_record_venue_test.go pins ISS-040-2 at the venue: a check gate whose bound expires
// after run-checks wrote results.json is a completed red run (run-checks cancels the rest as
// "timeout" and exits 1), not a gate that "could not run".

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// slowTestCheckID is the id the spec gives the `go test` check that slowGoTest slows.
func slowTestCheckID(t *testing.T, spec review.TaskSpec) string {
	t.Helper()
	for _, c := range spec.Checks {
		if len(c.Source.Argv) >= 2 && c.Source.Argv[0] == "go" && c.Source.Argv[1] == "test" && strings.HasPrefix(c.ID, "command:test") {
			return c.ID
		}
	}
	t.Fatalf("the construction spec has no go test command check: %+v", spec.Checks)
	return ""
}

// timedOutAttempt runs one construction attempt whose test check outlives the 90 s gate bound,
// and returns its observation once the gate has settled and its stub processes are gone.
func timedOutAttempt(t *testing.T, access agenticjob.AgenticJobAccess, spec review.TaskSpec, attempt int, gcPid, stubPid string) agenticjob.PipelineObservation {
	t.Helper()
	_ = os.Remove(gcPid)
	_ = os.Remove(stubPid)
	done := make(chan agenticjob.PipelineObservation, 1)
	go func() { done <- constructionOf(t, access, spec, attempt) }()
	gc, stub := readPid(t, gcPid, 80*time.Second), readPid(t, stubPid, 5*time.Second)
	killOnCleanup(t, gc)
	killOnCleanup(t, stub)
	select {
	case obs := <-done:
		if !waitGone(gc, 15*time.Second) || !waitGone(stub, 15*time.Second) {
			t.Errorf("attempt %d left a stub process behind (pids %d, %d)", attempt, gc, stub)
		}
		return obs
	case <-time.After(3 * time.Minute):
		t.Fatal("the gate never settled after its bound")
	}
	return agenticjob.PipelineObservation{}
}

func timedOutFixture(t *testing.T) (repo string, spec review.TaskSpec, access agenticjob.AgenticJobAccess, gcPid, stubPid string) {
	t.Helper()
	repo, _, _, _, spec, ag := workspaceConstruction(t)
	ag.does(t, "true")
	tmp := t.TempDir()
	gcPid, stubPid = filepath.Join(tmp, "gc.pid"), filepath.Join(tmp, "stub.pid")
	slowGoTest(t, gcPid, stubPid)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute,
		agenticjob.WithCheckGateTimeout(90*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return repo, spec, access, gcPid, stubPid
}

// ISS-040-2: RUN-040 lost every gate that timed out after run-checks wrote results.json: no
// CheckRun was recorded, no ProgressFingerprint was earned, and the failure said "the checks could
// not run". Such a gate is a completed red run: it records its CheckRun (the slow check as
// "timeout"), earns a fingerprint, and says it hit its deadline.
func TestGateTimeoutVenue_ATimedOutGateRecordsItsCheckRun(t *testing.T) {
	repo, spec, access, gcPid, stubPid := timedOutFixture(t)
	id := slowTestCheckID(t, spec)
	obs := timedOutAttempt(t, access, spec, 1, gcPid, stubPid)
	if obs.Phase != agenticjob.PhaseFailed {
		t.Fatalf("a gate that timed out did not fail the run: %+v", obs)
	}
	if obs.ProgressFingerprint == nil || *obs.ProgressFingerprint == "" {
		t.Errorf("a timed-out gate earned no ProgressFingerprint: %+v", obs)
	}
	text := obs.Diagnostic + " " + strings.Join(obs.GateFailures, " ")
	if !strings.Contains(text, "deadline") {
		t.Errorf("the failure does not say the gate hit its deadline: %q", text)
	}
	if strings.Contains(text, "could not run") {
		t.Errorf("a completed red run is reported as \"could not run\": %q", text)
	}
	if got := resultOn(t, repo, id); got != "timeout" {
		t.Errorf("%s on the activity branch = %q, want timeout", id, got)
	}
}

// ISS-040-2: RUN-040's identical timed-out attempts earned no fingerprint, so the walk's
// noProgress never fired and it spent 10 identical attempts. Two identical timed-out attempts
// must share one non-empty fingerprint.
func TestGateTimeoutVenue_TwoIdenticalTimedOutAttemptsShareAFingerprint(t *testing.T) {
	_, spec, access, gcPid, stubPid := timedOutFixture(t)
	first := timedOutAttempt(t, access, spec, 1, gcPid, stubPid)
	second := timedOutAttempt(t, access, spec, 2, gcPid, stubPid)
	for i, o := range []agenticjob.PipelineObservation{first, second} {
		if o.ProgressFingerprint == nil || *o.ProgressFingerprint == "" {
			t.Fatalf("attempt %d earned no ProgressFingerprint: %+v", i+1, o)
		}
	}
	if *first.ProgressFingerprint != *second.ProgressFingerprint {
		t.Errorf("identical timed-out attempts differ: %q vs %q", *first.ProgressFingerprint, *second.ProgressFingerprint)
	}
}
