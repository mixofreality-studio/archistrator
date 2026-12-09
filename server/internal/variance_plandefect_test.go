package internal_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/billing"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/designhealth"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/estimation"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/intervention"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/operationestimation"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	agenticjobfake "github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob/fake"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/episode"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus"
	messagebusfake "github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus/fake"
)

// ISS-035-4: a plan-defect report admitted on an attempt is input no round has answered, so it is
// sent back even when the attempt left the tree and failed as the one before did (RUN-035
// C-list-rules-engine: noProgress ended the activity one second after the report was admitted).

const (
	pdContract  = "todoListAccess"
	pdScenario  = "add-a-todo-P1"
	pdHole      = pdScenario + "/s1/expect"
	pdFingerprt = "same-net-diff"
)

func pdAttempt(n int) string {
	return projectstate.AttemptID(varActivity, projectstate.MethodTask("integration"), n)
}

// pdRun is a red integration run: scenario s1 fails, s2 of the same contract and the build pass.
func pdRun(n int) map[string]any {
	results := []map[string]any{
		{"checkId": "command:build", "kind": "command", "status": "pass", "durationMs": 1},
		{"checkId": "scenario:" + pdContract + ":" + pdScenario, "contract": pdContract, "kind": "scenario", "status": "fail", "durationMs": 1},
		{"checkId": "scenario:" + pdContract + ":work-the-list-P1", "contract": pdContract, "kind": "scenario", "status": "pass", "durationMs": 1},
	}
	return map[string]any{
		"id": fmt.Sprintf("run-int-%d", n), "activity": varActivity, "task": "integration", "revision": pdAttempt(n),
		"specHash": "h", "artifact": "a", "results": results,
	}
}

// pdSurvivorRun is a red integration run whose only red is the null-subject run: every scenario
// passes, and command:test-discriminate lists an operation of pdContract that pdScenario stimulates
// and no scenario kills, with pdHole the assertion expected to kill it (RUN-031's shape, per op).
func pdSurvivorRun(n int) map[string]any {
	results := []map[string]any{
		{"checkId": "command:build", "kind": "command", "status": "pass", "durationMs": 1},
		{"checkId": "scenario:" + pdContract + ":" + pdScenario, "contract": pdContract, "kind": "scenario", "status": "pass", "durationMs": 1},
		{"checkId": "scenario:" + pdContract + ":work-the-list-P1", "contract": pdContract, "kind": "scenario", "status": "pass", "durationMs": 1},
		{"checkId": projectstate.DiscriminateCheckID, "kind": "command", "status": "fail", "durationMs": 1,
			"survivors": []map[string]any{{"contract": pdContract, "operation": "AddTodo", "scenarios": []string{pdScenario}, "holes": []string{pdHole}}}},
	}
	return map[string]any{
		"id": fmt.Sprintf("run-int-%d", n), "activity": varActivity, "task": "integration", "revision": pdAttempt(n),
		"specHash": "h", "artifact": "a", "results": results,
	}
}

// pdSurvivorAttempt is an integration job the gate refused on the null-subject run alone.
func pdSurvivorAttempt() agenticjob.PipelineObservation {
	fp := pdFingerprt
	obs := failure(&agenticjob.GateRed{Checks: []string{projectstate.DiscriminateCheckID}}, true)
	obs.ProgressFingerprint = &fp
	return obs
}

func pdReport(n int, baseline map[string]string) map[string]any {
	rev := pdAttempt(n)
	return map[string]any{
		"id": rev + ":" + pdContract, "activity": varActivity, "task": "integration", "revision": rev,
		"contract": pdContract, "holes": []string{pdHole}, "scenarios": []string{pdScenario}, "reason": "the answer contradicts the contract",
		"baseline": baseline,
	}
}

