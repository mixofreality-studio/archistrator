package internal_test

import (
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// Crediting a green tip (bench Task 2): an attempt is credited from the FACTS the venue reports about
// the branch, not from whether this one run moved it. A run that committed and then timed out, or a
// run that found the work already done, passes when the branch carries work since the task's base and
// the gate judged its tip green; a run whose tip the gate did not judge passes nothing. The REAL
// delivery Manager walks the todomvc fixture's activity over a throwaway repo (variance_test.go's
// harness); every probe is a read of the attempt ledger or of the dispatches the Manager submitted.

// The SHAs the scripted facts name: fixed 40-hex literals.
const (
	shaBase = "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
	shaH1   = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	shaR1   = "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"
	shaH2   = "a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2"
	shaR2   = "c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2"
	shaT2   = "d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2"
)

// The venue's own diagnostics for the two failures crediting is about (agenticjob's local arm).
const (
	timedOutDiag  = "construction pipeline timed out"
	noCommitsDiag = "run completed but produced no commits on the target branch"
)

// facts is an attested report of a run's work: the base and tip, whether this run advanced the branch,
// whether the branch carries net work since the base (inside the task's edit scope), whether the run
// timed out, and the gate's verdict with the head it judged and the record commit it wrote.
func facts(base, tip string, adv, net, timedOut, green bool, head, record string) *agenticjob.WorkFacts {
	return &agenticjob.WorkFacts{
		Attested: true, AdvancedThisRun: adv, TimedOut: timedOut, BaseSHA: base, TipSHA: tip, NetWorkSinceBase: net,
		NetWorkInTaskScope: true, Gate: &agenticjob.GateFacts{Green: green, HeadSHA: head, RecordSHA: record},
	}
}

// outOfTaskScope is w with its net work reported outside the task's edit scope.
func outOfTaskScope(w *agenticjob.WorkFacts) *agenticjob.WorkFacts {
	w.NetWorkInTaskScope = false
	return w
}

// withWork is a scripted observation carrying the venue's work facts.
func withWork(obs agenticjob.PipelineObservation, w *agenticjob.WorkFacts) agenticjob.PipelineObservation {
	obs.Work = w
	return obs
}

// gaveUp is a scripted agent failure whose diagnostic is the venue's own sentence for it.
func gaveUp(detail string) agenticjob.PipelineObservation {
	obs := failure(&agenticjob.AgentGaveUp{Detail: detail}, true)
	obs.Diagnostic = detail
	return obs
}

// lastPassed polls until the srs task's latest attempt passed.
func lastPassed(a []projectstate.TaskAttempt) bool {
	return len(a) > 0 && a[len(a)-1].Outcome == projectstate.OutcomePassed
}

// outcomes is each attempt's outcome, for a failure message.
func outcomes(attempts []projectstate.TaskAttempt) []projectstate.TaskOutcome {
	out := make([]projectstate.TaskOutcome, len(attempts))
	for i, a := range attempts {
		out[i] = a.Outcome
	}
	return out
}

// wantOutcomes fails the test unless the ledger holds exactly these outcomes, in order.
func wantOutcomes(t *testing.T, attempts []projectstate.TaskAttempt, want ...projectstate.TaskOutcome) {
	t.Helper()
	got := outcomes(attempts)
	if len(got) != len(want) {
		t.Fatalf("the ledger holds outcomes %v (causes %v), want %v", got, causeKinds(attempts), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("the ledger holds outcomes %v (causes %v), want %v", got, causeKinds(attempts), want)
		}
	}
}

// The bench run's case: the attempt committed its work, then timed out. The gate judged the branch
// green at its record, so the attempt is credited, and the ledger says why and from which base.
func TestCredit_CommitThenTimeoutGreenIsCredited(t *testing.T) {
	r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{
		withWork(gaveUp(timedOutDiag), facts(shaBase, shaR1, true, true, true, true, shaH1, shaR1)),
	})
	attempts, _ := r.run(t, lastPassed)
	wantOutcomes(t, attempts, projectstate.OutcomePassed)
	a := attempts[0]
	if !strings.Contains(a.Detail, "credited") || !strings.Contains(a.Detail, "timed out") {
		t.Errorf("the credited attempt's detail = %q, want it to say it was credited and that the run timed out", a.Detail)
	}
	if a.Cause != nil {
		t.Errorf("the credited attempt carries the cause %v", causeKinds(attempts))
	}
	if a.BaseSHA != shaBase {
		t.Errorf("the attempt's base = %q, want %q", a.BaseSHA, shaBase)
	}
}

