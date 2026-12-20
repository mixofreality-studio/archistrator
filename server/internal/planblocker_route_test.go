package internal_test

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// SPEC §9: an admitted plan blocker (reportPlanBlocker) is routed by its findings' owner instead of
// spending the variance budget. The REAL walk of a todomvc fixture service activity runs from past its
// design review; the stp's job fails and its branch holds a report. The Manager does not trust the
// branch (the job may write it): it re-admits every report over the branch document, so each case puts
// a REAL design finding there (planblocker_fixture_test.go) and acts on the route the finding's owner
// earns, whatever the report stamped.

const pbStpAttempt = varActivity + ":stp:1"

// pbReportOf is an stp's report as the branch holds it, naming one finding by ref under the route
// stamped as {kind, model}.
func pbReportOf(activity, contract, ref, kind string, model map[string]any) map[string]any {
	revision := activity + ":stp:1"
	return map[string]any{
		"id": revision + ":" + contract, "activity": activity, "task": "stp", "revision": revision,
		"contract": contract, "rationale": "no step can observe the write",
		"findings": []map[string]any{{
			"ref": ref, "message": ref + ": as the report stamped it",
			"route": map[string]any{"kind": kind, "model": model},
		}},
	}
}

// pbReport is the todo-list-access stp's report.
func pbReport(ref, kind string, model map[string]any) map[string]any {
	return pbReportOf(varActivity, "todoListAccess", ref, kind, model)
}

// stpRed is the stp's job failing once (then passing).
func stpRed() map[string][]agenticjob.PipelineObservation {
	return map[string][]agenticjob.PipelineObservation{"stp": {failure(&agenticjob.GateRed{Checks: []string{"rule:tp:todoListAccess"}}, true)}}
}

// newPlanBlockerRun is a variance run whose todo-list-access branch holds the fixture mutated by mutate
// and the blockers, the stp failing once.
func newPlanBlockerRun(t *testing.T, mutate func(map[string]any), blockers ...map[string]any) *varianceRun {
	t.Helper()
	return newVarianceRunOn(t, branchRepo(t, varActivity, mutate, map[string]any{"planBlockers": blockers}), nil, stpRed())
}

// pastDesignReview is the service activity's walk input, resumed with its design review passed.
func pastDesignReview(t *testing.T) (activity, resume map[string]any) {
	t.Helper()
	activity, _ = serviceActivityInput(t)
	return activity, pastDesignReviewOf(varActivity)
}

// pastDesignReviewOf is a service activity's resume snapshot with its design review passed.
func pastDesignReviewOf(activity string) map[string]any {
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview"} {
		passed[id] = 2
	}
	return map[string]any{"byTask": passed, "produced": map[string]any{
		"detailedDesign": map[string]any{"AttemptID": activity + ":detailedDesign:1"},
	}}
}

// rowOf is an activity's row.
func rowOf(t *testing.T, r *varianceRun, activity string) projectstate.ActivityExecution {
	t.Helper()
	row, err := r.ae.ReadActivityExecution(fwra.Context{Context: context.Background()}, varProject, activity)
	if err != nil {
		return projectstate.ActivityExecution{}
	}
	return row
}

// systemSendBacks is how many system-authored send-back rounds the activity holds on gate.
func systemSendBacks(t *testing.T, r *varianceRun, gate string) int {
	t.Helper()
	n := 0
	for _, rd := range rowOf(t, r, varActivity).Reviews {
		if string(rd.TaskID) == gate && rd.Outcome == projectstate.RoundSentBack &&
			slices.ContainsFunc(rd.Verdicts, func(v projectstate.ReviewVerdict) bool { return v.ReviewerRole == "plan-defect-route" }) {
			n++
		}
	}
	return n
}

// sendBackSteer is every verdict summary of the send-back rounds on gate.
func sendBackSteer(t *testing.T, r *varianceRun, gate string) string {
	t.Helper()
	var steer strings.Builder
	for _, rd := range rowOf(t, r, varActivity).Reviews {
		if string(rd.TaskID) == gate && rd.Outcome == projectstate.RoundSentBack {
			for _, v := range rd.Verdicts {
				steer.WriteString(v.Summary)
			}
		}
	}
	return steer.String()
}

// childStarts records the inputs of every child walk started under id.
func childStarts(t *testing.T, r *varianceRun, id string) *[]map[string]any {
	t.Helper()
	var got []map[string]any
	r.env.SetOnChildWorkflowStartedListener(func(info *workflow.Info, _ workflow.Context, args converter.EncodedValues) {
		var in map[string]any
		if err := args.Get(&in); err == nil && info.WorkflowExecution.ID == id {
			got = append(got, in)
		}
	})
	return &got
}