// pdRepo is the variance repo with the activity branch holding the integration check runs for
// attempts 1..runs and the plan-defect reports of the attempts in reports.
func pdRepo(t *testing.T, runs int, reports []int, run func(int) map[string]any) string {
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
	var proj projectstate.Project
	if err := json.Unmarshal(raw, &proj); err != nil {
		t.Fatal(err)
	}
	// The baseline is the plan as it stands, so a re-plan that changes nothing is an answer upheld.
	baseline, err := projectstate.PlanHoleDigests(&proj, []string{pdContract})
	if err != nil || baseline[pdContract+":"+pdHole] == "" {
		t.Fatalf("the fixture's plan of %s has no answer to %s to digest: %v", pdContract, pdHole, err)
	}
	var checkRuns, planDefects []map[string]any
	for n := 1; n <= runs; n++ {
		checkRuns = append(checkRuns, run(n))
	}
	for _, n := range reports {
		planDefects = append(planDefects, pdReport(n, baseline))
	}
	top["testingState"], err = json.Marshal(map[string]any{"checkRuns": checkRuns, "planDefects": planDefects})
	if err != nil {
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
	git("commit", "-q", "-am", "the venue's integration check runs and reports")
	git("checkout", "-q", "checkout")
	return url
}

// pdRedAttempt is an integration job the gate refused with the same net diff every time.
func pdRedAttempt() agenticjob.PipelineObservation {
	fp := pdFingerprt
	obs := failure(&agenticjob.GateRed{Checks: []string{"scenario:" + pdContract + ":" + pdScenario}}, true)
	obs.ProgressFingerprint = &fp
	return obs
}

// newPlanDefectRun is newVarianceRunByTask over a repo that holds the integration runs and reports.
func newPlanDefectRun(t *testing.T, runs int, reports []int, integration []agenticjob.PipelineObservation) *varianceRun {
	t.Helper()
	return newPlanDefectRunOf(t, runs, reports, integration, pdRun)
}

// newPlanDefectRunOf is newPlanDefectRun with the venue's integration check run of each attempt
// built by run.
func newPlanDefectRunOf(t *testing.T, runs int, reports []int, integration []agenticjob.PipelineObservation, run func(int) map[string]any) *varianceRun {
	t.Helper()
	url := pdRepo(t, runs, reports, run)
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.SetTestTimeout(10 * time.Minute)
	ae := projectstate.NewGitLocalActivityExecutionAccess(url)
	submitted := 0
	var specs []agenticjob.PipelineSpec
	answers := map[agenticjob.PipelineHandle]agenticjob.PipelineObservation{}
	jobs := &agenticjobfake.FakeAgenticJobAccess{
		SubmitAgenticJobFn: func(_ fwra.Context, spec agenticjob.PipelineSpec) (agenticjob.PipelineHandle, error) {
			h := agenticjob.PipelineHandle(fmt.Sprintf("job-%d", len(answers)+1))
			if spec.DispatchInputs[agenticjob.DispatchInputJobKey] == agenticjob.DispatchJobRefresh {
				answers[h] = success()
				return h, nil
			}
			specs = append(specs, spec)
			obs := success()
			if spec.DispatchInputs["task_id"] == "integration" && len(integration) > 0 {
				obs, integration = integration[0], integration[1:]
			}
			submitted++
			obs.Handle = h
			answers[h] = obs
			return h, nil
		},
		ObserveAgenticJobFn: func(_ fwra.Context, h agenticjob.PipelineHandle) (agenticjob.PipelineObservation, error) {
			return answers[h], nil
		},
	}
	bus := &messagebusfake.FakeMessageBus{
		DeliverSignalFn: func(fwra.Context, messagebus.ExecutionID, messagebus.SignalName, messagebus.ExecutionPayload, *messagebus.ExecutionStart) error {
			return nil
		},
	}
	ps := projectstate.NewGitLocalProjectStateAccess(url)
	mgr := delivery.NewDeliveryManager(envClient{env: env}, ps, nil,
		intervention.NewInterventionEngine(), review.NewReviewEngine(), estimation.NewEstimationEngine(),
		operationestimation.NewOperationEstimationEngine(), billing.NewBillingEngine(), designhealth.NewDesignHealthEngine(),
		jobs, nil, projectstate.NewGitLocalGitActivityStatusAccess(url), projectstate.NewGitLocalDesignSessionAccess(url),
		ae, bus, episode.NewLocalFSEpisodeAccess(url), 0, "tiered")
	delivery.RegisterManagerWorker(envWorker{env: env}, mgr)
	return &varianceRun{env: env, mgr: mgr, ae: ae, ps: ps, jobs: &submitted, specs: &specs}
}

// Two red integration attempts with one fingerprint, the second reporting a plan defect the run
// agrees with: the plan goes back, and the repeat is not called noProgress.
func TestPlanDefect_ReportAdmittedOnARepeatedRedIsSentBack(t *testing.T) {
	r := newPlanDefectRun(t, 2, []int{2}, []agenticjob.PipelineObservation{pdRedAttempt(), pdRedAttempt(), success()})
	activity, resume := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.rowFailureOK() || len(r.attemptsOf(t, varActivity, "integration")) >= 3 })
	if r.rowFailureOK() {
		t.Fatalf("the activity ended (%v: %s) on an admitted plan defect report instead of sending the plan back", r.rowFailure(t), r.rowDetail(t))
	}
	if n := planSentBackRounds(t, r); n != 1 {
		t.Errorf("%d system-authored send-back rounds on stpReview, want 1", n)
	}
	integration := r.attemptsOf(t, varActivity, "integration")
	if len(integration) < 2 {
		t.Fatalf("integration attempts %v, want at least two", causeKinds(integration))
	}
	if got := causeKinds(integration)[1]; got == "noProgress" {
		t.Errorf("the second attempt's cause is %q, want the gate's red", got)
	}
}