// A run that timed out with the gate red is not credited: its cause is the recorded run's red check.
func TestCredit_TimeoutRedIsNotCredited(t *testing.T) {
	attempt1 := projectstate.AttemptID(varActivity, projectstate.MethodTask(varTask), 1)
	runs := map[string][][2]string{attempt1: {{"command:build", "pass"}, {"scenario:listManager:x", "fail"}}}
	r := newVarianceRun(t, runs, []agenticjob.PipelineObservation{
		withWork(failure(&agenticjob.GateRed{Checks: []string{"scenario:listManager:x"}}, true),
			facts(shaBase, shaR1, true, true, true, false, shaH1, shaR1)),
		success(),
	})
	attempts, _ := r.run(t, lastPassed)
	wantOutcomes(t, attempts, projectstate.OutcomeFailed, projectstate.OutcomePassed)
	if kinds := causeKinds(attempts); kinds[0] != "gateRed" {
		t.Errorf("the red attempt's cause = %q, want gateRed (%v)", kinds[0], kinds)
	}
}

// A redispatch that finds the work already on the branch commits nothing, and that is not a failure:
// the branch carries work since the base and the gate is green at its record.
func TestCredit_EarlierWorkNoNewCommitGreenIsCredited(t *testing.T) {
	r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{
		withWork(gaveUp(noCommitsDiag), facts(shaBase, shaR1, false, true, false, true, shaH1, shaR1)),
	})
	attempts, _ := r.run(t, lastPassed)
	wantOutcomes(t, attempts, projectstate.OutcomePassed)
}

// No work since the base is still no work, however green the gate: the failure stands as it was.
func TestCredit_NoWorkSinceBaseStaysNoCommits(t *testing.T) {
	r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{
		withWork(gaveUp(noCommitsDiag), facts(shaBase, shaR1, false, false, false, true, shaH1, shaR1)),
		success(),
	})
	attempts, _ := r.run(t, lastPassed)
	if len(attempts) < 1 || attempts[0].Outcome != projectstate.OutcomeFailed {
		t.Fatalf("the ledger holds outcomes %v, want the first attempt failed", outcomes(attempts))
	}
	if !strings.Contains(attempts[0].Detail, noCommitsDiag) {
		t.Errorf("the failed attempt's detail = %q, want it to say the run produced no commits", attempts[0].Detail)
	}
}

// A run that succeeded at a tip the gate never judged passes nothing: it is failed, and the next
// attempt, whose tip is the record of a fresh green gate, is credited.
func TestCredit_TipMovedAfterGateIsNotCreditedUntilRegated(t *testing.T) {
	r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{
		withWork(success(), facts(shaBase, shaT2, true, true, false, true, shaH1, shaR1)),
		withWork(gaveUp(noCommitsDiag), facts(shaBase, shaR2, false, true, false, true, shaT2, shaR2)),
	})
	attempts, _ := r.run(t, lastPassed)
	wantOutcomes(t, attempts, projectstate.OutcomeFailed, projectstate.OutcomePassed)
	if !strings.Contains(attempts[0].Detail, "is not the commit the gate judged") {
		t.Errorf("the demoted attempt's detail = %q, want it to say the tip is not the commit the gate judged", attempts[0].Detail)
	}
}

