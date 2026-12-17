package internal_test

import (
	"context"
	"strings"
	"testing"
	"time"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// The task base is per ROUND of the task: a pass ends the round, and a task run again after it passed
// (a send-back, a restage, a re-open) measures its work from where the new round begins. Kept, the old
// base would count the passed round's own commits as work, and a redispatch that did nothing would be
// credited. The venue is modelled faithfully on the dispatch input: given a task base it measures from
// that base (and finds the passed round's commits there); given none it measures from the run's own
// worktree base (shaT2 here), and finds nothing.

// roundFacts is the venue's report of a no-op run, measured from the dispatch's task base when it names
// one, else from the run's own worktree base.
func roundFacts(spec agenticjob.PipelineSpec, tip, head string) *agenticjob.WorkFacts {
	if b := spec.DispatchInputs[agenticjob.DispatchInputTaskBaseSHA]; b != "" {
		return facts(b, tip, false, true, false, true, head, tip)
	}
	return facts(shaT2, tip, false, false, false, true, head, tip)
}

// Construction passes, a plan blocker re-opens the design, and the passed construction is restaged.
// Its redispatch does nothing: with the gate green, the branch still holds nothing since the new
// round began, so the attempt fails as the no-op it is and is not credited from the passed round's
// commits.
func TestVariance_ARestagedTaskIsNotCreditedWithItsPassedRoundsWork(t *testing.T) {
	// TestRestage_FreshRunRestagesAPassThatPredatesTheDesignsReopen's arrangement: integration's plan
	// defect re-opens the plan, and the stp's redraft reports a blocker its own design owns, which
	// re-opens the design and restages the construction that passed against it.
	ref := pbRef(t, pbBlockingRecall, "todo-list-access", isOwnDesign)
	main := projectstate.NewGitLocalProjectStateAccess(varianceRepo(t, nil))
	proj, err := main.ReadProject(fwra.Context{Context: context.Background()}, varProject)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := projectstate.PlanHoleDigests(&proj, []string{pdContract})
	if err != nil {
		t.Fatal(err)
	}
	blocker := pbReport(ref, "sendBackToDesign", map[string]any{"component": "todoListAccess"})
	blocker["revision"], blocker["id"] = varActivity+":stp:2", varActivity+":stp:2:todoListAccess"
	url := branchRepo(t, varActivity, currentPlans(t, pbBlockingRecall), map[string]any{
		"checkRuns": []map[string]any{pdRun(1)}, "planDefects": []map[string]any{pdReport(1, baseline)},
		"planBlockers": []map[string]any{blocker},
	})
	byTask := map[string][]agenticjob.PipelineObservation{
		"integration": {pdRedAttempt()},
		"stp":         {success(), failure(&agenticjob.GateRed{Checks: []string{"rule:tp:todoListAccess"}}, true)},
		"construction": {
			withWork(success(), facts(shaBase, shaR1, true, true, false, true, shaH1, shaR1)),
			{}, // the restaged no-op, answered from the dispatch it gets (roundFacts)
			success(),
		},
	}
	r := newVarianceRunOn(t, url, nil, byTask)
	var constructs []agenticjob.PipelineSpec
	*r.onSubmit = func(spec agenticjob.PipelineSpec) {
		if spec.DispatchInputs["task_id"] != "construction" {
			return
		}
		constructs = append(constructs, spec)
		if len(constructs) == 2 {
			byTask["construction"][0] = withWork(gaveUp(noCommitsDiag), roundFacts(spec, shaR2, shaH2))
		}
	}
	activity, _ := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, nil, func() bool {
		c := r.attemptsOf(t, varActivity, "construction")
		return r.rowFailureOK() || (len(c) >= 2 && c[1].Outcome != projectstate.OutcomePending)
	})
	construction := r.attemptsOf(t, varActivity, "construction")
	if len(construction) < 2 || construction[0].Outcome != projectstate.OutcomePassed {
		t.Fatalf("construction attempts %v (causes %v, failure %v: %s): the case needs a pass and a restaged redispatch",
			outcomes(construction), causeKinds(construction), r.rowFailure(t), r.rowDetail(t))
	}
	if len(constructs) < 2 {
		t.Fatalf("%d construct dispatches were submitted, want the pass and its restage", len(constructs))
	}
	if v, ok := constructs[1].DispatchInputs[agenticjob.DispatchInputTaskBaseSHA]; ok {
		t.Errorf("the restaged dispatch carries the passed round's task base %q; a new round measures its own", v)
	}
	again := construction[1]
	if again.Outcome != projectstate.OutcomeFailed {
		t.Fatalf("the restaged no-op attempt is %v (detail %q), want failed: it was credited with the passed round's work", again.Outcome, again.Detail)
	}
	if !strings.Contains(again.Detail, "produced no commits on the target branch") || strings.HasPrefix(again.Detail, "credited:") {
		t.Errorf("the restaged no-op attempt's detail = %q, want the venue's no-commits failure", again.Detail)
	}
}