// A finding the reporting component's own detailed design owns goes back through the stp's own
// send-back route: a system round on designReview carrying the finding as the gates word it, the stp's
// red attempt and no failed activity (the stp is held for the redraft, not failed).
func TestPlanBlocker_OwnDesignIsSentBackToTheDesignReview(t *testing.T) {
	ref := pbRef(t, pbBlockingRecall, "todo-list-access", isOwnDesign)
	r := newPlanBlockerRun(t, pbBlockingRecall, pbReport(ref, "sendBackToDesign", map[string]any{"component": "todoListAccess"}))
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.rowFailureOK() || systemSendBacks(t, r, "designReview") >= 1 })
	assertSentBackToDesign(t, r)
	steer := sendBackSteer(t, r, "designReview")
	for _, want := range []string{"AddReadOp", "[plan blocker " + pbStpAttempt + "]", "no step can observe the write", "the detailed design of todoListAccess"} {
		if !strings.Contains(steer, want) {
			t.Errorf("the design's send-back does not carry %q: %s", want, steer)
		}
	}
	// The change request is the gates' own wording of the re-derived finding, never the branch's text.
	if strings.Contains(steer, "as the report stamped it") {
		t.Errorf("the send-back carries the branch's stamped text, not the re-derived finding: %s", steer)
	}
}

// assertSentBackToDesign checks the own-design route: one system round on designReview, the stp's red
// attempt first, and any later stp attempt after the detailed design's redraft.
func assertSentBackToDesign(t *testing.T, r *varianceRun) {
	t.Helper()
	if r.rowFailureOK() {
		t.Fatalf("the activity ended (%v: %s) on an admitted plan blocker instead of sending the design back", r.rowFailure(t), r.rowDetail(t))
	}
	if n := systemSendBacks(t, r, "designReview"); n != 1 {
		t.Fatalf("%d system-authored send-back rounds on designReview, want 1", n)
	}
	stp := r.attemptsOf(t, varActivity, "stp")
	if len(stp) == 0 || stp[0].Outcome != projectstate.OutcomeFailed {
		t.Fatalf("stp attempts %v, want the red attempt first", causeKinds(stp))
	}
	design := r.attemptsOf(t, varActivity, "detailedDesign")
	if len(design) == 0 {
		t.Fatal("the detailed design was not redrafted after the send-back")
	}
	if len(stp) > 1 && (design[0].EndedAt == nil || stp[1].StartedAt == nil || stp[1].StartedAt.Before(*design[0].EndedAt)) {
		t.Errorf("the stp was re-dispatched before the detailed design's redraft ended")
	}
}

// A hand-written entry stamped with a forged route is routed by the finding's TRUE owner: the report
// names the own design's real finding but claims a platform gap, and the Manager sends the design back
// instead of stopping the activity.
func TestPlanBlocker_ForgedRouteIsRoutedByTheTrueOwner(t *testing.T) {
	ref := pbRef(t, pbBlockingRecall, "todo-list-access", isOwnDesign)
	r := newPlanBlockerRun(t, pbBlockingRecall, pbReport(ref, "platformStop", map[string]any{"capability": "forged"}))
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.rowFailureOK() || systemSendBacks(t, r, "designReview") >= 1 })
	if got := r.rowFailure(t); got == projectstate.PlatformGap {
		t.Fatalf("the forged platform route stopped the activity: %s", r.rowDetail(t))
	}
	assertSentBackToDesign(t, r)
}

// A hand-written entry naming a finding the gates do not raise is refused: the attempt stays an
// ordinary red, no route is taken (no round, no stop), and the stp is dispatched again.
func TestPlanBlocker_ForgedRefIsRefused(t *testing.T) {
	r := newPlanBlockerRun(t, noMutation, pbReport("OBS-E/no-reader@contract todoListAccess op RecordTodo", "platformStop", map[string]any{"capability": "forged"}))
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool {
		return r.rowFailureOK() || len(r.attemptsOf(t, varActivity, "stp")) >= 2
	})
	if r.rowFailureOK() {
		t.Fatalf("the activity ended (%v: %s) on a forged report", r.rowFailure(t), r.rowDetail(t))
	}
	if n := systemSendBacks(t, r, "designReview"); n != 0 {
		t.Errorf("%d send-back rounds on designReview for a forged report", n)
	}
	stp := r.attemptsOf(t, varActivity, "stp")
	if len(stp) < 2 {
		t.Fatalf("stp attempts %v, want the refused red attempt and its redispatch", causeKinds(stp))
	}
	if k := causeKinds(stp)[0]; k == "platformGap" {
		t.Errorf("the refused report's attempt carries the forged cause %q", k)
	}
	if !strings.Contains(stp[0].Detail, "the plan blocker report was refused") {
		t.Errorf("the attempt's detail does not say the report was refused: %s", stp[0].Detail)
	}
}

