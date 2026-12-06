package internal_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// SPEC §9: an admitted plan blocker (reportPlanBlocker) is routed by its findings' owner instead of
// spending the variance budget. The REAL walk of the todomvc fixture's todo-list-access service
// activity runs from past its design review; the stp's job fails and its branch holds the report the
// verb admitted, with the route the verb stamped.

const pbStpAttempt = varActivity + ":stp:1"

// pbRepo is the variance repo with the activity branch holding the plan blockers given.
func pbRepo(t *testing.T, blockers ...map[string]any) string {
	t.Helper()
	return branchTestingRepo(t, map[string]any{"planBlockers": blockers})
}

// branchTestingRepo is the variance repo with the activity branch holding testingState: the venue's
// check runs and the reports the verbs filed.
func branchTestingRepo(t *testing.T, testingState map[string]any) string {
	t.Helper()
	url := varianceRepo(t, nil)
	dir := strings.TrimPrefix(url, "file://")
	path := filepath.Join(dir, ".aiarch", "state", "project.json")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=seed", "-c", "user.email=seed@aiarch.local"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	raw, err := os.ReadFile(path) //nolint:gosec // a repo file
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	if top["testingState"], err = json.Marshal(testingState); err != nil {
		t.Fatal(err)
	}
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	git("checkout", "-q", "main")
	git("checkout", "-q", "-b", "activity/"+varActivity)
	if err := os.WriteFile(path, out, 0o644); err != nil { //nolint:gosec // a repo file
		t.Fatal(err)
	}
	git("commit", "-q", "-am", "the venue's runs and the verbs' reports")
	git("checkout", "-q", "checkout")
	return url
}

// pbReport is the stp's admitted report naming one finding routed as route ({kind, model}).
func pbReport(kind string, model map[string]any) map[string]any {
	return map[string]any{
		"id": pbStpAttempt + ":todoListAccess", "activity": varActivity, "task": "stp", "revision": pbStpAttempt,
		"contract": "todoListAccess", "rationale": "no step can observe the write",
		"findings": []map[string]any{{
			"ref": "OBS-E/no-reader@contract x op Y", "message": "OBS-E/no-reader at contract x op Y: nothing reads it (owner: ...; remedies: AddReadOp)",
			"route": map[string]any{"kind": kind, "model": model},
		}},
	}
}

// newPlanBlockerRun is a variance run over a repo whose branch holds blockers, the stp failing once.
func newPlanBlockerRun(t *testing.T, blockers ...map[string]any) *varianceRun {
	t.Helper()
	r := newVarianceRunOn(t, pbRepo(t, blockers...), nil, map[string][]agenticjob.PipelineObservation{
		"stp": {failure(&agenticjob.GateRed{Checks: []string{"rule:tp:todoListAccess"}}, true)},
	})
	return r
}

// pastDesignReview is the service activity's walk input, resumed with its design review passed.
func pastDesignReview(t *testing.T) (activity, resume map[string]any) {
	t.Helper()
	activity, _ = serviceActivityInput(t)
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview"} {
		passed[id] = 2
	}
	return activity, map[string]any{"byTask": passed, "produced": map[string]any{
		"detailedDesign": map[string]any{"AttemptID": varActivity + ":detailedDesign:1"},
	}}
}

// systemSendBacks is how many system-authored send-back rounds the activity holds on gate.
func systemSendBacks(t *testing.T, r *varianceRun, gate string) int {
	t.Helper()
	row, err := r.ae.ReadActivityExecution(fwra.Context{Context: context.Background()}, varProject, varActivity)
	if err != nil {
		return 0
	}
	n := 0
	for _, rd := range row.Reviews {
		if string(rd.TaskID) == gate && rd.Outcome == projectstate.RoundSentBack &&
			slices.ContainsFunc(rd.Verdicts, func(v projectstate.ReviewVerdict) bool { return v.ReviewerRole == "plan-defect-route" }) {
			n++
		}
	}
	return n
}

// A finding the reporting component's own detailed design owns goes back through the stp's own
// send-back route: a system round on designReview carrying the finding, the stp's one red attempt and
// no failed activity (the stp is held for the redraft, not failed).
func TestPlanBlocker_OwnDesignIsSentBackToTheDesignReview(t *testing.T) {
	r := newPlanBlockerRun(t, pbReport("sendBackToDesign", map[string]any{"component": "todoListAccess"}))
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.rowFailureOK() || systemSendBacks(t, r, "designReview") >= 1 })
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
	// Held, not retried: any later stp attempt follows the detailed design's redraft.
	design := r.attemptsOf(t, varActivity, "detailedDesign")
	if len(design) == 0 {
		t.Fatal("the detailed design was not redrafted after the send-back")
	}
	if len(stp) > 1 && (design[0].EndedAt == nil || stp[1].StartedAt == nil || stp[1].StartedAt.Before(*design[0].EndedAt)) {
		t.Errorf("the stp was re-dispatched before the detailed design's redraft ended")
	}
	steer := sendBackSteer(t, r, "designReview")
	for _, want := range []string{"AddReadOp", "[plan blocker " + pbStpAttempt + "]", "no step can observe the write"} {
		if !strings.Contains(steer, want) {
			t.Errorf("the design's send-back does not carry %q: %s", want, steer)
		}
	}
}

