package internal_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	conformance "github.com/mixofreality-studio/archistrator-platform/framework-go-conformance"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/billing"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/designhealth"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/estimation"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/intervention"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/operationestimation"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
	agenticjobfake "github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob/fake"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/episode"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus"
	messagebusfake "github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus/fake"
)

// RUN-056: C-vetting-engine ended in a PlatformStop (FailureReason PlatformGap), every pending activity
// depends on it, and the pump logged "cascade quiescent" every few seconds for 80 minutes with no halt:
// a PlatformGap was not a give-up, so the drain never halted. A stop the activity recorded as a failure is
// a give-up like any other: once nothing can move, the pump halts naming it and its cause.

// blockedQuiescenceRepo is the todomvc fixture with every building activity done except list-manager,
// which stopped on reason, and the activities that depend on it (no row: pending, blocked behind it).
func blockedQuiescenceRepo(t *testing.T, reason projectstate.FailureReason) string {
	t.Helper()
	raw, err := conformance.Fixture("todomvc")
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	rows := top["activityExecution"].(map[string]any)
	for _, id := range []string{"C-todo-api", "C-todo-mcp-server", "U-SPA-todo-mcp-app", "U-SPA-todo-web-app"} {
		delete(rows, id)
	}
	for _, id := range []string{"N-ATP", "requirements", "architecture", "projectDesign"} {
		rows[id] = map[string]any{"completedAt": "2026-11-05T14:18:16Z"}
	}
	rows["C-list-manager"] = map[string]any{
		"activityId": "C-list-manager", "startedAt": "2026-11-05T14:00:00Z", "completedAt": "2026-11-05T14:18:16Z",
		"failureReason": int(reason), "failureDetail": "platform gap: the harness lacks an honest fill; a platform defect was filed",
	}
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "pump")
	if err := os.MkdirAll(filepath.Join(dir, ".aiarch", "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".aiarch", "state", "project.json"), out, 0o644); err != nil { //nolint:gosec // a repo file
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-q", "-m", "arranged state"}, {"checkout", "-q", "-b", "checkout"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=seed", "-c", "user.email=seed@aiarch.local"}, args...)...)
		cmd.Dir = dir
		if o, gerr := cmd.CombinedOutput(); gerr != nil {
			t.Fatalf("git %v: %v\n%s", args, gerr, o)
		}
	}
	return "file://" + dir
}

// pumpHaltOn runs the project's pump over url and returns the halt it reports (nil: none) once it has
// had time to drain.
func pumpHaltOn(t *testing.T, url string) *delivery.PumpHalt {
	t.Helper()
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.SetTestTimeout(5 * time.Minute)
	jobs := &agenticjobfake.FakeAgenticJobAccess{}
	bus := &messagebusfake.FakeMessageBus{
		DeliverSignalFn: func(fwra.Context, messagebus.ExecutionID, messagebus.SignalName, messagebus.ExecutionPayload, *messagebus.ExecutionStart) error {
			return nil
		},
	}
	ae := projectstate.NewGitLocalActivityExecutionAccess(url)
	ps := projectstate.NewGitLocalProjectStateAccess(url)
	mgr := delivery.NewDeliveryManager(envClient{env: env}, ps, nil,
		intervention.NewInterventionEngine(), review.NewReviewEngine(), estimation.NewEstimationEngine(),
		operationestimation.NewOperationEstimationEngine(), billing.NewBillingEngine(), designhealth.NewDesignHealthEngine(),
		jobs, nil, projectstate.NewGitLocalGitActivityStatusAccess(url), projectstate.NewGitLocalDesignSessionAccess(url),
		ae, bus, episode.NewLocalFSEpisodeAccess(url), 0, "tiered")
	delivery.RegisterManagerWorker(envWorker{env: env}, mgr)
	var halt *delivery.PumpHalt
	env.RegisterDelayedCallback(func() {
		if v, err := env.QueryWorkflow("pumpHaltState"); err == nil {
			_ = v.Get(&halt)
		}
		env.CancelWorkflow()
	}, 2*time.Minute)
	env.ExecuteWorkflow("constructionPumpNextActivity", map[string]any{"ProjectID": varProject})
	if halt == nil && env.IsWorkflowCompleted() {
		var res delivery.PumpResult
		if err := env.GetWorkflowResult(&res); err != nil {
			t.Logf("the pump ended with %v", err)
		}
		t.Logf("the pump ended: %+v", res)
		halt = res.Halt
	}
	return halt
}

func TestPump_APlatformStopBlockingEveryPendingActivityHalts(t *testing.T) {
	halt := pumpHaltOn(t, blockedQuiescenceRepo(t, projectstate.PlatformGap))
	if halt == nil {
		t.Fatal("the pump went quiescent with every pending activity blocked behind a platform stop, and did not halt")
	}
	if halt.ActivityID != "C-list-manager" || !strings.Contains(strings.ToLower(halt.Cause), "platformgap") || !strings.Contains(halt.Cause, "platform defect was filed") {
		t.Errorf("the halt = %+v, want it to name C-list-manager and its PlatformGap cause", halt)
	}
}

// The ruling's give-ups halt as before (control: the harness can see a halt at all).
func TestPump_AGiveUpBlockingEveryPendingActivityHalts(t *testing.T) {
	if halt := pumpHaltOn(t, blockedQuiescenceRepo(t, projectstate.NoProgress)); halt == nil || halt.ActivityID != "C-list-manager" {
		t.Fatalf("the halt = %+v, want one on C-list-manager", halt)
	}
}
