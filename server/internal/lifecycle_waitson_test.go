package internal_test

import (
	"context"
	"slices"
	"testing"
	"time"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// Task 5.5's lifecycle (method-assets): construction CONSUMES the design (dependsOn designReview)
// and WAITS ON the plan's review (waitsOn stpReview), an ordering-only edge. The walk and the derived
// task view schedule by both; a re-open restages every passed task that consumes the re-opened pair,
// following dependsOn alone. The REAL walk of the todomvc fixture's todo-list-access service activity.

// firstPassedRound is when gate's first passed round was decided, if it was.
func firstPassedRound(t *testing.T, r *varianceRun, gate string) (time.Time, bool) {
	t.Helper()
	row, err := r.ae.ReadActivityExecution(fwra.Context{Context: context.Background()}, varProject, varActivity)
	if err != nil {
		return time.Time{}, false
	}
	var first time.Time
	for _, rd := range row.Reviews {
		decided, perr := time.Parse(time.RFC3339Nano, rd.DecidedAt)
		if string(rd.TaskID) == gate && rd.Outcome == projectstate.RoundPassed && perr == nil && (first.IsZero() || decided.Before(first)) {
			first = decided
		}
	}
	return first, !first.IsZero()
}

// The stp's first job fails for the agent and is re-dispatched; construction, ready by its input since
// the design review passed, still does not start until the plan's review has passed (waitsOn).
func TestWaitsOn_ConstructionStaysLockedUntilStpReviewPasses(t *testing.T) {
	r := newVarianceRunOn(t, varianceRepo(t, nil), nil, map[string][]agenticjob.PipelineObservation{
		"stp": {failure(&agenticjob.AgentGaveUp{Detail: "gave up"}, true), success()},
	})
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool {
		return r.rowFailureOK() || len(r.attemptsOf(t, varActivity, "construction")) > 0 || r.env.Now().Sub(r.started) > time.Hour
	})
	construction := r.attemptsOf(t, varActivity, "construction")
	if len(construction) == 0 || construction[0].StartedAt == nil {
		t.Fatalf("construction never started (stp %v, failure %v)", causeKinds(r.attemptsOf(t, varActivity, "stp")), r.rowFailure(t))
	}
	if stp := r.attemptsOf(t, varActivity, "stp"); len(stp) < 2 {
		t.Fatalf("stp attempts %v, want the agent's miss and its redispatch", causeKinds(stp))
	}
	passed, ok := firstPassedRound(t, r, "stpReview")
	if !ok {
		t.Fatalf("construction started at %v with stpReview never passed", construction[0].StartedAt)
	}
	if construction[0].StartedAt.Before(passed) {
		t.Errorf("construction started at %v, before stpReview passed at %v", construction[0].StartedAt, passed)
	}
}

// The derived task view locks construction behind the plan's review too, and carries the edge: the
// walk passes the requirements and the design on its own, the stp's generation is refused (the
// activity ends), and construction reads locked with waitsOn [stpReview], not pending.
func TestWaitsOn_TheViewLocksConstructionBehindTheTestPlanReview(t *testing.T) {
	refused := failure(&agenticjob.GenerationRefused{Generator: "make gen-models", Detail: "make gen-models: exit status 2: contract X has no operations"}, true)
	r := newVarianceRunOn(t, varianceRepo(t, nil), nil, map[string][]agenticjob.PipelineObservation{"stp": {refused}})
	activity, _ := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, nil, r.rowFailureOK)
	view, err := r.mgr.QueryActivityView(viewCtx(), varProject, varActivity)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]delivery.ActivityTaskState{}
	var construction delivery.ActivityTaskView
	for _, task := range view.Tasks {
		states[task.ID] = task.State
		if task.ID == "construction" {
			construction = task
		}
	}
	if states["designReview"] != delivery.ActivityTaskPassed {
		t.Fatalf("designReview reads %q, want passed: the case proves nothing (states %v)", states["designReview"], states)
	}
	if construction.State != delivery.ActivityTaskLocked {
		t.Errorf("construction reads %q with designReview passed and stpReview %q, want locked", construction.State, states["stpReview"])
	}
	if !slices.Equal(construction.WaitsOn, []string{"stpReview"}) || !slices.Equal(construction.DependsOn, []string{"designReview"}) {
		t.Errorf("construction's edges = dependsOn %v, waitsOn %v", construction.DependsOn, construction.WaitsOn)
	}
	if n := len(r.attemptsOf(t, varActivity, "construction")); n != 0 {
		t.Errorf("%d construction attempts behind an unreviewed plan", n)
	}
}