// sendBackSteer is every verdict summary of the send-back rounds on gate.
func sendBackSteer(t *testing.T, r *varianceRun, gate string) string {
	t.Helper()
	row, err := r.ae.ReadActivityExecution(fwra.Context{Context: context.Background()}, varProject, varActivity)
	if err != nil {
		t.Fatal(err)
	}
	var steer string
	for _, rd := range row.Reviews {
		if string(rd.TaskID) == gate && rd.Outcome == projectstate.RoundSentBack {
			for _, v := range rd.Verdicts {
				steer += v.Summary
			}
		}
	}
	return steer
}

// A platform gap stops the activity at once: the stp's one attempt carries the gate's platformGap
// cause, no further job is dispatched for it, and the failure detail names the capability.
func TestPlanBlocker_PlatformGapStopsWithoutSpendingAnAttempt(t *testing.T) {
	r := newPlanBlockerRun(t, pbReport("platformStop", map[string]any{"capability": "witness-value"}))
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
	if d := r.rowDetail(t); !strings.Contains(d, "platform gap") || !strings.Contains(d, "witness-value") {
		t.Errorf("the failure detail %q does not name the platform gap", d)
	}
}

// Another component's detailed design is re-opened at its design review on its own activity, and the
// stp is parked behind it, not failed: the peer's walk starts with designReview re-armed and the note.
func TestPlanBlocker_PeerDesignIsReopenedAndTheStpParked(t *testing.T) {
	r := newPlanBlockerRun(t, pbReport("reopenPeerDesign", map[string]any{"component": "messageBus", "park": "designReview"}))
	var reopened []map[string]any
	r.env.SetOnChildWorkflowStartedListener(func(info *workflow.Info, _ workflow.Context, args converter.EncodedValues) {
		var in map[string]any
		if err := args.Get(&in); err != nil {
			t.Errorf("the child's input could not be read: %v", err)
			return
		}
		if info.WorkflowExecution.ID == varProject+":activity:C-message-bus" {
			reopened = append(reopened, in)
		}
	})
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.settled() || len(reopened) > 0 })
	if got := r.rowFailure(t); got == projectstate.UpstreamDesignDefect {
		t.Fatalf("the activity ended UpstreamDesignDefect, so the blocker was not routed: %s", r.rowDetail(t))
	}
	if len(reopened) != 1 {
		t.Fatalf("%d walks of C-message-bus were started, want the one re-open", len(reopened))
	}
	reopen, _ := reopened[0]["Reopen"].(map[string]any)
	if reopen == nil || reopen["TaskID"] != "designReview" {
		t.Errorf("the re-open = %v, want the peer's designReview re-armed", reopened[0]["Reopen"])
	}
	if fb, _ := reopen["Feedback"].(map[string]any); fb == nil || !strings.Contains(fmtAny(fb["notes"]), "[plan blocker "+pbStpAttempt+"]") {
		t.Errorf("the re-open's feedback does not carry the blocker's note: %v", reopen["Feedback"])
	}
	if n := len(r.attemptsOf(t, varActivity, "stp")); n != 1 {
		t.Errorf("%d stp attempts, want the one red attempt while it is parked", n)
	}
}

// A finding the use cases own re-opens the core use cases' gate on the design rail: the change request
// is seeded on their thread under the blocker's marker and the requirements walk is re-opened there.
func TestPlanBlocker_UseCasesAreSentBackOnTheDesignRail(t *testing.T) {
	r := newPlanBlockerRun(t, pbReport("upstreamDefect", map[string]any{"gate": "coreUseCasesReview"}))
	var reopened []map[string]any
	r.env.SetOnChildWorkflowStartedListener(func(info *workflow.Info, _ workflow.Context, args converter.EncodedValues) {
		var in map[string]any
		if err := args.Get(&in); err == nil && info.WorkflowExecution.ID == varProject+":activity:requirements" {
			reopened = append(reopened, in)
		}
	})
	activity, resume := pastDesignReview(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.settled() || len(reopened) > 0 })
	if got := r.rowFailure(t); got == projectstate.UpstreamDesignDefect {
		t.Fatalf("the activity ended UpstreamDesignDefect, so the blocker was not routed: %s", r.rowDetail(t))
	}
	main, err := r.ps.ReadProject(fwra.Context{Context: context.Background()}, varProject)
	if err != nil {
		t.Fatal(err)
	}
	seeded := 0
	for _, c := range main.CoreUseCases.ReviewThread {
		if strings.Contains(c.Text, "[plan blocker "+pbStpAttempt+"]") {
			seeded++
		}
	}
	if seeded != 1 || len(reopened) != 1 {
		t.Fatalf("%d change requests seeded and %d requirements walks started, want one of each", seeded, len(reopened))
	}
	if reopen, _ := reopened[0]["Reopen"].(map[string]any); reopen == nil || reopen["TaskID"] != "coreUseCasesReview" {
		t.Errorf("the re-open = %v, want coreUseCasesReview re-armed", reopened[0]["Reopen"])
	}
}

// fmtAny is v as text.
func fmtAny(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
