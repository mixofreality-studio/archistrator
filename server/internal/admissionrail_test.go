package internal_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fweng "github.com/mixofreality-studio/archistrator-platform/framework-go/engine"
	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/billing"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/designhealth"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/estimation"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/intervention"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/operationestimation"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	reviewfake "github.com/mixofreality-studio/archistrator/server/internal/engine/review/fake"
	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	agenticjobfake "github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob/fake"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/episode"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/sourcecontrol"
	sourcecontrolfake "github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/sourcecontrol/fake"
	"github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus"
	messagebusfake "github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus/fake"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// The server rail's Tier 1 admission (FPC Task 6.3), end to end. The REAL delivery Manager's worker
// runs the REAL activity walk of a requirements activity whose core use cases draft job has
// finished, in Temporal's in-process test environment over the real git-backed facets. The review
// Engine is the one wrapped double: every operation is the real Engine's except AdmitArtifact,
// whose answer the test sets. The probes are what the walk did with that answer: whether it staged
// the draft, and what it ended with.

// countingStages is the activity-execution facet with every StageTaskOutput counted: a staged
// draft is the one effect a refused draft must not have.
type countingStages struct {
	projectstate.ActivityExecutionAccess
	staged atomic.Int32
}

func (c *countingStages) StageTaskOutput(rc fwra.Context, projectID projectstate.ProjectID, expectedVersion projectstate.Version,
	expectedActivityVersion int64, activityID string, taskID string, branch string, model projectstate.ModelEnvelope,
	cred projectstate.RepoCredential, idempotencyKey fwra.IdempotencyKey,
) (projectstate.StagedRef, error) {
	c.staged.Add(1)
	return c.ActivityExecutionAccess.StageTaskOutput(rc, projectID, expectedVersion, expectedActivityVersion, activityID,
		taskID, branch, model, cred, idempotencyKey)
}

// holdCommitDraft is what the core use cases draft job leaves behind: the draft committed on the
// slot of main (the dormant venue's design branch), as the state tool's putDraftModel does. A clone,
// a write and a push, because main is never checked out in the project repo.
func holdCommitDraft(url string, slot json.RawMessage) error {
	dir, err := os.MkdirTemp("", "tier1-draft-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	git := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-c", "user.name=drafter", "-c", "user.email=drafter@aiarch.local"}, args...)...)
		cmd.Dir = dir
		if out, gerr := cmd.CombinedOutput(); gerr != nil {
			return fmt.Errorf("git %v: %w\n%s", args, gerr, out)
		}
		return nil
	}
	if err := git("clone", "-q", "-b", "main", url, "."); err != nil {
		return err
	}
	path := filepath.Join(dir, ".aiarch", "state", "project.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return err
	}
	var slots map[string]json.RawMessage
	if err := json.Unmarshal(top["slots"], &slots); err != nil {
		return err
	}
	key := strconv.Itoa(int(projectstate.KindCoreUseCases))
	slots[key] = slot
	if top["slots"], err = json.Marshal(slots); err != nil {
		return err
	}
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, out, 0o644); err != nil { //nolint:gosec // a repo file
		return err
	}
	if err := git("commit", "-q", "-am", "draft the core use cases"); err != nil {
		return err
	}
	return git("push", "-q", "origin", "HEAD:main")
}

// coreUseCasesSlot is the core use cases' slot of a project document: the draft, as committed.
func coreUseCasesSlot(t *testing.T, doc []byte) json.RawMessage {
	t.Helper()
	var top struct {
		Slots map[string]json.RawMessage `json:"slots"`
	}
	if err := json.Unmarshal(doc, &top); err != nil {
		t.Fatal(err)
	}
	slot, ok := top.Slots[strconv.Itoa(int(projectstate.KindCoreUseCases))]
	if !ok {
		t.Fatal("the arranged project holds no core use cases slot")
	}
	return slot
}

