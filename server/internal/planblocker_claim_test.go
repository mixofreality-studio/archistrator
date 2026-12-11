package internal_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"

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

func TestPlanBlocker_DisputedClaimStopsWithoutSpendingAnAttempt(t *testing.T) {
	const rebuttal = "the counter-example answers a [permitted] path refused"
	r := runClaim(t, claimReport(t, rebuttal))
	row := rowOf(t, r, claimReporter)
	if row.FailureReason != projectstate.PlatformGap {
		t.Fatalf("the activity ended %v (%s), want PlatformGap on the disputed claim", row.FailureReason, row.FailureDetail)
	}
	if !strings.Contains(row.FailureDetail, "disputed") {
		t.Errorf("the failure detail %q does not name the disputed claim", row.FailureDetail)
	}
	assertFailedInView(t, r, claimReporter, projectstate.PlatformGap)
	stp := r.attemptsOf(t, claimReporter, "stp")
	if len(stp) != 1 || causeKinds(stp)[0] != "platformGap" {
		t.Fatalf("stp attempts %v, want exactly one, its cause platformGap", causeKinds(stp))
	}
	jobs := 0
	for _, s := range *r.specs {
		if s.DispatchInputs["task_id"] == "stp" {
			jobs++
		}
	}
	if jobs != 1 {
		t.Errorf("%d stp jobs dispatched, want 1: a disputed claim is never retried", jobs)
	}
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