// The task's base is the one its first attempt measured from: every later dispatch of the task carries
// it, so a redispatch measures net work from the same commit, and the ledger keeps it on each attempt.
func TestCredit_TaskBaseRidesLaterDispatchesAndTheLedger(t *testing.T) {
	r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{
		withWork(gaveUp(noCommitsDiag), facts(shaBase, shaR1, false, false, false, true, shaH1, shaR1)),
		withWork(success(), facts(shaBase, shaR2, true, true, false, true, shaH2, shaR2)),
	})
	var constructs []agenticjob.PipelineSpec
	*r.onSubmit = func(spec agenticjob.PipelineSpec) {
		if spec.DispatchInputs["task_id"] == varTask {
			constructs = append(constructs, spec)
		}
	}
	attempts, _ := r.run(t, lastPassed)
	wantOutcomes(t, attempts, projectstate.OutcomeFailed, projectstate.OutcomePassed)
	if len(constructs) < 2 {
		t.Fatalf("%d construct dispatches of %s were submitted, want 2", len(constructs), varTask)
	}
	if v, ok := taskBaseOf(t, constructs[0]); ok {
		t.Errorf("the first construct dispatch carries a task base %q; no attempt has measured one yet", v)
	}
	if v := taskBaseValue(t, constructs[1]); v != shaBase {
		t.Errorf("the second construct dispatch's task base = %q, want %q", v, shaBase)
	}
	for i, a := range attempts {
		if a.BaseSHA != shaBase {
			t.Errorf("attempt %d's base = %q, want %q", i+1, a.BaseSHA, shaBase)
		}
	}
}

// With no facts (the cloud arm's path), nothing changes: a failure is a failure, a success a success,
// and no dispatch carries a task base.
func TestCredit_ObservationWithoutFactsIsUnchanged(t *testing.T) {
	r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{
		gaveUp(timedOutDiag),
		success(),
	})
	var specs []agenticjob.PipelineSpec
	*r.onSubmit = func(spec agenticjob.PipelineSpec) { specs = append(specs, spec) }
	attempts, _ := r.run(t, lastPassed)
	wantOutcomes(t, attempts, projectstate.OutcomeFailed, projectstate.OutcomePassed)
	for i, spec := range specs {
		if v, ok := taskBaseOf(t, spec); ok {
			t.Errorf("dispatch %d carries a task base %q with no facts reported", i+1, v)
		}
	}
	for i, a := range attempts {
		if a.BaseSHA != "" {
			t.Errorf("attempt %d records the base %q with no facts reported", i+1, a.BaseSHA)
		}
	}
}

// firstResolved polls until the srs task's first attempt is no longer pending.
func firstResolved(a []projectstate.TaskAttempt) bool {
	return len(a) > 0 && a[0].Outcome != projectstate.OutcomePending
}