// admissionRun is one requirements activity whose core use cases draft is committed and not yet
// read back, with the Tier 1 answer the review Engine gives.
type admissionRun struct {
	*holdRun
	stages *countingStages
	asked  atomic.Int32
	kind   atomic.Value
	// config and goMod are the appgen.json and go.mod the rail handed the review Engine.
	config, goMod atomic.Value
}

func newAdmissionRun(t *testing.T, answer []review.AdmissionProblem) *admissionRun {
	t.Helper()
	return newAdmissionRunOver(t, answer, nil)
}

// newAdmissionRunOver is newAdmissionRun with a source-control rail bound (nil binds none).
func newAdmissionRunOver(t *testing.T, answer []review.AdmissionProblem, rail sourcecontrol.SourceControlAccess) *admissionRun {
	t.Helper()
	url := holdRepo(t, holdArrangementAt(t, projectstate.ReviewNone))
	draftSlot := coreUseCasesSlot(t, holdArrangementAt(t, projectstate.ReviewAwaitingReview))
	env := newHoldEnv()
	stages := &countingStages{ActivityExecutionAccess: projectstate.NewGitLocalActivityExecutionAccess(url)}
	jobs := &agenticjobfake.FakeAgenticJobAccess{
		// A draft job commits its model on the slot; a critique job approves, so a draft that is
		// staged runs to a closed gate on its own under vibes.
		SubmitAgenticJobFn: func(_ fwra.Context, spec agenticjob.PipelineSpec) (agenticjob.PipelineHandle, error) {
			if spec.DispatchInputs["job_mode"] == "draft" {
				if err := holdCommitDraft(url, draftSlot); err != nil {
					return "", err
				}
			}
			if spec.DispatchInputs["job_mode"] == "critique" {
				if err := holdAnswerCritique(url, projectstate.CritiqueVerdictApprove, "covers the use cases"); err != nil {
					return "", err
				}
			}
			return agenticjob.PipelineHandle("job-1"), nil
		},
		ObserveAgenticJobFn: func(_ fwra.Context, h agenticjob.PipelineHandle) (agenticjob.PipelineObservation, error) {
			return agenticjob.PipelineObservation{Handle: h, Phase: agenticjob.PhaseSucceeded}, nil
		},
	}
	bus := &messagebusfake.FakeMessageBus{
		DeliverSignalFn: func(fwra.Context, messagebus.ExecutionID, messagebus.SignalName, messagebus.ExecutionPayload, *messagebus.ExecutionStart) error {
			return nil
		},
	}
	r := &admissionRun{stages: stages}
	realEngine := review.NewReviewEngine()
	engine := &reviewfake.FakeReviewEngine{
		ProposeReviewsFn: realEngine.ProposeReviews,
		DeriveTaskSpecFn: realEngine.DeriveTaskSpec,
		TaskSpecHashFn:   realEngine.TaskSpecHash,
		AdmitArtifactFn: func(_ fweng.Context, _ string, kind, appgenConfig, goMod string) ([]review.AdmissionProblem, error) {
			r.asked.Add(1)
			r.kind.Store(kind)
			r.config.Store(appgenConfig)
			r.goMod.Store(goMod)
			return answer, nil
		},
	}
	mgr := delivery.NewDeliveryManager(envClient{env: env}, projectstate.NewGitLocalProjectStateAccess(url), nil,
		intervention.NewInterventionEngine(), engine, estimation.NewEstimationEngine(),
		operationestimation.NewOperationEstimationEngine(), billing.NewBillingEngine(), designhealth.NewDesignHealthEngine(),
		jobs, rail, projectstate.NewGitLocalGitActivityStatusAccess(url), projectstate.NewGitLocalDesignSessionAccess(url),
		stages, bus, episode.NewLocalFSEpisodeAccess(url), 0, "tiered")
	delivery.RegisterManagerWorker(envWorker{env: env}, mgr)
	r.holdRun = &holdRun{env: env, mgr: mgr, ae: stages, pid: holdProject, aid: holdActivity}
	return r
}

