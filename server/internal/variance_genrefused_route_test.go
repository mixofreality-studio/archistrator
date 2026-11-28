package internal_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// attemptsOf is the attempt ledger of one task of the arranged activity, oldest first.
func (r *varianceRun) attemptsOf(t *testing.T, activity, task string) []projectstate.TaskAttempt {
	t.Helper()
	row, err := r.ae.ReadActivityExecution(fwra.Context{Context: context.Background()}, varProject, activity)
	if err != nil {
		return nil
	}
	var out []projectstate.TaskAttempt
	for _, a := range row.Attempts {
		if string(a.Task) == task {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b projectstate.TaskAttempt) int { return a.Attempt - b.Attempt })
	return out
}

// runActivity starts the walk of one activity and stops it (cancelling the workflow) the first time
// done reports true, polled once a virtual minute. resume, when set, is the walk's start position
// (the snapshot a continue-as-new carries), which is how a walk begins past the human review gates.
func (r *varianceRun) runActivity(t *testing.T, activity string, input, resume map[string]any, done func() bool) {
	t.Helper()
	r.started = r.env.Now()
	var poll func()
	poll = func() {
		if done() || r.env.Now().Sub(r.started) > 6*time.Hour { // a walk parked on a human gate would poll for ever
			r.env.CancelWorkflow()
			return
		}
		r.env.RegisterDelayedCallback(poll, time.Minute)
	}
	r.env.RegisterDelayedCallback(poll, time.Minute)
	in := map[string]any{"ProjectID": varProject, "ActivityID": activity, "Activity": input}
	if resume != nil {
		in["Resume"] = resume
	}
	r.env.ExecuteWorkflow("deliveryActivity", in)
}

// serviceActivityInput is the service activity's walk input, with its work tasks before integration
// already passed (walkTaskPassed is 2 in the snapshot's encoding).
func serviceActivityInput(t *testing.T) (activity, resume map[string]any) {
	t.Helper()
	typ, err := json.Marshal(projectstate.ActivityTypeService)
	if err != nil {
		t.Fatal(err)
	}
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview", "construction", "codeReview", "stp", "stpReview"} {
		passed[id] = 2
	}
	return map[string]any{
			"ActivityID": varActivity, "Kind": 2, "ComponentID": "todo-list-access", "Layer": "ResourceAccess", "Type": json.RawMessage(typ),
		},
		map[string]any{"byTask": passed, "produced": map[string]any{"stp": map[string]any{"AttemptID": "C-todo-list-access:stp:1"}}}
}

// refusedPlan is a generation refusal of the component's own test plan, as the generators word it.
func refusedPlan() agenticjob.PipelineObservation {
	return failure(&agenticjob.GenerationRefused{
		Generator: "go tool appgen clients",
		Detail:    "go tool appgen clients failed: exit status 1: methodcheck: decode project.json: test plan: binding \"p2\" arrange[0]: unknown field \"as\"",
	}, true)
}

// planSentBackRounds is how many system-authored send-back rounds the activity holds on the stpReview gate.
func planSentBackRounds(t *testing.T, r *varianceRun) int {
	t.Helper()
	row, err := r.ae.ReadActivityExecution(fwra.Context{Context: context.Background()}, varProject, varActivity)
	if err != nil {
		return 0
	}
	n := 0
	for _, rd := range row.Reviews {
		if string(rd.TaskID) == "stpReview" && rd.Outcome == projectstate.RoundSentBack &&
			slices.ContainsFunc(rd.Verdicts, func(v projectstate.ReviewVerdict) bool { return v.ReviewerRole == "plan-defect-route" }) {
			n++
		}
	}
	return n
}

// ISS-034-3: the generator refusing the component's own TEST PLAN is a defect of an artifact the same
// activity wrote, and the lifecycle already names the gate that re-opens it (integration sendsBackTo
// stpReview). So integration sends the plan back (a system-authored round on stpReview, one refused
// attempt, no re-dispatch of the integration job meanwhile) instead of ending the activity as an
// "upstream" defect or re-dispatching until the budget is gone.
func TestVariance_RefusedTestPlanIsSentBackToTheStpReview(t *testing.T) {
	r := newVarianceRunByTask(t, nil, nil, map[string][]agenticjob.PipelineObservation{
		"integration": {refusedPlan(), success()},
	})
	activity, resume := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.rowFailureOK() || planSentBackRounds(t, r) >= 1 })
	if r.rowFailureOK() {
		t.Fatalf("the activity ended (%v: %s) on a refused test plan instead of sending it back", r.rowFailure(t), r.rowDetail(t))
	}
	integration := r.attemptsOf(t, varActivity, "integration")
	if len(integration) != 1 || causeKinds(integration)[0] != "generationRefused" {
		t.Fatalf("integration attempts %v, want exactly one, refused by the generator", causeKinds(integration))
	}
	if n := planSentBackRounds(t, r); n != 1 {
		t.Errorf("%d system-authored send-back rounds on stpReview, want 1", n)
	}
}

// A refusal that is not of the test plan has no gate to go back to, so it ends the activity at once
// even on a task that carries a send-back route.
func TestVariance_RefusedGenerationOutsideThePlanEndsTheIntegrationAtOnce(t *testing.T) {
	refused := failure(&agenticjob.GenerationRefused{Generator: "make gen-models", Detail: "make gen-models: exit status 2: contract X has no operations"}, true)
	r := newVarianceRunByTask(t, nil, nil, map[string][]agenticjob.PipelineObservation{"integration": {refused, refused, success()}})
	activity, resume := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, resume, r.rowFailureOK)
	if n := len(r.attemptsOf(t, varActivity, "integration")); n != 1 {
		t.Errorf("%d integration attempts, want 1", n)
	}
	if got := r.rowFailure(t); got != projectstate.UpstreamDesignDefect {
		t.Errorf("the activity's failure = %v, want UpstreamDesignDefect", got)
	}
	if d := r.rowDetail(t); !strings.Contains(d, "make gen-models") {
		t.Errorf("the failure detail %q does not name the generator", d)
	}
}