// The credit decision, row by row, through the REAL walk: each row is one scripted construction job and
// what the ledger must record for the attempt it ran. (The Manager package holds only its generated
// scenario tests, so the decision is held here, black-box, by the attempt it records.)
func TestCredit_DecisionTable(t *testing.T) {
	green := facts(shaBase, shaR1, true, true, false, true, shaH1, shaR1) // covered, with work
	rows := []struct {
		name string
		obs  agenticjob.PipelineObservation
		// passed is the attempt's outcome; credited whether its detail is the credit note; detail a
		// fragment the detail must hold; cause the cause kind it must record ("" for none checked).
		passed, credited bool
		detail, cause    string
	}{
		{
			name:   "TipIsTheGatesRecordWithNoHeadNamed",
			obs:    withWork(gaveUp(noCommitsDiag), facts(shaBase, shaR1, false, true, false, true, "", shaR1)),
			passed: true, credited: true,
		},
		{
			name:   "NoTipAndNoRecordIsNeverCovered",
			obs:    withWork(gaveUp(noCommitsDiag), facts(shaBase, "", false, true, false, true, "", "")),
			detail: noCommitsDiag, cause: "agentGaveUp",
		},
		{
			name: "SucceededWithNoGateIsDemoted",
			obs: withWork(success(), &agenticjob.WorkFacts{
				Attested: true, AdvancedThisRun: true, NetWorkSinceBase: true, BaseSHA: shaBase, TipSHA: shaT2,
			}),
			detail: "is not the commit the gate judged", cause: "unknown",
		},
		{
			// A tip the gate never named keeps the other sentence: it is not the commit the gate judged.
			name:   "SucceededPastTheJudgedHeadSaysSo",
			obs:    withWork(success(), facts(shaBase, shaT2, true, true, false, false, shaH1, "")),
			detail: "the branch tip " + shaT2[:12] + " is not the commit the gate judged (" + shaH1[:12] + ")", cause: "unknown",
		},
		{
			// The gate judged this very tip and found it red: the tip IS the commit the gate judged, so
			// the sentence must not say otherwise.
			name:   "SucceededAtTheJudgedTipWithTheGateRedIsDemoted",
			obs:    withWork(success(), facts(shaBase, shaH1, true, true, false, false, shaH1, "")),
			detail: "the gate did not pin a green verdict to the branch tip " + shaH1[:12], cause: "unknown",
		},
		{
			// Work an earlier attempt left, outside the task's edit scope: that attempt's gate was red on
			// it, and this run's gate judged only its own (empty) diff, so it is not credited.
			name:   "EarlierWorkOutsideTheTaskScopeIsNotCredited",
			obs:    withWork(gaveUp(noCommitsDiag), outOfTaskScope(facts(shaBase, shaR1, false, true, false, true, shaH1, shaR1))),
			detail: noCommitsDiag, cause: "agentGaveUp",
		},
		{
			// This run made the work, so its own edit-scope gate judged it: the task-scope fact is not
			// asked for.
			name:   "WorkThisRunMadeNeedsNoTaskScopeFact",
			obs:    withWork(gaveUp(timedOutDiag), outOfTaskScope(facts(shaBase, shaR1, true, true, true, true, shaH1, shaR1))),
			passed: true, credited: true,
		},
		{
			name:   "SucceededCoveredWithoutWorkStaysPassed",
			obs:    withWork(success(), facts(shaBase, shaR1, false, false, false, true, shaH1, shaR1)),
			passed: true,
		},
		{
			// The walk's observe ladder returns only a succeeded or failed observation, so a cancelled
			// one ends the ladder as its exhaustion failure; creditGreenTip's phase guard is what holds
			// should a cancelled observation with facts ever reach it.
			name: "CancelledWithGreenFactsIsNeverCredited",
			obs: withWork(agenticjob.PipelineObservation{
				Phase: agenticjob.PhaseCancelled, Diagnostic: "the run was cancelled", ReachedModel: true,
			}, green),
		},
		{
			name: "WriteRefusedWithGreenFactsIsNeverCredited",
			obs: withWork(failure(&agenticjob.WriteRefused{Verb: "set-component", Findings: []agenticjob.RefusedFinding{
				{RuleID: "R-1", Severity: "error", Message: "refused"},
			}}, true), green),
			cause: "writeRefused",
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{row.obs})
			attempts, _ := r.run(t, firstResolved)
			if len(attempts) == 0 {
				t.Fatal("the ledger holds no attempt")
			}
			a := attempts[0]
			want := projectstate.OutcomeFailed
			if row.passed {
				want = projectstate.OutcomePassed
			}
			if a.Outcome != want {
				t.Fatalf("the attempt's outcome = %v (cause %v, detail %q), want %v", a.Outcome, causeKinds(attempts[:1]), a.Detail, want)
			}
			if got := strings.HasPrefix(a.Detail, "credited:"); got != row.credited {
				t.Errorf("the attempt's detail %q: credited = %v, want %v", a.Detail, got, row.credited)
			}
			if row.detail != "" && !strings.Contains(a.Detail, row.detail) {
				t.Errorf("the attempt's detail = %q, want it to hold %q", a.Detail, row.detail)
			}
			if row.cause != "" {
				if k := causeKinds(attempts[:1])[0]; k != row.cause {
					t.Errorf("the attempt's cause = %q, want %q", k, row.cause)
				}
			}
		})
	}
}