func newHoldEnv() *testsuite.TestWorkflowEnvironment {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.SetTestTimeout(10 * time.Minute)
	// The walk under test is the root. Once its work lands on main it re-opens, by design, every
	// peer whose plan main now holds stale (restageStalePlansOnMain) as an ABANDONED child, and
	// those peers walk on to gates that wait for a human. Temporal's test environment waits for
	// abandoned children by default, so a stale plan anywhere in the own-project arrangement
	// would keep ExecuteWorkflow from returning until the test timeout. The probes read the
	// root walk only.
	env.SetDetachedChildWait(false)
	return env
}

// A local problem refuses the draft at its read-back: the walk ends with the non-retryable
// AdmissionRefused naming the problem, and nothing was staged.
func TestTier1AdmissionRail_LocalProblemRefusesTheDraftBeforeStaging(t *testing.T) {
	r := newAdmissionRun(t, []review.AdmissionProblem{
		{Consumer: "testgen", Path: "testPlan.todoListAccess", Message: "the scenario names an operation the contract lacks",
			Severity: review.AdmissionLocal, Tier: review.AdmissionTier1},
		{Consumer: "appgen clients", Path: "system", Message: "waiting on a contract",
			Severity: review.AdmissionIncomplete, Tier: review.AdmissionTier1},
	})
	r.start(t, func() {})
	if !r.env.IsWorkflowCompleted() {
		t.Fatal("the walk did not finish")
	}
	if r.asked.Load() == 0 {
		t.Fatalf("the rail never asked the review Engine to admit the draft: %v", r.env.GetWorkflowError())
	}
	if got, _ := r.kind.Load().(string); got != projectstate.KindCoreUseCases.WireName() {
		t.Errorf("admitted kind = %q, want %q", got, projectstate.KindCoreUseCases.WireName())
	}
	err := r.env.GetWorkflowError()
	if err == nil {
		t.Fatal("the walk ended clean: a draft with a local problem was admitted")
	}
	for _, want := range []string{"AdmissionRefused", "refused by Tier 1 admission", "testgen", "testPlan.todoListAccess",
		"the scenario names an operation the contract lacks"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the walk's error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "waiting on a contract") {
		t.Errorf("an incomplete problem was reported as a refusal: %v", err)
	}
	if n := r.stages.staged.Load(); n != 0 {
		t.Errorf("a refused draft was staged %d times", n)
	}
}

