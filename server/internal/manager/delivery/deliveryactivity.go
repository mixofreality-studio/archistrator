package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	fweng "github.com/mixofreality-studio/archistrator-platform/framework-go/engine"
	fwmanager "github.com/mixofreality-studio/archistrator-platform/framework-go/manager"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/intervention"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/artifact"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/episode"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/sourcecontrol"
	"github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus"
)

// ===========================================================================
// DeliveryActivityWorkflow — ONE child that walks ANY lifecycle's task DAG
// (stage 4b1 Task 8). It replaces walkPhases' flat []ActivityMethodPhase walk,
// CoAuthorArtifactWorkflow, CoAuthorPhase2ArtifactWorkflow,
// SystemDesignPhaseWorkflow and both phase-advance wrappers.
//
// This file also HOSTS every workflow.Context-taking helper the walk needs,
// because arch.CheckFileLayout's workflow-in-impl-file rule forbids them in
// deliverymanager.go and its workflow-file-name rule ties this file's name to
// its ONE entry func. That is why the strategy seam, the signal router and the
// four row-accessor helpers moved out of coauthorartifact.go all live here: they
// take a workflow.Context, and this is the file that survives the wave.
// ===========================================================================

// ---------------------------------------------------------------------------
// THE ROW ACCESSOR (stage 4b1 Task 7). ONE copy serves the systemDesign +
// projectDesign + construction rails and the generic child. These take a
// workflow.Context, so the file-layout gate forbids them in deliverymanager.go
// (workflow-in-impl-file); they live HERE rather than in coauthorartifact.go
// because this is the file the wave keeps — leaving them beside the co-author
// spine would have made Task 13's deletion of that file break the build. Their
// non-context half — the fence id, terminalConflictErrType,
// terminalConflictMessage, isTerminalConflict, the rowAccessor struct and its
// key — is in deliverymanager.go with isConflict.
// ---------------------------------------------------------------------------

// withRowAccessor binds acc for the rest of this execution. Called once, by each child's
// entry func, right after its state is built — a pure context derivation, no command, so it
// needs no fence of its own.
func withRowAccessor(ctx workflow.Context, acc rowAccessor) workflow.Context {
	return workflow.WithValue(ctx, rowAccessorKey{}, acc)
}

// rowAccessorFrom returns the binding, or ok=false for the callers that hold NO row and
// must keep the project-version-only behaviour: the pump (pumpnextactivity.go) and the
// supervision workflow's pause record (projectsupervision.go). Both write PROJECT-scoped
// head state and address no activity at all, which is why the fenced arm is GUARDED and
// never nil-called — the pump is the one workflow in this package that cannot fail quietly.
//
// The round sweep (roundsweep.go, Task 6) was PREDICTED to be a third such caller, and it
// is not. It walks every activity of a project, so it holds no single row for the whole
// workflow — but it holds exactly ONE per write, and per-write is the granularity this
// accessor is about, so it binds one per iteration. It has to: the decided-round refusal is
// the terminality Conflict this arm exists for and the only one the sweep can provoke, and
// unbound the sweep would burn twenty attempts on it and fail a whole project's sweep as
// MutateConflictExhausted — the exact defect Task 7 removed everywhere else.
func rowAccessorFrom(ctx workflow.Context) (rowAccessor, bool) {
	acc, ok := ctx.Value(rowAccessorKey{}).(rowAccessor)
	if !ok || acc.activityID == "" || acc.version == nil || acc.setVersion == nil {
		return rowAccessor{}, false
	}
	return acc, true
}

// rereadRowVersion asks the store what version the activity's execution row is at now.
//
// A NotFound reads as projectstate.NoActivityVersionExpectation rather than as a failure:
// a row that does not exist cannot have moved, and a birth legitimately holds no number.
// It reaches here on the FIRST attempt without any option preset, because fwra carries
// Retryable PER ERROR and NotFound is not (framework-go manager.MapError → tagError).
func rereadRowVersion(ctx workflow.Context, acts genInvokers, projectID ProjectID, activityID string) (int64, error) {
	row, err := acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(projectID), activityID)
	if err != nil {
		if isReadNotFound(err) {
			return projectstate.NoActivityVersionExpectation, nil
		}
		return 0, err
	}
	return row.Version, nil
}

// terminalAfterRowReread is the Conflict arm's second question, asked after the project
// version has been re-read: is this Conflict a race at all?
//
// Two things the old loop could not tell apart. An EXTERNAL row writer — the pump's
// RecordActivityFailed, an operator note filed through the API, or (from this wave) a
// reviewer resolving a comment on a round a live child holds — bumps the ROW version while
// the PROJECT version the loop re-read may or may not move; and a TERMINAL refusal (an
// exited row, a decided round) moves neither, because there is nothing to move. Re-reading
// the row answers both: it re-seeds the CAS the child holds by hand, and its standing still
// is what proves retrying is pointless.
//
// projectVersionMoved is what the caller already learned from its own re-read, passed in
// because the three loops read the version on three different substrates (main, a session
// branch, the construction head).
//
// GetVersion is called FIRST and before any branch that could skip it, so a new execution
// records the marker deterministically on its first Conflict; a recorded history takes the
// DefaultVersion arm and makes no row read, which is what keeps the nineteen replays green.
func terminalAfterRowReread(ctx workflow.Context, acts genInvokers, projectID ProjectID, projectVersionMoved bool, sent int64) (bool, error) {
	if workflow.GetVersion(ctx, changeRowConflictReread, workflow.DefaultVersion, 1) < 1 {
		return false, nil
	}
	comparesSent := workflow.GetVersion(ctx, changeRowConflictSentVersion, workflow.DefaultVersion, 1) >= 1
	acc, bound := rowAccessorFrom(ctx)
	if !bound {
		return false, nil
	}
	before := acc.version()
	after, err := rereadRowVersion(ctx, acts, projectID, acc.activityID)
	if err != nil {
		return false, err
	}
	if after == projectstate.NoActivityVersionExpectation && before != projectstate.NoActivityVersionExpectation {
		// A NotFound re-read must NEVER DOWNGRADE a held expectation. The mapping above reads
		// "no row" as NoActivityVersionExpectation, and that value is not just a number:
		// activityVersionMismatch short-circuits on it, so re-seeding a run that HELD a number
		// would switch the per-row CAS OFF for the rest of that run and let it write over every
		// interleaving the guard exists to refuse — silently, and long after the conflict that
		// caused it. So keep `before`, and let the Conflict stay a Conflict: a row that vanished
		// under a live run holding a number for it is not a state to be permissive about, and
		// the loop exhausting its bound is the loud answer. (Rows are never deleted, so this is
		// a "cannot happen" that must not degrade quietly if it does.) Not terminal either —
		// `after != before` here by construction.
		return false, nil
	}
	// Re-seed: whatever the store reports IS the row's version, and the run's hand-advanced
	// copy (rowAdvanced) is the thing that was wrong if they differ.
	acc.setVersion(after)
	if before == projectstate.NoActivityVersionExpectation {
		// A run in the "I have not read this row" posture (a BIRTH) cannot be looking at a
		// row's refusal: both terminality Conflicts are reachable only THROUGH a row the run
		// already read — OpenActivity BIRTHS an absent row rather than refusing it, and the
		// round verbs cannot find a round on a row that is not there (NotFound, not
		// Conflict). So the terminal arm requires a row expectation, and without one the loop
		// retries exactly as it did before. Deliberately asymmetric: a FALSE terminal fails a
		// healthy activity non-retryably, which is the very defect this arm removes.
		return false, nil
	}
	if comparesSent {
		// THE REFUSED CALL'S OWN EXPECTATION is what "nothing moved" is measured against
		// (changeRowConflictSentVersion): a store at the version the call carried, on a
		// project that did not move either, is refusing the transition; a store at any other
		// version was a stale CAS — whoever moved the held copy — and the re-seed above is
		// the retry's answer.
		return !projectVersionMoved && sent != projectstate.NoActivityVersionExpectation && after == sent, nil
	}
	return !projectVersionMoved && after == before, nil
}

// heldRowVersion is the row version the bound accessor holds right now — read immediately
// before a write, it is the expectation that write carries (the apply closures read the
// accessor's copy synchronously when they build the call). NoActivityVersionExpectation for
// a caller that holds no row.
func heldRowVersion(ctx workflow.Context) int64 {
	acc, bound := rowAccessorFrom(ctx)
	if !bound {
		return projectstate.NoActivityVersionExpectation
	}
	return acc.version()
}

// csBindRowAccessor binds the construction activity's ROW onto the child's context. A
// pure context derivation that emits no command and so needs no fence of its own. The
// other two csWorkflows bodies that call applyRecovering — the pump and the supervision
// workflow's pause record — never call this, and that absence IS their guard.
func csBindRowAccessor(ctx workflow.Context, activityID ActivityID, state *constructState) workflow.Context {
	return withRowAccessor(ctx, rowAccessor{
		activityID: string(activityID),
		version:    func() int64 { return state.activityVersion },
		setVersion: func(v int64) { state.activityVersion = v },
	})
}

// ---------------------------------------------------------------------------
// THE STRATEGY SEAM (architect Ruling 3(a), 2026-09-26).
//
// Per-type behaviour is DATA — lifecycles.json already carries kind, phase,
// dependsOn, reviews, command, workerClass and artifactKind, and the phase carries
// its gate and weight. Two things the data cannot carry, and the ruling is explicit
// that pretending otherwise is wrong: how a task's output is PRODUCED, and how its
// subject is STAGED. The interactive design session and the CI poll/variance/override
// loop are two real implementations, and a server-side deterministic computation is a
// third. They sit behind ONE interface the walker never branches on.
//
// THE RULE THE WALKER OBEYS, and the arch test that holds it:
// Test_DeliveryActivityWalker_NamesNoTypeOrCommand parses this file and fails if any
// of the four walker funcs names an ActivityType, an ArtifactKind or a command string.
// The moment a walker grows `if activityType ==`, this is a god-workflow worse than
// the two types it replaced, and §9's smaller-than-sum acceptance is the thing that
// pays for it.
// ---------------------------------------------------------------------------

// taskContext is everything a strategy may read. It is assembled ONCE per task
// attempt by the walker, so a strategy cannot reach back into the walk and cannot
// decide what runs next.
type taskContext struct {
	In    deliveryActivityInput
	Task  methodassets.LifecycleTask
	Phase methodassets.LifecyclePhase
	// Lifecycle is the whole pinned lifecycle, and it is here for ONE reason that the Task
	// and Phase fields cannot serve: a REVIEW task's agent critics judge the artifact of the
	// task its `reviews` field names, and only the lifecycle can answer which that is. A
	// critique dispatch reading tc.Task.ArtifactKind would read "" for every review row in
	// method-assets v0.9.0 except sdpReview.
	//
	// It is NOT a way back into the walk: it is the same immutable platform DATA the walker
	// read to schedule this task, carried by value.
	Lifecycle methodassets.Lifecycle
	Revision  int64
	Attempt   int
	State     *constructState
	Feedback  string
	// Inbox is THIS task's channel, handed to the strategy so a long dispatch can act on an
	// operator's steer while the job runs rather than leaving it to be logged as too-late
	// when the task retires. A strategy that does not poll ignores it (it is nil-safe at
	// every read below).
	Inbox workflow.ReceiveChannel
	// Drain pulls whatever the router overflowed for this task out of ws.pending and into the
	// inbox. It is a CLOSURE rather than the walkState itself, deliberately: a strategy that
	// held ws could schedule, re-open or re-state tasks, and the one thing it legitimately needs
	// is drainPending's guarantee — the router never blocks, so a message beyond the inbox's
	// capacity waits in ws.pending until a RECEIVE LOOP asks for it. A blocking receive that
	// skips this never sees a 65th override. Nil-safe, and nil for a strategy that never blocks
	// on its inbox.
	Drain func()
}

// csIn adapts the walk's input onto the construction-shaped input every ledger, git and
// head-state helper in this package already takes. It is an ADAPTER and not a second
// payload: deliveryActivityInput reuses constructionActivity unrenamed, so the two carry
// the same three facts and this conversion loses nothing.
func (in deliveryActivityInput) csIn() constructActivityInput {
	return constructActivityInput{ProjectID: in.ProjectID, ActivityID: in.ActivityID, Activity: in.Activity}
}

// taskStrategy produces one task's output. Exactly one implementation is registered
// per (task kind × how its subject comes to exist); strategyFor is the only place
// that chooses, and it chooses on lifecycle FIELDS, never on an activity type.
type taskStrategy interface {
	Produce(ctx workflow.Context, tc taskContext) (producedSubject, error)
}

// strategyRegistry maps a SLOT to a strategy constructor. ONE registry for all three
// slots, not two hard-coded arms plus a map — because the shape cases must be able to
// substitute a stub for a slot whose real implementation arrives two tasks later, and a
// hard-coded arm has nowhere to register one. It is a field on csWorkflows
// (wf.Strategies), defaulted by csNewWorkflows so an unwired slice cannot read a nil map,
// and overridden per test.
type strategyRegistry map[string]func(*csWorkflows) taskStrategy

const (
	strategySlotDispatch = "dispatch"
	strategySlotJudged   = "judged"
	// strategySlotJob is the venue-job slot: a task that runs no agent. The venue runs the task
	// spec's checks and records the CheckRun, and the strategy reports whether it did.
	strategySlotJob = "job"
)

// strategySlotCompute keys the COMPUTE slot by the artifactKind the lifecycle spells,
// so a second computation is a registry entry and not a branch.
func strategySlotCompute(artifactKind string) string { return "compute:" + artifactKind }

// artifactKindSdpReview is the artifactKind the `projectDesign` lifecycle's one review
// task spells (method-assets v0.9.0: `"artifactKind": "SdpReview"`). It is the DATA's
// spelling — upper-camel, which lowerFirstRune maps onto the wire kind `sdpReview` — and
// it is a const here rather than a literal at the registry line so the one place that must
// agree with lifecycles.json says so. Pinned by
// Test_DeliveryStrategies_EveryComputeRowIsRegistered, which walks all fourteen
// lifecycles: a platform release that respells it fails there rather than at a run.
const artifactKindSdpReview = "SdpReview"

// productionStrategies is the registry the composition path uses. Stage 4b1 fills
// dispatch in Tasks 10/11; compute:SdpReview is filled HERE (Task 9). Until the dispatch
// slot lands it REFUSES, naming the task that owes it — a strategy that silently succeeded
// would make an out-of-order execution look like a passing walk.
//
// It TAKES the estimate Engines rather than constructing them (architect ruling R9-5: a
// strategy's engines are threaded through the registry constructor, never reached for as a
// package var), which is also what lets a test drive the compute against a stub Engine.
func productionStrategies(eng sdpEngines) strategyRegistry {
	return strategyRegistry{
		strategySlotDispatch: func(wf *csWorkflows) taskStrategy { return agenticDispatchStrategy{wf: wf} },
		strategySlotJudged:   func(*csWorkflows) taskStrategy { return judgedTaskStrategy{} },
		strategySlotJob:      func(wf *csWorkflows) taskStrategy { return jobTaskStrategy{wf: wf} },
		strategySlotCompute(artifactKindSdpReview): func(wf *csWorkflows) taskStrategy {
			return sdpComputeStrategy{wf: wf, eng: eng}
		},
	}
}

// agenticDispatchStrategy runs ONE dispatch task: submit the agentic job the task's
// `command` names, observe it to a terminal phase, read back what it produced, and stage
// that as the task's output on the activity branch.
//
// It is ONE implementation for both rails, because the rails were already venue-blind: the
// design session dispatched through the SAME agenticJobAccess the construction rail does,
// and the composition root is what chooses GH Actions or local. The command is DATA
// (task.Command), the worker class is DATA (task.WorkerClass), and the artifact kind is DATA
// (task.ArtifactKind).
//
// THE PER-RAIL SURFACE, and it is two things rather than the plan's one. The plan predicted
// only the staging CODEC would differ — a design task's output is a slot MODEL read back off
// the branch, a construction task's is a commit the agent already pushed. Measured, the
// WORKFLOW FILE differs too: a design job runs aiarch-design.yml in the project repo and a
// construction job aiarch-construct.yml, and the Manager is what names both
// (designWorkflowFileName / constructWorkflowFileName). The plan's comment says "there is no
// aiarch-*.yml name anywhere in the design path"; there is one, at coauthorartifact.go:2418.
// So the strategy chooses TWO things on the artifact kind, not one — and the artifact kind is
// still data, so nothing here reads an activity type.
//
// BOTH ARMS ARE NOW HERE (stage 4b1 Task 11 filled the construction half). The split is ONE
// question asked of the DATA — does this task's artifact kind name a design slot? — and
// designSlotOfTask is the whole of it. A task that names no slot is a construction task: its
// output is a commit the agent pushed, so it stages NOTHING and its empty StagedRef lets
// gateSubjectRef fall to its second rung (the PR) or its third (the attempt), exactly as the
// retired rail's rounds did.
type agenticDispatchStrategy struct{ wf *csWorkflows }

func (s agenticDispatchStrategy) Produce(ctx workflow.Context, tc taskContext) (producedSubject, error) {
	if kind, ok := designSlotOfTask(tc.Lifecycle, tc.Task); ok {
		return s.wf.produceDesignArtifact(ctx, tc, kind)
	}
	return s.wf.produceConstructionChange(ctx, tc)
}

// designSlotOfTask answers the ONE question that splits the two rails, off the DATA: does
// this task's artifact kind name a design SLOT — a model this platform's own store holds —
// or a build output that lives as a commit?
//
// The test is total and needs no table: projectstate.AllArtifactKinds is exactly the
// seventeen design slots, so `Mission`/`Glossary`/`Volatilities`/`CoreUseCases`/`System`
// resolve and `SRS`/`DetailedDesign`/`STP`/`Construction`/`Integration` — every construction
// lifecycle's kinds — do not. A platform release that added a design lifecycle would be
// carried automatically; one that respelled a construction kind into a slot name would fail
// Test_DesignSlotOfTask_SplitsTheRailsOnTheData rather than misroute a build.
//
// A REVIEW task is resolved through its `reviews` target, which is why the lifecycle is
// taken: the critique of a mission draft stages nothing, but it IS a mission-kind job, and
// its command slug and job mode both hang off that kind.
func designSlotOfTask(lc methodassets.Lifecycle, t methodassets.LifecycleTask) (projectstate.ArtifactKind, bool) {
	k := roundArtifactKind(lc, t)
	if k == nil {
		return 0, false
	}
	return *k, true
}

// ---------------------------------------------------------------------------
// THE DESIGN ARM (stage 4b1 Task 10)
//
// This is the co-author session's command sequence, reproduced inside the generic child
// against the same agenticJobAccess the construction rail uses. What it deliberately does
// NOT reproduce, and why, is written at each site:
//
//   - beginSession / mintCred / RailOpenBranch are GONE from the per-task path: the child
//     opens its branch and PR ONCE, at openActivityRow, before the first task runs. The
//     retired session opened a branch per KIND, because a kind was a whole workflow.
//   - the RESUME PROBE is gone. readBackCommittedModelOn was re-run first when
//     state.resumeFromReadBack was set, and the setter this arm removes is openPR faulting
//     AFTER the read-back: the child opens its branch and PR ONCE, at openActivityRow, before
//     any dispatch, so there is no post-read-back rail step left to fault into that marker.
//     THE FIRST DRAFT OF THIS COMMENT CLAIMED THE MARKER HAD NO OTHER SETTER, AND THAT WAS
//     FALSE (Task 10 review, D): the marker's own doc names ANY critique-round fault as a
//     second one. What replaces that half is the arm below — a critique fault holds the gate
//     for a human instead of arming a probe — and what replaces neither is a crash
//     mid-dispatch, which is carried as an earmark rather than silently.
//   - the AMENDMENT no-change guard is gone with the amendment branch scheme it defended
//     (R12 retires `-amend-N` in 4b2); a send-back's redraft runs on the same activity branch
//     and re-stages, which the round's own subject ref is what makes visible.
//   - StageDraftFailed is gone: the child has no per-session human recovery gate, so a
//     terminal DRAFT failure records a FAILED attempt and fails the walk with the diagnostic,
//     exactly as Task 9's compute failure does. The operator's repair is Task 12's. A terminal
//     CRITIQUE failure is a different thing and takes the never-crash arm — see
//     produceDesignArtifact.
// ---------------------------------------------------------------------------

// produceDesignArtifact is one design task's whole production: submit the job its command
// names, observe it on the shared ladder, read back what it committed on the activity
// branch, and stage that as this task's output.
//
// A DISPATCH task drafts and stages a MODEL. A REVIEW task's job is its agent critics, which
// commit a critique VERDICT and no model — so it stages nothing and reports the verdict
// through the producedSubject's Outcome, which runAgentReviewers turns into a round verdict.
// One function, because the two differ in the read-back alone.
//
// A FAILED CRITIQUE NEVER FAILS THE WALK (Task 10 review, F1), and this is the retired rail's
// whole never-crash discipline: coauthorartifact.go routed ALL THREE critique faults — a
// terminal job failure, a rejected dispatch, a missing verdict — to the human gate, and only
// the third of them survived the first draft of this arm. The defect that made it is not
// theoretical and it is unrecoverable: a red `mission-critique` run failed the child, the pump
// propagated the error with NO head-state record, the row already had StartedAt so
// PumpWroteRow answered true, and isActivityDispatchable then answered false FOREVER — no gate
// to answer, no re-open, and nothing in the ledger saying why. So a critique that did not
// succeed returns a FAILED producedSubject with a NIL error: criticVerdictFor maps it to an
// abstention with judged=false, and runGate holds the gate for a human whatever the review
// policy says. The diagnostic rides the attempt and the round's verdict, so what happened is
// on the record; what does not happen is the activity dying.
func (wf *csWorkflows) produceDesignArtifact(
	ctx workflow.Context, tc taskContext, kind projectstate.ArtifactKind,
) (producedSubject, error) {
	attemptID := projectstate.AttemptID(string(tc.In.ActivityID), projectstate.MethodTask(tc.Task.ID), tc.Attempt)
	critique := tc.Task.Kind == methodassets.LifecycleTaskReview
	// A SEND-BACK'S STEER rides the redraft's operator_note, as it does for construction. Gated
	// on its own marker: an old history dispatched the redraft without it.
	if !critique && workflow.GetVersion(ctx, changeDesignOperatorNoteDelivery, workflow.DefaultVersion, 1) >= 1 {
		carryWalkFeedback(ctx, tc)
	}
	obs, err := wf.runDesignJob(ctx, tc, kind)
	if err != nil {
		// A REJECTED DISPATCH is the second of the three faults: an unresolvable repo target, an
		// empty pipeline handle, a submit the venue refused. For a critique it holds the gate; for
		// a draft it fails the walk, because there is no artifact and no gate that could stand in
		// for one.
		return designFaultSubject(ctx, tc, attemptID, err.Error(), critique), critiqueSafeError(err, critique)
	}
	// A draft whose task declares an upstream route may have stopped on a defect upstream
	// rather than drafting (FIX-044): its report is judged before its outcome is.
	if !critique && len(tc.Task.SendsUpstreamTo) > 0 &&
		workflow.GetVersion(ctx, changeUpstreamDefectRoute, workflow.DefaultVersion, 1) >= 1 {
		if subject, routed, rerr := wf.routeUpstreamDefect(ctx, tc, attemptID, obs); routed {
			return subject, rerr
		}
	}
	if obs.Phase != PipelineSucceeded {
		// The job RAN and FAILED (the draft failed, or the required CI check went red). Inferring
		// success from a non-success phase is the one thing this arm must never do (§0d.4's
		// anti-wedge rule, kept as its loud half) — but for a critique "loud" means a held gate,
		// not a dead activity.
		detail := dispatchJobFailedDetail(jobLabelDesign, tc.Task.ID, obs)
		return designFaultSubject(ctx, tc, attemptID, detail, critique),
			critiqueSafeError(temporal.NewNonRetryableApplicationError(detail, "DesignJobFailed", nil), critique)
	}
	if critique {
		return wf.readBackCritique(ctx, tc, kind, attemptID)
	}
	return wf.stageDesignDraft(ctx, tc, kind, attemptID)
}

// designFaultSubject is the FAILED producedSubject a design fault leaves behind, and it logs
// the critique arm at Warn so a held gate is not a silent one: the operator sees an activity
// waiting for them, and the log says the critic never answered.
func designFaultSubject(ctx workflow.Context, tc taskContext, attemptID, detail string, critique bool) producedSubject {
	if critique {
		workflow.GetLogger(ctx).Warn("the critique job did not answer; the gate will hold for a human rather than failing the activity",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "detail", detail)
	}
	return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, Detail: detail}
}

// critiqueSafeError swallows a design fault's error for a CRITIQUE and returns it for a DRAFT.
// It is one function rather than two arms at two call sites so the rule cannot be applied at
// one fault and forgotten at the other, which is exactly how F1's gap was made.
func critiqueSafeError(err error, critique bool) error {
	if critique {
		return nil
	}
	return err
}

// The two job LABELS the shared dispatch machinery names in an operator-facing sentence.
// They are the only thing that differs between the two arms' diagnostics, which is why they
// are two strings rather than two copies of the loop.
const (
	jobLabelDesign       = "design"
	jobLabelConstruction = "construction"
)

// dispatchJobFailedDetail is the one sentence a failed agentic job leaves behind, naming the
// task, the phase it reached and whatever the venue said.
func dispatchJobFailedDetail(label, taskID string, obs csPipelineObservation) string {
	detail := "the " + label + " job for task " + taskID + " reached terminal phase " + pipelinePhaseLabel(obs.Phase)
	if obs.Diagnostic != "" {
		detail += ": " + obs.Diagnostic
	}
	if obs.RunURL != "" {
		detail += " (" + obs.RunURL + ")"
	}
	return detail
}

// pipelinePhaseLabel names a pipeline phase for a HUMAN — the attempt's Detail, a log line —
// because a bare ordinal in an operator-facing sentence is a fact nobody can act on. The
// generated PipelinePhase carries no Stringer (contract.gen.go), and the schema-first rule
// keeps enum types method-free, so the naming lives beside its one caller. Exhaustive, so a
// new phase must be named rather than printed as a number.
func pipelinePhaseLabel(p PipelinePhase) string {
	switch p {
	case PipelinePending:
		return "pending"
	case PipelineRunning:
		return "running"
	case PipelineSucceeded:
		return "succeeded"
	case PipelineFailed:
		return "failed"
	case PipelineCancelled:
		return "cancelled"
	case PipelinePhaseUnknown:
		return "unknown"
	}
	return "unknown"
}

// stageDesignDraft is a DISPATCH task's read-back and staging: the typed model the job
// committed on the activity branch, staged into its slot so the reviewer reads the
// not-yet-merged draft.
func (wf *csWorkflows) stageDesignDraft(
	ctx workflow.Context, tc taskContext, kind projectstate.ArtifactKind, attemptID string,
) (producedSubject, error) {
	_, branch := wf.designVenue(ctx, tc.In.ProjectID, tc.In.ActivityID)
	model, branchVersion, err := wf.readBackDesignModelOn(ctx, tc.In.ProjectID, kind, branch)
	if err != nil {
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, Detail: err.Error()}, err
	}
	ref, err := wf.stageDesignOutput(ctx, tc, kind, model, branchVersion)
	if err != nil {
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, Detail: err.Error()}, err
	}
	return producedSubject{
		StagedRef: ref, AttemptID: attemptID, Outcome: projectstate.OutcomePassed,
		Detail: "drafted " + kind.WireName() + " on " + designBranchLabel(branch),
	}, nil
}

// designBranchLabel names where a draft landed, for the attempt's Detail. A dormant venue
// reads "main" rather than an empty string, because "" in a human-facing detail is a fact
// nobody can act on.
func designBranchLabel(branch string) string {
	if branch == "" {
		return mainBranch
	}
	return branch
}

// readBackCritique is a REVIEW task's read-back: the critique verdict its critics committed
// on the activity branch, mapped onto the producedSubject Outcome runAgentReviewers reads.
//
// THE SAFE DEFAULT IS KEPT, and it is the whole reason this is not three lines: a critique job
// that reported SUCCESS and committed NO verdict is a ran-but-incomplete job, and reading its
// silence as an approve would let an unreviewed draft sail to the human gate as if the critic
// had ratified it (coauthorartifact.go's readBackCritiqueOn argues this at length). So the
// empty carrier is OutcomeFailed carrying the diagnostic, which runAgentReviewers records as
// an abstention AND — because the critic did not judge — holds the gate for a human whatever
// the review policy says. NEVER an approve.
func (wf *csWorkflows) readBackCritique(
	ctx workflow.Context, tc taskContext, kind projectstate.ArtifactKind, attemptID string,
) (producedSubject, error) {
	_, branch := wf.designVenue(ctx, tc.In.ProjectID, tc.In.ActivityID)
	proj, err := wf.readProjectOnBranch(ctx, tc.In.ProjectID, branch)
	if err != nil {
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, Detail: err.Error()}, err
	}
	slot := slotForKind(proj, kind)
	switch slot.CritiqueVerdict {
	case projectstate.CritiqueVerdictApprove:
		// The notes ride an APPROVE too: the critique prompt's verdict discipline records
		// taste-level reservations as comments ON an approve, and dropping them would show the
		// founder a bare verdict with the rationale erased.
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomePassed, Detail: slot.CritiqueNotes}, nil
	case projectstate.CritiqueVerdictRevise:
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeRejected, Detail: slot.CritiqueNotes}, nil
	}
	return producedSubject{
		AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
		Detail: "the critique job for task " + tc.Task.ID + " reported success but committed no critique verdict for " +
			kind.WireName() + " — the read-back carrier is empty, so nothing judged this draft",
	}, nil
}

// designVenue resolves WHERE a design job runs and WHERE its output lands: the opaque
// per-project RepoRef the job dispatches into, and the branch it commits on.
//
// IT IS THE CHILD'S ONE NEW projectRepo READER, and that is a deliberate exception to R6/R8-22
// ("the child adds no new venue reader"), because the two rails give the verb two
// answers and a design job cannot take construction's. csWorkflows.gitEnabled — which every
// other reader in the child routes through — additionally refuses a GitLocal ref, and
// railEnabled answers FALSE for the deterministic GitLocal ref: correct for
// construction (its PR rail has never run against a filesystem venue, and the local merge job
// owns that merge) and wrong for design, whose branch → PR → merge lifecycle is exactly what
// that ref runs. Routing the design dispatch through gitEnabled would send it to the CENTRAL
// construction repo on every local boot — the wrong repo AND the wrong workflow file.
//
// The BRANCH is activityBranchName for BOTH rails (R12): spec §5.3 unifies on
// activity/{activityId}, which is the branch openActivityRow already opened when the PR rail
// is live, and which the design job creates on a local venue exactly as a construction job
// does. The per-artifact design-branch resolver that used to name the other branch is DELETED
// (stage 4b2) — that was the one release it survived unused for.
//
// An unresolvable project answers ("", "") — the dormant path: the RA falls back to its
// configured repo and the read-back/stage ride main, which is byte-for-byte the retired
// rail's dormant behaviour.
func (wf *csWorkflows) designVenue(ctx workflow.Context, projectID ProjectID, activityID ActivityID) (repo string, branch string) {
	ref, branch, ok := wf.designVenueRef(ctx, projectID, activityID)
	if !ok {
		return "", ""
	}
	return sourcecontrol.RepoRefString(ref), branch
}

// designVenueRef is designVenue BEFORE the ref is flattened to its string, and it is the
// child's one projectRepo read (designVenue now delegates, so there is still exactly one).
//
// The typed ref is what the RAIL verbs take, and openComputeBranch needs one: the string
// form exists because a dispatch target and a human-facing label want it, not because the
// rail's answer is a string. ok=false is the dormant venue — no rail bound, or a
// project the rail does not know — and its callers then ride main.
func (wf *csWorkflows) designVenueRef(
	ctx workflow.Context, projectID ProjectID, activityID ActivityID,
) (sourcecontrol.RepoRef, string, bool) {
	ref, ok := wf.projectRepo(ctx, projectID)
	if !ok {
		return sourcecontrol.RepoRef(""), "", false
	}
	return ref, activityBranchName(activityID), true
}

// designJobMode is the job_mode discriminator, read off the TASK KIND: a dispatch task drafts,
// a review task's own command critiques. That is the whole of what dispatchTarget carried on
// the retired rail, and it is now one field of the lifecycle data rather than an enum the
// Manager chose.
func designJobMode(t methodassets.LifecycleTask) string {
	if t.Kind == methodassets.LifecycleTaskReview {
		return jobModeCritique
	}
	return jobModeDraft
}

// runDesignJob submits the design job and observes it to a terminal phase.
//
// THE COMMAND IS THE LIFECYCLE'S (tc.Task.Command), not DesignCommandFor's. Both agree today
// — Test_DesignCommands_MatchTheLifecycleData pins that — but the data is the source of
// truth for what a task runs, and re-deriving it here would give the platform two answers to
// keep in step.
func (wf *csWorkflows) runDesignJob(
	ctx workflow.Context, tc taskContext, kind projectstate.ArtifactKind,
) (csPipelineObservation, error) {
	handle, err := wf.submitDesignJob(ctx, tc, kind)
	if err != nil {
		return csPipelineObservation{}, err
	}
	task := projectstate.MethodTask(tc.Task.ID)
	return wf.observeDispatchedJob(ctx, tc, handle, task, tc.Attempt, jobLabelDesign, nil), nil
}

// submitDesignJob composes and submits ONE design job: the dispatch inputs the seated
// aiarch-design.yml declares — the five design parameters plus the task-spec envelope
// (activity, task, spec hash, and the attempt the job runs under as its revision, the same
// meaning construction's revision has, ruling R10) — the per-project repo target, and that
// workflow file.
func (wf *csWorkflows) submitDesignJob(
	ctx workflow.Context, tc taskContext, kind projectstate.ArtifactKind,
) (pipelineHandle, error) {
	repo, branch := wf.designVenue(ctx, tc.In.ProjectID, tc.In.ActivityID)
	target, terr := designRepoTarget(repo)
	if terr != nil {
		return pipelineHandle{}, terr
	}
	// The branch is refreshed from main BEFORE its spec is hashed (FIX-038). A refused
	// refresh is a terminal fault for this dispatch: a draft fails, a critique holds its gate
	// (produceDesignArtifact). EARMARK: the design arm has no per-task operator hold, so a
	// refused DRAFT refresh fails the walk rather than parking it as construction does.
	refreshed, rerr := wf.refreshActivityBranch(ctx, tc.In)
	if rerr != nil {
		return pipelineHandle{}, rerr
	}
	if refreshed.RefreshRefused {
		return pipelineHandle{}, temporal.NewNonRetryableApplicationError(refreshed.Diagnostic, "ActivityBranchRefreshRefused", nil)
	}
	specHash, err := wf.dispatchSpecHash(ctx, tc)
	if err != nil {
		return pipelineHandle{}, err
	}
	attemptID := projectstate.AttemptID(string(tc.In.ActivityID), projectstate.MethodTask(tc.Task.ID), tc.Attempt)
	spec := agenticjob.PipelineSpec{
		ProjectID: agenticjob.ProjectID(tc.In.ProjectID),
		// A non-empty, well-formed step graph satisfies the RA's §2.1 pre-condition; the design
		// recipe lives in the project's own workflow file, so the step is a placeholder and the
		// DESIGN parameters ride on DispatchInputs.
		Steps: []agenticjob.PipelineStep{{
			Name:      "design",
			Toolchain: agenticjob.ToolchainRef(pipelineDefaultToolchain),
			Command:   []string{"sh", "-c", "true"},
		}},
		DispatchInputs: map[string]string{
			dispatchInputArtifactKind:  kind.WireName(),
			dispatchInputCommand:       tc.Task.Command,
			dispatchInputTargetBranch:  branch,
			dispatchInputPriorStateRef: "",
			dispatchInputJobMode:       designJobMode(tc.Task),
			dispatchInputActivityID:    string(tc.In.ActivityID),
			dispatchInputTaskID:        tc.Task.ID,
			dispatchInputSpecHash:      specHash,
			dispatchInputRevision:      attemptID,
		},
		TargetRepo: target,
	}
	if repo != "" {
		spec.WorkflowFile = designWorkflowFileName
	}
	// OPERATOR NOTES (design delivery). A design draft or critique carries the pending notes
	// exactly as a construction dispatch does; the key is added ONLY for a non-empty block, so a
	// no-note dispatch's inputs stay byte-identical. The version marker is called on every
	// dispatch and the behaviour is also gated on noteDelivery, so an old history replays
	// unchanged.
	carryNotes := tc.State.noteDelivery &&
		workflow.GetVersion(ctx, changeDesignOperatorNoteDelivery, workflow.DefaultVersion, 1) >= 1
	var notes renderedNotes
	if carryNotes {
		notes = pendingNotesBlock(tc.State, tc.Task.ID, attemptID)
		if notes.block != "" {
			// A note must never ride into a YAML that would reject it (§C.1.4): a repo seated
			// before aiarch-design.yml declared operator_note answers a dispatch carrying it
			// with 422 "Unexpected inputs provided". Converge the seated scaffold first, as
			// construction does; a failed sync dispatches nothing.
			if obs, ok := wf.syncScaffoldBeforeDispatch(ctx, tc.In.csIn(), &tc.State.walk.gf); !ok {
				return pipelineHandle{}, temporal.NewNonRetryableApplicationError(obs.Diagnostic, "ManagedScaffoldSyncRefused", nil)
			}
			spec.DispatchInputs[dispatchInputOperatorNote] = notes.block
		}
	}
	handle, err := wf.Acts.PipelineSubmitAgenticJob(ctx, spec)
	if err != nil {
		return pipelineHandle{}, err
	}
	if agenticjob.PipelineHandleIsZero(handle) {
		return pipelineHandle{}, temporal.NewNonRetryableApplicationError(
			"the design dispatch for task "+tc.Task.ID+" returned an empty pipeline handle", "EmptyPipelineHandle", nil)
	}
	if carryNotes {
		wf.settleCarriedNotes(ctx, tc.In.csIn(), tc.State, notes, attemptID, &tc.State.walk.gf, &tc.State.walk.headVersion)
	}
	return pipelineHandle{Name: agenticjob.PipelineHandleString(handle)}, nil
}

// observeDispatchedJob polls the job to a terminal phase on the ONE ladder both rails share,
// draining this task's inbox between polls, and NEVER infers success from exhaustion: a stuck
// job comes back as an explicit PipelineFailed with a neutral diagnostic.
//
// ONE LOOP FOR BOTH ARMS (stage 4b1 Task 11). The design and construction observe loops
// differed in exactly two things, and both are parameters here: the LABEL an operator-facing
// sentence names, and whether the PR's CI rollup is mirrored onto the head-state on the same
// cadence (gf — the construction rail's poll-loop verb, D-PA-GIT §5; nil, or a dormant
// forward, for the design arm and for the local profile). Everything else — the ladder, the
// episode capture, the exhaustion synthetic, the inbox rule — was already identical prose in
// two places.
//
// THE MISROUTE RULE (Task 8 review finding 1, written at drainPending). This loop receives on
// the task's own inbox while it waits, because a twenty-minute dispatch is exactly when an
// operator steers. What it can act on it acts on; what it cannot it parks in a LOCAL
// `deferred` slice and re-offers to the inbox when the loop ends — NEVER back into ws.pending,
// because drainPending runs at the top of every receive loop and would re-offer it
// immediately, and each iteration here builds a fresh workflow.NewTimer: the loop would spin,
// growing durable history as fast as it can loop, and the history budget would trip on an
// activity that did nothing. Re-offering at the end is what makes closeInbox report them as
// undelivered rather than losing them silently.
//
// A FAILED OBSERVE — of the job OR of the PR's CI rollup — is a warning and not a terminal.
// The design arm already read it that way; the retired construction loop RETURNED the error,
// which failed the whole activity over a single transient read of a venue it had already
// dispatched into — and (because runAttempt propagated it) left the activity stuck Running
// with no terminal record at all. One rule for both arms, and it is the safer one: a read of
// the venue is not the job's verdict, and the ladder's bound is what decides.
func (wf *csWorkflows) observeDispatchedJob(
	ctx workflow.Context, tc taskContext, handle pipelineHandle,
	task projectstate.MethodTask, attempt int, label string, gf *gitForward,
) csPipelineObservation {
	var (
		last     csPipelineObservation
		deferred []routedSignal
		// steered is the override COALESCING flag, and it is per DISPATCH (fix round 1). See
		// drainInboxWhileDispatching for the storm it bounds.
		steered bool
	)
	for poll := range maxObserveTotalPolls {
		obs, err := wf.observePipeline(ctx, handle)
		if err != nil {
			// A read of the venue is not the job's verdict. Treat a failed observe as
			// non-terminal and let the ladder's bound decide, rather than failing an activity
			// over one poll.
			workflow.GetLogger(ctx).Warn("observing the "+label+" job failed; the ladder keeps polling",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
		} else {
			ph := obs.Phase
			tc.State.pipelinePhase = &ph
			wf.mirrorCIRollup(ctx, tc, gf)
			if obs.Phase == PipelineSucceeded || obs.Phase == PipelineFailed {
				wf.captureEpisode(ctx, tc.In.csIn(), handle, obs, true, task, attempt)
				wf.reofferDeferred(ctx, tc, deferred)
				return obs
			}
			last = obs
		}
		deferred, steered = wf.drainInboxWhileDispatching(ctx, tc, deferred, steered)
		_ = workflow.Sleep(ctx, observeInterval(poll))
	}
	exhausted := csPipelineObservation{
		Phase:      PipelineFailed,
		Diagnostic: "the " + label + " job did not reach a terminal phase within the observation window",
		RunURL:     last.RunURL,
		Episode:    last.Episode,
	}
	// The stuck job still burned tokens, so it still owes the ledger a record (a gap when
	// nothing was mined) — never silent.
	wf.captureEpisode(ctx, tc.In.csIn(), handle, exhausted, true, task, attempt)
	wf.reofferDeferred(ctx, tc, deferred)
	return csPipelineObservation{Phase: exhausted.Phase, Diagnostic: exhausted.Diagnostic}
}

// mirrorCIRollup reads the PR's CI rollup once and mirrors it onto the head-state, on the
// observe cadence — the construction rail's own poll-loop verb, reached through the SAME
// helper it always used. A nil or dormant forward is a no-op, which is the design arm and
// every local profile.
//
// A failure is logged and swallowed for the reason observeDispatchedJob's doc gives: the
// mirror is a decoration on a head-state row, and the retired loop's returned error failed the
// activity over it.
func (wf *csWorkflows) mirrorCIRollup(ctx workflow.Context, tc taskContext, gf *gitForward) {
	if gf == nil || !gf.enabled {
		return
	}
	if _, err := wf.observeCIAndRecord(ctx, tc.In.csIn(), gf, &tc.State.walk.headVersion); err != nil {
		workflow.GetLogger(ctx).Warn("mirroring the PR's CI rollup failed; the ladder keeps polling",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
	}
}

// drainInboxWhileDispatching takes whatever is waiting on this task's inbox, NON-BLOCKING,
// and returns the messages this loop could not handle appended to deferred, plus whether an
// override has now been recorded for this dispatch.
//
// It handles exactly ONE kind: an operator OVERRIDE, which is recorded as the operator note
// the construction rail already records for one, so a steer sent during a twenty-minute draft
// lands in the ledger instead of being logged as too-late twenty minutes later. A decision or
// a redraft belongs to the gate that has not opened yet; it is deferred, not answered.
//
// ONE OVERRIDE PER DISPATCH, and the rest are logged too-late (fix round 1). MEASURED before the
// bound existed: 65 overrides delivered to a live dispatch became 65 SEQUENTIAL
// recordOperatorNote writes from one coroutine while a sibling fork branch wrote its own
// attempts, and the per-activity CAS genuinely exhausted — MutateConflictExhausted, an activity
// killed by an operator pressing a button repeatedly. The bound is the honest reading as well as
// the safe one: an override is a DECISION about the dispatch in flight, a second one says nothing
// new about it, and the operator's next decision belongs to the next attempt. The façade caps one
// note's SIZE (maxOperatorNoteBodyBytes) and nothing capped the RATE.
func (wf *csWorkflows) drainInboxWhileDispatching(
	ctx workflow.Context, tc taskContext, deferred []routedSignal, steered bool,
) ([]routedSignal, bool) {
	if tc.Inbox == nil {
		return deferred, steered
	}
	// The overrides of THIS pass, collected before ANY of them is written — see
	// recordGateOverrides. Collecting first is the whole fix: writing inside the receive loop is
	// what made a storm one CAS write per signal.
	var storm []*operatorOverrideSignal
	for {
		var msg routedSignal
		if !tc.Inbox.ReceiveAsync(&msg) {
			break
		}
		if !routedPayloadPresent(msg) {
			workflow.GetLogger(ctx).Error("a routed signal reached a dispatch with no payload for its kind; dropped",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "kind", msg.Kind)
			continue
		}
		if msg.Kind == routedKindOverride {
			storm = append(storm, msg.Override)
			continue
		}
		deferred = append(deferred, msg)
	}
	switch {
	case len(storm) == 0:
		return deferred, steered
	case steered:
		// A LATER pass's overrides are too late for a dispatch that already carries one: the job
		// has been steered, and the operator's next decision belongs to the next attempt.
		workflow.GetLogger(ctx).Info("this dispatch already carries an operator override; the later ones are too late for it",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "dropped", len(storm))
		return deferred, steered
	}
	wf.recordGateOverrides(ctx, tc, storm)
	return deferred, true
}

// recordGateOverrides writes the overrides one drain pass collected as ONE note PER NOTE KIND,
// with their texts in one body.
//
// THE DEFECT IT FIXES, reproduced twice (Task 11 review, finding 3 — first measured as a test
// artifact and then reproduced as a real one): a flood of overrides landing inside a drain window
// became one recordOperatorNote per signal, each a per-activity CAS write from this task's
// coroutine, while a sibling fork branch wrote its own attempts — and the CAS genuinely exhausted
// (MutateConflictExhausted), an activity killed by an operator pressing a button repeatedly. The
// façade caps one note's SIZE and nothing capped the RATE.
//
// GROUPING BY KIND rather than writing one note for all of them keeps the record readable: the
// note's Kind is what operatorNoteKindName renders and what PendingOperatorNotes reads to decide
// what rides the next dispatch, so a retry and a skip must not be folded into one note claiming to
// be either. Within a kind the texts join with the same separator renderOperatorNotes uses between
// notes, so the agent reads them exactly as it would have read several. FIRST-SEEN kind order, so
// the writes are deterministic under replay.
func (wf *csWorkflows) recordGateOverrides(ctx workflow.Context, tc taskContext, storm []*operatorOverrideSignal) {
	var order []projectstate.OperatorNoteKind
	byKind := map[projectstate.OperatorNoteKind]noteFeedback{}
	for _, sig := range storm {
		if sig == nil {
			continue
		}
		kind, ok := overrideNoteKind(sig.Override.Kind)
		if !ok {
			workflow.GetLogger(ctx).Error("an override with no note kind reached a dispatch; nothing recorded",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID)
			continue
		}
		held, seen := byKind[kind]
		if !seen {
			order = append(order, kind)
		} else if held.text != "" && sig.Override.Notes != "" {
			held.text += notesSeparator
		}
		held.text += sig.Override.Notes
		held.comments = append(held.comments, sig.Override.Comments...)
		byKind[kind] = held
	}
	for _, kind := range order {
		if err := wf.recordOperatorNote(ctx, tc.In.csIn(), tc.State, &tc.State.walk.headVersion,
			tc.State.walk.cred, kind, tc.Task.ID, byKind[kind]); err != nil {
			workflow.GetLogger(ctx).Error("the override could not be recorded; the dispatch runs on",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
		}
	}
}

// reofferDeferred puts the messages the dispatch could not answer back on the task's inbox,
// once, as the loop ends. SendAsync and no retry: the inbox has just been drained by this very
// loop so there is room, and a message that still does not fit is one closeInbox would have
// reported anyway. It is the ONLY correct destination — see drainInboxWhileDispatching for why
// ws.pending would spin the loop it came from.
func (wf *csWorkflows) reofferDeferred(ctx workflow.Context, tc taskContext, deferred []routedSignal) {
	if len(deferred) == 0 {
		return
	}
	ch, ok := tc.Inbox.(workflow.Channel)
	if !ok {
		return
	}
	for _, msg := range deferred {
		if !ch.SendAsync(msg) {
			workflow.GetLogger(ctx).Info("a signal deferred during dispatch did not fit back on the inbox; dropped",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "kind", msg.Kind)
		}
	}
}

// readBackDesignModelOn reads the typed model the job committed, on the activity branch when
// there is one and on main when the venue is dormant. An EMPTY slot after a job that reported
// success is a contract violation between the job and the read-back, and it is terminal: a
// retry cannot conjure a model the job never wrote.
//
// It returns the read-back substrate's own Version alongside the model, and that second
// return is load-bearing (QA F29): the branch's version and main's are two different
// documents, so the stage that follows must expect the BRANCH's — a fresh walk re-using a
// branch that already carries commits sees it advanced, and staging against a main-captured
// number would Conflict on its first attempt every time.
func (wf *csWorkflows) readBackDesignModelOn(
	ctx workflow.Context, projectID ProjectID, kind projectstate.ArtifactKind, branch string,
) (projectstate.ArtifactModel, projectstate.Version, error) {
	proj, err := wf.readProjectOnBranch(ctx, projectID, branch)
	if err != nil {
		// QA F36, RE-WIRED: the committed draft READS BACK MALFORMED. CI validated it green
		// (its Go mirror types the offending enum as a free string) and the server codec then
		// refuses the value, so the fault is neither infrastructure nor a CI failure and must
		// not read as either. projectstate.ReadBackDecodeFailedReason owns that wording and
		// had NO production caller left after the co-author files went — the guard had
		// degraded to a raw codec error on a failed walk. It is a walk terminal rather than a
		// human gate here (the child has no gate at a dispatch task's read-back), but it is a
		// NAMED one carrying the decode diagnostic, which is what a retry needs to be worth
		// running.
		if isRAContractMisuse(err) || isDecodeFault(err) {
			return nil, 0, temporal.NewNonRetryableApplicationError(
				projectstate.ReadBackDecodeFailedReason(err.Error()), "ReadBackDecodeFailed", nil)
		}
		return nil, 0, err
	}
	slot := slotForKind(proj, kind)
	if slot.Model == nil {
		return nil, 0, temporal.NewNonRetryableApplicationError(
			"the design job reported success but committed no "+kind.WireName()+" model to read back on "+
				designBranchLabel(branch), "ReadBackEmpty", nil)
	}
	if err := wf.admitDesignDraft(ctx, proj, kind, branch); err != nil {
		return nil, 0, err
	}
	return slot.Model, proj.Version, nil
}

// changeTier1Admission versions the Tier 1 admission of a design draft (FPC Task 6.3): a workflow
// that started before it keeps replaying without the call.
const changeTier1Admission = "fpc6-tier1-admission"

// admitDesignDraft holds the draft the job committed to Tier 1 before it is staged: the review
// Engine emits every generator that reads the artifact's kind over the branch's document and
// typechecks the siblings, and a local problem fails the task's staging as a task-output refusal
// naming every problem. The job's own putDraftModel ran the same check in-loop; this is the rail's
// copy, over the document as it was actually committed. A kind no generator reads (the computed
// plan slots, the mission, the glossary) admits with no problems, so the computed-slot staging
// writes need no call of their own.
func (wf *csWorkflows) admitDesignDraft(
	ctx workflow.Context, proj projectstate.Project, kind projectstate.ArtifactKind, branch string,
) error {
	if workflow.GetVersion(ctx, changeTier1Admission, workflow.DefaultVersion, 1) < 1 {
		return nil
	}
	doc, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		return fwmanager.MapError(err)
	}
	problems, err := wf.admissionProblems(ctx, proj.ID, proj.ModuleDir, string(doc), kind.WireName())
	if err != nil {
		return err
	}
	var local []string
	for _, p := range problems {
		if p.Severity == review.AdmissionLocal {
			local = append(local, strings.TrimSpace(p.Consumer+" "+p.Path+": "+p.Message))
		}
	}
	if len(local) == 0 {
		return nil
	}
	return temporal.NewNonRetryableApplicationError(
		fmt.Sprintf("the %s draft on %s is refused by Tier 1 admission: the generators that read it cannot build it (%d):\n  - %s",
			kind.WireName(), designBranchLabel(branch), len(local), strings.Join(local, "\n  - ")),
		"AdmissionRefused", nil)
}

// changeAdmissionLocalActivity versions WHERE Tier 1 runs: a workflow that recorded
// fpc6-tier1-admission before it asked the review Engine from the workflow body, and keeps doing
// so on replay (that call left no command in its history, so the marker's absence IS the old
// shape); every new execution asks through admitTier1Local.
const changeAdmissionLocalActivity = "admission-local-activity"

// tier1AdmissionTimeout bounds one Tier 1 pass (a local activity, three attempts). The pass emits every
// generator that reads the artifact and typechecks the siblings: about 0.6 s of CPU on the todomvc
// fixture, but 16-17 s on this repository's own project (Task 6.15, measured for every kind by the
// platform's TestAdmitTier1_UnderActivityBudget, which holds a pass to a quarter of this timeout), and a
// multiple of that on a loaded, CI-class worker. Two minutes keeps that headroom and is still short
// enough that a wedged pass is a visible failure rather than a silent stall. A local activity cannot
// heartbeat (the Go SDK keeps the workflow task alive for it instead), so this start-to-close timeout is
// the pass's only bound. EARMARK: a faster admission (one decode and one typecheck shared across
// kinds, or admitting only the consumers an edit reaches).
const tier1AdmissionTimeout = 2 * time.Minute

// admissionProblems asks the review Engine what Tier 1 says of the document. The call is CPU work
// (generators plus a typecheck) and a workflow task past Temporal's one-second deadline is killed,
// and generators in workflow code endanger determinism besides, so a new execution runs it as a
// LOCAL activity (the Engine is in-process; the activity is the workflow's own seam, not a
// network hop, and there is no worker-side registration to keep in step with a generated
// surface). A refusal is a RESULT of that activity (the problem list), never its error: the
// retry policy is bounded and applies only to a faulted Engine, so a draft that cannot build is
// not retried into the same answer three times.
func (wf *csWorkflows) admissionProblems(
	ctx workflow.Context, projectID projectstate.ProjectID, moduleDir, doc, kind string,
) ([]review.AdmissionProblem, error) {
	if workflow.GetVersion(ctx, changeAdmissionLocalActivity, workflow.DefaultVersion, 1) < 1 {
		problems, err := wf.Review.AdmitArtifact(fweng.Context{Context: context.Background()}, doc, kind, "", "")
		return problems, fwmanager.MapError(err)
	}
	cfg, goMod := "", ""
	if workflow.GetVersion(ctx, changeAdmissionAppgenConfig, workflow.DefaultVersion, 1) >= 1 {
		var err error
		if cfg, goMod, err = wf.moduleFiles(ctx, ProjectID(projectID), moduleDir); err != nil {
			return nil, err
		}
	}
	lctx := workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout: tier1AdmissionTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    3,
		},
	})
	var problems []review.AdmissionProblem
	if err := workflow.ExecuteLocalActivity(lctx, wf.admitTier1Local, doc, kind, cfg, goMod).Get(ctx, &problems); err != nil {
		return nil, err
	}
	return problems, nil
}

// changeAdmissionAppgenConfig versions the read of the module's appgen.json and go.mod that Tier 1
// is given: a workflow that ran admission before it asked the Engine with the empty config, and
// keeps doing so on replay (the read left Activity commands in its history).
const changeAdmissionAppgenConfig = "admission-appgen-config"

// moduleFiles reads the module's appgen.json and go.mod off the project's repo through the rail
// (main, the branch the venue's managed files live on; a design draft never edits them). The
// generators compose the module with that config and import its packages by that module path, so
// Tier 1 holds a draft to them: under the library defaults a module whose infra constructors
// return no error fails composition and every draft of that module is refused whatever it
// records. A project with no venue, or a module with no such file, is admitted with it empty: the
// library's defaults, and a module path inferred from the document.
func (wf *csWorkflows) moduleFiles(ctx workflow.Context, projectID ProjectID, moduleDir string) (appgenConfig, goMod string, err error) {
	repo, ok := wf.projectRepo(ctx, projectID)
	if !ok {
		return "", "", nil
	}
	cred, err := wf.mintCred(ctx, repo)
	if err != nil {
		return "", "", err
	}
	read := func(name string) (string, error) {
		file := name
		if dir := strings.Trim(moduleDir, "/"); dir != "" {
			file = dir + "/" + name
		}
		got, err := wf.Acts.RailReadManagedFile(ctx, repo, file, cred.toRail())
		if err != nil || !got.Found {
			return "", err
		}
		return string(got.Content), nil
	}
	if appgenConfig, err = read("appgen.json"); err != nil {
		return "", "", err
	}
	if goMod, err = read("go.mod"); err != nil {
		return "", "", err
	}
	return appgenConfig, goMod, nil
}

// admitTier1Local is the local activity body of admissionProblems. Its error is the Engine's own,
// mapped to the canonical Temporal type so a non-retryable Engine fault stops the retry policy at
// the first attempt; the problems, refusals included, come back as the result.
func (wf *csWorkflows) admitTier1Local(ctx context.Context, doc, kind, appgenConfig, goMod string) ([]review.AdmissionProblem, error) {
	problems, err := wf.Review.AdmitArtifact(fweng.Context{Context: ctx}, doc, kind, appgenConfig, goMod)
	return problems, fwmanager.MapError(err)
}

// readProjectOnBranch is the child's branch-aware whole-aggregate read. wf.readProject is the
// same call pinned to main; a design read-back must reach the branch the job committed on.
func (wf *csWorkflows) readProjectOnBranch(
	ctx workflow.Context, projectID ProjectID, branch string,
) (projectstate.Project, error) {
	env, err := wf.Acts.DesignSessionReadProjectOnBranch(ctx, projectstate.ProjectID(projectID), branch)
	if err != nil {
		return projectstate.Project{}, err
	}
	proj, derr := env.Decode()
	if derr != nil {
		// A DECODE IS A NAMED TERMINAL, not an anonymous one. The envelope came off committed
		// state, so a decode failure means the STORED document does not type — a retry cannot
		// change that, and the caller needs to be able to tell this apart from an
		// infrastructure read fault (QA F36). Naming it is what lets readBackDesignModelOn
		// render the human "why" for it.
		return projectstate.Project{}, temporal.NewNonRetryableApplicationError(
			"the committed project state did not decode: "+derr.Error(), decodeFaultErrType, nil)
	}
	return proj, nil
}

// stageDesignOutput stages one design task's read-back model as the task's output and returns
// the ref its review round cites.
//
// It goes through activityExecutionAccess.StageTaskOutput — the execution ledger's own verb,
// the same one Task 9's compute stages through — and NOT through the three designSessionAccess
// verbs the retired session used. That re-homing is what leaves stage 4b2 a facet it can
// delete rather than a rail with two owners.
//
// state.rowAdvanced() is deliberately NOT called, for the reason StageTaskOutput's own doc
// gives: it is the one verb on the facet that asserts no per-activity version, because the
// write lands on the branch while the row and its counter live on main.
//
// AND NEITHER IS state.walk.headVersion ADVANCED, unless the venue is dormant. headVersion is
// the run's belief about MAIN; a branch write returns the BRANCH's next number, and storing
// that as main's would make the next main write (the round open, the verdict, the commit) CAS
// against a number from another document. When the branch is "" the two are the same document,
// and then the advance is exactly the read-your-writes seed every other write here keeps.
func (wf *csWorkflows) stageDesignOutput(
	ctx workflow.Context, tc taskContext, kind projectstate.ArtifactKind,
	model projectstate.ArtifactModel, branchVersion projectstate.Version,
) (string, error) {
	env, encErr := encodeModel(model)
	if encErr != nil {
		return "", fwmanager.MapError(encErr)
	}
	_, branch := wf.designVenue(ctx, tc.In.ProjectID, tc.In.ActivityID)
	in := tc.In
	state := tc.State
	var staged projectstate.StagedRef
	v, err := wf.applyRecoveringOnBranch(ctx, in.ProjectID, branch, branchVersion,
		func(expected projectstate.Version) (projectstate.Version, error) {
			sr, sErr := wf.Acts.ActivityExecutionStageTaskOutput(ctx, projectstate.ProjectID(in.ProjectID), expected,
				state.activityVersion, string(in.ActivityID), tc.Task.ID, branch, env, state.walk.cred.toProjectState())
			if sErr != nil {
				return 0, sErr
			}
			staged = sr
			return sr.Version, nil
		})
	if err != nil {
		return "", err
	}
	if branch == "" {
		state.walk.headVersion = v
	}
	return stagedRefString(staged, kind), nil
}

// applyRecoveringOnBranch is applyRecovering for a write that lands on a BRANCH: the same
// Conflict re-read→re-apply discipline, except the re-read asks that branch for its version
// rather than main for its own. Seeding a branch retry from main's number is how a stage that
// Conflicts once Conflicts twenty times and dies MutateConflictExhausted.
//
// branch == "" delegates, because then the branch IS main and one loop is better than two.
//
// IT DOES NOT CARRY TASK 7's TERMINALITY ARM, and the omission is deliberate rather than
// missed (Task 10 review, D). terminalAfterRowReread asks the ACTIVITY'S EXECUTION ROW whether
// it moved, and that row — with its per-activity counter — lives on MAIN: a branch write that
// Conflicts has nothing to do with the row's version, so re-seeding the run's copy of it from
// here would hand a main-scoped CAS a number a branch write produced, and "the row stood still"
// would read as terminal for a Conflict the row was never part of. That is the FALSE terminal
// the arm itself exists to prevent, arriving through the other door. Nor is the arm's other
// half reachable: both terminality Conflicts (an exited row, a decided round) are raised by
// row verbs, and the only verb that lands here is StageTaskOutput, which asserts no row
// version at all.
//
// THE CONSEQUENCE, recorded: a branch store that REFUSES this write for a reason that is not a
// race burns the whole bound and dies MutateConflictExhausted, where a main-scoped write would
// have been told so on its second attempt. The bound is maxMutateConflictAttempts and the
// diagnostic names the branch.
func (wf *csWorkflows) applyRecoveringOnBranch(
	ctx workflow.Context,
	projectID ProjectID,
	branch string,
	seed projectstate.Version,
	apply func(expected projectstate.Version) (projectstate.Version, error),
) (projectstate.Version, error) {
	if branch == "" {
		return wf.applyRecovering(ctx, projectID, seed, apply)
	}
	expected := seed
	for attempt := 0; ; attempt++ {
		v, err := apply(expected)
		if err == nil {
			return v, nil
		}
		if !isConflict(err) {
			return 0, err
		}
		if attempt+1 >= maxMutateConflictAttempts {
			return 0, temporal.NewNonRetryableApplicationError(
				"branch head-state conflict did not converge within bounded attempts",
				"MutateConflictExhausted", err)
		}
		proj, rerr := wf.readProjectOnBranch(ctx, projectID, branch)
		if rerr != nil {
			if isReadNotFound(rerr) {
				expected = 0
				continue
			}
			return 0, rerr
		}
		expected = proj.Version
		workflow.GetLogger(ctx).Info("branch head-state conflict; re-read the branch version and retrying",
			"branch", branch, "attempt", attempt+1, "nextExpectedVersion", expected)
	}
}

// ---------------------------------------------------------------------------
// THE CONSTRUCTION ARM (stage 4b1 Task 11)
//
// This is walkPhases' per-phase dispatch, reproduced for ONE lifecycle task instead of one
// flat phase, through the SAME helpers: submitCarryingNotes (the operator's steer rides the
// dispatch), submitPipeline → constructRepoTarget (the venue, where isGitLocalVenue
// recognition already lives — R6/R-D: no new projectRepo reader), the shared observe ladder with
// the PR's CI mirror on it, and the pending→resolved attempt pair on the execution ledger.
//
// WHAT IT DELIBERATELY DOES NOT REPRODUCE, and where each went:
//
//   - the FLAT WALK. walkPhases iterated in.Activity.Phases from index 0 and the run's
//     completedPhases skip-guard is what stopped a variance retry re-dispatching a finished
//     phase. The DAG replaces both: a task runs when its dependsOn have passed, and a passed
//     task is never ready again. in.Activity.Phases is not read at all (Step 1's finding: the
//     field's only readers were walkPhases and its own ProfileFor fallback).
//   - ProfileFor. The phase a dispatch names is tc.Phase.ID — the lifecycle's own phase id,
//     which is the SAME wire string ActivityMethodPhase carries — so nothing re-derives a
//     profile the walk did not schedule from.
//   - CommandFor. The command is tc.Task.Command, the lifecycle DATA. The two agree today
//     (CommandFor is itself a lookup into this data) and Test_ConstructionCommands_MatchTheLifecycleData
//     pins that; carrying the task's own field is what stops the platform holding two answers.
// WHAT IT DOES REPRODUCE, and the first draft of this task did not (fix round 1): the VARIANCE
// LOOP. handleVariance/executeOverride were the retired supervision loop's whole answer to a
// failed job — DECIDE through the intervention Engine, retry or take over up to
// maxVarianceAttempts, or escalate to a bounded operator override with a Skip terminal — and
// dropping it made a red CI run cost a whole activity once instead of ten dispatches and a human.
// It is reproduced HERE, per task, rather than in the walk: see runTaskVariance.
// ---------------------------------------------------------------------------

// produceConstructionChange runs ONE construction task: open the attempt the dispatch is
// about to burn, carry the operator's steer, submit the agentic job the task's command names,
// observe it to a terminal phase, and report what it did.
//
// IT STAGES NOTHING, and that is the whole difference from the design arm. A construction
// task's output is a COMMIT the agent pushed to activity/<id>; this store holds no model for
// it, so the producedSubject's StagedRef stays empty and gateSubjectRef falls to the PR (rung
// two) or the attempt (rung three) — byte-for-byte what openGateRound did on the retired rail.
// It is the SUPERVISION LOOP, not one dispatch: a failed job goes to the variance machinery,
// which re-dispatches under the intervention Engine's directive up to maxVarianceAttempts times
// and then escalates to the operator. `attempt` is 0-based and the budget is checked at the TOP,
// exactly as runAttempt's own loop did, so the tenth failure escalates rather than the eleventh.
//
// EACH DISPATCH IS ITS OWN NUMBERED ATTEMPT (state.nextTaskAttempt), while the WALK's revision
// does not move: a variance retry is not a send-back. That is why the returned subject carries
// AttemptRecorded — runTask must not file the last dispatch's outcome under the first attempt's
// number and erase the rest.
func (wf *csWorkflows) produceConstructionChange(ctx workflow.Context, tc taskContext) (producedSubject, error) {
	// THE SEND-BACK'S STEER (walk-local, carried in walkState.feedback across a continue).
	// Without this a redraft runs against the prompt that was just rejected, which is the
	// send-back doing nothing — the retired rail carried it as an ephemeral operator note and so
	// does this, through the same renderer and the same dispatch input. ONCE, before the loop:
	// carrySendBackFeedback appends a note per call, and the pending-note queue is what carries
	// it into every retry that follows.
	carryWalkFeedback(ctx, tc)
	typed := workflow.GetVersion(ctx, changeFailureCause, workflow.DefaultVersion, 1) >= 1
	var deferred []routedSignal
	// dispatches numbers every dispatch; attempt counts only those the work is to blame for, and is
	// what the budget and the Engine's AttemptCount read. A host fault is a dispatch and no attempt:
	// the walk waits (holdHostFault) and dispatches again, and a streak of them that outlives
	// hostFaultWindow goes to the operator instead.
	dispatches, attempt := 0, 0
	streak := hostFaultStreak{wait: hostFaultBackoffStart}
	for {
		if halt := wf.pumpHaltedBeforeDispatch(ctx, tc); halt != nil {
			return wf.constructionGaveUp(ctx, tc, deferred,
				projectstate.ActivityOutcomeUnknown, projectstate.PipelineCancelled,
				pumpHaltDetail(halt, dispatches+1))
		}
		if attempt >= maxVarianceAttempts {
			// Terminal: the supervision budget is spent. failVarianceExhausted's own record.
			return wf.constructionGaveUp(ctx, tc, deferred,
				projectstate.ActivityOutcomeUnknown, projectstate.VarianceExhausted,
				"construction supervision exceeded max attempts")
		}
		dispatches++
		tc.State.attempt = dispatches
		attemptID, obs, err := wf.dispatchConstructionOnce(ctx, tc)
		if err != nil {
			// A REJECTED DISPATCH fails the walk, and that is the retired rail's behaviour too:
			// submitPipeline's error propagated out of runPipeline and out of the supervision loop
			// without reaching handleVariance, because a dispatch that could not be submitted is a
			// wiring fault rather than a variance in the work. The scaffold-sync refusal, which the
			// rail DID route through variance, arrives as a failed observation instead (see
			// dispatchConstructionOnce).
			wf.reofferDeferred(ctx, tc, deferred)
			return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
				Detail: err.Error(), AttemptRecorded: attemptID != ""}, err
		}
		if obs.Phase == PipelineSucceeded {
			wf.reofferDeferred(ctx, tc, deferred)
			return producedSubject{
				AttemptID: attemptID, Outcome: projectstate.OutcomePassed,
				EpisodeID: episodeIDOf(obs), AttemptRecorded: true,
				Detail: "dispatched " + tc.Task.Command + " for " + tc.Phase.ID,
			}, nil
		}
		if subject, ended, serr := wf.endOnPlanBlocker(ctx, tc, deferred, attemptID, obs); ended {
			return subject, serr
		}
		if subject, ended, serr := wf.endOnRepeatedPlanDefect(ctx, tc, deferred, attemptID, obs); ended {
			return subject, serr
		}
		if subject, ended, serr := wf.endOnDesignDefect(ctx, tc, deferred, attemptID, obs); ended {
			return subject, serr
		}
		verdict, held, waited, spent, verr := wf.judgeFailedDispatch(ctx, tc, attemptID, obs, attempt, dispatches, deferred, typed, &streak)
		if waited {
			continue // a host fault, waited out: dispatch again
		}
		if spent {
			attempt++
		}
		deferred = held
		switch {
		case verr != nil:
			wf.reofferDeferred(ctx, tc, deferred)
			return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
				Detail: verr.Error(), EpisodeID: episodeIDOf(obs), AttemptRecorded: true}, verr
		case verdict == varianceRedispatch:
			continue
		case verdict == varianceNoProgress:
			subject, gerr := wf.constructionGaveUp(ctx, tc, deferred,
				projectstate.ActivityOutcomeUnknown, projectstate.NoProgress,
				"two consecutive attempts left the same tree and failed the same way, so another cannot change the result: "+
					dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs))
			subject.AttemptID, subject.EpisodeID, subject.AttemptRecorded = attemptID, episodeIDOf(obs), true
			return subject, gerr
		case verdict == varianceSentBack:
			wf.reofferDeferred(ctx, tc, deferred)
			return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
				Detail: dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs), EpisodeID: episodeIDOf(obs),
				AttemptRecorded: true, PlanDefectSentBack: true, PlanDefectNote: tc.State.planDefects[tc.Task.ID].note}, nil
		default:
			return wf.constructionExited(ctx, tc, deferred, attemptID, obs, verdict)
		}
	}
}

// changeGenerationRefused fences the construction loop's end on a generation refusal (ISS-034-3):
// new commands and a new decision in an existing history.
const changeGenerationRefused = "iss0343-generation-refused"

// endOnDesignDefect ends the construction loop at once on a failed dispatch whose cause is a defect
// of a committed design: a refusal a design slot owns, or a generation the design could not
// survive. ended is false for every other cause, and the loop judges the failure as usual.
func (wf *csWorkflows) endOnDesignDefect(
	ctx workflow.Context, tc taskContext, deferred []routedSignal, attemptID string, obs csPipelineObservation,
) (subject producedSubject, ended bool, err error) {
	if defect := upstreamDesignDefectOf(obs.Cause); defect != nil &&
		workflow.GetVersion(ctx, changeUpstreamDesignDefect, workflow.DefaultVersion, 1) >= 1 {
		subject, err = wf.endOnUpstreamDesignDefect(ctx, tc, deferred, attemptID, obs, defect)
		return subject, true, err
	}
	if refused, ok := obs.Cause.(*agenticjob.GenerationRefused); ok &&
		workflow.GetVersion(ctx, changeGenerationRefused, workflow.DefaultVersion, 1) >= 1 {
		subject, err = wf.endOnGenerationRefused(ctx, tc, deferred, attemptID, obs, refused)
		return subject, true, err
	}
	return producedSubject{}, false, nil
}

// endOnUpstreamDesignDefect is the construction loop's answer to a refusal a committed design slot
// owns. No attempt can cure a defect in a design slot the work is built on, so none is spent and
// none is retried. Where one committed slot alone owns the refusal, its amendment is the cure and
// the task holds for it (routeUpstreamDesignDefect); otherwise the activity ends here, and its
// detail says what to amend and why it was not routed.
func (wf *csWorkflows) endOnUpstreamDesignDefect(
	ctx workflow.Context, tc taskContext, deferred []routedSignal, attemptID string, obs csPipelineObservation,
	defect *agenticjob.WriteRefused,
) (producedSubject, error) {
	detail := upstreamDesignDefectDetail(defect)
	if workflow.GetVersion(ctx, changeUpstreamDesignRoute, workflow.DefaultVersion, 1) >= 1 {
		wf.reofferDeferred(ctx, tc, deferred)
		deferred = nil
		routed, ok, err := wf.routeUpstreamDesignDefect(ctx, tc, attemptID, obs, defect)
		if ok || err != nil {
			return routed, err
		}
		detail += "; not routed: " + routed.Detail
	}
	subject, err := wf.constructionGaveUp(ctx, tc, deferred,
		projectstate.ActivityOutcomeUnknown, projectstate.UpstreamDesignDefect, detail)
	subject.AttemptID, subject.EpisodeID, subject.AttemptRecorded = attemptID, episodeIDOf(obs), true
	return subject, err
}

// maxGenerationRefusedDetailBytes caps the generator's own words in an activity's failure detail.
const maxGenerationRefusedDetailBytes = 1024

// generationRefusedDetail is the failure detail of an activity ended by a generation refusal: which
// generator refused the committed design and why, the generator's words cut to a sensible length.
func generationRefusedDetail(gr *agenticjob.GenerationRefused) string {
	return fmt.Sprintf("upstream design defect: the committed design could not be generated (%s), and no attempt can cure it; amend the design it reads first: %s",
		gr.Generator, cutGeneratorWords(gr.Detail))
}

// cutGeneratorWords is the generator's own message, trimmed and cut to maxGenerationRefusedDetailBytes.
func cutGeneratorWords(detail string) string {
	d := strings.TrimSpace(detail)
	if len(d) > maxGenerationRefusedDetailBytes {
		cut := maxGenerationRefusedDetailBytes
		for cut > 0 && !utf8.RuneStart(d[cut]) {
			cut--
		}
		d = d[:cut] + "..."
	}
	return d
}

// changeGenerationRefusedRoute fences the send-back of a refused test plan (ISS-034-3): a new
// ledger read, a new Engine decision and a new outcome in an existing history.
const changeGenerationRefusedRoute = "iss0343-generation-refused-route"

// testPlanRefusalMarker is what the generators' own decoder prefixes a refusal of a component's
// test plan with (methodcheck: decode project.json: test plan: binding ...).
const testPlanRefusalMarker = "test plan:"

// refusesTestPlan reports whether the generator refused the component's own test plan, the
// artifact the lifecycle's send-back route (sendsBackTo) exists to re-open.
func refusesTestPlan(gr *agenticjob.GenerationRefused) bool {
	return strings.Contains(gr.Detail, testPlanRefusalMarker)
}

// generationRefusedPlanNote is the steer a refused test plan is sent back with.
func generationRefusedPlanNote(gr *agenticjob.GenerationRefused) string {
	return "The generator refused the committed test plan, so no scenario test could be generated from it (" +
		gr.Generator + "). Fix the binding it names: " + cutGeneratorWords(gr.Detail)
}

// endOnGenerationRefused is the construction loop's answer to a generation refusal: the committed
// design the generator reads is defective, so no attempt is spent, none is retried and the
// intervention Engine is not asked about a worker miss. Where the generator refused the
// component's own test plan and the task's lifecycle names a gate to send it back to, the plan is
// sent back (the Engine bounds the round trips, as for a reported plan defect); otherwise, or
// once the trips are spent, the activity ends here and its detail says what to amend.
func (wf *csWorkflows) endOnGenerationRefused(
	ctx workflow.Context, tc taskContext, deferred []routedSignal, attemptID string, obs csPipelineObservation,
	refused *agenticjob.GenerationRefused,
) (producedSubject, error) {
	wf.reofferDeferred(ctx, tc, deferred)
	reason, detail := projectstate.UpstreamDesignDefect, generationRefusedDetail(refused)
	if refusesTestPlan(refused) && projectstate.ReopensTestPlan(tc.Lifecycle, tc.Task) &&
		workflow.GetVersion(ctx, changeGenerationRefusedRoute, workflow.DefaultVersion, 1) >= 1 &&
		workflow.GetVersion(ctx, changePlanDefectRoute, workflow.DefaultVersion, 1) >= 1 {
		subject, routed, err := wf.sendRefusedPlanBack(ctx, tc, attemptID, obs, refused)
		if routed || err != nil {
			return subject, err
		}
		reason = projectstate.VarianceExhausted
		detail = "the test plan was sent back " + strconv.Itoa(maxGenerationRefusedPlanTrips) +
			" times and the generator still refuses it (" + refused.Generator + "): " + cutGeneratorWords(refused.Detail)
	}
	subject, err := wf.constructionGaveUp(ctx, tc, nil, projectstate.ActivityOutcomeUnknown, reason, detail)
	subject.AttemptID, subject.EpisodeID, subject.AttemptRecorded = attemptID, episodeIDOf(obs), true
	return subject, err
}

// maxGenerationRefusedPlanTrips is the round-trip bound the detail of an exhausted route names;
// the Engine owns the number (intervention.maxPlanDefectTrips) and the Manager reads its answer.
const maxGenerationRefusedPlanTrips = 2

// sendRefusedPlanBack asks the Engine what a plan defect on this ledger earns and, on a send-back,
// returns the subject that holds the task for the plan's redraft. routed is false when the trips
// are spent (or the ledger cannot be read), and the caller ends the activity.
func (wf *csWorkflows) sendRefusedPlanBack(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, refused *agenticjob.GenerationRefused,
) (subject producedSubject, routed bool, err error) {
	row, rerr := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(tc.In.ProjectID), string(tc.In.ActivityID))
	if rerr != nil {
		workflow.GetLogger(ctx).Error("delivery.generationRefused.unreadable; ending the activity",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", rerr.Error())
		return producedSubject{}, false, nil
	}
	trips := planDefectTrips(row, tc.Task.SendsBackTo)
	directive, derr := wf.Intervention.DecideOnVariance(fweng.Context{Context: context.Background()},
		intervention.ConstructionVariance{
			ProjectID:    intervention.ProjectID(tc.In.ActivityID),
			ActivityID:   intervention.ActivityID(tc.In.ActivityID),
			Kind:         intervention.PlanDefectReported,
			AttemptCount: trips,
			Policy:       wf.InterventionPolicy,
		})
	if derr != nil {
		return producedSubject{}, false, fwmanager.MapError(derr)
	}
	if directive != intervention.VarianceSendBack {
		return producedSubject{}, false, nil
	}
	tc.State.variance = nil
	tc.State.stage = StageDispatching
	note := generationRefusedPlanNote(refused)
	return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
		Detail: dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs), EpisodeID: episodeIDOf(obs),
		AttemptRecorded: true, PlanDefectSentBack: true, PlanDefectNote: note}, true, nil
}

// changeChildPumpHalted fences the child's side of the pump's halt signal (ISS-028-2): reading
// the signal, carrying it across a continue, and stopping the supervision loop on it. Its
// DefaultVersion arm is the walk that never heard of a halt, which is what a history recorded
// before the change replays as.
const changeChildPumpHalted = "delivery-child-pump-halted"

// observePumpHalt drains the pump's halt announcements into the walk and returns the halt the
// walk holds, nil when the pump has not halted. The first announcement wins. It only reads what
// is already buffered (ReceiveAsync), so it never parks the caller.
func observePumpHalt(ctx workflow.Context, state *constructState) *pumpHaltedSignal {
	if workflow.GetVersion(ctx, changeChildPumpHalted, workflow.DefaultVersion, 1) < 1 {
		return nil
	}
	ch := workflow.GetSignalChannel(ctx, signalPumpHalted)
	for {
		var msg pumpHaltedSignal
		if !ch.ReceiveAsync(&msg) {
			break
		}
		if state.walk.pumpHalt == nil {
			state.walk.pumpHalt = &msg
		}
	}
	return state.walk.pumpHalt
}

// pumpHaltedBeforeDispatch is the supervision loop's check, made before it opens or dispatches
// anything: the halt the pump announced, or nil to go on.
func (wf *csWorkflows) pumpHaltedBeforeDispatch(ctx workflow.Context, tc taskContext) *pumpHaltedSignal {
	halt := observePumpHalt(ctx, tc.State)
	if halt != nil {
		workflow.GetLogger(ctx).Warn("delivery.construction.pumpHalted",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "haltedOn", string(halt.HaltedOn))
	}
	return halt
}

// pumpHaltDetail names the halt a supervision loop stopped on and the dispatch it did not make.
func pumpHaltDetail(halt *pumpHaltedSignal, dispatch int) string {
	return "the project pump halted on " + string(halt.HaltedOn) + " at " + halt.HaltedAt.UTC().Format(time.RFC3339) +
		" (" + halt.Cause + "); construction supervision stopped before dispatch " + strconv.Itoa(dispatch)
}

// dispatchConstructionOnce is ONE dispatch of a construction task: the numbered attempt opened
// PENDING before the job it describes (so a run that dies mid-dispatch leaves an attempt that
// says it started and never resolved rather than nothing at all — openWorkAttempt's own reason,
// and what redraftDispatched reads), the submit, the observe, and the attempt RESOLVED against
// the terminal observation with the episode it burned as its evidence.
//
// The attempt pair is resolveWorkAttempt's, verbatim: one id, one attempt, two writes, and the
// episode append runs first so the id it cites is already on the ledger.
func (wf *csWorkflows) dispatchConstructionOnce(
	ctx workflow.Context, tc taskContext,
) (string, csPipelineObservation, error) {
	in := tc.In.csIn()
	task := projectstate.MethodTask(tc.Task.ID)
	unlock, lerr := lockBranchJobs(ctx, tc.State)
	if lerr != nil {
		return "", csPipelineObservation{}, lerr
	}
	defer unlock() // covers the error paths; the normal path releases at the terminal observation
	n := tc.State.nextTaskAttempt(task)
	attemptID := projectstate.AttemptID(string(tc.In.ActivityID), task, n)
	tc.State.workAttemptID = attemptID
	if err := wf.openWorkAttempt(ctx, in, tc.State, &tc.State.walk.headVersion, tc.State.walk.cred,
		task, n, attemptID); err != nil {
		return "", csPipelineObservation{}, err
	}
	// A note riding this attempt changed its inputs, so the result it comes back with is not a
	// repeat of the attempt before it. Send-back feedback and an operator's answer to an
	// escalation both arrive as pending notes, so this one reset covers them all.
	if tc.State.hasSteeringNotes() {
		delete(tc.State.lastFingerprint, tc.Task.ID)
	}
	dispatch, ok, err := wf.submitConstructionJob(ctx, tc, attemptID)
	if err != nil {
		// A REFUSED SUBMIT STILL RESOLVES ITS ATTEMPT (Task-11 round-2 defect D1). The attempt
		// above was opened PENDING so a run that dies mid-dispatch leaves a record saying it
		// started; returning here left it pending for a dispatch that will never resume, which
		// is the one state this pair's own comment forbids — and the caller reports
		// AttemptRecorded, so nothing downstream resolved it either. The failed resolve is
		// deliberately swallowed: the SUBMIT error is the cause and the one the walk must see.
		if rerr := wf.resolveWorkAttempt(ctx, in, tc.State, &tc.State.walk.headVersion, tc.State.walk.cred,
			task, n, attemptID, csPipelineObservation{Phase: PipelineFailed, Diagnostic: err.Error()}); rerr != nil {
			workflow.GetLogger(ctx).Error("the refused dispatch's attempt could not be resolved; it stays pending on the ledger",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "attemptId", attemptID, "err", rerr.Error())
		}
		return attemptID, csPipelineObservation{}, err
	}
	obs := dispatch.obs
	if ok {
		obs = wf.observeDispatchedJob(ctx, tc, dispatch.handle, task, n, jobLabelConstruction, &tc.State.walk.gf)
	}
	unlock()
	// Credit comes first: a credited run is a succeeded one, which the plan-defect, plan-blocker
	// and cause judges below all pass over, exactly as they pass over a run that succeeded.
	credit := workflow.GetVersion(ctx, changeAttemptGreenTip, workflow.DefaultVersion, 1) >= 1
	if credit {
		obs = creditGreenTip(obs)
		tc.State.noteTaskBase(tc.Task.ID, obs.Work)
	}
	obs = wf.judgePlanDefectReport(ctx, tc, attemptID, obs)
	obs = wf.judgePlanBlocker(ctx, tc, attemptID, obs)
	if workflow.GetVersion(ctx, changeFailureCause, workflow.DefaultVersion, 1) >= 1 {
		obs = wf.settleFailureCause(ctx, tc, attemptID, obs)
	}
	// A pass ends the task's round: whatever runs it again (a send-back, a restage) is a new round,
	// whose work is measured from where IT begins, never from a base the passed work is already past.
	if credit && obs.Phase == PipelineSucceeded {
		tc.State.endTaskRound(tc.Task.ID)
	}
	// A scaffold-sync refusal dispatched NOTHING, so there is no episode to capture and no run
	// to observe — but the attempt still resolves, as a failure, because an attempt left pending
	// is indistinguishable from a run that died.
	if rerr := wf.resolveWorkAttempt(ctx, in, tc.State, &tc.State.walk.headVersion, tc.State.walk.cred,
		task, n, attemptID, obs); rerr != nil {
		return attemptID, obs, rerr
	}
	return attemptID, obs, nil
}

// judgeFailedDispatch is what the construction loop does with a dispatch that did not succeed. A host
// fault (when causes are typed) is waited out and spends nothing (waited); anything else goes to the
// variance machinery, and spent says a redispatch it chose is an attempt the work is to blame for.
func (wf *csWorkflows) judgeFailedDispatch(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, attempt, dispatches int,
	deferred []routedSignal, typed bool, streak *hostFaultStreak,
) (verdict varianceVerdict, held []routedSignal, waited, spent bool, err error) {
	if typed && faultClassOf(obs.Cause) == agenticjob.FaultHost && !obs.RefreshRefused {
		var escalated bool
		verdict, held, escalated, err = wf.holdHostFault(ctx, tc, obs, dispatches, deferred, streak)
		return verdict, held, !escalated && err == nil, false, err
	}
	streak.reset()
	verdict, held, err = wf.runTaskVariance(ctx, tc, attemptID, obs, attempt, deferred)
	return verdict, held, false, verdict == varianceRedispatch && err == nil, err
}

// changeUpstreamDesignDefect versions the construction loop's end of an activity on a refusal a
// committed design slot owns: a new command in an existing history.
const changeUpstreamDesignDefect = "blk282-upstream-design-defect"

// changeUpstreamDesignRoute versions the route that, before that end, sends a refusal one committed
// design slot alone owns back to the slot's amendment (ISS-028-2): new commands in an existing
// history, and a "not routed" detail on the end.
const changeUpstreamDesignRoute = "iss0282-upstream-design-route"

// upstreamDesignDefectOf is the refusal a failed dispatch's cause carries when it is a committed design
// slot's defect rather than the work's: the Method write gate refused a write, and every Error finding it
// named is owned by a design slot (a construction task's artifact is never one, so the slot is always
// another one). Nil for any other cause, for a refusal with no finding, and for one with a finding no
// design slot owns: that refusal the agent can still fix. The caller routes the refusal to the owning
// slot's amendment when exactly one slot owns it (routeUpstreamDesignDefect), and ends the activity
// otherwise.
func upstreamDesignDefectOf(c agenticjob.FailureCause) *agenticjob.WriteRefused {
	wr, ok := c.(*agenticjob.WriteRefused)
	if !ok || len(wr.Findings) == 0 {
		return nil
	}
	for _, f := range wr.Findings {
		if f.OwnerSlot == "" {
			return nil
		}
	}
	return wr
}

// upstreamDesignDefectDetail is the failure detail of an activity ended by a design slot's defect: the
// slots to amend, every rule id and the first finding's message.
func upstreamDesignDefectDetail(wr *agenticjob.WriteRefused) string {
	var slots, rules []string
	for _, f := range wr.Findings {
		if !slices.Contains(slots, f.OwnerSlot) {
			slots = append(slots, f.OwnerSlot)
		}
		if !slices.Contains(rules, f.RuleID) {
			rules = append(rules, f.RuleID)
		}
	}
	return fmt.Sprintf("upstream design defect: the committed %s design (%s) refuses the %s write, and no attempt can cure it; amend it first: %s",
		strings.Join(slots, ", "), strings.Join(rules, ", "), wr.Verb, wr.Findings[0].Message)
}

// hostFaultStreak is the run of consecutive host faults the construction loop is waiting out: when the
// first of them was seen, and how long to wait before the next dispatch.
type hostFaultStreak struct {
	since time.Time
	wait  time.Duration
}

// reset ends the streak: the next host fault starts a new one.
func (h *hostFaultStreak) reset() { *h = hostFaultStreak{wait: hostFaultBackoffStart} }

// holdHostFault is what the loop does with a dispatch that failed for the host's fault: it asks
// nobody and spends no attempt. It waits the streak's backoff (doubling, up to hostFaultBackoffMax) and
// returns with escalated false and no error, for the loop to dispatch again; once the streak has
// outlived hostFaultWindow it hands the operator the decision instead (escalated true, the verdict the
// operator's answer reached), and the streak starts over. An error is the wait's own (the workflow was
// cancelled) or the escalation's.
func (wf *csWorkflows) holdHostFault(
	ctx workflow.Context, tc taskContext, obs csPipelineObservation, dispatch int,
	deferred []routedSignal, streak *hostFaultStreak,
) (verdict varianceVerdict, held []routedSignal, escalated bool, err error) {
	detail := dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs)
	if streak.since.IsZero() {
		streak.since = workflow.Now(ctx)
	}
	if workflow.Now(ctx).Sub(streak.since) > hostFaultWindow {
		verdict, held, err = wf.escalateTaskVariance(ctx, tc, detail, deferred)
		streak.reset()
		return verdict, held, true, err
	}
	workflow.GetLogger(ctx).Warn("delivery.construction.hostFault",
		"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "dispatch", dispatch,
		"wait", streak.wait.String(), "detail", detail)
	if err := workflow.Sleep(ctx, streak.wait); err != nil {
		return varianceRedispatch, deferred, false, err
	}
	streak.wait = min(streak.wait*2, hostFaultBackoffMax)
	return varianceRedispatch, deferred, false, nil
}

// changeAttemptGreenTip versions crediting an attempt from the venue's work facts (creditGreenTip)
// and carrying the task's base on its later dispatches: a run that used to fail can now pass, one
// that used to pass can now fail, and a dispatch gains an input, so an execution that recorded no
// marker replays exactly as it ran.
const changeAttemptGreenTip = "bench-credit-green-tip"

// creditGreenTip is the credit decision; pure, so it replays. An attempt is judged by what the branch
// carries, not by whether this one run moved it: a run that committed and then timed out, or one that
// found the work an earlier attempt committed, passes when the venue ATTESTS that the branch carries
// work since the task's base and that the gate judged its tip green (the tip is the head the gate
// judged, or the gate's own record on it), and, for work this run did not make, that it lies inside the
// task's edit scope. And nothing passes without that: a run that succeeded at a
// tip the gate never judged is failed, which only tightens the gate. With no attested facts (the cloud
// arm, every job that is not an agent's construction run) the observation is unchanged.
//
// Only a run that ENDED, failed or succeeded, is judged: a cancelled run is the operator's (or the
// walk's) decision, and a pending, running or unknown one has no verdict to credit. A refused Method
// write is never credited either: it routes to the design review that owns the refusing rule
// (upstreamDesignDefectOf), and clearing its cause would lose that route.
func creditGreenTip(obs csPipelineObservation) csPipelineObservation {
	w := obs.Work
	if w == nil || !w.Attested || (obs.Phase != PipelineFailed && obs.Phase != PipelineSucceeded) {
		return obs
	}
	covered := greenAtTip(w)
	// Work this run did not make was never judged by the task's per-attempt edit scope (that gate
	// judges only its own run's diff), so it counts only when the venue attests it lies inside it.
	work := w.AdvancedThisRun || (w.NetWorkSinceBase && w.NetWorkInTaskScope)
	_, writeRefused := obs.Cause.(*agenticjob.WriteRefused)
	switch {
	case covered && work && !writeRefused:
		if obs.Phase != PipelineSucceeded {
			obs.CreditNote = "credited: the branch carries work since " + shortSHA(w.BaseSHA) +
				" and the gate is green at " + shortSHA(w.TipSHA) + "; the run itself: " + obs.Diagnostic
		}
		obs.Phase = PipelineSucceeded
		obs.Cause, obs.GateFailures, obs.Diagnostic, obs.ProgressFingerprint = nil, nil, "", ""
	case obs.Phase == PipelineSucceeded && !covered:
		d := demotionDetail(w)
		obs.Phase = PipelineFailed
		obs.Cause, obs.Diagnostic = &agenticjob.UnknownCause{Detail: d}, d
	}
	return obs
}

// demotionDetail is why a succeeded run whose tip the gate did not cover is failed: either the tip is
// a commit the gate never judged, or the gate judged it and did not find it green.
func demotionDetail(w *agenticjob.WorkFacts) string {
	const tail = ": nothing is credited without a fresh green gate at the tip"
	g := w.Gate
	if g != nil && w.TipSHA != "" && (w.TipSHA == g.HeadSHA || (g.RecordSHA != "" && w.TipSHA == g.RecordSHA)) {
		return "the gate did not pin a green verdict to the branch tip " + shortSHA(w.TipSHA) + tail
	}
	judged := ""
	if g != nil {
		judged = g.HeadSHA
	}
	return "the branch tip " + shortSHA(w.TipSHA) + " is not the commit the gate judged (" + shortSHA(judged) + ")" + tail
}

// greenAtTip is whether the gate judged the branch's tip green: the tip is the head the gate judged,
// or the gate's own record commit on it. A tip nobody named is never covered.
func greenAtTip(w *agenticjob.WorkFacts) bool {
	g := w.Gate
	if g == nil || !g.Green || w.TipSHA == "" {
		return false
	}
	return w.TipSHA == g.HeadSHA || (g.RecordSHA != "" && w.TipSHA == g.RecordSHA)
}

// shortSHA is a commit's first twelve characters, for a sentence a human reads.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// settleFailureCause is what the walk records as an attempt's cause, which is not always what the
// venue reported:
//
//   - a red gate is the RECORDED check run's truth, never the agent's word or the venue's summary
//     (FIX-054/018): the checks named are the ones the run the venue recorded on the branch for this
//     attempt holds as not passing, and a gate said to be red with no such run is unknown;
//   - a red attempt that left the tree and the failures of the attempt before it, having reached the
//     model, is noProgress.
func (wf *csWorkflows) settleFailureCause(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation,
) csPipelineObservation {
	// Called before any early return, so every attempt's history carries the marker.
	reportFirst := workflow.GetVersion(ctx, changePlanDefectPrecedence, workflow.DefaultVersion, 1) >= 1
	if obs.Phase == PipelineSucceeded {
		return obs
	}
	if _, ok := obs.Cause.(*agenticjob.GateRed); ok {
		failed, recorded := wf.gateTruth(ctx, tc, attemptID)
		if recorded && len(failed) > 0 {
			obs.Cause, obs.GateFailures = &agenticjob.GateRed{Checks: failed}, failed
		} else {
			obs.Cause = &agenticjob.UnknownCause{Detail: "the gate reported red checks but no check run on the branch holds them for attempt " + attemptID}
		}
	}
	if upstreamDesignDefectOf(obs.Cause) != nil {
		// A refusal a committed design slot owns is the root, whatever the tree looked like: it ends
		// the activity at the loop, and a repeat of it is no reason to call it noProgress.
		return obs
	}
	if _, blocked := tc.State.planBlockers[tc.Task.ID]; blocked {
		// An admitted plan blocker is new input routed to its owner (endOnPlanBlocker); its cause is
		// the gate's or the run's, never noProgress.
		return obs
	}
	if _, ok := obs.Cause.(*agenticjob.GenerationRefused); ok &&
		workflow.GetVersion(ctx, changeGenerationRefused, workflow.DefaultVersion, 1) >= 1 {
		// A refusal of the committed design is the root; it ends the activity at the loop.
		return obs
	}
	// An admitted plan-defect report is new input that no round has answered (an upheld unchanged
	// one is refused), so it is not "no progress": runTaskVariance sends the plan back first.
	_, reportAdmitted := tc.State.planDefects[tc.Task.ID]
	if obs.ReachedModel && obs.ProgressFingerprint != "" && !tc.State.hasSteeringNotes() &&
		obs.ProgressFingerprint == tc.State.lastFingerprint[tc.Task.ID] && (!reportFirst || !reportAdmitted) {
		obs.Cause = &agenticjob.NoProgressCause{Fingerprint: obs.ProgressFingerprint}
	}
	return obs
}

// gateTruth is the checks that did not pass in the CheckRun the venue recorded on the activity branch
// for this attempt, and whether one was recorded. It is read, never inferred: the branch holds the
// runner's own results (record-check-run writes them), which the agent that was judged by them could
// not have written.
func (wf *csWorkflows) gateTruth(ctx workflow.Context, tc taskContext, attemptID string) (failed []string, recorded bool) {
	proj, err := wf.readActivityBranchProject(ctx, tc.In)
	if err != nil {
		workflow.GetLogger(ctx).Warn("the recorded check run of a red gate could not be read",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "attemptId", attemptID, "err", err.Error())
		return nil, false
	}
	run, ok := selectCheckRun(&proj, string(tc.In.ActivityID), tc.Task.ID, "", []string{attemptID}, true)
	if !ok {
		return nil, false
	}
	for _, r := range run.Results {
		if r.Status != "pass" {
			failed = append(failed, r.CheckId)
		}
	}
	return failed, true
}

// changeBranchJobMutex versions lockBranchJobs: a new Lock would be a new coroutine block in
// a recorded history.
const changeBranchJobMutex = "delivery-activity-branch-job-mutex"

// lockBranchJobs serialises an activity's jobs on its one branch. Its tasks run as coroutines
// in this workflow, and a lifecycle may fork (two tasks sharing a predecessor run at once; stp
// and construction no longer do: construction waits on stpReview since Task 5.5), but one
// branch has one writer: the second job would otherwise hit "already checked out in another
// worktree" (31 such retries in RUN-007, reported as Infrastructure errors) and then work from
// a stale view. The lock spans one dispatch, submit to terminal observation, and never a
// variance loop, an escalation wait or a review gate, so a human never holds up the sibling.
// ContinueAsNew happens only with no task in flight, so a held lock never has to survive it.
// It belongs here rather than in the RA because an atomic verb cannot own a span from submit
// to observe. refuseBranchCheckedOut stays as the backstop; hitting it now means a defect.
func lockBranchJobs(ctx workflow.Context, state *constructState) (func(), error) {
	if workflow.GetVersion(ctx, changeBranchJobMutex, workflow.DefaultVersion, 1) < 1 {
		return func() {}, nil
	}
	if state.branchJobs == nil {
		state.branchJobs = workflow.NewMutex(ctx)
	}
	if err := state.branchJobs.Lock(ctx); err != nil {
		return nil, err
	}
	held := true
	return func() {
		if held {
			held = false
			state.branchJobs.Unlock()
		}
	}, nil
}

// varianceVerdict is what the variance machinery decided about a failed dispatch.
type varianceVerdict int

const (
	// varianceRedispatch: try the job again (Retry, Takeover, or an operator's Retry/Reassign/
	// Takeover override).
	varianceRedispatch varianceVerdict = iota
	// varianceSkipped: the operator SKIPPED the activity. It exits Skipped, which the pump reads
	// as Done so the dependents unblock — App A's "a skipped activity is an exit, not a stall".
	varianceSkipped
	// varianceEscalationTimedOut: nobody answered the escalation inside EscalationWaitTimeout.
	varianceEscalationTimedOut
	// varianceNoProgress: two consecutive attempts changed nothing and failed identically.
	varianceNoProgress
	// varianceSentBack: the attempt's admitted report re-opens the plan; the task holds.
	varianceSentBack
)

// runTaskVariance is handleVariance and executeOverride, through the child, for ONE task.
//
// WHY IT LIVES IN THE STRATEGY AND NOT IN THE WALK (architect Ruling 3(a)): the walk must not
// know that a task's output comes from a pipeline that can fail in a venue, and the DECIDE is a
// judgement about a DISPATCH — the intervention Engine is asked about a construction variance,
// which is not a thing a computed Project-Design task or a design critique has. The walker sees
// only the producedSubject this returns through, and the arch guard still passes.
//
// TWO DIFFERENCES FROM THE RETIRED LOOP, both structural:
//
//   - the operator's override arrives on THIS TASK'S INBOX, not on the shared
//     operatorOverride channel. A fork has two dispatches in flight and a shared
//     ReceiveChannel hands each message to exactly one of them, so an override aimed at the
//     escalated task would be eaten by its sibling — the hole the router closes. It is
//     TaskID-addressed, and whatever this loop cannot answer is parked in the local `deferred`
//     slice and re-offered when the task retires, never re-queued into ws.pending.
//   - a RETRY re-dispatches THIS TASK, not the activity's whole phase list from index 0. The
//     completedPhases skip-guard existed because the retired retry re-walked everything; the
//     DAG has no such re-walk, so there is nothing to skip.
func (wf *csWorkflows) runTaskVariance(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, attempt int, deferred []routedSignal,
) (varianceVerdict, []routedSignal, error) {
	detail := dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs)
	// The FLAGGED variance is the field the Activity Experience renders, and the retired
	// handleVariance set it before deciding anything.
	tc.State.variance = &FlaggedVariance{
		ProjectID: tc.In.ProjectID, ActivityID: tc.In.ActivityID, Summary: detail,
	}
	// `detail` carries the job's OWN diagnostic, and the log line must too. Wedge #4
	// cost a day of forensics because this line published only the ordinal
	// failureReason: ten identical "failureReason=1" lines said nothing, while the
	// observation sitting right here read "CONFLICT (content): Merge conflict in
	// .aiarch/state/project.json" — the whole answer, computed and then dropped.
	workflow.GetLogger(ctx).Error("delivery.construction.jobFailed",
		"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "attempt", attempt+1,
		"failureReason", int(deriveFailureReason(obs.Phase, obs.Diagnostic)),
		"detail", detail)
	// A REFUSED REFRESH IS HELD, NEVER RETRIED (FIX-038, architect ruling). main conflicts with
	// the branch outside what the structural resolver may settle; another dispatch would meet
	// the same conflict. The operator decides — resolve on the branch and Retry, or Skip — and
	// the conflicting paths are the variance's summary and the failed attempt's diagnostic.
	if obs.RefreshRefused {
		return wf.escalateTaskVariance(ctx, tc, detail, deferred)
	}

	kind := intervention.WorkerMiss
	count := int64(attempt)
	// A note waiting for the next attempt means that attempt's inputs differ, so this one is not
	// the last word however it failed (dispatchConstructionOnce restarts the comparison).
	report, reported := tc.State.planDefects[tc.Task.ID]
	// GetVersion is called unconditionally: a recorded history must see the same marker whether
	// or not this attempt reported.
	reportFirst := workflow.GetVersion(ctx, changePlanDefectPrecedence, workflow.DefaultVersion, 1) >= 1
	// progressRepeated is evaluated whatever the report says: it is what records this attempt's
	// fingerprint for the next comparison.
	repeated := !tc.State.hasSteeringNotes() && tc.State.progressRepeated(tc.Task.ID, obs.ProgressFingerprint)
	switch {
	case reportFirst && reported:
		// An admitted report is input no round has answered yet: projectstate.AdmitPlanDefects
		// refuses a binding an earlier trip upheld unchanged, so a report that reaches here is new
		// and gets its round before the repeat test. The Engine bounds the trips.
		kind, count = intervention.PlanDefectReported, report.trips
	case repeated:
		// A repeat is no progress whatever the agent says about it. The comparison carries across
		// a trip, so a plan the review upheld unchanged ends here: its report is refused, so it
		// never reaches the case above.
		kind = intervention.NoProgress
	case reported:
		kind, count = intervention.PlanDefectReported, report.trips
	}
	directive, derr := wf.Intervention.DecideOnVariance(fweng.Context{Context: context.Background()},
		intervention.ConstructionVariance{
			// ProjectID is deliberately fed from the ACTIVITY id, not the project id: the retired
			// handleVariance only ever carried this value and the Engine's refusal is on emptiness.
			// Do not "fix" it here — it would change what the Engine is asked about mid-wave.
			ProjectID:    intervention.ProjectID(tc.In.ActivityID),
			ActivityID:   intervention.ActivityID(tc.In.ActivityID),
			Kind:         kind,
			AttemptCount: count,
			Policy:       wf.InterventionPolicy,
		})
	if derr != nil {
		return varianceRedispatch, deferred, fwmanager.MapError(derr)
	}
	switch directive {
	case intervention.VarianceRetry, intervention.VarianceTakeover:
		// EXECUTE retry / takeover: re-dispatch. The prior pipeline already reached a terminal
		// before intervention was consulted, so there is nothing in flight to abandon.
		carryGateFailure(ctx, tc.In.csIn(), tc.State, tc.Phase.ID, tc.Task.ID, attemptID, obs)
		tc.State.stage = StageDispatching
		return varianceRedispatch, deferred, nil
	case intervention.VarianceGiveUp:
		return varianceNoProgress, deferred, nil
	case intervention.VarianceEscalate:
		return wf.escalateTaskVariance(ctx, tc, detail, deferred)
	case intervention.VarianceSendBack:
		// Not a variance any more: the work is parked, not failing.
		tc.State.variance = nil
		tc.State.stage = StageDispatching
		return varianceSentBack, deferred, nil
	case intervention.VarianceDirectiveUnknown:
		// Falls through to the unknown-directive error below.
	}
	// The zero value is VarianceDirectiveUnknown, so an unset or unrecognized engine decision
	// lands here and never reads as a retry.
	return varianceRedispatch, deferred, temporal.NewNonRetryableApplicationError(
		"intervention returned an unknown directive", "UnknownDirective", nil)
}

// escalateTaskVariance surfaces the variance to the operator and waits for their override on
// this task's inbox, BOUNDED by EscalationWaitTimeout. A timeout is a terminal, not a hang: the
// retired rail recorded EscalationTimedOut rather than waiting for an override that never comes.
func (wf *csWorkflows) escalateTaskVariance(
	ctx workflow.Context, tc taskContext, detail string, deferred []routedSignal,
) (varianceVerdict, []routedSignal, error) {
	// A halted pump parks no operator wait: the loop's next top-of-iteration check ends the activity.
	if wf.pumpHaltedBeforeDispatch(ctx, tc) != nil {
		return varianceRedispatch, deferred, nil
	}
	tc.State.setTaskView(tc.Task.ID, func(v *taskViewState) { v.redraftExhausted = false })
	// Named at the moment of escalation, not only at its terminal: an operator who opens the log
	// because an activity is waiting on them must be able to read WHAT they are being asked about.
	workflow.GetLogger(ctx).Warn("delivery.construction.escalated",
		"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "detail", detail,
		"window", wf.EscalationWaitTimeout.String())
	tc.State.enterHumanStage(ctx, StageAwaitingTakeover, tc.Task.ID, takeoverGateKey, wf.EscalationWaitTimeout)
	override, got, held := wf.awaitRoutedOverride(ctx, tc, deferred)
	if !got {
		tc.State.leaveHumanStage(ctx, tc.Task.ID, tc.In.Activity.activityTypeName(), gateOutcomeTimedOut)
		return varianceEscalationTimedOut, held, nil
	}
	tc.State.leaveHumanStage(ctx, tc.Task.ID, tc.In.Activity.activityTypeName(),
		gateOutcomeOverridePrefix+strings.ToLower(overrideKindName(override.Kind)))
	// The operator's steer is kept on the activity and — for a retry, takeover or reassign —
	// carried by the next dispatch. A skip's note is kept and never pending: nothing runs after
	// a skip. Identical to executeOverride's first act.
	if kind, ok := overrideNoteKind(override.Kind); ok {
		if err := wf.recordOperatorNote(ctx, tc.In.csIn(), tc.State, &tc.State.walk.headVersion,
			tc.State.walk.cred, kind, takeoverGateKey,
			noteFeedback{text: override.Notes, comments: override.Comments}); err != nil {
			return varianceRedispatch, held, err
		}
	}
	switch override.Kind {
	case OverrideRetry, OverrideReassign, OverrideTakeover:
		tc.State.stage = StageDispatching
		return varianceRedispatch, held, nil
	case OverrideSkip:
		return varianceSkipped, held, nil
	case OverrideUnknown:
		// The zero-value sentinel is not a real override kind, and guessing at one would run work
		// nobody asked for.
		return varianceRedispatch, held, temporal.NewNonRetryableApplicationError(
			"unknown operator override kind", "UnknownOverride", nil)
	}
	return varianceRedispatch, held, temporal.NewNonRetryableApplicationError(
		"unknown operator override kind", "UnknownOverride", nil)
}

// awaitRoutedOverride is awaitOverrideBounded over the task's own INBOX rather than the shared
// operatorOverride channel: the router already addressed the message to this task, so there is
// no filter here and no sibling can steal it.
//
// A timeout of 0 means wait forever, which is the supervised EscalateEverything mode's own
// behaviour and is preserved verbatim. Anything the escalation cannot answer — a gate decision,
// a redraft, a comment status — is parked in `deferred` and re-offered when the task retires;
// putting it back in ws.pending would spin the loop it came from (drainPending's rule).
func (wf *csWorkflows) awaitRoutedOverride(
	ctx workflow.Context, tc taskContext, deferred []routedSignal,
) (ActivityOverride, bool, []routedSignal) {
	if tc.Inbox == nil {
		return ActivityOverride{}, false, deferred
	}
	var timer workflow.Future
	if wf.EscalationWaitTimeout > 0 {
		timerCtx, cancel := workflow.WithCancel(ctx)
		defer cancel()
		timer = workflow.NewTimer(timerCtx, wf.EscalationWaitTimeout)
	}
	for {
		if tc.Drain != nil {
			// The receiver is what pulls an overflowed message through (drainPending): the router
			// never blocks, so a 65th override sits in ws.pending until a receive loop asks for it.
			tc.Drain()
		}
		var msg routedSignal
		timedOut := false
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(tc.Inbox, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, &msg) })
		if timer != nil {
			sel.AddFuture(timer, func(workflow.Future) { timedOut = true })
		}
		sel.Select(ctx)
		switch {
		case timedOut:
			workflow.GetLogger(ctx).Warn("the escalation window closed with no operator override",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID)
			return ActivityOverride{}, false, deferred
		case msg.Kind == routedKindOverride && msg.Override != nil:
			return msg.Override.Override, true, deferred
		case !routedPayloadPresent(msg):
			workflow.GetLogger(ctx).Error("a routed signal reached an escalation with no payload for its kind; dropped",
				"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "kind", msg.Kind)
		default:
			deferred = append(deferred, msg)
		}
	}
}

// constructionGaveUp records the ACTIVITY's terminal for a give-up the operator never had to
// answer — the spent supervision budget — and hands the walk a subject that stops it without a
// second terminal.
func (wf *csWorkflows) constructionGaveUp(
	ctx workflow.Context, tc taskContext, deferred []routedSignal,
	outcome projectstate.ActivityOutcome, reason projectstate.FailureReason, detail string,
) (producedSubject, error) {
	wf.reofferDeferred(ctx, tc, deferred)
	if err := wf.recordExecutionOutcome(ctx, tc.In.csIn(), tc.State, &tc.State.walk.headVersion,
		tc.State.walk.cred, outcome, reason, detail); err != nil {
		return producedSubject{}, err
	}
	tc.State.stage = StageExited
	workflow.GetLogger(ctx).Error("delivery.construction.gaveUp",
		"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "reason", int(reason), "detail", detail)
	return producedSubject{Outcome: projectstate.OutcomeFailed, Detail: detail, ActivityExited: true}, nil
}

// constructionExited records the ACTIVITY's terminal for the variance loop's two operator-facing
// answers, so the walk stops with the right one on the ledger rather than a re-derived guess.
func (wf *csWorkflows) constructionExited(
	ctx workflow.Context, tc taskContext, deferred []routedSignal,
	attemptID string, obs csPipelineObservation, verdict varianceVerdict,
) (producedSubject, error) {
	detail := dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs)
	if verdict == varianceSkipped {
		subject, err := wf.constructionGaveUp(ctx, tc, deferred,
			projectstate.ActivityOutcomeSkipped, projectstate.FailureReasonUnknown, "")
		// A skip is not a failure: the attempt that failed stays on the ledger with its own
		// diagnostic, and the ACTIVITY reads Skipped. The subject cites the skipped attempt so a
		// reader can follow what the operator was looking at.
		subject.AttemptID, subject.EpisodeID, subject.AttemptRecorded = attemptID, episodeIDOf(obs), true
		subject.Outcome, subject.Detail = projectstate.OutcomeSkipped, detail
		return subject, err
	}
	timedOut := "escalation timed out: no operator override within the escalation-wait window (underlying: " + detail + ")"
	subject, err := wf.constructionGaveUp(ctx, tc, deferred,
		projectstate.ActivityOutcomeUnknown, projectstate.EscalationTimedOut, timedOut)
	subject.AttemptID, subject.EpisodeID, subject.AttemptRecorded = attemptID, episodeIDOf(obs), true
	return subject, err
}

// constructionDispatch is what submitConstructionJob hands back: the handle when something
// was dispatched, or the refusal's own observation when nothing was.
type constructionDispatch struct {
	handle pipelineHandle
	obs    csPipelineObservation
}

// submitConstructionJob composes and submits ONE construction job. ok=false means the
// managed-scaffold sync refused and NOTHING was dispatched (§C.1.4: a note must never ride
// into a YAML that would reject it), with the refusal's observation in obs.
//
// The spec carries the lifecycle's own COMMAND and leaves Type/Variant zero, deliberately:
// dispatchInputsFor re-derives the command from that pair only for the caller that has no
// command to give, which is the retired rail. Passing both would be two answers to keep in
// step — the exact defect the "classify once, carry the result" comment on
// constructionActivity.Type describes, arriving one level down.
func (wf *csWorkflows) submitConstructionJob(
	ctx workflow.Context, tc taskContext, attemptID string,
) (constructionDispatch, bool, error) {
	in := tc.In.csIn()
	if tc.State.noteDelivery {
		if obs, ok := wf.syncScaffoldBeforeDispatch(ctx, in, &tc.State.walk.gf); !ok {
			return constructionDispatch{obs: obs}, false, nil
		}
	}
	// Refresh BEFORE the hash (FIX-038): the spec the job checks out must be the one hashed
	// here. A refused refresh dispatched nothing; its observation is the attempt's failure.
	refreshed, rerr := wf.refreshActivityBranch(ctx, tc.In)
	if rerr != nil {
		return constructionDispatch{}, false, rerr
	}
	if refreshed.RefreshRefused {
		return constructionDispatch{obs: refreshed}, false, nil
	}
	specHash, err := wf.dispatchSpecHash(ctx, tc)
	if err != nil {
		return constructionDispatch{}, false, err
	}
	// The task's base rides every dispatch after the first that measured one (creditGreenTip).
	var taskBase string
	if workflow.GetVersion(ctx, changeAttemptGreenTip, workflow.DefaultVersion, 1) >= 1 {
		taskBase = tc.State.taskBase[tc.Task.ID]
	}
	handle, err := wf.submitCarryingNotes(ctx, in, pipelineSpec{
		ProjectID:   tc.In.ProjectID,
		ActivityID:  string(tc.In.ActivityID),
		ComponentID: dispatchComponentID(tc),
		Phase:       tc.Phase.ID,
		Command:     tc.Task.Command,
		Revision:    attemptID,
		TaskID:      tc.Task.ID,
		SpecHash:    specHash,
		TaskBaseSHA: taskBase,
	}, tc.State, tc.Task.ID, attemptID, &tc.State.walk.gf, &tc.State.walk.headVersion)
	if err != nil {
		return constructionDispatch{}, false, err
	}
	return constructionDispatch{handle: handle}, true, nil
}

// dispatchComponentID is the component_id a dispatch carries: the activity's component, and for a
// venue job (which builds none) the activity's own id. The seated workflow requires the input and
// validates it as an id; nothing reads it for a job, whose spec names no component.
func dispatchComponentID(tc taskContext) string {
	if id := tc.In.Activity.ComponentID; id != "" || tc.Task.Kind != methodassets.LifecycleTaskJob {
		return id
	}
	return string(tc.In.ActivityID)
}

// dispatchSpecHash resolves the agent task spec of the task tc dispatches and returns its
// hash, which the dispatch carries as spec_hash. The spec is resolved over the project as
// the ACTIVITY BRANCH holds it (main when there is none yet) — the state the job checks out
// and resolves the spec over again before it starts, refusing on a different hash.
//
// It is WORKFLOW CODE over one generated read (designSessionAccess.readProjectOnBranch) and
// a pure function of what that read returned (the review Engine's DeriveTaskSpec reads the project
// document, the facts and the embedded method assets only), so it replays deterministically — the testing
// gate's own pattern; this package registers no handwritten activity. A spec that does not
// resolve is a defect in the data no retry can change, so it is terminal.
func (wf *csWorkflows) dispatchSpecHash(ctx workflow.Context, tc taskContext) (string, error) {
	proj, err := wf.readActivityBranchProject(ctx, tc.In)
	if err != nil {
		return "", fmt.Errorf("resolving the task spec of %s/%s: %w", tc.In.ActivityID, tc.Task.ID, err)
	}
	spec, err := deriveTaskSpec(wf.Review, &proj, string(tc.In.ActivityID), tc.Task.ID)
	if err != nil {
		return "", temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("the agent task spec of %s/%s does not resolve: %s", tc.In.ActivityID, tc.Task.ID, err.Error()),
			"TaskSpecUnresolved", err)
	}
	return spec.Hash, nil
}

// carryWalkFeedback turns the walk's own send-back notes into the ephemeral operator note the
// next dispatch carries. The walk keeps the steer in walkState.feedback (a string, keyed by
// the JUDGED task) and hands it to the strategy as taskContext.Feedback, so this is the point
// where a walk-local fact becomes a dispatch input.
//
// THE GATE IT NAMES is the task's own lifecycle PHASE, which is what the retired rail recorded
// (carrySendBackFeedback took lifecyclePhase.String()) — so a note rendered by either rail
// reads the same. A no-op when nothing was sent back, and a no-op off the note-delivery fence.
//
// The COMMENTS do not survive: walkState.feedback is signalNotes(fb), a string, so a
// send-back's anchored comments are already dropped by the walk itself (Task 8). Earmarked
// rather than papered over here — the renderer takes them and there is nothing to give it.
func carryWalkFeedback(ctx workflow.Context, tc taskContext) {
	if tc.Feedback == "" {
		return
	}
	carrySendBackFeedback(ctx, tc.In.csIn(), tc.State, tc.Phase.ID, &ReviewFeedback{Notes: tc.Feedback})
}

// episodeIDOf is the agentic episode a terminal observation carried, or "" when the venue
// mined none (the GitHub-Actions arm mines no episode in v1, and a lost run carries nothing).
// A ref nobody can follow is worse than an absent one.
func episodeIDOf(obs csPipelineObservation) string {
	if obs.Episode == nil {
		return ""
	}
	return obs.Episode.EpisodeID
}

// jobTaskStrategy is the JOB slot: a task the venue runs and no agent does (the M-ACCEPT
// milestone's acceptance run). The venue runs the task spec's checks over the activity branch and
// records the CheckRun, exactly as it does after an agent, and never starts one.
//
// ONE DISPATCH AND NO VARIANCE LOOP. A red check run is a VERDICT for the gate that judges it, not
// a variance in the work: re-dispatching the same checks over the same tree can only repeat it. So
// the strategy dispatches once, and its subject is passed whenever the attempt's CheckRun was
// recorded, red or green; the `testing` review then judges the run (acceptanceGateHeld). It fails
// only when the run left no record at all, the one thing no gate can judge.
type jobTaskStrategy struct{ wf *csWorkflows }

func (s jobTaskStrategy) Produce(ctx workflow.Context, tc taskContext) (producedSubject, error) {
	carryWalkFeedback(ctx, tc)
	tc.State.attempt = 1
	attemptID, obs, err := s.wf.dispatchConstructionOnce(ctx, tc)
	if err != nil {
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
			Detail: err.Error(), AttemptRecorded: attemptID != ""}, err
	}
	proj, rerr := s.wf.readActivityBranchProject(ctx, tc.In)
	if rerr != nil {
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
			Detail: rerr.Error(), EpisodeID: episodeIDOf(obs), AttemptRecorded: true}, rerr
	}
	run, ok := selectCheckRun(&proj, string(tc.In.ActivityID), integrationTaskID, "", []string{attemptID}, true)
	if !ok {
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, EpisodeID: episodeIDOf(obs),
			AttemptRecorded: true, Detail: dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs)}, nil
	}
	return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomePassed, EpisodeID: episodeIDOf(obs),
		AttemptRecorded: true, Detail: "acceptance run " + run.ID + " recorded"}, nil
}

// judgedTaskStrategy is the JUDGED slot, and it produces NOTHING — deliberately, and from
// the start rather than as a refusal. A review task's subject IS the output of the task its
// `reviews` field names, which runGate reads out of walkState.produced; a review that
// produced a subject of its own would be judging itself.
type judgedTaskStrategy struct{}

func (judgedTaskStrategy) Produce(_ workflow.Context, _ taskContext) (producedSubject, error) {
	return producedSubject{}, nil
}

// sdpComputeStrategy is the FIRST computation registered against the strategy table's
// THIRD row: a review task that names no `reviews` target, whose subject the platform
// DERIVES rather than dispatches. Spec §6/R7 — Project Design is deterministic, there are
// no agent-drafted steps, and the reviewer's job is to approve a plan and its cost.
//
// WHAT IT WRITES, and what it deliberately does not: see projectDesignComputedKinds and
// computeProjectPlanSlots (deliverymanager.go), which hold the whole derivation as a pure
// function. This type is the workflow half — the read, the eight staging writes, and the
// attempt.
//
// Recorded as a TaskAttempt with the ENGINE as actor, so a failed computation is visible
// and retryable exactly like a failed draft (architect Ruling 3(c)). A silent compute
// failure at M0 would be a project that never starts with nothing saying why.
type sdpComputeStrategy struct {
	wf  *csWorkflows
	eng sdpEngines
}

func (s sdpComputeStrategy) Produce(ctx workflow.Context, tc taskContext) (producedSubject, error) {
	attemptID := projectstate.AttemptID(string(tc.In.ActivityID), projectstate.MethodTask(tc.Task.ID), tc.Attempt)
	ref, defaulted, err := s.wf.computeProjectPlan(ctx, tc, s.eng)
	if err != nil {
		// The FAILED attempt is recorded by runTask from this producedSubject, and the error
		// is returned too: the attempt is what an operator reads, the error is what fails the
		// walk. Returning only one of them would either hide the failure or leave the ledger
		// silent about it.
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, Detail: err.Error()}, err
	}
	// PENDING, NOT PASSED (dct4 scenario commit-to-a-project-option). This row's producer IS
	// its own gate task (roundJudges), so the compute's attempt id and the gate's attempt id
	// are the SAME id — sdpReview:<revision+1>. Recording the computation as PASSED wrote the
	// gate's own verdict before any human had judged the plan: App A's completion rule reads
	// a phase as complete when its gate task's latest attempt passed, so the activity read
	// DONE for the whole M0 review window while the spend gate stood open. The computation
	// opens the attempt; passGateAttempt (or the send-back's reject) is what resolves it.
	return producedSubject{
		StagedRef: ref, AttemptID: attemptID, Outcome: projectstate.OutcomePending,
		// The defaulting rides the attempt's Detail because that is what the M0 screen reads
		// back: an assumed number the founder never saw is the one way a computed cost can
		// mislead. Task 14 renders the sentence; recording it is this task's.
		Detail: defaultedDetail(defaulted),
	}, nil
}

// computeProjectPlan derives the whole Project-Design plan and STAGES it, returning the
// ref the M0 round cites and the assumption families it had to default.
//
// Each of the eight slots is staged through activityExecutionAccess.StageTaskOutput — the
// execution ledger's own verb — and NOT through the three designSessionAccess verbs the
// retired SDP assembly used. That re-homing is what leaves stage 4b2 a facet it can delete
// rather than a rail with two owners.
//
// The subject the round cites is the SDP REVIEW's staged ref, the last of the eight: that
// is the artifact M0 judges, and it advances with every recompute, which is what lets the
// ledger say which revision of the plan a round looked at.
//
// AND IT STAGES ON THE SESSION BRANCH, which is what stageComputedSlot's own doc has
// claimed since stage 4b1 and what the caller did not do (the branch argument was ""). Two
// of the eight slots — 9 activityList and 10 network — are the ones project BIRTH commits
// on main, and StageArtifactForReview flips a slot to AwaitingReview: staged on main, the
// compute UN-COMMITTED the plan for the whole review window. From that moment every
// activity-scoped read 404s (committedActivityItem → committedPlanInputs requires slot 9
// committed) and M0's own decision could never be delivered, while the review engine's
// non-overridable spend floor holds M0 for a human under every preset. The project sat at
// OpenReviewRound forever. Staging on activity/<id> is also the design rail's ratified
// convention — draft and review on the session branch, main untouched until approve-merge
// — and completeProjectDesign is that approve-merge.
func (wf *csWorkflows) computeProjectPlan(
	ctx workflow.Context, tc taskContext, eng sdpEngines,
) (string, []string, error) {
	in := tc.In
	proj, err := wf.readProject(ctx, in.ProjectID)
	if err != nil {
		if isReadNotFound(err) {
			return "", nil, newError(fwmanager.FailedPrecondition,
				"cannot compute the project plan: project "+string(in.ProjectID)+" has no state")
		}
		return "", nil, err
	}
	slots, defaulted, err := computeProjectPlanSlots(proj, eng)
	if err != nil {
		return "", nil, err
	}
	branch := ""
	if onApproveMerge(ctx) {
		if branch, err = wf.openComputeBranch(ctx, tc); err != nil {
			return "", nil, err
		}
	}
	// The BRANCH's own version token, seeded from main because a freshly opened session
	// branch IS main's tip — and carried across the eight writes, which all land on it.
	// state.walk.headVersion is main's belief and must not move for them: feeding a branch
	// version into the next main-scoped CAS is the mistake applyRecoveringOnBranch warns of.
	branchVersion := tc.State.walk.headVersion
	ref := ""
	for _, slot := range slots {
		staged, sErr := wf.stageComputedSlot(ctx, in, tc.Task.ID, slot, tc.State, branch, &branchVersion)
		if sErr != nil {
			return "", nil, sErr
		}
		ref = staged
	}
	workflow.GetLogger(ctx).Info("delivery.projectDesign.computed",
		"activityId", in.ActivityID, "slots", len(slots), "defaulted", len(defaulted),
		"branch", designBranchLabel(branch))
	return ref, defaulted, nil
}

// openComputeBranch makes sure the session branch the compute stages on EXISTS, and returns
// it ("" for a dormant venue, which stages on main exactly as before).
//
// IT HAS TO BE OPENED HERE and nowhere else. The branch is designVenue's — activity/<id>,
// the one name both rails already use, not a second scheme — and on the PR-rail profile
// openActivityRow has already cut it. On a rail-dormant (GitLocal) profile nothing has:
// the design arm's branch is cut by the agentic job itself, and `projectDesign` dispatches
// no job at all. A branch write to a ref that does not exist reads an EMPTY subtree, so the
// store would either refuse ("no aggregate … but expectedVersion N != 0") or — worse, if it
// did not — commit a project.json holding these eight slots and nothing else.
// sourceControlAccess.openBranch creates it off main and is an idempotent no-op on both
// profiles when it is already there, which is why it can be asked unconditionally.
//
// A DORMANT VENUE STILL STAGES ON MAIN, and so still has wedge 3 — there is no second ref
// to stage on, so the only alternatives would be a different design. It is not a production
// state: both composition roots wire a Repo resolver (the local one answers the
// deterministic GitLocal ref for every project), so a dormant venue is a boot with no repo
// at all, which is a unit-test posture and not one a project runs in.
func (wf *csWorkflows) openComputeBranch(ctx workflow.Context, tc taskContext) (string, error) {
	repoRef, branch, ok := wf.designVenueRef(ctx, tc.In.ProjectID, tc.In.ActivityID)
	if !ok {
		return "", nil
	}
	if err := wf.railWithAuthRetry(ctx, func() error {
		_, e := wf.Acts.RailOpenBranch(ctx, repoRef, sourcecontrol.BranchName(branch),
			tc.State.walk.cred.toRail())
		return e
	}); err != nil {
		return "", err
	}
	return branch, nil
}

// stageComputedSlot stages ONE computed slot on `branch` and returns the ref a round can cite.
//
// state.rowAdvanced() is deliberately NOT called: StageTaskOutput is the one verb on the
// facet that asserts no per-activity version, because the write lands on the session
// branch while the row and its counter live on main. Bumping the run's row expectation
// after a write that never touched the row would make the NEXT row write fail its CAS.
//
// NEITHER IS state.walk.headVersion ADVANCED unless the venue is dormant — the same rule,
// and for the same reason, as stageDesignOutput: headVersion is the run's belief about
// MAIN, and a branch write returns the BRANCH's next number. branchVersion carries that
// one forward instead, so the eight writes chain read-your-writes on the branch.
func (wf *csWorkflows) stageComputedSlot(
	ctx workflow.Context, in deliveryActivityInput, taskID string,
	slot computedSlot, state *constructState, branch string, branchVersion *projectstate.Version,
) (string, error) {
	env, encErr := encodeModel(slot.Model)
	if encErr != nil {
		return "", fwmanager.MapError(encErr)
	}
	var staged projectstate.StagedRef
	v, err := wf.applyRecoveringOnBranch(ctx, in.ProjectID, branch, *branchVersion,
		func(expected projectstate.Version) (projectstate.Version, error) {
			sr, sErr := wf.Acts.ActivityExecutionStageTaskOutput(ctx, projectstate.ProjectID(in.ProjectID), expected,
				state.activityVersion, string(in.ActivityID), taskID, branch, env, state.walk.cred.toProjectState())
			if sErr != nil {
				return 0, sErr
			}
			staged = sr
			return sr.Version, nil
		})
	if err != nil {
		return "", err
	}
	*branchVersion = v
	if branch == "" {
		state.walk.headVersion = v
	}
	return stagedRefString(staged, slot.Kind), nil
}

// stagedRefString renders a StagedRef as the string SubjectRef.Ref carries. It names the
// KIND as well as the task, because Project Design stages EIGHT slots under one task id and
// a ref that named only the task could not say which of them a round judges.
func stagedRefString(ref projectstate.StagedRef, kind projectstate.ArtifactKind) string {
	return ref.ActivityID + ":" + ref.TaskID + ":" + kind.String() + "@v" + strconv.FormatInt(int64(ref.Version), 10)
}

// strategyFor resolves a task to its strategy SLOT from the lifecycle fields ALONE
// (R5: v0.9.0's field set, since parseLifecycles DisallowUnknownFields makes a new
// field a platform release), then reads that slot out of the registry. The table,
// one row per (kind × subject class) — three rows, and there is no fourth: a review
// task's own `command` runs its AGENT REVIEWERS, which runGate does, not strategyFor.
//
//	kind=dispatch, command!="" , artifactKind!="" , workerClass!=""  -> slot "dispatch"
//	kind=job     , command!="" , artifactKind!=""                    -> slot "job" (a venue job: no agent)
//	kind=review  , reviews!=""                                       -> slot "judged" (its subject is the judged task's output; it produces nothing of its own)
//	kind=review  , reviews==""  , artifactKind!=""                   -> slot "compute:<artifactKind>"
//
// The third row IS the carve-out that makes deterministic Project Design a generic
// child rather than a special case: ValidateLifecycle permits "a review that names no
// dispatch, in a lifecycle with no dispatch at all", so the compute must NOT be
// modelled as a task — that would be a method-assets release inside this wave. A
// review task with no `reviews` target has its subject produced by the strategy
// registered for its artifactKind.
func strategyFor(reg strategyRegistry, wf *csWorkflows, lc methodassets.Lifecycle, t methodassets.LifecycleTask) (taskStrategy, error) {
	slot, err := strategySlotFor(lc, t)
	if err != nil {
		return nil, err
	}
	ctor, ok := reg[slot]
	if !ok {
		return nil, newError(fwmanager.FailedPrecondition,
			"lifecycle "+lc.Type+" task "+t.ID+" needs strategy slot "+slot+", which nothing has registered")
	}
	return ctor(wf), nil
}

// strategySlotFor is strategyFor's table, split out so the resolution stays one readable
// switch and the registry lookup stays one line (gocyclo, and the two questions are
// genuinely separate: WHICH slot the data asks for, and whether anything filled it).
func strategySlotFor(lc methodassets.Lifecycle, t methodassets.LifecycleTask) (string, error) {
	switch t.Kind {
	case methodassets.LifecycleTaskDispatch:
		if t.Command == "" || t.WorkerClass == "" || t.ArtifactKind == "" {
			return "", newError(fwmanager.FailedPrecondition,
				"lifecycle "+lc.Type+" task "+t.ID+" is a dispatch with no command, workerClass or artifactKind; the platform's lifecycle data is malformed")
		}
		return strategySlotDispatch, nil
	case methodassets.LifecycleTaskJob:
		if t.Command == "" || t.ArtifactKind == "" {
			return "", newError(fwmanager.FailedPrecondition,
				"lifecycle "+lc.Type+" task "+t.ID+" is a job with no command or artifactKind; the platform's lifecycle data is malformed")
		}
		return strategySlotJob, nil
	case methodassets.LifecycleTaskReview:
		if t.Reviews != "" {
			return strategySlotJudged, nil
		}
		if t.ArtifactKind != "" {
			return strategySlotCompute(t.ArtifactKind), nil
		}
		return "", newError(fwmanager.FailedPrecondition,
			"lifecycle "+lc.Type+" task "+t.ID+" reviews nothing and names no artifact kind, so nothing can produce its subject")
	}
	return "", newError(fwmanager.FailedPrecondition,
		"lifecycle "+lc.Type+" task "+t.ID+" has task kind "+t.Kind+", which is neither dispatch, review nor job")
}

// ---------------------------------------------------------------------------
// THE WALK
// ---------------------------------------------------------------------------

// walkState is the walk's own bookkeeping. FOUR maps, and each earns its place:
//
//	byTask    each task's position. A revision is a DERIVED grouping everywhere else
//	          (spec §5.3) and stored nowhere; this is walk-local and rebuilt on resume.
//	revision  the counter the next round id is minted from.
//	feedback  the send-back notes a re-opened task must be re-dispatched WITH. Without
//	          it a redraft runs against the same prompt that was just rejected, which
//	          is the send-back doing nothing.
//	produced  what each task's strategy produced, keyed by TASK. This is how a review
//	          task reaches its JUDGED task's staged ref and attempt id: a review
//	          produces nothing of its own (judgedTaskStrategy), so without this map
//	          gateSubjectRef would fall to its third rung on every round and "the
//	          subject changes between rounds 1 and 2" could not hold.
//
// Those four are JSON-serialisable, which is what makes walkSnapshot possible. Two more
// are DELIVERY state, not walk state, and the signal router is what they are for:
//
//	inbox     one per RUNNING task, created when the task is scheduled. It is the ONLY
//	          channel a task coroutine receives from.
//	pending   messages the router took off a shared channel for a task that has no
//	          inbox yet. Flushed into the inbox at creation, carried across a continue.
type walkState struct {
	byTask   map[string]walkTaskState
	revision map[string]int64
	feedback map[string]string
	produced map[string]producedSubject
	inbox    map[string]workflow.Channel
	pending  map[string][]routedSignal
	// planDefects are admitted reports whose send-back round has not opened yet, by the task
	// that reported them; the value is the note the redraft is sent back with.
	planDefects map[string]string
	// planDefectGates are the gates a held task waits on when its send-back is not its own route
	// (sendsBackTo): a repeated plan defect escalated to the component's design (RUN-053).
	planDefectGates map[string]string

	// rec is the lifecycle-shape oracle's delivery hook, nil in production. It is here
	// rather than at the router because WHICH TASK received a message is the thing the
	// routing cases assert, and deliver is the one place that knows.
	rec walkDeliveryRecorder
}

// walkDeliveryRecorder observes which task a routed signal was delivered to. Its one
// production implementation is nil: the assertion "the gate acted on the override and the
// polling task did not" is about delivery, and a case that only checked the walk's
// terminal would pass with the override lost — a gate that never receives one just waits
// for its decision instead.
type walkDeliveryRecorder interface {
	signalDelivered(taskID, kind string)
	// signalDropped is the OTHER half, and it is not symmetry for its own sake: "the
	// message for a finished task was DROPPED" and "it was quietly buffered for the task's
	// next revision" are indistinguishable from the delivered side alone — neither ever
	// reaches an inbox in the run under test — and the second is the leak that lets an
	// override of revision 1 decide revision 2.
	signalDropped(taskID, kind string)
}

// newWalkState builds an empty walk with every map allocated, so nothing writes a nil map.
func newWalkState(lc methodassets.Lifecycle) *walkState {
	ws := &walkState{
		byTask:   make(map[string]walkTaskState, len(lc.Tasks)),
		revision: make(map[string]int64, len(lc.Tasks)),
		feedback: map[string]string{},
		produced: map[string]producedSubject{},
		inbox:    map[string]workflow.Channel{},
		pending:  map[string][]routedSignal{},

		planDefects:     map[string]string{},
		planDefectGates: map[string]string{},
	}
	for _, t := range lc.Tasks {
		ws.byTask[t.ID] = walkTaskPending
	}
	// The LOCAL merge hold is a gate with no lifecycle task of its own, and the router's
	// addressing unit is a task, so it is seeded here: an approve that arrives before the
	// hold opens is then BUFFERED (walkTaskPending is "too early") rather than dropped as
	// too-late, which is the difference between a merge that releases and one that hangs.
	ws.byTask[mergeGateTaskID] = walkTaskPending
	return ws
}

// snapshot is walkState across ContinueAsNew: the four walk maps plus the undelivered
// messages, and never `inbox` — it holds channels, which the resumed run re-creates.
func (ws *walkState) snapshot() *walkSnapshot {
	snap := &walkSnapshot{
		ByTask:   make(map[string]int, len(ws.byTask)),
		Revision: make(map[string]int64, len(ws.revision)),
		Feedback: make(map[string]string, len(ws.feedback)),
		Produced: make(map[string]producedSubject, len(ws.produced)),
		Pending:  make(map[string][]routedSignal, len(ws.pending)),
	}
	for id, st := range ws.byTask {
		snap.ByTask[id] = int(st)
	}
	maps.Copy(snap.Revision, ws.revision)
	maps.Copy(snap.Feedback, ws.feedback)
	maps.Copy(snap.Produced, ws.produced)
	for id, msgs := range ws.pending {
		snap.Pending[id] = append([]routedSignal(nil), msgs...)
	}
	if len(ws.planDefects) > 0 {
		snap.PlanDefects = maps.Clone(ws.planDefects)
	}
	if len(ws.planDefectGates) > 0 {
		snap.PlanDefectGates = maps.Clone(ws.planDefectGates)
	}
	return snap
}

// walkStateFrom is snapshot's inverse: it re-creates the walk from the carried maps and
// re-creates `inbox` EMPTY, because at the one point a continue is taken (inflight == 0)
// no task holds an inbox and every undelivered message is in Pending.
func walkStateFrom(lc methodassets.Lifecycle, snap *walkSnapshot) *walkState {
	ws := newWalkState(lc)
	for id, st := range snap.ByTask {
		ws.byTask[id] = walkTaskState(st)
	}
	maps.Copy(ws.revision, snap.Revision)
	maps.Copy(ws.feedback, snap.Feedback)
	maps.Copy(ws.produced, snap.Produced)
	for id, msgs := range snap.Pending {
		ws.pending[id] = append([]routedSignal(nil), msgs...)
	}
	maps.Copy(ws.planDefects, snap.PlanDefects)
	maps.Copy(ws.planDefectGates, snap.PlanDefectGates)
	return ws
}

// readyTasks returns every task whose dependsOn AND waitsOn are all PASSED and which is
// not already running, passed or failed — in lifecycle declaration order, which
// ValidateLifecycle guarantees is a topological order (every dependsOn and waitsOn
// appears earlier). Declaration order is what makes the fan-out deterministic under
// replay: a map walk here would be non-determinism, and a sort by id would be a second
// rule to keep in step with the data. waitsOn is an ordering-only edge: it schedules
// exactly like dependsOn (construction starts after stpReview), and only the restage on
// a re-open tells the two apart (restageDownstream follows dependsOn alone).
func readyTasks(lc methodassets.Lifecycle, ws *walkState) []methodassets.LifecycleTask {
	var out []methodassets.LifecycleTask
	for _, t := range lc.Tasks {
		if ws.byTask[t.ID] != walkTaskPending {
			continue
		}
		ready := true
		for _, dep := range scheduledAfter(t) {
			if ws.byTask[dep] != walkTaskPassed {
				ready = false
				break
			}
		}
		if ready {
			out = append(out, t)
		}
	}
	return out
}

// DeliveryActivityWorkflow walks ONE activity's lifecycle DAG to its terminal.
//
// It replaces walkPhases (a flat []ActivityMethodPhase from ProfileFor, which threw
// the task DAG away), CoAuthorArtifactWorkflow, CoAuthorPhase2ArtifactWorkflow,
// SystemDesignPhaseWorkflow and both phase-advance wrappers. The DAG, the gates, the
// ledger appends and the send-back machinery are one thing; 7,712 lines of near-twin
// co-author code was the price of keeping them two.
//
// THE LOOP: take every ready task, run them CONCURRENTLY as workflow goroutines, and
// wait until one finishes. A review task suspends on its gate inside its own goroutine,
// so a fork with a gate on one branch does not stall the other. A join task simply never
// becomes ready until all of its dependsOn and waitsOn have passed, so "the join waits for
// all" needs no code of its own: it is readyTasks' definition.
//
// A SEND-BACK re-opens the judged pair: the review task and the task its `reviews` field
// names go back to pending at revision n+1, and so does every task that already passed and
// consumes either (restageDownstream: the engine contract the lifecycle validator accepts
// send-back routes under). A sibling that does not consume the pair is not touched. The flat
// walk could not express that — it re-walked the phase list.
func (wf *csWorkflows) DeliveryActivityWorkflow(ctx workflow.Context, in deliveryActivityInput) error {
	lcKey := projectstate.LifecycleKeyFor(in.Activity.Type, in.Activity.Variant)
	lc, ok := methodassets.LifecycleFor(lcKey)
	if !ok {
		return temporal.NewNonRetryableApplicationError(
			"the platform's method assets carry no lifecycle for "+lcKey, "LifecycleUnknown", nil)
	}
	state := &constructState{
		projectID: in.ProjectID, activityID: in.ActivityID, stage: StageDispatching,
		completedPhases: map[projectstate.ActivityMethodPhase]bool{},
		tasks:           map[string]taskViewState{},
	}
	ctx = wf.bindRowAccessors(ctx, in, state)
	if err := workflow.SetQueryHandler(ctx, querySessionState, state.view); err != nil {
		return err
	}
	// All FOUR shared signal channels are opened here and handed to the ROUTER, which is
	// the only coroutine that receives from any of them. The redraft channel is the one
	// DispatchActivityTask's re-run lands on (Task 12).
	decisions := workflow.GetSignalChannel(ctx, signalTaskDecision)
	statuses := workflow.GetSignalChannel(ctx, signalSetCommentStatus)
	overrides := workflow.GetSignalChannel(ctx, signalOperatorOverride)
	redrafts := workflow.GetSignalChannel(ctx, lSignalRedraft)

	if err := wf.rearmUpstream(ctx, in); err != nil {
		return err
	}
	reviewPolicy, snap, err := wf.loadReviewSnapshot(ctx, in.csIn(), state)
	if err != nil {
		return err
	}
	state.walk.policy = reviewPolicy
	if err := wf.openActivityRow(ctx, in, state); err != nil {
		return err
	}
	// THE PER-DISPATCH ATTEMPT COUNTER, seeded off the SAME read (fix round 1). The walk's
	// revision map is in walkSnapshot; this counter is not, because it is not walk state — it is
	// the ledger's own numbering, and the ledger is what a resumed or continued run must not
	// collide with. A fresh constructState restarts it at 1, so without this seed a variance
	// retry after a continue-as-new would mint an AttemptID the ledger already holds and the
	// store would absorb the new dispatch as a replay of the old one.
	seedTaskAttempts(state, snap.ActivityExecution[string(in.ActivityID)])
	ws := wf.seedWalkFromLedger(ctx, in, lc, snap)
	if in.Resume != nil && workflow.GetVersion(ctx, changeChildPumpHalted, workflow.DefaultVersion, 1) >= 1 {
		state.walk.pumpHalt = in.Resume.PumpHalt
	}
	if err := wf.openReopenedGate(ctx, in, lc, ws, state); err != nil {
		return err
	}
	// The router starts BEFORE the first task is scheduled, so a signal that arrives
	// during the very first dispatch is buffered against its task rather than lost.
	workflow.Go(ctx, func(gctx workflow.Context) {
		wf.routeSignals(gctx, ws, decisions, statuses, overrides, redrafts)
	})
	return wf.walkTasks(ctx, in, lc, ws, state, reviewPolicy)
}

// walkDone is one task coroutine's report back to the walk.
type walkDone struct {
	taskID string
	state  walkTaskState
	err    error
}

// walkTasks is the loop itself, split out of the entry func so the entry func stays the
// session's setup and this stays the DAG (gocognit, and they are two different readings).
func (wf *csWorkflows) walkTasks(
	ctx workflow.Context,
	in deliveryActivityInput,
	lc methodassets.Lifecycle,
	ws *walkState,
	state *constructState,
	policy projectstate.ReviewPolicy,
) error {
	// BUFFERED to len(lc.Tasks), deliberately. On failWalk this workflow returns while
	// sibling coroutines are still running, and an unbuffered channel would leave them
	// blocked in Send — a leaked-coroutine warning at best. Capacity equal to the task
	// count means every task that was ever started can always deliver its result,
	// whether or not anyone is left to receive it.
	results := workflow.NewBufferedChannel(ctx, len(lc.Tasks))
	inflight := 0
	staleRestaged := map[string]bool{}
	for {
		// Before readyTasks, and so before the finalize check below: a settled send-back makes
		// the plan's pair ready, and a released hold makes the held task ready.
		if err := wf.settleHeldTasks(ctx, in, lc, ws, state); err != nil {
			return wf.failWalk(ctx, in, state, "plan-defect send-back", err)
		}
		// A stale own plan is re-filled before anything scheduled after its review runs against it.
		if err := wf.restageOwnStalePlan(ctx, in, lc, ws, staleRestaged); err != nil {
			return wf.failWalk(ctx, in, state, "stale test plan", err)
		}
		for _, t := range readyTasks(lc, ws) {
			ws.byTask[t.ID] = walkTaskRunning
			inflight++
			task := t
			// The task's inbox is created HERE, before its coroutine runs, and anything
			// the router already buffered for it is flushed in first — so a signal that
			// beat the task to the walk arrives in order rather than being dropped.
			inbox := ws.openInbox(ctx, task.ID)
			workflow.Go(ctx, func(gctx workflow.Context) {
				st, rerr := wf.runTask(gctx, in, lc, task, ws, state, policy, inbox)
				results.Send(gctx, walkDone{taskID: task.ID, state: st, err: rerr})
			})
		}
		if inflight == 0 {
			return wf.finalizeWalk(ctx, in, lc, ws, state)
		}
		var d walkDone
		results.Receive(ctx, &d)
		inflight--
		if d.err != nil {
			ws.byTask[d.taskID] = walkTaskFailed
			return wf.failWalk(ctx, in, state, d.taskID, d.err)
		}
		ws.byTask[d.taskID] = d.state
		ws.closeInbox(workflow.GetLogger(ctx), d.taskID)
		if d.state == walkTaskPassed && d.taskID == projectstate.ReviewGateOf(lc, "DetailedDesign") {
			if err := wf.refusePeerStalePlans(ctx, in); err != nil {
				return wf.failWalk(ctx, in, state, d.taskID, err)
			}
		}
		if d.state == walkTaskExited {
			// The task's own supervision reached a terminal for the WHOLE activity and recorded
			// it. Returning nil — not an error — is what the retired supervision loop did for the
			// same three answers, and it is what keeps the pump's cascade alive: a child that
			// errors fails the pump run that is blocked on it, so a single activity giving up
			// would stop the project's one pump.
			workflow.GetLogger(ctx).Info("delivery.walk.exitedInTask",
				"activityId", in.ActivityID, "taskId", d.taskID)
			// AND IT IS REPORTED TO THE PUMP (stage 4b2). This is a terminal the platform
			// RECORDED — the task's own supervision wrote it — so it is a finish, not a
			// failure: the pump drops the activity from its started set, frees any lease and
			// carries the cascade on. The walk never reached its tail, so no lease was ever
			// taken and the epoch is zero.
			wf.signalActivityFinished(ctx, in, projectstate.ActivityOutcomeUnknown, 0)
			return nil
		}
		if d.state == walkTaskSentBack {
			if _, reported := ws.planDefects[d.taskID]; reported {
				ws.byTask[d.taskID] = walkTaskHeld
			} else {
				reopenJudgedPair(lc, ws, d.taskID, restageOnReopen(ctx))
			}
		}
		// THE ONLY SAFE CONTINUE-AS-NEW POINT. inflight == 0 means no coroutine holds a
		// gate or a poll, so the snapshot is complete and nothing is abandoned
		// mid-dispatch.
		if inflight == 0 && shouldContinueAsNew(ctx) {
			snap := ws.snapshot()
			snap.PumpHalt = observePumpHalt(ctx, state)
			return workflow.NewContinueAsNewError(ctx, executionKindDeliveryActivity,
				deliveryActivityInput{ProjectID: in.ProjectID, ActivityID: in.ActivityID,
					Activity: in.Activity, Resume: snap})
		}
	}
}

// changeRestageOnReopen fences the restage of a re-open's passed input-downstream tasks
// (restageDownstream): a history recorded before it re-opened the judged pair alone.
const changeRestageOnReopen = "tpr57-restage-on-reopen"

// restageOnReopen is whether this history restages on a re-open.
func restageOnReopen(ctx workflow.Context) bool {
	return workflow.GetVersion(ctx, changeRestageOnReopen, workflow.DefaultVersion, 1) >= 1
}

// reopenJudgedPair is the send-back rule, and the data says which pair: a review task
// names the dispatch it judges. Both go back to PENDING at revision n+1. With restage, so
// does every task that already PASSED and consumes either of them (restageDownstream):
// the method-assets validator accepts a send-back route, and chains of them, only under
// that engine contract. Nothing else is touched — not a sibling that does not consume the
// pair, not a task that merely waits on it (waitsOn), not a task held or still pending.
func reopenJudgedPair(lc methodassets.Lifecycle, ws *walkState, reviewTaskID string, restage bool) {
	t, ok := lifecycleTaskByID(lc, reviewTaskID)
	if !ok {
		return
	}
	if t.Reviews == "" {
		// THE M0 ROW JUDGES ITS OWN SUBJECT: a reject-all (rejectAtM0) re-runs it — the
		// options re-computed at revision n+1, then a fresh round.
		if isM0Gate(lc, t) {
			ws.revision[t.ID]++
			ws.byTask[t.ID] = walkTaskPending
		}
		return
	}
	ws.revision[t.Reviews]++
	ws.revision[t.ID]++
	ws.byTask[t.Reviews] = walkTaskPending
	ws.byTask[t.ID] = walkTaskPending
	if restage {
		restageDownstream(lc, ws, t, true)
	}
}

// restageDownstream puts back to PENDING (at its next revision when bump is set, as a live re-open
// moves the pair; a seed's revisions already hold the ledger's count) every PASSED task that is
// input-downstream (dependsOn, transitively) of the re-opened review or of the dispatch it
// judges: the contract changed, so the code built against it is redone (SPEC §9, the 5.5
// engine contract). waitsOn is ordering only and stales nothing: construction waits on the
// plan's review but is built against the contract, so re-opening the plan leaves it passed.
// A task in any other state is left alone: a held task is released by its own gate, and a
// pending one has not run.
func restageDownstream(lc methodassets.Lifecycle, ws *walkState, review methodassets.LifecycleTask, bump bool) {
	stale := map[string]bool{review.ID: true, review.Reviews: true}
	for _, t := range lc.Tasks { // declaration order is topological (ValidateLifecycle)
		if slices.ContainsFunc(t.DependsOn, func(dep string) bool { return stale[dep] }) {
			stale[t.ID] = true
		}
	}
	for _, t := range lc.Tasks {
		if t.ID == review.ID || t.ID == review.Reviews || !stale[t.ID] || ws.byTask[t.ID] != walkTaskPassed {
			continue
		}
		ws.byTask[t.ID] = walkTaskPending
		if bump {
			ws.revision[t.ID]++
		}
	}
}

// ---------------------------------------------------------------------------
// THE SIGNAL ROUTER — one owner per shared channel, one inbox per task.
//
// THE DEFECT IT PREVENTS, STATED: with two tasks in flight on a fork — one polling its
// pipeline while the other waits at its gate — two coroutines would each be
// selecting on the SHARED operatorOverride channel. A ReceiveChannel delivers each
// message to exactly one receiver, so an override aimed at the gate is consumed by
// whichever coroutine the SDK schedules first and SILENTLY LOST. Filtering inside each
// receiver does not fix it either: the message is already gone by the time the filter
// runs, and re-publishing it would put the workflow in a forwarding loop with no
// ordering guarantee. So no task coroutine ever touches a shared channel.
// ---------------------------------------------------------------------------

// deliveryTaskInboxCapacity sizes one task's inbox. 64 is far above any real backlog
// (an operator sends single digits), and the overflow rule is the ONE thing this const
// must not get wrong: **the router NEVER blocks.**
//
// WHY NOT BACK-PRESSURE, which is what a first reading suggests. If deliver blocked on
// a full inbox, that Send would still be parked when the task retired: closeInbox
// deletes the map entry, the coroutine that would have received is gone, no receiver
// can ever exist for that channel again, and the ROUTER never selects a second time. One
// wedged task would then silently swallow every later signal in the whole activity —
// including a sibling gate's decision — and the parked message would sit in neither
// `inbox` nor `pending`, so ContinueAsNew would lose it too. A bound whose overflow
// behaviour can deadlock the thing that enforces it is not a bound.
//
// So: SendAsync, and a failed send falls back to `pending`, which is exactly where an
// undelivered message already belongs. "A decision is never dropped" lives in `pending`
// and never in blocking.
//
// `pending` IS THE ROUTER'S OVERFLOW AND NOTHING ELSE. A task coroutine that receives a
// message it cannot handle yet must hold it LOCALLY, never hand it back here — see
// drainPending for why a re-queue spins a polling loop's history.
const deliveryTaskInboxCapacity = 64

// routeSignals is the ONE coroutine that receives from a shared signal channel. It
// takes each message off whichever of the four channels carried it, reads the TaskID
// every payload carries, and forwards it to that task's inbox — or buffers it in
// ws.pending when the task has not been scheduled yet.
//
// THE ORDERING GUARANTEE, and why this is replay-safe: the router receives in signal
// DELIVERY order (the order the history records the signals) and forwards
// SYNCHRONOUSLY and WITHOUT EVER BLOCKING, before selecting again. So per task, the
// order a coroutine reads its messages is exactly the order the history delivered them,
// on every replay, with no dependence on how the SDK interleaved the task coroutines —
// and no task can stall the router, which is what keeps that guarantee true for the
// OTHER tasks. workflow.Selector, NewNamedBufferedChannel and Channel.SendAsync are all
// SDK primitives the replayer schedules itself; nothing here reads a clock or a map.
//
// A signal for a task that has already reached its TERMINAL is logged and dropped: the
// task it names is over, and delivering it to the next revision's coroutine would let an
// override of revision 1 decide revision 2. closeInbox is what makes that state
// observable — an absent inbox plus a non-pending walkTaskState is "too late", where an
// absent inbox plus walkTaskPending is "too early" and buffers.
func (wf *csWorkflows) routeSignals(ctx workflow.Context, ws *walkState, decisions, statuses, overrides, redrafts workflow.ReceiveChannel) {
	logger := workflow.GetLogger(ctx)
	for {
		var msg routedSignal
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(decisions, func(c workflow.ReceiveChannel, _ bool) {
			var s taskDecisionSignal
			c.Receive(ctx, &s)
			msg = routedSignal{Kind: routedKindDecision, TaskID: s.TaskID, Decision: &s}
		})
		sel.AddReceive(statuses, func(c workflow.ReceiveChannel, _ bool) {
			var s setCommentStatusSignal
			c.Receive(ctx, &s)
			msg = routedSignal{Kind: routedKindStatus, TaskID: s.TaskID, Status: &s}
		})
		sel.AddReceive(overrides, func(c workflow.ReceiveChannel, _ bool) {
			var s operatorOverrideSignal
			c.Receive(ctx, &s)
			msg = routedSignal{Kind: routedKindOverride, TaskID: s.TaskID, Override: &s}
		})
		sel.AddReceive(redrafts, func(c workflow.ReceiveChannel, _ bool) {
			var s redraftSignal
			c.Receive(ctx, &s)
			msg = routedSignal{Kind: routedKindRedraft, TaskID: s.TaskID, Redraft: &s}
		})
		sel.Select(ctx)
		ws.deliver(logger, msg)
	}
}

// openInbox creates a task's inbox and flushes whatever the router buffered for it
// BEFORE its coroutine reads, so a signal that beat the task into the walk keeps its
// place in the order rather than being dropped or re-ordered behind a later one.
func (ws *walkState) openInbox(ctx workflow.Context, taskID string) workflow.Channel {
	ch := workflow.NewNamedBufferedChannel(ctx, "inbox:"+taskID, deliveryTaskInboxCapacity)
	ws.inbox[taskID] = ch
	ws.drainPending(taskID)
	return ch
}

// drainPending moves as much of a task's pending queue into its inbox as will fit, in
// order, keeping the remainder queued. It is called at openInbox AND at the top of every
// receive-loop iteration, because that is the only moment the inbox is known to have just
// freed a slot — the router cannot wait for one, so the RECEIVER is what pulls the
// overflow through.
//
// THE RULE FOR A POLLING LOOP THAT CANNOT HANDLE WHAT IT RECEIVED (Task 8 review finding 1;
// Tasks 10 and 11 write those loops). A strategy that polls while receiving on its inbox
// will sometimes take a message it has no answer for — a gate decision arriving mid-dispatch.
// It must park that message in a LOCAL `deferred` slice and re-offer it when the task
// retires. It must NEVER put it back in ws.pending: this function runs at the TOP of every
// loop iteration, so a re-queued message is re-offered immediately, and each iteration of a
// polling loop builds a fresh workflow.NewTimer — the loop would spin, growing durable
// history as fast as it can loop, and the history budget would trip on a walk that did
// nothing.
func (ws *walkState) drainPending(taskID string) {
	ch := ws.inbox[taskID]
	if ch == nil {
		return
	}
	held := ws.pending[taskID]
	sent := 0
	for _, m := range held {
		if !ch.SendAsync(m) {
			break
		}
		sent++
		ws.recordDelivery(m)
	}
	switch {
	case sent == len(held):
		delete(ws.pending, taskID)
	case sent > 0:
		ws.pending[taskID] = held[sent:]
	}
}

// closeInbox retires a finished task's undelivered messages — from BOTH places they can
// sit, the channel and the pending queue — so nothing is left held by a channel no
// coroutine will ever read again and nothing is left queued for a task that is over.
// Each is logged as too-late rather than re-queued: the task they name is finished, and
// handing them to the next revision's coroutine would let an override of revision 1
// decide revision 2. Draining rather than dropping silently is what makes the loss
// auditable.
//
// CLEARING pending IS THE LOAD-BEARING HALF, and it is easy to leave out. A message the
// inbox was too full to take lives in ws.pending, which walkSnapshot carries — so an
// entry left behind here would ride every ContinueAsNew for the rest of the activity,
// and on a SEND-BACK reopenJudgedPair puts the task back to walkTaskPending, whose next
// openInbox would flush that stale message into revision n+1. That is exactly the leak
// the paragraph above exists to prevent, arriving through the other door.
// It takes NO workflow.Context, deliberately: nothing in it can block or emit a command
// (ReceiveAsync and a map delete are both commandless), and a parameter no body reads is
// exactly the lie proposeReviewSet's doc calls out about its retired architectureGraph
// argument — one the compiler cannot catch.
func (ws *walkState) closeInbox(logger log.Logger, taskID string) {
	tooLate := func(msg routedSignal) {
		logger.Info("signal was undelivered when its task retired",
			"kind", msg.Kind, "taskId", taskID)
	}
	for _, msg := range ws.pending[taskID] {
		tooLate(msg)
	}
	delete(ws.pending, taskID)

	ch := ws.inbox[taskID]
	delete(ws.inbox, taskID)
	if ch == nil {
		return
	}
	for {
		var msg routedSignal
		if !ch.ReceiveAsync(&msg) {
			return
		}
		tooLate(msg)
	}
}

// deliver is the router's one write, and it NEVER BLOCKS (see
// deliveryTaskInboxCapacity's comment for the deadlock it would otherwise open). An
// unnamed TaskID is a caller error the Manager should have refused, so it is logged
// loudly and dropped rather than broadcast — a signal delivered to every task is worse
// than one delivered to none.
func (ws *walkState) deliver(logger log.Logger, msg routedSignal) {
	switch {
	case msg.TaskID == "":
		logger.Error("signal names no task; dropped", "kind", msg.Kind)
	case ws.inbox[msg.TaskID] != nil:
		// A full inbox falls back to `pending`, which is where an undelivered message
		// belongs anyway: the receiver drains it on its next loop iteration, and
		// ContinueAsNew carries it.
		if !ws.inbox[msg.TaskID].SendAsync(msg) {
			ws.pending[msg.TaskID] = append(ws.pending[msg.TaskID], msg)
			return
		}
		ws.recordDelivery(msg)
	case ws.byTask[msg.TaskID] == walkTaskPending:
		ws.pending[msg.TaskID] = append(ws.pending[msg.TaskID], msg)
	default:
		logger.Info("signal arrived for a task that has already finished; dropped",
			"kind", msg.Kind, "taskId", msg.TaskID, "state", ws.byTask[msg.TaskID])
		if ws.rec != nil {
			ws.rec.signalDropped(msg.TaskID, msg.Kind)
		}
	}
}

// recordDelivery tells the shape oracle which task a message actually REACHED — an inbox
// took it, whether straight from the router or pulled through from `pending`. A message that overflowed to `pending` is deliberately NOT recorded: it has not
// been delivered to anything, and counting it would make the overflow case unfalsifiable.
// Nil in production.
func (ws *walkState) recordDelivery(msg routedSignal) {
	if ws.rec != nil {
		ws.rec.signalDelivered(msg.TaskID, msg.Kind)
	}
}

// ---------------------------------------------------------------------------
// ONE TASK
// ---------------------------------------------------------------------------

// runTask runs ONE task to its terminal. It is the only function in the walk that
// reads a task's kind, and it reads only the kind — never the activity type.
//
// A DISPATCH task: produce, record the attempt, done. Its gate belongs to the REVIEW
// task that judges it, which is a separate node.
// A REVIEW task: open the round with the roster the engine proposes, run the agent
// reviewers the data names, then either auto-pass (the engine says no human is
// required) or SUSPEND on the gate signal. Approve commits; send back records the
// verdict and its comments and returns walkTaskSentBack, which is what re-opens the pair.
// inbox is THIS task's channel and the only one it may read. It carries all four signal
// kinds for this task and nothing for any other, so nothing downstream filters by
// TaskID and nothing can steal a sibling's message.
func (wf *csWorkflows) runTask(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	t methodassets.LifecycleTask, ws *walkState, state *constructState,
	policy projectstate.ReviewPolicy, inbox workflow.ReceiveChannel,
) (walkTaskState, error) {
	strat, err := strategyFor(wf.Strategies, wf, lc, t)
	if err != nil {
		return walkTaskFailed, err
	}
	phase, _ := lifecyclePhaseByID(lc, t.Phase)
	tc := taskContext{
		In: in, Task: t, Phase: phase, Lifecycle: lc,
		Revision: ws.revision[t.ID], Attempt: int(ws.revision[t.ID]) + 1,
		State: state, Feedback: ws.feedback[t.ID], Inbox: inbox,
		Drain: func() { ws.drainPending(t.ID) },
	}

	produced, perr := strat.Produce(ctx, tc)
	// THE ATTEMPT IS RECORDED EVEN WHEN THE PRODUCTION FAILED, and that is a fix rather than a
	// nicety (stage 4b1 Task 10). Both failing strategies return a FAILED producedSubject
	// ALONGSIDE their error, precisely so the ledger says what happened while the error fails the
	// walk — and Task 8's ordering returned before recording anything, so the two claims
	// sdpComputeStrategy and the design arm make in their own doc comments were both false: an
	// operator saw a failed activity with an EMPTY attempt ledger and no diagnostic anywhere but
	// the workflow error. Recorded first, then returned. A recording failure on top of a
	// production failure keeps the PRODUCTION error, because that is the cause.
	// AttemptRecorded is the strategy saying it already wrote this task's attempts — which the
	// construction arm does, because ONE task can hold several numbered dispatches under its
	// variance loop and a single record here would erase all but the last (producedSubject).
	if produced.AttemptID != "" && !produced.AttemptRecorded {
		if err := wf.recordTaskAttempt(ctx, in, t, tc, produced, state); err != nil && perr == nil {
			return walkTaskFailed, err
		}
	}
	if perr != nil {
		return walkTaskFailed, perr
	}
	// THE ACTIVITY ALREADY EXITED, inside this task. The variance loop's three terminal answers
	// record the activity's own outcome — Skipped, or Unknown carrying VarianceExhausted or
	// EscalationTimedOut — so the walk must stop WITHOUT recording a second one over it. It is a
	// flag and not an inferred outcome because the walk cannot tell those three apart, and
	// reporting the same terminal for all three is how "the operator skipped it" becomes
	// "it ran out of attempts" in the one view a founder reads.
	if produced.ActivityExited {
		ws.produced[t.ID] = produced
		return walkTaskExited, nil
	}
	if produced.PlanDefectSentBack {
		ws.produced[t.ID] = produced
		ws.planDefects[t.ID] = produced.PlanDefectNote
		if produced.PlanDefectGate != "" {
			ws.planDefectGates[t.ID] = produced.PlanDefectGate
		}
		return walkTaskSentBack, nil
	}
	if produced.UpstreamRedraft {
		// The draft goes again at revision n+1: after its upstream round committed the
		// amendment, after a refused report, or on the operator's retry of an escalation.
		ws.produced[t.ID] = produced
		ws.revision[t.ID]++
		return walkTaskPending, nil
	}
	// The output is what a REVIEW task will cite, keyed by the task that produced it, so
	// runGate can reach it through t.Reviews — a review task with a `reviews` target
	// produces nothing of its own, and without this hand-off every round would cite the
	// third rung of gateSubjectRef's ladder. A COMPUTE review (no `reviews` target)
	// produced its own subject, which is why this is not gated on the kind.
	ws.produced[t.ID] = produced
	if producesWork(t) {
		return walkTaskPassed, nil
	}
	return wf.runGate(ctx, in, lc, t, tc, ws, state, policy, inbox)
}

// judgedSubject is the subject a review round cites: the output of the task the review
// JUDGES, or — for the one row that names no `reviews` target — its own, because the
// compute strategy registered for its artifactKind produced it under this task's id.
func judgedSubject(ws *walkState, t methodassets.LifecycleTask) producedSubject {
	if t.Reviews != "" {
		return ws.produced[t.Reviews]
	}
	return ws.produced[t.ID]
}

// roundJudges is the task a round records as its subject's producer. The store refuses a
// round with an empty `reviews` ("a round that judges no task judges nothing"), and for
// the compute row that producer IS the review task itself.
func roundJudges(t methodassets.LifecycleTask) projectstate.MethodTask {
	if t.Reviews != "" {
		return projectstate.MethodTask(t.Reviews)
	}
	return projectstate.MethodTask(t.ID)
}

// runGate is the review half: the roster, the agent reviewers, and the suspend.
//
// The ROSTER comes from the reviewEngine, ONE injected instance (wf.Review), called with
// the activity type and the task's own PHASE. That phase is what deletes the third copy
// of the design slot->activity/phase table: the lifecycle data already answers what
// designActivityFor answered, because missionReview.phase is "mission" and
// sdpReview.phase is "sdp".
//
// The AGENT REVIEWERS are the review task's own command, when it has one. In v0.9.0
// missionReview, glossaryReview, coreUseCasesReview and architectureReview each carry
// a *-critique command and a workerClass, and volatilitiesReview carries neither —
// which is exactly the one reviewer-less row the engine's phaseVolatilities constant
// already names. So the critique round is not a special case any more: it is a review
// task with a command.
func (wf *csWorkflows) runGate(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	t methodassets.LifecycleTask, tc taskContext,
	ws *walkState, state *constructState, policy projectstate.ReviewPolicy,
	inbox workflow.ReceiveChannel,
) (walkTaskState, error) {
	set, err := wf.proposeReviewSet(in.csIn(), tc.Phase, policy, state)
	if err != nil {
		// THE ENGINE'S REFUSAL IS SURFACED, NOT FATAL — and this is the producer
		// reviewSetError never had. Until stage 4b3 this arm failed the task, so the member
		// the contract describes ("a defect in the Manager's call or in the engine, never an
		// operator error, and the gate itself is unaffected — Approve and SendBack work"),
		// which the MCP tool text documents and which the Activity Experience's reviewers
		// strip renders, was written as "" at every site in the package. The code and the
		// contract disagreed, and the code was the one that was wrong: failing the activity
		// because nobody could be ASKED throws away work that is done and judged by nobody.
		//
		// So the gate opens with an EMPTY roster and the reason in its place, and a human
		// decides it. No autogate is passed: a policy this call could not read is not a
		// policy that said nobody has to look.
		workflow.GetLogger(ctx).Error("delivery.gate.reviewSetRefused",
			"activityId", in.ActivityID, "taskId", t.ID, "err", err.Error(),
			"consequence", "the gate opens with no roster and waits for a human")
		var refused gateLedger
		if oerr := wf.openRound(ctx, in, t, tc, judgedSubject(ws, t), roundArtifactKind(lc, t), ReviewSet{}, state, &refused); oerr != nil {
			return walkTaskFailed, oerr
		}
		// THE TESTING GATE HOLDS HERE TOO (the section at the end of this file): the human
		// this arm waits for must not be handed a testing round with no run and no system
		// comment, so the venue's evidence is judged and a hold lands its blocking comment
		// on the round before the gate is parked. Held or not, the arm waits for a human.
		if _, gerr := wf.evidenceHoldsTheGate(ctx, in, lc, t, ws, state, &refused); gerr != nil {
			return walkTaskFailed, gerr
		}
		state.surfaceReviewSetRefusal(t.ID, err.Error())
		state.stage = StageAwaitingApproval
		return wf.awaitTaskDecision(ctx, in, lc, t, tc, ws, state, &refused, inbox, nil)
	}
	// The round's SUBJECT and its KIND both come from the task this review JUDGES, not
	// from the review task itself.
	//
	// The subject: judgedSubject is the staged ref and attempt id the judged dispatch
	// reported. A review with a `reviews` target produces nothing of its own, so reading
	// its own producedSubject here would hand gateSubjectRef two empty strings and every
	// round would cite the ladder's third rung.
	//
	// The kind: MEASURED in method-assets v0.9.0 — NO review task carries an
	// artifactKind of its own except `sdpReview`; missionReview, glossaryReview,
	// volatilitiesReview, coreUseCasesReview, architectureReview, srsReview,
	// designReview, codeReview, stpReview and testing all carry "". So the kind is the
	// JUDGED task's, and `sdpReview` — which names no `reviews` target — is the one
	// task that answers with its own. Pinned by
	// Test_ReviewRounds_KindComesFromTheJudgedTask over all fourteen lifecycles.
	var gate gateLedger
	if err := wf.openRound(ctx, in, t, tc, judgedSubject(ws, t), roundArtifactKind(lc, t), set, state, &gate); err != nil {
		return walkTaskFailed, err
	}
	// THE CRITIQUE ROUND, now an ordinary reviewer (stage 4b1 Task 10). The retired rail ran
	// it as a phase of the co-author spine — ~300 lines of bespoke machinery around one
	// dispatch, with its own critic table, its own verdict vocabulary and its own retry
	// budget. Here it is a review task that carries a command, dispatched through the SAME
	// strategy slot a work task's dispatch uses, landing an ordinary ReviewVerdict.
	//
	// THE CRITIC'S ANSWER IS TWO FACTS, and criticHoldsTheGate is where they meet the policy:
	// whether it judged at all, and — since stage 4b1 Task 13 — WHAT it judged. A critique that
	// ran and committed nothing has NOT judged this draft, and a critique that asked for a
	// REVISE has judged it badly; the policy's no-human arm below would close the gate on both.
	// The first is the silent approve readBackCritiqueOn's safe default was built to refuse; the
	// second is the same silence wearing a verdict. Under a `vibes` preset the pair is the
	// difference between "nobody had to look" and "nobody did look".
	criticVerdict, criticJudged := projectstate.VerdictApprove, true
	if t.Command != "" {
		verdict, judged, err := wf.runAgentReviewers(ctx, in, t, tc, state, &gate)
		if err != nil {
			return walkTaskFailed, err
		}
		criticVerdict, criticJudged = verdict, judged
	}
	if reason, held := criticHoldsTheGate(criticVerdict, criticJudged); held {
		workflow.GetLogger(ctx).Warn(reason, "activityId", in.ActivityID, "taskId", t.ID,
			"roundId", gate.roundID, "criticVerdict", string(criticVerdict))
		// THE PM'S COVERAGE SEND-BACK IS A FLOOR OF THE ENGINE'S, not only of this function (FPC
		// Task 2.14): the roster the reviewer strip shows is asked again with the floor flag, so it
		// says a human is required and why — under `vibes` too, where the set computed before the
		// critique ran said nobody had to look. A refusal keeps the set already computed.
		set = wf.withPMFloor(in, tc, t, policy, state, set, criticVerdict, criticJudged)
		state.surfaceReviewSet(t.ID, &set)
		state.stage = StageAwaitingApproval
		// A HUMAN gate, not a held autogate: neither of the two holds is released by a resolve.
		// A critic that did not judge has nothing for a resolve to address, and a critic that
		// asked for a revise filed no comment to resolve — except the PM's coverage send-back,
		// which lands the system comment an approve must resolve (runAgentReviewers).
		return wf.awaitTaskDecision(ctx, in, lc, t, tc, ws, state, &gate, inbox, nil)
	}
	// THE TESTING GATE (deterministic component testing, spec §6.5; the section at the end
	// of this file). The `testing` review of a lifecycle that binds a test plan judges the
	// VENUE'S evidence —
	// the scenario run its integration job recorded — and the round cannot pass, by autogate
	// or by a human, unless that run is at the judged integration attempt, covers every
	// projected scenario, is all green and still renders. It sits BEFORE the policy arms for
	// the same reason the critic's floor does: a policy that asks for no human must not pass
	// a run nobody recorded, and a human must not be handed a task that cannot render. The
	// hold is a HUMAN gate (nil autogate reason): the remedy is a send-back, which re-runs
	// integration and with it the venue's record step, or an approve over the resolved system
	// comment, which is an override on the record.
	held, err := wf.evidenceHoldsTheGate(ctx, in, lc, t, ws, state, &gate)
	if err != nil {
		return walkTaskFailed, err
	}
	if held {
		state.surfaceReviewSet(t.ID, &set)
		state.stage = StageAwaitingApproval
		return wf.awaitTaskDecision(ctx, in, lc, t, tc, ws, state, &gate, inbox, nil)
	}
	if set.RequiresHuman == nil || !*set.RequiresHuman {
		// AN OPEN COMMENT HOLDS THE AUTOGATE (stage 4b1 Task 12, fix round 2, review finding F1).
		// The retired rail made "no open comments" a PRECONDITION of the synthesized approve
		// (coauthorartifact.go's autogate) and this child had no such check at all: a change
		// request — or a question the founder filed while the critic was still running — landed on
		// the round and the gate passed anyway, with nobody ever seeing it.
		//
		// ANY open comment holds here, QUESTIONS INCLUDED, and that is deliberately STRICTER than
		// the human approve below. An open question is doctrine-bound to be "a soft warning at the
		// approve gate, never a hard block" (ReviewCommentBlocksApprove) — but a warning needs
		// somebody to warn. The autogate's whole premise is that nobody has to look, so a comment
		// nobody will ever read is the one thing it must not synthesize an approve over. A human
		// gate keeps the ratified rule: change requests block, questions warn.
		held, err := wf.roundHoldsOpenComments(ctx, in, state, gate.roundID)
		switch {
		case err != nil:
			// A read that failed is NOT an empty thread. Holding for a human is the safe default —
			// the alternative is the silent ratification this whole arm exists to refuse.
			workflow.GetLogger(ctx).Error("the round's thread could not be read; the gate holds for a human rather than auto-passing",
				"activityId", in.ActivityID, "taskId", t.ID, "err", err.Error())
		case !held:
			// No roster goes up for a gate nobody is asked to answer, mirroring the retired rail's
			// no-human arm: a reviewer set left on the session view outlives the occurrence it
			// described, and the Activity Experience reads one as a LIVE gate.
			state.surfaceReviewSet(t.ID, nil)
			return wf.passRound(ctx, in, lc, t, tc, state, &gate, gateActorSystem, reasonOf(set))
		default:
			workflow.GetLogger(ctx).Warn("delivery.gate.heldOnOpenComments",
				"activityId", in.ActivityID, "taskId", t.ID, "roundId", gate.roundID,
				"reason", "the review policy asked for no human, but this round carries an open comment")
		}
		// HELD, NOT DECIDED: the roster goes up so the screen shows a live gate, and the gate
		// auto-passes the moment the last open comment is resolved (awaitTaskDecision's autogate
		// arm) — which is what makes the Manager's comment-status mirror signal load-bearing.
		state.surfaceReviewSet(t.ID, &set)
		state.stage = StageAwaitingApproval
		return wf.awaitTaskDecision(ctx, in, lc, t, tc, ws, state, &gate, inbox, autogateOn(set))
	}
	state.surfaceReviewSet(t.ID, &set)
	state.stage = StageAwaitingApproval
	return wf.awaitTaskDecision(ctx, in, lc, t, tc, ws, state, &gate, inbox, nil)
}

// withPMFloor is the roster the held gate shows once the critic has answered: the set already
// computed, or, for the PM's coverage send-back, the set asked again with the floor flag so it says a
// human is required and why. A refusal keeps the set already computed.
func (wf *csWorkflows) withPMFloor(
	in deliveryActivityInput, tc taskContext, t methodassets.LifecycleTask, policy projectstate.ReviewPolicy,
	state *constructState, set ReviewSet, verdict projectstate.VerdictKind, judged bool,
) ReviewSet {
	if !pmCoverageFloor(in.Activity.activityTypeName(), tc.Phase.ID, t.WorkerClass, verdict, judged) {
		return set
	}
	if floored, err := wf.proposeReviewSetFloor(in.csIn(), tc.Phase, policy, state, true); err == nil {
		return floored
	}
	return set
}

// evidenceHoldsTheGate is the holds that judge what the venue left behind rather than who decides:
// the testing gate's run, and a plan re-derived for a plan defect, which may change only what the
// report named. Both land a blocking system comment, so the autogate cannot pass over it.
func (wf *csWorkflows) evidenceHoldsTheGate(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, t methodassets.LifecycleTask,
	ws *walkState, state *constructState, gate *gateLedger,
) (bool, error) {
	held, err := wf.testingGateHeld(ctx, in, lc, t, ws, state, gate)
	if err != nil || held {
		return held, err
	}
	if held, err = wf.acceptanceGateHeld(ctx, in, lc, t, ws, state, gate); err != nil || held {
		return held, err
	}
	return wf.replanGateHeld(ctx, in, lc, t, state, gate)
}

// autogateOn is the reason a HELD autogate will pass with, once its round has no open comment
// left. Carrying the ReviewSet's own reason rather than a literal keeps the ledger's account of
// WHY a round passed identical whether the comments were clear at the start or cleared later.
func autogateOn(set ReviewSet) *string {
	reason := reasonOf(set)
	return &reason
}

// roundHoldsOpenComments reports whether the round carries ANY open comment — change request or
// question. It is a fresh READ, because the comments it is about are written by a human through
// the Manager while this gate is open, and the child holds no copy of the thread.
func (wf *csWorkflows) roundHoldsOpenComments(
	ctx workflow.Context, in deliveryActivityInput, state *constructState, roundID string,
) (bool, error) {
	round, err := wf.readRound(ctx, in, state, roundID)
	if err != nil {
		return false, err
	}
	for _, c := range round.Thread {
		if c.Status == projectstate.ReviewCommentOpen {
			return true, nil
		}
	}
	return false, nil
}

// roundBlockingComments is the HUMAN approve's own question: the open CHANGE REQUESTS on this
// round (projectstate.OpenReviewCommentIDs — open questions are a soft warning, never a block).
func (wf *csWorkflows) roundBlockingComments(
	ctx workflow.Context, in deliveryActivityInput, state *constructState, roundID string,
) ([]string, error) {
	round, err := wf.readRound(ctx, in, state, roundID)
	if err != nil {
		return nil, err
	}
	return projectstate.OpenReviewCommentIDs(round.Thread), nil
}

// readRound reads ONE round off the activity's row through the narrow execution read. A round the
// row does not hold is an empty round rather than an error: the only caller that can see that is
// a gate whose own round vanished, which no verb can do.
func (wf *csWorkflows) readRound(
	ctx workflow.Context, in deliveryActivityInput, state *constructState, roundID string,
) (projectstate.ReviewRound, error) {
	if roundID == "" || !state.executionLedger {
		return projectstate.ReviewRound{}, nil
	}
	row, err := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(in.ProjectID), string(in.ActivityID))
	if err != nil {
		return projectstate.ReviewRound{}, err
	}
	for _, r := range row.Reviews {
		if r.RoundID == roundID {
			return r, nil
		}
	}
	return projectstate.ReviewRound{}, nil
}

// roundArtifactKind resolves what a review round judges: the review task's own
// artifactKind when it has one (only `sdpReview` does), else the artifactKind of the
// task its `reviews` field names. Returns nil for a construction round, whose subject
// is a commit and not a slot model, which is exactly what ReviewRound.ArtifactKind's
// optionality means.
func roundArtifactKind(lc methodassets.Lifecycle, t methodassets.LifecycleTask) *projectstate.ArtifactKind {
	name := t.ArtifactKind
	if name == "" && t.Reviews != "" {
		if judged, ok := lifecycleTaskByID(lc, t.Reviews); ok {
			name = judged.ArtifactKind
		}
	}
	if name == "" {
		return nil
	}
	k, ok := projectstate.ArtifactKindFromWireName(lowerFirstRune(name))
	if !ok {
		return nil
	}
	return &k
}

// openRound opens the review round this gate is about to run, with the roster the engine
// computed, the subject the JUDGED task produced and the artifact kind that task names.
// The gate identity is written into an out-parameter rather than onto constructState,
// because the walk runs several gates AT ONCE on a fork and constructState.gate holds
// exactly one — see gateLedger.
func (wf *csWorkflows) openRound(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask, tc taskContext,
	judged producedSubject, kind *projectstate.ArtifactKind, set ReviewSet,
	state *constructState, gate *gateLedger,
) error {
	task := projectstate.MethodTask(t.ID)
	n := int(tc.Revision) + 1
	*gate = gateLedger{
		task:            task,
		number:          n,
		roundID:         projectstate.AttemptID(string(in.ActivityID), task, n),
		subject:         gateSubjectRef(&state.walk.gf, judged.StagedRef, judged.AttemptID),
		judgedAttemptID: judged.AttemptID,
	}
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionOpenReviewRound(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID),
			projectstate.ReviewRoundInput{
				RoundID:      gate.roundID,
				TaskID:       task,
				Reviews:      roundJudges(t),
				ArtifactKind: kind,
				Round:        int64(n),
				SubjectRef:   gate.subject,
				Reviewers:    roundReviewers(set),
			}, state.walk.cred.toProjectState())
	})
	if err != nil {
		return err
	}
	state.walk.headVersion = v
	state.rowAdvanced()
	// NO ROUND IS MIRRORED ONTO THE TASK'S VIEW STATE, and that is stage 4b3 Task 8 undoing
	// Task 5's speculative member rather than shipping it. Task 5 added taskViewState.round
	// for Task 6's late-approve refusal; Task 6 read gate.number instead — the same number by
	// construction, written from `n` in the same statement, and already a parameter at the
	// only site that needs it — which left a field written on every round and read by nobody.
	// It does not reach the wire either: TaskRevisionView.round already carries the round a
	// client reads, so a second per-task copy would be a member with no reader on both sides.
	return nil
}

// runAgentReviewers dispatches the review task's OWN command — its agent critics — and
// lands what they answered on the round as a verdict. This is what stops the critique
// round being a special case: it is a review task with a command, dispatched through the
// SAME strategy slot a work task's dispatch uses, so nothing here knows which command it
// is running.
//
// THE THREE ARMS, and each says something different about the draft:
//
//	passed   -> APPROVE.  The critic read it and had no blocking objection.
//	rejected -> SEND BACK. The critic asked for a revise, which is a verdict somebody DID
//	            cast. Recording it as an abstention would erase the one thing the critique
//	            produced, and the round's verdict list is what the human reads.
//	anything -> ABSTAIN carrying the diagnostic, and judged=false. A critic that did not
//	            finish has not judged; recording its silence as a rejection would put a
//	            verdict in the ledger nobody cast, and recording it as an approve is the
//	            silent ratification the safe default exists to refuse.
//
// judged is what the caller uses to hold the gate for a human when the critic did not answer.
// It does NOT fail the task: the retired rail's whole anti-wedge discipline was that a
// ran-but-incomplete critique lands at a human gate rather than crashing the session, and the
// child's equivalent of that gate is this one, held open.
func (wf *csWorkflows) runAgentReviewers(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask,
	tc taskContext, state *constructState, gate *gateLedger,
) (cast projectstate.VerdictKind, judged bool, err error) {
	ctor, ok := wf.Strategies[strategySlotDispatch]
	if !ok {
		return projectstate.VerdictAbstain, false, newError(fwmanager.FailedPrecondition,
			"review task "+t.ID+" names agent reviewers but nothing has registered strategy slot "+strategySlotDispatch)
	}
	produced, perr := ctor(wf).Produce(ctx, tc)
	if perr != nil {
		return projectstate.VerdictAbstain, false, perr
	}
	verdict, judged := criticVerdictFor(produced.Outcome)
	// THE PM'S COVERAGE SEND-BACK LANDS A BLOCKING SYSTEM COMMENT in the same commit as the verdict
	// (FPC Task 2.14): the hold a human must answer. The comment is a change request, so a human
	// approve must resolve it first, which makes an approve over the PM a deliberate override, and
	// the approve itself must then carry a reason (decideTaskGate, SubmitTaskDecision).
	var comments []projectstate.ReviewComment
	if pmCoverageFloor(in.Activity.activityTypeName(), tc.Phase.ID, t.WorkerClass, verdict, judged) {
		comments = []projectstate.ReviewComment{projectstate.PMCoverageHoldComment(pmCoverageDetail(produced.Detail))}
	}
	return verdict, judged, wf.appendVerdict(ctx, in.csIn(), state, gate, &state.walk.headVersion, state.walk.cred,
		projectstate.ReviewVerdict{
			ReviewerRole: t.WorkerClass,
			Actor:        t.WorkerClass,
			Verdict:      verdict,
			Summary:      produced.Detail,
			AttemptID:    gate.judgedAttemptID,
		}, comments)
}

// pmWorkerClass is the worker class of the PM's critique tasks; coreUseCasesPhase is the lifecycle phase
// of the one whose send-back is a floor.
const (
	pmWorkerClass     = "product-manager"
	coreUseCasesPhase = "coreUseCases"
)

// pmCoverageFloor reports whether this critique verdict is the floor of FPC Task 2.14: the product
// manager, who judged the core use cases of a requirements activity, sent them back. Every test of a
// surface derives from those diagrams, so the send-back is never auto-approved over under any preset,
// and an approve over it is an override recorded with a reason. A critic that did not judge is held by
// criticHoldsTheGate on its own account and is not a send-back.
func pmCoverageFloor(activityType, phase, workerClass string, verdict projectstate.VerdictKind, judged bool) bool {
	return judged && verdict == projectstate.VerdictSendBack &&
		activityType == projectstate.ActivityTypeRequirements.String() && phase == coreUseCasesPhase && workerClass == pmWorkerClass
}

// changePMCoverageOverride fences the approve's reason demand: a history recorded before it approved
// over the PM's send-back with no reason and keeps doing so on replay.
const changePMCoverageOverride = "pm-coverage-override"

// pmCoverageApproveRefusal is the sentence refusing a human approve that overrides the PM's coverage
// send-back without a reason, "" when the approve may proceed (the round carries no such hold, or the
// approve's notes give the reason). The hold comment itself, while open, is refused by the ordinary
// open-change-request rule before this is asked.
func (wf *csWorkflows) pmCoverageApproveRefusal(
	ctx workflow.Context, in deliveryActivityInput, state *constructState, gate *gateLedger, fb *ReviewFeedback,
) (string, error) {
	if workflow.GetVersion(ctx, changePMCoverageOverride, workflow.DefaultVersion, 1) < 1 {
		return "", nil
	}
	round, err := wf.readRound(ctx, in, state, gate.roundID)
	if err != nil {
		return "", err
	}
	return projectstate.ApproveOverPMCoverageRefusal(round.Thread, feedbackText(fb).text), nil
}

// pmCoverageDetail is the PM's own account of what is uncovered, for the hold comment: the critique's
// detail, or a pointer to the verdict when it wrote none.
func pmCoverageDetail(detail string) string {
	if strings.TrimSpace(detail) == "" {
		return "see the product manager's verdict on this round"
	}
	return detail
}

// criticHoldsTheGate is the HUMAN FLOOR under an agent critic: given the verdict the critic
// cast and whether it judged at all, it answers whether the gate must be held for a human
// whatever the review policy says, and the sentence the log records for it.
//
// TWO CASES, and the second is stage 4b1 Task 13's (Task 10's concern 7, Task 12's fix round 2
// carry):
//
//   - NOT JUDGED — a critique that ran and committed nothing. The autogate's premise is that
//     nobody has to look, so a draft nobody looked at is the one thing it must not ratify.
//   - SEND-BACK — the critic asked for a revise, with or without comments. Auto-passing here
//     records a round that PASSED carrying its own reviewer's rejection, which no reader can
//     explain. The alternative — synthesizing the redraft the critic asked for — is a loop
//     with no bound under `vibes`: the critic that rejected draft n rejects draft n+1 for the
//     same reason, `maxPhaseRedrafts` is spent without a human ever being told, and the
//     activity fails WalkStalled with nothing on the record naming a decision. So a human is
//     asked, which is the redraft's one legitimate author.
//
// An ABSTENTION does NOT hold on its own account: an abstain from a critic that judged is
// impossible by criticVerdictFor's construction (every non-judging outcome abstains and is
// caught by the first case), and reading "abstain" as a hold would make a future
// judged-but-neutral verdict a gate nobody asked for.
func criticHoldsTheGate(verdict projectstate.VerdictKind, judged bool) (string, bool) {
	if !judged {
		return "the agent critic did not judge this draft; the gate holds for a human whatever the policy says", true
	}
	if verdict == projectstate.VerdictSendBack {
		return "the agent critic asked for a revise; the gate holds for a human rather than auto-passing or looping on redrafts", true
	}
	return "", false
}

// criticVerdictFor maps what the critique produced onto the verdict the round records, and
// says whether the critic JUDGED at all. Exhaustive over TaskOutcome so a new outcome must
// decide what it means for a critic rather than inheriting "abstain".
func criticVerdictFor(outcome projectstate.TaskOutcome) (projectstate.VerdictKind, bool) {
	switch outcome {
	case projectstate.OutcomePassed:
		return projectstate.VerdictApprove, true
	case projectstate.OutcomeRejected:
		return projectstate.VerdictSendBack, true
	case projectstate.OutcomeFailed, projectstate.OutcomePending, projectstate.OutcomeSkipped:
		return projectstate.VerdictAbstain, false
	}
	return projectstate.VerdictAbstain, false
}

// passRound is the gate's PASS: the round decided passed and the gate attempt recorded,
// which is App A's binary exit criterion and the one fact every reader derives a
// lifecycle phase's completion from.
//
// It takes lc because Task 9's M0 handler asks the lifecycle whether this is the M0 gate.
func (wf *csWorkflows) passRound(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	t methodassets.LifecycleTask, tc taskContext, state *constructState, gate *gateLedger,
	decidedBy, reason string,
) (walkTaskState, error) {
	if reason != "" {
		workflow.GetLogger(ctx).Info("delivery.gate.passed", "activityId", in.ActivityID,
			"taskId", t.ID, "decidedBy", decidedBy, "reason", reason)
	}
	csIn := in.csIn()
	if err := wf.decideRound(ctx, csIn, state, gate, &state.walk.headVersion, state.walk.cred,
		projectstate.RoundPassed, decidedBy); err != nil {
		return walkTaskFailed, err
	}
	if err := wf.passGateAttempt(ctx, csIn, state, gate, &state.walk.headVersion, state.walk.cred); err != nil {
		return walkTaskFailed, err
	}
	// The phase this gate exits, marked on the run's own skip-guard. It is read off the
	// resolved PHASE rather than off the task, because the phase is what a lifecycle's gate
	// belongs to and tc already holds the resolved struct.
	state.completedPhases[projectstate.ActivityMethodPhase(tc.Phase.ID)] = true
	// M0 COMMITS THE DERIVED PLAN AND MOVES THE ROOT PHASE, and the spec's "derived from
	// milestone position" is amended to say so (stage 4b1, R4; derivation is stage 6).
	//
	// MEASURED, and this is the whole reason the write is here: nextEligibleActivity returns
	// verdictQuiescent unless proj.Phase == PhaseConstruction, and PumpSweepWorkflow filters
	// on the same, while AdvancePhase is literally p.Phase++. So a gate-passed handler that
	// did not advance would approve the plan and then leave the pump permanently quiet —
	// construction would never start, and nothing would say why.
	if isM0Gate(lc, t) {
		if err := wf.completeProjectDesign(ctx, in, state); err != nil {
			return taskFailedFromM0(ctx, in, err)
		}
	}
	return walkTaskPassed, nil
}

// taskFailedFromM0 names the failure the M0 seal could not complete. Split out so
// passRound's tail stays one statement per fact.
func taskFailedFromM0(ctx workflow.Context, in deliveryActivityInput, err error) (walkTaskState, error) {
	workflow.GetLogger(ctx).Error("delivery.projectDesign.sealFailed",
		"activityId", in.ActivityID, "err", err.Error())
	return walkTaskFailed, err
}

// isM0Gate reads the DATA and nothing else: a REVIEW task that judges no other task and
// names the SDP review as its own artifact kind. That is the `projectDesign` lifecycle's
// single row and it is the only shape in method-assets v0.9.0 that matches — every other
// review task either names a `reviews` target or carries no artifactKind at all (pinned by
// Test_ReviewRounds_KindComesFromTheJudgedTask).
//
// It reads the data so the WALKER still names no activity type: the M0 seal is a property
// of the lifecycle's shape, not of a type the walk switches on. lc is taken (and not just
// t) because "this is the whole lifecycle's only task" is the half that makes the shape
// unambiguous — a future lifecycle that grew a second compute row would stop matching here
// rather than silently sealing a project mid-walk.
func isM0Gate(lc methodassets.Lifecycle, t methodassets.LifecycleTask) bool {
	return t.Kind == methodassets.LifecycleTaskReview &&
		t.Reviews == "" &&
		t.ArtifactKind == artifactKindSdpReview &&
		len(lc.Tasks) == 1
}

// completeProjectDesign is M0's approve: the eight computed slots LAND ON MAIN and the
// root phase advances.
//
// IT IS THE APPROVE-MERGE, and that is what changed when the compute moved to the session
// branch. CommitArtifactWithProvenance commits ON MAIN and takes no branch, so the model
// has to BE on main first — the design arm gets that from its branch MERGE, which runs
// inside finalizeWalk, i.e. AFTER this gate. `projectDesign` cannot wait for it: the
// commit is what makes the plan readable and the phase advance is what starts the pump, and
// both are this gate's job. So the landing is done at SLOT granularity through the SAME
// TWO VERBS project birth uses — stage on main, then commit with provenance — reading each
// model off the branch the compute staged it on. seedDesignPrefixPlan's doc already
// described M0 that way; now it is true.
//
// STAGE AND COMMIT ARE PAIRED PER KIND, not batched. A stage-on-main flips the slot to
// AwaitingReview, so the eight-stages-then-eight-commits shape would leave slots 9/10
// un-committed across seven intervening writes — the very window this change exists to
// close, re-opened at the approve. Paired, each slot is un-committed only between two
// adjacent writes, and the pump cannot act in that window anyway: it stays quiescent until
// the phase advances, which is the last thing this function does.
//
// The commit comes first and the advance second, deliberately: a phase advanced over
// slots still sitting in AwaitingReview would put the pump into construction against a
// plan nobody committed, and committedPlanInputs would then find nothing to dispatch. The
// reverse order fails safe — committed slots with the phase unmoved is a project that can
// be re-approved.
//
// It is IDEMPOTENT by the phase's own ordering: the advance is skipped unless the re-read
// phase is still BELOW construction, so a replay or a re-decided round cannot push the
// project past it. The slot writes are idempotent too: re-staging the same model and
// re-committing it lands the same document (Revisions is the one field that moves, and
// that is what an amendment index is for).
func (wf *csWorkflows) completeProjectDesign(ctx workflow.Context, in deliveryActivityInput, state *constructState) error {
	if !onApproveMerge(ctx) {
		return wf.completeProjectDesignOnMainStaging(ctx, in, state)
	}
	src, err := wf.readComputedPlanSource(ctx, in)
	if err != nil {
		return err
	}
	for _, kind := range projectDesignComputedKinds() {
		model := slotForKind(src, kind).Model
		if kind == projectstate.KindSdpReview {
			chosen, cerr := withChosenOption(model, state.m0Option)
			if cerr != nil {
				return cerr
			}
			model = chosen
		}
		if err := wf.landComputedSlotOnMain(ctx, in, state, kind, model); err != nil {
			return err
		}
	}
	return wf.advanceToConstruction(ctx, in, state)
}

// m0OptionOf is the option an approve at the M0 gate names (nil at any other gate, where an
// option means nothing).
func m0OptionOf(lc methodassets.Lifecycle, t methodassets.LifecycleTask, sig *taskDecisionSignal) *OptionID {
	if !isM0Gate(lc, t) {
		return nil
	}
	return sig.OptionID
}

// withChosenOption is the SDP review M0's approve commits: the computed review, naming the
// option the approve chose (dct5 round-3 ruling; the use case's object state is "chosen option
// + build-cost ceiling", and billing's registration reads it). An approve that named no option
// adopts the plan's recommendation. A named option the review does not present is refused —
// committing it would record a choice nobody was offered. A copy is returned: the source model
// is the branch's read-back, and the walk must not mutate what it read.
func withChosenOption(model projectstate.ArtifactModel, option *OptionID) (projectstate.ArtifactModel, error) {
	review, ok := model.(*projectstate.SdpReview)
	if !ok || review == nil {
		// landComputedSlotOnMain names the missing model; a wrong-typed one cannot occur
		// (the slot decodes by kind), and is passed on for the same refusal.
		return model, nil
	}
	chosen := review.Recommendation
	if option != nil {
		chosen = projectstate.OptionID(*option)
	}
	presented := false
	for _, row := range review.Options {
		presented = presented || row.OptionID == chosen
	}
	if !presented {
		return nil, newError(fwmanager.FailedPrecondition, fmt.Sprintf(
			"cannot commit the SDP review: the M0 approve chose option %q, which the review does not present", chosen))
	}
	committed := *review
	committed.ChosenOption = &chosen
	return &committed, nil
}

// changeProjectDesignApproveMerge is the ONE version marker gating wedge 3's fix, read at
// both of its points — the compute's branch and M0's landing — because an execution is
// either on it or off it. Two markers would admit a run that staged on the session branch
// and then committed slots that were never on main.
const changeProjectDesignApproveMerge = "project-design-approve-merge"

// onApproveMerge reports whether THIS execution stages the computed plan on the session
// branch and lands it at the approve. An execution whose history holds no marker answers
// false and keeps the pre-fix sequence exactly, which is what lets a captured history
// replay (Test_Replay_DeliveryHistories) rather than diverge on a command it never issued.
func onApproveMerge(ctx workflow.Context) bool {
	return workflow.GetVersion(ctx, changeProjectDesignApproveMerge, workflow.DefaultVersion, 1) >= 1
}

// completeProjectDesignOnMainStaging is M0's approve BEFORE the approve-merge: the compute
// had already staged all eight on main, so the seal is eight commits and the advance.
//
// IT IS KEPT FOR REPLAY, not for use. Its path is the wedge — the compute un-committed
// slots 9/10 on main, every activity-scoped read 404'd and the human gate M0 always needs
// could never be answered — so no new execution takes it. What it serves is an execution
// already in flight behind the marker, whose history holds this command sequence and would
// otherwise fail replay on a command it never issued. It goes when those histories do.
func (wf *csWorkflows) completeProjectDesignOnMainStaging(
	ctx workflow.Context, in deliveryActivityInput, state *constructState,
) error {
	for _, kind := range projectDesignComputedKinds() {
		v, err := wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
			return wf.Acts.DesignSessionCommitArtifactWithProvenance(ctx, projectstate.ProjectID(in.ProjectID), expected,
				kind, gateActorOperator, projectDesignDraftedBy)
		})
		if err != nil {
			return err
		}
		state.walk.headVersion = v
	}
	return wf.advanceToConstruction(ctx, in, state)
}

// readComputedPlanSource reads the aggregate the eight computed models are read OUT of:
// the session branch the compute staged them on.
//
// IT FALLS BACK TO MAIN, and the fallback is reachable rather than defensive. The branch
// read answers NotFound when the venue resolves no repo (the dormant profile, where the
// compute staged on main in the first place) and when the branch is gone — which the PR
// rail's own F80c reconcile does, adopting main wholesale, because `projectDesign` drafts
// no design slot and so preserves none. A continue-as-new between the compute and this
// gate reaches the same place from the other side: workflow.GetVersion markers do not
// cross a run, so a walk whose compute ran on the old main-staging path can decide its
// gate on this one.
func (wf *csWorkflows) readComputedPlanSource(
	ctx workflow.Context, in deliveryActivityInput,
) (projectstate.Project, error) {
	_, branch := wf.designVenue(ctx, in.ProjectID, in.ActivityID)
	src, err := wf.readProjectOnBranch(ctx, in.ProjectID, branch)
	if err == nil {
		return src, nil
	}
	if !isReadNotFound(err) {
		return projectstate.Project{}, err
	}
	workflow.GetLogger(ctx).Info("delivery.projectDesign.landFromMain",
		"activityId", in.ActivityID, "branch", designBranchLabel(branch),
		"reason", "the session branch holds no project state; the computed models are read off main")
	return wf.readProject(ctx, in.ProjectID)
}

// landComputedSlotOnMain stages one computed model on MAIN and commits it with provenance.
//
// A NIL model is the one shape it refuses, by name. It means the branch this gate read
// holds no draft for a slot the compute is required to have staged, and the honest answer
// is to fail the seal rather than to commit seven slots and leave the eighth as whatever
// main had — a half-landed plan is the state committedPlanInputs cannot tell from a whole
// one, and it would reach the pump.
func (wf *csWorkflows) landComputedSlotOnMain(
	ctx workflow.Context, in deliveryActivityInput, state *constructState,
	kind projectstate.ArtifactKind, model projectstate.ArtifactModel,
) error {
	if model == nil {
		return newError(fwmanager.FailedPrecondition,
			"cannot seal Project Design: no computed "+kind.WireName()+" to land on main for activity "+
				string(in.ActivityID)+" — the compute stages all "+
				strconv.Itoa(len(projectDesignComputedKinds()))+" slots, so this one is missing")
	}
	env, encErr := encodeModel(model)
	if encErr != nil {
		return fwmanager.MapError(encErr)
	}
	v, err := wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
		return wf.Acts.DesignSessionStageArtifactForReviewOnBranch(ctx, projectstate.ProjectID(in.ProjectID),
			expected, "", env)
	})
	if err != nil {
		return err
	}
	state.walk.headVersion = v
	v, err = wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
		return wf.Acts.DesignSessionCommitArtifactWithProvenance(ctx, projectstate.ProjectID(in.ProjectID), expected,
			kind, gateActorOperator, projectDesignDraftedBy)
	})
	if err != nil {
		return err
	}
	state.walk.headVersion = v
	return nil
}

// projectDesignDraftedBy is the draftedBy provenance on every slot M0 commits. It says
// PLATFORM rather than an agent charter because nothing drafted these: the plan is derived
// and the numbers are doctrine, so attributing them to an agent would invent an author.
const projectDesignDraftedBy = "platform:deterministic-project-design"

// advanceToConstruction seals Phase 2. Guarded on the READ-BACK phase rather than on the
// run's own belief, because the seal is reachable from a replay and from a re-decided
// round, and AdvancePhase has no ceiling of its own.
func (wf *csWorkflows) advanceToConstruction(ctx workflow.Context, in deliveryActivityInput, state *constructState) error {
	proj, err := wf.readProject(ctx, in.ProjectID)
	if err != nil && !isReadNotFound(err) {
		return err
	}
	if proj.Phase >= projectstate.PhaseConstruction {
		workflow.GetLogger(ctx).Info("delivery.projectDesign.alreadySealed",
			"activityId", in.ActivityID, "phase", int(proj.Phase))
		return nil
	}
	v, err := wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
		return wf.Acts.ProjectStateAdvancePhase(ctx, projectstate.ProjectID(in.ProjectID), expected)
	})
	if err != nil {
		return err
	}
	state.walk.headVersion = v
	return nil
}

// reasonOf is the engine's one-line reason, "" when the set carries none.
func reasonOf(set ReviewSet) string {
	if set.Reason == nil {
		return ""
	}
	return *set.Reason
}

// gateActorSystem is who the ledger records when the committed review policy — not a
// person — closed the gate. Beside gateActorOperator (constructactivity.go).
const gateActorSystem = "system"

// lifecyclePhaseByID finds a lifecycle's phase by its id.
func lifecyclePhaseByID(lc methodassets.Lifecycle, phaseID string) (methodassets.LifecyclePhase, bool) {
	for _, p := range lc.Phases {
		if p.ID == phaseID {
			return p, true
		}
	}
	return methodassets.LifecyclePhase{}, false
}

// ---------------------------------------------------------------------------
// THE GATE'S SUSPEND
// ---------------------------------------------------------------------------

// awaitTaskDecision suspends this task's gate until a person answers it, reading ONE
// channel — its own inbox — and dispatching on the message kind. It carries the existing
// gate's vocabulary and budgets verbatim: maxPhaseRedrafts, the outcome strings, and the
// enterPhaseGate / enterHumanStage / leaveHumanStage human-stage bookkeeping.
//
// NO TaskID FILTER APPEARS HERE. The inbox is per-task by construction, which is what
// replaces the construction gate's filter-by-gate-KEY and the design session's implicit
// one-session-one-kind assumption.
//
// RESOLVE BEFORE DECISION. A comment status is applied before a decision is acted on, so
// a bulk resolve lands first. That guarantee is STRONGER here than the old registration
// order it replaces: the router already put the messages in history order, so this loop
// does not have to prefer one channel over another to get it.
//
// EVERY ITERATION BEGINS WITH drainPending. The router cannot wait for a slot (it never
// blocks), so the RECEIVER is what pulls an overflowed message through, and the one
// moment a slot is known to have freed is just after a receive. Skip that call and a 65th
// signal sits in `pending` until the task retires.
//
// A SEND-BACK PAST THE BUDGET KEEPS AWAITING rather than failing, exactly as sendBackGate
// does today. Changing that is not in this wave.
// autogateReason, when non-nil, says this gate is held ONLY because its round carries an open
// comment: the review policy asked for no human. The moment the last one is resolved the gate
// passes itself, with that reason.
func (wf *csWorkflows) awaitTaskDecision(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	t methodassets.LifecycleTask, tc taskContext, ws *walkState, state *constructState,
	gate *gateLedger, inbox workflow.ReceiveChannel, autogateReason *string,
) (walkTaskState, error) {
	redraft := 0
	activityType := in.Activity.activityTypeName()
	state.enterPhaseGate(ctx, t.ID, redraft)
	for {
		ws.drainPending(t.ID)
		var msg routedSignal
		inbox.Receive(ctx, &msg)
		// EVERY PAYLOAD IS NIL-CHECKED, not just the two whose helpers guard (Task 8 review
		// finding 4). routedSignal round-trips through walkSnapshot.Pending as JSON, so a
		// message whose Kind and payload pointer disagree — a hand-crafted signal, a payload
		// the codec could not decode, a snapshot written by an older image — arrives here with
		// a nil pointer. Dereferencing it panics the WORKFLOW TASK, which Temporal retries
		// forever: the activity never moves and the ledger says nothing. So the missing payload
		// is logged and dropped, the same as the two guarded helpers already do, and the gate
		// keeps awaiting the decision it is actually there for.
		if !routedPayloadPresent(msg) {
			workflow.GetLogger(ctx).Error("a routed signal arrived with no payload for its kind; dropped",
				"activityId", in.ActivityID, "taskId", t.ID, "kind", msg.Kind)
			continue
		}
		switch msg.Kind {
		case routedKindStatus:
			// THE MIRROR SIGNAL'S ONE JOB (fix round 2): the Manager already wrote the status, and
			// this is the child re-asking whether a HELD AUTOGATE can now pass. Without it the
			// operator would resolve the last comment and the gate would sit there for ever with
			// nobody left who has to decide it.
			st, done, err := wf.reconsiderAutogate(ctx, in, lc, t, tc, state, gate, autogateReason, msg.Status)
			if err != nil {
				return walkTaskFailed, err
			}
			if done {
				return st, nil
			}
		case routedKindOverride:
			wf.recordGateOverride(ctx, in, state, t, msg.Override)
		case routedKindRedraft:
			// A re-draft at M0 is refused (noRedraftAtM0): there is no draft to re-run — the
			// plan is DERIVED — and withdrawing the round would strand the walk. The gate keeps
			// awaiting its decision (an approve, or a reject: rejectAtM0).
			if isM0Gate(lc, t) {
				logNoRedraftAtM0(ctx, in, t, "redraft")
				continue
			}
			// The operator asked for a re-draft instead of judging what is in front of them,
			// so the round is WITHDRAWN (nobody judged it) and the judged pair re-opens —
			// which IS the re-dispatch, expressed in the walker's own vocabulary. Executing
			// the re-run's own dispatch inputs is Task 12's.
			state.leaveHumanStage(ctx, t.ID, activityType, gateOutcomeSentBack)
			if err := wf.decideRound(ctx, in.csIn(), state, gate, &state.walk.headVersion, state.walk.cred,
				projectstate.RoundWithdrawn, gateActorOperator); err != nil {
				return walkTaskFailed, err
			}
			ws.feedback[string(roundJudges(t))] = signalNotes(msg.Redraft.Feedback)
			return walkTaskSentBack, nil
		case routedKindDecision:
			st, done, err := wf.decideTaskGate(ctx, in, lc, t, tc, ws, state, gate, msg.Decision, &redraft)
			if err != nil {
				return walkTaskFailed, err
			}
			if done {
				return st, nil
			}
		}
	}
}

// testingGateRefusesApprove is a human approve's check at a scenario testing gate: a human
// cannot approve a testing gate over a run that does not qualify (spec §1 T4; §6.5: the round
// "cannot passRound unless" the run holds up, whoever decides it). Resolving the gate's system
// comment used to make the approve an override on the record; T4 forbids that override. So
// the run is judged again at the approve — the venue may have recorded a new one since the
// hold — and while it still does not qualify the approve is refused: the hold lands again on
// the round (a fresh system comment naming why, which is how the reviewer learns the approve
// did not pass) and the gate keeps awaiting. When it qualifies, the judged run is what the
// pass cites (testingGateHeld records it on the gate). Every other gate is never refused here.
func (wf *csWorkflows) testingGateRefusesApprove(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, t methodassets.LifecycleTask,
	ws *walkState, state *constructState, gate *gateLedger,
) (bool, error) {
	if !scenarioTestingGate(lc, t) || workflow.GetVersion(ctx, changeTestingPassCitesRun, workflow.DefaultVersion, 1) < 1 {
		return false, nil
	}
	held, err := wf.testingGateHeld(ctx, in, lc, t, ws, state, gate)
	if err != nil || !held {
		return false, err
	}
	workflow.GetLogger(ctx).Warn("delivery.gate.approveRefusedOnTestingGate",
		"activityId", in.ActivityID, "taskId", t.ID, "roundId", gate.roundID,
		"consequence", "the testing task passes only on a qualifying test run; the gate keeps awaiting")
	return true, nil
}

// routedPayloadPresent reports whether a routed signal carries the payload its Kind names.
// The four kinds each have exactly one pointer, and an unknown kind carries none — which is
// also "not present", because a message this build cannot interpret must be dropped rather
// than silently taken for one of the four.
func routedPayloadPresent(msg routedSignal) bool {
	switch msg.Kind {
	case routedKindDecision:
		return msg.Decision != nil
	case routedKindStatus:
		return msg.Status != nil
	case routedKindOverride:
		return msg.Override != nil
	case routedKindRedraft:
		return msg.Redraft != nil
	}
	return false
}

// reconsiderAutogate is what a comment-status signal does at a gate (stage 4b1 Task 12, fix
// round 2). The Manager owns the WRITE — it landed the transition synchronously, so it could tell
// the reviewer that the comment does not exist or that the transition is illegal — and this is
// the half only the child can do: re-evaluate a gate that is held ONLY because the round carried
// an open comment, and pass it when the last one is gone.
//
// done=false keeps the gate awaiting, which is every case but the autogate's own release: a gate
// that a HUMAN has to answer is not affected by a resolve, and a nil autogateReason says so.
func (wf *csWorkflows) reconsiderAutogate(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	t methodassets.LifecycleTask, tc taskContext, state *constructState,
	gate *gateLedger, autogateReason *string, sig *setCommentStatusSignal,
) (walkTaskState, bool, error) {
	logger := workflow.GetLogger(ctx)
	if autogateReason == nil {
		logger.Info("a comment status was mirrored to a gate a human must answer; nothing to reconsider",
			"activityId", in.ActivityID, "taskId", t.ID, "commentId", sig.CommentID)
		return walkTaskFailed, false, nil
	}
	held, err := wf.roundHoldsOpenComments(ctx, in, state, gate.roundID)
	if err != nil {
		logger.Error("the round's thread could not be re-read; the gate keeps awaiting",
			"activityId", in.ActivityID, "taskId", t.ID, "err", err.Error())
		return walkTaskFailed, false, nil
	}
	if held {
		logger.Info("delivery.gate.stillHeldOnOpenComments",
			"activityId", in.ActivityID, "taskId", t.ID, "commentId", sig.CommentID)
		return walkTaskFailed, false, nil
	}
	state.leaveHumanStage(ctx, t.ID, in.Activity.activityTypeName(), gateOutcomeApproved)
	st, err := wf.passRound(ctx, in, lc, t, tc, state, gate, gateActorSystem, *autogateReason)
	return st, true, err
}

// decideTaskGate acts on ONE decision at a gate. done=false means the gate keeps
// awaiting: an unknown decision, or a send-back whose human-paced budget is spent.
func (wf *csWorkflows) decideTaskGate(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	t methodassets.LifecycleTask, tc taskContext, ws *walkState, state *constructState,
	gate *gateLedger, sig *taskDecisionSignal, redraft *int,
) (walkTaskState, bool, error) {
	activityType := in.Activity.activityTypeName()
	// THE ROUND IDENTITY CHECK (stage 4b3 Task 6). A zero Round means the sender had no round
	// identity to carry — see taskDecisionSignal.Round for the three, of which the live and
	// measured one is a decision recorded before the field existed — and is ACCEPTED. A non-zero
	// one that does not match the gate's own round is a decision about an artifact this gate is
	// no longer judging: a redraft withdrew the round the reviewer read and opened the next one.
	// The decision is REFUSED and the gate keeps awaiting the current round.
	//
	// 🔴 AND THE REVIEWER IS NOT TOLD — HALF OF THIS DEFECT IS STILL OPEN. This comment used to
	// say the reviewer "is told the artifact moved and which revision is current". Nothing
	// reaches them. What follows is a workflow log line and `done=false`: no operator note on the
	// row, no view member a gate card could render, no notification. A human who approves a
	// superseded round sees only that their submission did not land, which is exactly the
	// "indistinguishable from a lost signal" case the sentence claimed to have closed. The
	// REFUSAL is correct and pinned; the operator-facing half needs a surfaced fact and is
	// carried in docs/bugs/2026-09-29-stage4b3-earmarks.md.
	//
	// IT IS NOT A FORK PROBLEM AND NO STAGE CHECK COULD HAVE CAUGHT IT. The façade's
	// requireOpenRound asks whether a round is OPEN; so did this function, two arms below, when it
	// re-read the thread. Both answers go true again the instant n+1 opens.
	if sig.Round != 0 && sig.Round != gate.number {
		workflow.GetLogger(ctx).Warn("delivery.gate.decisionNamesASupersededRound",
			"activityId", in.ActivityID, "taskId", t.ID,
			"decidedRound", sig.Round, "currentRound", gate.number,
			"consequence", "the decision is not applied; the gate keeps awaiting the current round")
		return walkTaskFailed, false, nil
	}
	switch sig.Decision {
	case ReviewApprove:
		// THE TOCTOU RE-CHECK (fix round 2, review finding F1). The façade refuses an approve while
		// a change request is open, but a signal is fire-and-forget: a comment filed in the
		// millisecond after that check would otherwise be approved over. The retired rail re-checked
		// in the same place and for the same reason. Open QUESTIONS deliberately do NOT block — a
		// human is looking at them (ReviewCommentBlocksApprove).
		if wf.threadRefusesApprove(ctx, in, t, state, gate, sig) {
			return walkTaskFailed, false, nil
		}
		if refused, err := wf.testingGateRefusesApprove(ctx, in, lc, t, ws, state, gate); err != nil || refused {
			return walkTaskFailed, err != nil, err
		}
		state.leaveHumanStage(ctx, t.ID, activityType, gateOutcomeApproved)
		if err := wf.closeGateRound(ctx, in.csIn(), state, gate, &state.walk.headVersion, state.walk.cred,
			projectstate.VerdictApprove, projectstate.RoundPassed, sig.Feedback); err != nil {
			return walkTaskFailed, true, err
		}
		state.m0Option = m0OptionOf(lc, t, sig)
		st, err := wf.passRound(ctx, in, lc, t, tc, state, gate, gateActorOperator, decidedByOperator)
		return st, true, err
	case ReviewReject:
		// M0'S REJECT IS A DECISION THE PRODUCT OFFERS (spec §12 B7; use cases
		// commit-to-a-project-option [reject-all + feedback] and replan-under-scope-change
		// [reject]). It is not a send-back of a draft — the plan is derived — so it is
		// rejectAtM0's, not the redraft budget's below. A history recorded before the fence
		// refused it here and kept awaiting, and replays doing exactly that.
		if isM0Gate(lc, t) {
			if workflow.GetVersion(ctx, changeM0Reject, workflow.DefaultVersion, 1) < 1 {
				logNoRedraftAtM0(ctx, in, t, "sendBack")
				return walkTaskFailed, false, nil
			}
			return wf.rejectAtM0(ctx, in, t, ws, state, gate, sig.Feedback)
		}
		*redraft++
		if *redraft >= maxPhaseRedrafts {
			// Exhausted the human-paced redraft budget. Do NOT fail the activity and do NOT
			// re-enter the variance loop — keep awaiting the human, surfacing that
			// redrafting is spent (mirrors sendBackGate's anti-wedge staging).
			workflow.GetLogger(ctx).Warn("task redraft budget exhausted; keep awaiting human decision",
				"activityId", in.ActivityID, "taskId", t.ID)
			state.leaveHumanStage(ctx, t.ID, activityType, gateOutcomeSentBackExhausted)
			state.enterPhaseGate(ctx, t.ID, *redraft)
			return walkTaskFailed, false, nil
		}
		state.leaveHumanStage(ctx, t.ID, activityType, gateOutcomeSentBack)
		if err := wf.sendBackRound(ctx, in, t, state, gate, ws, sig.Feedback); err != nil {
			return walkTaskFailed, true, err
		}
		return walkTaskSentBack, true, nil
	case ReviewDecisionUnknown, ReviewWithdraw, ReviewAdvance, ReviewSetCommentStatus:
		// Not a verdict on this gate: the zero-value sentinel, or a decision this rail
		// answers through its own signal. Ignore and keep awaiting.
		return walkTaskFailed, false, nil
	}
	return walkTaskFailed, false, nil
}

// threadRefusesApprove is decideTaskGate's two reads of the round's thread, which a human approve
// must clear before it is applied: no change request open, and no approve over the PM's coverage
// send-back without a recorded reason (FPC Task 2.14). The façade refuses both with the sentence the
// reviewer reads; this is the same check where the signal lands, for the same fire-and-forget window.
// A thread that could not be read refuses too: the approve is not applied and the gate keeps awaiting.
func (wf *csWorkflows) threadRefusesApprove(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask, state *constructState,
	gate *gateLedger, sig *taskDecisionSignal,
) bool {
	log := workflow.GetLogger(ctx)
	open, err := wf.roundBlockingComments(ctx, in, state, gate.roundID)
	if err != nil {
		log.Error("the round's thread could not be read; the approve is not applied and the gate keeps awaiting",
			"activityId", in.ActivityID, "taskId", t.ID, "err", err.Error())
		return true
	}
	if len(open) > 0 {
		log.Warn("delivery.gate.approveRefusedOnOpenComments",
			"activityId", in.ActivityID, "taskId", t.ID, "open", len(open))
		return true
	}
	// AN APPROVE OVER THE PM'S COVERAGE SEND-BACK IS AN OVERRIDE, and an override is on the record
	// with a reason.
	refusal, err := wf.pmCoverageApproveRefusal(ctx, in, state, gate, sig.Feedback)
	if err != nil {
		log.Error("the round's thread could not be read; the approve is not applied and the gate keeps awaiting",
			"activityId", in.ActivityID, "taskId", t.ID, "err", err.Error())
		return true
	}
	if refusal != "" {
		log.Warn("delivery.gate.approveRefusedOverPMSendBack",
			"activityId", in.ActivityID, "taskId", t.ID, "reason", refusal)
		return true
	}
	return false
}

// changeM0Reject fences the M0 reject (rejectAtM0): an execution recorded before it refused
// a reject at the gate and kept awaiting its approve.
const changeM0Reject = "m0-reject"

// rejectAtM0 records the M0 gate's reject, and what it means depends on whether a
// commitment already stands — which main's SDP review says:
//
//   - NONE (the first M0 of the project, or one after a revoke): REJECT-ALL. No option is
//     acceptable; the round is decided sentBack with the architect's feedback, the SDP
//     review the gate presented reads rejected with the feedback on its thread
//     (recordRejectAll), the project stays in — or returns to — project design, and the M0
//     task re-runs (reopenJudgedPair): the options re-computed, a fresh round awaiting.
//   - A STANDING COMMITMENT (a replan re-opened M0 during construction): the revision is
//     rejected and not adopted. The round is decided sentBack, nothing lands on main, and
//     the activity exits again on the plan it committed: construction carries on against
//     the current network.
func (wf *csWorkflows) rejectAtM0(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask,
	ws *walkState, state *constructState, gate *gateLedger, fb *ReviewFeedback,
) (walkTaskState, bool, error) {
	head, err := wf.readProject(ctx, in.ProjectID)
	if err != nil {
		return walkTaskFailed, true, err
	}
	standing := slotForKind(head, projectstate.KindSdpReview).Status == projectstate.ReviewCommitted
	state.leaveHumanStage(ctx, t.ID, in.Activity.activityTypeName(), gateOutcomeSentBack)
	if err := wf.sendBackRound(ctx, in, t, state, gate, ws, fb); err != nil {
		return walkTaskFailed, true, err
	}
	if standing {
		workflow.GetLogger(ctx).Info("delivery.m0.revisionRejected", "activityId", in.ActivityID,
			"consequence", "the revision is not adopted; the commitment stands")
		if err := wf.recordBinaryExit(ctx, in.csIn(), &state.walk.headVersion, state, state.walk.cred); err != nil {
			return walkTaskFailed, true, err
		}
		return walkTaskExited, true, nil
	}
	if err := wf.recordRejectAll(ctx, in, state, signalNotes(fb)); err != nil {
		return walkTaskFailed, true, err
	}
	return walkTaskSentBack, true, nil
}

// recordRejectAll records the reject-all on main's SDP review: the review the gate
// presented is staged there (the compute stages it on the session branch, and main holds
// it only once a decision lands), then recorded rejected with the feedback.
func (wf *csWorkflows) recordRejectAll(ctx workflow.Context, in deliveryActivityInput, state *constructState, feedback string) error {
	src, err := wf.readComputedPlanSource(ctx, in)
	if err != nil {
		return err
	}
	model := slotForKind(src, projectstate.KindSdpReview).Model
	if model == nil {
		return newError(fwmanager.FailedPrecondition,
			"cannot record the reject-all: no computed SDP review to record it on for activity "+string(in.ActivityID))
	}
	env, encErr := encodeModel(model)
	if encErr != nil {
		return fwmanager.MapError(encErr)
	}
	pid := projectstate.ProjectID(in.ProjectID)
	v, err := wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
		return wf.Acts.DesignSessionStageArtifactForReviewOnBranch(ctx, pid, expected, "", env)
	})
	if err != nil {
		return err
	}
	state.walk.headVersion = v
	v, err = wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
		return wf.Acts.ProjectStateRecordSdpReviewOutcome(ctx, pid, expected, projectstate.ReviewRejected, feedback)
	})
	if err != nil {
		return err
	}
	state.walk.headVersion = v
	return nil
}

// noRedraftAtM0 is the sentence the M0 refusals give, and it is the SERVER's copy of the
// SPA's NO_SDP_SEND_BACK: there is no draft at M0 to re-run — the plan is derived — so to
// change it you amend the Architecture, and re-opening Architecture makes the compute
// recompute rather than ask for an acknowledgement. A reject at M0 is NOT refused: it is
// the reject-all / reject-the-revision decision (rejectAtM0). Stated once so the sites
// cannot drift.
const noRedraftAtM0 = "M0 has no redraft: the project plan is DERIVED, so changing it means amending the Architecture (slot 5) — re-opening it recomputes the plan and opens a fresh M0 round"

// logNoRedraftAtM0 records the refusal and says the gate is still waiting, so an operator
// reading the log is not left thinking their decision landed.
func logNoRedraftAtM0(ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask, kind string) {
	workflow.GetLogger(ctx).Warn("delivery.gate.refusedSendBack",
		"activityId", in.ActivityID, "taskId", t.ID, "decision", kind,
		"reason", noRedraftAtM0, "gate", "still awaiting approve")
}

// sendBackRound records the rejection: the human's verdict with the comments that rode
// with it, the round decided sentBack, and the REJECTED attempt at the review task —
// which is what leaves the phase incomplete and makes the redraft render as App A's "a
// failing review causes the developer to repeat the preceding internal task". The
// feedback is carried WALK-LOCALLY onto the judged task, so its redraft is dispatched
// with the steer that rejected it rather than against the prompt that was just refused.
func (wf *csWorkflows) sendBackRound(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask,
	state *constructState, gate *gateLedger, ws *walkState, fb *ReviewFeedback,
) error {
	csIn := in.csIn()
	if err := wf.closeGateRound(ctx, csIn, state, gate, &state.walk.headVersion, state.walk.cred,
		projectstate.VerdictSendBack, projectstate.RoundSentBack, fb); err != nil {
		return err
	}
	if err := wf.rejectGateAttempt(ctx, csIn, state, gate, &state.walk.headVersion, state.walk.cred); err != nil {
		return err
	}
	ws.feedback[string(roundJudges(t))] = signalNotes(fb)
	return nil
}

// (applyRoundCommentStatus IS GONE, and its absence is the point — stage 4b1 Task 12, fix round
// 2. The child used to be the WRITER of a comment status, through a signal nothing ever sent.
// The Manager writes it now, synchronously, so it can tell the reviewer that the comment does not
// exist or that the transition is illegal; the mirror signal that follows carries no write at all,
// and what the child does with it is reconsiderAutogate — re-ask whether a gate held on an open
// comment may now pass. Two writers of one transition would have meant one of them erroring:
// applyReviewCommentStatus refuses resolved->resolved as a ContractMisuse.)

// recordGateOverride records an operator override that arrived at a gate. The operator
// steered the ACTIVITY rather than answering the gate, so the override is recorded as the
// operator note the construction rail already records for one (overrideNoteKind) and the
// gate KEEPS AWAITING its decision. Executing the override's own directive — retry, skip,
// takeover — against a task DAG rather than a flat phase list is Task 12's.
func (wf *csWorkflows) recordGateOverride(
	ctx workflow.Context, in deliveryActivityInput, state *constructState,
	t methodassets.LifecycleTask, sig *operatorOverrideSignal,
) {
	if sig == nil {
		return
	}
	kind, ok := overrideNoteKind(sig.Override.Kind)
	if !ok {
		workflow.GetLogger(ctx).Error("an override with no note kind reached a gate; nothing recorded",
			"activityId", in.ActivityID, "taskId", t.ID)
		return
	}
	if err := wf.recordOperatorNote(ctx, in.csIn(), state, &state.walk.headVersion, state.walk.cred,
		kind, t.ID, noteFeedback{text: sig.Override.Notes, comments: sig.Override.Comments}); err != nil {
		workflow.GetLogger(ctx).Error("the override could not be recorded; the gate keeps awaiting",
			"activityId", in.ActivityID, "taskId", t.ID, "err", err.Error())
	}
}

// ---------------------------------------------------------------------------
// THE OBSERVE LADDER (R-L mitigation i)
//
// A flat 15s poll costs ≈4 history events (timer started, timer fired, activity
// scheduled, activity completed) each, and ONE child holds ELEVEN observe loops for a
// `requirements` activity. The ladder spends a fraction of that history: fast while a
// job plausibly finishes in a minute, then coarse, because a job that has run ten
// minutes will not finish in the next fifteen seconds.
//
//	 4 polls × 15s  =   1 min   (the common case: a job that just finished)
//	 9 polls × 60s  =   9 min   (to the 10-minute mark)
//	28 polls × 300s = 140 min   (to gatedJobObserveCeiling, 150 min)
//	-------------------------------------------------------------------
//	41 polls ≈ 164 events.
//
// THE CEILING (R54, final review I3). Since the agent task spec moved the check gate
// INTO the job, a gated job legitimately runs past the agent's own 25 minutes: the
// agent step, then up to 45 minutes of checks, plus spec, edit-scope, gen-tests and
// record steps. The venue bounds the whole job, so the Manager observes for that bound
// plus a margin, and a job that is still running then is genuinely stuck. Below the
// bound, the ladder would declare PipelineFailed for a run that then goes green.
// Temporal: moving the ceiling changes the timer schedule, so deploying it rides the
// drain the release already requires.
// ---------------------------------------------------------------------------

// gatedJobTimeoutBound is the cloud venue's total bound on one dispatched job: the
// job-level `timeout-minutes: 90` of method-assets' assets/workflows/aiarch-construct.yml.tmpl
// (job `construct`) and aiarch-design.yml.tmpl (job `draft`, which also runs answer
// jobs). TestObserveCeilingCoversTheJobBound pins it to the templates.
const gatedJobTimeoutBound = 90 * time.Minute

// gatedJobLocalWorstCase is the LOCAL rail's worst case for one gated job, which has no
// job-level bound: its steps run back to back, each under its own timeout
// (agenticjobaccess.go): version probe 30s, task-spec 15m (gateStepTimeout), scenario-test
// generation 15m, the agent 25m (defaultLocalRunTimeout), edit-scope 15m, the check gate
// 45m (checkGateTimeout, the templates' checks-step `timeout-minutes: 45`), record 15m =
// 0.5 + 15 + 15 + 25 + 15 + 45 + 15 = 130.5m. That is more than the cloud's 90m, so it
// sets the ceiling; every step finishing at its limit is far from typical, but a job that
// is merely slow must not be declared stuck.
const gatedJobLocalWorstCase = 130*time.Minute + 30*time.Second

// gatedJobObserveCeiling is how long the Manager observes one dispatched job before it
// is declared stuck (R54, R64): the larger of the two worst cases (130.5m local, 90m
// cloud) plus a 15-minute margin for queueing and the last poll = 145.5m, rounded UP to
// 150m so the slow rung of the ladder lands exactly on it (10m of fast and medium polls,
// then 28 × 5m).
const gatedJobObserveCeiling = 150 * time.Minute

// The ceiling must cover both worst cases plus the margin; a constant moved without the
// others fails to compile (a negative constant cannot convert to uint).
const _ = uint(gatedJobObserveCeiling - max(gatedJobTimeoutBound, gatedJobLocalWorstCase) - 15*time.Minute)

const (
	observeFastInterval = 15 * time.Second
	observeFastPolls    = 4
	observeMedInterval  = 60 * time.Second
	observeMedPolls     = 9
	observeSlowInterval = 300 * time.Second
	// observeSlowPolls fills the ladder out to gatedJobObserveCeiling (28).
	observeSlowPolls = int((gatedJobObserveCeiling - observeFastPolls*observeFastInterval -
		observeMedPolls*observeMedInterval) / observeSlowInterval)
	// maxObserveTotalPolls is the ladder's length — the ONE bound both observe loops use,
	// so there is one ladder and not two that drift.
	maxObserveTotalPolls = observeFastPolls + observeMedPolls + observeSlowPolls // 41
)

// observeInterval is the ladder as a pure function of the poll index, so the schedule
// is one readable table rather than three loops.
func observeInterval(poll int) time.Duration {
	switch {
	case poll < observeFastPolls:
		return observeFastInterval
	case poll < observeFastPolls+observeMedPolls:
		return observeMedInterval
	}
	return observeSlowInterval
}

// ---------------------------------------------------------------------------
// CONTINUE-AS-NEW ON A HISTORY BUDGET (R-L mitigation ii)
// ---------------------------------------------------------------------------

// deliveryActivityHistoryBudget is the child's own ceiling, below the server's. The
// server's suggestion (GetContinueAsNewSuggested) is the primary signal because it
// knows the namespace's real limits; the budget is the floor for a deployment that
// does not set one, and 4000 leaves room for the ~128-event dispatch the ladder produces
// plus a gate, so a continue never lands mid-task.
const deliveryActivityHistoryBudget = 4000

// shouldContinueAsNew is checked ONLY where inflight == 0: no coroutine holds a gate
// or a poll, so walkSnapshot is complete and nothing is abandoned mid-dispatch.
//
// Why the child needs this AT ALL, when neither rail it replaces did: today
// SystemDesignPhaseWorkflow starts a CHILD co-author per kind, so a `requirements`
// activity is FOUR histories (measured: 187 and 311 events per co-author fixture, in
// a test env whose poll returns instantly). The generic child collapses all eight
// tasks and three critique dispatches into ONE execution. Collapsing the histories is
// the point of the wave; letting one of them grow unbounded is not.
// It is a plain function over the SDK's own two accessors, with NO injectable budget: the
// test environment exposes SetCurrentHistoryLength, so the case that drives a continue
// drives the PRODUCTION const rather than a smaller number substituted for it.
func shouldContinueAsNew(ctx workflow.Context) bool {
	info := workflow.GetInfo(ctx)
	return info.GetContinueAsNewSuggested() || info.GetCurrentHistoryLength() > deliveryActivityHistoryBudget
}

// ---------------------------------------------------------------------------
// THE SESSION'S EDGES — seeded from the ledger, opened, finalised, failed
// ---------------------------------------------------------------------------

// bindRowAccessors binds the activity's execution ROW onto the walk's context, so every
// applyRecovering call below reaches the Conflict arm holding the row it is writing. ONE
// row per walk: the child writes exactly one activity's.
func (wf *csWorkflows) bindRowAccessors(ctx workflow.Context, in deliveryActivityInput, state *constructState) workflow.Context {
	return csBindRowAccessor(ctx, in.ActivityID, state)
}

// seedWalkFromLedger rebuilds the walk's position. It PREFERS in.Resume over the ledger
// when the snapshot is present, because the snapshot knows the in-memory feedback,
// produced refs and undelivered signals that the ledger does not record per task; the
// ledger is what a FRESH execution of an activity that already ran must read.
//
// Off the ledger: a task whose LATEST attempt passed is passed, and every task's revision
// is the highest number the attempt and round ledgers hold for it — so the next round id
// continues the ledger's numbering instead of colliding with it.
//
// THE SKIP-IF-COMMITTED GUARD LIVES HERE NOW (stage 4b1 Task 10), and it is the second half
// of the seed rather than a nicety. SystemDesignPhaseWorkflow read the head-state once at
// start and skipped every already-committed step, because a restart that re-spawned the
// mission child over a committed mission is a real 2026-07-16 incident. Retiring that parent
// without moving its guard would re-introduce the incident.
//
// WHAT IT ACTUALLY PROTECTS, re-measured (Task 10 review, F2), because the first draft of this
// paragraph claimed this repo's three design activities have NO execution row and that is
// FALSE: `requirements` holds eight passed attempts, `architecture` two plus a passed round 2,
// `projectDesign` one. Those rows exist because the stage-3 backfill wrote them, so on THIS
// project the two answers agree and the guard is belt-and-braces. It is load-bearing for a
// project whose LEDGER IS EMPTY and whose SLOTS ARE COMMITTED — every project onboarded before
// the execution ledger existed, and any whose backfill has not run — where a ledger-only seed
// marks every task pending and the first thing the pump does is re-draft a mission that was
// committed months ago. A task whose artifact kind is COMMITTED on main is therefore seeded
// passed, whatever the ledger holds.
//
// Pure over values already in workflow history (the start snapshot's recorded read).
func (wf *csWorkflows) seedWalkFromLedger(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, proj projectstate.Project,
) *walkState {
	if in.Resume != nil {
		resumed := walkStateFrom(lc, in.Resume)
		resumed.rec = wf.Deliveries
		workflow.GetLogger(ctx).Info("delivery.walk.resumed", "activityId", in.ActivityID,
			"tasks", len(in.Resume.ByTask), "pending", len(in.Resume.Pending))
		return resumed
	}
	row := proj.ActivityExecution[string(in.ActivityID)]
	// T4 (spec §1): an uncited testing pass does not seed the testing task passed, so a walk
	// over a ledger that carries one — the backfill's, an override written before the rule —
	// stops at the testing gate and judges the run there. The numbering below still counts
	// the dropped attempt, so the gate's next attempt does not collide with it.
	seeded := row
	if lifecycleBindsTestPlan(lc) && workflow.GetVersion(ctx, changeTestingPassCitesRun, workflow.DefaultVersion, 1) >= 1 {
		seeded.Attempts = projectstate.QualifiedAttempts(true, row.Attempts)
	}
	ws := newWalkState(lc)
	ws.rec = wf.Deliveries
	for _, t := range lc.Tasks {
		latest, _ := latestTaskOutcome(seeded, projectstate.MethodTask(t.ID))
		_, n := latestTaskOutcome(row, projectstate.MethodTask(t.ID))
		if latest == projectstate.OutcomePassed || committedArtifactOfTask(proj, lc, t) {
			ws.byTask[t.ID] = walkTaskPassed
			if a, ok := latestPassedAttempt(seeded, projectstate.MethodTask(t.ID)); ok {
				ws.produced[t.ID] = producedFromLedger(a)
			}
		}
		if int64(n) > ws.revision[t.ID] {
			ws.revision[t.ID] = int64(n)
		}
	}
	for _, r := range row.Reviews {
		if r.Round > ws.revision[string(r.TaskID)] {
			ws.revision[string(r.TaskID)] = r.Round
		}
	}
	if workflow.GetVersion(ctx, changePlanDefectRoute, workflow.DefaultVersion, 1) >= 1 {
		seedSentBackRounds(lc, row, ws, restageOnReopen(ctx))
	}
	if workflow.GetVersion(ctx, changeRestageAtSeed, workflow.DefaultVersion, 1) >= 1 {
		restageStalePasses(lc, row, ws)
	}
	reopenAtSeed(ctx, in, lc, ws)
	return ws
}

// seedSentBackRounds is what a fresh run owes a send-back the last run never finished. The
// judged task's latest attempt reads passed, so the plain seed would mark it passed and the
// review would re-judge the very work it just rejected, with no redraft. A latest sent-back round
// whose judged task has no later passed attempt seeds that task pending, with the round's steer:
// a redraft that failed has not answered it either. A task that reported the defect holds until its gate passes again, or its redraft
// would race the old plan.
//
// With restage, a seeded re-open restages as a live one does: every passed task that consumes the
// re-opened pair goes back to pending, so a fresh run never resumes past a stale pass.
func seedSentBackRounds(lc methodassets.Lifecycle, row projectstate.ActivityExecution, ws *walkState, restage bool) {
	for _, t := range lc.Tasks {
		if t.Kind != methodassets.LifecycleTaskReview || t.Reviews == "" {
			continue
		}
		if ws.byTask[t.ID] == walkTaskPassed {
			continue
		}
		latest, ok := latestRound(row, t.ID)
		if !ok || latest.Outcome != projectstate.RoundSentBack || attemptEndedAfter(row, t.Reviews, latest.DecidedAt, true) {
			continue
		}
		ws.byTask[t.Reviews] = walkTaskPending
		ws.feedback[t.Reviews] = roundSteer(latest)
		if restage {
			restageDownstream(lc, ws, t, false)
		}
	}
	for _, t := range lc.Tasks {
		if t.SendsBackTo == "" || ws.byTask[t.SendsBackTo] == walkTaskPassed {
			continue
		}
		if round, ok := latestPlanDefectRound(row, t.SendsBackTo); ok && !attemptEndedAfter(row, t.ID, round.DecidedAt, false) {
			ws.byTask[t.ID] = walkTaskHeld
		}
	}
}

// changeRestageAtSeed fences restageStalePasses: a history recorded before it seeded every
// ledger pass as passed.
const changeRestageAtSeed = "tpr57-restage-at-seed"

// restageStalePasses is the restage a live re-open does (restageDownstream), recovered from the
// ledger for a fresh run: the walk's own restage lives in workflow memory, so an activity that exits
// after a review was sent back and re-passed, but before a task consuming it ran again, would otherwise
// seed that task's old pass as current. Every task seeded PASSED whose latest passed attempt ended
// before the latest send-back round of a review it is input-downstream of (dependsOn, transitively, of
// the review or the dispatch it judges) is seeded pending at its ledger revision. A pass the ledger
// holds no attempt for (a committed slot) is left as seeded: there is no time to compare.
func restageStalePasses(lc methodassets.Lifecycle, row projectstate.ActivityExecution, ws *walkState) {
	for _, review := range lc.Tasks {
		if review.Kind != methodassets.LifecycleTaskReview || review.Reviews == "" {
			continue
		}
		sentBack, ok := latestSentBackDecision(row, review.ID)
		if !ok {
			continue
		}
		stale := map[string]bool{review.ID: true, review.Reviews: true}
		for _, t := range lc.Tasks { // declaration order is topological (ValidateLifecycle)
			if slices.ContainsFunc(t.DependsOn, func(dep string) bool { return stale[dep] }) {
				stale[t.ID] = true
			}
		}
		for _, t := range lc.Tasks {
			if t.ID == review.ID || t.ID == review.Reviews || !stale[t.ID] || ws.byTask[t.ID] != walkTaskPassed {
				continue
			}
			if a, passed := latestPassedAttempt(row, projectstate.MethodTask(t.ID)); passed && a.EndedAt != nil && a.EndedAt.Before(sentBack) {
				ws.byTask[t.ID] = walkTaskPending
			}
		}
	}
}

// latestSentBackDecision is when the gate's latest sent-back round was decided.
func latestSentBackDecision(row projectstate.ActivityExecution, gate string) (time.Time, bool) {
	var last time.Time
	for _, r := range row.Reviews {
		decided, err := time.Parse(time.RFC3339Nano, r.DecidedAt)
		if string(r.TaskID) == gate && r.Outcome == projectstate.RoundSentBack && err == nil && decided.After(last) {
			last = decided
		}
	}
	return last, !last.IsZero()
}

// latestRound is the highest-numbered round a task holds.
func latestRound(row projectstate.ActivityExecution, task string) (projectstate.ReviewRound, bool) {
	var best projectstate.ReviewRound
	found := false
	for _, r := range row.Reviews {
		if string(r.TaskID) == task && (!found || r.Round > best.Round) {
			best, found = r, true
		}
	}
	return best, found
}

// attemptEndedAfter reports whether a task holds a resolved attempt, or only a passed one, that
// ended after a round was decided. A round with no readable decision time has nothing to compare
// and is read as answered: the plain seed then stands.
func attemptEndedAfter(row projectstate.ActivityExecution, task, decidedAt string, passedOnly bool) bool {
	decided, err := time.Parse(time.RFC3339Nano, decidedAt)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(row.Attempts, func(a projectstate.TaskAttempt) bool {
		if string(a.Task) != task || a.EndedAt == nil || !a.EndedAt.After(decided) {
			return false
		}
		return a.Outcome == projectstate.OutcomePassed || (!passedOnly && a.Outcome != projectstate.OutcomePending)
	})
}

// roundSteer is the steer a sent-back round carried: its last verdict's summary.
func roundSteer(r projectstate.ReviewRound) string {
	for i := len(r.Verdicts) - 1; i >= 0; i-- {
		if r.Verdicts[i].Verdict == projectstate.VerdictSendBack && r.Verdicts[i].Summary != "" {
			return r.Verdicts[i].Summary
		}
	}
	return ""
}

// latestPassedAttempt is the highest-numbered PASSED attempt the ledger holds at task.
func latestPassedAttempt(row projectstate.ActivityExecution, task projectstate.MethodTask) (projectstate.TaskAttempt, bool) {
	var best projectstate.TaskAttempt
	found := false
	for _, a := range row.Attempts {
		if a.Task != task || a.Outcome != projectstate.OutcomePassed {
			continue
		}
		if !found || a.Attempt > best.Attempt {
			best, found = a, true
		}
	}
	return best, found
}

// producedFromLedger is a seeded task's output as the ledger recorded it: the attempt that
// passed and what it cited (attemptEvidence's two kinds, read back). It is what a review the
// walk still has to run judges when its producer passed in an EARLIER execution of the
// activity — the case the B12 fork made ordinary (stp passed beside a construction that then
// exhausted its variance budget, the activity exiting with stpReview never decided; since Task
// 5.5 construction waits on stpReview, but any exit between a dispatch's pass and its review's
// decision is the same case): the re-run seeded stp passed with nothing in ws.produced, so its
// round cited an empty subject
// and the store refused it ("empty subjectRef"), failing the re-run before it dispatched
// anything (dct5 scenario execute-a-project-activity P6).
func producedFromLedger(a projectstate.TaskAttempt) producedSubject {
	out := producedSubject{AttemptID: a.AttemptID, Outcome: a.Outcome, Detail: a.Detail}
	switch a.Evidence.Kind {
	case projectstate.EvidenceGit:
		out.StagedRef = a.Evidence.Ref
	case projectstate.EvidenceEpisode:
		out.EpisodeID = a.Evidence.Ref
	case projectstate.EvidenceNone, projectstate.EvidenceArtifact, projectstate.EvidenceContract, projectstate.EvidenceCheckRun:
		// A dispatch cites only the two kinds above (attemptEvidence); the others are a
		// gate's own citations, and the round's subject then falls to the attempt itself.
	}
	return out
}

// openReopenedGate records the re-opened gate's next attempt PENDING before the walk runs.
// The ledger otherwise still says the gate PASSED — its latest attempt is the one the walk
// that ended recorded — so App A's completion rule kept reading the phase complete and the
// activity DONE through a whole re-review the reviewer was being asked to decide. One
// pending attempt at the number the gate will decide (passGateAttempt / rejectGateAttempt
// resolve the same id) is the ledger saying the phase is open again.
func (wf *csWorkflows) openReopenedGate(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, ws *walkState, state *constructState,
) error {
	if in.Reopen == nil {
		return nil
	}
	gate, ok := lifecycleTaskByID(lc, in.Reopen.TaskID)
	if !ok {
		return nil
	}
	n := int(ws.revision[gate.ID]) + 1
	task := projectstate.MethodTask(gate.ID)
	return wf.openWorkAttempt(ctx, in.csIn(), state, &state.walk.headVersion, state.walk.cred,
		task, n, projectstate.AttemptID(string(in.ActivityID), task, n))
}

// reopenAtSeed applies a DispatchActivityTask reopen (deliveryActivityInput.Reopen) to the
// freshly seeded walk: the named gate's judged pair goes back to pending at revision n+1 and
// carries the dispatch's steer — the send-back rule, so the walk re-produces exactly the task
// the caller asked for and judges it again. A gate that judges nothing of its own (the M0 row)
// re-opens itself, which recomputes its subject.
func reopenAtSeed(ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, ws *walkState) {
	if in.Reopen == nil {
		return
	}
	gate, ok := lifecycleTaskByID(lc, in.Reopen.TaskID)
	if !ok {
		workflow.GetLogger(ctx).Error("delivery.walk.reopenUnknownTask; the walk runs as seeded",
			"activityId", in.ActivityID, "taskId", in.Reopen.TaskID)
		return
	}
	judged := roundJudges(gate)
	for _, id := range []string{gate.ID, string(judged)} {
		ws.byTask[id] = walkTaskPending
	}
	// A re-opened gate restages what consumes it, as a live re-open does (a peer's design review
	// re-opened for another component's plan blocker re-runs this activity's construction too).
	if restageOnReopen(ctx) {
		restageDownstream(lc, ws, gate, false)
	}
	// NO REVISION BUMP: the seed already holds the ledger's count (the rounds a gate has
	// held, the attempts a dispatch has made), which is exactly the revision a live
	// send-back would have reached — the next round and the next dispatch take n+1 from it.
	ws.feedback[string(judged)] = signalNotes(in.Reopen.Feedback)
	workflow.GetLogger(ctx).Info("delivery.walk.reopened", "activityId", in.ActivityID,
		"gate", gate.ID, "judged", string(judged))
}

// seedTaskAttempts raises the run's per-task dispatch counter to whatever the ledger already
// holds, off both ledgers. It is seedResumeFromLedger's counter half, kept because the variance
// loop mints an AttemptID per dispatch and a colliding id is silently absorbed as a replay — the
// second dispatch would then vanish into the first. A GATE task is counted off BOTH the attempts
// and the rounds, because one counter mints both and a resume that looked only at the attempts
// could re-open a round the review ledger already holds.
//
// Pure over values already in workflow history (the start snapshot's recorded read).
func seedTaskAttempts(state *constructState, row projectstate.ActivityExecution) {
	for _, a := range row.Attempts {
		seedTaskCount(state, a.Task, a.Attempt)
	}
	for _, r := range row.Reviews {
		seedTaskCount(state, r.TaskID, int(r.Round))
	}
}

// committedArtifactOfTask reports whether the artifact THIS task is about is already
// committed on main — the skip-if-committed guard's one question.
//
// It answers false for every construction task by construction, and that is not an accident
// worth relying on quietly: designSlotOfTask resolves only the seventeen artifact SLOTS, and a
// construction task's output is a commit this store does not hold, so there is no slot whose
// status could say the work is done. Only a design task can be skipped this way, which is
// exactly the guard SystemDesignPhaseWorkflow had.
//
// The M0 review task is deliberately included: its `artifactKind` is sdpReview, so a
// projectDesign activity whose SDP review is already committed does not recompute the plan.
func committedArtifactOfTask(proj projectstate.Project, lc methodassets.Lifecycle, t methodassets.LifecycleTask) bool {
	kind, ok := designSlotOfTask(lc, t)
	if !ok {
		return false
	}
	return slotForKind(proj, kind).Status == projectstate.ReviewCommitted
}

// latestTaskOutcome is the outcome and number of the highest-numbered attempt the ledger
// holds at a task, or (OutcomePending, 0) when it holds none.
func latestTaskOutcome(row projectstate.ActivityExecution, task projectstate.MethodTask) (projectstate.TaskOutcome, int) {
	out, best := projectstate.OutcomePending, 0
	for _, a := range row.Attempts {
		if a.Task != task || a.Attempt < best {
			continue
		}
		out, best = a.Outcome, a.Attempt
	}
	return out, best
}

// openActivityRow births the activity's execution row, pins the lifecycle in force and
// opens the per-activity branch + PR — the same three facts ConstructActivityWorkflow's
// step 0 and step 2a record, reached through the same helpers so the two rails cannot
// disagree about what starting an activity means. The git half is dormant (a no-op) when
// the slice is unwired, and it adds NO second reader of projectRepo: startedCred and
// openActivityBranchAndPR both route through the one gitEnabled, which is where
// isGitLocalVenue recognition already lives (R6).
func (wf *csWorkflows) openActivityRow(ctx workflow.Context, in deliveryActivityInput, state *constructState) error {
	csIn := in.csIn()
	state.walk.headVersion = wf.readVersion(ctx, in.ProjectID)
	cred, gitOn, err := wf.startedCred(ctx, in.ProjectID)
	if err != nil {
		return err
	}
	state.walk.cred, state.walk.gitOn = cred, gitOn
	// The pre-ledger arm (DefaultVersion of changeExecutionLedger) stamped a git row's
	// "started" instead; it was reachable only by replaying a history recorded before the
	// ledger existed, and none exists, so it was deleted in dct4 with its RA verb.
	if state.executionLedger {
		if err := wf.openActivity(ctx, csIn, state, cred, &state.walk.headVersion); err != nil {
			return err
		}
	}
	gf, err := wf.openActivityBranchAndPR(ctx, csIn, cred, &state.walk.headVersion)
	if err != nil {
		return err
	}
	state.walk.gf = gf
	return nil
}

// recordTaskAttempt records what a strategy produced as ONE attempt on the append-only
// task ledger.
//
// It is a NO-OP when the strategy produced no attempt id, and that is the honest reading
// rather than a guard: judgedTaskStrategy produces nothing at all (a review's subject is
// its judged task's output), and the attempt that matters for a review task is the GATE
// attempt passRound and sendBackRound write. A strategy that dispatched something and
// wants its attempt on the ledger returns the id it recorded.
func (wf *csWorkflows) recordTaskAttempt(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask,
	tc taskContext, produced producedSubject, state *constructState,
) error {
	if !state.executionLedger || produced.AttemptID == "" {
		return nil
	}
	kind, ref := attemptEvidence(produced)
	return wf.recordAttempt(ctx, in.csIn(), state, &state.walk.headVersion, state.walk.cred,
		projectstate.TaskAttemptInput{
			AttemptID:    produced.AttemptID,
			TaskID:       projectstate.MethodTask(t.ID),
			Attempt:      int64(tc.Attempt),
			Actor:        projectstate.ActorAgent,
			Outcome:      produced.Outcome,
			EvidenceKind: kind,
			EvidenceRef:  ref,
			// The strategy's own sentence, DURABLY (stage 4b2). It was produced and dropped:
			// sdpComputeStrategy has recorded which planning-assumption families the compute
			// had to default since 4b1, the ledger had nowhere to put it, and the M0 review —
			// a SPEND APPROVAL — showed the founder a cost with no trace of the numbers it
			// was computed on.
			Detail: produced.Detail,
		})
}

// attemptEvidence is what an attempt cites, and the ORDER is the point: the EPISODE first,
// because a construction task's whole output is a dispatch whose tokens the episode ledger
// holds and whose commit this store does not (resolveWorkAttempt cited exactly this on the
// retired rail); then the STAGED model, which is a design or compute task's output; then
// nothing, because a ref nobody can follow is worse than an absent one. No strategy returns
// both today — a design job's episode is captured under the same task but its attempt's
// evidence is the model a reviewer opens — and if one ever does, the episode is the one that
// says what was spent.
func attemptEvidence(produced producedSubject) (projectstate.EvidenceKind, string) {
	switch {
	case produced.EpisodeID != "":
		return projectstate.EvidenceEpisode, produced.EpisodeID
	case produced.StagedRef != "":
		return projectstate.EvidenceGit, produced.StagedRef
	}
	return projectstate.EvidenceNone, ""
}

// finalizeWalk closes a walk whose every task passed: the policy-gated LOCAL merge, the
// clean-pass tail (the architecture +1 relay, the change-reviewed record, the gated merge),
// the design slot commits, and LAST the activity's binary exit. They are reached through the
// helpers the construction rail already uses, so "the activity finished" means the same thing
// on either rail.
//
// THE ORDER OF THE LAST TWO IS THE INVARIANT, not a detail (wedge #6): the binary exit is
// what admits a DEPENDENT (projectstate.ResolveDependencySatisfied), so it may not be written until
// everything that puts this activity's work on main has put it there. See
// changeExitAfterTheWorkLands below for the fence that makes the reorder replay-safe, and
// recordBinaryExit for the measurement.
//
// A walk that ran out of ready tasks with some task UNPASSED has not finished, it has
// STOPPED, and saying otherwise would record a completed activity whose work never
// happened. The one way to get there is a send-back on a review task that names no
// judged pair to re-open, so the stuck task is named in the failure.
//
// THIS IS THE LAST GATE'S SITE, and it is identified from the DATA rather than asserted
// (stage 4b1 Task 11). The plan asks for the merge to hang off "the gate task of the LAST
// phase in lc.Phases"; measured across all fourteen lifecycles, that task is the last task in
// declaration order and nothing depends on it — so "every task passed", which is the condition
// this function is entered under, IS "the last phase's gate passed", and there is exactly one
// of them. Pinned by Test_LastPhaseGateIsTheWalksFinalTask, so a platform release that grew a
// task after the final gate fails there instead of merging a branch mid-walk. Writing the
// question out as a second branch inside passRound would have been a THIRD place that has to
// agree about when an activity is over, for no behaviour.
func (wf *csWorkflows) finalizeWalk(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	ws *walkState, state *constructState,
) (err error) {
	for _, t := range lc.Tasks {
		if ws.byTask[t.ID] != walkTaskPassed {
			return wf.failWalk(ctx, in, state, t.ID, temporal.NewNonRetryableApplicationError(
				"the walk has no task left to run and task "+t.ID+" never passed", "WalkStalled", nil))
		}
	}
	csIn := in.csIn()
	// THE MAIN-WRITE LEASE IS TAKEN HERE, AND HERE IS WHY HERE (stage 4b2). Everything
	// above this line writes to the ACTIVITY BRANCH or to the activity's own row, and both
	// are already serialised — the row by its CAS, the branch by being this activity's
	// alone. Everything below writes MAIN: runWalkMerge's merge, finalizeActivity's
	// mergeGated, and commitDesignArtifacts' N slot commits. So the lease brackets
	// exactly the main-writing tail and nothing else, and a walk that never reaches its
	// tail never asks for one.
	//
	// THE RELEASE IS DEFERRED, over every exit including the error paths: a lease leaked by
	// a returning error is a project that stops until the pump's deadline check reaps it.
	// It carries the epoch, so a release cannot free a lease a successor was granted after
	// the pump decided this execution was gone.
	//
	// AND IT REPORTS THE OUTCOME IT ACTUALLY REACHED (fix round 1, F5). It used to report
	// ActivityOutcomeCompleted unconditionally, which was a LIE on two of the three exits —
	// the `exited` return, where the variance loop gave the activity up, and every error
	// return, where the tail BROKE. That lie was the blocker's other half: the pump's finish
	// arm read it, marked the activity finished and deleted the child's future, so the
	// failure that followed a microsecond later had no channel left to arrive on and the run
	// reported a CLEAN, QUIESCENT cascade. The pump no longer trusts a signal over a future
	// it holds (pumpnextactivity.go, applyFinish), and this end of the wire no longer says
	// something it does not know.
	var exited bool
	epoch, leased := wf.requestMainWriteLease(ctx, in, state)
	if leased {
		defer func() { wf.releaseMainWriteLease(ctx, in, epoch, mainWriteTailOutcome(exited, err)) }()
	}
	exited, err = wf.runWalkMerge(ctx, in, lc, ws, state)
	if err != nil {
		return err
	}
	if exited {
		// The merge's own variance loop reached a terminal for the activity and recorded it: no
		// binary exit to write over it, and no design slots to commit off a branch that never
		// landed.
		return nil
	}
	// THE TAIL'S FAILURE IS RECORDED, AND IT DOES NOT CLAIM THE ACTIVITY FAILED (stage 4b3
	// Task 9; the earmark this replaces was written here in 4b2's fix round). An error from
	// either call below used to return straight through walkTasks without passing failWalk,
	// so no row was written at all and head state read Running — or Completed with
	// uncommitted slots — for an activity whose tail broke. The pump stops the cascade on the
	// child's future, which is safe; what was missing was the DURABLE record an operator can
	// see.
	//
	// recordTailFailure writes the third head fact through the verb that already exists. On a
	// row with no terminal yet it is an ORDINARY failure and lands as one; on a row that
	// already recorded its binary exit the store keeps the exit and records the tail detail
	// beside it. Neither arm is a decision taken here — the store owns it, which is why the
	// rule is written there and not in two callers.
	//
	// AND THE EXIT IS THE LAST THING THE TAIL DOES (wedge #6). The fence is what makes the
	// reorder replay-safe: a history recorded before it has no marker, reads DefaultVersion
	// and keeps the sequence it recorded (exit, then slot commits); every execution started
	// after it lands the work first and exits second. The marker is taken unconditionally,
	// at this one point, before either arm emits a command.
	exitLast := workflow.GetVersion(ctx, changeExitAfterTheWorkLands, workflow.DefaultVersion, 1) >= 1
	if err := wf.finalizeActivity(ctx, csIn, &state.walk.gf, &state.walk.headVersion, state, state.walk.cred,
		reconcileTargetOf(lc), exitLast); err != nil {
		return wf.recordTailFailure(ctx, in, state, "finalizeActivity", err)
	}
	if err := wf.commitDesignArtifacts(ctx, in, lc, ws, state); err != nil {
		if exitLast {
			// THE WALK DID COMPLETE ITS WORK; WHAT BROKE IS THE LANDING — so the row must say
			// both, and on this arm the exit has not been written yet. Writing it here is what
			// keeps the broken-tail row the SAME shape the pre-fence order left it in:
			// CompletedAt beside TailFailureDetail, which CoarsePhaseFor derives as
			// completedNotLanded. That state is what the AUTOMATIC heal keys on
			// (sweepReopenNotLanded), and it deliberately does NOT heal a Failed row — "Failed
			// is a decision about the WORK". Without this the reorder would silently turn every
			// broken landing into a terminal only a human could re-open.
			//
			// IT IS NOT AN ADMISSION FACT. completedNotLanded is not Done, so AllDepsSatisfied
			// keeps the dependents blocked exactly as before; the ordering guarantee this whole
			// fence buys is about the CLEAN path, where Done now implies landed.
			//
			// Its own error is logged and dropped, the way recordTailFailure drops its write
			// error: the caller must receive the commit's cause and not a report about
			// bookkeeping.
			if eerr := wf.recordBinaryExit(ctx, csIn, &state.walk.headVersion, state,
				state.walk.cred); eerr != nil {
				workflow.GetLogger(ctx).Error("the completion a broken landing earned could not be recorded",
					"activityId", in.ActivityID, "err", eerr.Error(),
					"consequence", "the row reads failed rather than completedNotLanded, so only an operator can re-open it")
			}
		}
		return wf.recordTailFailure(ctx, in, state, "commitDesignArtifacts", err)
	}
	if exitLast {
		if err := wf.recordBinaryExit(ctx, csIn, &state.walk.headVersion, state,
			state.walk.cred); err != nil {
			return wf.recordTailFailure(ctx, in, state, "recordBinaryExit", err)
		}
	}
	// The work is on main now, so a plan it made stale is stale on main: its unfinished owners re-fill
	// it against the form main derives.
	wf.restageStalePlansOnMain(ctx, in)
	return nil
}

// changeExitAfterTheWorkLands fences the ORDER of the merge tail's last two steps. Its
// DefaultVersion arm records the binary exit inside finalizeActivity and then commits the
// design slots — the order every history captured before wedge #6 was fixed; v1 commits
// first and exits last, which is what makes CompletedAt mean "this activity's work is on
// main" and therefore what makes it safe for ResolveDependencySatisfied to admit a dependent
// against it. Retire it with the other delivery fences after the drain.
const changeExitAfterTheWorkLands = "delivery-exit-after-the-work-lands"

// recordTailFailure records that an activity's MERGE TAIL broke, and RETURNS THE ORIGINAL
// ERROR UNCHANGED — the way failWalk returns its cause. The caller and the pump must see the
// real fault, not a summary of it: the pump's stop-the-cascade rule keys on the child's
// future, and a wrapped or replaced error would hand it a different failure than the one that
// happened.
//
// IT DOES NOT DECIDE WHICH TERMINAL THIS IS. Both reachable states go through the one verb:
// on a row whose exit was never recorded (finalizeActivity broke before it wrote one) this is
// an ordinary PipelineFailed terminal and the activity really did fail; on a row that already
// recorded a completion, the store's broken-tail arm keeps that completion and records the
// detail beside it as the third head fact. Which one applies is a question about the ROW, and
// the row is the store's.
//
// A FAILED RECORD IS LOGGED AND SWALLOWED, exactly as failWalk does it: the walk is already
// returning a failure, and replacing the operator's real cause with "the record could not be
// written" would lose the only information anybody needs.
func (wf *csWorkflows) recordTailFailure(
	ctx workflow.Context, in deliveryActivityInput, state *constructState, step string, cause error,
) error {
	detail := "the merge tail failed at " + step + ": " + cause.Error()
	if err := wf.recordExecutionOutcome(ctx, in.csIn(), state, &state.walk.headVersion, state.walk.cred,
		projectstate.ActivityOutcomeUnknown, projectstate.PipelineFailed, detail); err != nil {
		workflow.GetLogger(ctx).Error("the merge tail's failure could not be recorded",
			"activityId", in.ActivityID, "step", step, "err", err.Error())
	}
	state.stage = StageExited
	workflow.GetLogger(ctx).Error("delivery.tail.failed",
		"activityId", in.ActivityID, "step", step, "err", cause.Error(),
		"consequence", "the activity completed its work and FAILED TO LAND IT; its node reads completedNotLanded until an operator re-opens it")
	return cause
}

// mainWriteTailOutcome is what the merge tail tells the pump it reached. Completed is
// reserved for the ONE exit that earned it — no error and no give-up — and the other two
// report Unknown, which is what walkTasks' own exited arm has always reported.
//
// IT IS NOT WHAT STOPS THE CASCADE, and the distinction is worth keeping straight:
// ActivityOutcome cannot tell a clean give-up from a broken tail (both are Unknown), so the
// pump keys its stop-the-cascade rule on the child's FUTURE, not on this value. This makes
// the message honest and the log readable; applyFinish is what makes it safe.
func mainWriteTailOutcome(exited bool, err error) projectstate.ActivityOutcome {
	if err != nil || exited {
		return projectstate.ActivityOutcomeUnknown
	}
	return projectstate.ActivityOutcomeCompleted
}

// changeActivityMainWriteLease fences the child's lease request. Its DefaultVersion arm is
// the pre-4b2 sequence — no request, no wait, no release — and it exists for ONE reason:
// eight captured deliveryActivity histories replay against this body, every one of them
// reaches its tail, and a new Activity command in a recorded position is a
// non-determinism failure. A new execution records v1 and takes the lease.
const changeActivityMainWriteLease = "delivery-activity-main-write-lease"

// activityLeaseGrantWaitBudget bounds the wait for a grant. It is generous because the
// queue ahead of this child is other children's MERGE TAILS, and a merge tail can hold a
// human approval gate — but it is BOUNDED, because a pump that dies between the request
// and the grant would otherwise wedge this activity forever with nothing to signal it.
const activityLeaseGrantWaitBudget = 2 * time.Hour

// requestMainWriteLease asks the project's ONE pump for admission to write main, waits for
// the grant, and reports the epoch it was granted at.
//
// IT FAILS OPEN, DELIBERATELY, AND THE REASON IS WRITTEN DOWN RATHER THAN ASSUMED. A
// request that cannot be delivered — no pump running (RA NotFound, the normal case for an
// activity an operator started by hand), or any other delivery fault — logs and lets the
// tail proceed UNLEASED. The lease is a second mechanism over row-level serialisation, not
// a replacement for it: applyMutationOnBranchFiles' dedup, version guard and ref-CAS are
// untouched and still serialise per ROW. Failing an activity that did all of its work
// because the admission queue is unreachable would be strictly worse than the state this
// wave started from, which had no lease at all.
func (wf *csWorkflows) requestMainWriteLease(
	ctx workflow.Context, in deliveryActivityInput, state *constructState,
) (int64, bool) {
	if workflow.GetVersion(ctx, changeActivityMainWriteLease, workflow.DefaultVersion, 1) < 1 {
		return 0, false
	}
	logger := workflow.GetLogger(ctx)
	grants := workflow.GetSignalChannel(ctx, signalActivityLeaseGranted)
	b, err := json.Marshal(activityLeaseRequest{ActivityID: in.ActivityID})
	if err != nil {
		logger.Error("delivery.lease.encodeFailed", "activityId", in.ActivityID, "err", err.Error())
		return 0, false
	}
	if derr := wf.Acts.MessageBusDeliverSignal(ctx,
		messagebus.ExecutionID(pumpWorkflowID(in.ProjectID)),
		messagebus.SignalName(signalActivityLeaseRequested),
		messagebus.ExecutionPayload{Bytes: b}, nil); derr != nil {
		logger.Error("delivery.lease.unreachable",
			"activityId", in.ActivityID, "err", derr.Error(),
			"consequence", "the merge tail runs UNLEASED; the per-row CAS and the branch-file version guard still serialise per row")
		return 0, false
	}
	state.stage = StageDispatching
	// THE GRANT CHANNEL IS READ DIRECTLY HERE and is deliberately NOT an arm of
	// routeSignals. The router's addressing unit is a TASK and a lease grant names the
	// ACTIVITY; and this read happens where walkTasks has already reached inflight == 0, so
	// no sibling coroutine exists to race for the message — which is the one defect the
	// router was built to prevent.
	tctx, cancel := workflow.WithCancel(ctx)
	defer cancel()
	timeout := workflow.NewTimer(tctx, activityLeaseGrantWaitBudget)
	for {
		var grant activityLeaseGrant
		timedOut := false
		sel := workflow.NewSelector(ctx)
		// DECODED THROUGH pumpReceiveSignalBlocking, not straight into the struct. The grant
		// arrives over messageBus.deliverSignal as binary/plain bytes, and a struct target
		// makes the SDK log "Corrupted signal" and DROP it — measured, stage 4b2 Task 14. This
		// child then waited out the whole two-hour budget and ran unleased, every time.
		sel.AddReceive(grants, func(c workflow.ReceiveChannel, _ bool) {
			_ = pumpReceiveSignalBlocking(ctx, c, &grant)
		})
		sel.AddFuture(timeout, func(workflow.Future) { timedOut = true })
		sel.Select(ctx)
		switch {
		case timedOut:
			logger.Error("delivery.lease.timedOut",
				"activityId", in.ActivityID, "waited", activityLeaseGrantWaitBudget.String(),
				"consequence", "the merge tail runs UNLEASED; the per-row CAS and the branch-file version guard still serialise per row")
			return 0, false
		case grant.Epoch <= pumpLivenessProbeEpoch || grant.ActivityID != in.ActivityID:
			// A LIVENESS PROBE (pumpLivenessProbeEpoch) or a grant addressed to somebody else.
			// Both are inert here BY CONSTRUCTION: the pump bumps LeaseEpoch before it delivers
			// any real grant, so no genuine grant can ever carry the probe's epoch, and the
			// probe's only observable is its own DELIVERY answer at the pump.
			continue
		}
		logger.Info("delivery.lease.granted", "activityId", in.ActivityID, "epoch", grant.Epoch)
		return grant.Epoch, true
	}
}

// releaseMainWriteLease tells the pump this activity's merge tail is over, at whatever
// outcome it reached, so the lease is free. Best-effort by design: the pump's reconcile tick
// is the backstop, and an activity that finished must not fail because the pump it was
// reporting to has closed.
//
// THE OUTCOME IS THE CALLER'S, NOT A CONSTANT (fix round 1, F5). This used to be handed
// ActivityOutcomeCompleted at its one call site whatever had happened, including the give-up
// and error exits, and the pump believed it. It now carries mainWriteTailOutcome's answer,
// and the pump treats a finish as a lease release rather than as proof the activity is over
// whenever it still holds the child's future.
func (wf *csWorkflows) releaseMainWriteLease(
	ctx workflow.Context, in deliveryActivityInput, epoch int64, outcome projectstate.ActivityOutcome,
) {
	wf.signalActivityFinished(ctx, in, outcome, epoch)
}

// signalActivityFinished reports an activity's RECORDED terminal to the pump.
//
// IT IS NOT CALLED BY failWalk, and that is not an oversight: an activity that GIVES UP
// cleanly records a failure row and returns nil so the cascade continues past it until the
// network drains (pumpDrain), while failWalk returns the cause and FAILS the execution.
// The absence of this signal is therefore the only thing that distinguishes the two in
// head-state, and pumpReconcile is what reads that distinction.
func (wf *csWorkflows) signalActivityFinished(
	ctx workflow.Context, in deliveryActivityInput, outcome projectstate.ActivityOutcome, epoch int64,
) {
	if workflow.GetVersion(ctx, changeActivityMainWriteLease, workflow.DefaultVersion, 1) < 1 {
		return
	}
	logger := workflow.GetLogger(ctx)
	b, err := json.Marshal(activityFinishedSignal{ActivityID: in.ActivityID, Outcome: outcome})
	if err != nil {
		logger.Error("delivery.finish.encodeFailed", "activityId", in.ActivityID, "err", err.Error())
		return
	}
	if derr := wf.Acts.MessageBusDeliverSignal(ctx,
		messagebus.ExecutionID(pumpWorkflowID(in.ProjectID)),
		messagebus.SignalName(signalActivityFinished),
		messagebus.ExecutionPayload{Bytes: b}, nil); derr != nil && !isSignalTargetNotFound(derr) {
		logger.Error("delivery.finish.undelivered",
			"activityId", in.ActivityID, "epoch", epoch, "err", derr.Error(),
			"consequence", "the pump learns this terminal from its 30s reconcile instead of at once")
	}
}

// commitDesignArtifacts lands every design slot this walk produced on MAIN, and seals Phase 1
// when that was the last required kind. It is a no-op for a lifecycle that produces no slot
// model, which is every construction lifecycle.
//
// WHY IT RUNS AFTER BOTH MERGES, and not per gate. DesignSessionCommitArtifactWithProvenance
// commits on main and takes no branch, so the model has to BE on main first — and the model is
// staged on the activity branch. The retired session merged its branch and then committed, in
// that order, for exactly this reason. The child's merges are both inside finalizeWalk
// (runWalkMerge for the rail-dormant profile, finalizeActivity's mergeGated for the PR
// rail), so the earliest honest commit point is after them. A per-gate commit is not available
// at all: one activity holds FOUR kinds and one branch, so committing mission when its gate
// passes would mean four merges of one branch.
//
// THE COST IS PAID OFF (wedge #6). It used to read: the activity's binary exit is recorded by
// finalizeActivity BEFORE these commits, so a commit that fails here leaves an activity
// reading Completed with its slots still AwaitingReview. That window is what the second paid
// todomvc run fell into from the OTHER side — not a failed commit, but a successful one that
// had not happened yet when the next activity's branch was cut off main. finalizeWalk now
// calls recordBinaryExit AFTER this function, so a commit that fails here leaves NO exit at
// all: the activity is failed, which is the honest reading of "its work is not on main", and
// nothing can be admitted against it.
//
// THE RE-OPEN HEAL IS UNCHANGED and still the repair path (stage 4b1 Task 12, fix round 1,
// controller carry 4): the operator re-opens the activity (a requeue note clears its
// terminal), the pump re-selects it, and the re-run commits what is still uncommitted — see
// the no-work arm below, which had to LEARN to do that. It is still not automatic: nothing
// re-opens an activity on its own.
func (wf *csWorkflows) commitDesignArtifacts(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	ws *walkState, state *constructState,
) error {
	kinds := designSlotsOfLifecycle(lc)
	if len(kinds) == 0 {
		return nil
	}
	// A WALK THAT RAN NO TASK STILL HAS ONE JOB, and this arm used to skip it (Task 12, fix
	// round 1). Its old reasoning — "every task was seeded passed off an already-committed slot,
	// so re-committing would be a no-op write per kind on a project that is already correct" —
	// is true only while the PREMISE holds, and the post-exit commit window is exactly the state
	// where it does not: a walk whose tasks all passed and whose slot commit FAILED leaves an
	// activity Completed with an uncommitted slot. Skipping there made the re-run a no-op and the
	// broken state permanent — the one repair path an operator has (a re-open) could not repair
	// it. So the arm now ASKS, once, which of this lifecycle's slots are still uncommitted, and
	// commits those. All committed ⇒ the old skip, unchanged.
	if !walkRanAnyTask(ws) {
		pending, err := wf.uncommittedSlotsOf(ctx, in, kinds)
		switch {
		case err != nil:
			// The repair pass could not read the project. Skipping is the old behaviour and the
			// safe one (a re-open can try again); it is logged at Error because a design activity
			// that cannot read its own project state is not a normal exit.
			workflow.GetLogger(ctx).Error("delivery.design.commitRepairSkipped",
				"activityId", in.ActivityID, "err", err.Error(),
				"consequence", "a slot left AwaitingReview by a failed commit stays that way until the activity is re-opened again")
			return nil
		case len(pending) == 0:
			workflow.GetLogger(ctx).Info("delivery.design.nothingToCommit",
				"activityId", in.ActivityID, "reason", "every slot this activity produces is already committed")
			return nil
		}
		workflow.GetLogger(ctx).Info("delivery.design.commitRepair",
			"activityId", in.ActivityID, "kinds", len(pending),
			"reason", "the walk ran no task and these slots are still uncommitted — the post-exit commit window")
		kinds = pending
	}
	for _, kind := range kinds {
		v, err := wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
			return wf.Acts.DesignSessionCommitArtifactWithProvenance(ctx, projectstate.ProjectID(in.ProjectID), expected,
				kind, gateActorOperator, designDraftedBy)
		})
		if err != nil {
			return err
		}
		state.walk.headVersion = v
	}
	return wf.sealSystemDesign(ctx, in, state)
}

// uncommittedSlotsOf answers which of kinds are NOT committed on main right now, off a FRESH
// read. It is asked only on the no-work path, where the alternative was to guess — the start
// snapshot is from before the walk, and on a re-opened activity the whole question is what
// changed since.
func (wf *csWorkflows) uncommittedSlotsOf(
	ctx workflow.Context, in deliveryActivityInput, kinds []projectstate.ArtifactKind,
) ([]projectstate.ArtifactKind, error) {
	proj, err := wf.readProject(ctx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	var pending []projectstate.ArtifactKind
	for _, kind := range kinds {
		if slotForKind(proj, kind).Status != projectstate.ReviewCommitted {
			pending = append(pending, kind)
		}
	}
	return pending, nil
}

// designDraftedBy is the draftedBy provenance on a slot the generic child commits. It names
// the RAIL rather than an agent charter, exactly as railDraftedBy did on the retired session:
// the drafting identity that matters to a reader is "an agentic design job on the delivery
// child", and the agent's own charter is on the attempt.
const designDraftedBy = "delivery:agentic-design"

// designSlotsOfLifecycle is every artifact SLOT this lifecycle's tasks produce, in declaration
// order and without duplicates — so `requirements` answers mission, glossary, volatilities,
// coreUseCases and `architecture` answers system. A DISPATCH task's kind only: a review task
// resolves to the kind it JUDGES, which is already in the list, and the M0 compute row's eight
// slots are committed by completeProjectDesign at its gate rather than here.
func designSlotsOfLifecycle(lc methodassets.Lifecycle) []projectstate.ArtifactKind {
	var out []projectstate.ArtifactKind
	seen := map[projectstate.ArtifactKind]bool{}
	for _, t := range lc.Tasks {
		if t.Kind != methodassets.LifecycleTaskDispatch {
			continue
		}
		kind, ok := designSlotOfTask(lc, t)
		if !ok || seen[kind] {
			continue
		}
		seen[kind] = true
		out = append(out, kind)
	}
	return out
}

// walkRanAnyTask reports whether any task of this walk actually PRODUCED something in this
// execution — that is, whether any strategy recorded an attempt.
//
// The attempt id is the right signal and the staged ref is not: a construction task's output
// is a commit the agent pushed and it stages no model at all, so a staged-ref test would
// answer "nothing ran" for every construction walk and skip the local merge that lands its
// branch. An attempt id is what every producing strategy returns and what only a judged review
// (whose subject is another task's output) leaves empty.
//
// A walk with no attempts at all is one whose every task was seeded passed by the
// skip-if-committed guard: it opened no round, ran no job and advanced no branch.
func walkRanAnyTask(ws *walkState) bool {
	for _, p := range ws.produced {
		if p.AttemptID != "" {
			return true
		}
	}
	return false
}

// sealSystemDesign is the PHASE-1 SEAL, and it is the one piece of SystemDesignPhaseWorkflow
// that had to MOVE rather than simply go away.
//
// THE MAPPING, exactly, because the plan requires it stated and it is what makes the deletion
// safe: projectstate.Phase1RequiredKinds() is FIVE kinds — mission, glossary, volatilities,
// coreUseCases, system. The `requirements` lifecycle is FOUR phases (mission, glossary,
// volatilities, coreUseCases), each one draft task plus its review, and its four dispatch
// tasks name the first four kinds. The `architecture` lifecycle is ONE phase whose one
// dispatch task names the fifth. Four-then-one, ten tasks, five kinds, NO RESIDUE — no sixth
// kind, and no kind produced by neither activity. The parent's fixed
// `mission → glossary → volatilities → coreUseCases → system → SEAL` sequence is therefore
// the pump's eligibility over slot 10's `requirements → architecture` edge plus each child's
// own dependsOn walk, and this function is its final step.
//
// It is asked after EVERY design commit rather than of one nominated activity, because the
// condition is a property of the SLOTS and not of a lifecycle: `runPhaseAdvance` asked the
// same question ("is every required kind committed"), it is idempotent, and it costs one read
// on a path that has just written up to four times. A walk that commits the fifth kind seals;
// one that commits the second does not.
func (wf *csWorkflows) sealSystemDesign(ctx workflow.Context, in deliveryActivityInput, state *constructState) error {
	proj, err := wf.readProject(ctx, in.ProjectID)
	if err != nil {
		if isReadNotFound(err) {
			return nil
		}
		return err
	}
	if proj.Phase != projectstate.PhaseSystemDesign {
		return nil
	}
	for _, kind := range projectstate.Phase1RequiredKinds() {
		if slotForKind(proj, kind).Status != projectstate.ReviewCommitted {
			return nil
		}
	}
	v, err := wf.applyRecovering(ctx, in.ProjectID, state.walk.headVersion, func(expected projectstate.Version) (projectstate.Version, error) {
		return wf.Acts.ProjectStateAdvancePhase(ctx, projectstate.ProjectID(in.ProjectID), expected)
	})
	if err != nil {
		return err
	}
	state.walk.headVersion = v
	workflow.GetLogger(ctx).Info("delivery.systemDesign.sealed",
		"activityId", in.ActivityID, "requiredKinds", len(projectstate.Phase1RequiredKinds()))
	return nil
}

// mergeGateTaskID is the inbox key the LOCAL merge hold waits on. It is mergeGateKey used as a
// task id, because the router's addressing unit is a task and the merge is a gate with no
// lifecycle task of its own. It is seeded walkTaskPending in newWalkState so an approve that
// arrives before the hold opens is BUFFERED rather than read as too-late.
const mergeGateTaskID = mergeGateKey

// runWalkMerge is the policy-gated LOCAL merge, for the rail-dormant git profile where
// nothing else lands activity/<id> on main. It consults the SAME engine call the gates use
// (vibes → auto-merge, checkpoints/full → hold, the risk floor → always hold) and
// dispatches the merge through runMergePipeline, the construction rail's own job.
//
// TWO DELIBERATE DIFFERENCES from runLocalMergeStep, which it deliberately does not call:
//
//   - The hold reads the merge gate's INBOX, not workflow.GetSignalChannel. A fifth shared
//     channel read from the walk would re-open exactly the hole the router closes.
//   - the VARIANCE LOOP is the SAME one a dispatch gets (fix round 1), and the reason it is
//     not runLocalMergeStep's is that the retired retry re-walked the whole phase list from
//     index 0 with completedPhases skipping what had passed. Here a merge retry re-runs the
//     MERGE and nothing else, which is what that skip-guard was for.
//
// It returns exited=true when the merge's variance reached a terminal for the ACTIVITY and
// recorded it, so finalizeWalk stops without writing a binary exit over it.
func (wf *csWorkflows) runWalkMerge(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle,
	ws *walkState, state *constructState,
) (bool, error) {
	if !state.walk.gitOn || wf.railEnabled(ctx, in.ProjectID) || state.mergeCompleted {
		return false, nil
	}
	// A LIFECYCLE THAT DISPATCHES NOTHING HAS NOTHING TO MERGE (stage 4b1 Task 9). The
	// local merge lands the activity's branch on main; `projectDesign` is ONE computed
	// review task, so it opens no branch and pushes no commit, and running the merge job
	// for it would dispatch a pipeline against a branch that does not exist — the
	// activity's terminal would then hang on a merge nobody could satisfy. Read off the
	// DATA (does any task dispatch?) rather than off an activity type, so the walker's rule
	// holds here too.
	if !lifecycleDispatchesWork(lc) {
		workflow.GetLogger(ctx).Info("delivery.merge.skipped",
			"activityId", in.ActivityID, "reason", "the lifecycle dispatches no work, so there is no branch to merge")
		return false, nil
	}
	// AND A WALK THAT DISPATCHED NOTHING HAS NOTHING TO MERGE EITHER (stage 4b1 Task 10). The
	// guard above asks the LIFECYCLE; this one asks this RUN. The skip-if-committed seed marks
	// every task of an already-committed design activity passed, so the walk reaches its
	// terminal having opened no round, run no job and — decisively — pushed no commit to
	// activity/<id>. Dispatching the merge job then merges a branch that does not exist, whose
	// failure fails a walk that did nothing wrong. Read off ws.produced, which is the run's own
	// record of what it staged, rather than off a type.
	if !walkRanAnyTask(ws) {
		workflow.GetLogger(ctx).Info("delivery.merge.skipped",
			"activityId", in.ActivityID, "reason", "this run staged nothing, so no branch was advanced to merge")
		return false, nil
	}
	csIn := in.csIn()
	// THE MERGE GATE'S INBOX IS OPENED ONCE, HERE, and retired once, because TWO things read it
	// now: the policy hold below and the variance loop's escalation. holdForMergeApproval opened
	// its own until fix round 1, and a second openInbox would have replaced the channel — losing
	// whatever the router had already buffered for a gate that was seeded walkTaskPending
	// precisely so an early approve is kept.
	inbox := ws.openInbox(ctx, mergeGateTaskID)
	defer func() {
		// RETIRE the merge gate, not just its inbox (Task 8 review finding 5): leaving it pending
		// keeps the "too early, buffer it" arm live, so every later merge-gate signal queues in
		// ws.pending for a hold that will never re-open — and rides every continue-as-new.
		ws.byTask[mergeGateTaskID] = walkTaskPassed
		ws.closeInbox(workflow.GetLogger(ctx), mergeGateTaskID)
	}()
	if isDesignLifecycle(in.Activity.Type) {
		// A DESIGN ACTIVITY'S MERGE IS ITS APPROVE (approve-merge, the design rail's ratified
		// convention): every artifact on this branch already passed a review gate, so a merge
		// hold would ask the same human for the same decision a second time — and, because the
		// review engine gates a design type outside "vibes" at EVERY phase, it always held. An
		// amendment approved at coreUseCasesReview then sat at a merge gate nobody is shown, and
		// the re-committed model never reached main (dct5 scenario
		// add-a-use-case-to-an-in-flight-project).
		return wf.mergeUnderSupervision(ctx, in, ws, state, inbox)
	}
	set, err := wf.proposeReviewSet(csIn, methodassets.LifecyclePhase{ID: projectstate.MethodPhaseConstruction.String()},
		state.walk.policy, state)
	if err != nil {
		// A refusal reads as "no hold", matching the gate's conservative arm: the merge is
		// what the vibes profile does unattended today, and an engine defect must not strand
		// the branch. Logged either way.
		workflow.GetLogger(ctx).Error("review engine refused to decide the merge gate; the merge proceeds unheld",
			"activityId", in.ActivityID, "err", err.Error())
	} else if set.RequiresHuman != nil && *set.RequiresHuman {
		wf.holdForMergeApproval(ctx, in, ws, state, inbox)
	}
	return wf.mergeUnderSupervision(ctx, in, ws, state, inbox)
}

// mergeUnderSupervision runs the merge job under the SAME variance loop a dispatch gets: the
// intervention Engine decides, a retry re-runs the merge and nothing else, and an escalation
// waits on the merge gate's own inbox.
//
// The merge is addressed as the task `merge` (mergeGateTaskID) throughout, which is what the
// router already does with it — it is a gate with no lifecycle task, and giving it a task id is
// what lets an operator steer it at all.
func (wf *csWorkflows) mergeUnderSupervision(
	ctx workflow.Context, in deliveryActivityInput, ws *walkState,
	state *constructState, inbox workflow.ReceiveChannel,
) (bool, error) {
	tc := taskContext{
		In: in, State: state, Inbox: inbox,
		Drain: func() { ws.drainPending(mergeGateTaskID) },
		// A SYNTHETIC lifecycle task, and the synthesis is honest rather than convenient: the
		// merge has no node in lifecycles.json (App A's twelve tasks stop at Code Review; landing
		// the reviewed branch is this platform's own automation), and every reader below wants
		// exactly its id.
		Task: methodassets.LifecycleTask{ID: mergeGateTaskID},
	}
	var deferred []routedSignal
	for attempt := 0; ; attempt++ {
		if attempt >= maxVarianceAttempts {
			subject, err := wf.constructionGaveUp(ctx, tc, deferred,
				projectstate.ActivityOutcomeUnknown, projectstate.VarianceExhausted,
				"the local merge exceeded max attempts")
			_ = subject
			return true, err
		}
		state.attempt = attempt + 1
		state.stage = StagePipelineRunning
		obs, merr := wf.runMergePipeline(ctx, in.csIn(), state)
		if merr != nil {
			wf.reofferDeferred(ctx, tc, deferred)
			return false, merr
		}
		if obs.Phase == PipelineSucceeded {
			wf.reofferDeferred(ctx, tc, deferred)
			state.mergeCompleted = true
			return false, nil
		}
		verdict, held, verr := wf.runTaskVariance(ctx, tc, "", obs, attempt, deferred)
		deferred = held
		switch {
		case verr != nil:
			wf.reofferDeferred(ctx, tc, deferred)
			return false, verr
		case verdict == varianceRedispatch:
			continue
		default:
			_, err := wf.constructionExited(ctx, tc, deferred, "", obs, verdict)
			return true, err
		}
	}
}

// lifecycleDispatchesWork reports whether any task of this lifecycle DISPATCHES — that is,
// whether anything in it produces a commit. Every lifecycle in method-assets v0.9.0 does
// except `projectDesign`, whose one task is a server-side computation.
func lifecycleDispatchesWork(lc methodassets.Lifecycle) bool {
	return slices.ContainsFunc(lc.Tasks, producesWork)
}

// producesWork reports a task whose run produces the work a review judges: an agent's dispatch, and a
// venue job (whose run records a CheckRun on the activity branch). A review judges and produces none.
func producesWork(t methodassets.LifecycleTask) bool {
	return t.Kind == methodassets.LifecycleTaskDispatch || t.Kind == methodassets.LifecycleTaskJob
}

// holdForMergeApproval suspends until an operator approves the merge. A non-approve
// decision has no redraft meaning for a merge (there is no draft to send back), so it is
// logged and the hold keeps awaiting — the operator steers the activity itself with an
// override, exactly as the retired rail's merge gate behaves.
// It TAKES the inbox (fix round 1) rather than opening one: the variance loop's escalation reads
// the same gate, and two openInbox calls would replace the channel and drop whatever the router
// had buffered for a gate that newWalkState seeds walkTaskPending precisely so an early approve
// survives. Its retirement moved to runWalkMerge's defer for the same reason.
func (wf *csWorkflows) holdForMergeApproval(
	ctx workflow.Context, in deliveryActivityInput, ws *walkState,
	state *constructState, inbox workflow.ReceiveChannel,
) {
	state.setTaskView(mergeGateTaskID, func(v *taskViewState) { v.redraftExhausted = false })
	state.enterHumanStage(ctx, StageAwaitingApproval, mergeGateTaskID, mergeGateKey, 0)
	for {
		ws.drainPending(mergeGateTaskID)
		var msg routedSignal
		inbox.Receive(ctx, &msg)
		// Nil-checked for the same reason awaitTaskDecision is (review finding 4): a payload
		// that did not survive the snapshot's JSON round-trip would panic the workflow task
		// into infinite retry, with the merge hold looking simply unanswered.
		if msg.Kind == routedKindDecision && msg.Decision != nil && msg.Decision.Decision == ReviewApprove {
			state.leaveHumanStage(ctx, mergeGateTaskID, in.Activity.activityTypeName(), gateOutcomeApproved)
			return
		}
		workflow.GetLogger(ctx).Info("merge gate: ignoring a non-approve message; awaiting Approve",
			"activityId", in.ActivityID, "kind", msg.Kind)
	}
}

// failWalk records the activity's terminal FAILURE — so the activity is no longer stuck
// Running — and returns the error that caused it, unchanged, because the caller (and the
// pump reading the row) must see the real cause and not a summary of it.
func (wf *csWorkflows) failWalk(
	ctx workflow.Context, in deliveryActivityInput, state *constructState, taskID string, cause error,
) error {
	detail := "task " + taskID + " failed: " + cause.Error()
	if err := wf.recordExecutionOutcome(ctx, in.csIn(), state, &state.walk.headVersion, state.walk.cred,
		projectstate.ActivityOutcomeUnknown, projectstate.VarianceExhausted, detail); err != nil {
		workflow.GetLogger(ctx).Error("the walk's failure could not be recorded",
			"activityId", in.ActivityID, "taskId", taskID, "err", err.Error())
	}
	state.stage = StageExited
	workflow.GetLogger(ctx).Error("delivery.walk.failed", "activityId", in.ActivityID, "taskId", taskID)
	return cause
}

// ===========================================================================
// THE CONSTRUCTION SPINE'S SURVIVING WORKFLOW HALF — moved here from
// constructactivity.go when stage 4b1 Task 13 deleted ConstructActivityWorkflow.
//
// The file went ENTIRELY, because a handwritten file with context-taking funcs and
// no registered entry func is what TestFileLayout calls file-not-allowed. What moved
// is everything the generic child already calls: the execution-ledger block (open /
// attempt / round / verdict / outcome), the pipeline submit-observe-episode family,
// the operator-note family, the git-forward edges and the two budgets. What did NOT
// move is the flat phase walk the child replaced — runAttempt, walkPhases,
// runPhaseGate, runPipeline, sendBackGate, completePhase, receivePhaseDecision,
// openGateRound, gateWithoutHuman, awaitPhaseDecision and the variance loop
// (handleVariance / executeOverride / awaitOverrideBounded / failVarianceExhausted),
// which Task 12's runTaskVariance re-expressed per TASK — plus runLocalMergeStep,
// which runWalkMerge superseded (R8-10) and whose runMergePipeline half survives.
// ===========================================================================
// submitPipeline composes the contract PipelineSpec (default toolchain / single build step
// / workspaceRef / dispatch inputs) from the Manager's neutral pipelineSpec and calls the
// GENERATED submit invoker, mapping the opaque handle back to the neutral pipelineHandle.
func (wf *csWorkflows) submitPipeline(ctx workflow.Context, spec pipelineSpec) (pipelineHandle, error) {
	// gh-mode venue switch (B5): retarget the dispatch to the project's OWN repo +
	// aiarch-construct.yml when the per-project Repo resolves; a zero target leaves the
	// central-repo fallback (resolveTarget) intact for unresolvable projects.
	target, workflowFile, terr := wf.constructRepoTarget(ctx, spec.ProjectID)
	if terr != nil {
		return pipelineHandle{}, terr
	}
	handle, err := wf.Acts.PipelineSubmitAgenticJob(ctx, agenticjob.PipelineSpec{
		ProjectID:  agenticjob.ProjectID(spec.ProjectID),
		ActivityID: agenticjob.ConstructionActivityID(spec.ActivityID),
		Steps: []agenticjob.PipelineStep{{
			Name:      "build",
			Toolchain: agenticjob.ToolchainRef(pipelineDefaultToolchain),
			Command:   []string{"sh", "-c", "true"},
		}},
		WorkspaceRef:   agenticjob.ArtifactRef(spec.RepoURL + "@" + spec.Ref),
		DispatchInputs: dispatchInputsFor(spec),
		TargetRepo:     target,
		WorkflowFile:   workflowFile,
		// Only when a base is held (behind changeAttemptGreenTip, dispatchConstruction), so every
		// first dispatch's spec stays byte-identical to before.
		TaskBaseSHA: strPtrOrNil(spec.TaskBaseSHA),
	})
	if err != nil {
		return pipelineHandle{}, err
	}
	return pipelineHandle{Name: agenticjob.PipelineHandleString(handle)}, nil
}

// observePipeline calls the GENERATED observe invoker and maps the contract observation
// back to the Manager-neutral csPipelineObservation.
func (wf *csWorkflows) observePipeline(ctx workflow.Context, handle pipelineHandle) (csPipelineObservation, error) {
	obs, err := wf.Acts.PipelineObserveAgenticJob(ctx, agenticjob.ParsePipelineHandle(handle.Name))
	if err != nil {
		return csPipelineObservation{}, err
	}
	out := csPipelineObservation{
		Phase:               managerPipelinePhase(obs.Phase),
		Diagnostic:          obs.Diagnostic,
		RunURL:              obs.RunURL,
		ProgressFingerprint: derefString(obs.ProgressFingerprint, ""),
		Episode:             obs.Episode,
		ReachedModel:        obs.ReachedModel,
		GateFailures:        obs.GateFailures,
		Work:                copyWorkFacts(obs.Work),
	}
	if obs.Cause != nil {
		out.Cause = *obs.Cause
	}
	return out, nil
}

// copyWorkFacts is an independent copy of a run's work facts (nil for nil): the paths and the gate
// are cloned, so the observation the walk judges aliases nothing the venue's answer holds.
func copyWorkFacts(src *agenticjob.WorkFacts) *agenticjob.WorkFacts {
	if src == nil {
		return nil
	}
	out := *src
	out.NetWorkPaths = slices.Clone(src.NetWorkPaths)
	if src.Gate != nil {
		g := *src.Gate
		out.Gate = &g
	}
	return &out
}

// ---------------------------------------------------------------------------
// Episode capture (SP1 capture-seam, Task 7)
// ---------------------------------------------------------------------------
//
// EVERY terminal observation of an AGENTIC dispatch this Manager takes becomes
// EXACTLY ONE EpisodeRecord in the episode ledger — either the mined summary or an
// explicit GAP record. A missing record is never silently missing; the ledger is the
// only place the platform can later answer "what did this activity actually cost".
//
// THREE disciplines hold here, and each has a reason:
//
//   - BUSINESS FIRST, EPISODE SECOND. The append is the LAST thing a terminal poll
//     does: the in-loop business handling (the CI-rollup mirror, the phase stamp) has
//     already run, and the append's own failure is swallowed. A ledger line claiming
//     something happened when it did not is worse than a missing line.
//   - THE APPEND NEVER FAILS THE BUSINESS FLOW. appendEpisodeActivityOptions gives it
//     its own retry envelope, wholly independent of the business retries; when it is
//     still failing at the end of that envelope the error is LOGGED and dropped.
//     Construction must not fail because a bookkeeping write did.
//   - VENUE. The GitHub-Actions arm mines no episode in v1, so a nil summary there is
//     EXPECTED, not a gap — writing a gap record per GH run would fill the ledger with
//     noise that means nothing. The only venue signal a workflow can see is the run URL
//     (see csPipelineObservation.RunURL), so that is what gates it.
//
// DETERMINISM: the append is a plain ExecuteActivity — a NEW command in an EXISTING
// workflow body. In-flight executions must be DRAINED before deploying (the standing
// convention; no GetVersion guard is carried — contrast pumpnextactivity.go:44, which
// documents the pure-addition case that needs none).

// awaitLateEpisode gives a CANCELLED run's episode summary a bounded chance to arrive
// (see maxLateEpisodePolls). It returns the observation to RECORD: the later one that
// carried a summary when it arrived, else the caller's original — which becomes a gap.
// The business phase is taken from the ORIGINAL observation either way; this only ever
// upgrades the episode payload.
func (wf *csWorkflows) awaitLateEpisode(ctx workflow.Context, handle pipelineHandle, obs csPipelineObservation) csPipelineObservation {
	if obs.Phase != PipelineCancelled || obs.Episode != nil {
		return obs
	}
	for range maxLateEpisodePolls {
		if err := workflow.Sleep(ctx, lateEpisodePollInterval); err != nil {
			return obs
		}
		next, err := wf.observePipeline(ctx, handle)
		if err != nil {
			return obs
		}
		if next.Episode != nil {
			obs.Episode = next.Episode
			return obs
		}
	}
	return obs
}

// captureEpisode appends the ONE ledger record this terminal observation owes.
// agentic=false marks a dispatch that spawns no agent at all (the local merge job): such
// a run has no episode to lose, so a nil summary is recorded as NOTHING rather than as a
// gap. A REMOTE-venue run is skipped entirely for the same "nothing to lose" reason.
//
// task/attempt are the Figure A-1 attribution key the caller already has in hand — the
// task this dispatch's episode is burned on, and how many times that task has been
// dispatched for this activity (see episodeRecordFor / constructState.nextTaskAttempt,
// Task 10).
func (wf *csWorkflows) captureEpisode(ctx workflow.Context, in constructActivityInput, handle pipelineHandle, obs csPipelineObservation, agentic bool, task projectstate.MethodTask, attempt int) {
	if episodeVenueIsRemote(obs.RunURL) {
		return
	}
	if obs.Episode == nil && !agentic {
		return
	}
	// The cancel-race grace is worth waiting for ONLY on a dispatch that could have mined
	// an episode at all: a non-agentic job has nothing in flight to wait for.
	if agentic {
		obs = wf.awaitLateEpisode(ctx, handle, obs)
	}
	rec := episodeRecordFor(ctx, obs, csEpisodeIDSeed(handle, in), string(in.ActivityID), task, attempt)
	if err := wf.Acts.EpisodesAppendEpisode(ctx, episode.ProjectID(in.ProjectID), rec); err != nil {
		// Swallowed BY DESIGN — see the "never fails the business flow" discipline above.
		workflow.GetLogger(ctx).Error("episode append failed after its full retry envelope; this episode is NOT in the ledger",
			"activityId", string(in.ActivityID), "episodeId", rec.EpisodeID, "error", err.Error())
	}
}

// episodeRecordFor composes the ledger record for ONE terminal observation. With a
// summary it copies every mined field VERBATIM and stamps only what the Manager alone
// knows (Kind/TargetRef/Lineage); with no summary it composes an explicit GAP record so
// the loss is visible. Pure apart from workflow.GetInfo/Now, both replay-deterministic.
//
// TargetRef carries the ATTEMPT key (projectstate.AttemptID: "<activityId>:<task>:<n>"),
// NOT the bare activity id (Task 10). Episode CAPTURE itself stays deferred (SP1), but
// the KEY cannot wait: the (task, attempt) pair that joins this episode to the Figure A-1
// unit that burned it exists only HERE, at write time — supplied by the caller from the
// lifecycle phase and redraft/attempt count it already has in hand — and cannot be
// reconstructed once it is gone. Lineage.ActivityID is left as the bare Method activity
// id (a separate concern: joining the episode to the project network), so only TargetRef
// changes shape.
func episodeRecordFor(ctx workflow.Context, obs csPipelineObservation, idSeed, activityID string, task projectstate.MethodTask, attempt int) episode.EpisodeRecord {
	exec := workflow.GetInfo(ctx).WorkflowExecution
	lineage := &episode.EpisodeLineage{
		WorkflowID: exec.ID,
		RunID:      exec.RunID,
		// The METHOD activity this episode was burned on (there is no way to read the
		// Temporal activity id from inside a workflow, and the Method id is the one that
		// makes the lineage joinable to the project network).
		ActivityID: &activityID,
	}
	targetRef := projectstate.AttemptID(activityID, task, attempt)
	// Construction dispatches are always EpisodeKindConstruction: the phase profile
	// (requirements/detailed_design/test_plan/construction/integration) draws no
	// review-vs-rework distinction, so there is nothing here to map onto the other kinds.
	const kind = episode.EpisodeKindConstruction
	if obs.Episode == nil {
		return episodeGapRecord(kind, targetRef, lineage, "gap-"+episodeIDSafe(idSeed),
			episodeGapReason(episodeMissingSummaryReason, obs.Diagnostic), workflow.Now(ctx))
	}
	return episodeRecordFromSummary(*obs.Episode, kind, targetRef, lineage, obs.Diagnostic)
}

// openActivityBranchAndPR runs the dispatch-time half of the lifecycle: mint the
// credential, OpenBranch + OpenPullRequest on the rail, then RecordActivityBranchOpened
// (the PR-tolerant fused upsert — births the row with branch+PR and CICheck=Pending).
// It returns the populated gitForward and advances *headVersion. A nil/dormant slice
// returns a disabled gitForward and touches nothing.
func (wf *csWorkflows) openActivityBranchAndPR(
	ctx workflow.Context,
	in constructActivityInput,
	preMintedCred railCredEnvelope,
	headVersion *projectstate.Version,
) (gitForward, error) {
	repoRef, ok := wf.gitEnabled(ctx, in.ProjectID)
	if !ok {
		return gitForward{enabled: false}, nil
	}

	gf := gitForward{
		enabled:  true,
		repoRef:  repoRef,
		branch:   activityBranchName(in.ActivityID),
		crLabel:  in.Activity.CRLabel,
		isRevert: in.Activity.IsRevert,
	}

	// REUSE the credential minted ONCE at the top of the spine for the started
	// record (Task 3) — one mint per activity git lifecycle, threaded into every
	// rail + record verb. (Empty when no started cred was minted, which only happens
	// if the slice is dormant — and then gitEnabled is false above and we never get
	// here.)
	gf.cred = preMintedCred

	// Rail: cut the per-activity branch (GENERATED invoker). The openPR pair is the
	// API-heaviest moment of the whole lifecycle and the one the secondary rate limit
	// actually hit in the field, so both calls ride the bounded workflow-side retry.
	var br sourcecontrol.BranchRef
	if err := wf.railWithAuthRetry(ctx, func() error {
		b, e := wf.Acts.RailOpenBranch(ctx, repoRef, sourcecontrol.BranchName(gf.branch), gf.cred.toRail())
		br = b
		return e
	}); err != nil {
		return gitForward{}, err
	}
	gf.branchRef = sourcecontrol.BranchRefString(br)

	// Rail: open the PR (base = main; cr-NN label rides in Hints) (GENERATED invoker).
	var pr sourcecontrol.PullRequestRef
	if err := wf.railWithAuthRetry(ctx, func() error {
		p, e := wf.Acts.RailOpenPullRequest(ctx, repoRef, sourcecontrol.PullRequestSpec{
			Head:  sourcecontrol.BranchName(gf.branch),
			Base:  sourcecontrol.BranchName(mainBranch),
			Title: prTitle(in.ActivityID),
			Body:  prBody(in.Activity),
			Hints: crLabelHints(gf.crLabel),
		}, gf.cred.toRail())
		pr = p
		return e
	}); err != nil {
		return gitForward{}, err
	}
	gf.prRef = sourcecontrol.PullRequestRefString(pr)

	// Mirror: birth the per-activity git head-state row (PR-tolerant fused upsert).
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.GitStatusRecordActivityBranchOpened(ctx, projectstate.ProjectID(in.ProjectID), string(in.ActivityID),
			gf.branch, gf.branchRef, gf.prRef, gf.crLabel, gf.isRevert, gf.cred.toProjectState())
	})
	if err != nil {
		return gitForward{}, err
	}
	*headVersion = v
	return gf, nil
}

// observeCIAndRecord reads the PR's CI rollup once and mirrors it onto the head-state
// (the poll-loop verb — D-PA-GIT §5). Called between the spine's durable waits while
// the pipeline runs. Returns the observed reflection so the caller can feed it into the
// variance machinery. A dormant slice is a no-op returning Pending.
func (wf *csWorkflows) observeCIAndRecord(
	ctx workflow.Context,
	in constructActivityInput,
	gf *gitForward,
	headVersion *projectstate.Version,
) (csPullRequestStatusView, error) {
	if !gf.enabled {
		return csPullRequestStatusView{CheckRollup: projectstate.CICheckPending}, nil
	}

	st, err := wf.readPRStatus(ctx, gf)
	if err != nil {
		return csPullRequestStatusView{}, err
	}

	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.GitStatusRecordActivityCIObserved(ctx, projectstate.ProjectID(in.ProjectID), string(in.ActivityID),
			st.CheckRollup, gf.cred.toProjectState())
	})
	if err != nil {
		return csPullRequestStatusView{}, err
	}
	*headVersion = v
	return st, nil
}

// readPRStatus is the ONE read of the PR's rollup + mergeability, shared by the CI
// observer and the approve-time merge guard so the two cannot disagree about what the
// rail said. Credential-fresh and 403-bounded like every other rail verb.
func (wf *csWorkflows) readPRStatus(ctx workflow.Context, gf *gitForward) (csPullRequestStatusView, error) {
	cred, err := wf.liveCred(ctx, gf)
	if err != nil {
		return csPullRequestStatusView{}, err
	}
	var st csPullRequestStatusView
	if rerr := wf.railWithAuthRetry(ctx, func() error {
		prStatus, e := wf.Acts.RailGetPullRequestStatus(ctx, gf.repoRef, sourcecontrol.PullRequestRefFromString(gf.prRef), cred.toRail())
		if e != nil {
			return e
		}
		st = csPullRequestStatusView{
			CheckRollup:   mapCheckState(prStatus.CheckRollup),
			ApprovalCount: int(prStatus.ApprovalCount),
			Mergeable:     prStatus.Mergeable,
		}
		return nil
	}); rerr != nil {
		return csPullRequestStatusView{}, rerr
	}
	return st, nil
}

// relayArchApproval relays the architecture +1 (PostReview Approve) to the PR. Called
// once the activity's review has passed (the architect's in-app sign-off). A dormant
// slice is a no-op. The approval itself is recorded on the review ledger (the decided
// round), which is the authoritative record; the git row's ArchApproved mirror was
// deleted in dct4 because nothing read it.
//
// This is a GATE-DECISION-TIME rail call: the human it waits for may have been away for
// hours, so it re-mints an expired credential before it speaks to the rail (F-QA2-44).
func (wf *csWorkflows) relayArchApproval(
	ctx workflow.Context,
	in constructActivityInput,
	gf *gitForward,
) error {
	if !gf.enabled {
		return nil
	}

	cred, err := wf.liveCred(ctx, gf)
	if err != nil {
		return err
	}
	return wf.railWithAuthRetry(ctx, func() error {
		return wf.Acts.RailPostReview(ctx, gf.repoRef, sourcecontrol.PullRequestRefFromString(gf.prRef),
			sourcecontrol.ReviewSubmission{Verdict: sourcecontrol.ReviewApprove, Body: archApprovalBody(in.ActivityID)},
			cred.toRail())
	})
}

// mergeGated PERFORMS the gated merge (the interventionEngine gate already cleared in
// workflow code). A dormant slice is a no-op. Whether the activity is integrated is
// earned on the execution ledger (the commit and the recorded exit), so a completed
// merge records nothing further: the git row's Merged mirror was deleted in dct4.
//
// THE TWO PRECONDITIONS ARE THE GUARD, and neither survived the co-author files'
// deletion. `RailMergePullRequest` was called bare, over a PR whose CI rollup this code
// had never asked about and whose mergeability it had never checked:
//
//   - CI GREEN is the "blocks merge" trust boundary. The whole point of the required check
//     is that nothing lands over a red build; mirrorCIRollup reads the rollup but only as
//     DECORATION (it swallows its own error), so a red or still-pending PR reached the
//     merge verb and the rail refused it — surfacing as the generic MergeNotCompleted,
//     which says "not mergeable" for a PR that is simply not finished building.
//
//   - MERGEABLE (F80c) is the diverged-branch case. main advances under the activity
//     branch — a staleness ack, a question seed, another activity's own commit — and their
//     project.json (a server-owned, single-writer-per-slot document) conflicts, so
//     GitHub's mergeable_state goes dirty. A merge attempt then fails, and re-approving
//     fails IDENTICALLY, forever: the branch stays diverged, so the loop has no exit. The
//     fix is to RECONCILE the branch from main and try once more.
//
// A red rollup is NOT retried here and NOT merged: it is mirrored onto the head state (so
// the screen says what the rail said) and returned as a NAMED terminal the operator can
// act on. Re-opening the activity is the documented repair (see commitDesignArtifacts),
// and it is the right one — nothing this workflow can do makes a build go green.
func (wf *csWorkflows) mergeGated(
	ctx workflow.Context,
	in constructActivityInput,
	gf *gitForward,
	preserveKinds []projectstate.ArtifactKind,
	headVersion *projectstate.Version,
) error {
	if !gf.enabled {
		return nil
	}

	if err := wf.guardMergePreconditions(ctx, in, gf, preserveKinds, headVersion); err != nil {
		return err
	}

	cred, err := wf.liveCred(ctx, gf)
	if err != nil {
		return err
	}
	var merged bool
	if err := wf.railWithAuthRetry(ctx, func() error {
		mr, e := wf.Acts.RailMergePullRequest(ctx, gf.repoRef, sourcecontrol.PullRequestRefFromString(gf.prRef), cred.toRail())
		if e != nil {
			return e
		}
		merged = mr.Merged
		return nil
	}); err != nil {
		return err
	}
	if !merged {
		return temporal.NewNonRetryableApplicationError(
			"gated merge did not complete (PR not mergeable)", "MergeNotCompleted", nil)
	}
	return nil
}

// guardMergePreconditions is mergeGated's two refusals, and it returns nil ONLY when the
// PR may actually be merged. Split out from the merge body so each half reads as the one
// question it asks.
func (wf *csWorkflows) guardMergePreconditions(
	ctx workflow.Context,
	in constructActivityInput,
	gf *gitForward,
	preserveKinds []projectstate.ArtifactKind,
	headVersion *projectstate.Version,
) error {
	st, err := wf.readPRStatus(ctx, gf)
	if err != nil {
		return err
	}

	// Precondition 1: the required check must be green. Mirror what the rail said before
	// refusing, so the head state carries the reason rather than only the refusal.
	if st.CheckRollup != projectstate.CICheckSuccess {
		if verr := wf.mirrorObservedRollup(ctx, in, gf, st, headVersion); verr != nil {
			return verr
		}
		return temporal.NewNonRetryableApplicationError(
			"the activity PR was not merged because its required CI check is "+st.CheckRollup.String()+
				" — nothing lands over a build that is not green; re-open the activity once CI passes",
			"MergeBlockedByCI", nil)
	}

	// Precondition 2 (F80c): green but DIVERGED. Reconcile from main — which pushes a commit
	// and therefore re-triggers CI — then ask ONCE more. Exactly once: a loop here would be
	// the infinite re-approve wearing a different hat.
	if st.Mergeable {
		return nil
	}
	if rerr := wf.reconcileDivergedBranch(ctx, in, gf, preserveKinds, headVersion); rerr != nil {
		return rerr
	}
	if st, err = wf.readPRStatus(ctx, gf); err != nil {
		return err
	}
	if st.CheckRollup == projectstate.CICheckSuccess && st.Mergeable {
		return nil
	}
	if verr := wf.mirrorObservedRollup(ctx, in, gf, st, headVersion); verr != nil {
		return verr
	}
	return temporal.NewNonRetryableApplicationError(
		"the activity PR had diverged from main; the branch was reconciled and CI is re-validating — "+
			"re-open the activity once the check is green",
		"MergeBranchReconciled", nil)
}

// mirrorObservedRollup records a refused merge's OBSERVED rollup onto the per-activity git
// head state. Unlike mirrorCIRollup, which is decoration on the poll path and swallows its
// error, this write is load-bearing: it is the only place the reason a merge was refused
// becomes readable off the project state, so its failure is the caller's failure.
func (wf *csWorkflows) mirrorObservedRollup(
	ctx workflow.Context,
	in constructActivityInput,
	gf *gitForward,
	st csPullRequestStatusView,
	headVersion *projectstate.Version,
) error {
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.GitStatusRecordActivityCIObserved(ctx, projectstate.ProjectID(in.ProjectID), string(in.ActivityID),
			st.CheckRollup, gf.cred.toProjectState())
	})
	if err != nil {
		return err
	}
	*headVersion = v
	return nil
}

// reconcileTargetOf reads the PRESERVE SET off the LIFECYCLE's own slots, so a lifecycle that
// gains or loses a design task moves this answer with it. Every kind the walk drafts on the
// activity branch is preserved by the reconcile; every other slot is adopted from main. A
// construction lifecycle drafts none, and the empty set adopts main's every slot — which is
// exactly right, and now SAYS so rather than relying on a zero value (see
// reconcileDivergedBranch, where the zero value's real meaning is written down).
func reconcileTargetOf(lc methodassets.Lifecycle) []projectstate.ArtifactKind {
	return designSlotsOfLifecycle(lc)
}

// reconcileDivergedBranch overlays main's slots onto the activity branch tip so a
// MERGEABLE=false PR becomes mergeable again (F80c). It runs through
// applyRecoveringOnBranch so a stale-version Conflict re-reads the BRANCH version and
// retries within bounded attempts; seeding expectedVersion 0 is safe because an existing
// branch row trips the version guard → Conflict → the loop re-reads the real one.
//
// This is the ONLY workflow caller of designSessionAccess.reconcileBranchFromMain. The verb
// has been registered and implemented with none since the co-author files went, which is
// why F80c came back.
//
// THE WHOLE PRESERVE SET NOW CROSSES THE WIRE (stage 4b2 Task 7). Task 6 widened the store
// while the generated Activity still took one kind, so a lifecycle with two or more in-flight
// design slots took a refusal here — `reconcileWireKind`, the `!expressible` arm and the
// `delivery.merge.reconcileUnavailable` log key — because sending preserveKinds[0] of four IS
// F80c: three live drafts replaced by main's older copies, in the path whose whole job is to
// rescue the branch. All three are gone with the `kinds` param. An EMPTY set is passed
// verbatim and means "preserve nothing, adopt main entirely", which is the construction case;
// it is no longer spelled as the zero ArtifactKind, which was KindMission and had been
// quietly preserving the branch's mission slot.
func (wf *csWorkflows) reconcileDivergedBranch(
	ctx workflow.Context,
	in constructActivityInput,
	gf *gitForward,
	preserveKinds []projectstate.ArtifactKind,
	headVersion *projectstate.Version,
) error {
	if gf.branch == "" {
		return nil
	}
	if _, err := wf.applyRecoveringOnBranch(ctx, in.ProjectID, gf.branch, 0,
		func(expected projectstate.Version) (projectstate.Version, error) {
			return wf.Acts.DesignSessionReconcileBranchFromMain(ctx, projectstate.ProjectID(in.ProjectID), expected, gf.branch, preserveKinds)
		}); err != nil {
		return err
	}
	// The branch write does NOT advance main's version token, so headVersion is left alone
	// deliberately — feeding a branch-scoped version into a main-scoped CAS is the exact
	// mistake applyRecoveringOnBranch's own comment warns about.
	_ = headVersion
	return nil
}

// startedCred resolves the credential the construction started/completed records
// thread, and reports whether those records fire at all. It deliberately gates on the
// CONSTRUCTION-STATUS slice (GitStatus), NOT the full PR-rail slice — the per-activity
// Running/Done head-state is what drives the pump's eligibility cascade and is
// independent of the branch→PR→merge lifecycle:
//
//   - PR-rail wired (gitEnabled — Rail+GitStatus+Repo, the CLOUD GitHub profile): mint
//     the short-lived installation token via the rail; it is reused by the branch/PR
//     lifecycle AND the started/completed records.
//   - GitStatus wired but no PR rail (the LOCAL/dry-run profile — file:// repo, no
//     GitHub): the status records still fire so the cascade advances, threading a ZERO
//     credential. The local git store's gitAuth ignores the credential entirely
//     (GitAuth{Local:true}), so no token is needed; the PR-rail lifecycle stays dormant
//     (gitEnabled is false, so gf.enabled is false on every branch/PR/CI/merge step).
//   - GitStatus unwired (the legacy Postgres-store composition): false — the
//     started/completed records are no-ops and the pump degrades to child-workflow-id
//     idempotency.
//
// Minted/resolved ONCE at the top of the spine and reused for the completed record.
func (wf *csWorkflows) startedCred(ctx workflow.Context, projectID ProjectID) (railCredEnvelope, bool, error) {
	if wf.GitStatus == nil {
		return railCredEnvelope{}, false, nil
	}
	// CLOUD profile: a PR rail + repo resolve ⇒ mint the real installation token.
	if repoRef, ok := wf.gitEnabled(ctx, projectID); ok {
		cred, err := wf.mintCred(ctx, repoRef)
		if err != nil {
			return railCredEnvelope{}, false, err
		}
		return cred, true, nil
	}
	// LOCAL/dry-run profile: status records fire with a zero (ignored) credential.
	return railCredEnvelope{}, true, nil
}

// mintCred runs the GENERATED getInstallationToken invoker → the short-lived credential
// the Manager threads into every rail + record verb for this activity's lifecycle.
func (wf *csWorkflows) mintCred(ctx workflow.Context, repoRef sourcecontrol.RepoRef) (railCredEnvelope, error) {
	cred, err := wf.Acts.RailGetInstallationToken(ctx, repoRef)
	if err != nil {
		return railCredEnvelope{}, err
	}
	return railCredEnvelope{Bytes: cred.Bytes, ExpiresAt: cred.ExpiresAt}, nil
}

// liveCred RE-MINTS THE INSTALLATION TOKEN WHEN THE ONE IN HAND HAS RUN OUT, and it is
// the whole of F-QA2-44 expressed on the child's shape.
//
// The child mints ONE token at openActivityRow and threads it through the entire walk.
// A walk is not a burst: it parks at human gates. A GitHub App installation token lives
// about an hour; a founder who approves two hours after the gate opened is the ORDINARY
// case, not the pathological one (observed live on the retired rail: an approve 8+ hours
// after the dispatch, every merge-window verb 403ing forever). The platform's github
// ClassifyStatus renders that 403 as a NON-RETRYABLE Auth ApplicationError, so neither
// the Activity RetryPolicy nor railWithAuthRetry can heal it — the walk simply fails at
// the merge, and re-approving fails the same way. railCredEnvelope has carried ExpiresAt
// since it was written; nothing ever read it.
//
// LAZY WITH AN EXPIRY CHECK rather than a re-mint bolted onto each gate-decision site:
// the child reaches its rail verbs from several places and the question every one of them
// asks is the same one — "is this token still good?" — so it is asked ONCE, here, and a
// call site that never runs long never pays for a mint.
//
// The credential is refreshed ON gf, so the head-state record that follows each rail verb
// (which threads the same credential into the git store) gets the fresh token too.
//
// REPLAY SAFETY without a version gate. The decision reads workflow.Now(ctx) and the
// ExpiresAt of a credential that a recorded Activity result produced — BOTH from history
// — so a replay reaches the identical verdict and schedules the identical commands. What
// it cannot cover is an execution STARTED under code that had no such check: replaying
// that history with this code would mint where history recorded a rail call. Stage 4b1
// already mandates a drain before this branch deploys (docs/bugs/…-stage4b1-earmarks.md),
// and that drain is what makes the gate unnecessary here.
func (wf *csWorkflows) liveCred(ctx workflow.Context, gf *gitForward) (railCredEnvelope, error) {
	// A dormant rail threads a ZERO credential the local git store ignores entirely
	// (GitAuth{Local:true}); its zero ExpiresAt must not read as "expired".
	if !gf.enabled {
		return gf.cred, nil
	}
	if !workflow.Now(ctx).Add(railCredRenewSkew).After(gf.cred.ExpiresAt) {
		return gf.cred, nil
	}
	cred, err := wf.mintCred(ctx, gf.repoRef)
	if err != nil {
		return railCredEnvelope{}, err
	}
	gf.cred = cred
	return cred, nil
}

// railWithAuthRetry runs ANY rail call with a BOUNDED WORKFLOW-SIDE retry on a
// transient-403-as-Auth fault (QA F35 + F-QA2-49). Restored onto the generic child, where
// all seven rail call sites were left bare by the co-author files' deletion.
//
// WHY THE RETRY CANNOT LIVE IN THE ACTIVITY RETRY POLICY, which is the whole reason this
// helper exists: the platform github ClassifyStatus CONFLATES GitHub's secondary
// rate-limit 403 with a real permission denial — both become fwra.Auth, which the
// generated invokers mark NON-RETRYABLE. So the one fault an API-heavy draft job is most
// likely to hit is the one the RetryPolicy refuses to retry, and the first blip fails the
// whole walk terminally. That is a logged incident, not a hypothetical: three openPR
// attempts inside 15s, all 403, StageDraftFailed — and a manual retry 15 minutes later
// succeeded on the first try.
//
// The budget is the long one by default (60s → 120s → 240s, four attempts, ~7 min):
// secondary rate limits demand a >=60s cool-down, so the original ~30s budget expired
// ENTIRELY INSIDE the cool-down window and retried three times for nothing. It stays
// BOUNDED so a GENUINE permission denial still reaches the caller, which contains it.
// workflow.Sleep gives deterministic backoff; cancellation propagates immediately;
// transport blips (Transient) are still retried INSIDE the Activity by its own options.
//
// The old two-budget/GetVersion arrangement is deliberately NOT restored: it existed to
// keep pre-F-QA2-49 histories on the short schedule, and those histories belong to
// workflow types this branch deleted.
func (wf *csWorkflows) railWithAuthRetry(ctx workflow.Context, call func() error) error {
	backoff := railAuthRetryBaseBackoff
	for attempt := 1; ; attempt++ {
		err := call()
		if err == nil {
			return nil
		}
		if temporal.IsCanceledError(err) || !isRailAuthFault(err) {
			return err
		}
		if attempt >= railAuthRetryMaxAttempts {
			return err
		}
		workflow.GetLogger(ctx).Warn("rail 403 (auth or secondary rate limit); bounded workflow-side retry",
			"attempt", attempt, "ofAttempts", railAuthRetryMaxAttempts)
		if serr := workflow.Sleep(ctx, backoff); serr != nil {
			return serr
		}
		if backoff *= 2; backoff > railAuthRetryMaxBackoff {
			backoff = railAuthRetryMaxBackoff
		}
	}
}

// gitnaming.go holds the Manager's provider-NEUTRAL, DETERMINISTIC naming + the git
// Activity option presets for the git-forward slice (C-MCN-GIT). The names are
// Manager-derived (the branch/PR/label vocabulary the rail maps to a git ref INSIDE
// the seam); determinism is load-bearing for the rail's deterministic-name idempotency
// (a workflow retry re-opening the same branch/PR is a no-op in the rail).

// loadReviewSnapshot performs the per-execution start snapshot (B5): it reads the project
// ONCE (an Activity, recorded in history → replay-safe) and captures the committed
// ReviewPolicy BY VALUE (the gate's ONLY policy source; NEVER re-read mid-loop), seeds the
// LIVE completedPhases skip-guard (B2 resumability) from the activity's PhaseCompletion
// slice, and captures the contract keys for the gate's reviewer set.
//
// It returns the WHOLE read (stage 4b1: Task 8's R8-5 returned the activity's execution row;
// Task 10 widened that to the project it was taken off). Two readers need more than the row
// and neither may make a SECOND whole-project read — a second durable command, and a second
// chance for the two reads to disagree: seedWalkFromLedger needs the row AND the committed
// design SLOTS (a design task whose artifact is already committed on main must not be
// re-drafted), and the caller needs the ReviewPolicy. One read, three readers.
//
// Temporal versioning guard (replay safety): this readProject call was ADDED by the
// construction-review-policy-snapshot feature AFTER the workflow was first shipped.
// Workflows already in flight at deploy time have no history event for this call; replaying
// them against new code would produce a non-determinism error. GetVersion guards the new
// block so pre-feature in-flight executions (DefaultVersion) skip it entirely — reviewPolicy
// stays zero (empty → inert → no gate) and completedPhases stays initialized-empty. The gate
// takes effect only for csWorkflows started after the feature deployed (v >= 1).
func (wf *csWorkflows) loadReviewSnapshot(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
) (projectstate.ReviewPolicy, projectstate.Project, error) {
	var reviewPolicy projectstate.ReviewPolicy
	var snap projectstate.Project
	v := workflow.GetVersion(ctx, "construction-review-policy-snapshot", workflow.DefaultVersion, 1)
	if v < 1 {
		return reviewPolicy, snap, nil
	}
	snap, srErr := wf.readProject(ctx, in.ProjectID)
	if srErr != nil && !isReadNotFound(srErr) {
		return reviewPolicy, snap, srErr
	}
	reviewPolicy = snap.ReviewPolicy
	// LEDGER-AWARE SEED (architect (D), D.1.3). The pump now dispatches an
	// integration-pending row — one whose history lives in the attempt ledger alone — so
	// the seed must read the row as the view does, or the run would redo phases the
	// ledger records as passed. GetVersion (always called, same change id as the pump's
	// selection) pins an execution that seeded from the stored Phases only to that seed.
	//
	// The GetVersion call stays unconditional (a recorded history must see the same
	// marker it recorded), but its DEFAULT arm is now empty: that arm read the row's
	// stored phase-completion slice, which stage-3 task 4 stopped storing — a lifecycle
	// phase is complete iff its gate task's latest attempt passed, and the ledger is the
	// only record of that. No pre-marker history it replays carries stored completions
	// anyway (the two ledger-seed fixtures hold attempts and no phase set), so the arm
	// seeds exactly what it seeded before: nothing.
	ledgerSeed := workflow.GetVersion(ctx, changeLedgerPartialResume, workflow.DefaultVersion, 1) >= 1
	if acs, ok := snap.ActivityExecution[string(in.ActivityID)]; ok && ledgerSeed {
		seedResumeFromLedger(state, in.Activity, acs)
	}
	// OPERATOR-NOTE DELIVERY (plan B1.4). GetVersion is always called here, so a new
	// execution records the marker before its first dispatch and an execution that
	// recorded none stays wholly old: no note recorded, carried or stamped, and no
	// scaffold sync. Notes still pending on the row (a re-queue's note, or one an
	// earlier run recorded but never dispatched) ride this run's first agent dispatch.
	state.noteDelivery = workflow.GetVersion(ctx, changeOperatorNoteDelivery, workflow.DefaultVersion, 1) >= 1
	if acs, ok := snap.ActivityExecution[string(in.ActivityID)]; ok && state.noteDelivery {
		state.pendingNotes = projectstate.PendingOperatorNotes(acs)
	}
	// EXECUTION LEDGER (stage 3). GetVersion is always called here, so a new execution
	// records the marker before its first dispatch and an execution that recorded none
	// stays wholly old: no activity opened, no attempt recorded, no round opened, no
	// verdict appended. Its history has no events for those Activities and never will.
	state.executionLedger = workflow.GetVersion(ctx, changeExecutionLedger, workflow.DefaultVersion, 1) >= 1
	// A send-back's feedback is the ROUND's now, not a stored note, so a run that ended
	// between the rejection and the redraft's dispatch must recover it from there. Without
	// this the next run re-walks the rejected phase and dispatches the redraft with NO
	// steer at all — strictly worse than the NoteSendBack this replaced, which survived a
	// run boundary because it was stored. Reads only; emits no command.
	if acs, ok := snap.ActivityExecution[string(in.ActivityID)]; ok && state.executionLedger {
		seedSendBackCarry(ctx, in, state, acs)
		// And the per-activity CAS token, off the SAME read — which is the whole reason
		// arming the guard needed no new Temporal command: the child already holds the row.
		// An activity with no row yet leaves it 0 (NoActivityVersionExpectation), the
		// posture of the writer that is about to birth it.
		state.activityVersion = acs.Version
	}
	state.reviewContracts = snapshotContractKeys(snap)
	// Task 7 non-overridable floor: snapshot ONCE whether the activity's committed
	// contract touches deploy/spend/schema — never re-evaluated mid-loop, mirroring
	// reviewPolicy itself. A missing contract (nil map lookup) reads as the zero
	// ServiceContract, which never touches the floor.
	//
	// The activity names its component by the System's id ("review-engine") while
	// .serviceContracts is keyed by the component's contractKey ("reviewEngine"), so the
	// contract is found through the System (projectstate.ContractKeyOf). An execution that
	// recorded no changeFloorByContractKey marker looked the contract up under the id —
	// which found none, so its floor read untouched — and replays that read.
	floorKey := in.Activity.ComponentID
	if workflow.GetVersion(ctx, changeFloorByContractKey, workflow.DefaultVersion, 1) >= 1 {
		floorKey, _ = projectstate.ContractKeyOf(&snap, in.Activity.ComponentID)
	}
	state.floorTouched = projectstate.ContractTouchesReviewFloor(snap.ServiceContracts[floorKey])
	return reviewPolicy, snap, nil
}

// changeFloorByContractKey fences the review floor's contract lookup by the component's
// contractKey (loadReviewSnapshot) from the pre-fence lookup by its System id.
const changeFloorByContractKey = "review-floor-by-contract-key"

// finalizeActivity runs the clean-pass tail of an attempt (constructionManager.md §6.3
// steps 5a-6a): relay the architecture +1 and perform the gated merge (interventionEngine
// is the App-only-merge authority). The git-forward steps are no-ops when the slice is
// unwired.
//
// STEP 6 — "record the change reviewed" — IS GONE (dct Plan 4 Task 3, which deleted
// constructionTransitionAccess.RecordChangeReviewed). The review is the ROUND the gate
// decided on the execution ledger (DecideReviewRound); the retired verb had been reduced to
// birthing a row that OpenActivity had already born, so it wrote nothing but a version.
//
// STEPS 8/8a — THE BINARY EXIT — LEFT THIS FUNCTION (wedge #6). They are recordBinaryExit's
// now, and finalizeWalk calls it LAST, after commitDesignArtifacts; deferExit is false only
// on the pre-fence arm, which keeps the old order for a history that recorded it.
func (wf *csWorkflows) finalizeActivity(
	ctx workflow.Context,
	in constructActivityInput,
	gf *gitForward,
	headVersion *projectstate.Version,
	state *constructState,
	startedCred railCredEnvelope,
	preserveKinds []projectstate.ArtifactKind,
	deferExit bool,
) error {
	// --- Step 5a: relay the architecture +1 and record it (git-forward). ---
	if err := wf.relayArchApproval(ctx, in, gf); err != nil {
		return err
	}

	// --- Step 6a: perform the gated merge and record it (git-forward). ---
	if err := wf.mergeGated(ctx, in, gf, preserveKinds, headVersion); err != nil {
		return err
	}

	if deferExit {
		return nil
	}
	return wf.recordBinaryExit(ctx, in, headVersion, state, startedCred)
}

// recordBinaryExit is step 8 (and 8a): the activity's BINARY EXIT, and it is the LAST main
// write an activity makes.
//
// THAT POSITION IS THE WHOLE POINT, and it is the invariant wedge #6 broke. CompletedAt is
// the one fact a DEPENDENT is admitted against (projectstate.ResolveDependencySatisfied asks
// for it by name), so it may be written only once everything that lands this
// activity's work on main has landed it: the branch merge AND the N design slot commits. It
// used to be written BEFORE commitDesignArtifacts — an ordering that function's own header
// called "THE COST" — so an exit could be true while the artifacts were still AwaitingReview,
// and the next activity's branch was cut over a main that did not carry them.
//
// THE PRECEDENT IS THIS REPOSITORY'S, one level up, in completeProjectDesign: "The commit
// comes first and the advance second, deliberately: a phase advanced over slots still sitting
// in AwaitingReview would put the pump into construction against a plan nobody committed."
// This is the same rule one level down — the activity's exit instead of the phase's advance.
//
// RecordActivityOutcome is the fold of the retired exited + completed pair: both stamped the
// SAME write-once CompletedAt, which is the whole of an exit now that the coarse roll-up is
// derived, so the two calls became one.
//
// THERE IS NO PRE-LEDGER ARM ANY MORE (dct Plan 4 Task 3). The exit used to branch on the
// execution-ledger fence, the old arm writing constructionTransitionAccess.RecordActivityExited
// and gitActivityStatusAccess.RecordActivityCompleted. constructionTransitionAccess is
// deleted, and the arm only ever served an execution that recorded no ledger marker: there
// are none (no production usage — the founder's ruling the pump's fence discharge in stage
// 4b3 rests on), and no live replay fixture holds such a history.
func (wf *csWorkflows) recordBinaryExit(
	ctx workflow.Context,
	in constructActivityInput,
	headVersion *projectstate.Version,
	state *constructState,
	startedCred railCredEnvelope,
) error {
	if err := wf.recordExecutionOutcome(ctx, in, state, headVersion, startedCred,
		projectstate.ActivityOutcomeCompleted, projectstate.FailureReasonUnknown, ""); err != nil {
		return err
	}

	state.stage = StageExited
	workflow.GetLogger(ctx).Info("construction activity exited", "activityId", in.ActivityID)
	return nil
}

// enterPhaseGate enters a phase approval gate after redrafts SendBack redrafts: the gate
// has no budget left once a further SendBack could not redraft it. A phase gate's gate name
// IS the task id; the merge hold and an escalation are the two that differ.
func (s *constructState) enterPhaseGate(ctx workflow.Context, taskID string, redrafts int) {
	s.setTaskView(taskID, func(v *taskViewState) { v.redraftExhausted = redrafts+1 >= maxPhaseRedrafts })
	s.enterHumanStage(ctx, StageAwaitingApproval, taskID, taskID, 0)
}

// enterHumanStage starts one occurrence of ONE TASK's human stage: the activity's stage, the
// gate it waits at, the occurrence identity (workflow.Now), and — when wait > 0 — when it
// gives up.
//
// taskID and gate are two arguments because they are two things. For a phase approval they
// are the same string; the merge hold is keyed and gated by mergeGateKey; and an escalation
// is keyed by the TASK that escalated while it waits at takeoverGateKey — so on a fork two
// escalations would collide under a gate-name key and be invisible to each other.
func (s *constructState) enterHumanStage(ctx workflow.Context, stage ConstructionStage, taskID, gate string, wait time.Duration) {
	s.stage = stage
	since := workflow.Now(ctx)
	s.setTaskView(taskID, func(v *taskViewState) {
		v.gate, v.awaitingSince, v.awaitingUntil = gate, since, nil
		if wait > 0 {
			until := since.Add(wait)
			v.awaitingUntil = &until
		}
	})
}

// leaveHumanStage ends ONE TASK's current occurrence: it records the construction_gate_wait
// timer (tags: the gate CLASS, the outcome and the activity type — never the activity
// id or the task id, either of which would make the series unbounded) and the
// construction.gate.decided log line (the dependable surface while the prod OTLP export is
// an open earmark), then clears that task's awaiting fields AND its reviewer set.
//
// IT TAKES THE TASK because the occurrence belongs to the task and not to the activity
// (stage 4b3 Task 5). It used to read the activity's one awaitingGate/awaitingSince pair, so
// on a fork it tagged the metric with the SIBLING's gate class, recorded the sibling's wait,
// and — the defect that mattered — cleared the pair the sibling was still standing on, which
// took that branch's plainly open gate off the session view entirely.
//
// I1: the roster (and an engine refusal) describes the OCCURRENCE, not the activity, so
// it comes down with it. It used to be cleared on gate ENTRY only, which left a decided
// gate's reviewers on the session view until the next gate opened — and the Activity
// Experience's takeover card read them as live. surfaceReviewSet puts a fresh roster up
// on every entry, including a redraft's re-entry, so the pair stays balanced.
func (s *constructState) leaveHumanStage(ctx workflow.Context, taskID, activityType, outcome string) {
	live := s.taskView(taskID)
	waited := workflow.Now(ctx).Sub(live.awaitingSince)
	gateMetrics(ctx).WithTags(map[string]string{
		"gate":          humanGateClass(live.gate),
		"outcome":       outcome,
		"activity_type": activityType,
	}).Timer("construction_gate_wait").Record(waited)
	workflow.GetLogger(ctx).Info("construction.gate.decided",
		"projectId", string(s.projectID), "activityId", string(s.activityID),
		"taskId", taskID, "gate", live.gate, "outcome", outcome,
		"waitedMs", waited.Milliseconds(), "awaitingSince", live.awaitingSince)
	s.setTaskView(taskID, func(v *taskViewState) {
		v.gate, v.awaitingSince, v.awaitingUntil = "", time.Time{}, nil
		v.reviewSet, v.reviewSetError = nil, ""
	})
}

// openActivity births the activity's execution row and pins the lifecycle in force.
func (wf *csWorkflows) openActivity(ctx workflow.Context, in constructActivityInput, state *constructState, cred railCredEnvelope, headVersion *projectstate.Version) error {
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionOpenActivity(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID), in.Activity.Type, in.Activity.Variant, lifecyclePinFor(in.Activity), cred.toProjectState())
	})
	if err != nil {
		return err
	}
	*headVersion = v
	state.rowAdvanced()
	return nil
}

// recordAttempt appends or resolves ONE attempt on the append-only task ledger. One id
// names one attempt: the pending record this opens and the terminal that resolves it are
// the SAME AttemptID, which is also the key the episode ledger carries as TargetRef.
func (wf *csWorkflows) recordAttempt(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	attempt projectstate.TaskAttemptInput,
) error {
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionRecordAttemptOutcome(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID), attempt, cred.toProjectState())
	})
	if err != nil {
		return err
	}
	*headVersion = v
	state.rowAdvanced()
	return nil
}

// openWorkAttempt records the PENDING agent-work attempt a dispatch is about to burn, so
// a run that dies mid-dispatch leaves an attempt that says it started and never resolved
// rather than nothing at all. A no-op off the fence.
func (wf *csWorkflows) openWorkAttempt(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	task projectstate.MethodTask,
	attempt int,
	attemptID string,
) error {
	if !state.executionLedger || task == "" {
		return nil
	}
	return wf.recordAttempt(ctx, in, state, headVersion, cred, projectstate.TaskAttemptInput{
		AttemptID: attemptID,
		TaskID:    task,
		Attempt:   int64(attempt),
		Actor:     projectstate.ActorAgent,
		Outcome:   projectstate.OutcomePending,
	})
}

// resolveWorkAttempt resolves that attempt against the terminal observation, citing the
// episode the dispatch burned as its evidence. The episode append runs FIRST (the
// capture-seam's own ordering), so by the time this cites an episode id the ledger holds
// it; a dispatch that mined no summary cites nothing rather than a ref nobody can follow.
func (wf *csWorkflows) resolveWorkAttempt(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	task projectstate.MethodTask,
	attempt int,
	attemptID string,
	obs csPipelineObservation,
) error {
	if !state.executionLedger || task == "" {
		return nil
	}
	rec := projectstate.TaskAttemptInput{
		AttemptID: attemptID,
		TaskID:    task,
		Attempt:   int64(attempt),
		Actor:     projectstate.ActorAgent,
		Outcome:   attemptOutcomeFor(obs.Phase),
	}
	if obs.Episode != nil {
		rec.EvidenceKind, rec.EvidenceRef = projectstate.EvidenceEpisode, obs.Episode.EpisodeID
	}
	// The sentence the variance loop acts on, durably: a retried attempt leaves the ledger by no
	// other path, so a refused plan-defect report would otherwise say nothing about why.
	if rec.Outcome == projectstate.OutcomeFailed {
		rec.Detail = dispatchJobFailedDetail(jobLabelConstruction, string(task), obs)
		rec.Cause = attemptCauseOf(obs.Cause)
	}
	// A credited attempt says why it passed; the base it was measured from is kept, so a resumed walk
	// carries the same base on the task's next dispatch (seedTaskBase).
	if rec.Outcome == projectstate.OutcomePassed && obs.CreditNote != "" {
		rec.Detail = obs.CreditNote
	}
	if w := obs.Work; w != nil && w.Attested && w.BaseSHA != "" {
		base := w.BaseSHA
		rec.BaseSHA = &base
	}
	return wf.recordAttempt(ctx, in, state, headVersion, cred, rec)
}

// attemptCauseOf is the cause the attempt ledger records for the cause the venue reported: the same
// sum in the ledger's own package, carried across by its wire envelope (the two packages share no
// type). Nil for no cause, and for one that does not round-trip, which no venue produces.
func attemptCauseOf(c agenticjob.FailureCause) *projectstate.FailureCause {
	if c == nil {
		return nil
	}
	raw, err := agenticjob.MarshalFailureCause(c)
	if err != nil {
		return nil
	}
	out, err := projectstate.UnmarshalFailureCause(raw)
	if err != nil || out == nil {
		return nil
	}
	return &out
}

// appendVerdict lands one reviewer's judgement and the comments it cites in ONE commit.
// A no-op when this gate opened no round.
func (wf *csWorkflows) appendVerdict(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	gate *gateLedger,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	verdict projectstate.ReviewVerdict,
	comments []projectstate.ReviewComment,
) error {
	if gate.roundID == "" {
		return nil
	}
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionAppendReviewVerdict(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID), gate.roundID, verdict, comments, nil, cred.toProjectState())
	})
	if err != nil {
		return err
	}
	*headVersion = v
	state.rowAdvanced()
	return nil
}

// decideRound stamps the round's terminal — a separate, later fact from the verdicts on
// it, which is why it is a second verb and not a field of the first. It also records who
// the gate attempt this round settles will name as its actor.
func (wf *csWorkflows) decideRound(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	gate *gateLedger,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	outcome projectstate.ReviewRoundOutcome,
	decidedBy string,
) error {
	if gate.roundID == "" {
		return nil
	}
	gate.actor = projectstate.ActorSystem
	if decidedBy == decidedByOperator {
		gate.actor = projectstate.ActorHuman
	}
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionDecideReviewRound(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID), gate.roundID, outcome, decidedBy, cred.toProjectState())
	})
	if err != nil {
		return err
	}
	*headVersion = v
	state.rowAdvanced()
	return nil
}

// closeGateRound appends the human's verdict — with the comments that rode with it — and
// then decides the round. Two verbs, not one: other reviewers append to the same round
// before the human's, and the decision is a separate terminal fact about the round.
func (wf *csWorkflows) closeGateRound(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	gate *gateLedger,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	verdict projectstate.VerdictKind,
	outcome projectstate.ReviewRoundOutcome,
	fb *ReviewFeedback,
) error {
	if !state.executionLedger || gate.roundID == "" {
		return nil
	}
	f := feedbackText(fb)
	if err := wf.appendVerdict(ctx, in, state, gate, headVersion, cred, projectstate.ReviewVerdict{
		ReviewerRole: gateRoleHuman,
		Actor:        gateActorOperator,
		Verdict:      verdict,
		Summary:      f.text,
		AttemptID:    gate.judgedAttemptID,
	}, roundComments(f.comments)); err != nil {
		return err
	}
	return wf.decideRound(ctx, in, state, gate, headVersion, cred, outcome, decidedByOperator)
}

// passGateAttempt records the PASSED attempt at the phase's review task — App A's binary
// exit criterion, written where every reader derives phase completion from. It is the
// fact RecordPhaseCompleted used to synthesize on the workflow's behalf; the workflow
// writes it itself now, which is why that verb is no longer called behind the fence.
//
// Evidence is what the round judged, so a completion points at the thing that was
// reviewed rather than at the empty artifactRef the retired verb always passed.
func (wf *csWorkflows) passGateAttempt(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	gate *gateLedger,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
) error {
	if gate.task == "" {
		return nil
	}
	kind, ref := gateEvidence(gate.subject)
	if gate.checkRunID != "" {
		// A scenario testing gate's pass cites the run it judged (spec §1 T4): the store
		// refuses a testing pass without it, and no reader counts one.
		kind, ref = projectstate.EvidenceCheckRun, gate.checkRunID
	}
	return wf.recordAttempt(ctx, in, state, headVersion, cred, projectstate.TaskAttemptInput{
		AttemptID:    projectstate.AttemptID(string(in.ActivityID), gate.task, gate.number),
		TaskID:       gate.task,
		Attempt:      int64(gate.number),
		Actor:        gate.actor,
		Outcome:      projectstate.OutcomePassed,
		EvidenceKind: kind,
		EvidenceRef:  ref,
	})
}

// rejectGateAttempt is passGateAttempt's send-back twin: a REJECTED attempt at the review
// task, which is what leaves the phase incomplete and makes the redraft that follows
// render as Löwy's "a failing review repeats the preceding task".
func (wf *csWorkflows) rejectGateAttempt(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	gate *gateLedger,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
) error {
	if !state.executionLedger || gate.task == "" {
		return nil
	}
	kind, ref := gateEvidence(gate.subject)
	return wf.recordAttempt(ctx, in, state, headVersion, cred, projectstate.TaskAttemptInput{
		AttemptID:    projectstate.AttemptID(string(in.ActivityID), gate.task, gate.number),
		TaskID:       gate.task,
		Attempt:      int64(gate.number),
		Actor:        gate.actor,
		Outcome:      projectstate.OutcomeRejected,
		EvidenceKind: kind,
		EvidenceRef:  ref,
	})
}

// recordExecutionOutcome stamps the activity's terminal on the execution row — the fold
// of the three retired terminals (exited / failed / completed). A non-zero reason IS the
// failure arm.
func (wf *csWorkflows) recordExecutionOutcome(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	outcome projectstate.ActivityOutcome,
	reason projectstate.FailureReason,
	detail string,
) error {
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionRecordActivityOutcome(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID), outcome, reason, detail, cred.toProjectState())
	})
	if err != nil {
		return err
	}
	*headVersion = v
	state.rowAdvanced()
	return nil
}

// carrySendBackFeedback puts the send-back's feedback in front of the redraft WITHOUT
// recording it. Before stage 3 this was a NoteSendBack on the activity, and it was the
// only trace a send-back left anywhere. The round now holds the verdict, its summary and
// its comments, so a note beside it would be one fact stored twice; what the redraft
// still needs is the TEXT, and that rides the next dispatch as a workflow-local note
// nothing ever stamps delivered. Emits no command.
// THE ROUND IS THE SOURCE OF TRUTH AND THIS IS A CACHE OF IT. The note lives only in
// workflow memory, so it does not survive the run that made it — seedSendBackCarry
// rebuilds it from the durable round at the start of the next one.
//
// It is gated on noteDelivery for the same reason the recorded notes are: an execution
// without THAT marker must not add the operator_note dispatch input, because the seated
// construct workflow it dispatches into may predate the key.
func carrySendBackFeedback(ctx workflow.Context, in constructActivityInput, state *constructState, gate string, fb *ReviewFeedback) {
	f := feedbackText(fb)
	if !state.noteDelivery || strings.TrimSpace(f.text) == "" {
		return
	}
	state.noteSeq++
	note := projectstate.OperatorNote{
		NoteID:     operatorNoteID(in.ActivityID, workflow.GetInfo(ctx).WorkflowExecution.RunID, state.noteSeq),
		Kind:       projectstate.NoteSendBack,
		Gate:       gate,
		Text:       f.text,
		Comments:   noteComments(f.comments),
		RecordedAt: workflow.Now(ctx),
	}
	if state.ephemeralNotes == nil {
		state.ephemeralNotes = map[string]bool{}
	}
	state.ephemeralNotes[note.NoteID] = true
	state.pendingNotes = append(state.pendingNotes, note)
}

// changeGateFailureNote fences carryGateFailure: a new ephemeral note in an existing history.
const changeGateFailureNote = "delivery-gate-failure-note"

// gateFailureNoteText is the note that tells the next attempt its predecessor FAILED at the
// job's gate, from the structured cause alone. ok is false for every cause that is not the
// gate's (a refused edit scope, red checks). The text is cut to maxOperatorNoteBodyBytes.
func gateFailureNoteText(attemptID string, obs csPipelineObservation) (text string, ok bool) {
	var b strings.Builder
	switch c := obs.Cause.(type) {
	case *agenticjob.ToolRefusedByPolicy:
		fmt.Fprintf(&b, "Attempt %s FAILED at the job's gate (cause toolRefusedByPolicy), even if its own run_checks was green. "+
			"The job's edit scope refused these paths:\n", attemptID)
		for _, p := range c.Paths {
			b.WriteString(p + "\n")
		}
		b.WriteString("Do not re-affirm the previous plan. Your next commit must take every refused path out of the branch's net diff against main.")
	case *agenticjob.GateRed:
		fmt.Fprintf(&b, "Attempt %s FAILED at the job's gate (cause gateRed), even if its own run_checks was green. These checks are red:\n", attemptID)
		for _, id := range c.Checks {
			b.WriteString(id + "\n")
		}
		b.WriteString("Do not re-affirm the previous plan. Make these checks pass before you finish.")
	default:
		return "", false
	}
	if d := strings.TrimSpace(obs.Diagnostic); d != "" {
		b.WriteString("\nThe gate said: " + d)
	}
	text = b.String()
	if len(text) > maxOperatorNoteBodyBytes {
		cut := maxOperatorNoteBodyBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
	}
	return text, true
}

// carryGateFailure puts the failure of the attempt that just ended at the job's gate in front of
// the next one, as ONE workflow-local note (never stored, never stamped), the way
// carrySendBackFeedback does. Without it the next agent is told nothing and re-affirms its plan.
// It enqueues nothing for any other cause, and replaces a gate-failure note still waiting: only
// the last attempt is news. hasSteeringNotes does not count it.
func carryGateFailure(ctx workflow.Context, in constructActivityInput, state *constructState, gate, taskID, attemptID string, obs csPipelineObservation) {
	text, ok := gateFailureNoteText(attemptID, obs)
	if !ok || attemptID == "" || !state.noteDelivery ||
		workflow.GetVersion(ctx, changeGateFailureNote, workflow.DefaultVersion, 1) < 1 {
		return
	}
	state.pendingNotes = slices.DeleteFunc(state.pendingNotes, func(n projectstate.OperatorNote) bool {
		return state.gateFailureNotes[n.NoteID] == taskID
	})
	state.noteSeq++
	note := projectstate.OperatorNote{
		NoteID:     operatorNoteID(in.ActivityID, workflow.GetInfo(ctx).WorkflowExecution.RunID, state.noteSeq),
		Kind:       projectstate.NoteRetry,
		Gate:       gate,
		Text:       text,
		RecordedAt: workflow.Now(ctx),
	}
	if state.ephemeralNotes == nil {
		state.ephemeralNotes = map[string]bool{}
	}
	if state.gateFailureNotes == nil {
		state.gateFailureNotes = map[string]string{}
	}
	state.ephemeralNotes[note.NoteID] = true
	state.gateFailureNotes[note.NoteID] = taskID
	state.pendingNotes = append(state.pendingNotes, note)
}

// seedSendBackCarry rebuilds the carry note from the DURABLE round, for every lifecycle
// phase whose latest gate round was sent back and whose redraft never went out. It runs
// once, at the start of a run, and is what makes the send-back's feedback survive a run
// boundary now that no note is stored for it.
func seedSendBackCarry(ctx workflow.Context, in constructActivityInput, state *constructState, acs projectstate.ActivityExecution) {
	for _, lifecyclePhase := range projectstate.ProfileFor(in.Activity.Type, in.Activity.Variant).PhaseIDs() {
		r, owed := owedSendBackRound(acs, lifecyclePhase)
		if !owed {
			continue
		}
		carrySendBackFeedback(ctx, in, state, lifecyclePhase.String(), roundFeedback(r))
	}
}

// recordOperatorNote keeps one operator note on the activity and, when its kind is
// delivered at all, queues it for the next agent dispatch. A no-op on an execution
// without the operator-note-delivery marker, and for a blank note (only a signal that
// bypassed the façade's checks can carry one).
func (wf *csWorkflows) recordOperatorNote(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	headVersion *projectstate.Version,
	cred railCredEnvelope,
	kind projectstate.OperatorNoteKind,
	gate string,
	fb noteFeedback,
) error {
	if !state.noteDelivery || strings.TrimSpace(fb.text) == "" {
		return nil
	}
	state.noteSeq++
	note := projectstate.OperatorNoteInput{
		NoteID:   operatorNoteID(in.ActivityID, workflow.GetInfo(ctx).WorkflowExecution.RunID, state.noteSeq),
		Kind:     kind,
		Gate:     gate,
		Text:     fb.text,
		Comments: noteComments(fb.comments),
	}
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionRecordOperatorNote(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID), note, "", cred.toProjectState())
	})
	if err != nil {
		return err
	}
	*headVersion = v
	// A transition on the row under its per-activity CAS, so the run's copy of the row
	// version follows it (see rowAdvanced).
	state.rowAdvanced()
	recorded := projectstate.OperatorNote{
		NoteID: note.NoteID, Kind: note.Kind, Gate: note.Gate, Text: note.Text, Comments: note.Comments,
		RecordedAt: workflow.Now(ctx),
	}
	// The RA's own rule decides what is pending (a skip note never is).
	state.pendingNotes = append(state.pendingNotes,
		projectstate.PendingOperatorNotes(projectstate.ActivityExecution{OperatorNotes: []projectstate.OperatorNote{recorded}})...)
	return nil
}

// submitCarryingNotes dispatches one agent job carrying the pending notes, then — only
// once the submit has succeeded — stamps delivered to attemptID each note the block
// carried IN FULL, and drops those from the queue. A note the cap withheld, a note whose
// stamp failed (at-least-once, see the section comment) and every note of a failed
// submit stay pending for the next dispatch. A note already carried into attemptID is
// never carried into it again.
//
// It takes the COMPOSED spec (stage 4b1 Task 11) rather than composing one from (in, phase):
// its caller, the generic child's construction submit, holds a lifecycle task with its own
// command and the task spec envelope. The one field this function owns is OperatorNote,
// which is the whole of what it is for.
func (wf *csWorkflows) submitCarryingNotes(
	ctx workflow.Context,
	in constructActivityInput,
	spec pipelineSpec,
	state *constructState,
	taskID, attemptID string,
	gf *gitForward,
	headVersion *projectstate.Version,
) (pipelineHandle, error) {
	notes := pendingNotesBlock(state, taskID, attemptID)
	spec.OperatorNote = notes.block
	handle, err := wf.submitPipeline(ctx, spec)
	if err != nil {
		return pipelineHandle{}, err
	}
	wf.settleCarriedNotes(ctx, in, state, notes, attemptID, gf, headVersion)
	return handle, nil
}

// pendingNotesBlock renders the pending notes NOT already carried into attemptID as the one
// block a dispatch carries. It is the carry half shared by the construction and the design
// submit.
func pendingNotesBlock(state *constructState, taskID, attemptID string) renderedNotes {
	var carry []projectstate.OperatorNote
	for _, n := range state.pendingNotes {
		// A gate-failure note belongs to the task whose attempt failed: a sibling's dispatch on
		// a fork neither carries nor drains it.
		if owner, gated := state.gateFailureNotes[n.NoteID]; gated && owner != taskID {
			continue
		}
		if state.carriedTo[n.NoteID] != attemptID {
			carry = append(carry, n)
		}
	}
	return renderOperatorNotes(carry)
}

// settleCarriedNotes is the stamp half, shared by the construction and the design submit. It
// runs only once a submit has succeeded: it stamps delivered to attemptID each note the block
// carried IN FULL, and drops those from the queue. A note the cap withheld and a note whose
// stamp failed stay pending.
func (wf *csWorkflows) settleCarriedNotes(
	ctx workflow.Context,
	in constructActivityInput,
	state *constructState,
	notes renderedNotes,
	attemptID string,
	gf *gitForward,
	headVersion *projectstate.Version,
) {
	delivered := map[string]bool{}
	for _, n := range notes.whole {
		if state.carriedTo == nil {
			state.carriedTo = map[string]string{}
		}
		state.carriedTo[n.NoteID] = attemptID
		// A workflow-local send-back note (stage 3) has no stored note to stamp: the review
		// round is its record, and the block it rode is its delivery. It leaves the queue
		// having been carried, without a store call that would only fail NotFound.
		if state.ephemeralNotes[n.NoteID] {
			delivered[n.NoteID] = true
			continue
		}
		if wf.stampNoteDelivered(ctx, in, state, n, attemptID, gf, headVersion) {
			delivered[n.NoteID] = true
		}
	}
	var still []projectstate.OperatorNote
	for _, n := range state.pendingNotes {
		if !delivered[n.NoteID] {
			still = append(still, n)
		}
	}
	state.pendingNotes = still
	if len(still) > 0 {
		workflow.GetLogger(ctx).Info("operator notes stay pending after this dispatch",
			"activityId", string(in.ActivityID), "attemptId", attemptID, "pending", len(still), "withheldByTheCap", notes.withheld)
	}
}

// stampNoteDelivered records the note n delivered to attemptID and reports whether the
// store now says so. It never fails the run: the job is already dispatched. A stamp that
// still fails after its retry window leaves the note pending (at-least-once); a stamp the
// store refuses because the note was already delivered to another attempt means it is no
// longer pending, so that reads as delivered.
//
// THE STAMP IS A RE-RECORD OF THE NOTE carrying the attempt (activityExecutionAccess's
// RecordOperatorNote — the fold of the retired note/delivery pair, dct Plan 4 Task 3), so
// it sends the note's own content back: the store matches it by id AND content, exactly as
// it does any re-record. It rides stampActs, which keeps M4's bounded envelope on THIS call
// while the same verb's gate-time record keeps the record preset.
func (wf *csWorkflows) stampNoteDelivered(ctx workflow.Context, in constructActivityInput, state *constructState, n projectstate.OperatorNote, attemptID string, gf *gitForward, headVersion *projectstate.Version) bool {
	noteID := n.NoteID
	note := projectstate.OperatorNoteInput{NoteID: n.NoteID, Kind: n.Kind, Gate: n.Gate, Text: n.Text, Comments: n.Comments}
	acts := wf.stampActs()
	v, err := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return acts.ActivityExecutionRecordOperatorNote(ctx, projectstate.ProjectID(in.ProjectID),
			state.activityVersion, string(in.ActivityID), note, attemptID, gf.cred.toProjectState())
	})
	if err == nil {
		*headVersion = v
		// The stamp applied, so the row advanced (see rowAdvanced). The two arms below did
		// NOT apply one — a ContractMisuse refusal writes nothing — so neither advances it.
		state.rowAdvanced()
		return true
	}
	if isRAContractMisuse(err) {
		workflow.GetLogger(ctx).Warn("the store already holds this note as delivered to another attempt; it is not pending",
			"activityId", string(in.ActivityID), "noteId", noteID, "attemptId", attemptID, "error", err.Error())
		return true
	}
	workflow.GetLogger(ctx).Warn("the note rode the dispatch but its delivery stamp failed; it stays pending and the next attempt carries it again",
		"activityId", string(in.ActivityID), "noteId", noteID, "attemptId", attemptID, "error", err.Error())
	return false
}

// syncScaffoldBeforeDispatch converges the repo's seated managed scaffold (the construct
// workflow among it) onto this server's template before a GitHub-venue dispatch. The
// local venue has no seated workflow (gf is dormant), so it is a no-op there. ok=false
// means the sync failed and nothing may be dispatched; obs is the failed run to report.
func (wf *csWorkflows) syncScaffoldBeforeDispatch(ctx workflow.Context, in constructActivityInput, gf *gitForward) (csPipelineObservation, bool) {
	if !gf.enabled {
		return csPipelineObservation{}, true
	}
	cred, cerr := wf.liveCred(ctx, gf)
	if cerr != nil {
		workflow.GetLogger(ctx).Error("the installation token could not be re-minted; nothing was dispatched",
			"activityId", string(in.ActivityID), "error", cerr.Error())
		return csPipelineObservation{
			Phase:      PipelineFailed,
			Diagnostic: "the rail credential could not be minted, so nothing was dispatched: " + cerr.Error(),
		}, false
	}
	var changed bool
	err := wf.railWithAuthRetry(ctx, func() error {
		c, e := wf.Acts.RailSyncManagedScaffold(ctx, gf.repoRef, cred.toRail())
		changed = c
		return e
	})
	if err != nil {
		workflow.GetLogger(ctx).Error("managed-scaffold sync failed; nothing was dispatched",
			"activityId", string(in.ActivityID), "error", err.Error())
		return csPipelineObservation{
			Phase: PipelineFailed,
			Diagnostic: "managed-scaffold sync failed — the seated construct workflow could not be proven current, " +
				"so nothing was dispatched: " + err.Error(),
		}, false
	}
	if changed {
		workflow.GetLogger(ctx).Info("managed scaffold drifted; re-seated the construct workflow before dispatch",
			"activityId", string(in.ActivityID))
	}
	return csPipelineObservation{}, true
}

// changeRefreshFromMain versions refreshActivityBranch: it adds an activity call ahead of
// every task dispatch, which a history recorded before it does not hold.
const changeRefreshFromMain = "delivery-refresh-activity-branch-from-main"

// refreshActivityBranch merges main into activity/<id> before a task dispatches (FIX-038):
// the local stand-in for the cloud Action's refresh-from-main step, which addWorktree's
// EARMARK named as missing. It is the WORKFLOW's step, one generated agenticJobAccess call
// (the "refresh" job kind beside "merge"), because it must run BEFORE dispatchSpecHash reads
// the branch: the job refuses a spec whose hash differs from the one the dispatch carries.
//
// THE INVARIANT it holds: every task dispatches on a branch whose merge-base with main is
// main's tip — except while the activity is held on a refused refresh. Siblings that landed
// a shared seat while this branch was open are then the baseline the task works from, rather
// than something the task re-does and the merge tail later conflicts on.
//
// A failed observation comes back with RefreshRefused set and NO error: nothing was pushed,
// and the variance loop holds it for the operator. The cloud arm and the dry-run venue answer
// success at once.
func (wf *csWorkflows) refreshActivityBranch(ctx workflow.Context, in deliveryActivityInput) (csPipelineObservation, error) {
	if workflow.GetVersion(ctx, changeRefreshFromMain, workflow.DefaultVersion, 1) < 1 {
		return csPipelineObservation{Phase: PipelineSucceeded}, nil
	}
	handle, err := wf.Acts.PipelineSubmitAgenticJob(ctx, agenticjob.PipelineSpec{
		ProjectID:  agenticjob.ProjectID(string(in.ProjectID)),
		ActivityID: agenticjob.ConstructionActivityID(string(in.ActivityID)),
		Steps: []agenticjob.PipelineStep{{
			Name:      agenticjob.DispatchJobRefresh,
			Toolchain: agenticjob.ToolchainRef(pipelineDefaultToolchain),
			Command:   []string{"sh", "-c", "true"},
		}},
		DispatchInputs: map[string]string{
			agenticjob.DispatchInputJobKey: agenticjob.DispatchJobRefresh,
			"activity_id":                  string(in.ActivityID),
		},
	})
	if err != nil {
		return csPipelineObservation{}, err
	}
	h := pipelineHandle{Name: agenticjob.PipelineHandleString(handle)}
	for poll := range maxObserveTotalPolls {
		obs, oerr := wf.observePipeline(ctx, h)
		if oerr != nil {
			return csPipelineObservation{}, oerr
		}
		switch obs.Phase {
		case PipelineSucceeded:
			return obs, nil
		case PipelineFailed, PipelineCancelled:
			obs.RefreshRefused = true
			obs.Diagnostic = "the activity branch could not be refreshed from main, so nothing was dispatched: " + obs.Diagnostic
			workflow.GetLogger(ctx).Warn("delivery.activityBranch.refreshRefused",
				"activityId", in.ActivityID, "detail", obs.Diagnostic)
			return obs, nil
		case PipelinePhaseUnknown, PipelinePending, PipelineRunning:
		}
		_ = workflow.Sleep(ctx, observeInterval(poll))
	}
	return csPipelineObservation{Phase: PipelineFailed, RefreshRefused: true,
		Diagnostic: "the activity branch refresh did not reach a terminal phase within the poll budget, so nothing was dispatched"}, nil
}

// runMergePipeline dispatches the merge job through the pipeline seam and polls
// to a terminal observation (the local arm performs the merge synchronously, so
// the first observe is normally already terminal; the bounded poll mirrors
// runPipeline's discipline). The spec deliberately carries NO "command"/"phase"
// inputs — the job key routes it inside the local arm; it never spawns claude.
func (wf *csWorkflows) runMergePipeline(ctx workflow.Context, in constructActivityInput, state *constructState) (csPipelineObservation, error) {
	handle, err := wf.Acts.PipelineSubmitAgenticJob(ctx, agenticjob.PipelineSpec{
		ProjectID:  agenticjob.ProjectID(string(in.ProjectID)),
		ActivityID: agenticjob.ConstructionActivityID(string(in.ActivityID)),
		Steps: []agenticjob.PipelineStep{{
			Name:      "build",
			Toolchain: agenticjob.ToolchainRef(pipelineDefaultToolchain),
			Command:   []string{"sh", "-c", "true"},
		}},
		DispatchInputs: map[string]string{
			agenticjob.DispatchInputJobKey: agenticjob.DispatchJobMerge,
			"activity_id":                  string(in.ActivityID),
		},
	})
	if err != nil {
		return csPipelineObservation{}, err
	}
	h := pipelineHandle{Name: agenticjob.PipelineHandleString(handle)}
	for poll := range maxObserveTotalPolls {
		obs, oerr := wf.observePipeline(ctx, h)
		if oerr != nil {
			return csPipelineObservation{}, oerr
		}
		ph := obs.Phase
		state.pipelinePhase = &ph
		if obs.Phase == PipelineSucceeded || obs.Phase == PipelineFailed || obs.Phase == PipelineCancelled {
			// agentic=false: the merge job merges a branch, it never spawns an agent, so a
			// missing summary here is not a loss and must not be recorded as a gap. The
			// capture stays wired so a merge job that ever DOES mine one is not dropped.
			// NOTE the late-episode grace is deliberately NOT taken here — it lives inside
			// captureEpisode, gated on agentic, so a cancelled merge never spends 20s
			// waiting for a summary a merge can by construction never produce.
			//
			// Task attribution (Task 10): the merge job has no Figure A-1 task of its own —
			// App A's twelve tasks stop at Code Review, and landing the reviewed branch on
			// main is this platform's own automation, not a Method task. TaskConstruction is
			// the best-available attribution (merge only runs after Construction's gate has
			// passed, as the mechanical tail of landing that task's work), sharing its
			// attempt counter rather than inventing a task that Figure A-1 does not have.
			mergeTask := projectstate.TaskConstruction
			wf.captureEpisode(ctx, in, h, obs, false, mergeTask, state.nextTaskAttempt(mergeTask))
			return obs, nil
		}
		_ = workflow.Sleep(ctx, observeInterval(poll))
	}
	return csPipelineObservation{Phase: PipelineFailed, Diagnostic: "merge pipeline did not reach a terminal phase within the poll budget"}, nil
}

// Shared workflow-context helper (used by 2 csWorkflows); lives in its first caller's file per the file-layout standard.
// readVersionE runs the cheap ReadProjectVersion GENERATED invoker (B8: migrated off the
// custom ReadProjectVersionActivity) and returns ONLY the head-state optimistic-
// concurrency token, surfacing errors (including the brand-new project's fwra.NotFound)
// to the caller. Replaces the wasteful whole-aggregate read that shipped the entire
// encoded Project across the Temporal Activity boundary for a uint64 (architect's
// fast-follow). The invoker's Opts hook applies csReadProjectActivityOptions (identical
// preset, keyed "projectStateAccess.readProjectVersion" — workermanifest.go).
func (wf *csWorkflows) readVersionE(ctx workflow.Context, projectID ProjectID) (projectstate.Version, error) {
	return wf.Acts.ProjectStateReadProjectVersion(ctx, projectstate.ProjectID(projectID))
}

// Shared workflow-context helper (used by 2 csWorkflows); lives in its first caller's file per the file-layout standard.
// readVersion reads the current head Version (0 for a brand-new project or on any
// read error — the read-your-writes seed treats absence as version 0).
func (wf *csWorkflows) readVersion(ctx workflow.Context, projectID ProjectID) projectstate.Version {
	v, err := wf.readVersionE(ctx, projectID)
	if err != nil {
		return 0
	}
	return v
}

// Shared workflow-context helper (used by 2 csWorkflows); lives in its first caller's file per the file-layout standard.
// applyRecovering executes one head-state mutation Activity with a workflow-level
// Conflict re-read→re-apply loop (§6.5; identical discipline to systemdesign).
func (wf *csWorkflows) applyRecovering(
	ctx workflow.Context,
	projectID ProjectID,
	seed projectstate.Version,
	apply func(expected projectstate.Version) (projectstate.Version, error),
) (projectstate.Version, error) {
	expected := seed
	for attempt := 0; ; attempt++ {
		sent := heldRowVersion(ctx)
		v, err := apply(expected)
		if err == nil {
			return v, nil
		}
		if !isConflict(err) {
			return 0, err
		}
		if attempt+1 >= maxMutateConflictAttempts {
			return 0, temporal.NewNonRetryableApplicationError(
				"head-state conflict did not converge within bounded attempts",
				"MutateConflictExhausted", err)
		}
		next, rerr := wf.readVersionE(ctx, projectID)
		if rerr != nil {
			if isReadNotFound(rerr) {
				expected = 0
				continue
			}
			return 0, rerr
		}
		// THE ROW RE-READ (stage 4b1, ruling R-A). The project version alone cannot tell an
		// external row writer apart from a store that is REFUSING this transition; the row
		// version can, and re-reading it also re-seeds the CAS this run holds by hand
		// (rowAdvanced). Fenced, guarded for the callers that hold no row, and terminal only
		// when NEITHER version moved — see terminalAfterRowReread.
		terminal, terr := terminalAfterRowReread(ctx, wf.Acts, projectID, next != expected, sent)
		if terr != nil {
			return 0, terr
		}
		if terminal {
			return 0, temporal.NewNonRetryableApplicationError(terminalConflictMessage, terminalConflictErrType, err)
		}
		expected = next
		workflow.GetLogger(ctx).Info("head-state conflict; re-read version and retrying",
			"attempt", attempt+1, "nextExpectedVersion", expected)
	}
}

// applyRowRecovering is applyRecovering for the ROW verbs (FIX-006): the eight
// activityExecutionAccess mutators and the two gitActivityStatusAccess upserts, which assert
// no project version. ITS TERMINAL RULE IS SELECTED BY THE VERB, NEVER BY WHETHER A ROW IS
// BOUND: a child binds its row for the whole walk (bindRowAccessors) and sends its
// CONDITIONAL writes — the slot commit, the phase advance, the SDP outcome — through
// applyRecovering on the same context, and those still lose project-version CASes while
// their row stands still. "Terminal on the row alone" applied to them would turn every such
// loss into a non-retryable false terminal, so they keep applyRecovering's two-version rule
// and only the callers of this function get the row-only one.
//
// The row-only rule is sound here, and only here, because the store classifies a row
// verb's failures for it: CAS exhaustion inside the RA is a retryable Transient (the
// Activity RetryPolicy's, never this loop's), so a Conflict reaching this loop is always
// the ROW's refusal — stale when the row moved past what the call sent (re-seed and
// retry), terminal when it did not (an exited row, a decided round). Under a busy sibling
// set the project version always moves, which is why the two-version rule would retry a
// genuine refusal to MutateConflictExhausted here instead of failing it terminally.
//
// The pump binds no row, so terminalAfterRowReread answers non-terminal for it, as before.
func (wf *csWorkflows) applyRowRecovering(
	ctx workflow.Context,
	projectID ProjectID,
	apply func() (projectstate.Version, error),
) (projectstate.Version, error) {
	for attempt := 0; ; attempt++ {
		sent := heldRowVersion(ctx)
		v, err := apply()
		if err == nil {
			return v, nil
		}
		if !isConflict(err) {
			return 0, err
		}
		if attempt+1 >= maxMutateConflictAttempts {
			return 0, temporal.NewNonRetryableApplicationError(
				"head-state conflict did not converge within bounded attempts",
				"MutateConflictExhausted", err)
		}
		projectMoved := false
		if workflow.GetVersion(ctx, changeRowTerminalIgnoresProject, workflow.DefaultVersion, 1) < 1 {
			// A history recorded before the fence keeps its recorded project-version read. The
			// expectation the old arm compared it against is no longer carried, so the arm
			// answers the conservative way — "the project moved", never a terminal — which
			// cannot invent a false terminal. (Deploy drains in-flight executions anyway: the
			// row verbs' Activity argument lists changed, which no fence covers.)
			if _, rerr := wf.readVersionE(ctx, projectID); rerr != nil && !isReadNotFound(rerr) {
				return 0, rerr
			}
			projectMoved = true
		}
		terminal, terr := terminalAfterRowReread(ctx, wf.Acts, projectID, projectMoved, sent)
		if terr != nil {
			return 0, terr
		}
		if terminal {
			return 0, temporal.NewNonRetryableApplicationError(terminalConflictMessage, terminalConflictErrType, err)
		}
		workflow.GetLogger(ctx).Info("row conflict; re-read the row and retrying", "attempt", attempt+1)
	}
}

// ===========================================================================
// THE TESTING GATE (deterministic component testing design, §6.5).
//
// The `testing` review of a lifecycle that binds a test plan judges the venue's own
// evidence, not an agent's claim: the scenario verdicts of the integration task's CheckRun
// the venue recorded (agent task spec, `record-check-run`). Before runGate lets that round pass — by
// a policy that asks for no human as much as by a human's approve — the run must be:
//
//  1. RECORDED for the activity at the integration attempt this round judges;
//  2. COMPLETE — its scenario set equals ForComponent(c): nothing missing, nothing unknown;
//  3. GREEN — every status `pass` (a skip is not a pass, §3.1);
//  4. READABLE — its artifact indexes and has not expired, and every video/trace a result
//     names is a file the artifact still holds.
//
// Anything else HOLDS the gate for a human with ONE system comment naming what is wrong,
// anchored at the run it judged, so reviewers never see a task that cannot render. The
// hold is a human gate like the agent critic's (criticHoldsTheGate): a resolve does not
// release it, a send-back re-runs integration (and with it the venue's record step), and
// an approve over the resolved comment is the operator's recorded override.
//
// THE RUN IS READ OFF THE ACTIVITY BRANCH, because that is where the venue publishes it.
// record-check-run writes the CheckRun into the job's checkout and the job commits and pushes
// it onto activity/<id> (aiarch-construct.yml stamps that from the
// activity id; the local executor's constructDispatchPlan stamps the same). That branch
// reaches main only when finalizeWalk merges it — after every task, this gate included —
// so a gate reading main could never see a run before the round had already passed, and
// would hold every service and frontend activity with "no check run is recorded". The read
// is readProjectOnBranch on activity/<id> — named from the activity id exactly as the venue
// names it, not resolved through designVenue (readActivityBranchProject says why) — and falls
// back to main only when the branch answers NotFound (a branch that is gone, or a boot
// where nothing cut one), which cannot pass a run the judged dispatch did not produce
// because the attempt id is this walk's own. The run crosses the Temporal boundary in
// ProjectEnvelope.TestingState.
//
// THE REVISION A RUN IS "AT" IS THE WALK'S OWN: the integration ATTEMPT ID the round judges
// (judgedSubject(ws, t).AttemptID, "<activity>:integration:<n>"). The walk holds no commit
// SHA of the activity branch — no RA op returns one, and the construction arm stages no
// ref — while it does hold the attempt it opened PENDING before the dispatch, which the
// venue's checkout therefore already carries on the activity's row. A run stamped with an
// EARLIER attempt is a run the judged dispatch did not produce, whatever its commit, which
// is exactly the staleness Review Focus 1 names.
//
// Both former earmarks here are settled by the agent task spec: the venue stamps the
// dispatch's attempt id as the CheckRun's revision (pipelineSpec.Revision → AIARCH_REVISION,
// ruling R15), and the construct template records the run with record-check-run and commits
// and pushes it onto the activity branch whether its checks are red or green.
//
// THE EVALUATION IS WORKFLOW-SIDE OVER THE GENERATED INVOKERS — two reads
// (designSessionAccess.readProjectOnBranch, artifactAccess.getTestRunIndex) and a pure
// join — and not a Manager activity, because this package registers no handwritten
// Temporal activity (arch_activitynames_test.go: every activity is one generated RA op)
// and the join itself (joinTestRun, the projection) is deterministic.
//
// IT RUNS ON BOTH ARMS OF runGate — the ordinary roster and the engine-refused one — because
// spec §6.5 says the round "cannot passRound unless" the evidence holds up, whoever decides
// it. An empty-roster round parked for a human is still a round a human can approve.
//
// NO VACUOUS PASS: a component with no projected scenarios holds the gate (testingGateHold), a
// generated machine client like any other.
//
// IT LIVES IN THIS FILE, not in a testinggate.go of its own, because the file-layout gate
// (framework-go/arch, TestFileLayout at zero waivers) admits exactly one handwritten file
// per workflow entry func plus the impl file — a helpers-only file is `file-not-allowed`.
// The gate is a step of DeliveryActivityWorkflow's walk, so it is this workflow's file.
// ===========================================================================

// artifactKindSTP is the lifecycle artifactKind of the bound test plan task (`stp`): the
// row whose presence says this lifecycle's `testing` review judges a scenario run.
const artifactKindSTP = "STP"

// changeTestingPassCitesRun fences the two command-visible halves of T4 (spec §1) in the
// walk: the ledger seed no longer seeds an uncited testing pass passed, and a human approve
// at a scenario testing gate re-judges the run and is refused while the gate holds. A
// history recorded before either keeps its old commands.
const changeTestingPassCitesRun = "testing-pass-cites-run"

// scenarioTestingGate reads the DATA and nothing else: the `testing` review of a lifecycle
// that carries a test-plan task. Those are the service and frontend lifecycles — the ones
// whose testing exit criterion is "a test run at the current revision covers every
// scenario" — and not the harness, perf, deployment or documentation lifecycles, which
// name a `testing` review too but bind no scenarios for a venue to run. Reading the
// lifecycle keeps the walker ignorant of activity types, exactly as isM0Gate does.
func scenarioTestingGate(lc methodassets.Lifecycle, t methodassets.LifecycleTask) bool {
	if t.Kind != methodassets.LifecycleTaskReview || t.ID != string(projectstate.TaskTesting) {
		return false
	}
	return lifecycleBindsTestPlan(lc)
}

// lifecycleBindsTestPlan reports whether a lifecycle carries a test-plan task — whether its
// `testing` review judges a scenario run, and so passes only on a cited, qualifying CheckRun
// (spec §1 T4; projectstate.QualifiedAttempts).
func lifecycleBindsTestPlan(lc methodassets.Lifecycle) bool {
	return slices.ContainsFunc(lc.Tasks, func(row methodassets.LifecycleTask) bool {
		return row.ArtifactKind == artifactKindSTP
	})
}

// testingPassCitesRun reports whether the ledger holds a `testing` pass that cites the
// CheckRun its gate judged — the only pass T4 lets the testing task read passed on.
func testingPassCitesRun(attempts []projectstate.TaskAttempt) bool {
	return slices.ContainsFunc(attempts, func(a projectstate.TaskAttempt) bool {
		return a.Task == projectstate.TaskTesting && a.Outcome == projectstate.OutcomePassed &&
			a.Evidence.Kind == projectstate.EvidenceCheckRun && a.Evidence.Ref != ""
	})
}

// testingGateEvidence is what the gate reads for ONE contract the activity's component
// owns: how many scenarios are projected onto it, the integration CheckRun's verdicts for
// that contract joined with that projection and the run's artifact index (Run), the files
// that artifact holds, and — when the index could not be read at all — the read's own
// failure. Run is nil when the activity has no integration CheckRun recorded.
type testingGateEvidence struct {
	Contract  string
	Projected int
	Run       *DeliveryTestRunView
	Files     []string
	IndexErr  error
	// Unresolved: the committed System does not resolve the activity's component to a
	// contract key, so Contract is the component's id and there is no contract to judge.
	Unresolved bool
}

// testingGateHold returns "" when the contract's evidence lets the gate pass, else the hold
// reason (the text of the system ReviewComment the round carries). currentRevision is the
// integration attempt the round judges; an empty one is itself a hold, because a run cannot be
// matched against a revision the walk does not know.
//
// NOTHING PROJECTED IS A HOLD, NEVER A VACUOUS PASS (dct5 round-2 ruling). CONTRACT-OP-REACHED makes
// every operation of every contract the input of some scenario, so a contract whose lifecycle
// binds a test plan and projects zero scenarios is a model defect, never "nothing to test" —
// and a gate that passed it would be passing a component nobody exercised.
func testingGateHold(ev testingGateEvidence, currentRevision string) string {
	if ev.Unresolved {
		return fmt.Sprintf("the committed System gives component %q no contractKey, so it owns no contract whose test runs this gate could judge", ev.Contract)
	}
	if ev.Projected == 0 {
		return fmt.Sprintf("no scenario is projected onto %s: a component whose lifecycle binds a test plan and projects none is a model defect (every operation is the input of a use case, CONTRACT-OP-REACHED), not nothing to test",
			ev.Contract)
	}
	if ev.Run == nil {
		return fmt.Sprintf("no integration check run is recorded on this activity, so nothing ran the scenarios of %s; the venue's integration job records one with record-check-run", ev.Contract)
	}
	run := ev.Run.Run
	if currentRevision == "" {
		return fmt.Sprintf("check run %s cannot be matched: the walk holds no integration attempt for this round to judge", run.Id)
	}
	if run.Revision != currentRevision {
		return fmt.Sprintf("check run %s was recorded at revision %q, not at the integration attempt this round judges (%q); re-run the scenarios",
			run.Id, run.Revision, currentRevision)
	}
	if ev.IndexErr != nil {
		return fmt.Sprintf("the artifact %q of check run %s could not be indexed: %s", ev.Run.Artifact, run.Id, ev.IndexErr.Error())
	}
	if ev.Run.Expired {
		return fmt.Sprintf("the artifact %q of check run %s has expired; re-run the scenarios", ev.Run.Artifact, run.Id)
	}
	if len(ev.Run.Missing) > 0 {
		return fmt.Sprintf("check run %s never ran projected scenario(s) of %s: %s", run.Id, ev.Contract, strings.Join(ev.Run.Missing, ", "))
	}
	if len(ev.Run.Unknown) > 0 {
		return fmt.Sprintf("check run %s reports result(s) for no projected scenario of %s: %s", run.Id, ev.Contract, strings.Join(ev.Run.Unknown, ", "))
	}
	if reason := testingGateStatuses(run.Id, ev.Run.Scenarios); reason != "" {
		return reason
	}
	if lost := testingGateLostFiles(ev.Run.Scenarios, ev.Files); len(lost) > 0 {
		return fmt.Sprintf("check run %s names video/trace file(s) its artifact does not hold: %s", run.Id, strings.Join(lost, ", "))
	}
	return ""
}

// testingGateStatuses is rule 3: every status `pass`. Failures, timeouts and skips are
// named separately — "skipped: <ids>" is the sentence spec §3.1 gives a skip — and anything
// outside the four statuses record-check-run admits is reported as what it is.
func testingGateStatuses(runID string, scenarios []TestRunScenarioView) string {
	var failed, timedOut, skipped, other []string
	for _, sc := range scenarios {
		switch sc.Status {
		case scenarioStatusPass:
		case scenarioStatusFail:
			failed = append(failed, sc.Id)
		case scenarioStatusTimeout:
			timedOut = append(timedOut, sc.Id)
		case scenarioStatusSkip:
			skipped = append(skipped, sc.Id)
		default:
			other = append(other, sc.Id+"="+sc.Status)
		}
	}
	var parts []string
	if len(failed) > 0 {
		parts = append(parts, "failed: "+strings.Join(failed, ", "))
	}
	if len(timedOut) > 0 {
		parts = append(parts, "timed out: "+strings.Join(timedOut, ", "))
	}
	if len(skipped) > 0 {
		parts = append(parts, "skipped: "+strings.Join(skipped, ", "))
	}
	if len(other) > 0 {
		parts = append(parts, "unrecognised status: "+strings.Join(other, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("check run %s did not pass — %s", runID, strings.Join(parts, "; "))
}

// testingGateLostFiles is rule 4's second half: every video/trace a result names must be
// a file the artifact holds. A server component names none, so the rule is vacuous there;
// a client component's run that names a video the artifact lost cannot render.
func testingGateLostFiles(scenarios []TestRunScenarioView, files []string) []string {
	var lost []string
	for _, sc := range scenarios {
		for _, ref := range []string{sc.VideoRef, sc.TraceRef} {
			if ref != "" && !slices.Contains(files, ref) {
				lost = append(lost, ref)
			}
		}
	}
	return lost
}

const (
	scenarioStatusPass    = "pass"
	scenarioStatusFail    = "fail"
	scenarioStatusSkip    = "skip"
	scenarioStatusTimeout = "timeout"
)

// artifactKindAcceptanceRun is the lifecycle artifactKind of the acceptance milestone's job (`integration`):
// the row whose presence says this lifecycle's `testing` review judges an acceptance run.
const artifactKindAcceptanceRun = "AcceptanceRun"

// acceptanceGate reads the DATA and nothing else: the `testing` review of a lifecycle whose work
// is an acceptance run, the M-ACCEPT milestone's. It is the scenario testing gate's twin over the
// pseudo-contract `acceptance`, so the walker stays ignorant of activity types exactly as
// scenarioTestingGate keeps it.
func acceptanceGate(lc methodassets.Lifecycle, t methodassets.LifecycleTask) bool {
	if t.Kind != methodassets.LifecycleTaskReview || t.ID != string(projectstate.TaskTesting) {
		return false
	}
	return lifecycleRunsAcceptance(lc)
}

// lifecycleRunsAcceptance reports whether a lifecycle carries the acceptance run task.
func lifecycleRunsAcceptance(lc methodassets.Lifecycle) bool {
	return slices.ContainsFunc(lc.Tasks, func(row methodassets.LifecycleTask) bool {
		return row.ArtifactKind == artifactKindAcceptanceRun
	})
}

// acceptanceGateHeld evaluates the acceptance gate for a round that is open and reports whether it
// HELD, in which case the system verdict and its blocking comment are on the round
// (holdAcceptanceGate). The run it judges is the one recorded at the revision this round judges, the
// composed attempt: a run of an earlier composition is a hold (testingGateHold's revision rule), and
// no residual variant projected is a hold, never a vacuous pass. A task that is not the acceptance
// gate never holds.
func (wf *csWorkflows) acceptanceGateHeld(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, t methodassets.LifecycleTask,
	ws *walkState, state *constructState, gate *gateLedger,
) (bool, error) {
	if !acceptanceGate(lc, t) {
		return false, nil
	}
	revision := judgedSubject(ws, t).AttemptID
	proj, err := wf.readActivityBranchProject(ctx, in)
	if err != nil {
		return false, fmt.Errorf("acceptance gate: reading the activity branch: %w", err)
	}
	residual, err := wf.AcceptanceScenarios(&proj)
	if err != nil {
		return false, fmt.Errorf("acceptance gate: projecting the acceptance scenarios: %w", err)
	}
	ev := testingGateEvidence{Contract: projectstate.AcceptanceContract, Projected: len(residual)}
	run, found := selectCheckRun(&proj, string(in.ActivityID), integrationTaskID, "", []string{revision}, false)
	if found {
		idx, ierr := wf.Acts.ArtifactGetTestRunIndex(ctx, testRunRef(run))
		if ierr != nil {
			idx = artifact.TestRunIndex{} // evidence, as in readTestingGateEvidence: the gate holds naming it
		}
		view := joinTestRun(run, projectstate.AcceptanceContract, residual, idx)
		ev.Run, ev.Files, ev.IndexErr = &view, idx.Files, ierr
	}
	reason := testingGateHold(ev, revision)
	if reason == "" {
		gate.checkRunID = ev.Run.Run.Id
		return false, nil
	}
	gate.checkRunID = ""
	return true, wf.holdAcceptanceGate(ctx, in, t, state, gate, ev, reason, &proj)
}

// holdAcceptanceGate lands the hold on the round as holdTestingGate does (ONE send-back verdict, ONE
// blocking comment anchored at the run) with one addition: for every variant that did not pass (a
// variant the run never named included) the comment carries the route back, the components on the
// variant's path and the client activity to re-open (projectstate.AcceptanceRouteLine). Nothing
// reopens by itself: the gate is a human's, as the testing gate is.
func (wf *csWorkflows) holdAcceptanceGate(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask,
	state *constructState, gate *gateLedger, ev testingGateEvidence, reason string, proj *projectstate.Project,
) error {
	anchor := "$.testingState.checkRuns"
	anchorText := "no run recorded"
	if ev.Run != nil {
		anchor = fmt.Sprintf("$.testingState.checkRuns[id=%s]", ev.Run.Run.Id)
		anchorText = "check run " + ev.Run.Run.Id
	}
	text := reason
	if routes := acceptanceRouteLines(proj, ev); len(routes) > 0 {
		text += "\n\n" + strings.Join(routes, "\n")
	}
	workflow.GetLogger(ctx).Warn("delivery.gate.acceptanceHeld", "activityId", in.ActivityID, "taskId", t.ID,
		"roundId", gate.roundID, "reason", reason)
	return wf.appendVerdict(ctx, in.csIn(), state, gate, &state.walk.headVersion, state.walk.cred,
		projectstate.ReviewVerdict{
			ReviewerRole: gateActorSystem,
			Actor:        gateActorSystem,
			Verdict:      projectstate.VerdictSendBack,
			Summary:      reason,
			AttemptID:    gate.judgedAttemptID,
		},
		[]projectstate.ReviewComment{{
			Anchor:     anchor,
			AnchorText: anchorText,
			Text:       text,
			AuthorRole: gateActorSystem,
			Type:       projectstate.ReviewCommentTypeChangeRequest,
			Addressee:  projectstate.ReviewAddresseeArchitect,
		}})
}

// acceptanceRouteLines is the route line of every variant the run did not pass, sorted: a result that
// is not `pass`, and a residual variant the run never named (it renders `missing`). A variant whose
// route does not resolve is named without one rather than dropped.
func acceptanceRouteLines(proj *projectstate.Project, ev testingGateEvidence) []string {
	if ev.Run == nil {
		return nil
	}
	var out []string
	for _, sc := range ev.Run.Scenarios {
		if sc.Status == scenarioStatusPass {
			continue
		}
		route, err := projectstate.AcceptanceRoute(proj, sc.Id)
		if err != nil {
			out = append(out, sc.Id+": the route could not be resolved ("+err.Error()+")")
			continue
		}
		out = append(out, projectstate.AcceptanceRouteLine(route))
	}
	slices.Sort(out)
	return out
}

// readTestingGateEvidence reads the gate's evidence through the generated invokers, ONE
// entry per contract the activity's component owns (gateContracts): the project as the
// ACTIVITY BRANCH holds it, the integration task's CheckRun there (selectCheckRun — the
// latest recorded at the judged attempt, else the latest, which the revision rule then
// holds on), the projection onto each contract, and the run's artifact index, read once.
// An index read that fails is EVIDENCE, not a walk failure: the gate holds naming it,
// because a run whose artifact cannot be read cannot render either.
//
// PER CONTRACT, NOT THE RUN AS A WHOLE (dct5 round-2 ruling). A component with several
// contracts (projectStateAccess's four facets) has its scenarios under each contract's own
// `scenario:<contract>:` checks, so each contract is joined and judged on its own, and all
// must hold: a green facet cannot mask a red one.
func (wf *csWorkflows) readTestingGateEvidence(ctx workflow.Context, in deliveryActivityInput, revision string) ([]testingGateEvidence, error) {
	proj, err := wf.readActivityBranchProject(ctx, in)
	if err != nil {
		// The state itself unreadable IS a walk failure — a store fault, not a fact about
		// the run — and so is a projection that refuses (below): both are defects in the
		// composition, which a held gate would hide behind a comment nobody can act on.
		return nil, fmt.Errorf("testing gate: reading the activity branch: %w", err)
	}
	contracts, resolved := gateContracts(&proj, in.Activity.ComponentID)
	if !resolved {
		return []testingGateEvidence{{Contract: in.Activity.ComponentID, Unresolved: true}}, nil
	}
	run, found := selectCheckRun(&proj, string(in.ActivityID), integrationTaskID, "", []string{revision}, false)
	var (
		idx  artifact.TestRunIndex
		ierr error
	)
	if found {
		idx, ierr = wf.Acts.ArtifactGetTestRunIndex(ctx, testRunRef(run))
		if ierr != nil {
			// A terminal RA refusal lands here — NotFound (the venue never uploaded it) and
			// ContractMisuse are the preset's non-retryable kinds (testRunIndexActivityOptions)
			// — and it means one thing to the gate: the evidence cannot be read. Indexed as
			// nothing, so the join still renders Missing/Unknown for the comment. A
			// NON-terminal fault (an infrastructure error) does NOT land here: the preset sets
			// no MaxAttempts, so per framework-go's ActivityPreset the index read retries
			// without limit and the walk waits at the activity rather than holding with a
			// comment — the package's convention for every RA read.
			idx = artifact.TestRunIndex{}
		}
	}
	out := make([]testingGateEvidence, 0, len(contracts))
	for _, contract := range contracts {
		projected, err := wf.Scenarios(&proj, contract)
		if err != nil {
			return nil, fmt.Errorf("testing gate: projecting scenarios onto %q: %w", contract, err)
		}
		ev := testingGateEvidence{Contract: contract, Projected: len(projected)}
		if found {
			view := joinTestRun(run, contract, projected, idx)
			ev.Run, ev.Files, ev.IndexErr = &view, idx.Files, ierr
		}
		out = append(out, ev)
	}
	return out, nil
}

// readActivityBranchProject reads the project as the venue left it: on the ACTIVITY BRANCH,
// activity/<id>, falling back to main when that branch answers NotFound. Two readers need
// exactly that state: the testing gate (the venue's run is published there) and the
// dispatch's task spec (the job checks that state out and resolves the spec over it).
//
// THE BRANCH IS NAMED FROM THE ACTIVITY ID AND NOT RESOLVED THROUGH designVenue, because
// that is how the venue names it: aiarch-construct.yml stamps AIARCH_TARGET_BRANCH from
// the activity id and the local executor's constructDispatchPlan does the same, neither
// consulting the Repo resolver — which decides WHICH repo a job dispatches into, not where
// its publish lands. designVenue's dormant arm ("", main) is the design rail's own
// convention for a boot with no repo at all, and it is wrong here: on such a boot the run
// is still on the activity branch, and a read of main would hold the gate for a run it
// cannot see.
//
// The fallback is reachable rather than defensive: a store with no such branch reads an
// EMPTY subtree, which decodes NotFound (a branch the rail has already deleted; a boot
// where nothing cut one), and main is then the only place a run can be. It cannot pass a
// stale run, because the revision the gate matches is the attempt id this walk opened.
func (wf *csWorkflows) readActivityBranchProject(ctx workflow.Context, in deliveryActivityInput) (projectstate.Project, error) {
	branch := activityBranchName(in.ActivityID)
	proj, err := wf.readProjectOnBranch(ctx, in.ProjectID, branch)
	if err == nil || !isReadNotFound(err) {
		return proj, err
	}
	workflow.GetLogger(ctx).Info("delivery.activityBranch.readsMain",
		"activityId", in.ActivityID, "branch", branch,
		"reason", "the activity branch holds no project state; main is read instead")
	return wf.readProject(ctx, in.ProjectID)
}

// testingGateHeld evaluates the testing gate for a round that is open and reports whether
// it HELD — in which case the system verdict and its blocking comment are on the round
// (holdTestingGate). A task that is not a scenario testing gate never holds.
func (wf *csWorkflows) testingGateHeld(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, t methodassets.LifecycleTask,
	ws *walkState, state *constructState, gate *gateLedger,
) (bool, error) {
	if !scenarioTestingGate(lc, t) {
		return false, nil
	}
	revision := judgedSubject(ws, t).AttemptID
	evidence, err := wf.readTestingGateEvidence(ctx, in, revision)
	if err != nil {
		return false, err
	}
	cited := ""
	for _, ev := range evidence {
		reason := testingGateHold(ev, revision)
		if reason == "" {
			cited = ev.Run.Run.Id
			continue
		}
		gate.checkRunID = ""
		if err := wf.holdTestingGate(ctx, in, t, state, gate, ev, reason); err != nil {
			return false, err
		}
		return true, nil
	}
	// Not held means the integration CheckRun was found and every §6.5 rule holds for each
	// contract's verdicts in it: it is the run the pass will cite (passGateAttempt).
	gate.checkRunID = cited
	return false, nil
}

// holdTestingGate lands the hold on the round — ONE system verdict (send back: the gate
// asks for a re-run) carrying ONE system comment anchored at the run — and parks the gate
// for a human. The comment is a change request, so the autogate cannot pass over it and a
// human approve must resolve it first (ReviewCommentBlocksApprove): the override is on
// the record.
func (wf *csWorkflows) holdTestingGate(
	ctx workflow.Context, in deliveryActivityInput, t methodassets.LifecycleTask,
	state *constructState, gate *gateLedger, ev testingGateEvidence, reason string,
) error {
	anchor := "$.testingState.checkRuns"
	anchorText := "no run recorded"
	if ev.Run != nil {
		anchor = fmt.Sprintf("$.testingState.checkRuns[id=%s]", ev.Run.Run.Id)
		anchorText = "check run " + ev.Run.Run.Id
	}
	workflow.GetLogger(ctx).Warn("delivery.gate.testingHeld", "activityId", in.ActivityID, "taskId", t.ID,
		"roundId", gate.roundID, "reason", reason)
	return wf.appendVerdict(ctx, in.csIn(), state, gate, &state.walk.headVersion, state.walk.cred,
		projectstate.ReviewVerdict{
			ReviewerRole: gateActorSystem,
			Actor:        gateActorSystem,
			Verdict:      projectstate.VerdictSendBack,
			Summary:      reason,
			AttemptID:    gate.judgedAttemptID,
		},
		[]projectstate.ReviewComment{{
			Anchor:     anchor,
			AnchorText: anchorText,
			Text:       reason,
			AuthorRole: gateActorSystem,
			Type:       projectstate.ReviewCommentTypeChangeRequest,
			Addressee:  projectstate.ReviewAddresseeArchitect,
		}})
}

// ---------------------------------------------------------------------------
// THE ROUTE FROM INTEGRATION BACK TO THE TEST PLAN
//
// A plan cannot run against an implementation until integration, so a wrong binding can only be
// found there, and integration may not change it: the failing task must not overrule its own
// test. So integration alleges (reportPlanDefect), the job's gate stays red and the attempt
// resolves failed as usual, and this section decides whether the allegation re-opens the plan.
//
// It re-opens through the plan's own review, never around it: a system-authored send-back round
// on the gate the lifecycle names (sendsBackTo), which reopenJudgedPair turns into a redraft by
// the blind test-engineer and a fresh judgement. The reporting task holds until that gate passes
// again, so no redraft races the old plan, and then re-runs every scenario.
//
// Every fact lives on a ledger: the round trips on the review rounds, the reports and their
// baselines on the activity branch. Nothing resets across a plan change, a continue-as-new or
// a fresh run. A run with no report takes none of this path.
// ---------------------------------------------------------------------------

// changePlanDefectRoute fences the route and the seed that serves it: a history recorded
// before it dispatched integration again on any red. Deploying it needs a workflow drain.
const changePlanDefectRoute = "plan-defect-route"

// changePlanDefectPrecedence ranks a plan-defect report admitted on this attempt above the
// repeated-fingerprint test, in runTaskVariance and in settleFailureCause. Before it a repeat
// ended noProgress even when the report was new input, so the plan was never sent back.
const changePlanDefectPrecedence = "iss0354-plan-defect-precedence"

// planDefectReviewerRole marks the verdict of a system-authored send-back round. It is what the
// round-trip count reads, so a human send-back on the same gate never spends the budget.
const planDefectReviewerRole = "plan-defect-route"

// admittedPlanDefect is one attempt's admitted report: what the variance decision and the walk
// need from it within the attempt's coroutine. escalation is set when the report repeats an answer
// the plan's review upheld unchanged (escalateRepeatedPlanDefect): it ends the attempt on its own
// route, never on the plan's.
type admittedPlanDefect struct {
	trips      int64
	note       string
	escalation planDefectEscalation
}

// changeRepeatedPlanDefectEscalation fences the escalation of a repeated upheld plan defect (RUN-053):
// a history recorded before it refused the repeat, and an identical red then ended noProgress.
// Deploying it needs a workflow drain.
const changeRepeatedPlanDefectEscalation = "run053-repeated-plan-defect-escalation"

// planDefectEscalationRole marks the verdict of the system-authored send-back round a repeated
// upheld plan defect (or a disputed claim) opens on the component's design gate. It is what the ladder
// counts (projectstate.DesignEscalated), and it is not planDefectReviewerRole, so the plan's own
// round-trip budget never spends on it.
const planDefectEscalationRole = projectstate.PlanDefectEscalationRole

// planDefectEscalation is where a repeated upheld plan defect goes (escalateRepeatedPlanDefect): two
// honest agents agree (the stp re-affirmed the plan unchanged, since its form offers nothing else, and
// integration reports the same answer again), so neither the plan nor the implementation can clear it,
// and it is never noProgress.
//
//sumtype:decl
type planDefectEscalation interface{ isPlanDefectEscalation() }

// reopenComponentDesign re-opens the component's own design at Gate (the gate judging its detailed
// design): the contract and the views the plan form is derived from are the design's.
type reopenComponentDesign struct{ Gate string }

// stopOnPlatformDerivation stops the activity as a platform gap: the design was already re-opened for
// this repeat and the same answer came back, so the form's derivation is the platform's to fix.
type stopOnPlatformDerivation struct{}

func (reopenComponentDesign) isPlanDefectEscalation()    {}
func (stopOnPlatformDerivation) isPlanDefectEscalation() {}

// decideRepeatedPlanDefect is the ladder: the component's design first, once; the platform after.
func decideRepeatedPlanDefect(lc methodassets.Lifecycle, row projectstate.ActivityExecution) planDefectEscalation {
	gate := projectstate.ReviewGateOf(lc, "DetailedDesign")
	if gate == "" || projectstate.DesignEscalated(row, gate) {
		return stopOnPlatformDerivation{}
	}
	return reopenComponentDesign{Gate: gate}
}

// rememberEscalation is the ladder's one hand-off to the loop (endOnRepeatedPlanDefect): the escalation
// and its note remembered for this task, so the attempt reads as input, never noProgress; on the platform
// rung the attempt's cause is a platform gap.
func rememberEscalation(tc taskContext, obs csPipelineObservation, row projectstate.ActivityExecution,
	esc planDefectEscalation, note, capability string,
) csPipelineObservation {
	if _, platform := esc.(stopOnPlatformDerivation); platform {
		obs.Cause = &agenticjob.PlatformGapCause{Capability: capability}
	}
	if tc.State.planDefects == nil {
		tc.State.planDefects = map[string]admittedPlanDefect{}
	}
	tc.State.planDefects[tc.Task.ID] = admittedPlanDefect{trips: planDefectTrips(row, tc.Task.SendsBackTo), note: note, escalation: esc}
	obs.Diagnostic += " (" + note + ")"
	return obs
}

// escalateRepeatedPlanDefect remembers the repeated report with its escalation (decideRepeatedPlanDefect)
// for the loop to act on (endOnRepeatedPlanDefect), so the repeat reads as input, never noProgress.
func (wf *csWorkflows) escalateRepeatedPlanDefect(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation,
	row projectstate.ActivityExecution, reports []projectstate.PlanDefectReport, repeated projectstate.PlanDefectRepeated,
) csPipelineObservation {
	esc := decideRepeatedPlanDefect(tc.Lifecycle, row)
	var note string
	switch e := esc.(type) {
	case reopenComponentDesign:
		note = fmt.Sprintf("Integration reports again the %s test plan's answer to hole %s, which the plan's review upheld and its author "+
			"re-affirmed unchanged: the plan form, derived from this component's contract and dynamic views, offers no other honest answer. "+
			"Re-check the design the form is derived from (an operation's readOnly, the views that draw its calls) against the report: %s [plan defect escalation %s]",
			repeated.Contract, repeated.Hole, planDefectNote(reports), attemptID)
		workflow.GetLogger(ctx).Warn("delivery.planDefect.escalated", "activityId", tc.In.ActivityID, "gate", e.Gate, "hole", repeated.Hole)
	case stopOnPlatformDerivation:
		note = fmt.Sprintf("platform gap: integration reports the %s test plan's answer to hole %s again after the plan was re-affirmed unchanged "+
			"and the component's design was re-opened for it; the plan form's derivation offers no honest answer (%s)",
			repeated.Contract, repeated.Hole, planDefectNote(reports))
		workflow.GetLogger(ctx).Warn("delivery.planDefect.platformStop", "activityId", tc.In.ActivityID, "hole", repeated.Hole)
	}
	return rememberEscalation(tc, obs, row, esc, note, "an honest plan-form option for "+repeated.Contract+" hole "+repeated.Hole)
}

// changeDisputeLadder fences the ladder for an admitted dispute (RUN-056): a history recorded before it
// stopped the activity on a platform gap at the first dispute. Deploying it needs a workflow drain.
const changeDisputeLadder = "run056-dispute-ladder"

// escalateDispute sends an admitted dispute of a no-honest-fill claim up the repeated-plan-defect ladder
// (decideRepeatedPlanDefect): the component's design first, with the counter-example and the rebuttal in
// its send-back, and the platform only once the design was re-opened for it. RUN-056's dispute was a
// contract-versus-use-case contradiction, the design's to fix, which the platform stop it got hid from
// its owner. ok is false when the reports carry no dispute.
func (wf *csWorkflows) escalateDispute(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, reports []projectstate.PlanBlockerReport,
) (csPipelineObservation, bool) {
	var disputes []string
	for _, r := range reports {
		if r.Dispute == nil {
			continue
		}
		for _, f := range r.Findings {
			if _, _, claim := projectstate.ClaimOf(f.Ref); claim {
				disputes = append(disputes, f.Message)
			}
		}
	}
	if len(disputes) == 0 || workflow.GetVersion(ctx, changeDisputeLadder, workflow.DefaultVersion, 1) < 1 {
		return obs, false
	}
	row, err := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(tc.In.ProjectID), string(tc.In.ActivityID))
	if err != nil {
		workflow.GetLogger(ctx).Error("delivery.planBlocker.dispute.unreadable; its admitted route decides",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
		return obs, false
	}
	esc := decideRepeatedPlanDefect(tc.Lifecycle, row)
	var note string
	switch esc.(type) {
	case reopenComponentDesign:
		note = fmt.Sprintf("The %s test plan's author disputes the platform's counter-example to its claim that no honest fill exists, "+
			"so the design it is derived from may contradict itself (a contract that rules out what a use case draws, or the reverse). "+
			"Check the contract and the use cases against the dispute: %s [plan defect escalation %s]",
			tc.In.ActivityID, strings.Join(disputes, " | "), attemptID)
	case stopOnPlatformDerivation:
		note = fmt.Sprintf("platform gap: the %s test plan's dispute of the platform's counter-example came back after the design was "+
			"re-opened for it; a platform defect was filed (%s)", tc.In.ActivityID, strings.Join(disputes, " | "))
	}
	workflow.GetLogger(ctx).Warn("delivery.planBlocker.dispute.escalated", "activityId", tc.In.ActivityID, "taskId", tc.Task.ID)
	return rememberEscalation(tc, obs, row, esc, note, "an honest fill the dispute of "+string(tc.In.ActivityID)+" accepts"), true
}

// endOnRepeatedPlanDefect ends the construction loop on an attempt whose report repeated an upheld
// answer: the escalation decides, and no attempt is spent on it. ended is false otherwise.
func (wf *csWorkflows) endOnRepeatedPlanDefect(
	ctx workflow.Context, tc taskContext, deferred []routedSignal, attemptID string, obs csPipelineObservation,
) (subject producedSubject, ended bool, err error) {
	adm, ok := tc.State.planDefects[tc.Task.ID]
	if !ok || adm.escalation == nil {
		return producedSubject{}, false, nil
	}
	wf.reofferDeferred(ctx, tc, deferred)
	switch e := adm.escalation.(type) {
	case reopenComponentDesign:
		tc.State.variance = nil
		tc.State.stage = StageDispatching
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
			Detail: dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs), EpisodeID: episodeIDOf(obs),
			AttemptRecorded: true, PlanDefectSentBack: true, PlanDefectNote: adm.note, PlanDefectGate: e.Gate}, true, nil
	case stopOnPlatformDerivation:
		subject, err = wf.blockerGaveUp(ctx, tc, attemptID, obs, projectstate.PlatformGap, adm.note)
		return subject, true, err
	}
	return producedSubject{}, false, nil
}

// judgePlanDefectReport reads what a red attempt of a route-carrying task reported and decides
// it against that attempt's run. The admission rules live in projectstate.AdmitPlanDefects, which
// also admits the survivor shape: a report naming, for each operation that survived the null-subject
// run, one of the holes its line says were expected to kill it, whose scenario checks are green and
// whose evidence is the red command:test-discriminate and its per-op TP-DISCRIMINATE lines (RUN-031).
// An admissible report is remembered for the variance decision. A refusal, and a run nobody reported on, is an ordinary red: the refusal is added to the
// diagnostic the attempt records, so the reader sees why the route stayed shut.
func (wf *csWorkflows) judgePlanDefectReport(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation,
) csPipelineObservation {
	delete(tc.State.planDefects, tc.Task.ID)
	if obs.Phase == PipelineSucceeded || !projectstate.ReopensTestPlan(tc.Lifecycle, tc.Task) ||
		workflow.GetVersion(ctx, changePlanDefectRoute, workflow.DefaultVersion, 1) < 1 {
		return obs
	}
	proj, err := wf.readActivityBranchProject(ctx, tc.In)
	if err != nil {
		workflow.GetLogger(ctx).Error("delivery.planDefect.unreadable; an ordinary red",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
		return obs
	}
	reports, earlier := planDefectReportsAt(&proj, string(tc.In.ActivityID), attemptID)
	if len(reports) == 0 {
		return obs
	}
	row, err := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(tc.In.ProjectID), string(tc.In.ActivityID))
	if err != nil {
		workflow.GetLogger(ctx).Error("delivery.planDefect.unreadable; an ordinary red",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
		return obs
	}
	run, found := selectCheckRun(&proj, string(tc.In.ActivityID), tc.Task.ID, "", []string{attemptID}, true)
	var judged *projectstate.CheckRun
	if found {
		judged = &run
	}
	current, err := projectstate.PlanHoleDigests(&proj, reportedContracts(reports))
	if err != nil {
		obs.Diagnostic += " (the plan defect report was refused: " + err.Error() + ")"
		return obs
	}
	prior := tripReports(row, earlier, tc.Task.ID, tc.Task.SendsBackTo)
	if err := projectstate.AdmitPlanDefects(reports, prior, judged, current); err != nil {
		var repeated *projectstate.PlanDefectRepeated
		if errors.As(err, &repeated) && workflow.GetVersion(ctx, changeRepeatedPlanDefectEscalation, workflow.DefaultVersion, 1) >= 1 {
			return wf.escalateRepeatedPlanDefect(ctx, tc, attemptID, obs, row, reports, *repeated)
		}
		workflow.GetLogger(ctx).Warn("delivery.planDefect.refused", "activityId", tc.In.ActivityID,
			"taskId", tc.Task.ID, "attemptId", attemptID, "reason", err.Error())
		obs.Diagnostic += " (the plan defect report was refused: " + err.Error() + ")"
		return obs
	}
	note := planDefectNote(reports)
	if tc.State.planDefects == nil {
		tc.State.planDefects = map[string]admittedPlanDefect{}
	}
	tc.State.planDefects[tc.Task.ID] = admittedPlanDefect{trips: planDefectTrips(row, tc.Task.SendsBackTo), note: note}
	// On the attempt, so a give-up over this report names the dispute.
	obs.Diagnostic += " (" + note + ")"
	return obs
}

// tripReports keeps the reports that actually sent the plan back. A report the Manager refused
// was never ruled on, so it must not read as upheld when the agent makes it again. Each send-back
// round follows the attempt whose report caused it, with no attempt between them.
func tripReports(row projectstate.ActivityExecution, reports []projectstate.PlanDefectReport, task, gate string) []projectstate.PlanDefectReport {
	tripped := map[string]bool{}
	for _, r := range row.Reviews {
		if string(r.TaskID) != gate || !isPlanDefectRound(r) {
			continue
		}
		decided, err := time.Parse(time.RFC3339Nano, r.DecidedAt)
		if err != nil {
			continue
		}
		var last *projectstate.TaskAttempt
		for i := range row.Attempts {
			a := &row.Attempts[i]
			if string(a.Task) == task && a.EndedAt != nil && a.EndedAt.Before(decided) && (last == nil || a.Attempt > last.Attempt) {
				last = a
			}
		}
		if last != nil {
			tripped[last.AttemptID] = true
		}
	}
	return slices.DeleteFunc(reports, func(r projectstate.PlanDefectReport) bool { return !tripped[r.Revision] })
}

// planDefectReportsAt splits the activity's reports into those made under revision and the
// earlier ones, which is what a repeat is judged against.
func planDefectReportsAt(proj *projectstate.Project, activity, revision string) (at, prior []projectstate.PlanDefectReport) {
	if proj.TestingState == nil {
		return nil, nil
	}
	for _, r := range proj.TestingState.PlanDefects {
		switch {
		case r.Activity != activity:
		case r.Revision == revision:
			at = append(at, r)
		default:
			prior = append(prior, r)
		}
	}
	return at, prior
}

func reportedContracts(reports []projectstate.PlanDefectReport) []string {
	var out []string
	for _, r := range reports {
		out = append(out, r.Contract)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// planDefectNote is the steer the plan is sent back with: a claim to check, not evidence.
func planDefectNote(reports []projectstate.PlanDefectReport) string {
	var b strings.Builder
	b.WriteString("Integration reports plan defects. Treat each as a claim to check against the contract and use case; an answer that follows from them stands.")
	for _, r := range reports {
		fmt.Fprintf(&b, " %s holes [%s]: %s", r.Contract, strings.Join(r.Holes, ", "), r.Reason)
	}
	return b.String()
}

// planDefectTrips counts the system-authored send-back rounds on the gate. It is derived from
// the ledger, so a plan change, a continue-as-new or a fresh run cannot reset it.
func planDefectTrips(row projectstate.ActivityExecution, gate string) int64 {
	var trips int64
	for _, r := range row.Reviews {
		if string(r.TaskID) == gate && isPlanDefectRound(r) {
			trips++
		}
	}
	return trips
}

func isPlanDefectRound(r projectstate.ReviewRound) bool {
	return r.Outcome == projectstate.RoundSentBack && slices.ContainsFunc(r.Verdicts, func(v projectstate.ReviewVerdict) bool {
		return v.ReviewerRole == planDefectReviewerRole
	})
}

// latestPlanDefectRound is the highest-numbered system-authored send-back round on the gate.
func latestPlanDefectRound(row projectstate.ActivityExecution, gate string) (projectstate.ReviewRound, bool) {
	var best projectstate.ReviewRound
	found := false
	for _, r := range row.Reviews {
		if string(r.TaskID) == gate && isPlanDefectRound(r) && (!found || r.Round > best.Round) {
			best, found = r, true
		}
	}
	return best, found
}

// settleHeldTasks moves every held task on, once the gate it named has passed: an undelivered
// report opens its send-back round, which re-opens the plan's pair; a delivered one means the plan
// came back through its review, so the task goes to pending at its next revision. A gate still open
// keeps the task held: a report arriving while the plan is under review waits for that decision.
func (wf *csWorkflows) settleHeldTasks(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, ws *walkState, state *constructState,
) error {
	for _, t := range lc.Tasks {
		gate, role := t.SendsBackTo, planDefectReviewerRole
		if escalated, ok := ws.planDefectGates[t.ID]; ok {
			gate, role = escalated, planDefectEscalationRole
		}
		if ws.byTask[t.ID] != walkTaskHeld || ws.byTask[gate] != walkTaskPassed {
			continue
		}
		note, undelivered := ws.planDefects[t.ID]
		if !undelivered {
			ws.byTask[t.ID] = walkTaskPending
			ws.revision[t.ID]++
			delete(ws.planDefectGates, t.ID)
			continue
		}
		if err := wf.openPlanDefectRound(ctx, in, lc, gate, role, ws, state, note); err != nil {
			return err
		}
		delete(ws.planDefects, t.ID)
	}
	return nil
}

// openPlanDefectRound lands the send-back on the plan's gate. The round is the system's own and
// is decided in one step, so the rejection the redraft follows reads as any other on the ledger,
// and the gate's passed attempt is superseded by a rejected one.
func (wf *csWorkflows) openPlanDefectRound(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, gateID, role string,
	ws *walkState, state *constructState, note string,
) error {
	t, ok := lifecycleTaskByID(lc, gateID)
	if !ok {
		return fmt.Errorf("the send-back route names %q, which the lifecycle does not hold", gateID)
	}
	// Past the round that passed: that one's number is the revision, and reopenJudgedPair
	// moves past this one in turn.
	ws.revision[gateID]++
	phase, _ := lifecyclePhaseByID(lc, t.Phase)
	tc := taskContext{In: in, Task: t, Phase: phase, Lifecycle: lc, Revision: ws.revision[gateID], Attempt: int(ws.revision[gateID]) + 1, State: state}
	var gate gateLedger
	if err := wf.openRound(ctx, in, t, tc, judgedSubject(ws, t), roundArtifactKind(lc, t), ReviewSet{}, state, &gate); err != nil {
		return err
	}
	csIn := in.csIn()
	if err := wf.appendVerdict(ctx, csIn, state, &gate, &state.walk.headVersion, state.walk.cred,
		projectstate.ReviewVerdict{
			ReviewerRole: role,
			Actor:        gateActorSystem,
			Verdict:      projectstate.VerdictSendBack,
			Summary:      note,
			AttemptID:    gate.judgedAttemptID,
		}, nil); err != nil {
		return err
	}
	if err := wf.decideRound(ctx, csIn, state, &gate, &state.walk.headVersion, state.walk.cred,
		projectstate.RoundSentBack, gateActorSystem); err != nil {
		return err
	}
	if err := wf.rejectGateAttempt(ctx, csIn, state, &gate, &state.walk.headVersion, state.walk.cred); err != nil {
		return err
	}
	ws.feedback[string(roundJudges(t))] = note
	workflow.GetLogger(ctx).Info("delivery.planDefect.sentBack", "activityId", in.ActivityID, "gate", gateID, "roundId", gate.roundID)
	reopenJudgedPair(lc, ws, gateID, restageOnReopen(ctx))
	return nil
}

// replanGateHeld holds the plan's gate on a re-plan that changed an answer the report did not
// name, or that has no baseline to be compared with, landing the hold on the round the way the
// testing gate does. Only a gate in the wake of a system send-back has anything to compare: it
// asks the ledger, so a human redraft of the same gate is not held.
func (wf *csWorkflows) replanGateHeld(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, t methodassets.LifecycleTask,
	state *constructState, gate *gateLedger,
) (bool, error) {
	// Only the plan's gate holds a re-plan: a test-plan task's own send-back route (stp to the design
	// review, SPEC §9) re-opens a detailed design, which no plan-defect baseline describes.
	if judged, ok := lifecycleTaskByID(lc, t.Reviews); !ok || !projectstate.IsTestPlanTask(judged) {
		return false, nil
	}
	source := slices.IndexFunc(lc.Tasks, func(o methodassets.LifecycleTask) bool { return o.SendsBackTo == t.ID })
	if source < 0 || !state.executionLedger ||
		workflow.GetVersion(ctx, changePlanDefectRoute, workflow.DefaultVersion, 1) < 1 {
		return false, nil
	}
	row, err := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(in.ProjectID), string(in.ActivityID))
	if err != nil {
		return false, err
	}
	if !planDefectRoundPending(row, t.ID, int64(gate.number)) {
		return false, nil
	}
	proj, err := wf.readActivityBranchProject(ctx, in)
	if err != nil {
		return false, err
	}
	sent := latestAttemptID(row, lc.Tasks[source].ID)
	reports, _ := planDefectReportsAt(&proj, string(in.ActivityID), sent)
	contracts, _ := gateContracts(&proj, in.Activity.ComponentID)
	current, err := projectstate.PlanHoleDigests(&proj, contracts)
	if err != nil {
		return false, err
	}
	reason := replanHold(reports, current)
	if reason == "" {
		return false, nil
	}
	workflow.GetLogger(ctx).Warn("delivery.gate.replanHeld", "activityId", in.ActivityID, "taskId", t.ID,
		"roundId", gate.roundID, "reason", reason)
	return true, wf.appendVerdict(ctx, in.csIn(), state, gate, &state.walk.headVersion, state.walk.cred,
		projectstate.ReviewVerdict{
			ReviewerRole: gateActorSystem,
			Actor:        gateActorSystem,
			Verdict:      projectstate.VerdictSendBack,
			Summary:      reason,
			AttemptID:    gate.judgedAttemptID,
		},
		[]projectstate.ReviewComment{{
			Anchor:     "$.phaseArtifacts.testPlan",
			AnchorText: "the re-derived plan",
			Text:       reason,
			AuthorRole: gateActorSystem,
			Type:       projectstate.ReviewCommentTypeChangeRequest,
			Addressee:  projectstate.ReviewAddresseeArchitect,
		}})
}

// planDefectRoundPending reports whether a system send-back is the gate's latest word before
// this round: one stands after the last round that passed.
func planDefectRoundPending(row projectstate.ActivityExecution, gate string, round int64) bool {
	var lastPassed, lastTrip int64
	for _, r := range row.Reviews {
		if string(r.TaskID) != gate || r.Round >= round {
			continue
		}
		switch {
		case isPlanDefectRound(r):
			lastTrip = max(lastTrip, r.Round)
		case r.Outcome == projectstate.RoundPassed:
			lastPassed = max(lastPassed, r.Round)
		}
	}
	return lastTrip > lastPassed
}

// latestAttemptID is the id of a task's highest-numbered attempt, "" when it holds none.
func latestAttemptID(row projectstate.ActivityExecution, task string) string {
	id, best := "", 0
	for _, a := range row.Attempts {
		if string(a.Task) == task && a.Attempt > best {
			id, best = a.AttemptID, a.Attempt
		}
	}
	return id
}

// replanHold returns "" when the re-derived plan changed only the holes the reports named, else why
// not. An answer added or dropped counts as changed. No baseline means nothing can be compared,
// which holds too.
func replanHold(reports []projectstate.PlanDefectReport, current map[string]string) string {
	var baseline map[string]string
	named := map[string]bool{}
	for _, r := range reports {
		if r.Baseline != nil {
			baseline = r.Baseline
		}
		for _, h := range r.Holes {
			named[r.Contract+":"+h] = true
		}
	}
	if baseline == nil {
		return "this re-plan has no baseline from the report that asked for it, so nothing shows it changed only what was named"
	}
	var changed []string
	for key, digest := range current {
		if baseline[key] != digest && !named[key] {
			changed = append(changed, key)
		}
	}
	for key := range baseline {
		if _, ok := current[key]; !ok && !named[key] {
			changed = append(changed, key)
		}
	}
	if len(changed) == 0 {
		return ""
	}
	slices.Sort(changed)
	return "this re-plan changed answer(s) the plan defect report did not name: " + strings.Join(changed, ", ")
}

// ---------------------------------------------------------------------------
// THE ROUTE FROM A DESIGN DRAFT BACK TO AN UPSTREAM ARTIFACT (FIX-044)
//
// The route carries two classes of defect (RUN-030): unrealizable nodes, and core-use-case rule
// findings the draft's refusal named that no System can discharge. A report may name either or
// both, and is judged by projectstate.AdmitUpstreamDefects.
//
// The architecture draft is checked against the core use cases, and a node at which no
// component makes a new call cannot be realized honestly: CC-COVERAGE requires a call for it,
// and inventing one, or demoting the node to clear the gate, makes the gate the reason the model
// changed. The use case is then what is wrong, and the Method fixes a defect in the artifact
// that owns it. So the draft alleges (reportUpstreamDefect) and stops, and this section decides
// whether the allegation re-opens the upstream gate.
//
// A construction task reaches the same route from the other side (ISS-028-2): when the Method
// write gate refuses its write only on findings ONE committed design slot owns, no attempt can
// cure it, and the slot's own gate is re-opened with the findings as the change request
// (routeUpstreamDesignDefect). The allegation there is the gate's refusal, not a report, so its
// admission is derived from the lifecycles and the committed slot, and the round itself is this
// one's.
//
// It re-opens through that gate, never around it (system-architect ruling): the upstream
// activity's walk re-opens the gate's judged pair, so the amendment is drafted against the
// architect's rationale, critiqued by the PM and committed by the human gate. The reporting
// task holds while that round is open, with the ratified artifact still in force, and is
// re-dispatched against the amendment once it commits. Every refusal the route can reach that a
// redraft cannot settle is a human intervention, never DesignJobFailed.
//
// Every fact lives on a ledger: the report on the reporting activity's branch, each admitted
// round trip as the requeue note that re-armed the upstream row, keyed by the attempt that
// caused it. Nothing resets across a continue-as-new or a fresh run.
// ---------------------------------------------------------------------------

// changeUpstreamDefectRoute fences the route: a history recorded before it never read the
// reporting branch after a draft. Deploying it needs a workflow drain.
const changeUpstreamDefectRoute = "upstream-defect-route"

// upstreamDefectNoteGate is the gate the upstream row's requeue note is filed under: a re-open
// the system made for a downstream report, not an operator's.
const upstreamDefectNoteGate = "upstreamDefect"

// upstreamReopen is what the upstream activity's walk is started with when a downstream draft's
// report re-opens it: who reported, under which attempt, and the note the amendment answers.
type upstreamReopen struct {
	Reporter          ActivityID
	ReporterAttemptID string
	Note              string
}

// upstreamNoteID is the requeue note an admitted report leaves on the upstream row. It is keyed
// by the reporting attempt, so a retried re-arm converges on one note, and its prefix is what
// the round trips are counted by.
func upstreamNoteID(target ActivityID, reporterAttemptID string) string {
	return upstreamNotePrefix(target) + reporterAttemptID
}

func upstreamNotePrefix(target ActivityID) string {
	return string(target) + ":note:upstream:"
}

// upstreamAdmission is an admitted report, resolved: everything the round needs.
type upstreamAdmission struct {
	report  projectstate.UpstreamDefectReport
	route   methodassets.UpstreamRoute
	target  ActivityID
	defects []projectstate.UpstreamDefect
	trips   int64
	note    string
	// kind is the committed slot whose review thread carries the note, and marker the text that
	// dedups it there: the core use cases and the report's own marker for a report, the owning
	// slot and the write refusal's marker for a construction write refusal.
	kind   projectstate.ArtifactKind
	marker string
	// contract is set when the round re-opens another component's design review: the contract it
	// amends, which has no review thread, so kind is unset and the note rides the re-open alone.
	contract string
}

// upstreamVerdict is what the judgement decided: admit, refuse (the redraft may correct the
// report), or hold for a human. Exactly one of admitted, refusal and escalation is set.
type upstreamVerdict struct {
	admitted   *upstreamAdmission
	refusal    string
	escalation string
}

// routeUpstreamDefect is the route's entry from the design arm: it reads what the attempt
// reported and, when it reported something, decides and runs the route. routed=false means the
// attempt reported nothing (or its branch could not be read), and the design arm goes on as
// before — a draft that committed nothing and filed no report stays DesignJobFailed.
func (wf *csWorkflows) routeUpstreamDefect(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation,
) (producedSubject, bool, error) {
	branch, err := wf.readActivityBranchProject(ctx, tc.In)
	if err != nil {
		workflow.GetLogger(ctx).Error("delivery.upstreamDefect.unreadable; the draft's outcome stands",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
		return producedSubject{}, false, nil
	}
	report, ok := upstreamReportAt(&branch, string(tc.In.ActivityID), attemptID)
	if !ok {
		return producedSubject{}, false, nil
	}
	main, err := wf.readProject(ctx, tc.In.ProjectID)
	if err != nil {
		return producedSubject{}, true, err
	}
	detail := "the " + jobLabelDesign + " job for task " + tc.Task.ID + " reported an upstream defect against " +
		report.ActivityType + "." + report.Gate + " (reached " + pipelinePhaseLabel(obs.Phase) + ")"
	verdict := judgeUpstreamDefect(&main, &branch, tc.Task, string(tc.In.ActivityID), report)
	if verdict.admitted != nil {
		directive, derr := wf.Intervention.DecideOnVariance(fweng.Context{Context: context.Background()},
			intervention.ConstructionVariance{
				// Fed from the ACTIVITY id, as runTaskVariance feeds it.
				ProjectID:    intervention.ProjectID(tc.In.ActivityID),
				ActivityID:   intervention.ActivityID(tc.In.ActivityID),
				Kind:         intervention.UpstreamDefectReported,
				AttemptCount: verdict.admitted.trips,
				Policy:       wf.InterventionPolicy,
			})
		if derr != nil {
			return producedSubject{}, true, fwmanager.MapError(derr)
		}
		if directive == intervention.VarianceSendBack {
			subject, rerr := wf.runUpstreamRound(ctx, tc, attemptID, detail, *verdict.admitted)
			return subject, true, rerr
		}
		verdict = upstreamVerdict{escalation: fmt.Sprintf("%d upstream round trip(s) already spent on %s.%s, and the drafts are not converging: %s",
			verdict.admitted.trips, report.ActivityType, report.Gate, verdict.admitted.note)}
	}
	if verdict.refusal != "" {
		workflow.GetLogger(ctx).Warn("delivery.upstreamDefect.refused", "activityId", tc.In.ActivityID,
			"taskId", tc.Task.ID, "attemptId", attemptID, "reason", verdict.refusal)
		return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
			Detail: detail + " (the report was refused: " + verdict.refusal + ")", UpstreamRedraft: true}, true, nil
	}
	subject, eerr := wf.escalateUpstreamDefect(ctx, tc, attemptID, detail+" — held for the operator: "+verdict.escalation)
	return subject, true, eerr
}

// upstreamSlotLabel is how a note names the committed slot it amends: the core use cases in words,
// every other slot by its wire name.
func upstreamSlotLabel(kind projectstate.ArtifactKind) string {
	if kind == projectstate.KindCoreUseCases {
		return "core use cases"
	}
	return kind.WireName()
}

// maxWriteRefusalFindingsNoted caps the findings a write refusal's note spells out.
const maxWriteRefusalFindingsNoted = 20

// routeUpstreamDesignDefect is the route's entry from the construction arm (ISS-028-2): the Method
// write gate refused the task's write, only on findings one committed design slot owns. It admits
// the refusal (admitWriteRefusal), asks the variance Engine, and holds the task for the slot's
// amendment through the design arm's round. routed=false means the refusal went nowhere, and
// subject.Detail then holds why; the caller ends the activity as before. The attempt is already
// on the ledger (dispatchConstructionOnce resolved it), so it is never recorded again here.
func (wf *csWorkflows) routeUpstreamDesignDefect(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, defect *agenticjob.WriteRefused,
) (producedSubject, bool, error) {
	notRouted := func(reason string) (producedSubject, bool, error) {
		return producedSubject{Detail: reason}, false, nil
	}
	if halt := wf.pumpHaltedBeforeDispatch(ctx, tc); halt != nil {
		return notRouted("the project pump halted on " + string(halt.HaltedOn) + " at " + halt.HaltedAt.UTC().Format(time.RFC3339))
	}
	main, err := wf.readProject(ctx, tc.In.ProjectID)
	if err != nil {
		return notRouted("the committed project could not be read: " + err.Error())
	}
	adm, reason := admitWriteRefusal(&main, string(tc.In.ActivityID), tc.Task, attemptID, defect)
	if adm == nil {
		return notRouted(reason)
	}
	directive, derr := wf.Intervention.DecideOnVariance(fweng.Context{Context: context.Background()},
		intervention.ConstructionVariance{
			// Fed from the ACTIVITY id, as runTaskVariance feeds it.
			ProjectID:    intervention.ProjectID(tc.In.ActivityID),
			ActivityID:   intervention.ActivityID(tc.In.ActivityID),
			Kind:         intervention.UpstreamDefectReported,
			AttemptCount: adm.trips,
			Policy:       wf.InterventionPolicy,
		})
	if derr != nil {
		return notRouted("the variance policy could not be asked: " + fwmanager.MapError(derr).Error())
	}
	if directive != intervention.VarianceSendBack {
		return notRouted("the variance policy does not send it back")
	}
	subject := producedSubject{
		AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, EpisodeID: episodeIDOf(obs), AttemptRecorded: true,
		Detail: upstreamDesignDefectDetail(defect) + "; sent back to " + string(adm.target) + "." + adm.route.Gate + ": " + adm.note,
	}
	subject, rerr := wf.holdForUpstreamRound(ctx, tc, attemptID, subject, *adm)
	return subject, true, rerr
}

// admitWriteRefusal is a construction write refusal's admission: pure over main, so it replays
// deterministically. It is nil, with the reason, unless
//
//   - exactly one design slot owns the refusal's findings, and that slot is committed on main;
//   - exactly one gate of the method assets judges that slot (a dispatch task drafting it and the
//     review task that reviews it): the route;
//   - the route's target is the one upstreamTarget finds; and
//   - no earlier attempt of this activity's this task already bounced it: one round trip per task.
func admitWriteRefusal(
	main *projectstate.Project, activity string, task methodassets.LifecycleTask, attemptID string, defect *agenticjob.WriteRefused,
) (*upstreamAdmission, string) {
	wire, reason := writeRefusalOwner(defect)
	if reason != "" {
		return nil, reason
	}
	note, marker := writeRefusalNote(activity, task.ID, attemptID, defect, wire), "[write refusal "+attemptID+"]"
	if contract, isContract := strings.CutPrefix(wire, contractOwnerPrefix); isContract {
		// Another component's detailed design owns the refusal (Task 5.6 ends it "not routed"; SPEC
		// §9 routes it): RouteByOwner re-opens that component's design review and parks this task.
		//
		// The activity's OWN contract is never routed here. aiarch-state-mcp's refusalOwner leaves the
		// writer's own contracts unowned, so such a refusal is the agent's to cure and its retry spends
		// the budget (upstreamDesignDefectOf is nil for it). Should a refusal ever name a contract the
		// committed activity list says this activity builds (the two disagree on a facet's owner),
		// peerDesignAdmission refuses it ("this activity's own") and the activity ends
		// UpstreamDesignDefect naming the contract: the walk cannot park on a re-open of its own
		// design review, which only it could run.
		peer, ok := projectstate.RouteByOwner("", testplan.DetailedDesign{Component: contract}).(*projectstate.ReopenPeerDesign)
		if !ok {
			return nil, "the owner of " + wire + " routes nowhere"
		}
		return peerDesignAdmission(main, activity, task, attemptID, peer.Component, peer.Park, note, marker)
	}
	kind, _ := projectstate.ArtifactKindFromWireName(wire)
	return slotAdmission(main, activity, task, attemptID, kind, note, marker)
}

// contractOwnerPrefix is how a write refusal names a finding another component's detailed design owns:
// "serviceContracts.<contract>" (aiarch-state-mcp refusalOwner).
const contractOwnerPrefix = "serviceContracts."

// slotAdmission is the round that re-opens the one gate judging a committed design slot for a task of
// activity, pure over main, or why there is none: the slot is committed on main, exactly one gate of
// the method assets judges it, the gate's activity is the one upstreamTarget finds, and no earlier
// attempt of this task already sent it back (one round trip per task).
func slotAdmission(
	main *projectstate.Project, activity string, task methodassets.LifecycleTask, attemptID string,
	kind projectstate.ArtifactKind, note, marker string,
) (*upstreamAdmission, string) {
	wire := kind.WireName()
	if pdSlotFor(*main, kind).Status != projectstate.ReviewCommitted {
		return nil, "the " + wire + " is not committed on main"
	}
	routes := gatesJudging(kind)
	if len(routes) != 1 {
		return nil, "the method assets give " + strconv.Itoa(len(routes)) + " gates that judge the " + wire + ", want exactly one"
	}
	target, reason := upstreamTarget(main, activity, routes[0])
	if reason != "" {
		return nil, reason
	}
	if bounced(main, target, activity, task) {
		return nil, "an earlier attempt of this task already sent the " + wire + " back once"
	}
	return &upstreamAdmission{
		route: routes[0], target: target, kind: kind, marker: marker,
		report: projectstate.UpstreamDefectReport{Revision: attemptID}, note: note,
	}, ""
}

// bounced reports whether an earlier attempt of the task already re-opened target: its re-open left a
// requeue note keyed by the reporting attempt.
func bounced(main *projectstate.Project, target ActivityID, activity string, task methodassets.LifecycleTask) bool {
	earlier := upstreamNotePrefix(target) + activity + ":" + task.ID + ":"
	return slices.ContainsFunc(main.ActivityExecution[string(target)].OperatorNotes, func(n projectstate.OperatorNote) bool {
		return strings.HasPrefix(n.NoteID, earlier)
	})
}

// peerDesignAdmission is the round that re-opens another component's design review for a task of
// activity (the scope-change rail, SPEC §9), pure over main, or why there is none: the contract is
// recorded on main, exactly one activity of the committed list builds the component that owns it and it
// is not this one, its lifecycle judges the detailed design at park, and no earlier attempt of this task
// already sent it back. The peer's contract has no review thread of its own, so the note reaches the
// redraft as the re-open's feedback.
func peerDesignAdmission(
	main *projectstate.Project, activity string, task methodassets.LifecycleTask, attemptID, contract, park, note, marker string,
) (*upstreamAdmission, string) {
	sc, ok := main.ServiceContracts[contract]
	if !ok {
		return nil, "no contract " + contract + " is recorded on main"
	}
	target, reason := contractActivity(main, contract, sc)
	if reason != "" {
		return nil, reason
	}
	if string(target) == activity {
		return nil, "contract " + contract + " is this activity's own"
	}
	network, list, _ := committedPlanInputs(*main)
	if reason := stalePassBehind(main, list, networkPredecessors(network), activity, string(target)); reason != "" {
		return nil, reason
	}
	lc, err := projectstate.ActivityLifecycle(main, string(target))
	if err != nil {
		return nil, err.Error()
	}
	gate := projectstate.ReviewGateOf(lc, "DetailedDesign")
	if gate == "" || gate != park {
		return nil, "activity " + string(target) + " judges its detailed design at " + strconv.Quote(gate) + ", not at " + strconv.Quote(park)
	}
	if bounced(main, target, activity, task) {
		return nil, "an earlier attempt of this task already sent " + contract + "'s design back once"
	}
	return &upstreamAdmission{
		route: methodassets.UpstreamRoute{ActivityType: lc.Type, Gate: gate}, target: target, contract: contract, marker: marker,
		report: projectstate.UpstreamDefectReport{Revision: attemptID}, note: note,
	}, ""
}

// contractActivity is the one activity of the committed list that builds the component owning
// contract (a facet is its component's), or why there is not exactly one.
func contractActivity(main *projectstate.Project, contract string, sc projectstate.ServiceContract) (ActivityID, string) {
	_, list, ok := committedPlanInputs(*main)
	if !ok {
		return "", "no committed activity list says which activity builds " + contract
	}
	var found []string
	for _, a := range list.Activities {
		if a.ComponentID == "" {
			continue
		}
		key, keyed := projectstate.ContractKeyOf(main, a.ComponentID)
		if keyed && (key == contract || key == sc.Component) {
			found = append(found, a.Name)
		}
	}
	if len(found) != 1 {
		return "", fmt.Sprintf("%d activities build the component owning %s, want exactly one", len(found), contract)
	}
	return ActivityID(found[0]), ""
}

// writeRefusalOwner is the one design slot that owns a refusal's findings, as its wire name, or why
// there is not exactly one.
func writeRefusalOwner(defect *agenticjob.WriteRefused) (string, string) {
	var owners []string
	for _, f := range defect.Findings {
		if !slices.Contains(owners, f.OwnerSlot) {
			owners = append(owners, f.OwnerSlot)
		}
	}
	slices.Sort(owners)
	if len(owners) != 1 {
		return "", "the refusal's findings are owned by " + strconv.Itoa(len(owners)) + " design slots (" + strings.Join(owners, ", ") + "), not one"
	}
	if _, ok := projectstate.ArtifactKindFromWireName(owners[0]); !ok && !strings.HasPrefix(owners[0], contractOwnerPrefix) {
		return "", "the finding's owner " + owners[0] + " is not a design slot"
	}
	return owners[0], ""
}

// gatesJudging is every gate of the method assets that judges a design slot: a review task whose
// target is a dispatch task drafting it, in lifecycle order.
func gatesJudging(kind projectstate.ArtifactKind) []methodassets.UpstreamRoute {
	var routes []methodassets.UpstreamRoute
	for _, lc := range methodassets.Lifecycles() {
		for _, d := range lc.Tasks {
			if k, isSlot := designSlotOfTask(lc, d); d.Kind != methodassets.LifecycleTaskDispatch || !isSlot || k != kind {
				continue
			}
			for _, r := range lc.Tasks {
				route := methodassets.UpstreamRoute{ActivityType: lc.Type, Gate: r.ID}
				if r.Kind == methodassets.LifecycleTaskReview && r.Reviews == d.ID && !slices.Contains(routes, route) {
					routes = append(routes, route)
				}
			}
		}
	}
	return routes
}

// writeRefusalNote is what the slot's amendment is sent back with: the findings the committed slot
// owns, as the gate worded them, and the behavior the amendment must keep.
func writeRefusalNote(activity, task, attemptID string, defect *agenticjob.WriteRefused, wire string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The %s construction task %s cannot record its work: the Method write gate refused the %s write on Error findings the committed %s owns:",
		activity, task, defect.Verb, wire)
	noted := 0
	for _, f := range defect.Findings {
		if f.OwnerSlot != wire || noted == maxWriteRefusalFindingsNoted {
			continue
		}
		noted++
		fmt.Fprintf(&b, " %s: %s;", f.RuleID, f.Message)
	}
	if more := len(defect.Findings) - noted; more > 0 {
		fmt.Fprintf(&b, " and %d more;", more)
	}
	fmt.Fprintf(&b, " Amend the %s so these findings clear, keeping the user-visible behavior it describes. [write refusal %s]", wire, attemptID)
	return b.String()
}

// upstreamReportAt is the report an attempt filed, if it filed one.
func upstreamReportAt(p *projectstate.Project, activity, attemptID string) (projectstate.UpstreamDefectReport, bool) {
	for _, r := range p.UpstreamDefects {
		if r.Activity == activity && r.Revision == attemptID {
			return r, true
		}
	}
	return projectstate.UpstreamDefectReport{}, false
}

// judgeUpstreamDefect admits a report or says why not, over two recorded reads: main, which
// holds the committed upstream artifact, the plan and the upstream row, and the reporting
// branch, which holds the reports. Pure, so it replays deterministically.
//
//   - the route is one the task declares, the rationale is not blank, and every node is a node
//     of the committed artifact the gate judges, of a kind a call chain must realize, and every
//     rule finding a core-use-case rule at a committed use case (the
//     mechanical admission). A failure here is a refusal: the redraft can correct the report.
//     A second refusal, or any rule below, holds for a human;
//   - the target is the one activity of the route's type that precedes the reporter in the
//     network, and nothing downstream of the target has passed without being downstream of the
//     reporter too: a re-open must not leave a stale pass standing behind it;
//   - no node or rule finding comes back after an amendment it was already sent back for (the
//     PM's cap: one bounce per defect), so the two sides' reasoning goes to the operator instead.
func judgeUpstreamDefect(
	main, branch *projectstate.Project, task methodassets.LifecycleTask, activity string, report projectstate.UpstreamDefectReport,
) upstreamVerdict {
	if reason := upstreamMechanicalRefusal(main, task, report); reason != "" {
		if prior := refusedUpstreamReports(main, branch, activity, report.Revision); prior > 0 {
			return upstreamVerdict{escalation: "the report was refused again (" + reason + ")"}
		}
		return upstreamVerdict{refusal: reason}
	}
	route := methodassets.UpstreamRoute{ActivityType: report.ActivityType, Gate: report.Gate}
	defects, _ := projectstate.AdmitUpstreamDefects(main, route, report.NodeRefs, report.RuleFindings)
	target, reason := upstreamTarget(main, activity, route)
	if reason != "" {
		return upstreamVerdict{escalation: reason}
	}
	trips := upstreamTripReports(main, branch, activity, target)
	if repeat := repeatedUpstreamNodes(report, trips); repeat != "" {
		return upstreamVerdict{escalation: repeat}
	}
	return upstreamVerdict{admitted: &upstreamAdmission{
		report: report, route: route, target: target, defects: defects, trips: int64(len(trips)),
		note: upstreamDefectNote(activity, task.ID, report, defects),
		kind: projectstate.KindCoreUseCases, marker: "[upstream defect report " + report.Revision + "]",
	}}
}

// upstreamMechanicalRefusal is "" when the report names a declared route, a rationale and
// committed nodes that must be realized, else why not.
func upstreamMechanicalRefusal(main *projectstate.Project, task methodassets.LifecycleTask, report projectstate.UpstreamDefectReport) string {
	route := methodassets.UpstreamRoute{ActivityType: report.ActivityType, Gate: report.Gate}
	if !slices.Contains(task.SendsUpstreamTo, route) {
		return "task " + task.ID + " declares no route to " + route.ActivityType + "." + route.Gate
	}
	if strings.TrimSpace(report.Rationale) == "" {
		return "it carries no rationale"
	}
	if _, err := projectstate.AdmitUpstreamDefects(main, route, report.NodeRefs, report.RuleFindings); err != nil {
		return err.Error()
	}
	return ""
}

// upstreamTarget is the activity the route re-opens, or why the network forbids it.
func upstreamTarget(main *projectstate.Project, reporter string, route methodassets.UpstreamRoute) (ActivityID, string) {
	network, list, ok := committedPlanInputs(*main)
	if !ok {
		return "", "no committed plan says which activity precedes " + reporter
	}
	preds := networkPredecessors(network)
	var targets []string
	for _, a := range list.Activities {
		if !preds[reporter][a.Name] {
			continue
		}
		if lc, err := projectstate.ActivityLifecycle(main, a.Name); err == nil && lc.Type == route.ActivityType {
			targets = append(targets, a.Name)
		}
	}
	if len(targets) != 1 {
		return "", fmt.Sprintf("%d activities of type %s precede %s in the network, want exactly one", len(targets), route.ActivityType, reporter)
	}
	target := targets[0]
	if reason := stalePassBehind(main, list, preds, reporter, target); reason != "" {
		return "", reason
	}
	return ActivityID(target), ""
}

// stalePassBehind is why re-opening target for reporter would leave a pass stale, or "": an activity
// that depends on target (in the network, transitively) and not on reporter, and has already passed,
// would keep a pass built on what the re-open changes, with nothing to re-run it.
func stalePassBehind(main *projectstate.Project, list *projectstate.ActivityList, preds map[string]map[string]bool, reporter, target string) string {
	for _, a := range list.Activities {
		if a.Name == reporter || a.Name == target || !preds[a.Name][target] || preds[a.Name][reporter] {
			continue
		}
		if row, held := main.ActivityExecution[a.Name]; held && projectstate.CoarsePhaseFor(row, nil) == projectstate.ActivityConstructionDone {
			return "activity " + a.Name + " already passed behind " + target + " without depending on " + reporter + ", so re-opening " + target + " would leave its pass stale"
		}
	}
	return ""
}

// networkPredecessors is, per activity, every activity it transitively depends on, through
// milestones as well as activities.
func networkPredecessors(n *projectstate.Network) map[string]map[string]bool {
	direct := map[string][]string{}
	for _, d := range n.Dependencies {
		direct[d.Activity] = append(direct[d.Activity], d.DependsOn...)
	}
	for _, m := range n.Milestones {
		direct[m.ID] = append(direct[m.ID], m.DependsOn...)
	}
	out := map[string]map[string]bool{}
	var walk func(id string, into map[string]bool)
	walk = func(id string, into map[string]bool) {
		for _, dep := range direct[id] {
			if !into[dep] {
				into[dep] = true
				walk(dep, into)
			}
		}
	}
	for id := range direct {
		into := map[string]bool{}
		walk(id, into)
		out[id] = into
	}
	return out
}

// upstreamTripReports are the reporter's earlier reports that actually re-opened the target:
// each left its requeue note on the target row, keyed by the attempt that made it.
func upstreamTripReports(main, branch *projectstate.Project, reporter string, target ActivityID) []projectstate.UpstreamDefectReport {
	tripped := map[string]bool{}
	for _, n := range main.ActivityExecution[string(target)].OperatorNotes {
		if attempt, ok := strings.CutPrefix(n.NoteID, upstreamNotePrefix(target)); ok {
			tripped[attempt] = true
		}
	}
	var out []projectstate.UpstreamDefectReport
	for _, r := range branch.UpstreamDefects {
		if r.Activity == reporter && tripped[r.Revision] {
			out = append(out, r)
		}
	}
	return out
}

// refusedUpstreamReports counts the reporter's earlier reports that re-opened nothing.
func refusedUpstreamReports(main, branch *projectstate.Project, reporter, revision string) int {
	n := 0
	for _, r := range branch.UpstreamDefects {
		if r.Activity != reporter || r.Revision == revision {
			continue
		}
		tripped := false
		for _, note := range main.ActivityExecution {
			tripped = tripped || slices.ContainsFunc(note.OperatorNotes, func(o projectstate.OperatorNote) bool {
				return strings.HasSuffix(o.NoteID, ":note:upstream:"+r.Revision)
			})
		}
		if !tripped {
			n++
		}
	}
	return n
}

// repeatedUpstreamNodes names a defect an earlier round already sent back, with both sides'
// reasoning, or "" when every defect is new: a node by use case and node, a rule finding by
// rule, use case and scenario (the finding's own text is the verb's stamp and does not count).
func repeatedUpstreamNodes(report projectstate.UpstreamDefectReport, trips []projectstate.UpstreamDefectReport) string {
	for _, prior := range trips {
		for _, ref := range report.NodeRefs {
			if slices.Contains(prior.NodeRefs, ref) {
				return fmt.Sprintf("node %s/%s came back as an action after the amendment it was sent back for. Then: %s Now: %s",
					ref.UseCase, ref.Node, prior.Rationale, report.Rationale)
			}
		}
		for _, ref := range report.RuleFindings {
			if slices.ContainsFunc(prior.RuleFindings, func(p projectstate.UpstreamRuleRef) bool {
				return p.RuleID == ref.RuleID && p.UseCase == ref.UseCase && p.Scenario == ref.Scenario
			}) {
				scenario := ""
				if ref.Scenario != "" {
					scenario = " scenario " + ref.Scenario
				}
				return fmt.Sprintf("rule finding %s at %s%s came back after the amendment it was sent back for. Then: %s Now: %s",
					ref.RuleID, ref.UseCase, scenario, prior.Rationale, report.Rationale)
			}
		}
	}
	return ""
}

// upstreamDefectNote is what the amendment is sent back with: the defects, as committed, and the
// architect's reasoning — a claim the amendment checks, and the customer behavior it must keep.
// The closing instruction is per class present (RUN-030).
func upstreamDefectNote(activity, task string, report projectstate.UpstreamDefectReport, defects []projectstate.UpstreamDefect) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The %s draft (%s/%s) reports nodes it cannot realize with an honest call and/or core-use-case rule findings no System can discharge, as defects in the committed core use cases:", activity, activity, task)
	var nodes, rules bool
	for _, d := range defects {
		switch d := d.(type) {
		case projectstate.UnrealizableNode:
			nodes = true
			fmt.Fprintf(&b, " %s/%s %q (%s);", d.UseCaseID, d.NodeID, d.Label, d.Kind)
		case projectstate.UseCaseRuleFinding:
			rules = true
			scenario := ""
			if d.Scenario != "" {
				scenario = " scenario " + d.Scenario
			}
			fmt.Fprintf(&b, " %s at %s%s: %s;", d.RuleID, d.UseCaseID, scenario, d.Finding)
		}
	}
	fmt.Fprintf(&b, " Rationale: %s", report.Rationale)
	if nodes {
		b.WriteString(" Amend each named node so that an action is a place where some component makes a NEW call: a node that only returns or renders a result an earlier node produced, or refuses on a verdict an earlier check returned, is a note or a decision outcome. Keep the user-visible behavior (what the user sees or is told); reclassify it, never delete it.")
	}
	if rules {
		b.WriteString(" Amend the shape of each named use case so the cause the finding names is gone from the use case itself (e.g. give each actor's entry its own path to its own reply instead of merging entries and re-splitting by who asked, and let one node show one actor acting on one Client), keeping the user-visible behavior; the architecture draft is re-dispatched against the amendment and its System is checked against the rule again.")
	}
	fmt.Fprintf(&b, " [upstream defect report %s]", report.Revision)
	return b.String()
}

// runUpstreamRound sends the upstream artifact back and holds this task until the amendment
// commits: the attempt is recorded first, so the ledger says why the task is waiting; the note
// is seeded as an open comment on the committed artifact's thread, where the amendment's
// drafter and critic read it; and the upstream walk is started re-opening the gate's judged
// pair. Whatever stops the round short of the gate passing again holds for a human.
func (wf *csWorkflows) runUpstreamRound(
	ctx workflow.Context, tc taskContext, attemptID, detail string, adm upstreamAdmission,
) (producedSubject, error) {
	subject := producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
		Detail: detail + "; sent back to " + string(adm.target) + "." + adm.route.Gate + ": " + adm.note}
	if err := wf.recordTaskAttempt(ctx, tc.In, tc.Task, tc, subject, tc.State); err != nil {
		return subject, err
	}
	subject.AttemptRecorded = true
	return wf.holdForUpstreamRound(ctx, tc, attemptID, subject, adm)
}

// holdForUpstreamRound is the round once the attempt it answers is on the ledger: the note is
// seeded on the slot's thread, the upstream walk runs, and the task redrafts at the next
// revision once the gate passes again. Whatever stops it short of that holds for a human.
func (wf *csWorkflows) holdForUpstreamRound(
	ctx workflow.Context, tc taskContext, attemptID string, subject producedSubject, adm upstreamAdmission,
) (producedSubject, error) {
	if err := wf.seedUpstreamComment(ctx, tc.In.ProjectID, adm); err != nil {
		return wf.escalateRecordedUpstream(ctx, tc, subject, "the note could not be put on the "+upstreamSlotLabel(adm.kind)+"' thread: "+err.Error())
	}
	workflow.GetLogger(ctx).Info("delivery.upstreamDefect.sentBack", "activityId", tc.In.ActivityID,
		"target", adm.target, "gate", adm.route.Gate, "trips", adm.trips)
	if reason := wf.awaitUpstreamRound(ctx, tc, attemptID, adm); reason != "" {
		return wf.escalateRecordedUpstream(ctx, tc, subject, reason)
	}
	subject.UpstreamRedraft = true
	return subject, nil
}

// seedUpstreamComment opens the note as a change request on the committed artifact's thread on
// main, once: the upstream branch is refreshed from main before its redraft, so the drafter
// must answer it, and the critic sees it.
func (wf *csWorkflows) seedUpstreamComment(ctx workflow.Context, projectID ProjectID, adm upstreamAdmission) error {
	if adm.contract != "" {
		return nil // a contract has no review thread: the re-open's feedback carries the note
	}
	main, err := wf.readProject(ctx, projectID)
	if err != nil {
		return err
	}
	marker := adm.marker
	thread := pdSlotFor(main, adm.kind).ReviewThread
	if slices.ContainsFunc(thread, func(c projectstate.ReviewComment) bool { return strings.Contains(c.Text, marker) }) {
		return nil
	}
	var round int64 = 1
	for _, c := range thread {
		round = max(round, c.Round+1)
	}
	comment := projectstate.ReviewComment{
		Anchor: "$." + adm.kind.WireName(), AnchorText: "the committed " + upstreamSlotLabel(adm.kind), Text: adm.note,
		AuthorRole: gateActorSystem, Type: projectstate.ReviewCommentTypeChangeRequest, Addressee: projectstate.ReviewAddresseeArchitect,
	}
	_, err = wf.applyRecovering(ctx, projectID, wf.readVersion(ctx, projectID), func(expected projectstate.Version) (projectstate.Version, error) {
		return wf.Acts.DesignSessionSeedReviewCommentsOnBranch(ctx, projectstate.ProjectID(projectID), expected, "",
			adm.kind, round, []projectstate.ReviewComment{comment}, nil)
	})
	return err
}

// awaitUpstreamRound starts the upstream walk re-opening the gate's judged pair and waits for
// it, then checks the gate passed after the re-open. It answers "" when it did, else why not.
func (wf *csWorkflows) awaitUpstreamRound(ctx workflow.Context, tc taskContext, attemptID string, adm upstreamAdmission) string {
	main, err := wf.readProject(ctx, tc.In.ProjectID)
	if err != nil {
		return "the plan could not be read to re-open " + string(adm.target) + ": " + err.Error()
	}
	item, ok := committedActivityItem(main, string(adm.target))
	if !ok {
		return "activity " + string(adm.target) + " is not in the committed activity list"
	}
	sel := dispatchSelectionFor(main, string(adm.target), item)
	if sel.Verdict != verdictDispatch {
		return "activity " + string(adm.target) + " cannot be dispatched: " + sel.BlockedReason
	}
	cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID:        deliveryActivityWorkflowID(tc.In.ProjectID, adm.target),
		ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_ABANDON,
	})
	child := workflow.ExecuteChildWorkflow(cctx, executionKindDeliveryActivity, deliveryActivityInput{
		ProjectID: tc.In.ProjectID, ActivityID: adm.target, Activity: sel.Activity,
		Reopen:   &redraftSignal{TaskID: adm.route.Gate, Feedback: &ReviewFeedback{Notes: adm.note}},
		Upstream: &upstreamReopen{Reporter: tc.In.ActivityID, ReporterAttemptID: attemptID, Note: adm.note},
	})
	if err := child.Get(ctx, nil); err != nil {
		if temporal.IsWorkflowExecutionAlreadyStartedError(err) {
			return "activity " + string(adm.target) + " is already running, so it cannot be re-opened for this report"
		}
		return "the re-opened " + string(adm.target) + " did not finish: " + err.Error()
	}
	row, err := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(tc.In.ProjectID), string(adm.target))
	if err != nil {
		return "the re-opened " + string(adm.target) + " could not be read back: " + err.Error()
	}
	if !upstreamGatePassedAfter(row, adm.route.Gate, upstreamNoteID(adm.target, attemptID)) {
		return "the re-opened " + string(adm.target) + " ended without " + adm.route.Gate + " passing again"
	}
	return ""
}

// upstreamGatePassedAfter reports whether the gate holds a passed round decided after the note
// that re-armed the row for this report.
func upstreamGatePassedAfter(row projectstate.ActivityExecution, gate, noteID string) bool {
	i := slices.IndexFunc(row.OperatorNotes, func(n projectstate.OperatorNote) bool { return n.NoteID == noteID })
	if i < 0 {
		return false
	}
	rearmed := row.OperatorNotes[i].RecordedAt
	for _, r := range row.Reviews {
		decided, err := time.Parse(time.RFC3339Nano, r.DecidedAt)
		if string(r.TaskID) == gate && r.Outcome == projectstate.RoundPassed && err == nil && decided.After(rearmed) {
			return true
		}
	}
	return false
}

// escalateUpstreamDefect records the attempt and holds it for the operator.
func (wf *csWorkflows) escalateUpstreamDefect(ctx workflow.Context, tc taskContext, attemptID, detail string) (producedSubject, error) {
	subject := producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, Detail: detail}
	if err := wf.recordTaskAttempt(ctx, tc.In, tc.Task, tc, subject, tc.State); err != nil {
		return subject, err
	}
	subject.AttemptRecorded = true
	return wf.escalateRecordedUpstream(ctx, tc, subject, "")
}

// escalateRecordedUpstream holds an already-recorded attempt for the operator: a retry
// re-dispatches the draft, a skip exits the activity skipped, and a window that closes with no
// answer is the escalation's own timeout. It is the variance machinery's escalation, because the
// failed attempt on the ledger is exactly what an operator's override names.
func (wf *csWorkflows) escalateRecordedUpstream(ctx workflow.Context, tc taskContext, subject producedSubject, reason string) (producedSubject, error) {
	detail := subject.Detail
	if reason != "" {
		detail += " — held for the operator: " + reason
	}
	verdict, held, err := wf.escalateTaskVariance(ctx, tc, detail, nil)
	wf.reofferDeferred(ctx, tc, held)
	if err != nil {
		return subject, err
	}
	switch verdict {
	case varianceRedispatch:
		subject.UpstreamRedraft = true
		return subject, nil
	case varianceSkipped:
		exited, gerr := wf.constructionGaveUp(ctx, tc, nil, projectstate.ActivityOutcomeSkipped, projectstate.FailureReasonUnknown, "")
		return exited, gerr
	case varianceEscalationTimedOut, varianceNoProgress, varianceSentBack:
	}
	return wf.constructionGaveUp(ctx, tc, nil, projectstate.ActivityOutcomeUnknown, projectstate.EscalationTimedOut,
		"escalation timed out: no operator override within the escalation-wait window (underlying: "+detail+")")
}

// rearmUpstream re-arms this activity's exited row before its walk opens it, when the walk was
// started by a downstream report. The requeue note it records is the round trip's ledger entry:
// keyed by the reporting attempt, so a retry converges on it, and carrying the note.
func (wf *csWorkflows) rearmUpstream(ctx workflow.Context, in deliveryActivityInput) error {
	if in.Upstream == nil {
		return nil
	}
	note := projectstate.OperatorNoteInput{
		NoteID: upstreamNoteID(in.ActivityID, in.Upstream.ReporterAttemptID),
		Kind:   projectstate.NoteRequeue, Gate: upstreamDefectNoteGate, Text: in.Upstream.Note,
	}
	for attempt := 0; ; attempt++ {
		row, err := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(in.ProjectID), string(in.ActivityID))
		if err != nil {
			return err
		}
		if slices.ContainsFunc(row.OperatorNotes, func(n projectstate.OperatorNote) bool { return n.NoteID == note.NoteID }) {
			return nil
		}
		_, err = wf.Acts.ActivityExecutionRecordOperatorNote(ctx, projectstate.ProjectID(in.ProjectID), row.Version,
			string(in.ActivityID), note, "", projectstate.RepoCredential{})
		if err == nil || !isConflict(err) || attempt+1 >= maxMutateConflictAttempts {
			return err
		}
	}
}

// ---------------------------------------------------------------------------
// THE ROUTE FROM A TEST PLAN TO THE OWNER OF WHAT BLOCKS IT (SPEC §9)
//
// A test-plan task whose plan the design keeps from being written honestly reports a plan blocker
// (reportPlanBlocker). The verb admits the report only if it is true — every finding it names is a
// finding of a fresh run, and none of that run nor of the offered plan is the plan's own — and stamps
// each finding's route by its owner (projectstate.RouteByOwner). This section reads the admitted report
// of a red attempt and routes it instead of spending the variance budget on it:
//
//   - the reporting component's own detailed design: the stp's own send-back route (sendsBackTo), the
//     plan-defect machinery's system round on that gate, the stp held until it passes again;
//   - another component's detailed design: that component's activity is re-opened at its design
//     review and this task is parked, not failed, until the review passes again (the upstream round);
//   - the architecture or the use cases: the upstream round on their design-rail gate, exactly as a
//     write refusal one committed slot owns is routed;
//   - a platform gap: the activity stops with the gate's platformGap cause, no attempt is spent, and
//     the verb has already filed the platform defect.
//
// One report names one route: the most upstream owner goes first, because amending it may change what
// a nearer owner must do, and the re-dispatched stp reports whatever still blocks it.
// ---------------------------------------------------------------------------

// changePlanBlockerRoute fences the route: a history recorded before it never read the branch for a
// plan blocker. Deploying it needs a workflow drain.
const changePlanBlockerRoute = "tpr57-plan-blocker-route"

// admittedPlanBlocker is one attempt's admitted report, resolved to the one route it takes.
type admittedPlanBlocker struct {
	route projectstate.OwnerRoute
	note  string
}

// judgePlanBlocker reads what a red attempt of a test-plan task reported and remembers its route for
// the loop. A platform gap's attempt is the gate's (platformGap), so it never reads as the agent's.
func (wf *csWorkflows) judgePlanBlocker(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation,
) csPipelineObservation {
	delete(tc.State.planBlockers, tc.Task.ID)
	if obs.Phase == PipelineSucceeded || !projectstate.IsTestPlanTask(tc.Task) ||
		workflow.GetVersion(ctx, changePlanBlockerRoute, workflow.DefaultVersion, 1) < 1 {
		return obs
	}
	proj, err := wf.readActivityBranchProject(ctx, tc.In)
	if err != nil {
		workflow.GetLogger(ctx).Error("delivery.planBlocker.unreadable; an ordinary red",
			"activityId", tc.In.ActivityID, "taskId", tc.Task.ID, "err", err.Error())
		return obs
	}
	reports := planBlockersAt(&proj, string(tc.In.ActivityID), attemptID)
	if len(reports) == 0 {
		return obs
	}
	if v := workflow.GetVersion(ctx, changePlanBlockerReadmit, workflow.DefaultVersion, 2); v >= 1 {
		offered := workflow.GetVersion(ctx, changePlanBlockerOfferedPlan, workflow.DefaultVersion, 1) >= 1
		var refusal string
		if reports, refusal = wf.readmitPlanBlockers(ctx, tc, proj, reports, v >= 2, offered); refusal != "" {
			workflow.GetLogger(ctx).Warn("delivery.planBlocker.refused", "activityId", tc.In.ActivityID,
				"taskId", tc.Task.ID, "attemptId", attemptID, "reason", refusal)
			obs.Diagnostic += " (the plan blocker report was refused: " + refusal + ")"
			return obs
		}
	}
	if escalated, ok := wf.escalateDispute(ctx, tc, attemptID, obs, reports); ok {
		return escalated
	}
	route, ok := primaryBlockerRoute(reports)
	if !ok {
		obs.Diagnostic += " (the plan blocker report was refused: a finding it names carries no route)"
		return obs
	}
	note := planBlockerNote(string(tc.In.ActivityID), tc.Task.ID, attemptID, reports, route)
	if tc.State.planBlockers == nil {
		tc.State.planBlockers = map[string]admittedPlanBlocker{}
	}
	tc.State.planBlockers[tc.Task.ID] = admittedPlanBlocker{route: route, note: note}
	if stop, isStop := route.(*projectstate.PlatformStop); isStop {
		obs.Cause = &agenticjob.PlatformGapCause{Capability: stop.Capability}
	}
	obs.Diagnostic += " (" + note + ")"
	return obs
}

// changePlanBlockerReadmit fences the Manager's own admission of a plan blocker: a history recorded
// before it acted on the route the branch document stamped. Version 2 admits over main overlaid with
// the component's own work (projectstate.OverlayOwn) instead of over the branch document whole.
const changePlanBlockerReadmit = "tpr57-plan-blocker-readmit"

// changePlanBlockerOfferedPlan fences the re-admission over the plan each report offered
// (PlanBlockerReport.Plan, final-review A4): a history recorded before it re-admitted over the overlay
// alone, which lacks the blocked plan, so a finding located only in the plan was refused. Deploying it
// needs a workflow drain.
const changePlanBlockerOfferedPlan = "tpr-final-plan-blocker-offered-plan"

// planBlockerReadmission is the local activity's answer: the reports as the gates admit them now, or
// why they are refused. A refusal is a result, never the activity's error, so it is not retried.
type planBlockerReadmission struct {
	Reports []projectstate.PlanBlockerReport
	Refusal string
}

// readmitPlanBlockers holds the reports the branch carries to the gates again, the way
// AdmitPlanDefects and AdmitUpstreamDefects re-admit theirs: the branch document is the job's to
// write (its edit scope reaches .aiarch/state), so an entry the verb never admitted, or a route it never
// stamped, must not steer the walk. Every named finding is re-derived from validate.Run over the
// document and routed again by its owner (projectstate.AdmitPlanBlocker, the verb's own admission); a
// finding that is not a current in-scope Error finding refuses the report.
//
// The document is MAIN overlaid with only this component's own contracts, plans and UI designs from
// the branch (overlay; projectstate.OverlayOwn): the job may edit its branch copy of a peer's contract,
// the System or the use cases, and a finding raised only by such an edit must not re-open the clean
// artifact on main. The component's own design is judged as the branch holds it (SendBackToDesign
// re-opens the job's own activity). The run is heavy, so it is a LOCAL activity (the workflow's own
// seam, as Tier 1 admission is), over the documents the recorded reads returned.
//
// With offered, each report is re-admitted over that document with the plan it offered filed under its
// contract (readmitPlanBlockersOverOfferedLocal): the blocked plan was never recorded, so the document
// lacks it, and a finding located only in the plan (a platform gap over the fill) is raised only with
// it in.
func (wf *csWorkflows) readmitPlanBlockers(
	ctx workflow.Context, tc taskContext, branch projectstate.Project, reports []projectstate.PlanBlockerReport, overlay, offered bool,
) ([]projectstate.PlanBlockerReport, string) {
	doc := branch
	if overlay {
		main, err := wf.readProject(ctx, tc.In.ProjectID)
		if err != nil {
			return nil, "the committed project could not be read: " + err.Error()
		}
		doc = projectstate.OverlayOwn(main, branch, tc.In.Activity.ComponentID)
	}
	raw, err := projectstate.EncodeProjectJSON(doc)
	if err != nil {
		return nil, "the admission document does not encode: " + err.Error()
	}
	lctx := workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout: tier1AdmissionTimeout,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumAttempts: 3},
	})
	var got planBlockerReadmission
	local := wf.readmitPlanBlockersLocal
	if offered {
		local = wf.readmitPlanBlockersOverOfferedLocal
	}
	if err := workflow.ExecuteLocalActivity(lctx, local, raw, tc.In.Activity.ComponentID, reports).Get(ctx, &got); err != nil {
		return nil, "the gates could not be run: " + err.Error()
	}
	return got.Reports, got.Refusal
}

// readmitPlanBlockersOverOfferedLocal is readmitPlanBlockersLocal with each report admitted over raw with
// the plan it offered filed under its contract (projectstate.WithPlan, as the verb admitted it). A report
// that offered no plan (filed before the report carried one) is admitted over raw as it is.
func (wf *csWorkflows) readmitPlanBlockersOverOfferedLocal(
	ctx context.Context, raw []byte, componentID string, reports []projectstate.PlanBlockerReport,
) (planBlockerReadmission, error) {
	out := make([]projectstate.PlanBlockerReport, 0, len(reports))
	for _, r := range reports {
		doc := raw
		if r.Plan != nil && len(*r.Plan) > 0 {
			withPlan, err := projectstate.WithPlan(raw, r.Contract, *r.Plan)
			if err != nil {
				return planBlockerReadmission{Refusal: r.Contract + ": the offered plan cannot be filed: " + err.Error()}, nil
			}
			doc = withPlan
		}
		got, err := wf.readmitPlanBlockersLocal(ctx, doc, componentID, []projectstate.PlanBlockerReport{r})
		if err != nil || got.Refusal != "" {
			return got, err
		}
		// The plan was needed only here: the result is recorded in the workflow's history, and the
		// route and the note the walk acts on never read it.
		for _, a := range got.Reports {
			a.Plan = nil
			out = append(out, a)
		}
	}
	return planBlockerReadmission{Reports: out}, nil
}

// readmitPlanBlockersLocal is readmitPlanBlockers' local activity: each report's findings replaced by
// the ones the gates admit over raw, with the routes their owners earn, under the options the verb
// admitted them with (projectstate.GateValidateOptions) and the document's rule waivers read today.
func (wf *csWorkflows) readmitPlanBlockersLocal(
	_ context.Context, raw []byte, componentID string, reports []projectstate.PlanBlockerReport,
) (planBlockerReadmission, error) {
	out := make([]projectstate.PlanBlockerReport, 0, len(reports))
	for _, r := range reports {
		refs := make([]string, 0, len(r.Findings))
		for _, f := range r.Findings {
			refs = append(refs, f.Ref)
		}
		// A no-honest-fill claim is judged again as the verb judged it, with the report's dispute (RUN-050 F3).
		claim := projectstate.PlanBlockerClaim{Activity: r.Activity}
		if r.Dispute != nil {
			claim.Dispute = *r.Dispute
		}
		admitted, err := projectstate.AdmitPlanBlocker(raw, projectstate.GateValidateOptions(), time.Now().UTC(), componentID, r.Contract, refs, claim)
		if err != nil {
			return planBlockerReadmission{Refusal: r.Contract + ": " + err.Error()}, nil
		}
		r.Findings = admitted
		out = append(out, r)
	}
	return planBlockerReadmission{Reports: out}, nil
}

// planBlockersAt is the reports the activity's attempt filed, in the order they were filed.
func planBlockersAt(p *projectstate.Project, activity, attemptID string) []projectstate.PlanBlockerReport {
	if p.TestingState == nil {
		return nil
	}
	var out []projectstate.PlanBlockerReport
	for _, r := range p.TestingState.PlanBlockers {
		if r.Activity == activity && r.Revision == attemptID {
			out = append(out, r)
		}
	}
	return out
}

// primaryBlockerRoute is the one route the reports take: the most upstream owner's, ties broken by
// the order the findings were named. ok is false when a finding carries no route.
func primaryBlockerRoute(reports []projectstate.PlanBlockerReport) (projectstate.OwnerRoute, bool) {
	var best projectstate.OwnerRoute
	bestRank := -1
	for _, r := range reports {
		for _, f := range r.Findings {
			if f.Route == nil {
				return nil, false
			}
			if rank := blockerRouteRank(f.Route); bestRank < 0 || rank < bestRank {
				best, bestRank = f.Route, rank
			}
		}
	}
	return best, bestRank >= 0
}

// blockerRouteRank orders the routes most upstream first: a platform gap stops everything, the use
// cases come before the System that realizes them, and another component's contract before this
// component's own design, which is built against it.
func blockerRouteRank(r projectstate.OwnerRoute) int {
	switch v := r.(type) {
	case *projectstate.PlatformStop:
		return 0
	case *projectstate.UpstreamDefectRoute:
		if v.Gate == projectstate.ReviewGateOf(mustLifecycle(projectstate.ActivityTypeRequirements), "CoreUseCases") {
			return 1
		}
		return 2
	case *projectstate.ReopenPeerDesign:
		return 3
	case *projectstate.SendBackToDesign:
		return 4
	}
	return 5 // unreachable: the switch is exhaustive over the sealed sum (gochecksumtype)
}

// mustLifecycle is the method assets' lifecycle of an activity type with no variant, or an empty one.
func mustLifecycle(typ projectstate.ActivityType) methodassets.Lifecycle {
	lc, _ := methodassets.LifecycleFor(projectstate.LifecycleKeyFor(typ, projectstate.TestVariantNone))
	return lc
}

// sameRoute reports whether two routes send work to the same owner.
func sameRoute(a, b projectstate.OwnerRoute) bool {
	if a == nil || b == nil || a.Kind() != b.Kind() {
		return false
	}
	switch v := a.(type) {
	case *projectstate.SendBackToDesign:
		return v.Component == b.(*projectstate.SendBackToDesign).Component
	case *projectstate.ReopenPeerDesign:
		return v.Component == b.(*projectstate.ReopenPeerDesign).Component
	case *projectstate.UpstreamDefectRoute:
		return v.Gate == b.(*projectstate.UpstreamDefectRoute).Gate
	case *projectstate.PlatformStop:
		return v.Capability == b.(*projectstate.PlatformStop).Capability
	}
	return false // unreachable: the switch is exhaustive over the sealed sum (gochecksumtype)
}

// planBlockerNote is what the owner's amendment is sent back with: the findings it owns, each with
// its typed remedies, the test engineer's rationale and the behavior the amendment must keep. The
// marker dedups it on a review thread.
func planBlockerNote(activity, task, attemptID string, reports []projectstate.PlanBlockerReport, route projectstate.OwnerRoute) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The %s test plan (%s) cannot be written honestly: findings you own block it, and no plan can clear them:", activity, task)
	var rationale []string
	for _, r := range reports {
		for _, f := range r.Findings {
			if sameRoute(f.Route, route) {
				fmt.Fprintf(&b, " %s;", f.Message)
			}
		}
		rationale = append(rationale, r.Rationale)
	}
	fmt.Fprintf(&b, " Rationale (%s): %s", strings.Join(reportedBlockerContracts(reports), ", "), strings.Join(rationale, " "))
	b.WriteString(" Amend so these findings clear, keeping the user-visible behavior; the test plan is re-dispatched once the amendment passes its review.")
	fmt.Fprintf(&b, " [plan blocker %s]", attemptID)
	return b.String()
}

// reportedBlockerContracts is the contracts the reports name, sorted and once each.
func reportedBlockerContracts(reports []projectstate.PlanBlockerReport) []string {
	var out []string
	for _, r := range reports {
		out = append(out, r.Contract)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// endOnPlanBlocker ends the construction loop on an attempt whose plan blocker was admitted: the
// route decides, and no attempt is spent on it. ended is false when the attempt reported none.
func (wf *csWorkflows) endOnPlanBlocker(
	ctx workflow.Context, tc taskContext, deferred []routedSignal, attemptID string, obs csPipelineObservation,
) (subject producedSubject, ended bool, err error) {
	adm, ok := tc.State.planBlockers[tc.Task.ID]
	if !ok {
		return producedSubject{}, false, nil
	}
	wf.reofferDeferred(ctx, tc, deferred)
	switch r := adm.route.(type) {
	case *projectstate.PlatformStop:
		subject, err = wf.blockerGaveUp(ctx, tc, attemptID, obs, projectstate.PlatformGap,
			"platform gap: the harness lacks "+r.Capability+", so the test plan cannot be written; a platform defect was filed and no attempt was spent ("+adm.note+")")
	case *projectstate.SendBackToDesign:
		subject, err = wf.sendBlockerBack(ctx, tc, attemptID, obs, adm)
	case *projectstate.ReopenPeerDesign, *projectstate.UpstreamDefectRoute:
		subject, err = wf.holdBlockerUpstream(ctx, tc, attemptID, obs, adm)
	}
	return subject, true, err
}

// blockerGaveUp ends the activity on a plan blocker no route can serve, citing the attempt.
func (wf *csWorkflows) blockerGaveUp(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, reason projectstate.FailureReason, detail string,
) (producedSubject, error) {
	subject, err := wf.constructionGaveUp(ctx, tc, nil, projectstate.ActivityOutcomeUnknown, reason, detail)
	subject.AttemptID, subject.EpisodeID, subject.AttemptRecorded = attemptID, episodeIDOf(obs), true
	return subject, err
}

// sendBlockerBack sends the plan blocker back through the stp's own send-back route: the Engine bounds
// the round trips on that gate as it does a plan defect's, and the walk holds the stp until the gate
// passes again (runTask, settleHeldTasks).
func (wf *csWorkflows) sendBlockerBack(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, adm admittedPlanBlocker,
) (producedSubject, error) {
	if tc.Task.SendsBackTo == "" {
		return wf.blockerGaveUp(ctx, tc, attemptID, obs, projectstate.UpstreamDesignDefect,
			"the test plan is blocked by its own component's detailed design, and task "+tc.Task.ID+" declares no route back to it: "+adm.note)
	}
	row, err := wf.Acts.ActivityExecutionReadActivityExecution(ctx, projectstate.ProjectID(tc.In.ProjectID), string(tc.In.ActivityID))
	if err != nil {
		return wf.blockerGaveUp(ctx, tc, attemptID, obs, projectstate.UpstreamDesignDefect,
			"the ledger could not be read to send the plan blocker back: "+err.Error())
	}
	trips := planDefectTrips(row, tc.Task.SendsBackTo)
	directive, derr := wf.Intervention.DecideOnVariance(fweng.Context{Context: context.Background()},
		intervention.ConstructionVariance{
			ProjectID:    intervention.ProjectID(tc.In.ActivityID),
			ActivityID:   intervention.ActivityID(tc.In.ActivityID),
			Kind:         intervention.PlanDefectReported,
			AttemptCount: trips,
			Policy:       wf.InterventionPolicy,
		})
	if derr != nil {
		return producedSubject{}, fwmanager.MapError(derr)
	}
	if directive != intervention.VarianceSendBack {
		return wf.blockerGaveUp(ctx, tc, attemptID, obs, projectstate.VarianceExhausted,
			"the detailed design was sent back "+strconv.FormatInt(trips, 10)+" times and the test plan is still blocked: "+adm.note)
	}
	tc.State.variance = nil
	tc.State.stage = StageDispatching
	return producedSubject{AttemptID: attemptID, Outcome: projectstate.OutcomeFailed,
		Detail: dispatchJobFailedDetail(jobLabelConstruction, tc.Task.ID, obs), EpisodeID: episodeIDOf(obs),
		AttemptRecorded: true, PlanDefectSentBack: true, PlanDefectNote: adm.note}, nil
}

// holdBlockerUpstream re-opens the gate the blocker's owner is judged at, on another activity, and
// parks this task until it passes again: the upstream round a write refusal takes.
func (wf *csWorkflows) holdBlockerUpstream(
	ctx workflow.Context, tc taskContext, attemptID string, obs csPipelineObservation, adm admittedPlanBlocker,
) (producedSubject, error) {
	notRouted := func(reason string) (producedSubject, error) {
		return wf.blockerGaveUp(ctx, tc, attemptID, obs, projectstate.UpstreamDesignDefect,
			"the test plan is blocked by a design it cannot amend; not routed: "+reason+" ("+adm.note+")")
	}
	if halt := wf.pumpHaltedBeforeDispatch(ctx, tc); halt != nil {
		return notRouted("the project pump halted on " + string(halt.HaltedOn))
	}
	main, err := wf.readProject(ctx, tc.In.ProjectID)
	if err != nil {
		return notRouted("the committed project could not be read: " + err.Error())
	}
	up, reason := blockerUpstreamAdmission(&main, string(tc.In.ActivityID), tc.Task, attemptID, adm)
	if up == nil {
		return notRouted(reason)
	}
	directive, derr := wf.Intervention.DecideOnVariance(fweng.Context{Context: context.Background()},
		intervention.ConstructionVariance{
			ProjectID:    intervention.ProjectID(tc.In.ActivityID),
			ActivityID:   intervention.ActivityID(tc.In.ActivityID),
			Kind:         intervention.UpstreamDefectReported,
			AttemptCount: up.trips,
			Policy:       wf.InterventionPolicy,
		})
	if derr != nil {
		return notRouted("the variance policy could not be asked: " + fwmanager.MapError(derr).Error())
	}
	if directive != intervention.VarianceSendBack {
		return notRouted("the variance policy does not send it back")
	}
	subject := producedSubject{
		AttemptID: attemptID, Outcome: projectstate.OutcomeFailed, EpisodeID: episodeIDOf(obs), AttemptRecorded: true,
		Detail: "the test plan is blocked; parked behind " + string(up.target) + "." + up.route.Gate + ": " + up.note,
	}
	return wf.holdForUpstreamRound(ctx, tc, attemptID, subject, *up)
}

// blockerUpstreamAdmission resolves a peer-design or upstream route to its round, pure over main, or
// says why it cannot be one.
func blockerUpstreamAdmission(
	main *projectstate.Project, activity string, task methodassets.LifecycleTask, attemptID string, adm admittedPlanBlocker,
) (*upstreamAdmission, string) {
	marker := "[plan blocker " + attemptID + "]"
	switch r := adm.route.(type) {
	case *projectstate.ReopenPeerDesign:
		return peerDesignAdmission(main, activity, task, attemptID, r.Component, r.Park, adm.note, marker)
	case *projectstate.UpstreamDefectRoute:
		for _, kind := range []projectstate.ArtifactKind{projectstate.KindCoreUseCases, projectstate.KindSystem} {
			if routes := gatesJudging(kind); len(routes) == 1 && routes[0].Gate == r.Gate {
				return slotAdmission(main, activity, task, attemptID, kind, adm.note, marker)
			}
		}
		return nil, "no design slot is judged at " + r.Gate
	case *projectstate.SendBackToDesign, *projectstate.PlatformStop:
	}
	return nil, "the route " + string(adm.route.Kind()) + " is not an upstream round"
}

// ===========================================================================
// THE VENUE READERS (moved here from deliverymanager.go: each takes a workflow.Context,
// which is the file-layout rule R-C — a context-taker goes beside the child). They resolve
// a project's repo through the rail's ProjectRepo verb and derive the construction dispatch
// target and the PR-rail lifecycle from the answer.
// ===========================================================================

// constructRepoTarget resolves the per-project construction venue: it asks the rail's
// ProjectRepo verb (projectRepo) and DECODES the opaque RepoRef into the RA's
// infrastructure-neutral RepoTarget{Owner,Name} + the construct workflow file. An
// unwired/unresolving rail yields a ZERO RepoTarget + empty workflow file, so submitPipeline leaves the contract
// fields zero and the RA falls back to the configured central construction repo (the
// pre-B5 legacy behavior, preserved for unresolvable projects). A malformed RepoRef
// surfaces the RA's ContractMisuse — decoded via sourcecontrol's own OwnerRepo accessor
// so the RepoRef encoding stays owned by sourceControlAccess (no encoding leak here).
func (wf *csWorkflows) constructRepoTarget(ctx workflow.Context, projectID ProjectID) (agenticjob.RepoTarget, string, error) {
	repoRef, ok := wf.projectRepo(ctx, projectID)
	if !ok {
		return agenticjob.RepoTarget{}, "", nil
	}
	// A GITLOCAL ref is not a construction venue (stage 4a fix round 1). Recognising it
	// here reproduces the pre-collapse nil resolver byte-for-byte (zero RepoTarget, empty
	// workflow file ⇒ the RA falls back to the configured central construction repo)
	// without splitting the dep back into two. railEnabled makes the same recognition, so on
	// a local boot the dispatch AND the rail lifecycle agree.
	if isGitLocalVenue(projectID, repoRef) {
		return agenticjob.RepoTarget{}, "", nil
	}
	owner, name, err := sourcecontrol.RepoRefOwnerRepo(repoRef)
	if err != nil {
		return agenticjob.RepoTarget{}, "", err
	}
	return agenticjob.RepoTarget{Owner: owner, Name: name}, constructWorkflowFileName, nil
}

// gitEnabled reports whether the git-forward slice is wired AND a repo resolves for
// this project. When false the spine runs unchanged (the live Postgres-store
// composition that predates the GitStore).
//
// The PR-rail lifecycle is available for a project when its repo resolves to a PR-rail
// venue; the local profile's deterministic GitLocal ref is a filesystem venue, so there it
// reads rail-dormant and construction keeps its local-merge-job flow (railEnabled).
func (wf *csWorkflows) gitEnabled(ctx workflow.Context, projectID ProjectID) (sourcecontrol.RepoRef, bool) {
	if wf.GitStatus == nil {
		return sourcecontrol.RepoRef(""), false
	}
	ref, ok := wf.projectRepo(ctx, projectID)
	if !ok || isGitLocalVenue(projectID, ref) {
		return sourcecontrol.RepoRef(""), false
	}
	return ref, true
}

// projectRepo resolves the project's repo through the rail's ProjectRepo verb, reached as
// the generated activity like every other RA op. ok=false is "this project has no venue":
// no rail bound, a project the rail cannot resolve (logged, as the closure's catalog-miss
// arm did), or a rail that reports no repo. It is the csWorkflows' ONE reader of the venue.
func (wf *csWorkflows) projectRepo(ctx workflow.Context, projectID ProjectID) (sourcecontrol.RepoRef, bool) {
	if !wf.RailWired {
		return sourcecontrol.RepoRef(""), false
	}
	info, err := wf.Acts.RailProjectRepo(ctx, sourcecontrol.ProjectID(projectID))
	if err != nil {
		workflow.GetLogger(ctx).Warn("could not resolve the project's repo; rail dormant for this project",
			"projectID", string(projectID), "err", err)
		return sourcecontrol.RepoRef(""), false
	}
	return info.Repo, info.Found
}

// railEnabled reports whether the PR-rail LIFECYCLE is available for construction ON THIS
// PROJECT. A rail dep alone is not enough: the local profile binds the GitLocal
// sourceControlAccess AND resolves every project to the deterministic GitLocal RepoRef,
// which is a filesystem venue, not a PR-rail one. Construction keeps its local-merge-job
// flow there, so such a boot must read as rail-dormant here or runLocalMergeStep would skip
// and nothing would merge local activity branches (it would also mint a rail credential
// in the construction history). The two non-local arms keep their pre-collapse verdicts:
//
//   - a GitLocal ref (the local profile): dormant, so the local merge job owns the merge.
//   - a rail that MISSES for this project (a catalog with no repo for it): enabled. The
//     lifecycle is dormant for that project anyway (gitEnabled needs an actual ref), and
//     the local merge must NOT substitute for it on a PR-rail boot.
//   - no rail bound: dormant.
func (wf *csWorkflows) railEnabled(ctx workflow.Context, projectID ProjectID) bool {
	if !wf.RailWired {
		return false
	}
	ref, ok := wf.projectRepo(ctx, projectID)
	return !ok || !isGitLocalVenue(projectID, ref)
}

// ---------------------------------------------------------------------------
// STALE TEST PLANS ACROSS ACTIVITIES (test-plan redesign Task 6.11, fix rounds 2-3)
//
// A recorded plan fills one form of its contract. A design amendment that changes the form (the
// component's own, or a Manager's that re-derives its machine clients' contracts) leaves the plan
// stale: its holes no longer match. The state tool's write gate lets the amendment through
// (aiarch-state-mcp applyStalePlanDowngrades) on the promise that the plan's re-fill is owed by a
// restaged stp. The walk keeps that promise:
//
//   - its own plan, at EVERY dispatch of a task scheduled after the plan's review (construction,
//     integration, testing): the branch is refreshed from main, and a plan it holds stale
//     (projectstate.StaleForms, through designSessionAccess.ReadStalePlansOnBranch) re-opens the stp/stpReview pair at the
//     next revision, so the plan is re-filled before anything is built or run against it. A seeded
//     first pass takes the same check, and so does a walk running when a peer's amendment lands on
//     main. One restage per form owed: no loop on an stp that passes without re-filling;
//   - a peer's plan, finished: when this activity's design review passes, a plan its branch makes stale
//     that main does not belongs to another activity, and a finished one would keep a pass built on the
//     old form, so the walk refuses to go on (the 5.5 posture: refuse rather than silently invalidate
//     finished work; the operator decides);
//   - a peer's plan, unfinished: once this activity's work LANDS on main (the end of finalizeWalk),
//     every plan main holds stale whose activity is unfinished is re-opened at its plan review through
//     the child walk the scope-change rail starts. Not before: re-filled earlier, it would fill the old
//     form main still derives.
//
// changeStalePlanRestage fences all three: a history recorded before it never read for stale plans.
// Deploying it needs a workflow drain.
// ---------------------------------------------------------------------------

// changeStalePlanRestage is the version marker of the stale-plan restage.
const changeStalePlanRestage = "tpr611-stale-plan-restage"

// planReviewOf is the review task that judges the lifecycle's test plan (stpReview), "" for none.
func planReviewOf(lc methodassets.Lifecycle) string {
	for _, d := range lc.Tasks {
		if !projectstate.IsTestPlanTask(d) {
			continue
		}
		for _, r := range lc.Tasks {
			if r.Kind == methodassets.LifecycleTaskReview && r.Reviews == d.ID {
				return r.ID
			}
		}
	}
	return ""
}

// restageOwnStalePlan re-opens the plan's review pair when a task scheduled after it is ready to
// dispatch and the activity's own plan is stale on its branch, read right after the branch is
// refreshed from main: a design that landed on main since the plan passed (a peer's amendment) is the
// branch's too. It runs on EVERY such dispatch, not once.
//
// restaged holds what the walk already restaged, keyed by plan and the digest of the form it owed
// ("<plan>@<digest>"). A plan still stale against a form it was restaged for means the restaged stp
// passed without re-filling it: its gate (rule:tp, at full severity) is the plan's authority, so the
// walk logs it and goes on rather than restage the same form again. A plan stale against a NEW form
// (main moved again) is restaged again. That is the bound: one restage per form.
//
// A refused refresh skips the check: the dispatch's own refresh is refused the same way and holds the
// task for the operator.
func (wf *csWorkflows) restageOwnStalePlan(
	ctx workflow.Context, in deliveryActivityInput, lc methodassets.Lifecycle, ws *walkState, restaged map[string]bool,
) error {
	review := planReviewOf(lc)
	if review == "" || ws.byTask[review] != walkTaskPassed {
		return nil
	}
	if !slices.ContainsFunc(readyTasks(lc, ws), func(t methodassets.LifecycleTask) bool {
		return slices.Contains(scheduledAfter(t), review)
	}) {
		return nil
	}
	if workflow.GetVersion(ctx, changeStalePlanRestage, workflow.DefaultVersion, 1) < 1 {
		return nil
	}
	refreshed, err := wf.refreshActivityBranch(ctx, in)
	if err != nil {
		return err
	}
	if refreshed.RefreshRefused {
		return nil
	}
	stale, err := wf.ownStalePlans(ctx, in)
	if err != nil {
		return err
	}
	var owed []string
	for _, k := range slices.Sorted(maps.Keys(stale)) {
		if key := k + "@" + stale[k]; !restaged[key] {
			owed = append(owed, key)
		}
	}
	if len(owed) == 0 {
		if len(stale) > 0 {
			workflow.GetLogger(ctx).Warn("delivery.stalePlan.stillStale", "activityId", in.ActivityID,
				"plans", strings.Join(slices.Sorted(maps.Keys(stale)), ","))
		}
		return nil
	}
	for _, key := range owed {
		restaged[key] = true
	}
	workflow.GetLogger(ctx).Info("delivery.stalePlan.restaged", "activityId", in.ActivityID, "plans", strings.Join(owed, ","))
	reopenJudgedPair(lc, ws, review, restageOnReopen(ctx))
	return nil
}

// peerPlanRefusal is the refusal of a design that makes a FINISHED activity's plan stale: every plan
// the branch makes stale that main does not (the amendment's own effect) belongs to another activity,
// and a finished one would keep a pass built on the old form, so the walk refuses to go on (the 5.5
// posture: refuse rather than silently invalidate finished work; the operator decides). "" when no
// finished activity's plan goes stale. The unfinished ones are re-opened once the design lands on
// main (restageStalePlansOnMain), not here: re-filled now, they would fill the old form main still
// derives.
//
// already and stale are the plans stale on main and on the branch (readStalePlans' Plans), each
// judged on the version of the document passed beside it (judgedRead).
func peerPlanRefusal(main, branch *projectstate.Project, already, stale map[string]string, componentID string) string {
	own := projectstate.ComponentContracts(branch, componentID)
	for _, c := range slices.Sorted(maps.Keys(stale)) {
		if _, was := already[c]; slices.Contains(own, c) || was {
			continue
		}
		target, reason := planActivity(main, c)
		if reason != "" {
			return "plan " + c + " goes stale: " + reason
		}
		if target != "" && activityFinished(main, target) {
			return "this design makes the test plan of " + c + " stale, and activity " + string(target) +
				" already passed against the old form: re-opening it would leave its pass stale, so the amendment is held for the operator"
		}
	}
	return ""
}

// activityFinished: target's row on main is done.
func activityFinished(main *projectstate.Project, target ActivityID) bool {
	row, held := main.ActivityExecution[string(target)]
	return held && projectstate.CoarsePhaseFor(row, nil) == projectstate.ActivityConstructionDone
}

// planActivity is the activity that drafts plan c: the acceptance plan's (the activity whose lifecycle
// is the acceptance test plan's), else the one building the component owning contract c. "" with no
// reason when no activity of the committed list drafts the acceptance plan.
func planActivity(main *projectstate.Project, c string) (ActivityID, string) {
	if c != testplan.AcceptanceKey {
		sc, ok := main.ServiceContracts[c]
		if !ok {
			return "", "main records no contract " + c
		}
		return contractActivity(main, c, sc)
	}
	_, list, ok := committedPlanInputs(*main)
	if !ok {
		return "", ""
	}
	for _, a := range list.Activities {
		if _, variant, err := projectstate.ClassifyActivity(a.Name, a.WorkerClass, false, ""); err == nil && variant == projectstate.TestVariantAcceptancePlan {
			return ActivityID(a.Name), ""
		}
	}
	return "", ""
}

// refusePeerStalePlans runs peerPlanRefusal when this activity's design review has passed: a refusal
// is returned, and the walk fails for the operator.
func (wf *csWorkflows) refusePeerStalePlans(ctx workflow.Context, in deliveryActivityInput) error {
	if workflow.GetVersion(ctx, changeStalePlanRestage, workflow.DefaultVersion, 1) < 1 {
		return nil
	}
	var main, branch projectstate.Project
	var already, stale projectstate.StalePlanDigests
	var err error
	if workflow.GetVersion(ctx, changeStaleReadJudged, workflow.DefaultVersion, 1) < 1 {
		// A history recorded before the judged read: its four reads, in their order then.
		if main, err = wf.readProject(ctx, in.ProjectID); err != nil {
			return err
		}
		if branch, err = wf.readActivityBranchProject(ctx, in); err != nil {
			return err
		}
		if already, err = wf.readStalePlans(ctx, in.ProjectID, ""); err != nil {
			return err
		}
		if stale, err = wf.readActivityBranchStalePlans(ctx, in); err != nil {
			return err
		}
	} else {
		if main, already, err = wf.judgedMain(ctx, in.ProjectID); err != nil {
			return err
		}
		if branch, stale, err = wf.judgedActivityBranch(ctx, in); err != nil {
			return err
		}
	}
	if refused := peerPlanRefusal(&main, &branch, already.Plans, stale.Plans, in.Activity.ComponentID); refused != "" {
		return fmt.Errorf("%s", refused)
	}
	return nil
}

// stalePlanOwners is, of every plan stale on main (stale, readStalePlans' Plans), the unfinished activities
// that draft them (to re-open at their plan review) and the finished ones (a pass that now stands on an
// old form, which the operator must re-open), self excluded: this activity re-checked its own plan
// before each dispatch.
func stalePlanOwners(main *projectstate.Project, stale map[string]string, self ActivityID) (reopen, finished []ActivityID) {
	for _, c := range slices.Sorted(maps.Keys(stale)) {
		target, reason := planActivity(main, c)
		if reason != "" || target == "" || target == self {
			continue // no activity drafts it yet: its first draft fills the form main derives
		}
		if activityFinished(main, target) {
			if !slices.Contains(finished, target) {
				finished = append(finished, target)
			}
		} else if !slices.Contains(reopen, target) {
			reopen = append(reopen, target)
		}
	}
	return reopen, finished
}

// ownStalePlans is, of the plans stale on the activity's branch, its own component's (each to the
// digest of the form it owes).
func (wf *csWorkflows) ownStalePlans(ctx workflow.Context, in deliveryActivityInput) (map[string]string, error) {
	branch, all, err := wf.judgedActivityBranch(ctx, in)
	if err != nil {
		return nil, err
	}
	stale := map[string]string{}
	for _, c := range projectstate.ComponentContracts(&branch, in.Activity.ComponentID) {
		if owed, ok := all.Plans[c]; ok {
			stale[c] = owed
		}
	}
	return stale, nil
}

// readStalePlans is the plans stale in the document on branch ("" = main): designSessionAccess's own
// read, which derives their forms (the plain read's envelope carries no plans).
func (wf *csWorkflows) readStalePlans(ctx workflow.Context, projectID ProjectID, branch string) (projectstate.StalePlanDigests, error) {
	return wf.Acts.DesignSessionReadStalePlansOnBranch(ctx, projectstate.ProjectID(projectID), branch)
}

// readActivityBranchStalePlans is readStalePlans on the activity's branch, main when the branch holds
// no project state (as readActivityBranchProject reads it).
func (wf *csWorkflows) readActivityBranchStalePlans(ctx workflow.Context, in deliveryActivityInput) (projectstate.StalePlanDigests, error) {
	stale, err := wf.readStalePlans(ctx, in.ProjectID, activityBranchName(in.ActivityID))
	if err == nil || !isReadNotFound(err) {
		return stale, err
	}
	return wf.readStalePlans(ctx, in.ProjectID, "")
}

// changeStaleReadJudged versions the stale-plan reads (Task 6.15 A2.1): a history recorded before it
// read the document(s) first and their stale plans after, once, and on replay takes that path; every new
// execution reads through judgedRead (stale plans first, both again on a version mismatch). Its legacy
// activity results decode through StalePlanDigests' legacy wire form.
const changeStaleReadJudged = "tpr615-stale-read-judged"

// staleReadAttempts bounds the reads of a document and its stale plans that judgedRead makes before it
// gives up on a document that keeps moving between the two.
const staleReadAttempts = 3

// judgedRead is a document (read) and the plans stale in it (readStale), judged on that same version:
// the stale read names the version it judged, and when the document read is another (the branch moved
// between the two reads) both are read again, up to staleReadAttempts times. A caller never pairs one
// version's stale plans with another version's rows and contracts.
func judgedRead(ctx workflow.Context, where string, read func() (projectstate.Project, error), readStale func() (projectstate.StalePlanDigests, error)) (projectstate.Project, projectstate.StalePlanDigests, error) {
	if workflow.GetVersion(ctx, changeStaleReadJudged, workflow.DefaultVersion, 1) < 1 {
		// A history recorded before the judged read: the document, then its stale plans, once.
		p, err := read()
		if err != nil {
			return projectstate.Project{}, projectstate.StalePlanDigests{}, err
		}
		stale, err := readStale()
		return p, stale, err
	}
	var p projectstate.Project
	var stale projectstate.StalePlanDigests
	for range staleReadAttempts {
		var err error
		if stale, err = readStale(); err != nil {
			return projectstate.Project{}, projectstate.StalePlanDigests{}, err
		}
		if p, err = read(); err != nil {
			return projectstate.Project{}, projectstate.StalePlanDigests{}, err
		}
		if p.Version == stale.Version {
			return p, stale, nil
		}
		workflow.GetLogger(ctx).Info("delivery.stalePlan.reread", "where", where, "judged", stale.Version, "read", p.Version)
	}
	return projectstate.Project{}, projectstate.StalePlanDigests{}, fmt.Errorf("the stale plans of %s were judged on version %d but the document read was version %d, %d times: it keeps moving", where, stale.Version, p.Version, staleReadAttempts)
}

// judgedMain is main and the plans stale on it, judged on the same version (judgedRead).
func (wf *csWorkflows) judgedMain(ctx workflow.Context, projectID ProjectID) (projectstate.Project, projectstate.StalePlanDigests, error) {
	return judgedRead(ctx, "main",
		func() (projectstate.Project, error) { return wf.readProject(ctx, projectID) },
		func() (projectstate.StalePlanDigests, error) { return wf.readStalePlans(ctx, projectID, "") })
}

// judgedActivityBranch is the activity's branch (main when it holds no project state) and the plans
// stale on it, judged on the same version (judgedRead).
func (wf *csWorkflows) judgedActivityBranch(ctx workflow.Context, in deliveryActivityInput) (projectstate.Project, projectstate.StalePlanDigests, error) {
	return judgedRead(ctx, "the branch of "+string(in.ActivityID),
		func() (projectstate.Project, error) { return wf.readActivityBranchProject(ctx, in) },
		func() (projectstate.StalePlanDigests, error) { return wf.readActivityBranchStalePlans(ctx, in) })
}

// restageStalePlansOnMain runs once this activity's work has landed on main: every plan main now holds
// stale whose activity is unfinished is re-opened at its plan review, by a child walk the parent does
// not wait for. Its stp then refreshes from main and re-fills the NEW form. A peer already running
// refuses the start; it restages at its own next dispatch (restageOwnStalePlan), which reads the
// refreshed branch. A finished owner cannot be refused any more (the design merged): it is logged for
// the operator. Its failures are logged, not returned: the activity's work has landed.
func (wf *csWorkflows) restageStalePlansOnMain(ctx workflow.Context, in deliveryActivityInput) {
	if workflow.GetVersion(ctx, changeStalePlanRestage, workflow.DefaultVersion, 1) < 1 {
		return
	}
	log := workflow.GetLogger(ctx)
	main, stale, err := wf.judgedMain(ctx, in.ProjectID)
	if err != nil {
		log.Error("delivery.stalePlan.mainUnjudged", "activityId", in.ActivityID, "err", err.Error())
		return
	}
	reopen, finished := stalePlanOwners(&main, stale.Plans, in.ActivityID)
	for _, target := range finished {
		log.Warn("delivery.stalePlan.finishedPeerStale", "activityId", in.ActivityID, "target", target)
	}
	for _, target := range reopen {
		wf.reopenPeerPlanReview(ctx, in, main, target)
	}
}

// reopenPeerPlanReview starts target's walk re-opened at its plan review, abandoned to run on its own.
func (wf *csWorkflows) reopenPeerPlanReview(ctx workflow.Context, in deliveryActivityInput, main projectstate.Project, target ActivityID) {
	log := workflow.GetLogger(ctx)
	item, ok := committedActivityItem(main, string(target))
	if !ok {
		log.Warn("delivery.stalePlan.peerNotListed", "activityId", in.ActivityID, "target", target)
		return
	}
	sel := dispatchSelectionFor(main, string(target), item)
	lc, err := projectstate.ActivityLifecycle(&main, string(target))
	if sel.Verdict != verdictDispatch || err != nil || planReviewOf(lc) == "" {
		log.Warn("delivery.stalePlan.peerNotReopened", "activityId", in.ActivityID, "target", target, "reason", sel.BlockedReason)
		return
	}
	cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID:        deliveryActivityWorkflowID(in.ProjectID, target),
		ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_ABANDON,
	})
	note := "the design of " + string(in.ActivityID) + " changed the form of this activity's test plan: re-fill it (getTestPlanForm, checkTestPlan) and record it again"
	child := workflow.ExecuteChildWorkflow(cctx, executionKindDeliveryActivity, deliveryActivityInput{
		ProjectID: in.ProjectID, ActivityID: target, Activity: sel.Activity,
		Reopen: &redraftSignal{TaskID: planReviewOf(lc), Feedback: &ReviewFeedback{Notes: note}},
	})
	if err := child.GetChildWorkflowExecution().Get(ctx, nil); err != nil {
		// A running walk refuses the start: it restages at its own next dispatch.
		log.Warn("delivery.stalePlan.peerReopenNotStarted", "activityId", in.ActivityID, "target", target, "err", err.Error())
		return
	}
	log.Info("delivery.stalePlan.peerReopened", "activityId", in.ActivityID, "target", target)
}
