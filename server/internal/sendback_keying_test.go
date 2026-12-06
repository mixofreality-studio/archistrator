package internal_test

import (
	"strings"
	"testing"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// Preflight F-16: the stp's lifecycle carries a send-back route since Task 5.5 (stp.sendsBackTo
// designReview), and only an admitted plan blocker may take it. The two generic send-back paths are
// keyed to the route that re-opens a TEST PLAN (integration's): a generation refusal of the plan in the
// stp does not re-open the detailed design; it ends the activity as the design defect it is.
func TestGenerationRefused_StpDoesNotRoute(t *testing.T) {
	r := newVarianceRunOn(t, varianceRepo(t, nil), nil, map[string][]agenticjob.PipelineObservation{
		"stp": {refusedPlan(), success()},
	})
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, r.rowFailureOK)
	if n := systemSendBacks(t, r, "designReview"); n != 0 {
		t.Fatalf("%d system send-back rounds on designReview: an stp's generation refusal re-opened the design", n)
	}
	if got := r.rowFailure(t); got != projectstate.UpstreamDesignDefect {
		t.Fatalf("the activity's failure = %v (%s), want UpstreamDesignDefect", got, r.rowDetail(t))
	}
	if stp := r.attemptsOf(t, varActivity, "stp"); len(stp) != 1 || causeKinds(stp)[0] != "generationRefused" {
		t.Errorf("stp attempts %v, want the one refused attempt", causeKinds(stp))
	}
}

// Task 5.6 ended a write refusal another component's detailed design owns ("serviceContracts.<c′>")
// as not routed. SPEC §9 routes it: RouteByOwner re-opens c′'s design review on its own activity
// (ReopenPeerDesign) and parks this task, spending no attempt.
func TestVariance_WriteRefusedByAPeerContractIsRoutedToItsDesignReview(t *testing.T) {
	r := newVarianceRun(t, nil, []agenticjob.PipelineObservation{failure(refusedBy("serviceContracts.messageBus"), true), success()})
	var reopened []map[string]any
	r.env.SetOnChildWorkflowStartedListener(func(info *workflow.Info, _ workflow.Context, args converter.EncodedValues) {
		var in map[string]any
		if err := args.Get(&in); err == nil && info.WorkflowExecution.ID == varProject+":activity:C-message-bus" {
			reopened = append(reopened, in)
		}
	})
	attempts, _ := r.run(t, func([]projectstate.TaskAttempt) bool { return r.settled() || len(reopened) > 0 })
	if len(attempts) != 1 || *r.jobs != 1 {
		t.Fatalf("%d attempts %v, %d jobs: the refused attempt is recorded once and nothing is retried meanwhile", len(attempts), causeKinds(attempts), *r.jobs)
	}
	if got := r.rowFailure(t); got == projectstate.UpstreamDesignDefect {
		t.Fatalf("the activity ended UpstreamDesignDefect, so the refusal was not routed: %s", r.rowDetail(t))
	}
	if len(reopened) != 1 {
		t.Fatalf("%d walks of C-message-bus were started, want the one re-open", len(reopened))
	}
	reopen, _ := reopened[0]["Reopen"].(map[string]any)
	if reopen == nil || reopen["TaskID"] != "designReview" {
		t.Fatalf("the re-open = %v, want the bus's designReview re-armed", reopened[0]["Reopen"])
	}
	fb, _ := reopen["Feedback"].(map[string]any)
	marker := "[write refusal " + projectstate.AttemptID(varActivity, projectstate.MethodTask(varTask), 1) + "]"
	if fb == nil || !strings.Contains(fmtAny(fb["notes"]), marker) || !strings.Contains(fmtAny(fb["notes"]), "RULE-1: finding 1 is wrong") {
		t.Errorf("the re-open's feedback does not carry the refusal: %v", reopen["Feedback"])
	}
}