// A report the review already upheld unchanged is refused, so an identical red repeat is still
// noProgress. Attempt 1 reported (sent back, round decided after it), the binding is unchanged, and
// attempt 2 fails the same way and reports again: the report is refused as upheld and the repeat ends.
func TestPlanDefect_UpheldReportRepeatEndsNoProgress(t *testing.T) {
	r := newPlanDefectRun(t, 2, []int{1, 2}, []agenticjob.PipelineObservation{pdRedAttempt(), pdRedAttempt(), pdRedAttempt()})
	activity, resume := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.rowFailureOK() })
	if got := r.rowFailure(t); got != projectstate.NoProgress {
		t.Fatalf("the activity's failure = %v (%s), want NoProgress", got, r.rowDetail(t))
	}
	kinds := causeKinds(r.attemptsOf(t, varActivity, "integration"))
	if len(kinds) != 2 || kinds[0] != "gateRed" || kinds[1] != "noProgress" {
		t.Errorf("integration causes %v, want gateRed then noProgress", kinds)
	}
	if n := planSentBackRounds(t, r); n != 1 {
		t.Errorf("%d send-back rounds, want 1: the second report is refused, so no second round", n)
	}
}

// A surviving operation reaches the stp: integration reports the hole the survivor's line names as
// expected to kill it, the run's only red is command:test-discriminate listing that survivor, and the
// report is admitted, so stpReview gets a system-authored send-back round.
func TestPlanDefect_SurvivorReportIsSentBack(t *testing.T) {
	r := newPlanDefectRunOf(t, 2, []int{2}, []agenticjob.PipelineObservation{pdSurvivorAttempt(), pdSurvivorAttempt(), success()}, pdSurvivorRun)
	activity, resume := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, resume, func() bool { return r.rowFailureOK() || len(r.attemptsOf(t, varActivity, "integration")) >= 3 })
	if r.rowFailureOK() {
		t.Fatalf("the activity ended (%v: %s) on an admitted survivor report instead of sending the plan back", r.rowFailure(t), r.rowDetail(t))
	}
	if n := planSentBackRounds(t, r); n != 1 {
		t.Errorf("%d system-authored send-back rounds on stpReview, want 1", n)
	}
}