// A workflow that recorded Tier 1 admission before the local activity existed carries no
// admission-local-activity marker, and on replay GetVersion answers DefaultVersion for it: the
// admission stays in the body, as in its recorded history (that call left no command, so a local
// activity scheduled there would be a non-determinism error). The repo holds no recorded-history
// fixture of a delivery walk, so the old arm is pinned the way the SDK's test environment allows:
// by answering the marker's GetVersion with DefaultVersion. The outcome is the same refusal.
func TestTier1AdmissionRail_ARecordedHistoryWithoutTheMarkerKeepsTheCallInTheBody(t *testing.T) {
	r := newAdmissionRun(t, []review.AdmissionProblem{
		{Consumer: "testgen", Path: "testPlan.todoListAccess", Message: "the scenario names an operation the contract lacks",
			Severity: review.AdmissionLocal, Tier: review.AdmissionTier1},
	})
	r.env.OnGetVersion("admission-local-activity", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	var localActivities []string
	r.env.SetOnLocalActivityStartedListener(func(info *activity.Info, _ context.Context, _ []any) {
		localActivities = append(localActivities, info.ActivityType.Name)
	})
	r.start(t, func() {})
	if !r.env.IsWorkflowCompleted() {
		t.Fatal("the walk did not finish")
	}
	if len(localActivities) != 0 {
		t.Errorf("the pre-marker arm scheduled local activities %v: a replay of a recorded history would not match", localActivities)
	}
	if r.asked.Load() != 1 {
		t.Errorf("the review Engine was asked %d times, want 1", r.asked.Load())
	}
	err := r.env.GetWorkflowError()
	if err == nil || !strings.Contains(err.Error(), "refused by Tier 1 admission") {
		t.Fatalf("the pre-marker arm did not refuse the draft: %v", err)
	}
	if n := r.stages.staged.Load(); n != 0 {
		t.Errorf("a refused draft was staged %d times", n)
	}
}

// An incomplete-only answer is not a refusal: the draft is staged and the walk runs on to its
// closed gate.
func TestTier1AdmissionRail_IncompleteOnlyStagesNormally(t *testing.T) {
	r := newAdmissionRun(t, []review.AdmissionProblem{
		{Consumer: "appgen clients", Path: "system", Message: "waiting on a contract",
			Severity: review.AdmissionIncomplete, Tier: review.AdmissionTier1},
	})
	r.start(t, func() {})
	if !r.env.IsWorkflowCompleted() {
		t.Fatal("the walk did not finish")
	}
	if r.asked.Load() == 0 {
		t.Fatal("the rail never asked the review Engine to admit the draft")
	}
	if err := r.env.GetWorkflowError(); err != nil && strings.Contains(err.Error(), "AdmissionRefused") {
		t.Fatalf("an incomplete-only answer refused the draft: %v", err)
	}
	if n := r.stages.staged.Load(); n == 0 {
		t.Error("the admitted draft was never staged")
	}
}

// Tier 1 emits every generator that reads the artifact and typechecks the result: hundreds of
// milliseconds of CPU, which a workflow task must never spend (Temporal's deadlock detector kills
// a task past one second, and generators in workflow code endanger determinism). The rail's
// admission is therefore an ACTIVITY, and this proves it from the engine's side: the review
// Engine answers AdmitArtifact on a local activity, never in the workflow body. The refusal is a
// RESULT of that activity, not its error, so the walk's outcome is the same as when the call was
// in the body.
func TestTier1AdmissionRail_RunsAsALocalActivityNotInTheWorkflowBody(t *testing.T) {
	r := newAdmissionRun(t, []review.AdmissionProblem{
		{Consumer: "testgen", Path: "testPlan.todoListAccess", Message: "the scenario names an operation the contract lacks",
			Severity: review.AdmissionLocal, Tier: review.AdmissionTier1},
	})
	var localActivities []string
	r.env.SetOnLocalActivityStartedListener(func(info *activity.Info, _ context.Context, _ []any) {
		localActivities = append(localActivities, info.ActivityType.Name)
	})
	r.start(t, func() {})
	if !r.env.IsWorkflowCompleted() {
		t.Fatal("the walk did not finish")
	}
	admitted := 0
	for _, name := range localActivities {
		if strings.Contains(name, "admit") {
			admitted++
		}
	}
	if admitted != 1 {
		t.Fatalf("the admission ran as %d local activities (%v), want exactly 1: the Engine call is in the workflow body", admitted, localActivities)
	}
	if r.asked.Load() != 1 {
		t.Errorf("the review Engine was asked %d times, want 1", r.asked.Load())
	}
	err := r.env.GetWorkflowError()
	if err == nil {
		t.Fatal("the walk ended clean: a draft with a local problem was admitted")
	}
	for _, want := range []string{"AdmissionRefused", "refused by Tier 1 admission", "testgen", "testPlan.todoListAccess"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the walk's error lacks %q: %v", want, err)
		}
	}
	if n := r.stages.staged.Load(); n != 0 {
		t.Errorf("a refused draft was staged %d times", n)
	}
}

