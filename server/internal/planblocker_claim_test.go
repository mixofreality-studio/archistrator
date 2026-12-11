package internal_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// RUN-050 F3: an stp's claim that a DISC finding of its own plan has no honest fill is re-judged by the
// Manager over the plan the report offered, as the verb judged it. The fixture's witness meets the
// claim, so it stands only disputed: a disputed claim stops the activity as a platform gap on its first
// report, spending no attempt, and an undisputed one is refused (an ordinary red).

const claimReporter = "C-list-manager"

// claimReport is list-manager's report claiming its first Separate pair has no honest fill, offering the
// platform witness with the pair answered alike, disputed by dispute ("" for none).
func claimReport(t *testing.T, dispute string) map[string]any {
	t.Helper()
	const key = "listManager"
	p, _, err := methodcheck.DecodeProject(pbDoc(t, noMutation))
	if err != nil {
		t.Fatal(err)
	}
	obs, err := testplan.Obligations(p, key)
	if err != nil {
		t.Fatal(err)
	}
	var sp testplan.Separate
	for _, o := range obs {
		if s, ok := o.(testplan.Separate); ok {
			sp = s
			break
		}
	}
	w, err := testplan.Witness(p, key)
	if err != nil || sp.A == "" {
		t.Fatalf("no witness or no Separate for %s (%v): the case proves nothing", key, err)
	}
	w.Holes[testplan.ExpectHole(sp.B, sp.From)] = w.Holes[testplan.ExpectHole(sp.A, sp.From)]
	raw, err := w.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	ref := ""
	for _, f := range testplan.Check(p, key, raw, testplan.CheckOptions{}) {
		if h, ok := f.At().(testplan.HoleLocus); ok && f.Code == testplan.CodeDiscSeparateFill {
			ref = f.Code + "@hole " + string(h.Hole)
			break
		}
	}
	if ref == "" {
		t.Fatal("the altered witness raises no DISC/separate: the case proves nothing")
	}
	var plan any
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	report := pbReportOf(claimReporter, key, ref, "platformStop", map[string]any{"capability": "as the report stamped it"})
	report["plan"] = plan
	if dispute != "" {
		report["dispute"] = dispute
	}
	return report
}

// runClaim walks list-manager with report on its branch, the stp failing once.
func runClaim(t *testing.T, report map[string]any) *varianceRun {
	t.Helper()
	r := newVarianceRunOn(t, committedRepo(t, claimReporter, noMutation, map[string]any{"planBlockers": []map[string]any{report}}), nil, stpRed())
	r.runActivity(t, claimReporter, listManagerInput(t), pastDesignReviewOf(claimReporter), func() bool {
		return rowOf(t, r, claimReporter).FailureReason != projectstate.FailureReasonUnknown ||
			len(r.attemptsOf(t, claimReporter, "stp")) >= 2 || r.env.Now().Sub(r.started) > 5*time.Minute
	})
	return r
}

// A dispute goes up the repeated-plan-defect ladder (RUN-056): the first re-opens the component's own
// design, an escalation round on designReview carrying the counter-example and the rebuttal, and the stp is
// dispatched again after the design's round; it never stops the activity.
func TestPlanBlocker_DisputedClaimReopensTheDesignFirst(t *testing.T) {
	const rebuttal = "the counter-example answers a [permitted] path refused"
	r := runClaimAttempts(t, 2, claimReport(t, rebuttal))
	row := rowOf(t, r, claimReporter)
	if row.FailureReason != projectstate.FailureReasonUnknown {
		t.Fatalf("the activity ended %v (%s) on a first dispute, want the design re-opened", row.FailureReason, row.FailureDetail)
	}
	escalations := 0
	for _, rd := range row.Reviews {
		if string(rd.TaskID) != "designReview" || rd.Outcome != projectstate.RoundSentBack {
			continue
		}
		for _, v := range rd.Verdicts {
			if v.ReviewerRole == projectstate.PlanDefectEscalationRole {
				escalations++
				if !strings.Contains(v.Summary, rebuttal) || !strings.Contains(v.Summary, "counter-example") {
					t.Errorf("the design send-back does not carry the counter-example and the rebuttal: %s", v.Summary)
				}
			}
		}
	}
	if escalations != 1 {
		t.Fatalf("%d escalation rounds on designReview, want 1", escalations)
	}
	if stp := r.attemptsOf(t, claimReporter, "stp"); len(stp) < 2 {
		t.Errorf("stp attempts %v: the stp is dispatched again after the design's round", causeKinds(stp))
	}
}

// A dispute repeated after the design was re-opened for it is the platform's: the activity stops as a
// platform gap, reads failed in the project view, and the stop spends no attempt of its own.
func TestPlanBlocker_DisputeAfterTheDesignRoundStopsOnThePlatform(t *testing.T) {
	const rebuttal = "the counter-example answers a [permitted] path refused"
	first := claimReport(t, rebuttal)
	second := claimReport(t, rebuttal)
	rev := claimReporter + ":stp:2"
	second["revision"], second["id"] = rev, rev+":listManager"
	r := runClaimAttempts(t, 3, first, second)
	row := rowOf(t, r, claimReporter)
	if row.FailureReason != projectstate.PlatformGap {
		t.Fatalf("the activity ended %v (%s), want PlatformGap on the repeated dispute", row.FailureReason, row.FailureDetail)
	}
	assertFailedInView(t, r, claimReporter, projectstate.PlatformGap)
	stp := r.attemptsOf(t, claimReporter, "stp")
	if len(stp) != 2 || causeKinds(stp)[1] != "platformGap" {
		t.Fatalf("stp attempts %v, want two, the second's cause platformGap", causeKinds(stp))
	}
}

// runClaimAttempts walks list-manager with reports on its branch, the stp failing reds times.
func runClaimAttempts(t *testing.T, reds int, reports ...map[string]any) *varianceRun {
	t.Helper()
	var red []agenticjob.PipelineObservation
	for range reds {
		red = append(red, failure(&agenticjob.GateRed{Checks: []string{"rule:tp:listManager"}}, true))
	}
	r := newVarianceRunOn(t, committedRepo(t, claimReporter, noMutation, map[string]any{"planBlockers": reports}), nil,
		map[string][]agenticjob.PipelineObservation{"stp": red})
	r.runActivity(t, claimReporter, listManagerInput(t), pastDesignReviewOf(claimReporter), func() bool {
		return rowOf(t, r, claimReporter).FailureReason != projectstate.FailureReasonUnknown ||
			len(r.attemptsOf(t, claimReporter, "stp")) >= len(reports)+1 || r.env.Now().Sub(r.started) > 5*time.Minute
	})
	return r
}

func TestPlanBlocker_UndisputedClaimTheWitnessMeetsIsRefused(t *testing.T) {
	r := runClaim(t, claimReport(t, ""))
	stp := r.attemptsOf(t, claimReporter, "stp")
	if len(stp) == 0 || !strings.Contains(stp[0].Detail, "the plan blocker report was refused") || !strings.Contains(stp[0].Detail, "counter-example") {
		t.Fatalf("the undisputed claim was not refused with its counter-example: %+v", stp)
	}
	if got := rowOf(t, r, claimReporter).FailureReason; got == projectstate.PlatformGap {
		t.Errorf("the undisputed claim stopped the activity as a platform gap")
	}
}
