package main

// generationrefused_dispatch_test.go pins the path RUN-034 actually took (ISS-034-3): an integration
// DISPATCH task whose generation step refuses before any agent starts (gateWithoutAgent), as opposed
// to the venue job generationrefused_test.go drives. The refusal of the committed design is a
// GenerationRefused; a generation step the host could not run to an answer is not.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// failingGenTests puts a fake claude (never reached: generation fails first) and a make whose
// gen-tests target exits 2 printing message on PATH; every other target runs the real make, except
// gen-models, which the fixture's scaffold pin cannot run and these tests do not judge.
func failingGenTests(t *testing.T, message string) {
	t.Helper()
	realMake, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	makeStub := "#!/bin/sh\nif [ \"$1\" = gen-models ]; then exit 0; fi\nif [ \"$1\" = gen-tests ]; then echo '" + message + "' >&2; exit 2; fi\nexec " + realMake + " \"$@\"\n"
	for name, body := range map[string]string{"claude": "#!/bin/sh\nexit 0\n", "make": makeStub} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil { //nolint:gosec // an executable test script
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(filepath.ListSeparator)+pathWithout(t, "claude"))
}

// runRefusedDispatch dispatches the fixture component's integration task (an agent task: no agent
// ever starts) and returns its terminal observation.
func runRefusedDispatch(t *testing.T, repo, key string) agenticjob.PipelineObservation {
	t.Helper()
	spec := activitySpec(t, repo, freshActivity, "integration")
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	rc := fwra.Context{Context: context.Background(), IdempotencyKey: fwra.IdempotencyKey(key)}
	handle, err := access.SubmitAgenticJob(rc, agenticjob.PipelineSpec{
		ProjectID: "todomvc", ActivityID: freshActivity, Steps: []agenticjob.PipelineStep{{Name: "construct"}},
		DispatchInputs: map[string]string{
			"command": spec.Identity.Command, "component_id": freshComponent, "activity_id": freshActivity,
			"task_id": "integration", "spec_hash": spec.Hash, "revision": freshActivity + ":integration:1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return observeToTerminal(t, access, rc, handle)
}

// A generator refusing the committed design before the agent starts is GenerationRefused, class gate:
// the same cause the walk ends the activity on, named by the step that refused and holding its words.
func TestDispatch_GenerationRefusedBeforeTheAgentIsNamed(t *testing.T) {
	repo := bornRepo(t, freshState(t))
	failingGenTests(t, refusalMessage)
	obs := runRefusedDispatch(t, repo, "dispatch-refused-1")
	if obs.Phase != agenticjob.PhaseFailed {
		t.Fatalf("phase = %d (%s), want failed", obs.Phase, obs.Diagnostic)
	}
	refused, ok := causeOf(obs).(*agenticjob.GenerationRefused)
	if !ok {
		t.Fatalf("cause = %T (%s), want *GenerationRefused", causeOf(obs), obs.Diagnostic)
	}
	if refused.Generator != "make gen-tests" || !strings.Contains(refused.Detail, refusalMessage) {
		t.Errorf("cause = %+v, want generator %q and a detail holding %q", refused, "make gen-tests", refusalMessage)
	}
	if obs.FaultClass != agenticjob.FaultGate {
		t.Errorf("fault class = %q, want gate", obs.FaultClass)
	}
}

// A generation step that died of the host (its output says the network refused it) answered nothing
// about the design, so a re-dispatch may cure it: it is never GenerationRefused, whichever task
// kind ran it.
func TestGenerationFailureOfTheHostIsNotARefusalOfTheDesign(t *testing.T) {
	const hostMessage = "dial tcp: lookup proxy.golang.org: no such host"
	repo := bornRepo(t, freshState(t))
	failingGenTests(t, hostMessage)
	dispatch := runRefusedDispatch(t, repo, "host-fault-dispatch")
	if dispatch.Phase != agenticjob.PhaseFailed {
		t.Fatalf("dispatch phase = %d (%s), want failed", dispatch.Phase, dispatch.Diagnostic)
	}
	if c, ok := causeOf(dispatch).(*agenticjob.GenerationRefused); ok {
		t.Errorf("a host-shaped generation failure of a dispatch is classified %+v", c)
	}
	if !strings.Contains(dispatch.Diagnostic, hostMessage) {
		t.Errorf("the diagnostic %q lost the generator's words", dispatch.Diagnostic)
	}
	job := runRefusedJob(t, repo, "host-fault-job")
	if c, ok := causeOf(job).(*agenticjob.GenerationRefused); ok {
		t.Errorf("a host-shaped generation failure of a job is classified %+v", c)
	}
}