// A platform gap stops the activity at once: the stp's one attempt carries the gate's platformGap
// cause, no further job is dispatched for it, and the failure detail names the capability.
func TestPlanBlocker_PlatformGapStopsWithoutSpendingAnAttempt(t *testing.T) {
	ref := pbRef(t, pbRecursiveDef, "todo-list-access", isPlatform)
	r := newPlanBlockerRun(t, pbRecursiveDef, pbReport(ref, "platformStop", map[string]any{"capability": "recursive-schema"}))
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, r.rowFailureOK)
	stp := r.attemptsOf(t, varActivity, "stp")
	if len(stp) != 1 || causeKinds(stp)[0] != "platformGap" {
		t.Fatalf("stp attempts %v, want exactly one, its cause platformGap", causeKinds(stp))
	}
	stpJobs := 0
	for _, s := range *r.specs {
		if s.DispatchInputs["task_id"] == "stp" {
			stpJobs++
		}
	}
	if stpJobs != 1 {
		t.Errorf("%d stp jobs dispatched, want 1: a platform gap is never retried", stpJobs)
	}
	if got := r.rowFailure(t); got != projectstate.PlatformGap {
		t.Errorf("the activity's failure = %v, want PlatformGap", got)
	}
	if d := r.rowDetail(t); !strings.Contains(d, "platform gap") || !strings.Contains(d, "recursive-schema") {
		t.Errorf("the failure detail %q does not name the platform gap", d)
	}
	assertFailedInView(t, r, varActivity, projectstate.PlatformGap)
}

// pbUnrecordedPlan is pbRecursiveDef with todoListAccess's plan never recorded: the stp's plan was
// blocked, so the branch holds none. It sets *plan to the fixture's fill, the plan the stp offered.
func pbUnrecordedPlan(plan *any) func(map[string]any) {
	return func(top map[string]any) {
		pbRecursiveDef(top)
		plans := top["phaseArtifacts"].(map[string]any)["testPlan"].(map[string]any)
		*plan = plans["todoListAccess"]
		delete(plans, "todoListAccess")
	}
}

// A finding located only in the offered plan is re-admitted over the plan the report offered (final
// review A4, reviewer C I-3): the plan form of a contract with a recursive schema cannot be derived, so
// the plan's own check raises STALE/no-form, a platform gap the design run alone never raises. The
// blocked plan was never recorded, so main overlaid with the branch's own work lacks it; the report
// carries it, and the Manager admits the gap over the overlay with that plan in it and stops the
// activity on it, instead of refusing it as no finding of the current run.
func TestPlanBlocker_PlanOnlyGapIsReadmittedOverTheOfferedPlan(t *testing.T) {
	var plan any
	mutate := pbUnrecordedPlan(&plan)
	const ref = "STALE/no-form@contract todoListAccess op "
	pbDoc(t, mutate) // sets plan
	if plan == nil {
		t.Fatal("the fixture has no todoListAccess plan to offer")
	}
	report := pbReport(ref, "platformStop", map[string]any{"capability": "plan-form"})
	report["plan"] = plan
	r := newPlanBlockerRun(t, mutate, report)
	// The plan is read where it is needed (inside the local activity) and never rides its result into
	// the workflow's history.
	var carried []string
	r.env.SetOnLocalActivityCompletedListener(func(_ *activity.Info, result converter.EncodedValue, _ error) {
		var got struct{ Reports []map[string]any }
		if result != nil && result.Get(&got) == nil {
			for _, rep := range got.Reports {
				if p, ok := rep["plan"]; ok && p != nil {
					carried = append(carried, fmtAny(rep["id"]))
				}
			}
		}
	})
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool {
		return r.rowFailureOK() || len(r.attemptsOf(t, varActivity, "stp")) >= 2
	})
	stp := r.attemptsOf(t, varActivity, "stp")
	if len(stp) == 0 {
		t.Fatal("the stp never ran")
	}
	if strings.Contains(stp[0].Detail, "the plan blocker report was refused") {
		t.Fatalf("the plan-only gap was refused on re-admission: %s", stp[0].Detail)
	}
	if got := r.rowFailure(t); got != projectstate.PlatformGap {
		t.Fatalf("the activity's failure = %v (%s), want PlatformGap on the plan-only gap", got, r.rowDetail(t))
	}
	if d := r.rowDetail(t); !strings.Contains(d, "plan-form") {
		t.Errorf("the failure detail %q does not name the plan-form gap", d)
	}
	if len(carried) > 0 {
		t.Errorf("the re-admission's result carries the offered plan of %v into history", carried)
	}
}