// A walk seeded from the ledger scopes the base to the task's current round too: the base it seeds is
// the first one recorded AFTER the task's last pass, and none when nothing was recorded since. The first
// walk passes srs (bases recorded); the second, re-opening srsReview, must dispatch srs with no base and
// fail its no-op (recording the new round's base, shaT2); the third, re-opening it again, must seed that
// new base, not the passed round's.
func TestCredit_ResumeSeedsOnlyTheCurrentRoundsBase(t *testing.T) {
	url := varianceRepo(t, nil)
	first := newVarianceRunOn(t, url, []agenticjob.PipelineObservation{
		withWork(gaveUp(noCommitsDiag), facts(shaBase, shaR1, false, false, false, true, shaH1, shaR1)),
		withWork(success(), facts(shaBase, shaR2, true, true, false, true, shaH2, shaR2)),
	}, nil)
	attempts, _ := first.run(t, lastPassed)
	wantOutcomes(t, attempts, projectstate.OutcomeFailed, projectstate.OutcomePassed)
	if attempts[0].BaseSHA != shaBase || attempts[1].BaseSHA != shaBase {
		t.Fatalf("the first walk's bases = %q, %q, want %q on both", attempts[0].BaseSHA, attempts[1].BaseSHA, shaBase)
	}

	activity, _ := serviceActivityInput(t)
	reopen := map[string]any{"ProjectID": varProject, "ActivityID": varActivity, "Activity": activity,
		"Reopen": map[string]any{"TaskID": "srsReview", "Feedback": map[string]any{"notes": "the requirements changed"}}}

	// The second walk: the round after the pass. Its first dispatch is answered from what it carries;
	// the next is a host fault, which holds the walk.
	script := []agenticjob.PipelineObservation{{}, failure(hostCause(0), false), failure(hostCause(1), false)}
	second := newVarianceRunOn(t, url, script, nil)
	var srs2 []agenticjob.PipelineSpec
	*second.onSubmit = func(spec agenticjob.PipelineSpec) {
		if spec.DispatchInputs["task_id"] != varTask {
			return
		}
		srs2 = append(srs2, spec)
		if len(srs2) == 1 {
			script[0] = withWork(gaveUp(noCommitsDiag), roundFacts(spec, shaR1, shaH1))
		}
	}
	runWith(t, second, varProject+":activity:"+varActivity+":round-2", reopen, func() bool {
		a := second.attempts(t)
		return (len(a) >= 3 && a[2].Outcome != projectstate.OutcomePending) || second.env.Now().Sub(second.started) > 2*time.Hour
	})
	if len(srs2) == 0 {
		t.Fatalf("the re-opened walk dispatched no %s", varTask)
	}
	if v, ok := srs2[0].DispatchInputs[agenticjob.DispatchInputTaskBaseSHA]; ok {
		t.Errorf("the re-opened walk's first dispatch carries the task base %q, seeded from before the pass", v)
	}
	attempts = second.attempts(t)
	if len(attempts) < 3 || attempts[2].Outcome != projectstate.OutcomeFailed || attempts[2].BaseSHA != shaT2 {
		t.Fatalf("the re-opened walk's ledger = %v (details %q), want attempt 3 failed with the new round's base %q",
			outcomes(attempts), details(attempts), shaT2)
	}

	// The third walk: still the same round (nothing passed since), seeded from the ledger.
	if got := firstSRSDispatch(t, url, reopen).DispatchInputs[agenticjob.DispatchInputTaskBaseSHA]; got != shaT2 {
		t.Errorf("the resumed walk's first dispatch carries the task base %q, want the current round's %q", got, shaT2)
	}
}

// firstSRSDispatch walks the activity afresh over url with the input in (a host fault holds it) and
// returns its first srs dispatch.
func firstSRSDispatch(t *testing.T, url string, in map[string]any) agenticjob.PipelineSpec {
	t.Helper()
	r := newVarianceRunOn(t, url, []agenticjob.PipelineObservation{failure(hostCause(2), false)}, nil)
	var srs []agenticjob.PipelineSpec
	*r.onSubmit = func(spec agenticjob.PipelineSpec) {
		if spec.DispatchInputs["task_id"] == varTask {
			srs = append(srs, spec)
		}
	}
	runWith(t, r, varProject+":activity:"+varActivity+":resumed", in, func() bool {
		return len(srs) > 0 || r.env.Now().Sub(r.started) > 2*time.Hour
	})
	if len(srs) == 0 {
		t.Fatalf("the resumed walk dispatched no %s", varTask)
	}
	return srs[0]
}

// details is each attempt's detail, for a failure message.
func details(attempts []projectstate.TaskAttempt) []string {
	out := make([]string, len(attempts))
	for i, a := range attempts {
		out[i] = a.Detail
	}
	return out
}