// A fresh walk over a ledger whose attempts carry bases takes the task's base from the FIRST attempt
// that recorded one, and its first construct dispatch carries it: the base outlives the run that
// measured it. The first walk records two attempts with different bases (and then a host fault, whose
// backoff holds the walk until it is stopped, so the task never passes); the second, a new run over the
// same repo with nothing in memory, must dispatch with the first base.
func TestCredit_ResumeSeedsTheTaskBaseFromTheLedger(t *testing.T) {
	url := varianceRepo(t, nil)
	first := newVarianceRunOn(t, url, []agenticjob.PipelineObservation{
		withWork(gaveUp(noCommitsDiag), facts(shaBase, shaR1, false, false, false, true, shaH1, shaR1)),
		withWork(gaveUp(noCommitsDiag), facts(shaT2, shaR2, false, false, false, true, shaH2, shaR2)),
		failure(hostCause(0), false), failure(hostCause(1), false), failure(hostCause(2), false),
	}, nil)
	attempts, _ := first.run(t, func(a []projectstate.TaskAttempt) bool {
		return len(a) >= 2 && a[1].Outcome != projectstate.OutcomePending
	})
	if len(attempts) < 2 || attempts[0].BaseSHA != shaBase || attempts[1].BaseSHA != shaT2 {
		t.Fatalf("the first walk's ledger = %v, want attempts with the bases %q then %q", attempts, shaBase, shaT2)
	}
	for i, a := range attempts {
		if a.Outcome == projectstate.OutcomePassed {
			t.Fatalf("the first walk passed attempt %d; the resumed walk would dispatch nothing", i+1)
		}
	}
	held := len(attempts)

	second := newVarianceRunOn(t, url, []agenticjob.PipelineObservation{success()}, nil)
	var constructs []agenticjob.PipelineSpec
	*second.onSubmit = func(spec agenticjob.PipelineSpec) {
		if spec.DispatchInputs["task_id"] == varTask {
			constructs = append(constructs, spec)
		}
	}
	// Only the dispatch is probed: what the resumed walk does after it is not this test's.
	second.run(t, func([]projectstate.TaskAttempt) bool { return len(constructs) > 0 })
	if len(constructs) == 0 {
		t.Fatalf("the resumed walk submitted no construct dispatch of %s", varTask)
	}
	if got := taskBaseValue(t, constructs[0]); got != shaBase {
		t.Errorf("the resumed walk's first construct dispatch carries the task base %q, want the first attempt's %q", got, shaBase)
	}
	// The resumed dispatch is the attempt after the ones the ledger holds: the seed ran.
	if got, want := constructs[0].DispatchInputs["revision"], projectstate.AttemptID(varActivity, projectstate.MethodTask(varTask), held+1); got != want {
		t.Errorf("the resumed walk's first construct dispatch runs as %q, want %q", got, want)
	}
}

// taskBaseOf is the task base a dispatch carries, as the contract's PipelineSpec.TaskBaseSHA, and
// whether it carries one. The base is never a dispatch input: the test fails if one rides there, as
// the cloud arm would send it to a workflow that declares no such input.
func taskBaseOf(t *testing.T, spec agenticjob.PipelineSpec) (string, bool) {
	t.Helper()
	if v, ok := spec.DispatchInputs["task_base_sha"]; ok {
		t.Errorf("the dispatch carries the task base %q as a dispatch input; it rides only as PipelineSpec.TaskBaseSHA", v)
	}
	if spec.TaskBaseSHA == nil {
		return "", false
	}
	return *spec.TaskBaseSHA, true
}

// taskBaseValue is the task base a dispatch carries, "" for none.
func taskBaseValue(t *testing.T, spec agenticjob.PipelineSpec) string {
	t.Helper()
	v, _ := taskBaseOf(t, spec)
	return v
}
