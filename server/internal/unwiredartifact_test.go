package internal_test

import (
	"errors"
	"testing"

	fwmanager "github.com/mixofreality-studio/archistrator-platform/framework-go/manager"
	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/artifact"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// activityEnvWorker registers the Manager's activities on Temporal's activity test environment
// and drops its workflows: the probe below runs one activity alone.
type activityEnvWorker struct {
	worker.Worker
	env *testsuite.TestActivityEnvironment
}

func (w activityEnvWorker) RegisterWorkflowWithOptions(any, workflow.RegisterOptions) {}

func (w activityEnvWorker) RegisterActivityWithOptions(fn any, o activity.RegisterOptions) {
	w.env.RegisterActivityWithOptions(fn, o)
}

// A delivery Manager composed without artifactAccess (every rig that passes nil for it) still
// registers the artifact activities, and the testing and acceptance gates reach
// artifactAccess.getTestRunIndex whenever a check run is recorded at the judged revision. The
// activity must refuse by name with a terminal ContractMisuse, which the gate's preset
// (testRunIndexActivityOptions) does not retry and which the gate turns into a hold. It must
// not nil-panic: Temporal retries a panicking activity without limit, so the walk hangs.
func TestUnwiredArtifactAccess_RefusesInsteadOfPanicking(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	mgr := delivery.NewDeliveryManager(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, 0, "")
	delivery.RegisterManagerWorker(activityEnvWorker{env: env}, mgr)

	_, err := env.ExecuteActivity("artifactAccess.getTestRunIndex", artifact.TestRunRef{RunID: "run-1", Artifact: "runs/run-1"})
	if err == nil {
		t.Fatal("an unwired artifactAccess answered a test-run index")
	}
	var panicked *temporal.PanicError
	if errors.As(err, &panicked) {
		t.Fatalf("the activity panicked on the unwired artifactAccess: %v", err)
	}
	var app *temporal.ApplicationError
	if !errors.As(err, &app) {
		t.Fatalf("the refusal is not a typed activity error: %T %v", err, err)
	}
	if want := fwmanager.RAErrType(fwra.ContractMisuse); app.Type() != want {
		t.Errorf("the refusal's type is %q, want %q", app.Type(), want)
	}
	if !app.NonRetryable() {
		t.Error("the refusal is retryable: the walk would retry an unwired dependency forever")
	}
}