// Chained send-backs (the 5.5 engine contract): integration reports a plan defect, so stpReview
// re-opens; the stp's redraft then reports a blocker its own design owns, so designReview re-opens.
// Construction and codeReview had passed and consume the design, so they are restaged and run again
// after the design's round; they do not consume the plan, so the first re-open leaves them alone.
func TestRestage_ChainedSendBackRepensConstructionAndCodeReview(t *testing.T) {
	url := chainedRepo(t)
	r := newVarianceRunOn(t, url, nil, map[string][]agenticjob.PipelineObservation{
		"integration": {pdRedAttempt()},
		"stp":         {failure(&agenticjob.GateRed{Checks: []string{"rule:tp:todoListAccess"}}, true)},
	})
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview", "stp", "stpReview", "construction", "codeReview"} {
		passed[id] = 2
	}
	activity, _ := serviceActivityInput(t)
	resume := map[string]any{"byTask": passed, "produced": map[string]any{
		"detailedDesign": map[string]any{"AttemptID": varActivity + ":detailedDesign:1"},
		"stp":            map[string]any{"AttemptID": varActivity + ":stp:0"},
		"construction":   map[string]any{"AttemptID": varActivity + ":construction:0"},
	}}
	r.runActivity(t, varActivity, activity, resume, func() bool {
		_, judged := firstPassedRound(t, r, "codeReview")
		return r.rowFailureOK() || judged || r.env.Now().Sub(r.started) > 2*time.Hour
	})
	if r.rowFailureOK() {
		t.Fatalf("the activity ended (%v: %s)", r.rowFailure(t), r.rowDetail(t))
	}
	if n := systemSendBacks(t, r, "stpReview"); n != 1 {
		t.Fatalf("%d system send-backs on stpReview, want integration's one", n)
	}
	if n := systemSendBacks(t, r, "designReview"); n != 1 {
		t.Fatalf("%d system send-backs on designReview, want the stp's one", n)
	}
	designBack := lastSendBackDecided(t, r, "designReview")
	construction := r.attemptsOf(t, varActivity, "construction")
	if len(construction) == 0 || construction[0].StartedAt == nil || construction[0].StartedAt.Before(designBack) {
		t.Fatalf("construction attempts %v: the passed construction was not restaged after the design's re-open at %v", causeKinds(construction), designBack)
	}
	if judged, ok := firstPassedRound(t, r, "codeReview"); !ok || judged.Before(designBack) {
		t.Errorf("codeReview was not judged again after the design's re-open (passed %v, ok %v)", judged, ok)
	}
}

// lastSendBackDecided is when gate's latest send-back round was decided.
func lastSendBackDecided(t *testing.T, r *varianceRun, gate string) time.Time {
	t.Helper()
	row, err := r.ae.ReadActivityExecution(fwra.Context{Context: context.Background()}, varProject, varActivity)
	if err != nil {
		t.Fatal(err)
	}
	var last time.Time
	for _, rd := range row.Reviews {
		decided, perr := time.Parse(time.RFC3339Nano, rd.DecidedAt)
		if string(rd.TaskID) == gate && rd.Outcome == projectstate.RoundSentBack && perr == nil && decided.After(last) {
			last = decided
		}
	}
	return last
}

// chainedRepo is the variance repo whose activity branch holds integration's red run and its admitted
// plan-defect report (attempt 1), and the stp's admitted blocker its own design owns (attempt 1).
func chainedRepo(t *testing.T) string {
	t.Helper()
	main := varianceRepo(t, nil)
	ps := projectstate.NewGitLocalProjectStateAccess(main)
	proj, err := ps.ReadProject(fwra.Context{Context: context.Background()}, varProject)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := projectstate.PlanBindingDigests(&proj, []string{pdContract})
	if err != nil || len(baseline) == 0 {
		t.Fatalf("the fixture's plan of %s has no bindings to digest: %v", pdContract, err)
	}
	ref := pbRef(t, pbBlockingRecall, "todo-list-access", isOwnDesign)
	return branchRepo(t, varActivity, pbBlockingRecall, map[string]any{
		"checkRuns":    []map[string]any{pdRun(1)},
		"planDefects":  []map[string]any{pdReport(1, baseline)},
		"planBlockers": []map[string]any{pbReport(ref, "sendBackToDesign", map[string]any{"component": "todoListAccess"})},
	})
}