// Only the current report of an activity's contract keeps its offered plan: a later attempt's report
// clears the plan of every earlier one of the same activity and contract, so project.json holds one
// plan per blocked plan, not one per attempt. Another contract's report keeps its own.
func TestUpsertPlanBlocker_KeepsOnlyTheCurrentOfferedPlan(t *testing.T) {
	plan := json.RawMessage(`{"contract":"todoListAccess","holes":{}}`)
	rep := func(rev, contract string) projectstate.PlanBlockerReport {
		p := plan
		return projectstate.PlanBlockerReport{ID: rev + ":" + contract, Activity: varActivity, Task: "stp", Revision: rev, Contract: contract, Plan: &p}
	}
	var p projectstate.Project
	projectstate.UpsertPlanBlocker(&p, rep(varActivity+":stp:1", "todoListAccess"))
	projectstate.UpsertPlanBlocker(&p, rep(varActivity+":stp:1", "otherFacet"))
	projectstate.UpsertPlanBlocker(&p, rep(varActivity+":stp:2", "todoListAccess"))
	kept := map[string]bool{}
	for _, r := range p.TestingState.PlanBlockers {
		kept[r.ID] = r.Plan != nil
	}
	want := map[string]bool{varActivity + ":stp:1:todoListAccess": false, varActivity + ":stp:1:otherFacet": true, varActivity + ":stp:2:todoListAccess": true}
	if !maps.Equal(kept, want) {
		t.Errorf("plans kept %v, want %v", kept, want)
	}
}

// listManagerInput is the list-manager service activity's walk input (it calls the bus).
func listManagerInput(t *testing.T) map[string]any {
	t.Helper()
	activity, _ := serviceActivityInput(t)
	activity["ActivityID"], activity["ComponentID"], activity["Layer"] = "C-list-manager", "list-manager", "Manager"
	return activity
}

// Another component's detailed design is re-opened at its design review on its own activity, and the
// stp is parked behind it, not failed: list-manager's stp reports the bus's OBS-E (it calls the bus),
// raised by the bus's COMMITTED contract, and the bus's walk starts with designReview re-armed and the
// note.
func TestPlanBlocker_PeerDesignIsReopenedAndTheStpParked(t *testing.T) {
	const reporter = "C-list-manager"
	ref := pbRef(t, pbBlockingBus, "list-manager", isBusDesign)
	url := committedRepo(t, reporter, pbBlockingBus, map[string]any{"planBlockers": []map[string]any{
		pbReportOf(reporter, "listManager", ref, "reopenPeerDesign", map[string]any{"component": "messageBus", "park": "designReview"}),
	}})
	r := newVarianceRunOn(t, url, nil, stpRed())
	reopened := childStarts(t, r, varProject+":activity:C-message-bus")
	r.runActivity(t, reporter, listManagerInput(t), pastDesignReviewOf(reporter), func() bool {
		return len(*reopened) > 0 || rowOf(t, r, reporter).FailureReason != projectstate.FailureReasonUnknown || r.env.Now().Sub(r.started) > 5*time.Minute
	})
	if got := rowOf(t, r, reporter).FailureReason; got != projectstate.FailureReasonUnknown {
		t.Fatalf("the activity ended %v, so the blocker was not routed: %s", got, rowOf(t, r, reporter).FailureDetail)
	}
	if len(*reopened) != 1 {
		t.Fatalf("%d walks of C-message-bus were started, want the one re-open", len(*reopened))
	}
	reopen, _ := (*reopened)[0]["Reopen"].(map[string]any)
	if reopen == nil || reopen["TaskID"] != "designReview" {
		t.Errorf("the re-open = %v, want the peer's designReview re-armed", (*reopened)[0]["Reopen"])
	}
	if fb, _ := reopen["Feedback"].(map[string]any); fb == nil || !strings.Contains(fmtAny(fb["notes"]), "[plan blocker "+reporter+":stp:1]") {
		t.Errorf("the re-open's feedback does not carry the blocker's note: %v", reopen["Feedback"])
	}
	if n := len(r.attemptsOf(t, reporter, "stp")); n != 1 {
		t.Errorf("%d stp attempts, want the one red attempt while it is parked", n)
	}
}