// The rail holds the draft to the module it is built in: Tier 1 is handed the appgen.json and
// go.mod the source-control rail serves from the project's moduleDir, not the library defaults.
// The rail answers only the paths under the project's moduleDir, so a read of the wrong path is a
// missing file and the Engine would be handed empty documents.
func TestTier1AdmissionRail_HandsTheEngineTheModulesAppgenConfigAndGoMod(t *testing.T) {
	const wantConfig = `{"variantConstructorNoError":{"messageBus/Temporal":true}}`
	const wantMod = "module example.com/app\n\ngo 1.25\n"
	var reads []string
	rail := &sourcecontrolfake.FakeSourceControlAccess{
		ProjectRepoFn: func(_ fwra.Context, id sourcecontrol.ProjectID) (sourcecontrol.ProjectRepoInfo, error) {
			return sourcecontrol.ProjectRepoInfo{Repo: sourcecontrol.GitLocalRepoRefForProject(id), Found: true}, nil
		},
		GetInstallationTokenFn: func(fwra.Context, sourcecontrol.RepoRef) (sourcecontrol.RepoCredential, error) {
			return sourcecontrol.RepoCredential{}, nil
		},
		ReadManagedFileFn: func(_ fwra.Context, _ sourcecontrol.RepoRef, p string, _ sourcecontrol.RepoCredential) (sourcecontrol.ManagedFileRead, error) {
			reads = append(reads, p)
			switch p {
			case "server/appgen.json":
				return sourcecontrol.ManagedFileRead{Content: []byte(wantConfig), Found: true}, nil
			case "server/go.mod":
				return sourcecontrol.ManagedFileRead{Content: []byte(wantMod), Found: true}, nil
			}
			return sourcecontrol.ManagedFileRead{}, nil
		},
	}
	r := newAdmissionRunOver(t, nil, rail)
	r.start(t, func() {})
	if !r.env.IsWorkflowCompleted() {
		t.Fatal("the walk did not finish")
	}
	if r.asked.Load() == 0 {
		t.Fatalf("the rail never asked the review Engine to admit the draft: %v", r.env.GetWorkflowError())
	}
	if got, _ := r.config.Load().(string); got != wantConfig {
		t.Errorf("the Engine was handed appgen config %q, want %q (reads: %v)", got, wantConfig, reads)
	}
	if got, _ := r.goMod.Load().(string); got != wantMod {
		t.Errorf("the Engine was handed go.mod %q, want %q (reads: %v)", got, wantMod, reads)
	}
}

// A workflow recorded before the admission-appgen-config marker asked the Engine with empty
// documents and made no rail read (the read left Activity commands in its history): on replay the
// marker answers DefaultVersion and neither is read.
func TestTier1AdmissionRail_ARecordedHistoryWithoutTheConfigMarkerAdmitsWithEmptyDocuments(t *testing.T) {
	rail := &sourcecontrolfake.FakeSourceControlAccess{
		ProjectRepoFn: func(_ fwra.Context, id sourcecontrol.ProjectID) (sourcecontrol.ProjectRepoInfo, error) {
			return sourcecontrol.ProjectRepoInfo{Repo: sourcecontrol.GitLocalRepoRefForProject(id), Found: true}, nil
		},
		GetInstallationTokenFn: func(fwra.Context, sourcecontrol.RepoRef) (sourcecontrol.RepoCredential, error) {
			return sourcecontrol.RepoCredential{}, nil
		},
		ReadManagedFileFn: func(_ fwra.Context, _ sourcecontrol.RepoRef, p string, _ sourcecontrol.RepoCredential) (sourcecontrol.ManagedFileRead, error) {
			t.Errorf("the pre-marker arm read %q off the rail", p)
			return sourcecontrol.ManagedFileRead{}, nil
		},
	}
	r := newAdmissionRunOver(t, nil, rail)
	r.env.OnGetVersion("admission-appgen-config", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	r.start(t, func() {})
	if !r.env.IsWorkflowCompleted() {
		t.Fatal("the walk did not finish")
	}
	if r.asked.Load() == 0 {
		t.Fatalf("the rail never asked the review Engine to admit the draft: %v", r.env.GetWorkflowError())
	}
	if got, _ := r.config.Load().(string); got != "" {
		t.Errorf("the pre-marker arm handed the Engine appgen config %q", got)
	}
	if got, _ := r.goMod.Load().(string); got != "" {
		t.Errorf("the pre-marker arm handed the Engine go.mod %q", got)
	}
}