// A finding the architecture owns re-opens the System's gate on the design rail (architectureReview):
// the defect is the COMMITTED System's, the change request is seeded on the System's thread under the
// blocker's marker and the architecture walk is re-opened there.
func TestPlanBlocker_ArchitectureIsSentBackOnTheDesignRail(t *testing.T) {
	ref := pbRef(t, pbProseLabel, "todo-list-access", isArchitecture)
	r := newVarianceRunOn(t, committedRepo(t, varActivity, pbProseLabel, map[string]any{"planBlockers": []map[string]any{
		pbReport(ref, "upstreamDefect", map[string]any{"gate": "architectureReview"}),
	}}), nil, stpRed())
	reopened := childStarts(t, r, varProject+":activity:architecture")
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.settled() || len(*reopened) > 0 })
	if got := r.rowFailure(t); got == projectstate.UpstreamDesignDefect {
		t.Fatalf("the activity ended UpstreamDesignDefect, so the blocker was not routed: %s", r.rowDetail(t))
	}
	main, err := r.ps.ReadProject(fwra.Context{Context: context.Background()}, varProject)
	if err != nil {
		t.Fatal(err)
	}
	seeded := 0
	for _, c := range main.SystemDesign.ReviewThread {
		if strings.Contains(c.Text, "[plan blocker "+pbStpAttempt+"]") {
			seeded++
		}
	}
	if seeded != 1 || len(*reopened) != 1 {
		t.Fatalf("%d change requests seeded and %d architecture walks started, want one of each", seeded, len(*reopened))
	}
	if reopen, _ := (*reopened)[0]["Reopen"].(map[string]any); reopen == nil || reopen["TaskID"] != "architectureReview" {
		t.Errorf("the re-open = %v, want architectureReview re-armed", (*reopened)[0]["Reopen"])
	}
}

// The job may edit its branch copy of a peer's contract or of the System, but a defect only that edit
// raises re-opens nothing: the Manager admits a peer's or an upstream finding over main, with only the
// component's own work taken from the branch. Each report names a finding the branch alone raises; it is
// refused (an ordinary red: no re-open, the stp dispatched again). The committed twins of both are
// admitted (TestPlanBlocker_PeerDesignIsReopenedAndTheStpParked, TestPlanBlocker_ArchitectureIsSentBackOnTheDesignRail).
func TestPlanBlocker_BranchOnlyUpstreamDefectsAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name, reporter, component, contract, child string
		mutate                                     func(map[string]any)
		owner                                      func(o testplan.Owner) bool
		input                                      func(*testing.T) map[string]any
		kind                                       string
		model                                      map[string]any
	}{
		{"peer contract", "C-list-manager", "list-manager", "listManager", "C-message-bus", pbBlockingBus, isBusDesign, listManagerInput,
			"reopenPeerDesign", map[string]any{"component": "messageBus", "park": "designReview"}},
		{"System", varActivity, "todo-list-access", "todoListAccess", "architecture", pbProseLabel, isArchitecture,
			func(t *testing.T) map[string]any { a, _ := serviceActivityInput(t); return a },
			"upstreamDefect", map[string]any{"gate": "architectureReview"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := pbRef(t, tc.mutate, tc.component, tc.owner)
			url := branchRepo(t, tc.reporter, tc.mutate, map[string]any{"planBlockers": []map[string]any{
				pbReportOf(tc.reporter, tc.contract, ref, tc.kind, tc.model),
			}})
			r := newVarianceRunOn(t, url, nil, stpRed())
			reopened := childStarts(t, r, varProject+":activity:"+tc.child)
			r.runActivity(t, tc.reporter, tc.input(t), pastDesignReviewOf(tc.reporter), func() bool {
				return len(*reopened) > 0 || len(r.attemptsOf(t, tc.reporter, "stp")) >= 2 ||
					rowOf(t, r, tc.reporter).FailureReason != projectstate.FailureReasonUnknown || r.env.Now().Sub(r.started) > 30*time.Minute
			})
			if len(*reopened) != 0 {
				t.Fatalf("a defect raised only by the branch's edit re-opened %s", tc.child)
			}
			stp := r.attemptsOf(t, tc.reporter, "stp")
			if len(stp) < 2 || !strings.Contains(stp[0].Detail, "the plan blocker report was refused") {
				t.Fatalf("stp attempts %v (first detail %q), want the refused red attempt and its redispatch", causeKinds(stp), firstDetail(stp))
			}
		})
	}
}

// firstDetail is the first attempt's detail, "" when there is none.
func firstDetail(as []projectstate.TaskAttempt) string {
	if len(as) == 0 {
		return ""
	}
	return as[0].Detail
}

// fmtAny is v as text.
func fmtAny(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
