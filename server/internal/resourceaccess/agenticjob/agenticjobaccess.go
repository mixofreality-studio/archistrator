// Package agenticjob is the agenticJobAccess component of the
// ResourceAccess layer — the port over the construction-pipeline runtime that
// dispatches and observes agentic construction jobs (GitHub Actions realisation
// below; see agenticJobAccess.md).
package agenticjob

// actions.go is the GITHUB-ACTIONS-backed realisation of the
// AgenticJobAccess port (agenticJobAccess.md §6 infrastructure
// mapping) — the C-CP-R rework that swapped the construction-pipeline runtime from
// Argo Workflows on Kubernetes to the USER'S GitHub Actions (the 2026-06-09 pivot:
// the user's GitHub + Actions, no Argo). It REPLACES the former argo.go /
// argo_http_client.go.
//
// THE LOAD-BEARING LAYER RULE is unchanged from the frozen contract: this RA's
// PUBLIC surface (agenticjob.go) carries ZERO GitHub-Actions lexemes
// (workflow_dispatch, workflow_run, run id, ref, owner/repo) and imports NO
// Temporal. The two atomic, infrastructure-opaque business verbs — submit /
// observe one construction pipeline — are unchanged (cancel was deleted in dct4: no
// pause ever cancelled a running job). ALL GitHub-Actions
// vocabulary is confined to (a) the ghActionsClient seam below + its concrete
// realisation in actions_http_client.go, and (b) the github satellite
// (framework-go-infrastructure-github/actions.go). A GitHub-Actions type never
// crosses the port.
//
// §6 INFRA MAPPING AS BUILT (the table the frozen contract anticipated):
//   - submit  → resolve-then-workflow_dispatch (with the idempotency-token input),
//               then resolve the canonical run.
//   - observe → list/get the run, map status+conclusion → PipelineObservation.
//
// THE IDEMPOTENCY CONVERGENCE (the hard design point — the GitHub-Actions analog of
// Argo's "reject duplicate Workflow name"): GitHub's workflow_dispatch has NO
// duplicate dedup, so the contract's convergence guarantee (§2.1, §6: same spec +
// same key ⇒ SAME handle, duplicate == already-exists success) is reconstructed
// here on a DETERMINISTIC anchor:
//
//  1. derive a deterministic dedup token from the caller-supplied idempotencyKey
//     (sha256 → hex; same key ⇒ same token), exactly as the Argo path derived a
//     deterministic Workflow name from the key.
//  2. PROBE: list runs carrying run-name "aiarch-cp-"+token. If ≥1 exists, do NOT
//     dispatch — return the CANONICAL run (deterministically the LOWEST run id).
//  3. else DISPATCH with the token input, then resolve the run(s) carrying the name
//     (bounded retry for GitHub's dispatch→run-creation eventual consistency).
//  4. SELECT the canonical run = lowest run id — a TOTAL ORDER both racers compute
//     identically over the same observable run set, so two concurrent submits with
//     the same key CONVERGE on the same handle even if both raced past the probe and
//     both dispatched.
//  5. RECONCILE: cancel every NON-canonical sibling carrying the token, so the
//     convergence is not merely handle-equal but run-EFFECTIVE — exactly one run
//     proceeds. Cancelling a sibling is idempotent (already-terminal/absent ==
//     success), so the reconcile is safe under the race and under retry.
//
// This genuinely converges WITHOUT any atomic dedup primitive: the lowest-run-id
// total order is the convergence point; the sibling-cancel collapses the transient
// double-run. The hard exit gate TestSubmitIdempotencyConvergence proves it.

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	fwgithub "github.com/mixofreality-studio/archistrator-platform/framework-go-infrastructure-github"
	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"
	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"
)

// ---------------------------------------------------------------------------
// Internal client seam
// ---------------------------------------------------------------------------

// ghRun is the package-internal, infrastructure-neutral-AT-THE-SEAM view of one
// GitHub Actions run the RA reads. It mirrors the satellite's WorkflowRun but lives
// in the RA package so the seam (and its fake) carry no satellite import — the
// concrete realisation in actions_http_client.go bridges satellite→ghRun. NONE of
// these fields crosses the public port.
type ghRun struct {
	id         int64
	name       string
	status     string // "queued" | "in_progress" | "completed" | …
	conclusion string // "success" | "failure" | "cancelled" | … (when completed)
	// htmlURL is the run's browser URL, built by the concrete realisation (the ONLY
	// place the github.com lexeme lives). Surfaced on EVERY observation so the Manager
	// can deep-link the operator to the live run while it drafts (QA F-GTD-6) and to
	// the failed run on a terminal failure (QA F15 gap 2b). Empty when the realisation
	// cannot resolve it (e.g. the fake in a test that does not set it).
	htmlURL string
}

// ghTarget is the per-CALL repo + workflow-file the seam addresses (the additive
// per-project-design-dispatch override). A ZERO ghTarget means "use the seam's
// configured default" (the construction repo + aiarch-construct.yml) — the
// concrete realisation substitutes its configured Owner/Repo/WorkflowFile when a
// field is empty, so the existing UC3 caller is byte-for-byte unchanged. A non-zero
// ghTarget routes the call to the per-project repo + aiarch-design.yml. NONE of
// these fields crosses the public port — they are derived inside the RA from the
// public PipelineSpec.TargetRepo / WorkflowFile and the PipelineHandle encoding.
type ghTarget struct {
	owner        string
	repo         string
	workflowFile string
}

// isZero reports whether the target carries no override (fall back to the seam's
// configured default).
func (t ghTarget) isZero() bool {
	return t.owner == "" && t.repo == "" && t.workflowFile == ""
}

// ghActionsClient is the INTERNAL seam over the minimal set of GitHub Actions REST
// operations this RA needs. It is the ONLY thing the RA's verbs call, so the RA can
// be unit-tested with a fake and never needs a live GitHub. The concrete
// realisation (ghActionsRESTClient in actions_http_client.go) delegates to the
// github satellite's AppClient (App-JWT → installation token minted internally,
// then the Actions REST calls). A future hosted-CI realisation would implement this
// same seam.
//
// EVERY GitHub-Actions lexeme is confined to this seam, its concrete realisation,
// and the satellite. The seam carries the dedup-token RUN NAME (runName) as an
// opaque string the RA computes; the seam never derives it.
//
// Each verb takes a ghTarget: the per-call repo + workflow-file the call addresses.
// A ZERO ghTarget means the seam's configured default (the construction repo +
// aiarch-construct.yml). This is what lets the DESIGN caller retarget the dispatch /
// observe at the per-project repo without changing the FROZEN public surface
// (the override rides on the additive PipelineSpec.TargetRepo + the handle encoding).
type ghActionsClient interface {
	// listRunsByName returns every run whose display name == runName (the
	// idempotency anchor) in the targeted repo+workflow. An empty result is not an error.
	listRunsByName(ctx context.Context, tgt ghTarget, runName string) ([]ghRun, error)
	// dispatch triggers a workflow_dispatch in the targeted repo+workflow carrying the
	// idempotency token (which the dispatched aiarch workflow stamps into the run name as
	// runName) PLUS the caller's optional extra DispatchInputs (the additive D-MSD-Δ
	// design-dispatch inputs — agenticJobAccess.md §0d.6). The seam merges the
	// extra inputs FIRST and the RA-controlled idempotency token LAST, so the token always
	// wins a key collision and stays RA-controlled. It does NOT return a run id — GitHub
	// creates the run asynchronously; the RA resolves it via listRunsByName.
	dispatch(ctx context.Context, tgt ghTarget, idempotencyToken, runName string, dispatchInputs map[string]string) error
	// getRun fetches one run by id in the targeted repo. A missing run surfaces as
	// *fwra.Error NotFound.
	getRun(ctx context.Context, tgt ghTarget, runID int64) (ghRun, error)
	// cancelRun requests cancellation of runID in the targeted repo. Cancelling an
	// already-terminal / absent run is success (the seam maps GitHub's 409/404 to nil).
	cancelRun(ctx context.Context, tgt ghTarget, runID int64) error
	// listArtifacts lists the artifacts runID uploaded in the targeted repo. An empty result is not
	// an error (the run uploaded nothing).
	listArtifacts(ctx context.Context, tgt ghTarget, runID int64) ([]ghArtifact, error)
	// downloadArtifact streams one artifact's zip; the caller closes it.
	downloadArtifact(ctx context.Context, tgt ghTarget, artifactID int64) (io.ReadCloser, error)
}

// ghArtifact is one artifact a run uploaded, as the seam reports it.
type ghArtifact struct {
	id      int64
	name    string
	expired bool
}

// ---------------------------------------------------------------------------
// The GitHub-Actions-backed ResourceAccess implementation
// ---------------------------------------------------------------------------

// access is the concrete, GitHub-Actions-backed implementation of the
// AgenticJobAccess port (agenticJobAccess.md §6). It is
// UNEXPORTED — the package's only public surface is the generated
// AgenticJobAccess interface + models + the generated
// NewGitHubActionsAgenticJobAccess constructor (plus the value-type
// behaviour free functions). It derives a
// deterministic dedup token + run name from the caller-supplied idempotencyKey,
// converges concurrent submits on the lowest-run-id canonical run, and maps a run's
// status+conclusion back to an infrastructure-neutral PipelineObservation.
//
// The struct imports NO Temporal (layer rule, agenticJobAccess.md §2):
// the idempotencyKey arrives as an ordinary parameter, never read from ambient
// context. All GitHub-Actions coupling is confined to the ghActionsClient seam.
//
// AUTH (§6 Auth model, as reworked for GitHub Actions): the contract surface is
// agnostic to the auth model and the frozen 3-op surface carries NO credential
// parameter (the Argo model acquired a k8s ServiceAccount token INTERNALLY). The
// GitHub-Actions analog preserves that exactly: the installation-token-minting
// credential (the App identity) is supplied at CONSTRUCTION to NewActionsClient and
// the concrete seam mints/refreshes the installation token INTERNALLY (via the
// satellite AppClient). The RA never threads a credential through its surface and
// never calls a sibling RA (NoSideways) — the auth maps cleanly without changing
// the frozen surface. See implementation/log/C-CP-R.md §auth.
type access struct {
	client ghActionsClient
	// resolveAttempts / resolveDelay bound the post-dispatch run-resolution poll
	// (GitHub creates the run asynchronously after a 204 dispatch). Defaults applied
	// in newAccess.
	resolveAttempts int
	resolveDelay    time.Duration
}

// compile-time proof the concrete impl satisfies the port.
var _ AgenticJobAccess = (*access)(nil)

const (
	defaultResolveAttempts = 10
	defaultResolveDelay    = 500 * time.Millisecond
)

// liveOrSucceeded keeps the runs that are not terminally failed — still queued /
// in_progress, or completed with conclusion "success". Terminally failed/cancelled
// runs are dropped so a dead prior attempt cannot block re-dispatch under the
// deterministic per-activity dedup token.
func liveOrSucceeded(runs []ghRun) []ghRun {
	var out []ghRun
	for _, r := range runs {
		if r.status != "completed" || r.conclusion == "success" {
			out = append(out, r)
		}
	}
	return out
}

// newAccess builds an access over the supplied GitHub-Actions client seam — the
// hand-written core the generated NewGitHubActionsAgenticJobAccess constructor
// builds through (via newGitHubActionsAgenticJobAccess, which wires the concrete
// ghActionsRESTClient seam over the App identity).
func newAccess(client ghActionsClient) (*access, error) {
	if client == nil {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob.NewGitHubActionsAgenticJobAccess: nil actions client")
	}
	return &access{
		client:          client,
		resolveAttempts: defaultResolveAttempts,
		resolveDelay:    defaultResolveDelay,
	}, nil
}

// actionsRefreshHandle is the handle this arm answers a refresh job with: the Action's
// refresh-from-main step refreshes the branch inside the job, so there is no run to observe.
// EARMARK: that in-job refresh runs AFTER the server hashed the task spec over the branch,
// so a cloud dispatch can still see a spec drift that the local venue's ordering rules out.
const actionsRefreshHandle PipelineHandle = "refresh/in-job"

// runNamePrefix is the deterministic run-name prefix the dispatched aiarch workflow
// stamps from the idempotency-token input. It MUST equal the satellite's
// RunNamePrefix; the concrete seam bridges them. Kept here as a package constant so
// the RA + its fake share it without a satellite import.
const runNamePrefix = "aiarch-cp-"

// SubmitAgenticJob converges the caller-supplied idempotencyKey on a
// single canonical GitHub Actions run and returns its handle (non-blocking on
// completion). Re-submitting the same key returns the SAME handle without launching
// a second effective run (agenticJobAccess.md §2.1). The convergence
// mechanism is documented in the file header (probe → dispatch → resolve → select
// lowest-id canonical → cancel siblings).
//
// NOTE the spec's Steps/Edges/Toolchains/Commands are NOT translated into a
// manifest here (unlike the Argo path): on GitHub Actions the construction recipe
// lives in the user's repo as the dispatched aiarch workflow FILE; this RA triggers
// that workflow for the activity. The spec's ProjectID/ActivityID/WorkspaceRef ride
// as the idempotency identity (the key the Manager derives) + the workflow's own
// checkout. A non-empty, well-formed spec is still required (a malformed spec is a
// caller pre-condition violation → ContractMisuse), preserving the contract's §2.1
// pre-conditions.
func (a *access) SubmitAgenticJob(rc fwra.Context, spec PipelineSpec) (PipelineHandle, error) {
	// The cross-cutting ctx + idempotencyKey now ride the ResourceAccess call Context
	// (fwra.Context embeds context.Context and carries the caller-supplied
	// IdempotencyKey); the package still never reads Temporal — the key is an ordinary
	// value carried on rc, exactly as before. This keeps the component Temporal-free.
	ctx := rc.Context
	idempotencyKey := rc.IdempotencyKey
	if idempotencyKey.IsZero() {
		return "", fwra.New(fwra.ContractMisuse, "SubmitAgenticJob: empty idempotencyKey")
	}
	if err := validateSpec(spec); err != nil {
		return "", err
	}
	// The refresh job (FIX-038) is the local venue's stand-in for the Action's own
	// refresh-from-main step, which still owns it on this arm: nothing to dispatch.
	if spec.DispatchInputs[DispatchInputJobKey] == DispatchJobRefresh {
		return actionsRefreshHandle, nil
	}
	token := dedupToken(idempotencyKey)
	runName := runNamePrefix + token

	// The OPTIONAL per-call repo + workflow-file override (the additive
	// per-project-design-dispatch field). Zero ⇒ the seam's configured default (the
	// construction repo + aiarch-construct.yml) — the existing UC3 caller is unchanged.
	// A non-zero target routes dispatch/observe/cancel at the per-project repo and is
	// ENCODED into the returned handle so a later Observe/Cancel re-addresses it.
	tgt := ghTarget{owner: spec.TargetRepo.Owner, repo: spec.TargetRepo.Name, workflowFile: spec.WorkflowFile}

	// 1. PROBE — converge on an already-launched run for this key without dispatching.
	//    Terminally-FAILED/cancelled prior attempts are ignored: the dedup token is
	//    deterministic per activity, so a dead run would otherwise pin this activity to
	//    its failure forever (the probe would converge on the failure and never
	//    re-dispatch). Only a live (queued/in_progress) or succeeded run counts as
	//    "already dispatched, don't duplicate"; a failed one allows a fresh dispatch.
	existing, err := a.client.listRunsByName(ctx, tgt, runName)
	if err != nil {
		return "", err
	}
	if live := liveOrSucceeded(existing); len(live) > 0 {
		return a.converge(ctx, tgt, live)
	}

	// 2. DISPATCH — no run yet for this key. The spec's optional DispatchInputs ride
	//    into the runtime's input map; the RA-controlled idempotency token is merged
	//    in LAST by the seam, so it wins any collision (stays RA-controlled). The task
	//    base is the local venue's alone: the seated workflow declares no such input,
	//    and GitHub refuses an undeclared one.
	inputs := maps.Clone(spec.DispatchInputs)
	delete(inputs, DispatchInputTaskBaseSHA)
	if err := a.client.dispatch(ctx, tgt, token, runName, inputs); err != nil {
		return "", err
	}

	// 3. RESOLVE — GitHub creates the run asynchronously after a 204; poll (bounded)
	//    until the run carrying our run-name appears.
	runs, err := a.resolveAfterDispatch(ctx, tgt, runName)
	if err != nil {
		return "", err
	}
	if len(runs) == 0 {
		// Dispatched but the run never surfaced within the resolve window — transient
		// (GitHub may still be creating it); the Manager retries the whole submit,
		// which is idempotent (the probe will then find it).
		return "", fwra.New(fwra.Transient, "SubmitAgenticJob: dispatched run did not surface within resolve window")
	}

	// 4 + 5. SELECT canonical + RECONCILE siblings. Prefer the live/succeeded runs so a
	//    stale FAILED run sharing this deterministic run-name (a dead prior attempt) is
	//    not picked as canonical (lowest id) over the run we just dispatched. If every
	//    run is terminally failed, fall back to the full set (don't lose the handle).
	candidates := liveOrSucceeded(runs)
	if len(candidates) == 0 {
		candidates = runs
	}
	return a.converge(ctx, tgt, candidates)
}

// converge selects the canonical run (lowest id — the deterministic total order all
// racers compute identically) and cancels every non-canonical sibling carrying the
// same dedup name, then returns the canonical handle. Sibling cancellation is
// idempotent, so the reconcile is safe under the concurrent-double-dispatch race and
// under retry.
func (a *access) converge(ctx context.Context, tgt ghTarget, runs []ghRun) (PipelineHandle, error) {
	canonical := lowestID(runs)
	for _, r := range runs {
		if r.id == canonical.id {
			continue
		}
		// Best-effort, idempotent sibling cancel. A transient failure here does NOT
		// fail the submit: the canonical handle is already determined and stable; the
		// orphan sibling, if it lingers, produces no committed side effect the Manager
		// holds (the Manager only ever carries the canonical handle). We still surface
		// a hard (non-transient) error so a genuine auth/contract fault is visible.
		if err := a.client.cancelRun(ctx, tgt, r.id); err != nil && !isTransient(err) {
			return "", err
		}
	}
	return a.handleFor(tgt, canonical.id), nil
}

// resolveAfterDispatch polls listRunsByName until the dispatched run appears or the
// bounded attempt budget is exhausted (GitHub's dispatch→run-creation is eventually
// consistent). The fake's dispatch creates the run synchronously, so one attempt
// resolves it in tests; production uses the default budget.
func (a *access) resolveAfterDispatch(ctx context.Context, tgt ghTarget, runName string) ([]ghRun, error) {
	attempts := a.resolveAttempts
	if attempts <= 0 {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		runs, err := a.client.listRunsByName(ctx, tgt, runName)
		if err != nil {
			return nil, err
		}
		if len(runs) > 0 {
			return runs, nil
		}
		if i == attempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fwra.Wrap(fwra.Transient, ctx.Err(), "resolveAfterDispatch: context cancelled")
		case <-time.After(a.resolveDelay):
		}
	}
	return nil, nil
}

// ObserveAgenticJob reads the canonical run's status+conclusion and maps
// it to an infrastructure-neutral PipelineObservation
// (agenticJobAccess.md §2.2). Pure read; no side effects. An unknown /
// GC'd handle surfaces as fwra.NotFound.
func (a *access) ObserveAgenticJob(rc fwra.Context, handle PipelineHandle) (PipelineObservation, error) {
	ctx := rc.Context
	if handle == actionsRefreshHandle {
		return PipelineObservation{Handle: handle, Phase: PhaseSucceeded}, nil
	}
	runID, tgt, err := a.runIDFromHandle(handle)
	if err != nil {
		return PipelineObservation{}, err
	}
	run, err := a.client.getRun(ctx, tgt, runID)
	if err != nil {
		return PipelineObservation{}, err
	}
	obs := observationFrom(handle, run)
	if obs.Phase == PhaseFailed {
		a.classifyRemote(ctx, tgt, runID, run, &obs)
	}
	return obs, nil
}

// The artifact name prefixes the construct workflow uploads (the activity, run and attempt follow):
// the agent's transcript, and the gate's check results.
const (
	executionLogArtifactPrefix = "execution-log-"
	checkResultsArtifactPrefix = "check-results-"
	// artifactReadLimit bounds what is read of one artifact: a transcript runs to tens of megabytes
	// and anything past this is not one.
	artifactReadLimit = 256 << 20
)

// classifyRemote says why a terminally failed cloud run failed, from the two artifacts its workflow
// uploads. The agent's execution log tells whether the model was reached (the same miner as the local
// stream); the check results name the checks that did not pass. A log that is missing, expired or
// unreadable is not evidence of anything: the cause is unknown and the model is reported unreached.
func (a *access) classifyRemote(ctx context.Context, tgt ghTarget, runID int64, run ghRun, obs *PipelineObservation) {
	cause := a.remoteCause(ctx, tgt, runID, run, obs)
	obs.Cause, obs.FaultClass = &cause, faultClassFor(cause)
}

// remoteCause is classifyRemote's judgement; it also sets the observation's ReachedModel and
// GateFailures, which it learned on the way.
//
// THE GATE JOB'S "NOTHING TO JUDGE" RECORD (the construct workflow's separate gate job): when the
// construct job left no candidate, or one that failed verification, the gate job still records a
// red CheckRun, every result pointing at one cause log (noCandidateCause). No check ran, so it is
// not a red gate and names no gate failure: agent-produced-nothing is the agent's (AgentGaveUp,
// once the model was reached; a run that never reached it stays the host's), and
// candidate-not-published is the host's whatever the agent did (RunnerLost: the venue lost track
// of the commit the agent published). The single-job workflow writes neither and reads as before.
//
// TIMEOUTS. InfraTimeout reads the RUN's conclusion. The single-job workflow concludes timed_out
// when its job hits its bound. With construct and gate as two jobs, a timed-out construct job is
// followed by a gate job that fails, so the run concludes failure, and the only API this RA reads
// (the run, its artifacts) cannot tell that run from any other failed one. Such a run reads as
// ModelUnreachable (host, as InfraTimeout is) when the execution log shows no model turn, as
// AgentGaveUp when it shows one (the gate's agent-produced-nothing record), and as UnknownCause
// when the job died before uploading a log. Telling the timeout apart needs the run's jobs (the
// construct job's conclusion), which the GitHub seam does not list.
//
// NO WORK FACTS. This arm reports no Work: the run's artifacts carry neither the SHA the checks
// judged nor the edit-scope verdict, and the gate job records its CheckRun even when the edit scope
// is red. The no-commit cascade the local facts exist for does not occur here either: this arm's
// "nothing to judge" means the branch was never pushed, and a run whose agent adds nothing is judged
// on the tip the branch holds.
func (a *access) remoteCause(ctx context.Context, tgt ghTarget, runID int64, run ghRun, obs *PipelineObservation) FailureCause {
	arts, err := a.client.listArtifacts(ctx, tgt, runID)
	if err != nil {
		return &UnknownCause{Detail: "the run's artifacts could not be listed: " + err.Error()}
	}
	logArt, checksArt := runArtifacts(arts)
	noCandidate := ""
	if checksArt != nil {
		if files, rerr := a.readArtifact(ctx, tgt, checksArt.id); rerr == nil {
			if raw, ok := files[remoteResultsFile]; ok {
				obs.GateFailures = redCheckIDs(raw)
				noCandidate = noCandidateCause(raw, files)
			}
		}
	}
	if noCandidate != "" {
		// No check ran: the record's every result is its cause log, not a gate failure.
		obs.GateFailures = nil
	}
	if noCandidate == causeCandidateNotPublished {
		return &RunnerLost{Detail: "candidate-not-published: the construct job's candidate is not the commit origin's activity branch holds, so no check ran; " + obs.Diagnostic}
	}
	if logArt == nil {
		return &UnknownCause{Detail: "the run uploaded no execution log, so whether the agent reached the model is not known"}
	}
	reached, rerr := a.executionLogReachedModel(ctx, tgt, logArt.id)
	if rerr != nil {
		return &UnknownCause{Detail: "the run's execution log could not be read: " + rerr.Error()}
	}
	obs.ReachedModel = reached
	switch {
	case !reached && run.conclusion == "timed_out":
		return &InfraTimeout{Detail: obs.Diagnostic}
	case !reached:
		return &ModelUnreachable{Detail: obs.Diagnostic}
	case noCandidate == causeAgentProducedNothing:
		return &AgentGaveUp{Detail: "agent-produced-nothing: the agent published no commit, so no check ran; " + obs.Diagnostic}
	case len(obs.GateFailures) > 0:
		return &GateRed{Checks: slices.Clone(obs.GateFailures)}
	default:
		return &AgentGaveUp{Detail: obs.Diagnostic}
	}
}

// The gate job's "nothing to judge" causes (method-assets aiarch-construct.yml.tmpl, job gate): the
// cause log each result of such a record points at is check-results/<cause>.log.
const (
	causeAgentProducedNothing  = "agent-produced-nothing"
	causeCandidateNotPublished = "candidate-not-published"
	remoteResultsFile          = "check-results/results.json"
)

// noCandidateCause is the gate job's "nothing to judge" cause the check results record, or "": the
// results are non-empty, EVERY result's outputRef is exactly check-results/<cause>.log for one known
// cause, and that log is in the artifact with "cause: <cause>" as its first line. A real check's log
// is check-results/checks/<id>.log, so no gate run that ran a check ever reads as one.
func noCandidateCause(results []byte, files map[string][]byte) string {
	var rs []struct {
		OutputRef *string `json:"outputRef"`
	}
	if json.Unmarshal(results, &rs) != nil || len(rs) == 0 {
		return ""
	}
	for _, cause := range []string{causeAgentProducedNothing, causeCandidateNotPublished} {
		ref := "check-results/" + cause + ".log"
		all := true
		for _, r := range rs {
			all = all && r.OutputRef != nil && *r.OutputRef == ref
		}
		if !all {
			continue
		}
		log, ok := files[ref]
		if !ok {
			return ""
		}
		first, _, _ := strings.Cut(string(log), "\n")
		if strings.TrimRight(first, "\r") != "cause: "+cause {
			return ""
		}
		return cause
	}
	return ""
}

// runArtifacts picks the two artifacts the construct workflow uploads out of a run's: the first
// unexpired execution log and the first unexpired check results, nil for one the run did not upload.
func runArtifacts(arts []ghArtifact) (logArt, checksArt *ghArtifact) {
	for i := range arts {
		switch {
		case arts[i].expired:
		case strings.HasPrefix(arts[i].name, executionLogArtifactPrefix) && logArt == nil:
			logArt = &arts[i]
		case strings.HasPrefix(arts[i].name, checkResultsArtifactPrefix) && checksArt == nil:
			checksArt = &arts[i]
		}
	}
	return logArt, checksArt
}

// redCheckIDs is the ids of the checks of a results.json that did not pass.
func redCheckIDs(raw []byte) []string {
	var results []struct {
		CheckID string `json:"checkId"`
		Status  string `json:"status"`
	}
	if json.Unmarshal(raw, &results) != nil {
		return nil
	}
	var ids []string
	for _, r := range results {
		if r.Status != "pass" {
			ids = append(ids, r.CheckID)
		}
	}
	return ids
}

// executionLogReachedModel reads the agent's execution log artifact and says whether the model was
// reached. claude-code-action writes the transcript as ONE JSON array of events, the local stream as
// one event per line; both are read.
func (a *access) executionLogReachedModel(ctx context.Context, tgt ghTarget, artifactID int64) (bool, error) {
	files, err := a.readArtifact(ctx, tgt, artifactID)
	if err != nil {
		return false, err
	}
	for _, body := range files {
		var events []json.RawMessage
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			if err := json.Unmarshal(trimmed, &events); err != nil {
				return false, fmt.Errorf("the execution log is not a JSON array of events: %w", err)
			}
			var lines bytes.Buffer
			for _, ev := range events {
				lines.Write(ev)
				lines.WriteByte('\n')
			}
			body = lines.Bytes()
		}
		_, reached, _, perr := parseEpisodeStream(bytes.NewReader(body), "", "", time.Time{}, time.Time{})
		if perr != nil {
			return false, perr
		}
		if reached {
			return true, nil
		}
	}
	return false, nil
}

// readArtifact returns every regular file of one artifact's zip, each bounded by artifactReadLimit.
func (a *access) readArtifact(ctx context.Context, tgt ghTarget, artifactID int64) (map[string][]byte, error) {
	rc, err := a.client.downloadArtifact(ctx, tgt, artifactID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	buf, err := io.ReadAll(io.LimitReader(rc, artifactReadLimit))
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(bytes.NewReader(buf), int64(len(buf)))
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		fr, err := f.Open()
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(fr, artifactReadLimit))
		_ = fr.Close()
		if err != nil {
			return nil, err
		}
		files[f.Name] = body
	}
	return files, nil
}

// ---------------------------------------------------------------------------
// Deterministic dedup token + handle
// ---------------------------------------------------------------------------

// dedupToken derives a deterministic, run-name-safe token from the caller-supplied
// idempotencyKey (the GitHub-Actions analog of the deterministic Argo Workflow
// name). The key may contain any characters (the Manager builds it from
// workflowId:activityId), so we hash it to a fixed-length lowercase-hex suffix —
// safe inside a run name and length-bounded. Same key ⇒ same token ⇒ same run name
// ⇒ the probe/resolve converges.
func dedupToken(key fwra.IdempotencyKey) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16]) // 32 hex chars
}

// handleSep separates the run id from the OPTIONAL encoded per-project target inside
// the opaque handle. When a per-call TargetRepo/WorkflowFile override is in play the
// handle is "run/<id>@<owner>/<repo>/<workflowFile>" so a later Observe/Cancel
// re-addresses the SAME per-project repo + workflow; the legacy default (no override)
// stays "run/<id>" so existing UC3 handles round-trip byte-identically.
const handleSep = "@"

// handleFor packs the canonical run id (and the OPTIONAL per-project target) into the
// opaque handle. When tgt is zero (the construction-repo default) the handle is the
// legacy "run/<id>" — the owner/repo are implicit to this Access (configured once).
// When tgt is non-zero (a per-project DESIGN dispatch) the target is APPENDED so the
// stateless Observe/Cancel can re-address the per-project repo from the handle alone.
// Callers never parse the handle (they compare by value); only this RA reads it back.
func (a *access) handleFor(tgt ghTarget, runID int64) PipelineHandle {
	base := "run/" + strconv.FormatInt(runID, 10)
	if tgt.isZero() {
		return PipelineHandle(base)
	}
	return PipelineHandle(base + handleSep + tgt.owner + "/" + tgt.repo + "/" + tgt.workflowFile)
}

// runIDFromHandle unpacks the run id AND the OPTIONAL per-project target from an
// opaque handle. A zero/malformed handle is a caller pre-condition violation →
// fwra.ContractMisuse. A handle with no "@<target>" segment returns a ZERO ghTarget
// (the construction-repo default — the seam substitutes its configured repo).
func (a *access) runIDFromHandle(handle PipelineHandle) (int64, ghTarget, error) {
	if PipelineHandleIsZero(handle) {
		return 0, ghTarget{}, fwra.New(fwra.ContractMisuse, "agenticjob: zero PipelineHandle")
	}
	runPart, targetPart, hasTarget := strings.Cut(string(handle), handleSep)
	kind, rest, ok := strings.Cut(runPart, "/")
	if !ok || kind != "run" || rest == "" {
		return 0, ghTarget{}, fwra.New(fwra.ContractMisuse, "agenticjob: malformed PipelineHandle")
	}
	id, perr := strconv.ParseInt(rest, 10, 64)
	if perr != nil {
		return 0, ghTarget{}, fwra.New(fwra.ContractMisuse, "agenticjob: malformed PipelineHandle run id")
	}
	if !hasTarget {
		return id, ghTarget{}, nil
	}
	// "<owner>/<repo>/<workflowFile>" — split into exactly three non-empty parts.
	owner, restTarget, ok1 := strings.Cut(targetPart, "/")
	repo, workflowFile, ok2 := strings.Cut(restTarget, "/")
	if !ok1 || !ok2 || owner == "" || repo == "" || workflowFile == "" {
		return 0, ghTarget{}, fwra.New(fwra.ContractMisuse, "agenticjob: malformed PipelineHandle target")
	}
	return id, ghTarget{owner: owner, repo: repo, workflowFile: workflowFile}, nil
}

// lowestID returns the run with the smallest id — the deterministic canonical
// selector. runs is non-empty by caller contract.
func lowestID(runs []ghRun) ghRun {
	out := runs[0]
	for _, r := range runs[1:] {
		if r.id < out.id {
			out = r
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Spec validation (caller pre-condition — §2.1)
// ---------------------------------------------------------------------------

// validateSpec enforces the contract's §2.1 pre-condition that the spec is
// well-formed (non-empty step graph, unique/non-empty step names, no dangling
// edge). A violation is a caller pre-condition violation → fwra.ContractMisuse. The
// GitHub-Actions path does not translate the steps to a manifest (the recipe lives
// in the user's workflow file), but it still validates the spec so a malformed
// submission is rejected deterministically, exactly as the Argo path did.
func validateSpec(spec PipelineSpec) error {
	if len(spec.Steps) == 0 {
		return fwra.New(fwra.ContractMisuse, "PipelineSpec has no steps")
	}
	seen := make(map[string]struct{}, len(spec.Steps))
	for _, st := range spec.Steps {
		if strings.TrimSpace(st.Name) == "" {
			return fwra.New(fwra.ContractMisuse, "PipelineSpec: step with empty name")
		}
		if _, dup := seen[st.Name]; dup {
			return fwra.New(fwra.ContractMisuse, "PipelineSpec: duplicate step name "+st.Name)
		}
		seen[st.Name] = struct{}{}
	}
	for _, e := range spec.Edges {
		if _, ok := seen[e.From]; !ok {
			return fwra.New(fwra.ContractMisuse, "PipelineSpec: edge From names unknown step "+e.From)
		}
		if _, ok := seen[e.To]; !ok {
			return fwra.New(fwra.ContractMisuse, "PipelineSpec: edge To names unknown step "+e.To)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// GitHub Actions run → PipelineObservation mapping (caller-opaque)
// ---------------------------------------------------------------------------

// observationFrom maps a GitHub Actions run's status+conclusion to an
// infrastructure-neutral PipelineObservation (agenticJobAccess.md §6).
// GitHub's run-level model has no per-step breakdown on the run object (jobs are a
// separate fetch the contract does not need — Non-goal #4 keeps observe a single
// cohesive read), so Steps is left empty and the observation carries phase + (on
// failure) a neutral diagnostic, which is exactly the Manager's intervention input.
func observationFrom(handle PipelineHandle, run ghRun) PipelineObservation {
	obs := PipelineObservation{
		Handle: handle,
		Phase:  mapPhase(run.status, run.conclusion),
	}
	if obs.Phase == PhaseFailed {
		obs.Diagnostic = neutralDiagnostic(run.conclusion)
	}
	// Surface the run's URL on EVERY observation the realisation resolved it for:
	// while the run is Pending/Running it is the caller's live "view the run"
	// deep-link (QA F-GTD-6 — the generating view's link to the in-flight CI run);
	// on a terminal non-success it is the operator's "why" pointer (QA F15 gap 2b)
	// the Manager threads onto the failed card. Empty when the realisation could
	// not resolve it.
	obs.RunURL = run.htmlURL
	return obs
}

// mapPhase maps GitHub's (status, conclusion) pair to the infrastructure-neutral
// PipelinePhase. status ∈ {queued/requested/waiting/pending, in_progress,
// completed}; conclusion (on completed) ∈ {success, failure, cancelled, skipped,
// timed_out, …}. A cancelled run is the contract's terminal PhaseCancelled; any
// non-success terminal conclusion is PhaseFailed.
func mapPhase(status, conclusion string) PipelinePhase {
	switch status {
	case "completed":
		switch conclusion {
		case "success":
			return PhaseSucceeded
		case "cancelled":
			return PhaseCancelled
		default:
			// failure, timed_out, startup_failure, action_required, neutral, skipped,
			// or an empty/unknown conclusion on a completed run → Failed (terminal).
			return PhaseFailed
		}
	case "in_progress":
		return PhaseRunning
	case "queued", "requested", "waiting", "pending", "":
		return PhasePending
	default:
		return PhasePending
	}
}

// neutralDiagnostic builds an infrastructure-neutral failure summary for the
// Manager's intervention decision (agenticJobAccess.md §2.2 / Non-goal #4
// — a SUMMARY, never a log firehose). It names the terminal outcome with no
// GitHub/Actions lexeme (the conclusion words success/failure/timed_out etc. are
// generic CI vocabulary, not GitHub-proprietary).
func neutralDiagnostic(conclusion string) string {
	switch conclusion {
	case "failure", "":
		return "construction pipeline failed"
	case "timed_out":
		return "construction pipeline timed out"
	case "startup_failure":
		return "construction pipeline failed to start"
	case "action_required":
		return "construction pipeline requires manual action"
	default:
		return "construction pipeline did not succeed: " + conclusion
	}
}

// ---------------------------------------------------------------------------
// Error helpers
// ---------------------------------------------------------------------------

// isTransient reports whether err is (or wraps) an *fwra.Error of kind
// fwra.Transient.
func isTransient(err error) bool { return fwraKindIs(err, fwra.Transient) }

// fwraKindIs reports whether err is (or wraps) an *fwra.Error of the given kind.
func fwraKindIs(err error, kind fwra.Kind) bool {
	var fe *fwra.Error
	if errors.As(err, &fe) {
		return fe.Kind == kind
	}
	return false
}

// actions_http_client.go is the concrete ghActionsClient — the ONLY place this RA
// speaks to GitHub Actions, by delegating to the github satellite's AppClient
// (framework-go-infrastructure-github). It is the C-CP-R analog of the former
// argo_http_client.go: the seam realisation that holds the infrastructure
// connection + auth and confines every GitHub-Actions wire detail.
//
// AUTH (the reworked §6 Auth model — internal, surface-preserving): this client
// holds the GitHub App identity (App id + RSA private key, via the satellite
// AppClient) and the target installation. It mints/refreshes the short-lived
// INSTALLATION TOKEN INTERNALLY (App-JWT → MintInstallationToken) and presents it
// on every Actions call. The token is NEVER threaded through the RA's contract
// surface and the RA NEVER calls a sibling RA to obtain it (NoSideways). This is the
// exact discipline the Argo path used (a k8s ServiceAccount token acquired inside
// the package) — re-expressed for GitHub. A short token cache avoids minting on
// every call; an expired/rejected token is re-minted on the next call and surfaces
// as fwra.Auth if the App lacks permission.

// appClient is the satellite surface this seam depends on — declared as an
// interface so the seam realisation is unit-testable against a satellite fake if
// ever needed, and so the dependency is explicit. The satellite *AppClient
// satisfies it.
type appClient interface {
	FindInstallation(ctx context.Context, account string) (int64, error)
	MintInstallationToken(ctx context.Context, installationID int64) (string, time.Time, error)
	DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string, instToken string) error
	ListRunsByName(ctx context.Context, owner, repo, workflowFile, runName, instToken string) ([]fwgithub.WorkflowRun, error)
	GetRun(ctx context.Context, owner, repo string, runID int64, instToken string) (fwgithub.WorkflowRun, error)
	CancelRun(ctx context.Context, owner, repo string, runID int64, instToken string) error
	ListArtifacts(ctx context.Context, owner, repo string, runID int64, instToken string) ([]fwgithub.Artifact, error)
	DownloadArtifact(ctx context.Context, owner, repo string, artifactID int64, instToken string) (io.ReadCloser, error)
}

// ghActionsRESTClient is the concrete ghActionsClient over the github satellite.
type ghActionsRESTClient struct {
	app          appClient
	owner        string
	repo         string
	workflowFile string
	ref          string

	mu             sync.Mutex
	installationID int64
	token          string
	tokenExpiry    time.Time
}

var _ ghActionsClient = (*ghActionsRESTClient)(nil)

// tokenRefreshSkew re-mints the installation token a little before its hard expiry.
const tokenRefreshSkew = 60 * time.Second

// newGitHubActionsAgenticJobAccess is the hand-written, unexported builder
// behind the generated NewGitHubActionsAgenticJobAccess constructor
// (option-1 delegated DI). It wires the token-caching ghActionsRESTClient seam over
// the framework *fwgithub.AppClient + the repo/workflow config, then the access impl,
// returning the AgenticJobAccess interface so the concrete impl + its seam
// stay unexported. The composition root (cmd/server/main.go) builds the App client via
// fwgithub.NewAppClient and passes it here.
func newGitHubActionsAgenticJobAccess(app *fwgithub.AppClient, owner, repo, workflowFile, ref string, installationID int64) (AgenticJobAccess, error) {
	seam, err := newActionsRESTClient(app, owner, repo, workflowFile, ref, installationID)
	if err != nil {
		return nil, err
	}
	return newAccess(seam)
}

// newActionsRESTClient builds the concrete GitHub-Actions seam from the App client +
// repo binding. It validates config eagerly (a missing field is a configuration error
// surfaced as fwra.ContractMisuse) but performs no network IO; the installation token
// is minted lazily on first use.
func newActionsRESTClient(app *fwgithub.AppClient, owner, repo, workflowFile, ref string, installationID int64) (*ghActionsRESTClient, error) {
	if app == nil {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob: nil github app client")
	}
	if strings.TrimSpace(owner) == "" {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob: empty Owner")
	}
	if strings.TrimSpace(repo) == "" {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob: empty Repo")
	}
	if strings.TrimSpace(workflowFile) == "" {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob: empty WorkflowFile")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "main"
	}
	return &ghActionsRESTClient{
		app:            app,
		owner:          owner,
		repo:           repo,
		workflowFile:   workflowFile,
		ref:            ref,
		installationID: installationID,
	}, nil
}

// installationToken returns a valid installation token, minting/refreshing it
// internally. Thread-safe; a cached token is reused until shortly before expiry.
func (c *ghActionsRESTClient) installationToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.tokenExpiry.Add(-tokenRefreshSkew)) {
		return c.token, nil
	}
	if c.installationID == 0 {
		id, err := c.app.FindInstallation(ctx, c.owner)
		if err != nil {
			return "", err
		}
		c.installationID = id
	}
	tok, exp, err := c.app.MintInstallationToken(ctx, c.installationID)
	if err != nil {
		return "", err
	}
	c.token = tok
	c.tokenExpiry = exp
	return tok, nil
}

// resolveTarget applies the per-call ghTarget over this client's configured default
// (the construction repo + aiarch-construct.yml). An EMPTY field on the target falls
// back to the configured value, so a ZERO ghTarget reproduces the legacy UC3
// behavior exactly (owner/repo/workflowFile all default), while a per-project DESIGN
// dispatch overrides all three. owner/repo address the per-project repo; workflowFile
// selects aiarch-design.yml. ref stays the client's configured ref (the design branch
// is carried as the dispatch target_branch input, not the workflow ref).
func (c *ghActionsRESTClient) resolveTarget(tgt ghTarget) (owner, repo, workflowFile string) {
	owner, repo, workflowFile = c.owner, c.repo, c.workflowFile
	if tgt.owner != "" {
		owner = tgt.owner
	}
	if tgt.repo != "" {
		repo = tgt.repo
	}
	if tgt.workflowFile != "" {
		workflowFile = tgt.workflowFile
	}
	return owner, repo, workflowFile
}

func (c *ghActionsRESTClient) listRunsByName(ctx context.Context, tgt ghTarget, runName string) ([]ghRun, error) {
	tok, err := c.installationToken(ctx)
	if err != nil {
		return nil, err
	}
	owner, repo, workflowFile := c.resolveTarget(tgt)
	runs, err := c.app.ListRunsByName(ctx, owner, repo, workflowFile, runName, tok)
	if err != nil {
		return nil, err
	}
	out := make([]ghRun, 0, len(runs))
	for _, r := range runs {
		out = append(out, toGHRun(r))
	}
	return out, nil
}

func (c *ghActionsRESTClient) dispatch(ctx context.Context, tgt ghTarget, idempotencyToken, _ string, dispatchInputs map[string]string) error {
	tok, err := c.installationToken(ctx)
	if err != nil {
		return err
	}
	// Merge the caller's optional extra inputs FIRST, then stamp the RA-controlled
	// idempotency token LAST so it wins any key collision (the load-bearing dedup /
	// run-name anchor stays RA-controlled — agenticJobAccess.md §0d.6).
	inputs := make(map[string]string, len(dispatchInputs)+1)
	maps.Copy(inputs, dispatchInputs)
	inputs[fwgithub.DispatchInputKeyIdempotency] = idempotencyToken
	owner, repo, workflowFile := c.resolveTarget(tgt)
	return c.app.DispatchWorkflow(ctx, owner, repo, workflowFile, c.ref, inputs, tok)
}

func (c *ghActionsRESTClient) getRun(ctx context.Context, tgt ghTarget, runID int64) (ghRun, error) {
	tok, err := c.installationToken(ctx)
	if err != nil {
		return ghRun{}, err
	}
	owner, repo, _ := c.resolveTarget(tgt)
	run, err := c.app.GetRun(ctx, owner, repo, runID, tok)
	if err != nil {
		return ghRun{}, err
	}
	gr := toGHRun(run)
	// Build the run's browser URL here — the concrete GitHub realisation is the only
	// place the github.com lexeme lives (the satellite's WorkflowRun does not carry it).
	gr.htmlURL = runHTMLURL(owner, repo, run.ID)
	return gr, nil
}

// runHTMLURL builds a GitHub Actions run's browser URL from its owner/repo/run id. The
// github.com host lexeme is confined to this concrete realisation (the seam/core stay
// host-agnostic). Empty when owner or repo is unknown.
func runHTMLURL(owner, repo string, runID int64) string {
	if owner == "" || repo == "" {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d", owner, repo, runID)
}

func (c *ghActionsRESTClient) cancelRun(ctx context.Context, tgt ghTarget, runID int64) error {
	tok, err := c.installationToken(ctx)
	if err != nil {
		return err
	}
	owner, repo, _ := c.resolveTarget(tgt)
	return c.app.CancelRun(ctx, owner, repo, runID, tok)
}

func (c *ghActionsRESTClient) listArtifacts(ctx context.Context, tgt ghTarget, runID int64) ([]ghArtifact, error) {
	tok, err := c.installationToken(ctx)
	if err != nil {
		return nil, err
	}
	owner, repo, _ := c.resolveTarget(tgt)
	arts, err := c.app.ListArtifacts(ctx, owner, repo, runID, tok)
	if err != nil {
		return nil, err
	}
	out := make([]ghArtifact, 0, len(arts))
	for _, a := range arts {
		out = append(out, ghArtifact{id: a.ID, name: a.Name, expired: a.Expired})
	}
	return out, nil
}

func (c *ghActionsRESTClient) downloadArtifact(ctx context.Context, tgt ghTarget, artifactID int64) (io.ReadCloser, error) {
	tok, err := c.installationToken(ctx)
	if err != nil {
		return nil, err
	}
	owner, repo, _ := c.resolveTarget(tgt)
	return c.app.DownloadArtifact(ctx, owner, repo, artifactID, tok)
}

// toGHRun bridges the satellite's WorkflowRun to the seam's package-internal ghRun.
func toGHRun(r fwgithub.WorkflowRun) ghRun {
	return ghRun{
		id:         r.ID,
		name:       r.Name,
		status:     string(r.Status),
		conclusion: string(r.Conclusion),
	}
}

// behavior.go carries the FREE-FUNCTION behaviour of the named-scalar value types
// in this component's contract — the established "behavioral value type →
// generated scalar + free functions" pattern (same as artifactAccess's OutputPath
// and the handoff enums). PipelineHandle is generated as a $def named scalar
// (`type PipelineHandle string`, contract.gen.go); its methods would not survive
// codegen, so they live here as free functions the impl + callers call. The
// opaque token the impl packs ("run/<id>" / "run/<id>@owner/repo/wf") IS the
// string value, so the behaviour is a thin, parse-free pass over that value.

// PipelineHandleString returns the canonical printable form of a handle (for logs,
// audit events, and persistence). It is the round-trip inverse of
// ParsePipelineHandle.
func PipelineHandleString(h PipelineHandle) string { return string(h) }

// ParsePipelineHandle reconstructs a PipelineHandle from the exact string form a
// prior Submit/Observe returned (the round-trip inverse of PipelineHandleString).
// A caller that PERSISTS a handle as a plain string (a Manager recording a pipeline
// reference in head-state, or a Temporal Manager serialising the handle across an
// Activity boundary) re-materialises the value-type handle for a later
// Observe/Cancel. It is a pure value reconstruction — no validation here; an
// unaddressable / malformed handle is rejected by the verb that consumes it
// (Observe/Cancel map a bad handle to ContractMisuse/NotFound). Additive: it adds
// no new business op and leaves the three-verb port surface unchanged. (Replaces
// the former HandleFromString method.)
func ParsePipelineHandle(s string) PipelineHandle { return PipelineHandle(s) }

// PipelineHandleEqual reports value equality of two handles.
func PipelineHandleEqual(a, b PipelineHandle) bool { return a == b }

// PipelineHandleIsZero reports whether the handle is the zero value (no pipeline
// addressed).
func PipelineHandleIsZero(h PipelineHandle) bool { return h == "" }

// ---------------------------------------------------------------------------
// PipelinePhase behaviour (free functions over the generated enum)
// ---------------------------------------------------------------------------

var phaseNames = map[PipelinePhase]string{
	PhasePending: "Pending", PhaseRunning: "Running", PhaseSucceeded: "Succeeded",
	PhaseFailed: "Failed", PhaseCancelled: "Cancelled",
}

// PipelinePhaseString returns the stable name (logs, audit). A free function
// because the generated contract type carries no methods.
func PipelinePhaseString(p PipelinePhase) string {
	if n, ok := phaseNames[p]; ok {
		return n
	}
	return "Pending"
}

// PipelinePhaseIsTerminal reports whether the phase is one a running pipeline can no
// longer leave (Succeeded / Failed / Cancelled). Cancelling or re-observing a
// terminal pipeline is stable.
func PipelinePhaseIsTerminal(p PipelinePhase) bool {
	switch p {
	case PhaseSucceeded, PhaseFailed, PhaseCancelled:
		return true
	case PhasePending, PhaseRunning: // not yet terminal — pipeline still in flight
		return false
	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// StepOutcome behaviour (free function over the generated enum)
// ---------------------------------------------------------------------------

var stepOutcomeNames = map[StepOutcome]string{
	StepPending: "Pending", StepRunning: "Running", StepSucceeded: "Succeeded",
	StepFailed: "Failed", StepSkipped: "Skipped",
}

// StepOutcomeString returns the stable name (logs, audit). A free function
// because the generated contract type carries no methods.
func StepOutcomeString(o StepOutcome) string {
	if n, ok := stepOutcomeNames[o]; ok {
		return n
	}
	return "Pending"
}

// ---------------------------------------------------------------------------
// RepoTarget behaviour (free function over the generated struct)
// ---------------------------------------------------------------------------

// RepoTargetIsZero reports whether the target addresses no repo (the
// fall-back-to-default case).
func RepoTargetIsZero(t RepoTarget) bool { return t.Owner == "" && t.Name == "" }

// Package agenticjob is the agenticJobAccess component of the
// aiarch server's ResourceAccess layer — the INFRASTRUCTURE-OPAQUE port over the
// construction-task face of WorkflowRuntime volatility
// (agenticJobAccess.md). It is the only component permitted to call the
// constructionPipelineRuntime Resource (architecture.dsl line 284).
//
// THE LOAD-BEARING LAYER RULE (agenticJobAccess.md §1, §3;
// [[the-method-layers]] "Temporal mapping"): this RA fronts the USER'S GitHub
// Actions (the 2026-06-09 pivot; the C-CP-R rework swapped the runtime from Argo
// Workflows on Kubernetes to GitHub Actions), yet its PUBLIC surface carries ZERO
// GitHub-Actions lexemes (workflow_dispatch, workflow_run, run id, ref, owner/repo)
// and imports NO Temporal. Two atomic, infrastructure-opaque business verbs —
// submit / observe one construction pipeline at a time. The GitHub-Actions
// vocabulary is confined to actions.go (the seam + status mapping + idempotency
// convergence) and actions_http_client.go (the concrete seam over the github
// satellite behind it), and to the github satellite itself.
//
// Idempotency on the write verb (SubmitAgenticJob) is carried by a
// CALLER-SUPPLIED idempotencyKey (the deterministic continuity token), never read
// from ambient Temporal context — the same move artifactAccess /
// durableExecutionAccess use. GitHub's workflow_dispatch has no duplicate dedup, so
// the package derives a deterministic dedup token + run name from that key and
// CONVERGES concurrent/replayed submits on a single canonical run (lowest run id),
// cancelling non-canonical siblings — the GitHub-Actions analog of Argo's "reject
// duplicate name". Re-submitting the same key returns the SAME handle. Passing the
// key in — rather than reading the runtime's ambient id — is what keeps this
// component Temporal-free. See the actions.go file header for the convergence proof.
//
// The concrete GitHub-Actions-backed implementation lives in actions.go; its
// satellite-delegating seam (App-JWT → installation-token minted INTERNALLY, then
// the Actions REST calls) lives in actions_http_client.go and is the ONLY place
// this RA speaks GitHub Actions, never leaking a GitHub type back across the port.

// Error is the shared ResourceAccess error model (framework-go), re-exported as an
// alias so this component's contract reads in its own terms while every RA
// component shares one fixed enum. Construct with fwra.New / fwra.Wrap using the
// shared kinds. The contract's logical error vocabulary
// (agenticJobAccess.md §3 PipelineAccessError) maps onto the shared
// kinds as follows:
//
//   - ErrTransient       → fwra.Transient        (retryable: GitHub 429 / 5xx)
//   - ErrAuth            → fwra.Auth             (terminal: App-JWT / installation token / permission denied)
//   - ErrNotFound        → fwra.NotFound         (terminal: run unknown / GC'd; SUCCESS for cancel)
//   - ErrCapacity        → fwra.QuotaExhausted   (terminal: runtime capacity stall; escalate)
//   - ErrContractMisuse  → fwra.ContractMisuse   (terminal: malformed spec / bad dispatch request)
//   - ErrInfrastructure  → fwra.Infrastructure   (escalate: unclassifiable infra-internal error)
//
// The error KINDS are infrastructure-neutral and unchanged across the C-CP-R Argo→
// GitHub-Actions rework; only the underlying fault sources differ (GitHub REST
// status codes now drive the classification, via the satellite's ClassifyStatus).
// The contract's ErrCapacity (a HARD, non-retryable runtime-capacity stall the
// Manager escalates to interventionEngine, agenticJobAccess.md §6 OQ4)
// maps to fwra.QuotaExhausted, whose DefaultRetryable() is false — preserving the
// "non-retryable + escalate" classification the senior review confirmed.
type Error = fwra.Error

// variant.go holds the DRY-RUN variant stub for agenticJobAccess — the
// in-memory profile that backs the UC3 construction Worker when
// ARCHISTRATOR_CONSTRUCTION_DRYRUN=true, folded out of cmd/server (construction_dryrun.go)
// into the owning package. Every submit instantly "succeeds": Submit returns a
// deterministic handle keyed on the activity, Observe always reports Succeeded, Cancel is
// a no-op. No GitHub Actions run fires.
//
// What stays REAL is the construction Manager's Temporal orchestration — the
// self-cascading pump, the per-activity lifecycle, and the per-activity construction
// head-state writes. So "Begin construction" walks the committed network for real WITHOUT
// firing any GitHub Actions run. Local dogfood / demo profile only. Construction
// dispatches real work via the GH-Actions pipeline (agentic-everywhere); there is no
// server-side LLM worker seam.
//
// The REAL GitHub-Actions variant is the generated DI constructor
// NewGitHubActionsAgenticJobAccess (contract.gen.go); the composition root
// builds the shared *fwgithub.AppClient satellite and passes it in.

// NewDryRunAgenticJobAccess returns the in-memory dry-run pipeline stub.
func NewDryRunAgenticJobAccess() AgenticJobAccess {
	return dryRunPipeline{}
}

type dryRunPipeline struct{}

var _ AgenticJobAccess = dryRunPipeline{}

func (dryRunPipeline) SubmitAgenticJob(_ fwra.Context, spec PipelineSpec) (PipelineHandle, error) {
	return PipelineHandle("dryrun:" + string(spec.ActivityID)), nil
}

func (dryRunPipeline) ObserveAgenticJob(_ fwra.Context, handle PipelineHandle) (PipelineObservation, error) {
	return PipelineObservation{Handle: handle, Phase: PhaseSucceeded}, nil
}

// localexec.go is the LOCAL-EXECUTOR realisation of the AgenticJobAccess
// port (local-first-init-funnel Task 6, docs/superpowers/plans/2026-07-19-local-
// first-init-funnel.md) — the THIRD construction-dispatch arm alongside the
// GitHub-Actions-backed realisation (defined earlier in this file) and the
// in-memory dry-run stub
// (NewDryRunAgenticJobAccess). Selected by cmd/server/hooks.go's
// FinalizeAgenticJobAccess for a LOCAL-profile boot with NO GitHub App
// creds configured (orthogonal to the projectstate substrate profile, exactly as
// hooks.go documents for the existing local-WITH-creds arm): "dispatch" means spawn
// a headless `claude` subprocess directly on the developer's own machine, riding
// their own Claude Code subscription auth (ambient — no ANTHROPIC_API_KEY, mirrors
// framework-go-infrastructure-llm/claudecli.go's ClaudeCLIClient), instead of
// triggering a GitHub Actions workflow_dispatch.
//
// SAME THREE-VERB PORT, SAME PROMPT CONTRACT: this realisation satisfies the exact
// AgenticJobAccess surface the GitHub-Actions realisation does (Submit/
// Observe/Cancel) — the
// Manager (constructactivity.go) neither knows nor cares which arm it is talking
// to. The prompt handed to `claude` — "/<command> <component_id> <activity_id>" —
// is byte-for-byte the SAME thin slash-command contract aiarch-construct.yml's
// `prompt:` step passes claude-code-action, and it attaches the SAME construct-verb
// rig (cmd/aiarch-state-mcp) via --mcp-config, with the SAME AIARCH_* ambient-context
// env the workflow's "Write the aiarch-state MCP config" step stamps
// (cmd/aiarch-state-mcp/session.go's envProjectID/envJobMode/envComponentID/
// envActivityID/envTargetBranch/envStateRoot).
//
// THREE JOB SHAPES ON THE ONE SUBMIT SURFACE (the discriminator):
// SubmitAgenticJob serves THREE distinct dispatch shapes, discriminated off
// DispatchInputs (never off ActivityID, which is CONSTRUCT-ONLY):
//
//   - CONSTRUCT (the default) — a headless claude run on the activity/<id> branch.
//     Carries component_id + activity_id; prompt "/<command> <component> <activity>";
//     AIARCH_JOB_MODE=construct. Requires a non-empty ActivityID.
//   - DESIGN (submitDesignJob) — the local-executor counterpart of the seated
//     aiarch-design.yml draft job. Discriminated by a NON-EMPTY "job_mode" dispatch
//     input (every design job the Phase-1/Phase-2 design Managers send stamps it —
//     draft/critique/answer; a construct dispatch NEVER does). Carries NO ActivityID —
//     a design job works on a typed Method ARTIFACT slot (fixed by artifact_kind), not
//     a component+activity, so its parameters ride DispatchInputs — the SAME thing the
//     GitHub-Actions arm already does (it dispatches design jobs with an empty
//     ActivityID; only the step graph is validated). The prompt is exactly "/<command>"
//     (no args) and the AIARCH_* envelope is the EXACT set aiarch-design.yml stamps on
//     its MCP-config step — PROJECT_ID / ARTIFACT_KIND / JOB_MODE / TARGET_BRANCH /
//     STATE_ROOT — so a design job behaves identically on both rails. The worktree is on
//     target_branch (the design SESSION branch); on the LOCAL profile the branch-staging
//     rail is dormant, so the executor CREATES the session branch off main on first use
//     (the stand-in for the cloud's server-side beginSession/OpenBranch) and re-attaches
//     to its tip on a mid-session redraft/critique/answer — see designDispatchPlan +
//     addWorktree for the field-by-field mirror, the cloud-vs-local branch-staging
//     asymmetry, and why prior_state_ref is NOT in the ambient env.
//   - LOCAL MERGE (submitMergeJob) — discriminated by DispatchInputs["job"]="merge";
//     not a claude run at all (see below).
//
// WHY EVERY DISPATCH GETS A GIT WORKTREE (the worktree-per-activity rework,
// superseding the original fresh-clone-per-dispatch): SubmitAgenticJob
// runs `git worktree add` against the configured repo's LOCAL filesystem path (the
// constructor now REQUIRES a local file:// / plain-path repoURL — a worktree cannot
// span the network), creating (off main) or re-attaching to the deterministic
// "activity/<activityID>" branch — the SAME naming convention constructactivity.go's
// (unexported) activityBranchName derives, duplicated here because the two packages
// cannot share an unexported symbol; keep the format in sync if it ever changes —
// then runs claude with the worktree as cwd. The worktree lives in a throwaway temp
// dir (NEVER inside the user's checkout; the OS temp reaper is the cleanup backstop
// for anything a crash leaves behind), and commits made there advance the SHARED
// repo's refs DIRECTLY — there is NO push step anymore. Partial progress on a failed
// run is therefore durable by construction (every commit already lives in the shared
// repo). PhaseSucceeded requires a clean claude exit AND the activity branch ref
// having ADVANCED (rev-parse before/after) AND the worktree removed — a clean exit
// that committed nothing is a FAILURE, not a fake success. The worktree is removed
// (its directory deleted, then `git worktree prune`) on every completion path, and the
// constructor runs `git worktree prune` once at startup to clear stale metadata a
// crashed prior process left. This is a FOUNDER-ACCEPTED isolation tradeoff — speed
// (no full clone per dispatch) over clone isolation: the agent's git subprocesses
// now write into the shared repo's own .git (worktree metadata, objects, refs); see
// the SECURITY POSTURE doc block below. The dormant git-forward PR rail note still
// holds: railEnabled needs sourceControlAccess, which requires the same GitHub creds
// this arm is selected for the ABSENCE of (constructactivity.go's gitEnabled) —
// nobody else creates the activity branch in this profile, so this realisation must.
//
// GIT-FORWARD MERGE (local-merge-and-policy Commit 1 — closes the former
// local-mode v1 gap): with the PR rail dormant, the Manager now finishes an
// activity by dispatching the MERGE JOB through this same frozen Submit surface
// (DispatchInputs["job"]=DispatchJobMerge — submitMergeJob below): a --no-ff
// merge of activity/<id> into the default branch + branch delete, performed in a
// throwaway clone and pushed (the projectstate GitStore's own write mechanism).
// The merge DECISION stays the Manager's (the reviewEngine's ProposeReviews —
// RequiresHuman — plus the Task-7 risk floor gate the merge behind human
// approval); this realisation only executes it — the same decide/perform split
// the cloud PR rail has.
//
// NO FAKE SUCCESS STATES: every PipelinePhase this realisation reports is derived
// from an ACTUAL subprocess outcome (exit code, timeout) or an
// actual observed git ref movement — there is no code path that reports Succeeded
// without a clean claude exit AND the activity branch ref having genuinely advanced
// in the shared repo (verified via rev-parse before/after) AND the worktree removed.

// defaultLocalRunTimeout bounds one claude invocation — the SAME 25-minute budget
// aiarch-construct.yml's job enforces, for the same documented reason (that
// workflow's timeout-minutes comment: "12 min was observed cutting off substantive
// components... mid-implement before commit+PR; 25 gives runway").
const defaultLocalRunTimeout = 25 * time.Minute

// localExecWaitDelay bounds how long the awaitCompletion goroutine waits for
// claude's stdout/stderr pipes to close AFTER Cancel (SIGTERM) fired — the SAME
// os/exec grandchild-pipe gotcha framework-go-infrastructure-llm/claudecli.go's
// claudeCLIWaitDelay documents (claude may itself spawn tool-call subprocesses that
// inherit the pipe). Larger than that provider's 2s because a construction run's
// own tool subprocesses (go build, go test, git) may need a moment to unwind.
const localExecWaitDelay = 5 * time.Second

// launcher starts every subprocess whose binary or argv the compiler cannot see as constant. Its
// allowlist is fixed when the access is built and no call site can widen it: git, go and make by
// name, plus the Claude CLI and state-tool binaries the constructor resolved. A launch naming
// anything else returns a command that cannot start, whose error says it was refused. Regeneration
// binaries are the one open set (the project declares them), so regeneration launches bare names only,
// resolved on the server's own PATH.
type launcher struct{ fixed []string }

// toolLauncher is the launcher for the call sites that only ever run git, go and make.
var toolLauncher = newLauncher()

// newLauncher allows git, go and make plus the extra binaries the constructor resolved.
func newLauncher(extra ...string) launcher {
	return launcher{fixed: append([]string{"git", "go", "make"}, slices.DeleteFunc(slices.Clone(extra), func(s string) bool { return s == "" })...)}
}

// refused is a command that cannot start: its Start and Run return err.
func refused(name string, args []string, err error) *exec.Cmd {
	return &exec.Cmd{Path: name, Args: append([]string{name}, args...), Err: err}
}

// command launches name, which must be on the launcher's fixed allowlist.
func (l launcher) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	if !slices.Contains(l.fixed, name) {
		return refused(name, args, fmt.Errorf("launch refused: %q is not a binary this job runs", name))
	}
	return start(ctx, name, args)
}

// git launches git.
func (l launcher) git(ctx context.Context, args ...string) *exec.Cmd {
	return l.command(ctx, "git", args...)
}

// regeneration launches a declared regeneration's binary, resolved on the server's PATH.
func (l launcher) regeneration(ctx context.Context, name string, args ...string) *exec.Cmd {
	bin, err := regenerationBinary(name)
	if err != nil {
		return refused(name, args, err)
	}
	return start(ctx, bin, args)
}

// regenerationBinary resolves a declared regeneration's argv[0]: a bare command name, found on the
// server process's PATH. A name with a path separator would resolve inside a worktree the agent
// writes, so it is refused, as is a name that does not resolve to an absolute path.
func regenerationBinary(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", fmt.Errorf("launch refused: %q is not a bare command name (a path would resolve in the worktree)", name)
	}
	bin, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("launch refused: %q is not on the server's PATH: %w", name, err)
	}
	if !filepath.IsAbs(bin) {
		return "", fmt.Errorf("launch refused: %q resolves to the relative path %q", name, bin)
	}
	return bin, nil
}

// start is the single place a subprocess with a non-constant binary or argv is created; every
// caller reaches it only through command or regeneration, which check the binary first.
func start(ctx context.Context, bin string, args []string) *exec.Cmd {
	return exec.CommandContext(ctx, bin, args...) // #nosec G204 -- bin passed the launcher's allowlist (git/go/make, the constructor-resolved claude and state-tool binaries) or regenerationBinary's bare-name PATH lookup; no shell
}

// groupCommand wraps a command built under ctx, for a command whose children are a process tree
// (ISS-033-7). The command leads its own process group; when ctx ends, Cancel sends SIGTERM
// to the whole group (-pgid), so the command can wind its children down, and if the group is
// still alive once localExecWaitDelay passes it is SIGKILLed — the group, not only the pid,
// which is all exec's own Cancel and WaitDelay escalation would reach. A SIGKILLed lead can
// never cancel the children it started in their own groups, so the venue must signal the
// group. The returned release must be called after the command's Wait (or Run) returns: it
// stops the pending escalation and, when ctx ended, sweeps the group with SIGKILL. ESRCH
// (the group is already gone) is never an error.
func groupCommand(ctx context.Context, cmd *exec.Cmd) (*exec.Cmd, func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = localExecWaitDelay
	var mu sync.Mutex
	var escalate *time.Timer
	released := false
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		pgid := cmd.Process.Pid
		if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		if !released {
			escalate = time.AfterFunc(localExecWaitDelay, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
		}
		return nil
	}
	release := func() {
		mu.Lock()
		released = true
		if escalate != nil {
			escalate.Stop()
		}
		mu.Unlock()
		if ctx.Err() != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	return cmd, release
}

// localHandlePrefix distinguishes a local-executor handle from actions.go's
// "run/<id>" GitHub-Actions handle shape — the two realisations are never mixed
// (a given AgenticJobAccess instance is exactly one arm), but keeping the
// shapes visually distinct aids debugging shared logs/audit trails.
const localHandlePrefix = "local:"

// localRunStatus is the in-memory run-status vocabulary the poll loop's Observe
// calls map subprocess/git outcomes into.
type localRunStatus int

const (
	localRunRunning localRunStatus = iota
	localRunSucceeded
	localRunFailed
)

// localRun is one tracked construction dispatch: an in-memory process record (per
// the brief — "'runs' tracked as local process records (in-memory + state
// commits)"; the state commits are the construct-verb MCP tool calls claude itself
// makes through cmd/aiarch-state-mcp, not this struct). mu guards every field below
// status after construction.
type localRun struct {
	handle PipelineHandle

	// episodeID and startedAt are set at CONSTRUCTION and never written again, so
	// they are readable without mu (the goroutine that mines the episode sees them
	// through the same happens-before edge that handed it the record).
	//
	// episodeID is the dispatch's episode id — the SAME dedup token the handle
	// carries and the trace file is named after (one identity, no second
	// spelling). It is EMPTY for a run that dispatches no agent (the local merge
	// job): an empty id is what tells mineEpisode there is no episode to report,
	// rather than an empty one.
	episodeID string
	startedAt time.Time

	// agentStep is the name of the spec step this run realises (agentStepOf), set
	// at construction and never written again. A failed run reports it as the
	// observation's FailedStep; "" when the run realises no single step.
	agentStep string

	mu         sync.Mutex
	status     localRunStatus
	diagnostic string
	// fingerprint is the gated run's progress fingerprint, "" unless its gates went red (checks or
	// edit scope) AND the run reached the model: a run that never reached it proves nothing about the work, so it can
	// never compare equal to the attempt before it.
	fingerprint string
	// reachedModel is whether the run reached the model (see classifyLocal); a venue job, which
	// runs no agent, has nothing to reach and reports true. cause and faultClass classify a failed
	// run, gateFailures name the checks that did not pass; all set with the terminal status.
	reachedModel bool
	cause        FailureCause
	faultClass   FaultClass
	gateFailures []string

	// traceTruncated records that this run's per-episode trace file is
	// INCOMPLETE — a write to it failed part-way through (see traceSink), so the
	// artifact trace_path.txt points at, and that the episode summary is mined
	// from, is missing an unknown suffix of claude's output. Kept on the run
	// record rather than left to a single log line because every downstream
	// reader treats the trace as authoritative: without this flag a truncated
	// trace is indistinguishable from a complete one. traceTruncationReason is
	// the underlying write fault. Both are set once, by awaitCompletion, under mu.
	traceTruncated        bool
	traceTruncationReason string

	// episode is the summary mined from this run's trace, published by
	// awaitCompletion at the SAME moment it records the terminal status. It is therefore nil
	// on every non-terminal observation by construction — a half-read stream is
	// never reported. Written once, then treated as immutable: ObserveAgenticJob
	// hands out a deep-enough copy.
	//
	// A gap's REASON is deliberately not kept here: it is logged at WARN, and
	// every operator-facing fact already reaches the caller through the
	// observation's Diagnostic (which is also all Task 7's Manager can read). A
	// second, unread copy on the record would be state nobody consults.
	episode *EpisodeSummary

	// work is the gated agent run's work facts (workFacts), set by awaitCompletion with the terminal
	// status and never written again; nil for every other run (an answer job, a merge, refresh or
	// venue job). ObserveAgenticJob hands out a deep copy.
	work *WorkFacts
}

// localExecAccess is the concrete local-executor AgenticJobAccess. It
// imports NO Temporal (layer rule, same as access — the idempotencyKey arrives as
// an ordinary rc.IdempotencyKey parameter).
type localExecAccess struct {
	repoURL     string   // the configured repo URL (file:// or plain local path — see localRepoPath)
	repoPath    string   // the shared repo's LOCAL filesystem path, derived from repoURL — the worktree host
	projectID   string   // AIARCH_PROJECT_ID stamped on the state-mcp process (name-as-identity)
	launcher    launcher // the subprocess allowlist, fixed at construction
	stateMCPBin string   // resolved absolute path to the compiled cmd/aiarch-state-mcp binary
	// stateToolVer is the task-spec generation the server carries
	// (projectstate.StateToolVersion, handed in by the composition root): stateMCPBin's
	// `version` must print exactly this before a gated run, or the run is refused as a
	// stale binary (R56).
	stateToolVer string
	runTimeout   time.Duration
	// checkGateTimeout is the fixed bound a LocalExecOption (WithCheckGateTimeout) set on the check
	// gate; zero means none was set, and readSpec derives the bound from the spec's check budgets.
	checkGateTimeout time.Duration

	// claudeBin is the Claude Code CLI, resolved on PATH ONCE at construction
	// (exec.LookPath) — the agent runtime every claude dispatch starts. When the
	// lookup failed, claudeBin is empty and claudeLookErr says why: the constructor
	// does not refuse (a DRYRUN or design-only local boot has no use for the CLI),
	// so the absence surfaces per-dispatch as the same pre-spawn Infrastructure
	// failure a missing binary always produced.
	claudeBin     string
	claudeLookErr error

	// gitMu serializes THIS instance's own worktree-add/rev-parse/worktree-remove
	// git subprocesses against the shared repo — worktree add/remove mutate the
	// shared .git/worktrees metadata, so keeping this instance's own git calls
	// sequential avoids racing our own metadata writes. V1 assumes one local
	// developer driving one construction pump at a time (known limitation, not a
	// deadlock/corruption risk within that scope).
	//
	// It guards NO push. Every receive-pack into the shared repo (the merge job's
	// push to main and its branch delete) runs under fwgithub.PushLocal, the
	// process-wide per-repo lock every in-process writer of this repo shares
	// (FIX-002); a private mutex could only ever serialise this instance against
	// itself, which is how the merge used to race projectstate's writes.
	gitMu sync.Mutex

	mu   sync.Mutex
	runs map[string]*localRun // keyed by dedupToken(idempotencyKey)
}

var _ AgenticJobAccess = (*localExecAccess)(nil)

// LocalExecOption tunes a local executor at construction.
type LocalExecOption func(*localExecAccess)

// WithCheckGateTimeout bounds the check gate by exactly d, a fixed override that wins over the
// bound derived from the spec's check budgets (d <= 0 keeps that derived bound). The venue's timeout path — a gate whose run-checks is cancelled while its
// make -> testgen -> go test tree runs — is only reachable in a test through this bound.
func WithCheckGateTimeout(d time.Duration) LocalExecOption {
	return func(a *localExecAccess) {
		if d > 0 {
			a.checkGateTimeout = d
		}
	}
}

// NewLocalExecAgenticJobAccess builds the local-executor realisation.
// repoURL must address a LOCAL repo — a file:// URL or a plain filesystem path
// (local mode always passes the same value the projectstate GitStore was
// configured with — cfg.ProjectStateGitRepoURL, a file:// path): the
// worktree-per-activity executor operates `git worktree` directly on that path,
// so a network URL is a configuration error (ContractMisuse). projectID is the
// AIARCH_PROJECT_ID value stamped on the state-mcp process (mirrors the
// workflow's github.event.repository.name; hooks.go derives it from the repo
// path's basename, name-as-identity); stateMCPBin is the resolved absolute path to
// the compiled cmd/aiarch-state-mcp binary (existence checked eagerly — a missing
// binary is a configuration error, not a per-dispatch surprise). runTimeout bounds
// one claude invocation (<=0 defaults to defaultLocalRunTimeout).
//
// Startup hygiene: runs `git worktree prune` once against the shared repo to
// clear STALE worktree registrations a crashed prior process left behind (the
// worktree dirs live under the OS temp dir, so the dirs themselves may already
// be gone while .git/worktrees metadata lingers and would block re-attaching
// the activity branch). Best-effort: a prune failure (e.g. the repo does not
// exist yet) is NOT a constructor error — the same fault surfaces per-dispatch
// with a proper diagnostic.
func NewLocalExecAgenticJobAccess(repoURL, projectID, stateMCPBin, stateToolVersion string, runTimeout time.Duration, opts ...LocalExecOption) (AgenticJobAccess, error) {
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob.NewLocalExecAgenticJobAccess: empty repoURL")
	}
	repoPath, err := localRepoPath(repoURL)
	if err != nil {
		return nil, err
	}
	stateMCPBin = strings.TrimSpace(stateMCPBin)
	if stateMCPBin == "" {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob.NewLocalExecAgenticJobAccess: empty stateMCPBin")
	}
	if _, err := os.Stat(stateMCPBin); err != nil {
		return nil, fwra.Wrap(fwra.ContractMisuse, err, "agenticjob.NewLocalExecAgenticJobAccess: aiarch-state-mcp binary not found")
	}
	// Absolute, so the launcher never execs it relative to a worktree it runs in.
	abs, err := filepath.Abs(stateMCPBin)
	if err != nil {
		return nil, fwra.Wrap(fwra.ContractMisuse, err, "agenticjob.NewLocalExecAgenticJobAccess: aiarch-state-mcp binary path")
	}
	stateMCPBin = abs
	stateToolVersion = strings.TrimSpace(stateToolVersion)
	if stateToolVersion == "" {
		return nil, fwra.New(fwra.ContractMisuse, "agenticjob.NewLocalExecAgenticJobAccess: empty stateToolVersion")
	}
	if runTimeout <= 0 {
		runTimeout = defaultLocalRunTimeout
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		projectID = "local"
	}
	_, _ = gitExec(repoPath, exec.Command("git", "worktree", "prune")) // best-effort startup hygiene, see doc comment

	// Task 8 earmark: hoist THE TRUST RULE (assertTraceSinkOutsideGitDir, defined
	// below with the trace-sink block it guards) to construction time too, so a
	// BARE shared repo fails loudly at boot rather than on the first dispatch. This
	// checks repoPath's OWN git dir rather than a per-activity worktree's (no
	// worktree exists yet at boot) — that is sufficient because bareness is a fixed
	// property of the shared repo: `git rev-parse --absolute-git-dir` reports
	// repoPath itself for EVERY worktree of a bare repo, and repoPath/.git for
	// every worktree of a non-bare one, so checking repoPath directly predicts what
	// every future worktree's own check would find. A rev-parse failure here (repo
	// not cloned yet, or not a repo at all) is tolerated, NOT a constructor error —
	// same best-effort posture as the prune call above; that failure mode surfaces
	// with its own diagnostic on first dispatch. openEpisodeTrace's per-dispatch
	// check stays in place regardless (defense in depth).
	if gitDir, gerr := absoluteGitDir(repoPath); gerr == nil {
		if terr := assertTraceSinkOutsideGitDir(repoPath, gitDir); terr != nil {
			return nil, terr
		}
	}

	claudeBin, claudeLookErr := exec.LookPath("claude")
	if claudeLookErr == nil && !filepath.IsAbs(claudeBin) {
		// A relative hit (a relative PATH entry) would be exec'd relative to the worktree the
		// agent controls: treat it as not found.
		claudeLookErr = fmt.Errorf("claude resolved to the relative path %q; an absolute path is required", claudeBin)
	}
	if claudeLookErr != nil {
		claudeBin = ""
	}
	access := &localExecAccess{
		repoURL:       repoURL,
		repoPath:      repoPath,
		projectID:     projectID,
		stateMCPBin:   stateMCPBin,
		launcher:      newLauncher(claudeBin, stateMCPBin),
		stateToolVer:  stateToolVersion,
		runTimeout:    runTimeout,
		claudeBin:     claudeBin,
		claudeLookErr: claudeLookErr,
		runs:          map[string]*localRun{},
	}
	for _, opt := range opts {
		opt(access)
	}
	return access, nil
}

// localRepoPath derives the shared repo's local filesystem path from the
// configured repoURL: a file:// URL is stripped to its path; a plain path is
// used as-is; anything with a non-file scheme (or scp-like host syntax) is a
// configuration error — a git worktree cannot span the network.
func localRepoPath(repoURL string) (string, error) {
	if p, ok := strings.CutPrefix(repoURL, "file://"); ok && p != "" {
		return p, nil
	}
	if strings.Contains(repoURL, "://") {
		return "", fwra.New(fwra.ContractMisuse, "agenticjob.NewLocalExecAgenticJobAccess: worktree executor requires a local file:// or plain-path repoURL, got "+repoURL)
	}
	return repoURL, nil
}

// localBranchName derives the SAME deterministic per-activity branch name
// constructactivity.go's activityBranchName computes ("activity/<id>") — see the
// file-header note on why this is duplicated rather than shared.
func localBranchName(activityID string) string { return "activity/" + activityID }

// SubmitAgenticJob converges the caller-supplied idempotencyKey on a
// single in-memory run record and returns its handle, spawning the claude
// subprocess ONLY on the first submit for a given key (idempotent convergence,
// mirroring actions.go's SubmitAgenticJob — same contract, different
// executor). A pre-spawn failure (git clone/checkout, missing dispatch inputs)
// returns an error and leaves NO run record, so a retry with the SAME key tries
// again cleanly; once the subprocess has started, Submit returns success and the
// eventual outcome is observable only via ObserveAgenticJob.
func (a *localExecAccess) SubmitAgenticJob(rc fwra.Context, spec PipelineSpec) (PipelineHandle, error) {
	if rc.IdempotencyKey.IsZero() {
		return "", fwra.New(fwra.ContractMisuse, "SubmitAgenticJob: empty idempotencyKey")
	}
	if err := validateSpec(spec); err != nil {
		return "", err
	}

	// DESIGN-JOB ARM (Phase-1 systemdesign + Phase-2 projectdesign; draft/critique/
	// answer). A design dispatch is discriminated by a NON-EMPTY "job_mode" dispatch
	// input: every design job the design Managers send stamps it (dispatchInputJobMode
	// in {systemdesign,projectdesign}manager.go → "draft"/"critique"/"answer"), while a
	// construct dispatch NEVER sets it (it carries component_id/activity_id instead) and
	// the local merge job is discriminated separately below by DispatchInputJobKey.
	// Design jobs carry NO ActivityID — their parameters ride DispatchInputs — so they
	// MUST branch BEFORE the construct/merge ActivityID requirement. This is exactly what
	// the GitHub-Actions arm already does (it dispatches design jobs with an empty
	// ActivityID; its Submit validates only the step graph, never ActivityID), so the two
	// rails agree on "ActivityID is construct-only".
	if jobMode := strings.TrimSpace(spec.DispatchInputs[dispatchInputJobModeKey]); jobMode != "" {
		return a.submitDesignJob(rc, spec, jobMode)
	}

	activityID := strings.TrimSpace(string(spec.ActivityID))
	if activityID == "" {
		return "", fwra.New(fwra.ContractMisuse, "SubmitAgenticJob: empty ActivityID")
	}
	// Policy-gated local merge job (local-merge-and-policy Commit 1): a dispatch
	// carrying DispatchInputs["job"]="merge" is NOT a claude run — it merges the
	// activity branch into the repo's default branch (and deletes the branch),
	// synchronously, recording a terminal run the Manager's existing observe poll
	// reads. The Manager sends this ONLY in the local (rail-dormant) profile,
	// AFTER the reviewEngine's ProposeReviews hold (its RequiresHuman verdict, if
	// any) has cleared — the RA stays policy-free (it executes; the Manager
	// decides). A merge conflict is a FAILED run with a diagnostic (the Manager's
	// intervention path), never a partial merge — the merge happens in a
	// throwaway clone and nothing is pushed unless it completed cleanly.
	if spec.DispatchInputs[DispatchInputJobKey] == DispatchJobMerge {
		return a.submitMergeJob(rc, activityID)
	}
	// The refresh job (FIX-038): main merged INTO activity/<id> before a task dispatches, so
	// the task works on what its siblings have already landed. Not a claude run either.
	if spec.DispatchInputs[DispatchInputJobKey] == DispatchJobRefresh {
		return a.submitRefreshJob(rc, activityID)
	}
	command := strings.TrimSpace(spec.DispatchInputs[dispatchInputCommandKey])
	if command == "" {
		return "", fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: missing DispatchInputs["command"]`)
	}
	componentID := spec.DispatchInputs[dispatchInputComponentIDKey]
	// The operator's steer for this attempt, when the Manager carried one (B1.4). It is
	// passed through VERBATIM — never trimmed — and absent from the rig when empty.
	operatorNote := spec.DispatchInputs[dispatchInputOperatorNoteKey]
	revision := spec.DispatchInputs[dispatchInputRevisionKey]

	taskBase := strings.TrimSpace(spec.DispatchInputs[DispatchInputTaskBaseSHA])
	if taskBase != "" && !gateCommitShape.MatchString(taskBase) {
		return "", fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: DispatchInputs["task_base_sha"] is not a full commit SHA`)
	}

	envelope, err := taskSpecEnvelopeOf(activityID, spec.DispatchInputs)
	if err != nil {
		return "", err
	}
	plan := constructDispatchPlan(a.dispatchProjectID(spec), activityID, command, componentID, operatorNote, revision)
	stampTaskSpecEnvelope(plan.rig, spec.DispatchInputs)
	plan.taskSpec = envelope
	plan.agentStep = agentStepOf(spec)
	plan.taskBase = taskBase
	return a.submitClaudeRun(rc, plan)
}

// dispatchedTaskSpec is the task-spec envelope a lifecycle dispatch carries: the
// activity and task the spec was resolved for and the hash the Manager resolved. The
// local sequence resolves the spec again over the worktree and holds the run to it
// (resolveTaskSpec, runGates). Zero for an ANSWER job (ruling R30) alone: an answer job
// is no lifecycle task and runs without a spec, exactly as before the task-spec wave.
// Every other dispatch carries a whole envelope or is refused (taskSpecEnvelopeOf).
type dispatchedTaskSpec struct {
	activityID, taskID, hash string
}

// dispatchIDShape is the seated templates' id_re: `/`-separated segments, each starting
// with a letter or digit, a dot only between two id characters. The "Validate dispatch
// inputs" step holds activity_id, task_id and revision to it (at most 128 characters,
// no newline — a regexp anchored on a single line cannot match one).
var dispatchIDShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_:-]*([.][A-Za-z0-9_:-]+)*(/[A-Za-z0-9][A-Za-z0-9_:-]*([.][A-Za-z0-9_:-]+)*)*$`)

// validDispatchID reports whether v has the templates' id shape.
func validDispatchID(v string) bool {
	return len(v) <= 128 && !strings.ContainsAny(v, "\r\n") && dispatchIDShape.MatchString(v)
}

// gated reports whether the run is held to a task spec: every run but an answer job (R30).
func (s dispatchedTaskSpec) gated() bool { return s.taskID != "" }

// specHashShape is a sha256 hex digest, the shape the seated templates' "Validate
// dispatch inputs" step holds spec_hash to.
var specHashShape = regexp.MustCompile(`^[0-9a-f]{64}$`)

// taskSpecEnvelopeOf reads the task-spec envelope off a lifecycle dispatch. Every
// lifecycle dispatch — construct, draft and critique alike, as the seated templates
// require — must carry the whole envelope, well formed: the activity, the task and the
// revision in the templates' id shape (the revision optional) and a sha256 spec hash, the
// shapes the seated templates' first step holds them to. A dispatch with no envelope at
// all is refused at Submit exactly as a partial or malformed one is: it can be held to no
// spec (ruling R41, closed by earmark E1). Only an answer job runs without one (R30):
// submitDesignJob never reads an answer job's envelope.
func taskSpecEnvelopeOf(activityID string, inputs map[string]string) (dispatchedTaskSpec, error) {
	s := dispatchedTaskSpec{
		activityID: strings.TrimSpace(activityID),
		taskID:     strings.TrimSpace(inputs[dispatchInputTaskIDKey]),
		hash:       strings.TrimSpace(inputs[dispatchInputSpecHashKey]),
	}
	revision := inputs[dispatchInputRevisionKey]
	switch {
	case s.taskID == "" && s.hash == "":
		return dispatchedTaskSpec{}, fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: a lifecycle dispatch carries no task spec envelope (DispatchInputs["task_id"], ["spec_hash"]): a lifecycle run is held to its task spec`)
	case !validDispatchID(s.activityID):
		return dispatchedTaskSpec{}, fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: a lifecycle dispatch names no valid activity id (DispatchInputs["activity_id"])`)
	case !validDispatchID(s.taskID):
		return dispatchedTaskSpec{}, fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: DispatchInputs["task_id"] is missing or not a valid task id: a lifecycle run is held to its task spec`)
	case !specHashShape.MatchString(s.hash):
		return dispatchedTaskSpec{}, fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: DispatchInputs["spec_hash"] is missing or not a sha256 hex digest`)
	case revision != "" && !validDispatchID(revision):
		return dispatchedTaskSpec{}, fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: DispatchInputs["revision"] is not a valid attempt id`)
	}
	return s, nil
}

// dispatchProjectID resolves the AIARCH_PROJECT_ID to stamp on a dispatch: the
// spec's authoritative ProjectID when the Manager supplied one, else the
// constructor-time fallback (hooks.go's repo-basename, name-as-identity). The
// fallback is WRONG whenever the repo directory is not named after the project
// (any local scratch/state repo): the rig then decodes-and-re-encodes the
// document under the wrong id, flipping project.json's identity on the session
// branch, and every later server-side branch write is refused by
// guardProjectIdentity — the failure that killed bench run
// run-20260811T211405Z-d661d7af at the very first Mission draft.
func (a *localExecAccess) dispatchProjectID(spec PipelineSpec) string {
	if id := strings.TrimSpace(string(spec.ProjectID)); id != "" {
		return id
	}
	return a.projectID
}

// submitDesignJob is the DESIGN arm of SubmitAgenticJob — the local-executor
// counterpart of aiarch-design.yml's draft job. It validates the design dispatch inputs
// (command + target_branch are REQUIRED; a missing one is ContractMisuse, exactly as the
// construct arm rejects a missing command), builds the design dispatch plan, and hands
// off to the SAME convergence + spawn machinery the construct arm uses (submitClaudeRun).
// It deliberately does NOT require ActivityID — see the SubmitAgenticJob
// discriminator note and designDispatchPlan.
func (a *localExecAccess) submitDesignJob(rc fwra.Context, spec PipelineSpec, jobMode string) (PipelineHandle, error) {
	command := strings.TrimSpace(spec.DispatchInputs[dispatchInputCommandKey])
	if command == "" {
		return "", fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: missing DispatchInputs["command"] for a design job`)
	}
	targetBranch := strings.TrimSpace(spec.DispatchInputs[dispatchInputTargetBranchKey])
	if targetBranch == "" {
		return "", fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: missing DispatchInputs["target_branch"] for a design job`)
	}
	artifactKind := strings.TrimSpace(spec.DispatchInputs[dispatchInputArtifactKindKey])
	// The operator's steer for this attempt, passed through VERBATIM (never trimmed), as
	// the construct arm does. An answer job is no lifecycle task, so the Manager never
	// sends it a note: one that arrives is refused rather than silently dropped.
	operatorNote := spec.DispatchInputs[dispatchInputOperatorNoteKey]
	if operatorNote != "" && jobMode == designJobModeAnswer {
		return "", fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: DispatchInputs["operator_note"] is not accepted on an answer job`)
	}
	plan := designDispatchPlan(a.dispatchProjectID(spec), jobMode, command, targetBranch, artifactKind, operatorNote)
	stampTaskSpecEnvelope(plan.rig, spec.DispatchInputs)
	// An answer job is no lifecycle task (ruling R30): no spec, no gates, the step
	// manifest's deny list as before. Every other design job is held to its spec.
	if jobMode != designJobModeAnswer {
		envelope, err := taskSpecEnvelopeOf(spec.DispatchInputs[dispatchInputActivityIDKey], spec.DispatchInputs)
		if err != nil {
			return "", err
		}
		plan.taskSpec = envelope
	}
	plan.agentStep = agentStepOf(spec)
	return a.submitClaudeRun(rc, plan)
}

// stampTaskSpecEnvelope stamps the task-spec envelope the Manager dispatched — the
// activity, the lifecycle task, the hash of the spec it resolved, and the attempt the job
// runs under — into the rig, each only when carried, so the attached aiarch-state server
// resolves the same task the cloud templates' AIARCH_* envelope names. The ONE place the
// envelope's keys are mapped, for both arms: a construct dispatch carries the activity and
// revision through constructDispatchPlan as well, with the same values. Resolving and
// gating the spec on this rail is the local sequence's (dispatch, runGates).
func stampTaskSpecEnvelope(rig map[string]string, inputs map[string]string) {
	for key, rigKey := range map[string]string{
		dispatchInputActivityIDKey: rigActivityIDKey,
		dispatchInputTaskIDKey:     rigTaskIDKey,
		dispatchInputSpecHashKey:   rigSpecHashKey,
		dispatchInputRevisionKey:   rigRevisionKey,
	} {
		if v := strings.TrimSpace(inputs[key]); v != "" {
			rig[rigKey] = v
		}
	}
}

// designJobModeAnswer is the job_mode of an answer job — the one design job that is
// not a lifecycle task and so runs without a task spec (ruling R30).
const designJobModeAnswer = "answer"

// rigActivityIDKey / rigTaskIDKey / rigSpecHashKey are rig variables of the task-spec
// envelope (cmd/aiarch-state-mcp's envActivityID / envTaskID; the spec hash the job is held to).
const (
	rigActivityIDKey = "AIARCH_ACTIVITY_ID"
	rigTaskIDKey     = "AIARCH_TASK_ID"
	rigSpecHashKey   = "AIARCH_SPEC_HASH"
)

// submitClaudeRun converges the caller-supplied idempotencyKey on a single in-memory
// run record and spawns the claude subprocess via the shared dispatch core from a
// fully-built localDispatchPlan. It is the common tail of BOTH the construct arm and
// the design arm (submitDesignJob): the arms differ ONLY in the plan they build
// (branch + create-off-main policy + AIARCH_* rig + prompt); the convergence + spawn +
// pre-spawn-rollback is identical. A pre-spawn failure leaves NO run record, so a retry
// with the SAME key tries again cleanly; once the subprocess has started, Submit returns
// success and the eventual outcome is observable only via ObserveAgenticJob
// (mirroring actions.go's probe-then-dispatch convergence, different executor).
func (a *localExecAccess) submitClaudeRun(rc fwra.Context, plan localDispatchPlan) (PipelineHandle, error) {
	token := dedupToken(rc.IdempotencyKey)
	handle := PipelineHandle(localHandlePrefix + token)

	a.mu.Lock()
	if existing, ok := a.runs[token]; ok {
		a.mu.Unlock()
		return existing.handle, nil
	}
	run := &localRun{handle: handle, status: localRunRunning, episodeID: token, startedAt: time.Now().UTC(), agentStep: plan.agentStep}
	a.runs[token] = run
	a.mu.Unlock()

	// THE EPISODE ID IS THE DEDUP TOKEN — deliberately no second identity and no
	// new randomness. token is already a filename-safe 32-hex sha256 digest of the
	// caller's idempotencyKey (dedupToken), so it is deterministic across retries:
	// the same activity re-dispatched writes the SAME <episodeId>.jsonl (truncated,
	// see openEpisodeTrace) and the handle the caller already holds names it.
	refused, err := a.dispatch(run, plan, token)
	if err != nil {
		a.mu.Lock()
		delete(a.runs, token)
		a.mu.Unlock()
		return "", err
	}
	if refused != "" {
		// The job itself refused to start the agent (its task spec drifted, or the
		// integration tests could not be generated): a TERMINAL failed run, as the
		// cloud job fails at that step — not a submit error a retry would repeat.
		run.mu.Lock()
		run.status = localRunFailed
		run.diagnostic = refused
		run.mu.Unlock()
	}
	return handle, nil
}

// localDispatchPlan carries the per-ARM variance the shared dispatch core (dispatch,
// below) needs to spawn ONE headless claude run. The construct arm and the design arm
// share every mechanism — worktree add, --mcp-config + Tier-2 sandbox --settings
// authoring, subprocess spawn, awaitCompletion's ref-advanced success gate — and differ
// ONLY in these fields. Building the plan is the arm's whole job; running it is
// arm-agnostic.
type localDispatchPlan struct {
	// branch is the git branch the worktree checks out and claude commits onto: the
	// construct arm's activity/<id>, or the design arm's session branch (target_branch).
	// BOTH arms lean on addWorktree's re-attach-or-create-off-main behavior: on the local
	// (rail-dormant) profile the executor is the only git-owning party, so a missing branch
	// is created fresh off main on first use — see addWorktree for the cloud-vs-local
	// asymmetry.
	branch string
	// worktreeLabel names the branch class in the worktree-add error diagnostic
	// ("activity-branch" / "design session-branch").
	worktreeLabel string
	// rig is the AIARCH_* ambient-context envelope stamped on BOTH claude's own process
	// env (claudeSubprocessEnv) AND the attached aiarch-state MCP server
	// (writeStateMCPConfig), EXCLUDING AIARCH_STATE_ROOT — dispatch stamps that = the
	// worktree dir it creates (not known until dispatch runs).
	rig map[string]string
	// prompt is the exact claude -p prompt. Construct: "/<command> <component> <activity>"
	// (aiarch-construct.yml's prompt step). Design: "/<command>" with no args
	// (aiarch-design.yml's draft step).
	prompt string
	// command is the bare slash-command slug (no leading "/", no arguments) this
	// dispatch runs — the STEP MANIFEST KEY. It drives the scoping decisions that
	// all have to agree, which is why it is carried once here rather than re-parsed
	// out of prompt at each site: the seated .claude subset (seatPromptSurface), the
	// MCP tool surface (stamped as AIARCH_COMMAND in rig, read by
	// cmd/aiarch-state-mcp), and, for an answer job only, the built-in tool
	// complement (the settings file's permissions.deny).
	command string
	// taskSpec is the task-spec envelope the run is held to: the job resolves the
	// spec over its worktree, refuses a drifted one, runs the agent on the spec's
	// model and built-in tools, and gates the result on its edit scope and checks.
	// Zero for an answer job (ruling R30).
	taskSpec dispatchedTaskSpec
	// agentStep is the spec step this one agent run realises (agentStepOf) — the
	// step a failed run is attributed to.
	agentStep string
	// taskBase is the task base the dispatch carried (DispatchInputTaskBaseSHA), a full SHA or "":
	// the base a gated run's work facts are measured from.
	taskBase string
}

// agentStepOf names the spec step a local agent run realises. This arm runs the
// WHOLE spec as one claude process, so a failure is attributable to a step only
// when the spec has exactly one; a multi-step spec yields "" — the run failed,
// but which of its steps did is not observable from the one process outcome.
func agentStepOf(spec PipelineSpec) string {
	if len(spec.Steps) != 1 {
		return ""
	}
	return spec.Steps[0].Name
}

// constructDispatchPlan builds the plan for a CONSTRUCTION dispatch: the activity branch
// (created off main if absent — nobody else opens it in the local profile), the construct
// AIARCH_* rig (JOB_MODE=construct + component/activity), and the "/<command> <component>
// <activity>" prompt — the exact shape aiarch-construct.yml's prompt step + MCP-config
// env emit.
//
// operatorNote is the operator's steer for this attempt (DispatchInputs["operator_note"],
// plan B1.4; designDispatchPlan stamps it the same way for design draft/critique). It is stamped into the rig as AIARCH_OPERATOR_NOTE ONLY when non-empty, so
// a no-note dispatch's rig is exactly the pre-note envelope. The rig is exec env and
// writeStateMCPConfig encodes it with json.MarshalIndent, so the note needs no quoting
// here and can break neither the process env nor the MCP config (amendment §C, H10).
// It never rides the prompt, whose positional arguments it would corrupt.
//
// revision is the attempt the dispatch runs under (DispatchInputs["revision"]), stamped as
// AIARCH_REVISION when the Manager carried one: the integration job's record-check-run
// stamps it on the CheckRun, and the testing gate matches it against the attempt its
// round judges.
func constructDispatchPlan(projectID, activityID, command, componentID, operatorNote, revision string) localDispatchPlan {
	branch := localBranchName(activityID)
	rig := map[string]string{
		"AIARCH_PROJECT_ID":    projectID,
		"AIARCH_JOB_MODE":      "construct",
		"AIARCH_COMPONENT_ID":  componentID,
		"AIARCH_ACTIVITY_ID":   activityID,
		"AIARCH_TARGET_BRANCH": branch,
		"AIARCH_COMMAND":       command,
	}
	if operatorNote != "" {
		rig[rigOperatorNoteKey] = operatorNote
	}
	if revision != "" {
		rig[rigRevisionKey] = revision
	}
	return localDispatchPlan{
		branch:        branch,
		worktreeLabel: "activity-branch",
		command:       command,
		rig:           rig,
		prompt:        "/" + command + " " + componentID + " " + activityID,
	}
}

// rigOperatorNoteKey is the rig variable cmd/aiarch-state-mcp reads the note from
// (its envOperatorNote).
const rigOperatorNoteKey = "AIARCH_OPERATOR_NOTE"

// rigRevisionKey is the rig variable record-check-run reads the run's revision from
// (cmd/aiarch-state-mcp's envRevision).
const rigRevisionKey = "AIARCH_REVISION"

// designDispatchPlan builds the plan for a DESIGN dispatch, MIRRORING the seated
// aiarch-design.yml draft job field-for-field:
//
//   - Worktree on target_branch (the design SESSION branch). The cloud draft job checks
//     out prior_state_ref, then its "Refresh the session branch from main" step does
//     `git checkout -B target_branch origin/target_branch` — so the working tree the
//     agent actually drafts on is the session-branch tip. Worktree-on-target_branch is
//     the faithful local equivalent. CLOUD-vs-LOCAL BRANCH-STAGING ASYMMETRY: on the
//     cloud rail the session branch is created SERVER-SIDE before dispatch (systemdesign
//     beginSession → sourceControlAccess.OpenBranch). On the LOCAL profile that rail is
//     DORMANT (sourceControlAccess is nil — no branch/PR ops), so nothing stages it and
//     the executor creates it off main on FIRST use (addWorktree). A mid-session redraft/
//     critique/answer re-attaches to the existing branch's tip. See addWorktree.
//   - The AIARCH_* envelope is the EXACT set aiarch-design.yml's "Write the aiarch-state
//     MCP config" step stamps (and that cmd/aiarch-state-mcp/session.go reads):
//     AIARCH_PROJECT_ID, AIARCH_ARTIFACT_KIND, AIARCH_JOB_MODE, AIARCH_TARGET_BRANCH,
//     AIARCH_STATE_ROOT (the last stamped by dispatch = the worktree dir). NO
//     AIARCH_COMPONENT_ID (construct-only); the task-spec envelope (AIARCH_ACTIVITY_ID,
//     AIARCH_TASK_ID, AIARCH_SPEC_HASH, AIARCH_REVISION) is stamped by submitDesignJob.
//   - prior_state_ref is NOT in the envelope: the design template stamps no such var
//     (session.go reads none), it is the cloud CHECKOUT ref only, and the local
//     worktree-on-target_branch already reproduces the same working state — so this arm
//     does not read it.
//   - operatorNote is the OPTIONAL operator_note input (optional in aiarch-design.yml's
//     draft job exactly as in aiarch-construct.yml): the operator's steer for this
//     attempt, stamped verbatim as AIARCH_OPERATOR_NOTE ONLY when non-empty, so a no-note
//     design dispatch's rig is unchanged.
//   - The prompt is exactly "/<command>" (no args) — the aiarch-design.yml draft step's
//     prompt, vs the construct step's "/<command> <component> <activity>".
func designDispatchPlan(projectID, jobMode, command, targetBranch, artifactKind, operatorNote string) localDispatchPlan {
	rig := map[string]string{
		"AIARCH_PROJECT_ID":    projectID,
		"AIARCH_ARTIFACT_KIND": artifactKind,
		"AIARCH_JOB_MODE":      jobMode,
		"AIARCH_TARGET_BRANCH": targetBranch,
		"AIARCH_COMMAND":       command,
	}
	if operatorNote != "" {
		rig[rigOperatorNoteKey] = operatorNote
	}
	return localDispatchPlan{
		branch:        targetBranch,
		worktreeLabel: "design session-branch",
		command:       command,
		rig:           rig,
		prompt:        "/" + command,
	}
}

// Design/construct DispatchInputs keys — the wire contract with the seated workflow
// templates' workflow_dispatch.inputs (method-assets aiarch-design.yml.tmpl /
// products/.../aiarch-construct.yml) and the Managers that SET them
// ({systemdesign,projectdesign,construction} dispatchInput* constants). This realisation
// reads them as bare literals — the yml template is the single source of truth (the RA
// owns no shared Go constant with the Managers), and a named constant here documents each
// key + its meaning. (The local-only "job"/"merge" job-routing vocabulary the RA DOES own
// — DispatchInputJobKey / DispatchJobMerge — is exported instead, because the Manager sets
// it and it appears in no yml template.)
const (
	// dispatchInputJobModeKey is the DESIGN-vs-construct discriminator: every design
	// dispatch (draft/critique/answer) sets it; a construct dispatch never does (it
	// carries component_id/activity_id instead). A non-empty value routes Submit to the
	// design arm. Its value is also stamped as AIARCH_JOB_MODE in the design envelope.
	dispatchInputJobModeKey = "job_mode"
	// dispatchInputArtifactKindKey is the typed Method artifact kind a design job drafts/
	// critiques (e.g. "Mission", "Volatilities"); stamped as AIARCH_ARTIFACT_KIND.
	dispatchInputArtifactKindKey = "artifact_kind"
	// dispatchInputTargetBranchKey is the design SESSION branch the job worktrees on and
	// commits to; stamped as AIARCH_TARGET_BRANCH.
	dispatchInputTargetBranchKey = "target_branch"
	// dispatchInputCommandKey is the .claude slash-command slug both arms run; the design
	// prompt is exactly "/<command>", the construct prompt appends the component+activity.
	dispatchInputCommandKey = "command"
	// dispatchInputComponentIDKey is the construct-arm component the run targets; stamped
	// as AIARCH_COMPONENT_ID and appended to the construct prompt.
	dispatchInputComponentIDKey = "component_id"
	// dispatchInputOperatorNoteKey is the OPTIONAL input of BOTH construct and design
	// (draft/critique) dispatches carrying the operator's steer for this attempt (plan
	// B1.4), set by the Manager only when a note is pending. Like every dispatch input it
	// rides the generic DispatchInputs (no contract change): the GitHub arm passes it
	// through as the seated workflow's `operator_note` input; this local arm stamps it into
	// the rig as AIARCH_OPERATOR_NOTE (constructDispatchPlan, designDispatchPlan). An
	// answer job takes none.
	dispatchInputOperatorNoteKey = "operator_note"
	// dispatchInputRevisionKey is the OPTIONAL construction input naming the attempt the
	// job runs under ("<activity>:<task>:<n>"). The GitHub arm passes it through as the
	// seated construct workflow's `revision` input (stamped as AIARCH_REVISION); this
	// local arm stamps it into the rig (constructDispatchPlan).
	dispatchInputRevisionKey = "revision"
	// dispatchInputTaskIDKey / dispatchInputSpecHashKey are the agent task spec envelope
	// both arms carry (the seated templates require them): the lifecycle task the job runs
	// and the hash of the spec the Manager resolved for it. Stamped into the rig as
	// AIARCH_TASK_ID / AIARCH_SPEC_HASH (stampTaskSpecEnvelope).
	dispatchInputTaskIDKey   = "task_id"
	dispatchInputSpecHashKey = "spec_hash"
	// dispatchInputActivityIDKey is the activity a DESIGN job runs under (construct jobs
	// carry it as the spec's ActivityID); stamped as AIARCH_ACTIVITY_ID.
	dispatchInputActivityIDKey = "activity_id"
)

// dispatch performs the synchronous prep (git-worktree-add the plan's branch, seat the
// prompt surface, write the ephemeral --mcp-config + sandbox --settings, resolve and hold
// the run to its task spec, start claude) and, once the subprocess is genuinely running,
// hands the rest off to awaitCompletion in a goroutine. It is the SHARED core of both the
// construct arm and the design arm — everything arm-specific (branch, create-off-main
// policy, AIARCH_* rig, prompt, task-spec envelope) arrives in the plan; this function is
// arm-agnostic. episodeID is the submit dedup token (see submitClaudeRun): it names the
// per-episode trace file this dispatch tees claude's whole stdout stream into.
//
// THE LOCAL SEQUENCE mirrors the seated construct and design templates step for step, so
// the two venues gate a run the same way:
//
//  1. keep check output out of commits (R28: .git/info/exclude);
//  2. resolve the task spec over the worktree — the branch tip the server hashed (R31/R34;
//     nothing here merges main into it: the walk's refresh job did that BEFORE the hash,
//     FIX-038) — and REFUSE the run when its hash
//     differs from the dispatched one; capture the edit-scope base and main SHAs (R26);
//  3. generate the component's generated half (and, for the integration task, its scenario
//     tests) and COMMIT it onto the branch as the job's own platform-authored commit; the
//     gate's base is the tip after that commit, so the agent's diff never holds it;
//  4. run the agent on the spec's model and built-in tool allowlist;
//  5. the edit-scope gate;
//  6. the check gate;
//  7. the CheckRun record, red or green.
//
// Steps 5–7 are awaitCompletion's runGates: they run whatever the agent's outcome (the
// templates' always()) and fail the run on a red gate.
//
// An answer job (ruling R30) skips 2, 3 and 5–7 and runs as before, on the step manifest's
// deny list.
//
// Return values: a non-nil error is a genuine pre-spawn submit failure (no run record
// survives it, so a retry starts clean); a non-empty refused is the job's own refusal to
// start the agent — a terminal failed run, as the cloud job fails at that step.
func (a *localExecAccess) dispatch(run *localRun, plan localDispatchPlan, episodeID string) (refused string, err error) {
	branch := plan.branch

	// The worktree lives under a throwaway parent temp dir (NEVER inside the
	// user's checkout): the OS temp reaper is the backstop for crash leftovers,
	// and `git worktree prune` clears the matching metadata. The worktree itself
	// is a SUBDIR of the parent (localWorktreeName) because `git worktree add`
	// wants a path it can own; git disambiguates the .git/worktrees entry name
	// itself if two dispatches' basenames collide. The parent also holds claude's
	// two config files and the resolved task spec, at fixed names BESIDE the
	// worktree (claudeCommand says why).
	parentDir, err := os.MkdirTemp("", "aiarch-construct-*")
	if err != nil {
		return "", fwra.Wrap(fwra.Infrastructure, err, "localexec: create work dir")
	}
	workDir := filepath.Join(parentDir, localWorktreeName)
	ownWorkDir := true
	var workspaces []workspaceWorktree
	defer func() {
		if ownWorkDir {
			a.gitMu.Lock()
			_ = removeWorktree(a.repoPath, workDir) // best-effort cleanup
			a.gitMu.Unlock()
			a.removeWorkspaceWorktrees(workspaces)
			_ = os.RemoveAll(parentDir)
		}
	}()

	a.gitMu.Lock()
	beforeSHA, gitDir, addErr := addWorktree(a.repoPath, branch, parentDir)
	a.gitMu.Unlock()
	if addErr != nil {
		return "", fwra.Wrap(fwra.Infrastructure, addErr, "localexec: add "+plan.worktreeLabel+" worktree")
	}

	// rig is the SAME fixed AIARCH_* ambient-context envelope stamped on BOTH
	// the attached aiarch-state MCP server's env (writeStateMCPConfig) and this
	// process's OWN env allowlist (claudeSubprocessEnv) — see the SECURITY
	// POSTURE doc block above claudeCommand for why both matter. The arm built every
	// entry except AIARCH_STATE_ROOT, which is stamped here = the worktree dir this
	// dispatch just created (not knowable until now); the plan's rig map is created
	// fresh per submit, so mutating it is race-free.
	rig := plan.rig
	rig["AIARCH_STATE_ROOT"] = workDir
	// The sidecar the agent's state session appends a refused write to (writerefusals.go): beside the
	// worktree, never in it, so a sweeping commit of the worktree can neither include nor lose it.
	rig[rigRefusalsKey] = refusalsPath(parentDir)

	// Steps 1–3 of the local sequence (see the doc comment): the task spec the agent
	// runs on, and the gate inputs captured before the agent can move any ref. They run
	// BEFORE the agent's surface is seated because the spec says whether there is an agent:
	// a JOB task (the M-ACCEPT milestone's acceptance run) is run by the venue alone, so it
	// needs no claude, no prompt surface and no MCP config.
	var gate *localGate
	var why string
	gate, workspaces, why, err = a.prepareGateAndWorkspaces(plan.taskSpec, parentDir, workDir, gitDir, branch, beforeSHA, rig)
	if err != nil || why != "" {
		return why, err
	}
	// The branch tip the worktree was added at, before the job's generated commit: the base a run's
	// work facts are measured from when the dispatch carried no task base.
	worktreeBase := beforeSHA
	// One base for the run: the tip after the job committed its generated output (the edit
	// scope's base and the "agent advanced the branch" anchor), never the pre-generation tip.
	beforeSHA = gate.baseOr(beforeSHA)
	if gate.isJob() {
		// The gates run off the submit path and the run's phase is theirs: succeeded iff every
		// gate is green, a red check being the run's verdict and not a reason it never started.
		ownWorkDir = false
		go a.runJob(run, completionScope{branch: branch, beforeSHA: beforeSHA, parentDir: parentDir, workDir: workDir, gate: gate, workspaces: workspaces})
		return "", nil
	}
	if a.claudeBin == "" {
		return "", fwra.Wrap(fwra.Infrastructure, a.claudeLookErr, "localexec: failed to start claude subprocess (the Claude Code CLI was not on PATH when this executor was built)")
	}

	// Materialize the .claude prompt surface into the worktree BEFORE spawning claude —
	// the local mirror of the step BOTH seated workflow templates run right after checkout
	// ("Materialize the .claude prompt surface", aiarch-{design,construct}.yml.tmpl:
	// `aiarch-state-mcp seat-assets --dest .`). Operated repos gitignore .claude and rely
	// on this runtime render; without it the worktree has NO .claude/commands, the thin
	// "/<command>" slash-command dispatch does not resolve, and claude exits in ~20ms
	// ("Unknown command: /<command>", num_turns=0) having committed nothing — the observed
	// local-arm no-commit failure. Pre-spawn, so a failure returns cleanly (the deferred
	// worktree cleanup runs) and a retry re-seats from scratch, exactly like the worktree-add
	// failure above.
	if err := seatPromptSurface(workDir, plan.command); err != nil {
		return "", err
	}
	if err := writeStateMCPConfig(parentDir, a.stateMCPBin, rig); err != nil {
		return "", err
	}
	if gate.agentBarred() {
		// The scenario tests could not be generated: the agent never starts, but the
		// gates still run and record their evidence (the templates' always() gates run
		// after a failed step), and the run fails. They run off the submit path.
		ownWorkDir = false
		go a.gateWithoutAgent(run, completionScope{branch: branch, beforeSHA: beforeSHA, parentDir: parentDir, workDir: workDir, gate: gate, workspaces: workspaces})
		return "", nil
	}

	// Worktree-mode filesystem scope (see the SECURITY POSTURE doc block): the
	// sandboxed Bash tool must be able to write (a) the worktree itself (cwd —
	// also the sandbox's own default, declared explicitly so the posture does not
	// depend on cwd inference) and (b) the SHARED repo's git dir — a worktree's
	// `git commit` writes .git/worktrees/<id> metadata, shared objects, and the
	// activity branch ref, all of which live OUTSIDE the worktree cwd. A gated run's
	// built-in tools are the spec's --tools allowlist (claudeCommand); only an answer
	// job keeps the step manifest's deny list (ruling R30).
	settings := claudeSettings{
		sandboxed:       !allowUnsandboxedFromEnv(),
		allowedDomains:  sandboxAllowedDomains(a.repoURL),
		allowWritePaths: append([]string{workDir, gitDir, buildCacheDir(parentDir), lintCacheDir(parentDir)}, workspaceSandboxPaths(workspaces)...),
		disallowedTools: gate.deniedTools(plan.command),
		hooks:           seatedHooks(workDir),
	}
	if err := writeClaudeSettings(parentDir, settings); err != nil {
		return "", err
	}

	// The per-episode trace sink, opened AFTER gitDir is known because THE TRUST
	// RULE is stated against it (see the SP1 CAPTURE SEAM block): the sink must sit
	// outside the write allowlist just handed to the sandbox. A refusal here is a
	// genuine pre-spawn dispatch failure like every other step above — no run
	// record survives it, so a retry against a fixed configuration starts clean.
	tracePath, traceFile, err := a.openEpisodeTrace(episodeID, gitDir)
	if err != nil {
		return "", err
	}
	ownTrace := true
	defer func() {
		if ownTrace {
			_ = traceFile.Close()
			_ = os.Remove(tracePath) // a run that never spawned leaves no empty trace behind
		}
	}()

	runCtx, runCancel := context.WithTimeout(context.Background(), a.runTimeout)
	cmd := claudeCommand(runCtx, a.launcher, a.claudeBin, gate.agentModel(), gate.agentTools(), gate.agentSpecPath())
	cmd.Dir = workDir
	// The agent's Bash tool can build: GOCACHE points inside the write allowlist, where the
	// default cache would be denied. Only this process gets it, so the gate keeps the warm
	// host cache. GOLANGCI_LINT_CACHE is per job too, inside the write allowlist, so the agent's
	// run_checks never replays another checkout's cached lint positions. The module graph is the
	// operator's: the module-resolution keys (moduleEnvKeys) cross as this process holds them, so
	// the agent reads the operator's module cache (read-only to the sandbox, which has no module
	// network) and a module missing from it is expected. A version bump is the job's to resolve:
	// the gate runs the spec's regenerations outside the sandbox (runRegenerations).
	cmd.Env = append(cmd.Env, claudeSubprocessEnv(rig)...)
	cmd.Env = append(cmd.Env, "GOCACHE="+buildCacheDir(parentDir), "GOLANGCI_LINT_CACHE="+lintCacheDir(parentDir))
	cmd.Env = append(cmd.Env, allowlistedEnvFor(moduleEnvKeys)...)
	// The seated PreToolUse hook runs `aiarch-state-mcp guard-edit` through PATH (and is a silent
	// no-op when it is absent), so the job's own state tool leads the agent's PATH.
	cmd.Env = a.withGuardOnPath(cmd.Env, parentDir)
	// The prompt rides stdin, never argv (claudeCommand says why).
	cmd.Stdin = strings.NewReader(plan.prompt + workspacePromptNote(workspaces) + gate.regeneratePromptNote())
	// SIGTERM-then-bounded-pipe-close, the SAME shutdown mechanism serverchild.go's
	// startServerChild / claudecli.go's Generate already use for a supervised
	// subprocess — reused here per the task's explicit precedent guidance.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = localExecWaitDelay
	// THE TEE: the whole stream-json event stream goes to the durable trace file,
	// and only a BOUNDED tail is retained in memory for the diagnostic path (see
	// the SP1 CAPTURE SEAM block). stderr stays a plain unbounded buffer — claude's
	// diagnostic stream is small and is already surfaced verbatim.
	// The sink is a NAMED local, not an inline literal: awaitCompletion reads its
	// .err after the run to decide whether the trace it just wrote is complete.
	sink := &traceSink{file: traceFile, path: tracePath}
	var tail tailBuffer
	var stderr bytes.Buffer
	cmd.Stdout = io.MultiWriter(sink, &tail)
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		runCancel()
		return "", fwra.Wrap(fwra.Infrastructure, err, "localexec: failed to start claude subprocess")
	}

	// Ownership of parentDir (the worktree, claude's config files and the resolved
	// spec) and the trace file passes to awaitCompletion.
	ownWorkDir = false
	ownTrace = false
	go a.awaitCompletion(runCtx, run, cmd, runCancel, completionScope{
		branch: branch, beforeSHA: beforeSHA, parentDir: parentDir, workDir: workDir, gate: gate, workspaces: workspaces,
		taskBase: plan.taskBase, worktreeBase: worktreeBase,
	}, sink, &tail, &stderr)
	return "", nil
}

// ---------------------------------------------------------------------------
// THE TASK SPEC ON THE LOCAL RAIL (agent task spec §5.2; dispatch's doc comment).
// The seated construct and design templates hold every lifecycle job to the task spec
// the server dispatched: they resolve it again over their checkout and refuse a drifted
// one, run the agent on its model and built-in tools, then gate the agent's commits on
// its edit scope and its checks and record the check run as evidence, red or green.
// This rail runs the same sequence through the same binary (aiarch-state-mcp's
// task-spec, edit-scope, run-checks and record-check-run), so a local run and a cloud
// run of one task are judged alike. THE BOUNDARY (E3, closing R27): the gates run after the
// agent, in a fresh worktree of the commit it left under a temp root of their own, by a spec
// re-resolved there (runGates, freshGate), so they judge what the agent committed and nothing it
// left beside it. The agent still shares the machine, the uid and the shared git dir with them;
// what that leaves open is listed at freshGate.
// ---------------------------------------------------------------------------

// completionScope is what awaitCompletion needs of the dispatch beyond the process: the
// branch and its tip before the agent, the dirs to remove, and the gates (nil for an
// answer job, which has none).
type completionScope struct {
	branch, beforeSHA  string
	parentDir, workDir string
	gate               *localGate
	// workspaces are the run's workspace repo worktrees, removed with the primary one.
	workspaces []workspaceWorktree
	// taskBase is the task base the dispatch carried ("" when none) and worktreeBase the branch tip
	// the worktree was added at, before the job's generated commit: a run's work facts are measured
	// from taskBase, else from worktreeBase (workFacts).
	taskBase, worktreeBase string
}

// localGate is one gated run's resolved task spec and the gate inputs the job captured
// before the agent could move any ref (R26).
type localGate struct {
	stateMCPBin string
	launcher    launcher // the access's construction-time allowlist
	// specPath is the spec task-spec wrote, beside the worktree (never inside it,
	// where the agent could stage or rewrite it).
	specPath string
	// env is the gate subprocesses' env (gateEnv): an allowlist of what the toolchains
	// need, never this process's secrets, with the run's AIARCH_* rig on top —
	// record-check-run writes the state document the rig's AIARCH_STATE_ROOT names, at
	// the rig's AIARCH_REVISION.
	env []string
	// model and builtin are the spec's model id and built-in tool allowlist.
	model   string
	builtin []string
	// job marks a venue job (the spec's identity.kind): no agent runs it, so the gates are its
	// whole run (runJob).
	job bool
	// integration marks the integration task, whose scenario tests the job generates
	// before the agent, in the project's module dir (ruling R43); genFailure is why that
	// generation failed ("" when it did not run or succeeded).
	integration bool
	genFailure  string
	// genRefusedBy is the generator whose step produced genFailure ("make gen-models", the
	// generator argv's first words, "make gen-tests" or "commit generated output"), "" with no
	// failure: the refusal's structured half, held next to its message (ISS-034-3).
	genRefusedBy string
	// genHostFault says genFailure is the host's or the venue's, not the committed design's: a
	// step the host could not run to an answer (a time bound's kill, a command that never
	// started, a fetch the network refused, an unreadable state document, a failed git commit).
	// Such a failure is not a GenerationRefused, since a re-dispatch can cure it.
	genHostFault bool
	// contracts are the contracts whose generated Go the job writes before the agent runs
	// (the spec's contracts): this component's own, on construction and integration alike.
	contracts []string
	// generators are the `go tool` runs the spec names for the task, after the contracts:
	// the composition root at integration, the web project for a browser surface.
	generators [][]string
	// generated are the repo-relative paths those generators write (the spec's generated), which a
	// run's net work never counts (netWorkPaths).
	generated []string
	// fingerprint is the red run's progress fingerprint (progressFingerprint: checks or edit scope
	// red, every gate having run), "" otherwise.
	fingerprint string
	// specHash is the dispatched spec's hash, which the job held the resolved spec to.
	specHash string
	// specSum is the sha256 of the spec file's bytes as the gate re-resolved them (freshGate), taken
	// before any check ran: the spec the checks must not have rewritten (verifySpecIntact).
	specSum string
	// branch is the branch the run is gated on — the activity (or session) branch the
	// check gate and the record always land on, whatever the agent left checked out.
	branch string
	// baseSHA is the branch tip before the agent and mainSHA main's tip then ("" when
	// the repo has no main: the edit scope then judges the whole base..head diff).
	baseSHA, mainSHA string
	// workspaces are the workspace repos' worktrees of the run (addWorkspaceWorktrees): the
	// edit-scope gate judges their diffs beside the project's own.
	workspaces []workspaceWorktree
	// attempt names the run in its run id: the dispatch's revision (attempt id), else
	// activity:task.
	attempt  string
	revision string
	// resultsRoot is the absolute dir a local CheckRun's results are kept under
	// (localResultsDir); the run records them repo-relative, as localResultsRoot/<run>.
	resultsRoot string
	// checkTimeout bounds the check gate: the fixed override when one was set at construction, else
	// the bound readSpec derives from the spec's check budgets (checkGateBound).
	checkTimeout time.Duration
	// regenerate are the spec's module regenerations, in order (runRegenerations).
	regenerate []regeneration
	// task and rig are what the spec was resolved from (the dispatch's ids and hash, and the run's
	// AIARCH_* rig), and specAt the commit it was resolved over: the branch tip before the job's
	// generated output and the agent. The gates re-resolve the spec from them in their own fresh
	// directory (freshGate) rather than trusting the file the agent had beside it.
	task   dispatchedTaskSpec
	rig    map[string]string
	specAt string
}

// The fixed names and bounds of the local sequence.
const (
	// localSpecFile is the resolved spec's name in dispatch's parentDir.
	localSpecFile = "spec.json"
	// checkResultsDir / testResultsDir are where run-checks writes its results and the
	// scenario checks their result trees, at the worktree root (the cloud artifact's
	// two roots). Both are kept out of commits (excludeCheckOutput).
	checkResultsDir = "check-results"
	testResultsDir  = "test-results"
	// scenarioTemporalDir is where the scenario host keeps its Temporal database, at the
	// module root: unanchored, because the module root need not be the repo root.
	scenarioTemporalDir = ".temporal/"
	// localResultsRoot is the repo-relative dir, in the shared repo's own checkout, a
	// local CheckRun's results are kept under: the CheckRun's artifact is
	// `.aiarch/test-results/<run>`, which the artifact access's local test-run store
	// resolves against the repo it serves.
	localResultsRoot = ".aiarch/test-results"
	// localTaskIntegration is the lifecycle task whose scenario tests the job
	// generates before the agent (the templates key it on the task, not the phase).
	localTaskIntegration = "integration"
	// gateStepTimeout bounds one task-spec, edit-scope or record-check-run call and the
	// scenario-test generation. The check gate's bound is not fixed: see checkGateBound.
	gateStepTimeout = 15 * time.Minute
	// checkGateFloor is the least the check gate is allowed (the templates' checks-step
	// timeout-minutes: 45), whatever the spec's budgets sum to.
	checkGateFloor = 45 * time.Minute
	// checkGateSlack is added to the sum of the spec's check budgets: run-checks' per-batch slack,
	// the builds it runs, and the writing of its results.
	checkGateSlack = 10 * time.Minute
	// checkDefaultBudget is what a check naming no budget counts at: R8's largest run-checks
	// default.
	checkDefaultBudget = 900 * time.Second
	// versionProbeTimeout bounds `aiarch-state-mcp version`: it prints a constant, and a
	// binary too old to know the subcommand falls into MCP server mode, which reads EOF
	// on its closed stdin and exits — so a long wait means something else is wrong.
	versionProbeTimeout = 30 * time.Second
)

// specModelShape / specToolShape are the plain shapes the templates hold the spec's
// model id and each built-in tool name to before they reach claude's argv: a model
// starts with a letter or digit (so it is never read as a flag), a tool name holds no
// comma (the list separator) or space.
var (
	specModelShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\[\]-]*$`)
	specToolShape  = regexp.MustCompile(`^[A-Za-z0-9_():*.-]+$`)
)

// resolvedTaskSpec is the slice of the spec JSON task-spec writes that the local
// sequence reads (the RA decodes it itself: it may not import projectstate's types).
type resolvedTaskSpec struct {
	Identity struct {
		Kind string `json:"kind"`
	} `json:"identity"`
	Model struct {
		ID string `json:"id"`
	} `json:"model"`
	Tools struct {
		Builtin *[]string `json:"builtin"`
	} `json:"tools"`
	Contracts []string `json:"contracts"`
	// Generated are the repo-relative paths the task's generators write: never the agent's work
	// (netWorkPaths).
	Generated []string `json:"generated"`
	Generate  []struct {
		Title string   `json:"title"`
		Argv  []string `json:"argv"`
	} `json:"generate"`
	// Regenerate are the module regenerations the project declares, ordered: the job runs each
	// outside the sandbox before the checks and commits the output (runRegenerations). Dir is
	// repo-relative in the own repo, or "@<repo>/<dir>" in a workspace repo.
	Regenerate []regeneration `json:"regenerate"`
	// Checks are the checks the gate runs; only each one's budget is read (checkGateBound).
	Checks []struct {
		TimeoutSec int `json:"timeoutSec"`
	} `json:"checks"`
}

// checkGateBound is the check gate's bound: the fixed override when one was set (override > 0),
// else derived from the spec: the sum of its checks' budgets (checkDefaultBudget for a check
// naming none) plus checkGateSlack, never under checkGateFloor.
func checkGateBound(spec *resolvedTaskSpec, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	var sum time.Duration
	for _, c := range spec.Checks {
		if c.TimeoutSec > 0 {
			sum += time.Duration(c.TimeoutSec) * time.Second
		} else {
			sum += checkDefaultBudget
		}
	}
	return max(checkGateFloor, sum+checkGateSlack)
}

// regeneration is one declared module regeneration of the task spec.
type regeneration struct {
	Title string   `json:"title"`
	Argv  []string `json:"argv"`
	Dir   string   `json:"dir"`
}

// checkRegenerations is why the spec's regenerations cannot be run, or "".
func checkRegenerations(rs []regeneration) string {
	for _, r := range rs {
		if len(r.Argv) == 0 || slices.Contains(r.Argv, "") {
			return "the task spec's module regenerations are not commands"
		}
		if _, err := regenerationBinary(r.Argv[0]); err != nil {
			return "the task spec's module regeneration " + strconv.Quote(r.Title) + " cannot run: " + err.Error()
		}
		if !regenerateDirShape(r.Dir) {
			return "the task spec's module regenerations name a dir that is not repo-relative"
		}
	}
	return ""
}

// regenerateDirShape reports whether dir is a plain repo-relative dir, after an optional
// "@<repo>/" prefix: non-empty, not absolute, and with no ".." element.
func regenerateDirShape(dir string) bool {
	if rest, ok := strings.CutPrefix(dir, "@"); ok {
		id, d, found := strings.Cut(rest, "/")
		if !found || !workspaceRepoIDPattern.MatchString(id) {
			return false
		}
		dir = d
	}
	if dir == "" || strings.HasPrefix(dir, "/") || filepath.IsAbs(dir) {
		return false
	}
	return !slices.Contains(strings.Split(filepath.ToSlash(dir), "/"), "..")
}

// splitRegenerateDir splits a regeneration's dir into the workspace repo it names ("" for the own
// repo) and the dir inside that repo.
func splitRegenerateDir(dir string) (repo, rel string) {
	rest, ok := strings.CutPrefix(dir, "@")
	if !ok {
		return "", dir
	}
	repo, rel, _ = strings.Cut(rest, "/")
	return repo, rel
}

// excludeCheckOutput keeps the check output out of every commit (ruling R28): it
// appends /test-results/, /check-results/, the scenario host's Temporal database dir and the
// stp's fill dir (/.aiarch/fill/, seeded from the fill store, seedFills) to
// the repository's info/exclude, each once, so an agent's `git add -A` cannot stage them. A linked worktree shares its
// repository's exclude file, so this is the same file the cloud runner's clone uses.
func excludeCheckOutput(workDir string) error {
	out, err := gitExec(workDir, gateGit("rev-parse", "--git-path", "info/exclude"))
	if err != nil {
		return err
	}
	path := strings.TrimSpace(out)
	if !filepath.IsAbs(path) {
		path = filepath.Join(workDir, path)
	}
	dir, name := filepath.Dir(path), filepath.Base(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	existing, err := readFileInDir(dir, name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	add := excludeLinesMissing(string(existing), "/"+testResultsDir+"/", "/"+checkResultsDir+"/", scenarioTemporalDir, "/"+seededFillDir+"/")
	if add == "" {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(add); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// prepareGate is steps 1–3 of the local sequence for a gated run: check output kept out
// of commits, the task spec resolved and held to the dispatched hash with the edit-scope
// SHAs captured, and the job's generated output written and committed onto the branch (the
// gate's baseSHA is then the tip after that commit). It returns the
// gate (its genFailure set when the output could not be generated or committed, and nothing
// committed then) — nil for an ungated
// (answer-job) run — or why the job refuses to start the agent, or a genuine pre-spawn error.
func (a *localExecAccess) prepareGate(s dispatchedTaskSpec, parentDir, workDir, branch, beforeSHA string, rig map[string]string) (*localGate, string, error) {
	if !s.gated() {
		return nil, "", nil
	}
	if err := excludeCheckOutput(workDir); err != nil {
		return nil, "", fwra.Wrap(fwra.Infrastructure, err, "localexec: keep check output out of commits")
	}
	g, why := a.resolveTaskSpec(s, parentDir, workDir, rig)
	if why != "" {
		return nil, why, nil
	}
	if why := a.captureMain(g); why != "" {
		return nil, why, nil
	}
	g.branch, g.baseSHA, g.specAt = branch, beforeSHA, beforeSHA
	g.genRefusedBy, g.genFailure, g.genHostFault = generateScenarioTests(g, workDir)
	if g.genFailure == "" {
		// The job owns what it generated end to end: it commits it here, before any agent runs,
		// and the gate's base moves to the tip after that commit. That one base is the edit
		// scope's and the run's "did the agent advance the branch" anchor (dispatch reads it
		// back from the gate), so the agent's diff never holds the job's output.
		tip, err := a.commitGeneratedOutput(g, workDir)
		if err != nil {
			g.genRefusedBy, g.genHostFault = genStepCommit, true
			g.genFailure = "the job's generated output could not be committed: " + singleLine(outputTail(err.Error(), 600))
		} else {
			g.baseSHA = tip
		}
	}
	return g, "", nil
}

// commitGeneratedOutput commits what generateScenarioTests left in the worktree as a
// platform-authored commit on the activity branch and returns the branch tip after it. It
// stages every change in the worktree root (the check output dirs are excluded already)
// through the isolated checkoutGit, so no hook, global config or filter driver runs, and
// commits ONLY when something is staged: a re-dispatch over a branch that already holds the
// output regenerates the same bytes and commits nothing. The commit moves a ref of the shared
// repository, so it is made under gitMu.
func (a *localExecAccess) commitGeneratedOutput(g *localGate, workDir string) (string, error) {
	a.gitMu.Lock()
	defer a.gitMu.Unlock()
	if _, err := commitAll(workDir, "aiarch: the job's generated output for "+g.branch+" ("+g.attempt+")\n"); err != nil {
		return "", err
	}
	return revParseBranch(a.repoPath, g.branch)
}

// The committer emails of the venue's own commits: the job's (its generated output and module
// regeneration, commitAll) and the gate's CheckRun record (commitCheckRun). Named once so the commit
// sites and the reading of a run's net work (netWorkPaths) cannot drift apart.
const (
	jobCommitterEmail    = "aiarch@local"
	checksCommitterEmail = "checks@aiarch.invalid"
)

// venueCommitterEmails are the committers whose commits are never a run's work (netWorkPaths).
var venueCommitterEmails = []string{jobCommitterEmail, checksCommitterEmail}

// commitAll stages every change in the worktree through the isolated checkoutGit and commits it
// with message, as the aiarch identity with no hook, only when something is staged. It reports
// whether it committed. The caller holds gitMu: the commit moves a ref of the shared repository.
func commitAll(workDir, message string) (bool, error) {
	add, err := checkoutGit(workDir, "add", "-A")
	if err != nil {
		return false, err
	}
	if _, err := gitExec(workDir, add); err != nil {
		return false, err
	}
	// `diff --cached --quiet` exits 1 when something is staged, 0 when nothing is.
	if _, err := gitExec(workDir, gateGit("diff", "--cached", "--quiet")); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return false, err
		}
		commit, cerr := checkoutGit(workDir,
			"-c", "user.name=aiarch", "-c", "user.email="+jobCommitterEmail, "-c", "commit.gpgsign=false",
			"commit", "--no-verify", "--quiet", "-F", "-")
		if cerr != nil {
			return false, cerr
		}
		commit.Stdin = strings.NewReader(message)
		if _, err := gitExec(workDir, commit); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// gateWithoutAgent finishes a gated run whose agent never started (its scenario tests
// could not be generated): the gates run over the branch as it stands, their CheckRun is
// recorded, the worktree comes down, and the run fails with the generation's reason.
func (a *localExecAccess) gateWithoutAgent(run *localRun, scope completionScope) {
	a.gitMu.Lock()
	headSHA, revErr := revParseBranch(a.repoPath, scope.branch)
	a.gitMu.Unlock()
	diagnostic := scope.gate.genFailure
	refusal := scope.gate.generationRefusal()
	var verdict gateVerdict
	if revErr == nil {
		verdict = a.runGates(scope.gate, headSHA)
		if why := verdict.failure(); why != "" {
			diagnostic += "; " + why
		}
	}
	a.gitMu.Lock()
	_ = removeWorktree(a.repoPath, scope.workDir)
	a.gitMu.Unlock()
	a.removeWorkspaceWorktrees(scope.workspaces)
	_ = os.RemoveAll(scope.parentDir)
	// No agent started, so there is no model to have reached and no host fault to blame: the
	// generated output could not be produced, a refusal of the gate whatever the gates then found.
	run.mu.Lock()
	run.status = localRunFailed
	run.diagnostic = diagnostic
	run.reachedModel = true
	run.cause, run.faultClass = classifyLocal(localOutcome{reachedModel: true, gate: verdict, detail: diagnostic, generationRefusal: refusal})
	run.gateFailures = verdict.redChecks
	run.mu.Unlock()
}

// specKindJob is the task spec's identity.kind of a venue job (methodassets.LifecycleTaskJob; the RA
// decodes the spec itself and imports neither projectstate nor the lifecycle data).
const specKindJob = "job"

// baseOr is the gate's base (the branch tip after the job's generated-output commit), or
// fallback for an ungated (nil-gate) run.
func (g *localGate) baseOr(fallback string) string {
	if g == nil {
		return fallback
	}
	return g.baseSHA
}

// isJob reports whether the gated run is a venue job: one no agent runs.
func (g *localGate) isJob() bool { return g != nil && g.job }

// runJob is the whole of a venue job's run: generate the scenario tests the integration task's
// checks run against, then the gates over the branch as it stands (the edit scope passes on an
// untouched branch, the spec's checks run, the CheckRun is recorded and committed red or green),
// the worktree comes down, and the run ends succeeded iff every gate was green. It is
// gateWithoutAgent's twin for a run whose agent was never meant to start, so a generation failure
// is the run's failure here too, after the gates have recorded their evidence.
func (a *localExecAccess) runJob(run *localRun, scope completionScope) {
	a.gitMu.Lock()
	headSHA, revErr := revParseBranch(a.repoPath, scope.branch)
	a.gitMu.Unlock()
	var failures []string
	var verdict gateVerdict
	var refusal *GenerationRefused
	if scope.gate.genFailure != "" {
		failures = append(failures, scope.gate.genFailure)
		refusal = scope.gate.generationRefusal()
	}
	if revErr != nil {
		failures = append(failures, "the branch could not be read: "+revErr.Error())
	} else if verdict = a.runGates(scope.gate, headSHA); verdict.failure() != "" {
		failures = append(failures, verdict.failure())
	}
	a.gitMu.Lock()
	_ = removeWorktree(a.repoPath, scope.workDir)
	a.gitMu.Unlock()
	a.removeWorkspaceWorktrees(scope.workspaces)
	_ = os.RemoveAll(scope.parentDir)
	run.mu.Lock()
	defer run.mu.Unlock()
	run.status, run.diagnostic = localRunSucceeded, ""
	// A job runs no agent: there is no model to fail to reach, so its failures are the gates' own.
	run.reachedModel = true
	run.fingerprint = scope.gate.fingerprint
	if len(failures) > 0 {
		run.status, run.diagnostic = localRunFailed, strings.Join(failures, "; ")
		run.cause, run.faultClass = classifyLocal(localOutcome{reachedModel: true, gate: verdict, detail: run.diagnostic, generationRefusal: refusal})
		run.gateFailures = verdict.redChecks
		if run.fingerprint == "" && revErr == nil {
			run.fingerprint = jobInputFingerprint(scope.gate, scope.workDir, headSHA, verdict)
		}
	}
}

// generationRefusal is the sealed cause of a generation the committed design refused, nil when
// generation did not fail or failed for the host's own reason (genHostFault): only the first is
// deterministic in the committed inputs, so only it is one no re-dispatch can cure.
func (g *localGate) generationRefusal() *GenerationRefused {
	if g == nil || g.genFailure == "" || g.genHostFault {
		return nil
	}
	return &GenerationRefused{Generator: g.genRefusedBy, Detail: g.genFailure}
}

// agentBarred reports whether the gate bars the agent from starting (its scenario tests
// could not be generated).
func (g *localGate) agentBarred() bool { return g != nil && g.genFailure != "" }

// deniedTools is the settings file's built-in deny list: none for a gated run (its spec's
// --tools allowlist scopes the built-ins), the step manifest's for an ungated one — an
// answer job (ruling R30).
func (g *localGate) deniedTools(command string) []string {
	if g != nil {
		return nil
	}
	return answerJobDeniedTools(command)
}

// agentModel / agentTools are the model and built-in allowlist the agent runs on: the
// spec's, or none for an ungated run (nil gate), which then runs on the CLI's default
// model and the answer job's deny list.
func (g *localGate) agentModel() string {
	if g == nil {
		return ""
	}
	return g.model
}

// agentSpecPath is the absolute path of the spec the agent runs under, or "" for an ungated run.
func (g *localGate) agentSpecPath() string {
	if g == nil {
		return ""
	}
	abs, err := filepath.Abs(g.specPath)
	if err != nil {
		return g.specPath
	}
	return abs
}

func (g *localGate) agentTools() []string {
	if g == nil {
		return nil
	}
	return g.builtin
}

// excludeLinesMissing is what to append to an exclude file holding existing so that it
// holds each of lines once: the lines it lacks (after a newline when existing does not
// end in one), or "" when it holds them all.
func excludeLinesMissing(existing string, lines ...string) string {
	have := map[string]bool{}
	for line := range strings.SplitSeq(existing, "\n") {
		have[line] = true
	}
	var add strings.Builder
	for _, line := range lines {
		if !have[line] {
			add.WriteString(line + "\n")
		}
	}
	if add.Len() == 0 {
		return ""
	}
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		return "\n" + add.String()
	}
	return add.String()
}

// resolveTaskSpec is step 2 of the local sequence: it resolves the task spec over the
// worktree with the state tool's task-spec — the same code the server hashed with — into
// parentDir, and returns the gate it holds the run to, or why the job refuses to run on it:
// the spec does not resolve, its hash differs from the dispatched one ("task spec
// drifted"), or its model or tools are not plain. The gates call it again after the agent,
// over a root of their own (freshGate), and judge by that spec, never by this one's file.
func (a *localExecAccess) resolveTaskSpec(s dispatchedTaskSpec, parentDir, workDir string, rig map[string]string) (*localGate, string) {
	g := &localGate{
		stateMCPBin:  a.stateMCPBin,
		launcher:     a.launcher,
		specPath:     filepath.Join(parentDir, localSpecFile),
		env:          gateEnv(rig, parentDir),
		integration:  s.taskID == localTaskIntegration,
		specHash:     s.hash,
		attempt:      firstNonEmpty(rig[rigRevisionKey], s.activityID+":"+s.taskID),
		revision:     rig[rigRevisionKey],
		resultsRoot:  localResultsDir(a.repoPath),
		checkTimeout: a.checkGateTimeout,
		task:         s,
		rig:          rig,
	}
	if why := g.staleStateTool(workDir, a.stateToolVer); why != "" {
		return nil, why
	}
	res := g.run(gateStepTimeout, workDir, "task-spec", "--activity", s.activityID, "--task", s.taskID, "--root", workDir, "--out", g.specPath)
	if res.code != 0 {
		return nil, "the task spec of " + s.activityID + "/" + s.taskID + " could not be resolved: " + res.detail()
	}
	if got := strings.TrimSpace(res.stdout); got != s.hash {
		return nil, "task spec drifted: dispatched " + s.hash + ", the job resolved " + singleLine(outputHead(got, 80))
	}
	if why := g.readSpec(); why != "" {
		return nil, why
	}
	return g, ""
}

// captureMain records main's tip on the gate, before the agent runs (R26), or says why it
// cannot be read. A repo with no main leaves it "".
func (a *localExecAccess) captureMain(g *localGate) string {
	a.gitMu.Lock()
	mainSHA, err := revParseBranch(a.repoPath, localMainBranch)
	a.gitMu.Unlock()
	switch {
	case err == nil:
		g.mainSHA = mainSHA
	case !errors.Is(err, plumbing.ErrReferenceNotFound):
		return "main could not be read before the agent ran: " + err.Error()
	}
	return ""
}

// staleStateTool is step 2's first move (R56): the state tool must carry the task-spec
// generation the server does — the same method-assets and spec schema — or it resolves a
// different spec and every gated run would fail as "task spec drifted" (or, for a binary
// older than task-spec, with whatever its MCP server mode says about a missing env). It
// returns the refusal naming the binary and how to rebuild it, or "".
func (g *localGate) staleStateTool(workDir, want string) string {
	res := g.run(versionProbeTimeout, workDir, "version")
	have := strings.TrimSpace(res.stdout)
	if res.code != 0 || have == "" {
		have = "no version subcommand"
	}
	if stateToolVersionsAgree(have, want) {
		return ""
	}
	return fmt.Sprintf("stale aiarch-state-mcp at %s (has %s, server needs %s): rebuild with `go build -o %s ./cmd/aiarch-state-mcp` in the server module",
		g.stateMCPBin, singleLine(outputHead(have, 120)), want, g.stateMCPBin)
}

// unknownMethodAssets is projectstate.StateToolVersion's method-assets half when the
// server's own build info does not list the module (a `go test` binary's).
const unknownMethodAssets = "method-assets unknown;"

// stateToolVersionsAgree reports whether the state tool's version (have) is the server's
// (want). A server that cannot read its own method-assets version cannot vouch for that
// half, so it then holds the tool to the spec-schema half alone rather than refusing
// every binary.
func stateToolVersionsAgree(have, want string) bool {
	if have == want {
		return true
	}
	rest, ok := strings.CutPrefix(want, unknownMethodAssets)
	if !ok {
		return false
	}
	_, haveRest, found := strings.Cut(have, ";")
	return found && haveRest == rest
}

// readSpec reads the spec task-spec wrote into the gate: the model and built-in tools,
// each held to its plain shape. It returns why the spec cannot be run on, or "".
func (g *localGate) readSpec() string {
	raw, err := readFileInDir(filepath.Dir(g.specPath), filepath.Base(g.specPath))
	if err != nil {
		return "the resolved task spec could not be read: " + err.Error()
	}
	var spec resolvedTaskSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return "the resolved task spec is not a task spec: " + err.Error()
	}
	if why := checkRegenerations(spec.Regenerate); why != "" {
		return why
	}
	g.regenerate = spec.Regenerate
	g.checkTimeout = checkGateBound(&spec, g.checkTimeout)
	if spec.Identity.Kind == specKindJob {
		// A job runs no agent: its spec carries no model and no tool allowlist, only the checks
		// the venue runs. Its generators and contracts are none; nothing else of the spec is read.
		g.job = true
		return ""
	}
	if len(spec.Model.ID) > 128 || !specModelShape.MatchString(spec.Model.ID) {
		return "the task spec's model is not a model id"
	}
	if spec.Tools.Builtin == nil {
		return "the task spec has no tools.builtin list"
	}
	if !specToolsPlain(*spec.Tools.Builtin) {
		return "the task spec's built-in tools are not a tool list"
	}
	for _, c := range spec.Contracts {
		if !specContractShape.MatchString(c) {
			return "the task spec's contracts are not contract keys"
		}
	}
	for _, gen := range spec.Generate {
		if len(gen.Argv) < 3 || gen.Argv[0] != "go" || gen.Argv[1] != "tool" {
			return "the task spec's generators are not go tool runs"
		}
		g.generators = append(g.generators, gen.Argv)
	}
	g.model, g.builtin, g.contracts, g.generated = spec.Model.ID, *spec.Tools.Builtin, spec.Contracts, spec.Generated
	return ""
}

// specToolsPlain reports whether the spec's built-in tool list is bounded and each name plain.
func specToolsPlain(tools []string) bool {
	return len(strings.Join(tools, ",")) <= 4096 && !slices.ContainsFunc(tools, func(tool string) bool {
		return !specToolShape.MatchString(tool)
	})
}

// specContractShape is a contract key: an identifier, so it is safe on make's argv.
var specContractShape = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

// localResultsDir is where this executor keeps local CheckRun results: the shared repo's
// checkout under .aiarch/test-results (absolute here, for the copy; the CheckRun records
// the repo-relative path, which carries no host path into the committed state). The dir
// ignores itself (ensureTracesDir's "*" .gitignore), like the episode traces beside it:
// results are evidence the testing gate reads from disk before the activity merges,
// never a commit.
func localResultsDir(repoPath string) string {
	dir := filepath.Join(repoPath, filepath.FromSlash(localResultsRoot))
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// gateEnvAllowlist is what crosses from this process into a gate subprocess (ruling
// R39): claudeSubprocessEnv's allowlist (PATH, HOME, TERM, USER, LOGNAME) plus what the
// go, make and node toolchains the checks run need. Nothing else does — in particular no
// secret server/.env loads into this process (ANTHROPIC_*, Stripe, GitHub App, cloud
// credentials): the check gate runs code the agent just wrote, outside the agent's
// sandbox, and must not hand it what the sandbox's own env allowlist withholds. A check
// that needs an unlisted variable fails loudly; add it here.
var gateEnvAllowlist = append([]string{
	"PATH", "HOME", "TERM", "USER", "LOGNAME", "TMPDIR", "LANG",
	"GOCACHE", "GOWORK",
}, moduleEnvKeys...)

// moduleEnvKeys are the variables that say where Go modules resolve from and how they are
// verified: the operator's module settings. They are defined once, for the gate's allowlist and
// for the agent's env (which receives them as this process holds them, GOCACHE excepted).
var moduleEnvKeys = []string{
	"GOPATH", "GOMODCACHE", "GOFLAGS", "GOTOOLCHAIN",
	"GOPROXY", "GOPRIVATE", "GONOPROXY", "GOSUMDB", "GONOSUMDB",
}

// gateEnv is the gate subprocesses' env: the allowlisted part of this process's env with
// the rig on top (a later entry wins in an exec env, so the rig's AIARCH_* values are the
// ones read). GOLANGCI_LINT_CACHE is this job's own (lintCacheDir), set after the allowlist
// so the host's shared value can never be the one read.
func gateEnv(rig map[string]string, parentDir string) []string {
	env := append(allowlistedEnv(), "GOLANGCI_LINT_CACHE="+lintCacheDir(parentDir))
	for k, v := range rig {
		env = append(env, k+"="+v)
	}
	return env
}

// allowlistedEnv is gateEnvAllowlist's variables as this process holds them.
func allowlistedEnv() []string { return allowlistedEnvFor(gateEnvAllowlist) }

// allowlistedEnvFor is the given keys' variables as this process holds them.
func allowlistedEnvFor(keys []string) []string {
	var env []string
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// gateGit is one git call of the local sequence's own (never the agent's), isolated the
// way edit-scope isolates its git (R26, R39): the allowlisted env with no GIT_* variable,
// no replace objects or grafts, no system or global config or attributes, and no hooks.
// Repo-local config the agent could plant is the shared git dir's, which the agent may write:
// checkoutGit switches off its filter drivers for a checkout, and the git a gate's checks run
// gets the same treatment through gateCheckGitEnv. The rest of it is freshGate's residual.
func gateGit(args ...string) *exec.Cmd {
	cmd := toolLauncher.git(context.Background(), append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Env = append(allowlistedEnv(),
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_GRAFT_FILE=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
	)
	return cmd
}

// checkoutGit is a gateGit call that also populates a working tree (reset, clean): on
// top of gateGit's isolation it switches off every filter driver the repo's config
// defines (ruling R44). The shared git dir is agent-writable, so a smudge, clean or
// process filter planted in its config would otherwise run on the next checkout; an
// empty command with required=false makes git copy the blob through unfiltered.
// configDir is any directory of the repo whose config is read.
func checkoutGit(configDir string, args ...string) (*exec.Cmd, error) {
	overrides, err := filterDriverOverrides(configDir)
	if err != nil {
		return nil, err
	}
	return gateGit(append(overrides, args...)...), nil
}

// filterDriverOverrides is the `-c` pairs that neutralise each filter driver the repo's
// config (read isolated, as gateGit reads it) names.
func filterDriverOverrides(configDir string) ([]string, error) {
	list := gateGit("config", "--get-regexp", `^filter\..+\.(smudge|clean|process|required)$`)
	out, err := gitExec(configDir, list)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil // no filter driver configured
		}
		return nil, err
	}
	seen := map[string]bool{}
	var overrides []string
	for line := range strings.SplitSeq(out, "\n") {
		key, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		name, ok := strings.CutPrefix(key, "filter.")
		if !ok || strings.LastIndex(name, ".") < 0 {
			continue
		}
		name = name[:strings.LastIndex(name, ".")]
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		overrides = append(overrides,
			"-c", "filter."+name+".smudge=", "-c", "filter."+name+".clean=",
			"-c", "filter."+name+".process=", "-c", "filter."+name+".required=false")
	}
	return overrides, nil
}

// buildCacheDir is the agent's Go build cache, beside the worktree.
func buildCacheDir(parentDir string) string { return filepath.Join(parentDir, "gocache") }

// lintCacheDir is the job's own golangci-lint cache. golangci-lint's cache stores issues by
// absolute file path, so a cache shared across job checkouts replays paths into deleted
// checkouts and loses //nolint and generated-file filtering; a per-job cache keeps every
// cached position pointing at a live file. It lives under parentDir, so it is removed with
// the job like gocache.
func lintCacheDir(parentDir string) string { return filepath.Join(parentDir, "golangci-lint-cache") }

// The generator names a GenerationRefused carries for the steps that are not a spec generator
// (a spec generator is named by its argv's first words, as the diagnostic prints them).
const (
	genStepModels = "make gen-models"
	genStepTests  = "make gen-tests"
	genStepCommit = "commit generated output"
)

// generateScenarioTests is step 3: the generated half of a component is the JOB's. It writes
// the component's own contract.gen.go and fakes before the agent runs, so the agent builds
// against the real generated surface and never improvises a generator. For the integration
// task it also generates the black-box scenario tests from the reviewed plan. The job writes
// AND commits this generated half (prepareGate commits it right after this returns "") before
// the agent runs: the agent writes no test code and never commits generated output; it wires
// the component and fills the hooks. It returns why generation failed (the agent then never
// starts, nothing is committed, the gates still run) and which generator step refused, or "", "".
func generateScenarioTests(g *localGate, workDir string) (generator, failure string, hostFault bool) {
	if !g.integration && len(g.contracts) == 0 && len(g.generators) == 0 {
		return "", "", false
	}
	moduleDir, err := projectModuleDir(workDir)
	if err != nil {
		return genStepModels, "the component's generated code could not be written: " + err.Error(), isGenHostError(err)
	}
	dir := filepath.Join(workDir, moduleDir) // the project's module dir (ruling R43)
	if len(g.contracts) > 0 {
		if out, err := runMakeTarget(g, dir, "gen-models", "CONTRACTS="+strings.Join(g.contracts, " ")); err != nil {
			return genStepModels, "the component's models could not be generated (make gen-models): " + singleLine(outputTail(err.Error()+": "+out, 600)), isGenHostError(err)
		}
	}
	for _, argv := range g.generators {
		if out, err := runGenerator(g, dir, argv); err != nil {
			name := strings.Join(argv[:min(len(argv), 4)], " ")
			return name, name + " failed: " + singleLine(outputTail(err.Error()+": "+out, 600)), isGenHostError(err)
		}
	}
	if !g.integration {
		return "", "", false
	}
	if out, err := runMakeTarget(g, dir, "gen-tests"); err != nil {
		return genStepTests, "the scenario tests could not be generated (make gen-tests): " + singleLine(outputTail(err.Error()+": "+out, 600)), isGenHostError(err)
	}
	return "", "", false
}

// genHostError marks a generation step's error as the host's or the venue's: the step produced no
// answer about the design (it was killed by its time bound, never started, could not read what it
// needed, or the network refused it), so a later run over the same inputs may succeed.
type genHostError struct{ err error }

func (e *genHostError) Error() string { return e.err.Error() }
func (e *genHostError) Unwrap() error { return e.err }

func isGenHostError(err error) bool {
	var h *genHostError
	return errors.As(err, &h)
}

// hostShapedOutputs are what a generator's output says when it exited non-zero for want of the
// network or the disk, not because it refused the design.
var hostShapedOutputs = []string{
	"no such host", "connection refused", "connection reset", "i/o timeout", "tls handshake timeout",
	"dial tcp", "temporary failure in name resolution", "no space left on device", "context deadline exceeded",
}

// genStepError classifies a finished generation command's error. A command that ran to an exit
// and printed no host-shaped complaint refused its inputs; every other failure is the host's.
func genStepError(ctx context.Context, out string, err error) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) {
		return &genHostError{err: err}
	}
	lower := strings.ToLower(out)
	for _, marker := range hostShapedOutputs {
		if strings.Contains(lower, marker) {
			return &genHostError{err: err}
		}
	}
	return err
}

// runGenerator runs one spec generator in dir, the project's module dir.
func runGenerator(g *localGate, dir string, argv []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gateStepTimeout)
	defer cancel()
	cmd, release := groupCommand(ctx, toolLauncher.command(ctx, "go", argv[1:]...)) // readSpec held argv to `go tool ...`, so argv[0] is go; no shell
	defer release()
	cmd.Dir = dir
	cmd.Env = append(slices.Clone(g.env), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	return string(out), genStepError(ctx, string(out), err)
}

// runMakeTarget runs one generation target in dir under the gate's env and step timeout.
func runMakeTarget(g *localGate, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gateStepTimeout)
	defer cancel()
	cmd, release := groupCommand(ctx, toolLauncher.command(ctx, "make", args...)) // fixed target; contracts were shape-checked in readSpec
	defer release()
	cmd.Dir = dir
	cmd.Env = append(slices.Clone(g.env), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	return string(out), genStepError(ctx, string(out), err)
}

// projectModuleDir is the project's Go module dir as the worktree's state document names
// it (project.json moduleDir; "" — or no state document — is the repo root). A dir that
// is not a path inside the repo is refused.
func projectModuleDir(workDir string) (string, error) {
	raw, err := readFileInDir(filepath.Join(workDir, filepath.FromSlash(filepath.Dir(localStateDocPath))), filepath.Base(localStateDocPath))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", &genHostError{err: fmt.Errorf("read the state document for its module dir: %w", err)}
	}
	var doc struct {
		ModuleDir string `json:"moduleDir"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("read the state document for its module dir: %w", err)
	}
	dir := filepath.FromSlash(strings.TrimSpace(doc.ModuleDir))
	if dir != "" && !filepath.IsLocal(dir) {
		return "", fmt.Errorf("the project's module dir %q is not a path inside the repo", doc.ModuleDir)
	}
	return dir, nil
}

// gateToolResult is one state-tool call's outcome: its output and exit code (-1 when
// it did not run to an exit — it could not start, or its time bound killed it). Under an expired
// bound code stays -1 whatever the process then did, so callers that do not care are unchanged;
// expired and exitCode say what it did: expired is whether the bound ran out
// (context.DeadlineExceeded), and exitCode the process's own exit code when it exited (so 1 for a
// run-checks that cancelled its checks and wrote its results on SIGTERM), -1 when it died on a
// signal or never started.
type gateToolResult struct {
	stdout, stderr string
	code           int
	expired        bool
	exitCode       int
	bound          time.Duration
	err            error
}

// detail is the call's bounded, single-line failure detail: its stderr, else its error.
func (r gateToolResult) detail() string {
	text := strings.TrimSpace(r.stderr)
	if text == "" && r.err != nil {
		text = r.err.Error()
	}
	return singleLine(outputTail(text, 600))
}

// run runs one state-tool subcommand in dir, bounded by timeout.
func (g *localGate) run(timeout time.Duration, dir string, args ...string) gateToolResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// The binary is the configured state tool; args are its own subcommand flags with the dispatch's
	// shape-checked ids, git-reported SHAs and executor-made paths. No shell.
	cmd, release := groupCommand(ctx, g.launcher.command(ctx, g.stateMCPBin, args...))
	defer release()
	cmd.Dir = dir
	cmd.Env = g.env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	res := gateToolResult{stdout: stdout.String(), stderr: stderr.String(), err: err,
		expired: errors.Is(ctx.Err(), context.DeadlineExceeded), exitCode: -1, bound: timeout}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		res.exitCode = 0
	case errors.As(err, &exitErr) && ctx.Err() == nil:
		res.code = exitErr.ExitCode()
		res.exitCode = res.code
	default:
		res.code = -1
		if errors.As(err, &exitErr) {
			res.exitCode = exitErr.ExitCode()
		}
	}
	return res
}

// gateVerdict is what the gates found, kept structured so a failed run can be classified
// (classifyLocal) rather than read back out of a sentence: why they fail the run, whether the
// edit scope refused paths (and which), and which checks did not pass.
type gateVerdict struct {
	// failures are the reasons the gates fail the run, in the order they ran.
	failures []string
	// scopeRed is whether the edit-scope gate refused the agent's change; scopePaths are the paths it
	// named (drift, outside the task's scope, outside every task of the activity).
	scopeRed   bool
	scopePaths []string
	// checksRed is whether the check gate ran to completion with checks that did not pass, and
	// redChecks their ids.
	checksRed bool
	redChecks []string
	// ran is whether the gates got their own checkout and spec (freshGate) and judged one commit:
	// headSHA, the branch tip after any regeneration commit, which the edit scope judged and the
	// checks ran on. recordSHA is the CheckRun record commit the gate made on top of it, "" when it
	// made none. They are what the run's work facts report of the gate (workFacts).
	ran                bool
	headSHA, recordSHA string
	// scopeSpec is the bytes of the task spec the fresh gate re-resolved (the agent never wrote it),
	// and scopeEnv the gate's environment, kept past the gate's own checkout so the work facts can
	// judge the task's net work by the task's edit scope (taskScopeOf); nil when the gate did not run
	// or the bytes read back are not the ones it re-resolved. scopeSum is the sha256 the gate took of
	// that spec (specSum) and scopeHash the dispatched spec hash it was held to (specHash): taskScopeOf
	// judges under the kept bytes only while they still hash to scopeSum, and holds the state tool to
	// scopeHash.
	scopeSpec           []byte
	scopeEnv            []string
	scopeSum, scopeHash string
}

// keepScopeSpec keeps the spec g re-resolved, with its environment, sum and dispatched hash, for
// taskScopeOf: only bytes that still hash to the sum the gate took of them (specSum). Otherwise it
// keeps nothing, and the net work is not in the task's scope.
func (v *gateVerdict) keepScopeSpec(g *localGate) {
	doc, err := readFileInDir(filepath.Dir(g.specPath), filepath.Base(g.specPath))
	if err != nil || sha256Hex(doc) != g.specSum {
		return
	}
	v.scopeSpec, v.scopeEnv, v.scopeSum, v.scopeHash = doc, slices.Clone(g.env), g.specSum, g.specHash
}

// failure is why the gates fail the run: every reason, joined, or "" when every gate is green.
func (v gateVerdict) failure() string { return strings.Join(v.failures, "; ") }

// green is whether the gates ran to a verdict over one commit and every one of them passed.
func (v gateVerdict) green() bool { return v.ran && v.failure() == "" }

// runGates is steps 5–7 of the local sequence, over the gated branch's tip (headSHA):
// the edit-scope gate, the check gate over exactly what the branch holds, and the
// CheckRun record (evidence red or green, committed onto that branch). Its verdict says why the
// gates fail the run — the edit scope, then every check that did not pass — and is empty when
// every gate is green. A check gate that hit its deadline but left decodable results (run-checks
// cancels the rest on SIGTERM, writes results.json and exits 1) is a completed red run, recorded
// and fingerprinted like any other; "the checks could not run" is only for a gate that left none.
// Each gate runs whatever the one before it found, as the
// templates' always() steps do.
//
// THE GATES NEVER RUN IN THE AGENT'S WORKTREE (E3, closing R27 on this rail). They judge a fresh
// worktree of headSHA under a temp root of their own (freshGate), by a spec re-resolved there and
// held to the dispatched hash, so nothing the agent left uncommitted, ignored or beside its
// worktree (the spec file the dispatch resolved, a script, a cache) reaches the verdict. A gate
// that cannot get that checkout or that spec judges nothing: its verdict is red with the reason,
// never a fall-back to the agent's directory or the dispatch's spec file.
func (a *localExecAccess) runGates(dispatched *localGate, headSHA string) gateVerdict {
	var v gateVerdict
	dispatched.fingerprint = ""
	g, workDir, cleanup, why := a.freshGate(dispatched, headSHA)
	defer cleanup()
	if why != "" {
		v.failures = append(v.failures, why)
		return v
	}
	defer func() { dispatched.fingerprint = g.fingerprint }()
	v.ran = true
	v.keepScopeSpec(g)
	// incomplete is whether a gate or the checks could not run: such a verdict proves nothing about
	// the agent's work, so it never earns a progress fingerprint.
	incomplete := false
	// The job's module regeneration comes first: its output is committed onto the branch, so the
	// edit scope, the checks and the fingerprints below all judge the branch with it.
	regenFailed, headSHA := a.runRegenerations(g, workDir, headSHA, &v)
	v.headSHA = headSHA
	scope := []string{"edit-scope", "--spec", g.specPath, "--base", g.baseSHA, "--head", headSHA}
	if g.mainSHA != "" {
		scope = append(scope, "--main", g.mainSHA)
	} else {
		scope = append(scope, "--no-main")
	}
	if flags, werr := g.workspaceGateFlags(); werr != nil {
		v.failures = append(v.failures, "the edit scope gate could not run: "+werr.Error())
		incomplete = true
	} else {
		incomplete = regenFailed || !v.runEditScope(g, workDir, append(scope, flags...))
	}

	// The check gate judges exactly what the gated branch holds: the gate's worktree back on that
	// branch (after any regeneration commit), with nothing a regeneration left uncommitted and no
	// results dir. The reset keeps the job's generated output: the job committed it onto the
	// branch before the agent ran.
	if err := g.resetWorktrees(workDir); err != nil {
		v.failures = append(v.failures, "the checks could not run: "+err.Error())
		return v
	}
	// The reset follows the branch by name: when the branch moved off headSHA since, the checks below
	// judge another commit than the edit scope did, and the verdict is pinned to no one commit. The
	// gates still run as before; only the facts stop calling the verdict one.
	if !checkedOutAt(workDir, headSHA) {
		v.ran = false
	}
	for _, dir := range []string{testResultsDir, checkResultsDir} {
		if err := os.RemoveAll(filepath.Join(workDir, dir)); err != nil {
			v.failures = append(v.failures, "the checks could not run: "+err.Error())
			return v
		}
	}
	digest, noResults := runCheckGate(g, workDir, &v, &incomplete)
	if noResults {
		return v
	}
	if !incomplete && (v.checksRed || v.scopeRed) {
		g.fingerprint = progressFingerprint(g, workDir, headSHA, v, digest)
	}
	// A check runs the agent's committed code as this process's uid and can reach the gate root: the
	// spec record-check-run reads must still be the one the gate re-resolved and held to the
	// dispatched hash.
	if why := g.verifySpecIntact(); why != "" {
		v.failures = append(v.failures, why)
		return v
	}
	a.recordOnto(&v, g, workDir)
	return v
}

// recordOnto is the gate's last step: the CheckRun record (recordCheckRun), built from headSHA and
// committed on it, never from or in the worktree the checks ran in. The record commit is kept on the
// verdict only when it is exactly the record on the commit the gate judged (recordOnHead); a record
// that is anything else pins the verdict to no commit, so the facts stop calling it one (ran) and name
// no record.
func (a *localExecAccess) recordOnto(v *gateVerdict, g *localGate, workDir string) {
	recordSHA, why := a.recordCheckRun(g, workDir, v.headSHA)
	if why != "" {
		v.failures = append(v.failures, why)
	}
	if recordSHA == "" {
		return
	}
	if !recordOnHead(a.repoPath, v.headSHA, recordSHA) {
		v.ran = false
		return
	}
	v.recordSHA = recordSHA
}

// recordOnHead reports whether record is the venue's CheckRun record on head: a commit whose only
// parent is head, whose committer is the gate's (checksCommitterEmail), and whose change against head
// is the state document and nothing else. It reads the shared repo, never a worktree.
func recordOnHead(repo, head, record string) bool {
	if !gateCommitShape.MatchString(head) || !gateCommitShape.MatchString(record) {
		return false
	}
	parents, err := gitStdout(repo, gateGit("rev-list", "--parents", "-n", "1", record))
	if err != nil || !slices.Equal(strings.Fields(parents), []string{record, head}) {
		return false
	}
	committer, err := gitStdout(repo, gateGit("log", "-1", "--no-show-signature", "--format=%ce", record))
	if err != nil || strings.TrimSpace(committer) != checksCommitterEmail {
		return false
	}
	changed, err := gitStdout(repo, gateGit("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", head, record))
	return err == nil && changed == localStateDocPath+"\x00"
}

// checkedOutAt reports whether the worktree at workDir has sha checked out.
func checkedOutAt(workDir, sha string) bool {
	head, err := worktreeHead(workDir)
	return err == nil && head == sha
}

// worktreeHead is the commit the worktree at workDir has checked out, read through the isolated gateGit.
func worktreeHead(workDir string) (string, error) {
	out, err := gitStdout(workDir, gateGit("rev-parse", "--verify", "HEAD^{commit}"))
	return strings.TrimSpace(out), err
}

// fileSHA256 is the hex sha256 of the file at path.
func fileSHA256(path string) (string, error) {
	raw, err := readFileInDir(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return "", err
	}
	return sha256Hex(raw), nil
}

// verifySpecIntact says why the gate's spec file is no longer the one it re-resolved and held to
// the dispatched hash (specSum), or "". A rewritten spec is a red failure: nothing is recorded
// under it.
func (g *localGate) verifySpecIntact() string {
	got, err := fileSHA256(g.specPath)
	switch {
	case err != nil:
		return "the gate's task spec could not be read back before the check run was recorded: " + err.Error()
	case got != g.specSum:
		return "the gate's task spec was rewritten while the checks ran (sha256 " + got + ", re-resolved as " + g.specSum + "; dispatched spec " + g.specHash + "): nothing is recorded under it"
	}
	return ""
}

// gateRootPattern names the temp root a gate run owns (freshGateDir): beside the agent's
// aiarch-construct-* dir, never inside it.
const gateRootPattern = "aiarch-gate-*"

// gateSpecRoot is the dir under the gate root the spec is re-resolved over: it holds only the
// state document, taken from the commit the dispatch resolved the spec over.
const gateSpecRoot = "spec-root"

// gateCommitShape is a full commit SHA: the only revision freshGateDir checks out.
var gateCommitShape = regexp.MustCompile(`^[0-9a-f]{40}$`)

// freshGateDir is a fresh worktree of the shared repo at headSHA, detached, under a temp root the
// gate owns (gateRootPattern), which the agent's process tree never had as a path: not its
// worktree, not the dir beside it, nothing on its sandbox's write list. The checkout runs isolated
// (checkoutGit: no hook, no system or global config, every filter driver the repo's config names
// switched off), so it holds the commit's tracked files and nothing else. cleanup removes the
// worktree (`git worktree remove --force`, then the directory and a prune, so a failed remove still
// leaves no registration) and the whole root; it is safe to call on every path and more than once.
func (a *localExecAccess) freshGateDir(headSHA string) (dir string, cleanup func(), err error) {
	root, err := os.MkdirTemp("", gateRootPattern)
	if err != nil {
		return "", func() {}, err
	}
	removeRoot := func() { _ = os.RemoveAll(root) }
	dir, removeTree, err := a.addGateWorktree(a.repoPath, root, filepath.Base(root), headSHA)
	if err != nil {
		removeRoot()
		return "", func() {}, err
	}
	var once sync.Once
	return dir, func() {
		once.Do(func() {
			removeTree()
			removeRoot()
		})
	}, nil
}

// addGateWorktree adds a detached worktree of repoPath at sha, named name, in holder (a gate-owned
// dir), and returns it with its removal. The worktree is added the way addWorktree adds the
// agent's: cwd holder, the repo named by GIT_DIR, isolated, so no path but the new worktree's own
// name is on git's argv.
func (a *localExecAccess) addGateWorktree(repoPath, holder, name, sha string) (dir string, remove func(), err error) {
	if !gateCommitShape.MatchString(sha) {
		return "", func() {}, fmt.Errorf("%q is not a commit SHA", sha)
	}
	dir = filepath.Join(holder, name)
	remove = func() { a.removeGateWorktree(repoPath, dir) }
	if err := a.gitWorktreeAdd(repoPath, holder, name, sha); err != nil {
		remove() // a half-made worktree may have registered itself
		return "", func() {}, err
	}
	return dir, remove, nil
}

// gitWorktreeAdd is addGateWorktree's one git call, under gitMu (it registers a worktree in the
// shared git dir).
func (a *localExecAccess) gitWorktreeAdd(repoPath, holder, name, sha string) error {
	a.gitMu.Lock()
	defer a.gitMu.Unlock()
	gitDir, err := absoluteGitDir(repoPath)
	if err != nil {
		return err
	}
	add, err := checkoutGit(repoPath, "worktree", "add", "--quiet", "--detach", name, sha)
	if err != nil {
		return err
	}
	add.Env = append(add.Env, "GIT_DIR="+gitDir)
	_, err = gitExec(holder, add)
	return err
}

// removeGateWorktree takes a gate worktree down: `git worktree remove --force` (twice forced, so a
// locked one goes too), then the directory itself and a prune, which drop the registration even
// when the remove failed. Best effort: every step runs whatever the one before it did.
func (a *localExecAccess) removeGateWorktree(repoPath, dir string) {
	a.gitMu.Lock()
	defer a.gitMu.Unlock()
	_, _ = gitExec(repoPath, gateGit("worktree", "remove", "--force", "--force", dir))
	_ = os.RemoveAll(dir)
	_, _ = gitExec(repoPath, gateGit("worktree", "prune"))
}

// freshGate is the gate the job judges the agent's work with, set up after the agent ran: a copy of
// the dispatched gate (its SHAs, captured before the agent, are kept) whose worktree is a fresh one
// of headSHA (freshGateDir), whose workspace repos are fresh worktrees of their branch tips beside
// it, and whose spec is re-resolved under the gate's root (resolveTaskSpec, over the state document
// of the commit the dispatch resolved it over: the agent's own records on the branch would not hash
// to the dispatched spec) and held to the dispatched hash. The env points the state tool at the
// fresh worktrees and drops what only the agent's session reads, and pins the git a check runs
// against the shared repo's hooks, fsmonitor, filter drivers and replace refs (gateCheckGitEnv).
// It returns the gate, its worktree and its cleanup (always callable), or why the gates cannot
// judge, which fails the run: never the agent's directory, never the dispatch's spec file.
//
// RESIDUALS. The agent shares this machine, its uid and the shared git dir (on its sandbox's write
// list), so on this rail some of what it touched still reaches the gate:
//   - the object store: git does not re-hash an object it reads, so an object the agent rewrote
//     (of base, main or its own commits) is what the checkout and the edit scope's diffs read;
//   - repo-local config beyond hooks, fsmonitor and filter drivers (an alias, a url rewrite, an
//     include) still applies to git a check runs, and info/attributes and info/exclude still
//     apply to the checkout and to a regeneration's commit;
//   - a committed symlink is checked out as one, so it can point a check at a file the agent left
//     where it could write (the shared git dir, its own worktree until the run removes it);
//   - a process the agent left running as the same uid can write the gate's root while it runs.
//
// The GitHub rail's gate job, on a fresh runner that receives only the published commit, has
// none of these; here they need a separate uid or sandbox for the gate.
func (a *localExecAccess) freshGate(dispatched *localGate, headSHA string) (gate *localGate, workDir string, cleanup func(), why string) {
	dir, cleanup, err := a.freshGateDir(headSHA)
	if err != nil {
		return nil, "", cleanup, "the gates could not check out " + headSHA + " in a directory of their own: " + singleLine(outputTail(err.Error(), 600))
	}
	root := filepath.Dir(dir)
	fail := func(reason string) (*localGate, string, func(), string) {
		return nil, "", cleanup, reason
	}
	fresh := *dispatched
	fresh.workspaces = nil
	fresh.fingerprint = ""
	roots := map[string]string{}
	configDirs := []string{a.repoPath}
	for _, w := range dispatched.workspaces {
		a.gitMu.Lock()
		head, err := revParseBranch(w.repoPath, dispatched.branch)
		a.gitMu.Unlock()
		if err != nil {
			return fail("the gates could not read workspace repo " + w.id + "'s branch: " + err.Error())
		}
		wsDir, remove, err := a.addGateWorktree(w.repoPath, root, "ws-"+w.id, head)
		if err != nil {
			return fail("the gates could not check out workspace repo " + w.id + " in a directory of their own: " + singleLine(outputTail(err.Error(), 600)))
		}
		prev := cleanup
		cleanup = func() { remove(); prev() }
		w.workDir = wsDir
		fresh.workspaces = append(fresh.workspaces, w)
		configDirs = append(configDirs, w.repoPath)
		if !w.judgeOnly {
			roots[w.id] = wsDir
		}
	}
	rig := maps.Clone(dispatched.rig)
	if rig == nil {
		rig = map[string]string{}
	}
	rig["AIARCH_STATE_ROOT"] = dir
	delete(rig, workspaceRootsKey)
	if len(roots) > 0 {
		enc, err := json.Marshal(roots)
		if err != nil {
			return fail("the gates could not name their workspace worktrees: " + err.Error())
		}
		rig[workspaceRootsKey] = string(enc)
	}
	// The agent's session plumbing: paths beside the agent's worktree that no gate verb reads.
	for _, k := range []string{editScopeRangeKey, rigRefusalsKey, rigFillStoreKey} {
		delete(rig, k)
	}
	specRoot := filepath.Join(root, gateSpecRoot)
	if err := a.writeGateSpecRoot(specRoot, dispatched.specAt); err != nil {
		return fail("the gates could not re-resolve the task spec: " + singleLine(outputTail(err.Error(), 600)))
	}
	resolved, why := a.resolveTaskSpec(dispatched.task, root, specRoot, rig)
	if why != "" {
		return fail("the gates could not re-resolve the task spec: " + why)
	}
	gitEnv, err := gateCheckGitEnv(configDirs)
	if err != nil {
		return fail("the gates could not read the repo's git config: " + singleLine(outputTail(err.Error(), 600)))
	}
	fresh.specPath, fresh.regenerate, fresh.checkTimeout = resolved.specPath, resolved.regenerate, resolved.checkTimeout
	sum, err := fileSHA256(fresh.specPath)
	if err != nil {
		return fail("the gates could not read the spec they re-resolved: " + err.Error())
	}
	fresh.specSum = sum
	fresh.env = slices.Concat(resolved.env, gitEnv)
	return &fresh, dir, cleanup, ""
}

// writeGateSpecRoot writes the state document of commit at into specRoot, the one file task-spec
// reads, read from the shared repo through the isolated gateGit (no replace objects).
func (a *localExecAccess) writeGateSpecRoot(specRoot, at string) error {
	if !gateCommitShape.MatchString(at) {
		return fmt.Errorf("the commit the spec was resolved over (%q) is not a commit SHA", at)
	}
	a.gitMu.Lock()
	doc, err := gitStdout(a.repoPath, gateGit("cat-file", "blob", at+":"+localStateDocPath))
	a.gitMu.Unlock()
	if err != nil {
		return err
	}
	file := filepath.Join(specRoot, filepath.FromSlash(localStateDocPath))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(doc), 0o600)
}

// gateCheckGitEnv is the git config the gate's subprocesses run under, as GIT_CONFIG_COUNT entries
// and GIT_NO_REPLACE_OBJECTS: the checks run code (go build's VCS stamping, a script) that calls
// git in the gate's worktree, which reads the shared repo's config, and that config is the agent's
// to write. Hooks and the fsmonitor command are switched off and every filter driver any of the
// repos' configs names (configDirs) is neutralised, as checkoutGit does for the job's own git.
func gateCheckGitEnv(configDirs []string) ([]string, error) {
	pairs := []string{"core.hooksPath=/dev/null", "core.fsmonitor=false"}
	seen := map[string]bool{}
	for _, dir := range configDirs {
		overrides, err := filterDriverOverrides(dir)
		if err != nil {
			return nil, err
		}
		for _, o := range overrides {
			if o != "-c" && !seen[o] {
				seen[o] = true
				pairs = append(pairs, o)
			}
		}
	}
	env := []string{"GIT_NO_REPLACE_OBJECTS=1", "GIT_CONFIG_COUNT=" + strconv.Itoa(len(pairs))}
	for i, p := range pairs {
		key, value, _ := strings.Cut(p, "=")
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, key), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, value))
	}
	return env, nil
}

// runCheckGate runs run-checks and records its verdict in v. It returns the failure digest of a
// red run and whether the gate left no results to record (the caller then returns v as it is);
// *incomplete is set when a red verdict has no digest.
func runCheckGate(g *localGate, workDir string, v *gateVerdict, incomplete *bool) (digest []byte, noResults bool) {
	res := g.run(g.checkTimeout, workDir, "run-checks", "--gate", "--spec", g.specPath, "--out", checkResultsDir)
	switch {
	case res.code == 0:
		return nil, false
	case res.code == 1:
		return recordRedChecks(v, workDir, res, "", incomplete), false
	case res.expired && res.exitCode == 1 && checkResultsDecode(workDir):
		// The bound expired and run-checks wrote its results on the way out: a completed red run.
		return recordRedChecks(v, workDir, res, "the check gate hit its "+res.bound.String()+" deadline: ", incomplete), false
	default:
		// An internal error, or a killed run that left no decodable results, has nothing to record.
		v.failures = append(v.failures, "the checks could not run: "+res.detail())
		return nil, true
	}
}

// recordRedChecks is the red check gate's verdict, shared by a run that exited 1 and one that hit
// its deadline: it records the failing checks (why prefixed with prefix) and returns the failure
// digest, read before the record step (it is the checks' own account of how they failed); an
// absent digest sets *incomplete.
func recordRedChecks(v *gateVerdict, workDir string, res gateToolResult, prefix string, incomplete *bool) []byte {
	why, red := failingChecks(workDir, res)
	v.failures = append(v.failures, prefix+why)
	v.checksRed, v.redChecks = true, red
	digest, _ := readFileInDir(filepath.Join(workDir, checkResultsDir), "failure-digest")
	if len(digest) == 0 {
		*incomplete = true
	}
	return digest
}

// checkResultsDecode is whether run-checks left a results.json that decodes.
func checkResultsDecode(workDir string) bool {
	raw, err := readFileInDir(filepath.Join(workDir, checkResultsDir), "results.json")
	if err != nil {
		return false
	}
	var results []json.RawMessage
	return json.Unmarshal(raw, &results) == nil
}

// resetWorktrees puts the worktree and every workspace repo's worktree back on the gated branch.
// Each holds exactly its repo's branch (not a detached head, another branch, uncommitted edits or
// untracked files the agent left), or the checks would pass on content the merge never lands.
func (g *localGate) resetWorktrees(workDir string) error {
	if err := resetToBranchTip(workDir, g.branch); err != nil {
		return err
	}
	for _, w := range g.workspaces {
		if err := resetToBranchTip(w.workDir, g.branch); err != nil {
			return fmt.Errorf("workspace repo %s: %w", w.id, err)
		}
	}
	return nil
}

// regenerateTimeout bounds one declared module regeneration.
const regenerateTimeout = 5 * time.Minute

// runRegenerations is the gate's module regeneration (the task spec's "regenerate"). The sandboxed
// agent has no module network, so the job runs what the project declares, outside it and with the
// operator's module settings, and commits the output onto the gated branch as the job's own
// commit, before the edit scope and the checks. Every worktree is first put back on the branch tip,
// so a regeneration starts from exactly what the branch holds. A regeneration that fails (exit,
// timeout, start) is recorded in v, no later one runs and nothing is committed. It returns whether
// one failed and the branch tip after the commits (head, when it did not move). With no
// regenerations it does nothing.
func (a *localExecAccess) runRegenerations(g *localGate, workDir, head string, v *gateVerdict) (failed bool, newHead string) {
	if len(g.regenerate) == 0 {
		return false, head
	}
	if err := g.resetWorktrees(workDir); err != nil {
		v.failures = append(v.failures, "the module regeneration could not run: "+err.Error())
		return true, head
	}
	for _, r := range g.regenerate {
		if why := g.runRegeneration(r, workDir); why != "" {
			v.failures = append(v.failures, why)
			return true, head
		}
	}
	var message strings.Builder
	message.WriteString("aiarch: module regeneration for " + g.branch + " (" + g.attempt + ")\n")
	for _, r := range g.regenerate {
		message.WriteString("\n" + singleLine(r.Title))
	}
	message.WriteString("\n")
	dirs := []string{workDir}
	for _, w := range g.workspaces {
		dirs = append(dirs, w.workDir)
	}
	a.gitMu.Lock()
	defer a.gitMu.Unlock()
	committed := false
	for _, dir := range dirs {
		c, err := commitAll(dir, message.String())
		if err != nil {
			v.failures = append(v.failures, "the module regeneration's output could not be committed: "+singleLine(outputTail(err.Error(), 600)))
			return true, head
		}
		committed = committed || c
	}
	if !committed {
		return false, head
	}
	tip, err := revParseBranch(a.repoPath, g.branch)
	if err != nil {
		v.failures = append(v.failures, "the branch could not be read after the module regeneration: "+err.Error())
		return true, head
	}
	return false, tip
}

// runRegeneration runs one declared regeneration in its dir (the own worktree's, or a workspace
// repo's worktree for an "@<repo>/<dir>"), and returns why it failed, or "". The env is the
// allowlist with the workspace and toolchain pinned as tidyMergedModule pins them, never the rig.
func (g *localGate) runRegeneration(r regeneration, workDir string) string {
	fail := func(err error, tail string) string {
		return "the module regeneration " + r.Title + " failed in " + r.Dir + ": " + err.Error() + ": " + singleLine(outputTail(tail, 600))
	}
	root := workDir
	repo, rel := splitRegenerateDir(r.Dir)
	if repo != "" {
		i := slices.IndexFunc(g.workspaces, func(w workspaceWorktree) bool { return w.id == repo })
		if i < 0 {
			return fail(fmt.Errorf("workspace repo %s is not part of this run", repo), "")
		}
		root = g.workspaces[i].workDir
	}
	ctx, cancel := context.WithTimeout(context.Background(), regenerateTimeout)
	defer cancel()
	// argv[0] must be a bare command name that resolves on the server's own PATH (never in a
	// worktree); anything else is refused here as it is at dispatch (checkRegenerations).
	cmd := toolLauncher.regeneration(ctx, r.Argv[0], r.Argv[1:]...)
	cmd.Dir = filepath.Join(root, filepath.FromSlash(rel))
	cmd.Env = append(allowlistedEnv(), "GOWORK=off", "GOTOOLCHAIN=local")
	cmd.WaitDelay = localExecWaitDelay
	out, err := cmd.CombinedOutput()
	if err == nil {
		return ""
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("timed out after %s: %w", regenerateTimeout, err)
	}
	return fail(err, string(out))
}

// regeneratePromptNote tells the agent what the job does about modules, only when the spec
// declares regenerations ("" otherwise).
func (g *localGate) regeneratePromptNote() string {
	if g == nil || len(g.regenerate) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nMODULES. This sandbox has no module network. After your run the job runs each module regeneration below outside it and commits the output before the checks:\n")
	for _, r := range g.regenerate {
		b.WriteString("- " + r.Title + " (in " + r.Dir + ")\n")
	}
	b.WriteString("To bump a pin, edit the require line (and the declared inputs, e.g. method-assets pins) and commit. Never run go get, go mod tidy or a declared regeneration in Bash, and never hand-write go.sum. A module missing from the read-only module cache is expected.\n")
	return b.String()
}

// runEditScope runs the edit-scope gate with args and records its verdict. It returns whether the
// gate ran to a verdict (green or red) rather than failing to run.
func (v *gateVerdict) runEditScope(g *localGate, workDir string, args []string) bool {
	switch res := g.run(gateStepTimeout, workDir, args...); res.code {
	case 0:
	case 1:
		v.failures = append(v.failures, "the edit scope gate failed: "+res.detail())
		v.scopeRed, v.scopePaths = true, editScopePaths(res.stderr)
	default:
		v.failures = append(v.failures, "the edit scope gate could not run: "+res.detail())
		return false
	}
	return true
}

// editScopePaths reads the paths the edit-scope gate named off its stderr: every message lists
// its paths one per line, indented two spaces, quoted when a path holds a space or a
// non-printing character (displayPath). A path the gate quoted is unquoted; a line that is not a
// path list entry is not read.
func editScopePaths(stderr string) []string {
	var paths []string
	for line := range strings.Lines(stderr) {
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "  ")
		if !ok || strings.TrimSpace(rest) == "" || strings.HasPrefix(rest, " ") {
			continue
		}
		if strings.HasPrefix(rest, `"`) {
			if p, err := strconv.Unquote(rest); err == nil {
				rest = p
			}
		}
		paths = append(paths, rest)
	}
	return paths
}

// resetToBranchTip points the worktree's HEAD at branch — the gated branch, by name, as
// the template's `git checkout -f -B <branch>` does, so a branch the agent switched to or
// a detached HEAD it left are both overridden — and drops whatever the agent left
// uncommitted.
func resetToBranchTip(workDir, branch string) error {
	if err := pointWorktreeHead(workDir, plumbing.NewBranchReferenceName(branch)); err != nil {
		return err
	}
	reset, err := checkoutGit(workDir, "reset", "--quiet", "--hard")
	if err != nil {
		return err
	}
	if _, err := gitExec(workDir, reset); err != nil {
		return err
	}
	_, err = gitExec(workDir, gateGit("clean", "-fdq"))
	return err
}

// failingChecks names every check in run-checks' results that did not pass: the red run's
// reason, and the ids alone. Naming only the first would hide what changed between two attempts.
func failingChecks(workDir string, res gateToolResult) (string, []string) {
	raw, err := readFileInDir(filepath.Join(workDir, checkResultsDir), "results.json")
	if err == nil {
		var results []struct {
			CheckID string `json:"checkId"`
			Status  string `json:"status"`
		}
		if json.Unmarshal(raw, &results) == nil {
			var red, ids []string
			for _, r := range results {
				if r.Status != "pass" {
					red = append(red, r.CheckID+" ("+r.Status+")")
					ids = append(ids, r.CheckID)
				}
			}
			switch len(red) {
			case 0:
			case 1:
				id, status, _ := strings.Cut(red[0], " ")
				return "check " + id + " did not pass " + status, ids
			default:
				return "checks did not pass: " + strings.Join(red, ", "), ids
			}
		}
	}
	return "the checks did not pass: " + res.detail(), nil
}

// progressFingerprint says what this red attempt amounted to: the agent's NET DIFF, the task
// spec it ran under, and how it failed. Two consecutive attempts with the same fingerprint
// changed nothing and failed the same way, so a third cannot do better.
//
// The net diff is what the edit-scope gate judges, with main netted out: with the captured main,
// the raw tree diff merge-base(main, head)..head with blob ids (so merging a moved main into the
// branch between attempts leaves it unchanged); with no main, the head's whole tree listing. The
// state directory is excluded, its bookkeeping changing on every attempt. A workspace repo's
// diff is taken the same way against its own main. How it failed is the checks' failure digest
// when they were red, and the sorted paths the edit scope refused when it was: either red
// verdict earns a fingerprint, whatever the other gate said.
//
// It is set only when every gate ran to a verdict: infrastructure deaths and cancellations must
// never count, so an empty fingerprint never compares equal. Any failure to compute it is
// empty too.
func progressFingerprint(g *localGate, workDir, headSHA string, v gateVerdict, digest []byte) string {
	tree, err := gateNetDiff(g, workDir, headSHA)
	if err != nil {
		return ""
	}
	var failure strings.Builder
	failure.Write(digest)
	if v.scopeRed {
		failure.WriteString("\x00scope")
		for _, p := range slices.Sorted(slices.Values(v.scopePaths)) {
			failure.WriteString("\x00" + p)
		}
	}
	sum := sha256.Sum256([]byte(tree + "\x00" + g.specHash + "\x00" + failure.String()))
	return hex.EncodeToString(sum[:])
}

// gateNetDiff is the run's whole net diff as progressFingerprint reads it: the primary repo's
// (netDiff against the captured main) and each workspace repo's against its own main. What the
// attempt left in a workspace repo is part of what it did: two attempts that edit the platform
// differently and fail the same way did change something.
func gateNetDiff(g *localGate, workDir, headSHA string) (string, error) {
	var tree strings.Builder
	net, err := netDiff(workDir, headSHA, g.mainSHA)
	if err != nil {
		return "", err
	}
	tree.WriteString(net)
	for _, w := range g.workspaces {
		wHead, err := revParseBranch(w.repoPath, g.branch)
		if err != nil {
			return "", err
		}
		wNet, err := netDiff(w.workDir, wHead, w.mainSHA)
		if err != nil {
			return "", err
		}
		tree.WriteString("\x00@" + w.id + "\n" + wNet)
	}
	return tree.String(), nil
}

// jobInputFingerprint is the progress fingerprint of a failed venue job whose gates earned none
// (ISS-034-3): a job's outcome depends only on committed inputs, so re-running it unchanged
// cannot do better. It is the sha256 over a "job" domain tag, the spec hash, the net diff
// progressFingerprint uses, the generator that refused (if any), and the sorted red check ids and
// sorted refused scope paths; never the diagnostic text, timings, temp paths or attempt ids. Any
// failure to compute it is "", which never compares equal.
func jobInputFingerprint(g *localGate, workDir, headSHA string, v gateVerdict) string {
	tree, err := gateNetDiff(g, workDir, headSHA)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("job\x00" + g.specHash + "\x00" + tree + "\x00gen\x00" + g.genRefusedBy + "\x00checks")
	for _, id := range slices.Sorted(slices.Values(v.redChecks)) {
		b.WriteString("\x00" + id)
	}
	b.WriteString("\x00scope")
	for _, p := range slices.Sorted(slices.Values(v.scopePaths)) {
		b.WriteString("\x00" + p)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// netDiff is what head changes against main in the repo dir holds, as the edit-scope gate nets
// out main: the raw tree diff merge-base(main, head)..head with blob ids (-z, no renames), or,
// with no main, head's tree listing. Paths under the state directory are left out.
func netDiff(dir, head, main string) (string, error) {
	var raw string
	var err error
	if main == "" {
		raw, err = gitStdout(dir, gateGit("ls-tree", "-r", "-z", "--full-tree", head))
	} else {
		var base string
		if base, err = gitStdout(dir, gateGit("merge-base", "--end-of-options", main, head)); err != nil {
			return "", err
		}
		raw, err = gitStdout(dir, gateGit("diff-tree", "-r", "-z", "--no-renames", "--no-ext-diff", "--no-textconv",
			"--raw", "--no-abbrev", strings.TrimSpace(base), head))
	}
	if err != nil {
		return "", err
	}
	// Records are "<meta>\x00<path>\x00" (diff-tree) or "<meta>\t<path>\x00" (ls-tree); the
	// state directory's are dropped.
	var out strings.Builder
	if main == "" {
		for rec := range strings.SplitSeq(raw, "\x00") {
			if _, entry, ok := strings.Cut(rec, "\t"); ok && !strings.HasPrefix(entry, ".aiarch/") {
				out.WriteString(rec + "\x00")
			}
		}
		return out.String(), nil
	}
	parts := strings.Split(raw, "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		if !strings.HasPrefix(parts[i+1], ".aiarch/") {
			out.WriteString(parts[i] + "\x00" + parts[i+1] + "\x00")
		}
	}
	return out.String(), nil
}

// recordCheckRun is step 7: the gate's results become the task's CheckRun on the state
// document (record-check-run, under a local run id), the results tree is kept in the
// results dir the local test-run store reads (the run's artifact), and the record is
// committed onto the branch, on headSHA. It returns the record commit ("" when it made none) and why
// the record failed, or "".
//
// THE RECORD IS NOT THE WORKTREE'S. The checks ran the agent's code in the gate's worktree, and that
// code can rewrite the state document there, stage files or move the branch. So the record starts
// from headSHA's state document read from the shared repo (never the worktree's file), is written by
// record-check-run in a directory made after the checks ended, outside the worktree, and is committed
// with plumbing (commitCheckRun) on headSHA, the branch moved to it only if it still holds headSHA.
func (a *localExecAccess) recordCheckRun(g *localGate, workDir, headSHA string) (recordSHA, why string) {
	runID := localRunID(g.attempt, time.Now())
	if err := ensureTracesDir(g.resultsRoot); err != nil {
		return "", "the check results could not be kept: " + err.Error()
	}
	kept := filepath.Join(g.resultsRoot, runID)
	for _, dir := range []string{checkResultsDir, testResultsDir} {
		src := filepath.Join(workDir, dir)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.CopyFS(filepath.Join(kept, dir), os.DirFS(src)); err != nil {
			return "", "the check results could not be kept: " + err.Error()
		}
	}
	if !gateCommitShape.MatchString(headSHA) {
		return "", "the check run could not be recorded: the judged head " + headSHA + " is not a full commit SHA"
	}
	headDoc, err := gitStdout(a.repoPath, gateGit("cat-file", "blob", headSHA+":"+localStateDocPath))
	if err != nil {
		return "", "the check run could not be recorded: the state document at " + headSHA + " could not be read: " + err.Error()
	}
	recordRoot, err := os.MkdirTemp(filepath.Dir(workDir), "record-*")
	if err != nil {
		return "", "the check run could not be recorded: " + err.Error()
	}
	defer func() { _ = os.RemoveAll(recordRoot) }()
	docPath := filepath.Join(recordRoot, filepath.FromSlash(localStateDocPath))
	if err := os.MkdirAll(filepath.Dir(docPath), 0o700); err != nil {
		return "", "the check run could not be recorded: " + err.Error()
	}
	if err := os.WriteFile(docPath, []byte(headDoc), 0o600); err != nil {
		return "", "the check run could not be recorded: " + err.Error()
	}
	args := []string{"record-check-run", "--spec", g.specPath, "--results", filepath.Join(workDir, checkResultsDir, "results.json"),
		"--run-id", runID, "--artifact", localResultsRoot + "/" + runID,
		"--expect-hash", g.specHash}
	if g.revision != "" {
		args = append(args, "--revision", g.revision)
	}
	recorder := *g
	recorder.env = append(slices.Clone(g.env), "AIARCH_STATE_ROOT="+recordRoot)
	if res := recorder.run(gateStepTimeout, recordRoot, args...); res.code != 0 {
		return "", "the check run could not be recorded: " + res.detail()
	}
	doc, err := readFileInDir(filepath.Dir(docPath), filepath.Base(docPath))
	if err != nil {
		return "", "the check run could not be recorded: " + err.Error()
	}
	if string(doc) == headDoc {
		return "", "" // the run changed nothing to record
	}
	recordSHA, err = a.commitCheckRun(g.branch, headSHA, runID, recordRoot, doc)
	if err != nil {
		return "", "the check run could not be committed: " + singleLine(outputTail(err.Error(), 600))
	}
	return recordSHA, ""
}

// localRunID is a local CheckRun's id: "local-<attempt>-<unix ms>", the attempt with any
// "/" folded to "-" so the id is one path segment (it names the kept results dir). Two
// activities' gates finishing in the same millisecond still get distinct ids.
func localRunID(attempt string, at time.Time) string {
	return "local-" + strings.ReplaceAll(attempt, "/", "-") + "-" + strconv.FormatInt(at.UnixMilli(), 10)
}

// commitCheckRun commits doc as the state document on headSHA, as the gate's identity, and moves
// branch to the commit only if it still holds headSHA; it returns the commit. It is plumbing over the
// shared repo through the isolated gateGit and a private index under scratch (outside every worktree):
// headSHA's tree with the state document's entry replaced, so the commit holds nothing else. The run id
// reaches git only through the message on stdin.
func (a *localExecAccess) commitCheckRun(branch, headSHA, runID, scratch string, doc []byte) (string, error) {
	index := "GIT_INDEX_FILE=" + filepath.Join(scratch, "record.index")
	plumb := func(stdin string, args ...string) (string, error) {
		cmd := gateGit(args...)
		cmd.Env = append(cmd.Env, index,
			"GIT_AUTHOR_NAME=aiarch-checks", "GIT_AUTHOR_EMAIL="+checksCommitterEmail,
			"GIT_COMMITTER_NAME=aiarch-checks", "GIT_COMMITTER_EMAIL="+checksCommitterEmail)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := gitStdout(a.repoPath, cmd)
		return strings.TrimSpace(out), err
	}
	entry, err := plumb("", "ls-tree", headSHA, "--", localStateDocPath)
	if err != nil {
		return "", err
	}
	mode, _, ok := strings.Cut(entry, " ")
	if !ok || (mode != "100644" && mode != "100755") {
		return "", fmt.Errorf("the state document at %s is not a file (%q)", headSHA, entry)
	}
	if _, err := plumb("", "read-tree", headSHA); err != nil {
		return "", err
	}
	blob, err := plumb(string(doc), "hash-object", "-w", "--no-filters", "--stdin")
	if err != nil {
		return "", err
	}
	if _, err := plumb("", "update-index", "--cacheinfo", mode+","+blob+","+localStateDocPath); err != nil {
		return "", err
	}
	tree, err := plumb("", "write-tree")
	if err != nil {
		return "", err
	}
	record, err := plumb("checks: record run "+runID+"\n", "commit-tree", "--no-gpg-sign", tree, "-p", headSHA)
	if err != nil {
		return "", err
	}
	if !gateCommitShape.MatchString(record) {
		return "", fmt.Errorf("commit-tree printed %q, not a commit", record)
	}
	a.gitMu.Lock()
	defer a.gitMu.Unlock()
	if _, err := plumb("", "update-ref", "-m", "checks: record run", "refs/heads/"+branch, record, headSHA); err != nil {
		return "", fmt.Errorf("the branch no longer holds the judged head %s: %w", headSHA, err)
	}
	return record, nil
}

// seatPromptSurface materializes the .claude prompt surface (commands/skills/agents +
// the seat manifest) into the worktree — the EXACT step both seated workflow templates
// run before claude ("Materialize the .claude prompt surface", method-assets
// aiarch-{design,construct}.yml.tmpl: `aiarch-state-mcp seat-assets --dest .`). BOTH arms
// need it: construct AND design run the same thin "/<command>" slash-command dispatch,
// which only resolves once .claude/commands exists in the working tree.
//
// It renders IN PROCESS through methodassets — the single rendering authority the
// seat-assets subcommand itself calls (MaterializeStep scoped to `command` when the step
// has a manifest, Materialize for the full tree otherwise). The executor and the
// aiarch-state-mcp binary it attaches are built from the same module, so the generation
// seated here is the one the binary's validators understand, without a subprocess whose
// argv would carry the worktree path and the command slug.
//
// It writes to the working tree and makes NO commit, so its output cannot advance the
// branch ref (the ref-advanced success gate counts ONLY the agent's own aiarch-state
// commit); and in an operated / scaffolded repo the .claude/{commands,agents,
// skills/the-method*} paths are gitignored, so the render stays uncommitted exactly like
// the cloud runner. A command with no manifest (or an empty one) seats the full tree,
// which is the pre-manifest behaviour.
func seatPromptSurface(workDir, command string) error {
	var err error
	if _, ok := methodassets.ManifestFor(command); command != "" && ok {
		err = methodassets.MaterializeStep(workDir, command)
	} else {
		err = methodassets.Materialize(workDir)
	}
	if err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "localexec: seat .claude prompt surface")
	}
	return nil
}

// ---------------------------------------------------------------------------
// SP1 CAPTURE SEAM — the per-episode trace sink + the bounded in-memory tail.
//
// claudeCommand asks for --output-format stream-json, so the subprocess emits
// one JSON event per line for the WHOLE episode instead of a single closing
// object. That stream is the raw material every later capture step reads, and
// it is unbounded (a long construction run emits megabytes of tool_result
// events), so the spawn site splits it in two:
//
//   - the WHOLE stream is tee'd, verbatim and unbounded, to a per-episode file
//     under the shared repo (<repoPath>/.aiarch/traces/<episodeId>.jsonl) — the
//     durable artifact episodeAccess (internal/resourceaccess/episode) reads
//     back and the trace UI renders;
//   - a BOUNDED tail (tailBufferCap) is kept in memory for the existing
//     diagnostic path. Every in-process consumer of the old unbounded stdout
//     buffer only ever needed the LAST JSON line (the terminal `result` event —
//     see envelopeDetail's end-of-text scan), which the tail preserves by
//     construction.
//
// THE TRUST RULE (assertTraceSinkOutsideGitDir): the agent's Tier-2 sandbox
// write allowlist is exactly [workDir, gitDir] (writeClaudeSettings, in
// dispatch). A trace the observed agent can rewrite is not evidence, so the
// resolved sink must sit OUTSIDE gitDir. On a NON-bare shared repo it does
// (gitDir is <repoPath>/.git; the sink is <repoPath>/.aiarch/traces). On a BARE
// shared repo gitDir IS repoPath, the sink falls inside the agent-writable
// scope, and there is no other in-repo location that does not — so the dispatch
// is REFUSED, loudly and pre-spawn, rather than silently degraded.
// ---------------------------------------------------------------------------

// tailBufferCap bounds the in-memory copy of claude's stdout kept for the
// failure diagnostic. 512KB comfortably spans the terminal `result` event plus
// the events around it, while a whole episode's stream (unbounded) lives only
// in the trace file.
const tailBufferCap = 512 * 1024

// tailBuffer is an io.Writer that retains only the LAST tailBufferCap bytes
// written to it — the drop-in replacement for the unbounded bytes.Buffer this
// package used to hand exec.Cmd as cmd.Stdout.
//
// SUFFIX, not prefix: the one thing the diagnostic path needs is the stream's
// FINAL JSON line (the terminal `result` event), so an overflowing stream must
// discard from the FRONT. Overflow is trimmed by copying the retained suffix
// down in place, which keeps the backing array bounded rather than re-slicing
// forward forever.
//
// No mutex: exec.Cmd writes from its own copying goroutine and cmd.Wait()
// establishes the happens-before edge before any reader runs — the same
// discipline the bytes.Buffer it replaces relied on.
type tailBuffer struct {
	buf []byte
}

var _ io.Writer = (*tailBuffer)(nil)

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n >= tailBufferCap {
		// A single write larger than the cap: keep only its own suffix.
		b.buf = append(b.buf[:0], p[n-tailBufferCap:]...)
		return n, nil
	}
	b.buf = append(b.buf, p...)
	if excess := len(b.buf) - tailBufferCap; excess > 0 {
		b.buf = b.buf[:copy(b.buf, b.buf[excess:])]
	}
	return n, nil
}

// String returns the retained tail. Callers treat it exactly as they treated
// bytes.Buffer.String() — see this block's header for why the tail suffices.
func (b *tailBuffer) String() string { return string(b.buf) }

// Bytes returns the retained tail. The slice aliases the buffer, matching
// bytes.Buffer.Bytes()'s contract; callers here only read it.
func (b *tailBuffer) Bytes() []byte { return b.buf }

// episodeTracesDir is the per-repo trace directory. It is the SAME path
// episodeAccess resolves (internal/resourceaccess/episode/episodeaccess.go's
// NewLocalFSEpisodeAccess) — one repo per server config, name-as-identity —
// duplicated rather than shared because the two RAs must not import each other
// (NoSideways).
func episodeTracesDir(repoPath string) string {
	return filepath.Join(repoPath, ".aiarch", "traces")
}

// assertTraceSinkOutsideGitDir enforces THE TRUST RULE (see this block's
// header): the per-episode trace sink must not fall inside gitDir, the one
// agent-writable path outside the throwaway worktree. Both paths are resolved
// through symlinks first (macOS spells the same temp dir /var/… and
// /private/var/…, and git's --absolute-git-dir returns the resolved form), so
// containment is decided on real paths rather than on spelling.
func assertTraceSinkOutsideGitDir(repoPath, gitDir string) error {
	sink := resolvePath(episodeTracesDir(repoPath))
	git := resolvePath(gitDir)
	if sink == git || strings.HasPrefix(sink, git+string(os.PathSeparator)) {
		return fwra.New(fwra.Infrastructure,
			"localexec: refusing to dispatch — the per-episode trace sink "+sink+
				" is INSIDE the agent-writable git dir "+git+
				" (a BARE shared repo makes gitDir == repoPath), so the agent could rewrite its own trace; "+
				"point the local rail at a NON-bare working checkout, and run "+
				"`git config receive.denyCurrentBranch updateInstead` in it so pushes to its "+
				"checked-out branch still land")
	}
	return nil
}

// trackedTracesPathspec is the ONE pathspec both the guard below and its
// diagnostic speak, kept as a literal (forward slashes) because git's pathspec
// grammar is platform-independent — unlike filepath.Join's separator.
const trackedTracesPathspec = ".aiarch/traces"

// maxNamedTrackedTraces bounds how many offending paths the refusal names. A
// merged ledger can carry hundreds; the operator needs enough to recognise the
// shape and the count to know the scale, not the whole list in one error string.
const maxNamedTrackedTraces = 5

// assertNoTrackedTraceFiles is the cheap guard for the SECOND agent-reachable
// limit of the local profile's episode evidence, recorded in the 2026-08-02
// final-review amendment to the self-improvement spec's §5 trust rule.
//
// THE HOLE IT PLUGS: assertTraceSinkOutsideGitDir keeps the sink out of the
// agent's write allowlist, so an agent cannot rewrite the LIVE trace file. It
// cannot, however, stop an agent from creating .aiarch/traces/** INSIDE its own
// throwaway worktree and committing them onto its activity branch — that is
// ordinary, allowed work inside the sandbox. Once such a branch merges, a fresh
// clone of the shared repo MATERIALISES agent-authored ledger files that are
// indistinguishable, on disk, from captured evidence. Live capture in an
// existing checkout is unaffected (the untracked working-tree sidecar wins), but
// the repo has stopped being a trustworthy evidence source, so further dispatch
// is refused rather than quietly appending real episodes beside forged ones.
//
// ONE `git ls-files` at the shared checkout, deliberately: it detects the state
// that actually poisons a clone (tracked on the checked-out branch). It does not
// scan every unmerged branch, and it is not meant to — HARD assurance against a
// self-authored trail is the deployed profile / audit-spine's job; the local
// profile is explicitly the lower-assurance tier.
//
// A git failure REFUSES rather than passes: this runs mid-dispatch, after the
// worktree for this run was already created from the same repo, so git working
// is a settled fact by now — an evaluation that cannot be made is not evidence
// that the repo is clean. (The constructor's boot-time probe keeps its
// best-effort posture; that one runs before any repo may exist.)
func assertNoTrackedTraceFiles(repoPath string) error {
	// -z: NUL-delimited, so a path containing a newline cannot smuggle itself
	// past the split — the adversary here is an agent choosing filenames.
	out, err := gitExec(repoPath, exec.Command("git", "ls-files", "-z", "--", trackedTracesPathspec))
	if err != nil {
		return fwra.Wrap(fwra.Infrastructure, err,
			"localexec: refusing to dispatch — could not check whether "+trackedTracesPathspec+
				" is tracked in the shared repo "+repoPath+
				" (the episode ledger must stay UNTRACKED to be evidence)")
	}
	tracked := make([]string, 0, maxNamedTrackedTraces)
	total := 0
	for p := range strings.SplitSeq(out, "\x00") {
		if p == "" {
			continue
		}
		total++
		if len(tracked) < maxNamedTrackedTraces {
			tracked = append(tracked, p)
		}
	}
	if total == 0 {
		return nil
	}
	named := strings.Join(tracked, ", ")
	if total > len(tracked) {
		named += ", … (" + strconv.Itoa(total) + " total)"
	}
	return fwra.New(fwra.Infrastructure,
		"localexec: refusing to dispatch — the episode ledger path "+trackedTracesPathspec+
			" has TRACKED files in the shared repo "+repoPath+": "+named+
			". The ledger is the supervisor's evidence and must stay UNTRACKED: an agent can commit "+
			"these from inside its own worktree, so tracked entries may be agent-authored rather than captured. "+
			"Remove them from version control (`git rm -r --cached "+trackedTracesPathspec+
			"`, commit on the shared repo's checked-out branch) and keep the `.aiarch/traces/` gitignore entry in place")
}

// resolvePath renders a path in its canonical, symlink-free absolute form,
// degrading to the cleaned absolute path when a component does not exist yet
// (the traces dir is resolved BEFORE it is created) or cannot be resolved.
func resolvePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	// EvalSymlinks fails on a not-yet-existing leaf, so resolve the deepest
	// EXISTING ancestor and re-attach the remainder.
	rest := ""
	for cur := abs; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// openEpisodeTrace enforces the trust rule, materialises the traces directory
// (with the self-ignoring .gitignore, so an operated repo needs no scaffold
// change — the SAME convention episodeAccess writes), and opens the episode's
// trace file for writing.
//
// O_TRUNC, deliberately: the episode id is the submit dedup token, which is
// derived from the caller's idempotency key and is therefore REUSED by a retry
// of the same activity. Truncating guarantees a retry's stream replaces the
// previous attempt's rather than interleaving with it — a half-and-half file
// would be unparseable evidence.
func (a *localExecAccess) openEpisodeTrace(episodeID, gitDir string) (string, traceWriteCloser, error) {
	if err := assertTraceSinkOutsideGitDir(a.repoPath, gitDir); err != nil {
		slog.Error("localexec: per-episode trace sink is inside the agent-writable git dir; dispatch refused",
			"repoPath", a.repoPath, "gitDir", gitDir, "episodeId", episodeID)
		return "", nil, err
	}
	// The trust rule's second half (see assertNoTrackedTraceFiles): the sink
	// being outside the write allowlist is not enough if the ledger has been
	// committed into the repo, because then a fresh clone hands out
	// agent-authored files as evidence.
	if err := assertNoTrackedTraceFiles(a.repoPath); err != nil {
		slog.Error("localexec: episode ledger paths are tracked in the shared repo; dispatch refused",
			"repoPath", a.repoPath, "episodeId", episodeID)
		return "", nil, err
	}
	dir := episodeTracesDir(a.repoPath)
	if err := ensureTracesDir(dir); err != nil {
		return "", nil, fwra.Wrap(fwra.Infrastructure, err, "localexec: create traces dir")
	}
	name := episodeID + ".jsonl"
	f, err := openTraceFileOnDisk(dir, name)
	if err != nil {
		return "", nil, fwra.Wrap(fwra.Infrastructure, err, "localexec: open episode trace file")
	}
	return filepath.Join(dir, name), f, nil
}

// traceWriteCloser is the trace file's surface as the tee and the close path use
// it: write the stream, flush it, close it.
type traceWriteCloser interface {
	io.Writer
	Sync() error
	Close() error
}

// openTraceFileOnDisk is the production trace-file open: truncating, owner-only,
// and confined to the traces directory (an os.Root refuses a name that escapes it).
func openTraceFileOnDisk(dir, name string) (traceWriteCloser, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// openInDir opens name for reading, confined to dir (an os.Root refuses a name
// that escapes it).
func openInDir(dir, name string) (*os.File, error) {
	return os.OpenInRoot(dir, name)
}

// readFileInDir reads name, confined to dir (an os.Root refuses a name that
// escapes it).
func readFileInDir(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

// ensureTracesDir creates the traces directory and writes the self-ignoring
// ".gitignore" ("*\n") on first use. Mirrors episodeAccess's
// ensureTracesDirLocked — the two RAs write into the SAME directory and must
// agree on this convention, but must not import each other.
func ensureTracesDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(".gitignore", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = f.WriteString("*\n")
	return err
}

// traceSink wraps the per-episode trace file for the tee so a mid-run write
// fault (a full disk, a vanished mount) cannot KILL the run it is observing.
//
// WHY THIS EXISTS — the exact mechanism, because it is not obvious: cmd.Stdout
// here is an io.MultiWriter, not an *os.File, so os/exec gives the child a PIPE
// and copies from it on a goroutine whose whole body is
// `_, err := io.Copy(w, pr); pr.Close(); return err` (go1.26.4,
// exec.Cmd.writerDescriptor). A Write error therefore ends the copy AND CLOSES
// THE READ END IMMEDIATELY. claude does not block — its next write to stdout
// takes EPIPE and it dies part-way through the run, having half-committed
// whatever it was doing. A full disk while teeing would kill a live construction
// run, which is a far worse outcome than the lost tail of a log.
//
// So the first fault is recorded on the sink and logged at ERROR (the truncation
// is never silent), and every write after it is dropped while still reporting
// success, keeping the pipe draining to the end. awaitCompletion then reads
// s.err and marks the run record (localRun.traceTruncated) so the incompleteness
// travels with the run rather than living only in a log line. The bytes.Buffer
// this tee replaced could never fail, so this preserves the pre-existing
// "capturing stdout cannot break the run" property.
type traceSink struct {
	file traceWriteCloser
	path string
	err  error
}

var _ io.Writer = (*traceSink)(nil)

func (s *traceSink) Write(p []byte) (int, error) {
	if s.err != nil {
		return len(p), nil
	}
	if _, err := s.file.Write(p); err != nil {
		s.err = err
		slog.Error("localexec: per-episode trace write failed; the trace is TRUNCATED (the run itself continues)",
			"tracePath", s.path, "cause", err.Error())
	}
	return len(p), nil
}

// closeEpisodeTrace flushes the trace to durable storage and closes it. Called
// by awaitCompletion the moment cmd.Wait() returns — BEFORE anything reads or
// mines the output — so the file on disk is complete and no reader ever sees a
// partially-flushed stream. A flush/close fault is logged, never fatal: the run's
// own outcome does not depend on the trace.
func closeEpisodeTrace(traceFile traceWriteCloser, tracePath string) {
	if traceFile == nil {
		return
	}
	if err := traceFile.Sync(); err != nil {
		slog.Warn("localexec: could not fsync the episode trace", "tracePath", tracePath, "cause", err.Error())
	}
	if err := traceFile.Close(); err != nil {
		slog.Warn("localexec: could not close the episode trace", "tracePath", tracePath, "cause", err.Error())
	}
}

// ---------------------------------------------------------------------------
// THE EPISODE MINER — the trace file → EpisodeSummary reduction.
//
// The trace written by the tee above is the raw evidence; this is the ONE place
// that reads it back and states what the episode cost and did. It runs after
// closeEpisodeTrace, so it reads a complete, no-longer-written file.
//
// WHAT IS AND IS NOT AUTHORITATIVE:
//
//   - Usage is the TERMINAL result event's own usage — the CLI's authoritative
//     accounting for the whole episode.
//   - StreamedUsage is the PER-TURN total, and it is DEDUPLICATED BY
//     message.id. This is the one non-obvious rule in the miner, and getting it
//     wrong silently inflates every number: stream-json emits SEVERAL assistant
//     events for a single turn (one per content block — a text block, then the
//     tool_use block, …), each carrying the SAME message.id and the SAME
//     CUMULATIVE usage block for that turn, not a delta. Summing them
//     unconditionally double-counts; on the two success fixtures it inflated
//     cache_read by 46% and cache_create by 97%. So the LAST usage seen for a
//     given message.id supersedes the earlier ones, and the sum runs once over
//     those per-turn values at the end. An assistant event with no message.id
//     (an older/synthetic shape) falls back to direct summing.
//
//     Deduplicated, StreamedUsage reproduces the terminal event's In, CacheRead
//     and CacheCreate EXACTLY on both success fixtures. Out still differs (2 vs
//     171, 3 vs 266) because a turn's output_tokens is a partial count at the
//     moment the event is emitted while the terminal event has the final one —
//     a REAL divergence, which is why both totals are recorded and neither is
//     reconciled against the other.
//   - ToolCallCounts counts MAIN-LOOP tool_use blocks only. Blocks on an event
//     carrying parent_tool_use_id are EXCLUDED — not re-attributed anywhere:
//     SubagentSpan carries no counts field, so a span records THAT a subagent ran
//     and WHEN, never what it did. "The agent called Write twice" therefore means
//     the agent itself, and a subagent's tool calls appear in no count at all.
//   - Outcome keys on `is_error`, NOT on subtype. A real captured failure
//     stream ends in a terminal event of subtype "success" with
//     is_error true — a CLI quirk that a subtype-only reading would report as a
//     successful episode.
//   - NO TERMINAL EVENT ⇒ GAP. Not a success, not a failure: the stream stopped
//     before the CLI said how it ended (killed subprocess, truncated trace), so
//     the miner says it cannot tell rather than guessing. Everything observed
//     before the gap is still reported — partial evidence is not no evidence.
//
// WHY THE GAP REASON IS A SEPARATE RETURN VALUE: EpisodeSummary deliberately
// carries no reason field (Task 4 — GapReason lives on episodeAccess's
// EpisodeRecord, which the Manager assembles at persist time from what it knows).
// So the reason travels back to the caller out-of-band, where it is LOGGED at
// WARN. It is deliberately NOT stored on the run record: the observation's
// Diagnostic already carries every operator-facing fact this package knows (the
// lost-run sentence on the lost path, Task 5's truncation notice on a failed
// truncated run), and Task 7's Manager composes EpisodeRecord.GapReason from the
// observation — which never had access to a run-record field anyway.
// ---------------------------------------------------------------------------

// syntheticModel is the model name the CLI writes on an assistant event it fabricated itself (an
// API error, a refusal to start): there is no model behind it.
const syntheticModel = "<synthetic>"

// episodeStreamMaxLineBytes bounds ONE stream-json event line. A single tool
// result can be large, so a 64KB limit is far too small; 1MB spans every event
// shape observed while still refusing to buffer a pathological line into memory
// unbounded. A line ABOVE this is skipped and the scan CONTINUES — see
// scanEpisodeLines.
const episodeStreamMaxLineBytes = 1 << 20

// streamUsage is the token block as it appears BOTH on an assistant event's
// message and on the terminal result event. Fields absent from a given shape
// simply stay zero — every consumer here is additive.
type streamUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

func (u streamUsage) episodeUsage() EpisodeUsage {
	return EpisodeUsage{
		In:          u.InputTokens,
		Out:         u.OutputTokens,
		CacheRead:   u.CacheReadInputTokens,
		CacheCreate: u.CacheCreationInputTokens,
	}
}

func addUsage(dst *EpisodeUsage, u streamUsage) {
	dst.In += u.InputTokens
	dst.Out += u.OutputTokens
	dst.CacheRead += u.CacheReadInputTokens
	dst.CacheCreate += u.CacheCreationInputTokens
}

// streamContentBlock is one entry of an assistant/user message's content array.
// Only tool_use blocks are read here (type + name).
type streamContentBlock struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// streamMessage is the `message` envelope on assistant/user events. Content is
// left RAW and decoded separately: some CLI versions spell a user message's
// content as a plain string rather than an array, and that must cost us the
// event's model/usage, not the whole line.
//
// ID is the TURN identity, and it is what makes StreamedUsage correct: several
// assistant events share one id and repeat that turn's CUMULATIVE usage. See the
// section header.
type streamMessage struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Usage   *streamUsage    `json:"usage"`
	Content json.RawMessage `json:"content"`
}

// streamEvent is the TOLERANT union of every stream-json event shape this miner
// reads. It deliberately names only the fields it uses: the CLI adds event types
// and fields between versions, and an unknown one must be a no-op, never a parse
// failure.
type streamEvent struct {
	Type            string         `json:"type"`
	Subtype         string         `json:"subtype"`
	Model           string         `json:"model"` // top level, on the system/init event
	ParentToolUseID string         `json:"parent_tool_use_id"`
	Timestamp       string         `json:"timestamp"`
	Message         *streamMessage `json:"message"`
	Usage           *streamUsage   `json:"usage"` // top level, on the terminal result event
	TotalCostUSD    *float64       `json:"total_cost_usd"`
	NumTurns        *int64         `json:"num_turns"`
	IsError         *bool          `json:"is_error"`
}

// parseEpisodeStream reduces one claude `--output-format stream-json` trace to
// the EpisodeSummary the observation reports. See this section's header for what
// each field means and why.
//
// started/ended are the caller's own wall-clock bounds (the dispatch and
// completion instants). Either may be ZERO, in which case the corresponding
// bound is derived from the stream's OWN first/last event timestamp — which is
// what the restart-lost path has: an orphaned trace and no run record to date it.
//
// TOLERANCE IS THE POINT: a trace is a log, not a document. Blank lines,
// non-JSON noise (a crashed CLI's stack trace, a stray warning on stdout), a
// half-written final line and an OVER-LONG line are all SKIPPED INDIVIDUALLY and
// the scan continues — losing the events that did parse because of the ones that
// did not would be the worst possible trade, and the terminal result event is
// the LAST line, so anything that abandons the rest of the file turns a
// successful episode into a gap. The returned error is reserved for a genuine
// READ fault; the summary accumulated up to that point is still returned
// alongside it, and reads as a gap.
//
// Returns (summary, reachedModel, gapReason, err). gapReason is non-empty exactly when the
// outcome is a gap, and explains what is missing. reachedModel is whether the stream holds an
// assistant turn from a real model (not the synthetic stand-in the CLI writes for a request it
// could not make) with output tokens: the one fact that says the work was judged by a model at all.
func parseEpisodeStream(r io.Reader, episodeID, tracePath string, started, ended time.Time) (EpisodeSummary, bool, string, error) {
	sum := EpisodeSummary{EpisodeID: episodeID, StartedAt: started, EndedAt: ended}
	if tracePath != "" {
		p := tracePath
		sum.TracePath = &p
	}

	acc := newEpisodeAccumulator()
	skipped, scanErr := scanEpisodeLines(r, func(line []byte) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			return // blank line or plain noise — not an event
		}
		var ev streamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return // a half-written / foreign line: skip it, keep the rest
		}
		acc.observe(ev)
	})
	if skipped > 0 {
		// Never silent: an over-long line is REAL event data we discarded, unlike
		// the noise lines above.
		slog.Warn("localexec: skipped over-long line(s) while mining an episode trace",
			"episodeId", episodeID, "tracePath", tracePath,
			"skippedLines", skipped, "maxLineBytes", episodeStreamMaxLineBytes)
	}

	acc.applyStreamFields(&sum)
	if acc.terminal == nil {
		sum.Outcome = EpisodeGap
		reason := "the stream ended without a terminal result event"
		if scanErr != nil {
			reason += "; reading it stopped early: " + scanErr.Error()
		}
		return sum, acc.reachedModel, reason, scanErr
	}
	applyTerminalEvent(&sum, *acc.terminal)
	return sum, acc.reachedModel, "", scanErr
}

// scanEpisodeLines calls fn for every complete line in r, SKIPPING any line
// longer than episodeStreamMaxLineBytes and continuing with the next one. It
// returns how many lines were skipped that way, plus any genuine read fault.
//
// WHY NOT bufio.Scanner: a Scanner whose token exceeds its max buffer returns
// bufio.ErrTooLong and then yields NO FURTHER TOKENS — one oversized
// tool_result line would abandon the whole rest of the file. The terminal result
// event is the LAST line of a trace, so that failure mode silently converts a
// successful episode into a gap, losing its usage, cost and outcome. Skipping
// the one bad line instead is the same tolerance the non-JSON-line rule already
// applies, and it keeps memory bounded by the same constant.
//
// The slice handed to fn is only valid FOR THE DURATION OF THE CALL — on the
// common path it aliases the reader's internal buffer. Callers must consume it
// (parse, copy) before returning.
func scanEpisodeLines(r io.Reader, fn func(line []byte)) (skipped int, err error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var (
		buf      []byte // accumulates a line that spans several reads
		overlong bool   // the line in flight already blew the cap; drain it
	)
	for {
		chunk, readErr := br.ReadSlice('\n')
		full := !errors.Is(readErr, bufio.ErrBufferFull)

		switch {
		case overlong:
			// mid-skip: swallow this piece
		case len(buf)+len(chunk) > episodeStreamMaxLineBytes:
			overlong, buf = true, nil
		case !full:
			buf = append(buf, chunk...) // more of this line is coming
		case len(buf) == 0:
			fn(chunk) // whole line in one read — no copy needed
		default:
			fn(append(buf, chunk...))
		}

		if full {
			if overlong {
				skipped++
			}
			buf, overlong = buf[:0], false
		} else {
			continue // same line continues; do not touch readErr, it is ErrBufferFull
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return skipped, nil
			}
			return skipped, readErr
		}
	}
}

// episodeAccumulator is parseEpisodeStream's fold state: everything learned from
// the events BEFORE the terminal one, plus the terminal one itself. Split out so
// the parse stays a readable scan-decode-observe loop and each fold rule is
// separately legible.
type episodeAccumulator struct {
	// turnUsage holds the LAST usage block seen for each assistant message.id.
	// Several events share one id and repeat that turn's CUMULATIVE usage, so a
	// later event supersedes an earlier one and the sum runs ONCE at the end —
	// see the section header for the double-counting this prevents.
	turnUsage map[string]streamUsage
	// unkeyedUsage sums assistant events that carry usage but NO message.id
	// (an older or synthetic shape); there is nothing to dedup them by, so they
	// are added directly.
	unkeyedUsage    EpisodeUsage
	sawStreamedTurn bool

	tools           map[string]int64
	spans           map[string]*SubagentSpan
	spanOrder       []string // first-seen order — deterministic output
	firstAt, lastAt time.Time
	terminal        *streamEvent
	initModel       string
	assistantModel  string
	// reachedModel is whether any assistant event came from a real model and produced output
	// tokens (see parseEpisodeStream).
	reachedModel bool
}

func newEpisodeAccumulator() *episodeAccumulator {
	return &episodeAccumulator{
		turnUsage: map[string]streamUsage{},
		tools:     map[string]int64{},
		spans:     map[string]*SubagentSpan{},
	}
}

// observe folds ONE decoded event in.
func (acc *episodeAccumulator) observe(ev streamEvent) {
	acc.observeTiming(ev)
	switch {
	case ev.Type == "system" && ev.Subtype == "init":
		if acc.initModel == "" {
			acc.initModel = ev.Model
		}
	case ev.Type == "assistant" && ev.Message != nil:
		acc.observeAssistant(ev)
	case ev.Type == "result":
		acc.terminal = &ev // the LAST one wins; the CLI emits exactly one
	}
}

// observeTiming widens the episode's own time bounds and, for a parented event,
// its subagent span. A parented event with NO usable timestamp still PROVES the
// span exists; it just cannot date it — recording the id with nil bounds is
// honest, dropping the span would not be.
func (acc *episodeAccumulator) observeTiming(ev streamEvent) {
	at, dated := parseStreamTimestamp(ev.Timestamp)
	if dated {
		if acc.firstAt.IsZero() || at.Before(acc.firstAt) {
			acc.firstAt = at
		}
		if acc.lastAt.IsZero() || at.After(acc.lastAt) {
			acc.lastAt = at
		}
	}
	if ev.ParentToolUseID != "" {
		acc.extendSpan(ev.ParentToolUseID, at)
	}
}

// extendSpan widens (or opens) the span for one parent_tool_use_id. A zero `at`
// records the span's existence without dating it.
func (acc *episodeAccumulator) extendSpan(toolUseID string, at time.Time) {
	sp, ok := acc.spans[toolUseID]
	if !ok {
		sp = &SubagentSpan{ToolUseID: toolUseID}
		acc.spans[toolUseID] = sp
		acc.spanOrder = append(acc.spanOrder, toolUseID)
	}
	if at.IsZero() {
		return
	}
	if sp.StartedAt == nil || at.Before(*sp.StartedAt) {
		t := at
		sp.StartedAt = &t
	}
	if sp.EndedAt == nil || at.After(*sp.EndedAt) {
		t := at
		sp.EndedAt = &t
	}
}

// observeAssistant folds one assistant event: its model, its turn's tokens
// (deduplicated by message.id — subagent turns included, since a token total is
// not an attribution), and its tool calls (MAIN-LOOP ONLY — a parented event's
// tool calls are EXCLUDED from every count, because SubagentSpan has no counts
// field to attribute them to).
func (acc *episodeAccumulator) observeAssistant(ev streamEvent) {
	if acc.assistantModel == "" {
		acc.assistantModel = ev.Message.Model
	}
	if m := ev.Message.Model; m != "" && m != syntheticModel && ev.Message.Usage != nil && ev.Message.Usage.OutputTokens > 0 {
		acc.reachedModel = true
	}
	if u := ev.Message.Usage; u != nil {
		acc.sawStreamedTurn = true
		if id := ev.Message.ID; id != "" {
			acc.turnUsage[id] = *u // LAST wins: the block is cumulative for the turn
		} else {
			addUsage(&acc.unkeyedUsage, *u)
		}
	}
	if ev.ParentToolUseID != "" {
		return
	}
	for _, b := range decodeContentBlocks(ev.Message.Content) {
		if b.Type == "tool_use" && b.Name != "" {
			acc.tools[b.Name]++
		}
	}
}

// applyStreamFields writes everything learned from the non-terminal events onto
// the summary. Caller-supplied time bounds always win; a zero one falls back to
// the stream's own first/last timestamp.
func (acc *episodeAccumulator) applyStreamFields(sum *EpisodeSummary) {
	if sum.StartedAt.IsZero() {
		sum.StartedAt = acc.firstAt
	}
	if sum.EndedAt.IsZero() {
		sum.EndedAt = acc.lastAt
	}
	// The init event's model is the run's CONFIGURED model and is what the
	// operator chose; an assistant event's model can be a synthetic stand-in
	// (failure.jsonl's "<synthetic>"), so it is only the fallback.
	if model := firstNonEmpty(acc.initModel, acc.assistantModel); model != "" {
		sum.Model = &model
	}
	if acc.sawStreamedTurn {
		// ONE addition per TURN, not per event. Integer addition is commutative,
		// so map iteration order does not affect the total.
		total := acc.unkeyedUsage
		for _, u := range acc.turnUsage {
			addUsage(&total, u)
		}
		sum.StreamedUsage = &total
	}
	if len(acc.tools) > 0 {
		sum.ToolCallCounts = acc.tools
	}
	for _, id := range acc.spanOrder {
		sum.SubagentSpans = append(sum.SubagentSpans, *acc.spans[id])
	}
}

// applyTerminalEvent writes the fields ONLY the terminal result event carries.
// Each stays nil when the event omits it — an absent cost is not a zero cost.
func applyTerminalEvent(sum *EpisodeSummary, ev streamEvent) {
	if ev.Usage != nil {
		sum.Usage = ev.Usage.episodeUsage()
	}
	if ev.TotalCostUSD != nil {
		c := *ev.TotalCostUSD
		sum.CostUSD = &c
	}
	if ev.NumTurns != nil {
		n := *ev.NumTurns
		sum.NumTurns = &n
	}
	sum.Outcome = terminalEventOutcome(ev)
}

// terminalEventOutcome reads the terminal result event's verdict. is_error is
// checked FIRST and independently of subtype: the real captured failure fixture
// is subtype "success" with is_error true, so subtype alone lies. An unknown
// subtype (error_max_turns, error_during_execution, …) is a failure too — only
// an explicitly successful shape reports success.
func terminalEventOutcome(ev streamEvent) EpisodeOutcome {
	if ev.IsError != nil && *ev.IsError {
		return EpisodeFailed
	}
	switch ev.Subtype {
	case "success", "":
		return EpisodeSucceeded
	default:
		return EpisodeFailed
	}
}

// decodeContentBlocks reads a message's content array, tolerating every other
// spelling (a plain string, null, a foreign shape) as "no blocks".
func decodeContentBlocks(raw json.RawMessage) []streamContentBlock {
	if len(raw) == 0 {
		return nil
	}
	var blocks []streamContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	return blocks
}

// parseStreamTimestamp reads an event's RFC3339 timestamp. Not every event type
// carries one (the system/hook/rate_limit events do not), so absence is normal
// and reported as ok=false rather than as a fault.
func parseStreamTimestamp(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// episodeTraceTruncatedGapNote prefixes the trace-write fault on an episode's
// gap reason. Distinct from localExecTraceTruncatedNotice (which goes on the
// run's operator-facing diagnostic) — same fact, two audiences.
const episodeTraceTruncatedGapNote = "the per-episode trace is INCOMPLETE, writing it failed: "

// mineEpisode reopens the just-closed trace and reduces it to the summary the
// terminal observation reports. Called on EVERY completion path (success,
// failure, and the already-cancelled short-circuit) from awaitCompletion, after
// closeEpisodeTrace — so the file it reads is complete and unwritten-to.
//
// NEVER FATAL, and never nil for a run that actually dispatched an agent: an
// unreadable or unparseable trace yields a GAP-outcome summary, because "an
// agent ran and we cannot say what it did" is precisely the fact the capture
// seam exists to record. It returns nil ONLY when the run had no agent at all
// (run.episodeID == "" — the local merge job, which spawns no claude and opens
// no trace, and must never be handed a fabricated episode).
//
// truncation, when non-nil, is the trace-write fault Task 5 recorded: the
// artifact is missing an unknown suffix. It is folded into the gap reason and
// does NOT change the outcome — a truncated trace that still contains its
// terminal result event told us how the episode ended.
func (a *localExecAccess) mineEpisode(run *localRun, tracePath string, endedAt time.Time, truncation error) (*EpisodeSummary, bool) {
	if run.episodeID == "" {
		return nil, false // not an agentic episode (the merge job) — nothing to summarise
	}
	sum, reached, gapReason := a.readEpisodeTrace(run, tracePath, endedAt)
	if truncation != nil {
		gapReason = strings.TrimSpace(gapReason + " " + episodeTraceTruncatedGapNote + truncation.Error())
	}
	if gapReason != "" {
		slog.Warn("localexec: the episode summary is incomplete",
			"episodeId", run.episodeID, "tracePath", tracePath, "reason", gapReason)
	}
	return &sum, reached
}

// readEpisodeTrace is mineEpisode's IO half: open, parse, or degrade to a gap.
func (a *localExecAccess) readEpisodeTrace(run *localRun, tracePath string, endedAt time.Time) (EpisodeSummary, bool, string) {
	f, err := openInDir(episodeTracesDir(a.repoPath), run.episodeID+".jsonl")
	if err != nil {
		return EpisodeSummary{
			EpisodeID: run.episodeID,
			StartedAt: run.startedAt,
			EndedAt:   endedAt,
			Outcome:   EpisodeGap,
		}, false, "the per-episode trace could not be reopened: " + err.Error()
	}
	defer func() { _ = f.Close() }()
	sum, reached, gapReason, err := parseEpisodeStream(f, run.episodeID, tracePath, run.startedAt, endedAt)
	if err != nil && gapReason == "" {
		gapReason = "the per-episode trace could not be read in full: " + err.Error()
	}
	return sum, reached, gapReason
}

// orphanedTraceEpisode recovers what can be recovered for a RESTART-LOST run:
// the in-memory record is gone, but the trace the dispatch wrote is still on
// disk, and the episode id is recoverable from the handle itself (the id IS the
// dedup token). Returns nil when no trace exists — which is also what keeps a
// lost LOCAL MERGE job (a handle and a token, but no agent and no trace) from
// being handed a fabricated episode.
//
// THE OUTCOME IS FORCED TO GAP even when the trace carries a terminal result
// event. The result event says the AGENT finished; it says nothing about the
// RA's own post-conditions (the branch ref advanced, the worktree came down),
// which the lost awaitCompletion never verified. Reporting a success this
// realisation cannot attest would be exactly the fake success state the local
// arm's outcome table refuses everywhere else.
func (a *localExecAccess) orphanedTraceEpisode(token string) *EpisodeSummary {
	dir, name := episodeTracesDir(a.repoPath), token+".jsonl"
	path := filepath.Join(dir, name)
	f, err := openInDir(dir, name)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	// Zero bounds: nothing dates this run any more, so the stream's own first/last
	// event timestamps are the only honest interval available.
	sum, _, gapReason, err := parseEpisodeStream(f, token, path, time.Time{}, time.Time{})
	if err != nil {
		slog.Warn("localexec: could not fully read the orphaned trace of a restart-lost run",
			"episodeId", token, "tracePath", path, "cause", err.Error())
	}
	sum.Outcome = EpisodeGap
	slog.Warn("localexec: reporting a GAP episode recovered from a restart-lost run's orphaned trace",
		"episodeId", token, "tracePath", path, "streamGap", gapReason)
	return &sum
}

// awaitCompletion blocks on the claude subprocess, verifies its commits advanced
// the activity branch ref in the SHARED repo (worktree commits land there
// directly — no push; partial progress on a failed run is already durable),
// removes the worktree, cleans up the temp dirs, then records the terminal outcome.
// (An archistrator-initiated cancel no longer exists: CancelAgenticJob was deleted in
// dct4 — no pause ever cancelled a running job.)
//
// On EVERY failing outcome it also surfaces what claude actually said — the
// bounded detail onto the diagnostic, the full output onto a durable log dir —
// see the LOCAL-RUN OBSERVABILITY block below for why that is load-bearing.
func (a *localExecAccess) awaitCompletion(
	runCtx context.Context,
	run *localRun,
	cmd *exec.Cmd,
	runCancel context.CancelFunc,
	scope completionScope,
	sink *traceSink,
	stdout *tailBuffer,
	stderr *bytes.Buffer,
) {
	branch, beforeSHA, workDir := scope.branch, scope.beforeSHA, scope.workDir
	tracePath := sink.path

	waitErr := cmd.Wait()
	runCancel()

	// cmd.Wait() has already joined the stdout-copying goroutine, so every byte
	// claude wrote has reached the tee AND sink.err is stable. Flush + close the
	// trace HERE, before any step below reads the tail or (Task 6) mines the
	// stream: the file on disk is complete from this point on, and no reader ever
	// races the writer.
	closeEpisodeTrace(sink.file, tracePath)
	traceTruncation := sink.err

	// Mine the episode from the file just closed, BEFORE any lock: it is
	// filesystem IO, and this function's standing discipline is that a concurrent
	// ObserveAgenticJob poll never waits on IO. The summary is published below on
	// whichever completion path this run turns out to be on.
	endedAt := time.Now().UTC()
	episode, reachedModel := a.mineEpisode(run, tracePath, endedAt, traceTruncation)

	a.gitMu.Lock()
	afterSHA, revErr := revParseBranch(a.repoPath, branch)
	a.gitMu.Unlock()
	// The run advanced the activity's work if it committed on the project's branch OR on a
	// workspace repo's: a task that edits only the platform commits only there.
	advanced, revErr := a.runAdvanced(scope.workspaces, branch, afterSHA != beforeSHA, revErr)

	// Steps 5–7 of the local sequence (dispatch's doc comment): the gates run whatever
	// the agent's outcome — the templates' always() — over the branch tip the agent
	// left, and BEFORE the worktree comes down. afterSHA stays the AGENT's tip: the
	// ref-advanced check below judges what the agent committed, not the record commit
	// the gates add on top of it.
	var verdict gateVerdict
	if scope.gate != nil && revErr == nil {
		verdict = a.runGates(scope.gate, afterSHA)
	}
	gateFailure := verdict.failure()
	timedOut := waitErr != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded)
	// The work facts read the branch the gate just judged, before the worktree comes down. They are
	// reported beside the outcome below and never change it.
	work := a.workFacts(scope, advanced, timedOut, revErr, verdict)

	a.gitMu.Lock()
	removeErr := removeWorktree(a.repoPath, workDir)
	a.gitMu.Unlock()
	a.removeWorkspaceWorktrees(scope.workspaces)

	// Read before the parent dir goes: the sidecar lives in it.
	refusal := readWriteRefusals(refusalsPath(scope.parentDir))
	_ = os.RemoveAll(scope.parentDir)

	// The TRACE-INTEGRITY marker: whether the captured artifact is complete is a fact
	// about the trace, true no matter how the run itself ended.
	run.mu.Lock()
	if traceTruncation != nil {
		run.traceTruncated = true
		run.traceTruncationReason = traceTruncation.Error()
	}
	run.mu.Unlock()

	status, diagnostic, stderrShown := localRunOutcome(waitErr, revErr, removeErr, timedOut, advanced, stderr.String())
	agentFailed := status == localRunFailed
	switch {
	case gateFailure == "":
	case status == localRunSucceeded:
		// The agent did its part, but the job's gates refuse the result: a failed run
		// whose diagnostic is the gate's, as the cloud job's "Fail on a red check".
		status, diagnostic = localRunFailed, gateFailure
	default:
		diagnostic += "; " + gateFailure
	}
	if status == localRunFailed {
		// The failure-path IO (temp-dir write) deliberately runs BEFORE the record
		// lock, matching this function's existing discipline: every other blocking
		// step (git subprocesses, RemoveAll) also completes before the lock, so a
		// concurrent ObserveAgenticJob poll never waits on filesystem IO.
		stderrForDetail := stderr.String()
		if stderrShown {
			// classifyLocalExecFailure already embedded the stderr tail in the
			// leading sentence — do not print it twice.
			stderrForDetail = ""
		}
		// A refused write is why a run that committed nothing committed nothing: say so, with the rule
		// ids and the first message, ahead of whatever the agent said about it.
		diagnostic += refusalSuffix(agentFailed, refusal)
		if detail := claudeOutputDetail(stdout.String(), stderrForDetail); detail != "" {
			diagnostic += localExecDetailSeparator + detail
		}
		// A truncated trace is stated on the diagnostic too, LAST, so an operator
		// reading the failure panel knows the artifact trace_path.txt points at is
		// missing a suffix — the detail above came from the in-memory tail, which
		// the write fault never touched, so the two are independent facts. Only on
		// the failing path: a SUCCESSFUL run must keep an empty diagnostic (nothing
		// downstream expects prose there), and the run record's traceTruncated flag
		// carries the same fact for that case.
		if traceTruncation != nil {
			diagnostic += localExecTraceTruncatedNotice + traceTruncation.Error()
		}
		logFailedRun(branch, diagnostic, tracePath, stderr.Bytes())
	}

	run.mu.Lock()
	run.status = status
	run.diagnostic = diagnostic
	run.episode = episode
	run.reachedModel = reachedModel
	run.work = work
	// A run that never reached the model proves nothing about the work, so its red checks must not
	// make two attempts look alike (FIX-065: a network outage was counted as no progress).
	if scope.gate != nil && reachedModel {
		run.fingerprint = scope.gate.fingerprint
	}
	if status == localRunFailed {
		run.cause, run.faultClass = classifyLocal(localOutcome{
			timedOut: timedOut, reachedModel: reachedModel, agentFailed: agentFailed,
			stderr: stderr.String(), detail: diagnostic, gate: verdict, refusal: refusal,
		})
		run.gateFailures = verdict.redChecks
	}
	run.mu.Unlock()
}

// workFactsPathCap bounds a run's reported net work paths.
const workFactsPathCap = 50

// workFacts is what a gated run left on its branch, measured from the task base (the dispatch's, else
// the worktree's), and what its gate found at the tip: facts the Manager decides credit from, nil for
// a run without gates. AdvancedThisRun and TimedOut are always filled. The rest is attested only
// when the venue can pin it: the branch read, no workspace repo (the gate's verdict is not pinned to
// their SHAs), the tip re-read after the gate, and the base an ancestor of that tip; otherwise the
// facts say why not, and carry nothing else. It runs before the worktree comes down.
func (a *localExecAccess) workFacts(scope completionScope, advanced, timedOut bool, revErr error, verdict gateVerdict) *WorkFacts {
	if scope.gate == nil {
		return nil
	}
	w := &WorkFacts{AdvancedThisRun: advanced, TimedOut: timedOut}
	unattested := func(reason string) *WorkFacts {
		w.UnattestedReason = reason
		return w
	}
	if revErr != nil {
		return unattested("the target branch could not be read after the run: " + revErr.Error())
	}
	if len(scope.workspaces) > 0 {
		return unattested("the run edits workspace repos; the gate's verdict is not pinned to their SHAs")
	}
	a.gitMu.Lock()
	tip, err := revParseBranch(a.repoPath, scope.branch)
	a.gitMu.Unlock()
	if err != nil {
		return unattested("the branch tip could not be read after the gate: " + err.Error())
	}
	base := scope.taskBase
	if base == "" {
		base = scope.worktreeBase
	}
	if !gateCommitShape.MatchString(base) || !gateCommitShape.MatchString(tip) {
		return unattested("the task base " + base + " or the branch tip " + tip + " is not a full commit SHA")
	}
	if _, err := gitExec(a.repoPath, gateGit("merge-base", "--is-ancestor", base, tip)); err != nil {
		return unattested("the task base " + base + " is not an ancestor of the branch tip " + tip)
	}
	paths, err := netWorkPaths(a.repoPath, base, tip, scope.gate.mainSHA, scope.gate.generated)
	if err != nil {
		return unattested("the net work since the task base could not be read: " + singleLine(outputTail(err.Error(), 600)))
	}
	w.Attested = true
	w.BaseSHA, w.TipSHA = base, tip
	w.NetWorkSinceBase = len(paths) > 0
	// Judged over EVERY path, before the cap: a path past the fiftieth is work too.
	w.NetWorkInTaskScope = taskScopeOf(scope.gate, verdict, paths)
	if len(paths) > workFactsPathCap {
		paths = paths[:workFactsPathCap]
	}
	w.NetWorkPaths = paths
	w.Gate = &GateFacts{Green: verdict.green(), HeadSHA: verdict.headSHA, RecordSHA: verdict.recordSHA}
	return w
}

// netWorkPaths are the paths of the work on the branch between base and tip that is the task's own:
// those that (a) differ between base and tip, (b) differ between tip and its merge-base with main
// (mainSHA, when the repo has one), so nothing a refresh from main brought in counts, and (c) some
// non-merge commit in base..tip touched whose committer is not the venue (venueCommitterEmails), so
// neither the job's generated commit nor the gate's CheckRun record counts, and neither does a
// refresh's merge commit. Minus the task's generated paths; sorted and uncapped (workFacts caps what
// it reports). Every git call is the gate's isolated one, over full SHAs.
func netWorkPaths(repo, base, tip, mainSHA string, generated []string) ([]string, error) {
	for _, sha := range []string{base, tip} {
		if !gateCommitShape.MatchString(sha) {
			return nil, fmt.Errorf("%q is not a full commit SHA", sha)
		}
	}
	diffPaths := func(from string) (map[string]bool, error) {
		out, err := gitStdout(repo, gateGit("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", from, tip))
		if err != nil {
			return nil, err
		}
		set := map[string]bool{}
		for _, p := range strings.Split(out, "\x00") {
			if p != "" {
				set[p] = true
			}
		}
		return set, nil
	}
	paths, err := diffPaths(base)
	if err != nil {
		return nil, err
	}
	if mainSHA != "" {
		if !gateCommitShape.MatchString(mainSHA) {
			return nil, fmt.Errorf("main %q is not a full commit SHA", mainSHA)
		}
		mb, err := gitStdout(repo, gateGit("merge-base", mainSHA, tip))
		if err != nil {
			return nil, err
		}
		mb = strings.TrimSpace(mb)
		if !gateCommitShape.MatchString(mb) {
			return nil, fmt.Errorf("the merge base of main and the tip %q is not a full commit SHA", mb)
		}
		offMain, err := diffPaths(mb)
		if err != nil {
			return nil, err
		}
		maps.DeleteFunc(paths, func(p string, _ bool) bool { return !offMain[p] })
	}
	touched, err := nonVenueCommitPaths(repo, base, tip, mainSHA)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(paths, func(p string, _ bool) bool { return !touched[p] || slices.Contains(generated, p) })
	return slices.Sorted(maps.Keys(paths)), nil
}

// taskScopeOf is whether every net-work path lies inside the task's edit scope. The net work spans
// every attempt of the task's round, where each attempt's edit-scope gate judged only its own diff, so
// an out-of-scope commit an earlier, red attempt left would otherwise be credited to a later one. The
// judge is the edit-scope gate's own matcher, in the state tool (`task-scope`): the RA does not hold
// the scope grammar, and the tool is what the gate already runs. It judges the spec the fresh gate
// re-resolved, never the agent's. No paths is vacuously in scope.
//
// It FAILS CLOSED. In scope is exit 0 AND stdout exactly taskScopeAck: a state tool that predates the
// subcommand does not fail on it, it falls through to the MCP server, which reads EOF on the nil stdin
// and exits 0 silently. The kept spec must still hash to the sum the gate took of it (scopeSum), and
// the tool is held to the dispatched spec hash (--expect-hash scopeHash), so a spec swapped for
// another valid one is refused. A spec the gate did not keep, a hash that does not match, a tool that
// could not run or any other answer is NOT in scope, so a doubt never earns credit.
func taskScopeOf(g *localGate, verdict gateVerdict, paths []string) bool {
	if len(paths) == 0 {
		return true
	}
	if g == nil || len(verdict.scopeSpec) == 0 || verdict.scopeHash == "" || sha256Hex(verdict.scopeSpec) != verdict.scopeSum {
		return false
	}
	dir, err := os.MkdirTemp("", "aiarch-task-scope-*")
	if err != nil {
		return false
	}
	defer func() { _ = os.RemoveAll(dir) }()
	specFile, listFile := filepath.Join(dir, "spec.json"), filepath.Join(dir, "paths")
	if os.WriteFile(specFile, verdict.scopeSpec, 0o600) != nil ||
		os.WriteFile(listFile, []byte(strings.Join(paths, "\x00")), 0o600) != nil {
		return false
	}
	judge := *g
	judge.env = verdict.scopeEnv
	res := judge.run(gateStepTimeout, dir, "task-scope", "--spec", specFile, "--paths", listFile, "--expect-hash", verdict.scopeHash)
	return res.err == nil && res.stdout == taskScopeAck+"\n"
}

// taskScopeAck is the one line the state tool's task-scope prints when every path is in the task's
// edit scope (its own taskScopeAck; the RA may not import the tool's package). Nothing else is in scope.
const taskScopeAck = "task-scope: in scope"

// sha256Hex is the hex sha256 of b, the form fileSHA256 reports a file's.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// nonVenueCommitPaths are the paths the non-merge commits of base..tip touched, of the commits whose
// committer is not the venue and that main (mainSHA, when the repo has one) does not hold: a commit a
// refresh merged in from main is another task's work, whoever committed it. Each commit's record opens with an empty field (a path never is one)
// and then \x01 and the committer's email, so a path can never be read as a commit's header.
func nonVenueCommitPaths(repo, base, tip, mainSHA string) (map[string]bool, error) {
	args := []string{"log", "--no-merges", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-show-signature",
		"-z", "--format=%x00%x01%ce", "--name-only", tip, "--not", base}
	if mainSHA != "" {
		args = append(args, mainSHA)
	}
	out, err := gitStdout(repo, gateGit(args...))
	if err != nil {
		return nil, err
	}
	touched := map[string]bool{}
	fields := strings.Split(out, "\x00")
	venue, first := true, false
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch {
		case f == "":
			// A commit's record starts here: its header is the next field.
			if i+1 >= len(fields) {
				continue
			}
			i++
			email, ok := strings.CutPrefix(fields[i], "\x01")
			if !ok {
				return nil, fmt.Errorf("git log: a commit record without its committer: %q", fields[i])
			}
			venue, first = slices.Contains(venueCommitterEmails, email), true
		case first:
			// The header's line break precedes the commit's first path.
			first = false
			if p := strings.TrimPrefix(f, "\n"); !venue && p != "" {
				touched[p] = true
			}
		default:
			if !venue {
				touched[f] = true
			}
		}
	}
	return touched, nil
}

// copyEpisodeSummary returns an independent copy of a summary for handing across
// the port, or nil for nil. The struct is copied AND its map/slice fields are
// cloned: a shallow copy would share ToolCallCounts and SubagentSpans by
// reference, letting any caller mutate this RA's own run record through them.
// (run.episode is only ever set alongside a terminal status, so a running
// observation gets nil here by construction.)
func copyEpisodeSummary(src *EpisodeSummary) *EpisodeSummary {
	if src == nil {
		return nil
	}
	out := *src
	out.ToolCallCounts = maps.Clone(src.ToolCallCounts)
	out.SubagentSpans = slices.Clone(src.SubagentSpans)
	return &out
}

// localRunOutcome maps one finished claude invocation onto its terminal run
// status + the RA's OWN leading diagnostic sentence. Pure (no locks, no IO, no
// context) so the whole outcome table is directly testable and so
// awaitCompletion stays a thin sequence of steps.
//
// The third return value reports whether the diagnostic ALREADY carries a stderr
// excerpt (only classifyLocalExecFailure adds one), which is how awaitCompletion
// avoids printing stderr twice when it appends the claude-output detail.
func localRunOutcome(
	waitErr, revErr, removeErr error,
	timedOut, advanced bool,
	stderrText string,
) (localRunStatus, string, bool) {
	switch {
	case timedOut:
		return localRunFailed, "construction pipeline timed out", false
	case waitErr != nil:
		return localRunFailed, classifyLocalExecFailure(waitErr, stderrText), true
	case revErr != nil:
		// claude exited 0 but the durable post-condition cannot even be VERIFIED —
		// NOT a success (no fake success states). ("target branch" reads honestly for
		// both arms: the construct activity/<id> branch and the design session branch.)
		return localRunFailed, "run completed but the target branch could not be verified: " + revErr.Error(), false
	case !advanced:
		// claude exited 0 but committed NOTHING — no target branch ref (the project's, or a
		// workspace repo's) advanced, so the durable post-condition (work landed on the branch) does not
		// hold. The worktree-rework analog of the former push-failure failure, and the
		// local mirror of aiarch-design.yml's "Verify claude pushed a commit" guard.
		// THE canonical black-box case: without the appended claude-output detail this
		// sentence is ALL the operator ever sees.
		return localRunFailed, "run completed but produced no commits on the target branch", false
	case removeErr != nil:
		// The commits ARE durable (refs advanced in the shared repo), but a
		// worktree that cannot be removed still holds the target branch checked
		// out and would block the NEXT worktree add — surface it rather than
		// declaring clean success over a wedged workspace.
		return localRunFailed, "run committed but the worktree could not be removed: " + removeErr.Error(), false
	default:
		return localRunSucceeded, "", false
	}
}

// localRunLostDiagnostic is the terminal-failure diagnostic ObserveAgenticJob
// reports for a well-formed handle whose in-memory run record is GONE. The local executor
// keeps run records ONLY in memory (a.runs), so a server RESTART mid-run loses them while
// the Manager's Temporal workflow still holds the PipelineHandle and keeps polling. Unlike
// the cloud arm (a GitHub Actions run is durable + re-observable across restarts), a lost
// LOCAL run is UNRECOVERABLE — reporting it terminal-failed (not a perpetual running/
// pending) is what lets the observe loop reach StageDraftFailed and the human Retry/
// Withdraw gate instead of spinning to the maxObservePolls (1h) ceiling (F-R1).
const localRunLostDiagnostic = "local run record not found — the server restarted while this run was in flight; the run cannot be recovered, retry to re-dispatch"

// ObserveAgenticJob reads the in-memory run record and maps its status to the
// infrastructure-neutral PipelinePhase. A malformed/foreign-shaped handle is ContractMisuse.
//
// RESTART-LOST RUN (F-R1): a WELL-FORMED handle whose run record is MISSING from a.runs is
// NOT a live run — the local executor registers the record synchronously in Submit before
// returning the handle, so within one process a handle always has its record. A missing
// record therefore means the process RESTARTED and lost the in-memory map. That run can
// never reappear, so it is reported as a TERMINAL PhaseFailed observation (nil error,
// localRunLostDiagnostic) — NOT fwra.NotFound and NOT a still-running phase — so the
// Manager's observe loop hits its terminal-phase branch and routes to StageDraftFailed
// rather than looping to the maxObservePolls ceiling. This DIVERGES DELIBERATELY from
// actions.go's cloud arm (durable, re-observable runs → a GC'd handle is fwra.NotFound):
// the divergence exists precisely because in-memory local runs are not restart-durable.
func (a *localExecAccess) ObserveAgenticJob(_ fwra.Context, handle PipelineHandle) (PipelineObservation, error) {
	token, ok := localTokenFromHandle(handle)
	if !ok {
		return PipelineObservation{}, fwra.New(fwra.ContractMisuse, "agenticjob(localexec): malformed PipelineHandle")
	}
	a.mu.Lock()
	run, ok := a.runs[token]
	a.mu.Unlock()
	if !ok {
		// The run record is gone but its trace may not be: report the GAP episode
		// recoverable from the handle's own token alongside the unchanged terminal
		// failure. On this path localRunLostDiagnostic IS the gap's explanation —
		// EpisodeSummary carries no reason field, and the observation already has
		// one place to say why.
		var cause FailureCause = &RunnerLost{Detail: localRunLostDiagnostic}
		return PipelineObservation{
			Handle:     handle,
			Phase:      PhaseFailed,
			Diagnostic: localRunLostDiagnostic,
			Episode:    a.orphanedTraceEpisode(token),
			Cause:      &cause,
			FaultClass: faultClassFor(cause),
		}, nil
	}

	run.mu.Lock()
	defer run.mu.Unlock()
	obs := PipelineObservation{Handle: run.handle, Phase: localPhase(run.status)}
	if run.status == localRunSucceeded || run.status == localRunFailed {
		obs.ReachedModel = run.reachedModel
	}
	if run.status == localRunFailed {
		obs.Diagnostic = run.diagnostic
		obs.FailedStep = run.agentStep
		if run.fingerprint != "" {
			obs.ProgressFingerprint = &run.fingerprint
		}
		// A failure no classification named (a refused dispatch, a merge or refresh job) is unknown,
		// never silently a host fault.
		cause, class := run.cause, run.faultClass
		if cause == nil {
			cause, class = &UnknownCause{Detail: run.diagnostic}, FaultUnknown
		}
		obs.Cause, obs.FaultClass = &cause, class
		obs.GateFailures = slices.Clone(run.gateFailures)
	}
	if run.status == localRunSucceeded || run.status == localRunFailed {
		obs.Work = copyWorkFacts(run.work)
	}
	obs.Episode = copyEpisodeSummary(run.episode)
	return obs, nil
}

// copyWorkFacts returns an independent copy of a run's work facts, or nil for nil: the paths and the
// gate are cloned, so no caller can mutate the run record through them.
func copyWorkFacts(src *WorkFacts) *WorkFacts {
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

// localOutcome is what classifyLocal reads of one finished local run.
type localOutcome struct {
	// timedOut is whether the run hit its time limit.
	timedOut bool
	// reachedModel is whether the run reached the model (a venue job, which runs no agent, reports
	// true: there is nothing to reach).
	reachedModel bool
	// agentFailed is whether the agent itself failed: it exited non-zero, committed nothing, or its
	// work could not be verified.
	agentFailed bool
	// stderr is the agent process's stderr and detail the run's diagnostic.
	stderr, detail string
	// gate is what the gates found.
	gate gateVerdict
	// generationRefusal is the generation refusal that barred a gated run's agent (or a job), nil
	// when generation did not refuse.
	generationRefusal *GenerationRefused
	// refusal is the state write the Method write gate refused during the run, nil when none was.
	refusal *WriteRefused
}

// classifyLocal says why a failed local run failed, and whose fault it is. The model not having been
// reached comes first, and is the venue's: nothing the agent or the gates then said is evidence
// about the work.
//
//	timed out, model unreached            infraTimeout     host
//	model unreached, 429 / rate limit     rateLimited      host
//	model unreached                       modelUnreachable host
//	generation refused                    generationRefused{generator, detail}  gate
//	edit-scope gate red                   toolRefusedByPolicy{paths}  agent
//	checks red                            gateRed{checks}  gate
//	agent failed after a refused write    writeRefused{verb, findings}  agent
//	agent exit non-zero or no commits     agentGaveUp      agent
//	anything else                         unknown
//
// (A lost run, whose record the server no longer holds, is runnerLost and never reaches here.)
func classifyLocal(o localOutcome) (FailureCause, FaultClass) {
	var cause FailureCause
	switch {
	case !o.reachedModel && o.timedOut:
		cause = &InfraTimeout{Detail: o.detail}
	case !o.reachedModel && rateLimitedText(o.stderr, o.detail):
		cause = &RateLimited{Detail: o.detail}
	case !o.reachedModel:
		cause = &ModelUnreachable{Detail: o.detail}
	case o.generationRefusal != nil:
		cause = o.generationRefusal
	case o.gate.scopeRed:
		cause = &ToolRefusedByPolicy{Paths: slices.Clone(o.gate.scopePaths)}
	case o.gate.checksRed:
		cause = &GateRed{Checks: slices.Clone(o.gate.redChecks)}
	case o.agentFailed && o.refusal != nil:
		cause = o.refusal
	case o.agentFailed:
		cause = &AgentGaveUp{Detail: o.detail}
	default:
		cause = &UnknownCause{Detail: o.detail}
	}
	return cause, faultClassFor(cause)
}

// rateLimitedText is whether the run's own output says the model refused it for rate or quota.
func rateLimitedText(texts ...string) bool {
	for _, t := range texts {
		t = strings.ToLower(t)
		if strings.Contains(t, "429") || strings.Contains(t, "rate limit") || strings.Contains(t, "rate_limit") ||
			strings.Contains(t, "rate-limit") || strings.Contains(t, "overloaded") {
			return true
		}
	}
	return false
}

// faultClassFor is whose fault a failure is, by its cause: the host's (the model was never reached),
// the agent's (it was, and the agent did not deliver), the gate's (the checks are red) or nobody
// known. A switch over a sealed sum, exhaustive by the lint.
func faultClassFor(cause FailureCause) FaultClass {
	switch cause.(type) {
	case *ModelUnreachable, *RateLimited, *RunnerLost, *InfraTimeout:
		return FaultHost
	case *AgentGaveUp, *NoProgressCause, *ToolRefusedByPolicy, *WriteRefused:
		return FaultAgent
	case *GateRed, *GenerationRefused, *PlatformGapCause:
		return FaultGate
	case *UnknownCause:
		return FaultUnknown
	case nil:
		return FaultUnknown
	}
	return FaultUnknown
}

// observationWire is PipelineObservation's wire form: the cause is the sum's own
// {"kind","model"} envelope, which the plain struct tags cannot write.
type observationWire struct {
	pipelineObservationFields
	Cause json.RawMessage `json:"Cause,omitempty"`
}

// pipelineObservationFields is PipelineObservation without its sum-typed member.
type pipelineObservationFields PipelineObservation

// MarshalJSON writes the observation with its cause as the sum's envelope, so the observation
// survives the Temporal boundary (a plain interface would decode into nothing).
func (o PipelineObservation) MarshalJSON() ([]byte, error) {
	w := observationWire{pipelineObservationFields: pipelineObservationFields(o)}
	w.pipelineObservationFields.Cause = nil
	if o.Cause != nil && *o.Cause != nil {
		raw, err := MarshalFailureCause(*o.Cause)
		if err != nil {
			return nil, err
		}
		w.Cause = raw
	}
	return json.Marshal(w)
}

// UnmarshalJSON reads what MarshalJSON wrote; an unknown cause kind is refused.
func (o *PipelineObservation) UnmarshalJSON(data []byte) error {
	var w observationWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*o = PipelineObservation(w.pipelineObservationFields)
	o.Cause = nil
	if len(w.Cause) > 0 {
		cause, err := UnmarshalFailureCause(w.Cause)
		if err != nil {
			return err
		}
		if cause != nil {
			o.Cause = &cause
		}
	}
	return nil
}

// localPhase maps the in-memory run status onto the port's PipelinePhase.
func localPhase(s localRunStatus) PipelinePhase {
	switch s {
	case localRunRunning:
		return PhaseRunning
	case localRunSucceeded:
		return PhaseSucceeded
	case localRunFailed:
		return PhaseFailed
	default:
		return PhasePending
	}
}

// localTokenFromHandle unpacks the dedup token from a "local:<token>" handle. A
// zero/malformed/foreign-shaped handle (e.g. an actions.go "run/<id>" handle
// crossing into the wrong realisation) returns ok=false.
func localTokenFromHandle(h PipelineHandle) (string, bool) {
	s := string(h)
	if !strings.HasPrefix(s, localHandlePrefix) {
		return "", false
	}
	token := strings.TrimPrefix(s, localHandlePrefix)
	if token == "" {
		return "", false
	}
	return token, true
}

// classifyLocalExecFailure builds a diagnostic for a non-zero/never-started claude
// exit — Step 3's "map subprocess exit codes into the run-status vocabulary the
// poll loop expects". Unlike claudecli.go's classifyClaudeCLIFailureText this does
// NOT attempt fault-KIND classification (Auth/QuotaExhausted/Transient) — Observe's
// contract carries only a PipelinePhase + a free-text Diagnostic (the Manager's
// intervention path treats every PhaseFailed uniformly, exactly as actions.go's
// neutralDiagnostic does for a failed GitHub Actions run), so a plain, honest
// description (including a bounded stderr tail for debuggability) is what the
// contract needs.
func classifyLocalExecFailure(runErr error, stderrText string) string {
	tail := outputTail(stderrText, localExecDetailMaxBytes)
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		if tail != "" {
			return fmt.Sprintf("construction pipeline failed: claude exited %d: %s", exitErr.ExitCode(), tail)
		}
		return fmt.Sprintf("construction pipeline failed: claude exited %d", exitErr.ExitCode())
	}
	return "construction pipeline failed to start: " + runErr.Error()
}

// outputTail bounds a diagnostic's subprocess-output excerpt to the LAST n bytes
// (Non-goal: this is a summary, never a log firehose — the same discipline
// actions.go's neutralDiagnostic doc comment cites from
// agenticJobAccess.md). Used for stderr AND for unstructured stdout:
// when a process dies mid-flight, what it printed LAST is what explains it.
// Rune-safe — the excerpt reaches a UI panel, so it never splits a multi-byte
// character into a replacement glyph.
func outputTail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	tail := s[len(s)-n:]
	for len(tail) > 0 && !utf8.ValidString(tail) {
		tail = tail[1:] // drop the leading fragment of a split rune
	}
	return "…" + tail
}

// outputHead bounds an excerpt to the FIRST n bytes — the counterpart to
// outputTail, used for STRUCTURED messages (claude's JSON result/error text),
// where the informative part is the opening clause and the tail is trailing
// prose. Rune-safe for the same reason as outputTail.
func outputHead(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	head := s[:n]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1] // drop the trailing fragment of a split rune
	}
	return head + "…"
}

// ---------------------------------------------------------------------------
// LOCAL-RUN OBSERVABILITY — surfacing what claude actually said.
//
// THE BLACK-BOX FAILURE MODE this exists to kill: awaitCompletion used to
// DISCARD the subprocess's stdout outright (a bare `_ = stdout`), so a local run
// that failed to advance the branch surfaced to the operator as exactly ONE
// sentence — "run completed but produced no commits on the target branch" — with
// nothing to distinguish an MCP server that failed to attach, an unresolved
// slash command, an auth terminal, a sandbox denial, and an agent that simply
// decided there was nothing to do. Those demand completely different operator
// responses, and the ONE artifact that tells them apart was being thrown away.
//
// claudeCommand passes --output-format stream-json, so stdout is a machine-readable
// stream of JSON events whose LAST line is the terminal `result` envelope (the
// same subtype/is_error/result fields the former single-object format carried).
// The helpers below mine it along two complementary channels:
//
//   - the DIAGNOSTIC gets a hard-bounded, single-line clause (this string is
//     rendered in the web UI's failure panel, so it must stay presentable).
//     It reads the BOUNDED TAIL of stdout (tailBuffer), which is sufficient
//     precisely because envelopeDetail scans from the END for that last line;
//   - a DURABLE LOG DIR gets stderr plus a POINTER to the run's per-episode
//     trace file (which already holds the full, untruncated stdout stream —
//     see the SP1 CAPTURE SEAM block), because the bounded clause is by
//     construction lossy.
//
// Scope discipline: this is OBSERVABILITY ONLY. Nothing here changes claudeCommand,
// the sandbox settings, the env allowlist, or the escape hatch (see the SECURITY
// POSTURE block below), and nothing here logs the AIARCH_* rig or the process
// env — only claude's OWN output is surfaced.
//
// KNOWN INTERACTION (accepted, not hidden): construction's deriveFailureReason
// classifies a diagnostic by substring ("timed out"), so appended agent prose
// containing that phrase could tip a non-timeout failure into the timed-out
// FailureReason bucket. The leading sentence is never rewritten and the detail
// is always appended AFTER it, which keeps the common cases right; tightening
// that matcher is a Manager-side change, deliberately not made from this RA.
// ---------------------------------------------------------------------------

const (
	// localExecDetailSeparator joins the RA's own failure sentence to the
	// claude-derived detail. The leading sentence is NEVER rewritten or replaced —
	// downstream consumers match on its vocabulary — so the panel reads as
	// "<what went wrong> — claude output: <what claude said>".
	localExecDetailSeparator = " — claude output: "
	// localExecDetailMaxBytes hard-bounds BOTH the appended detail and the stderr
	// tail classifyLocalExecFailure already embedded. The full text lives in the
	// durable log dir instead.
	localExecDetailMaxBytes = 500
	// localExecSubtypeMaxBytes bounds the envelope's subtype label so a
	// pathological value can never crowd out the message it labels.
	localExecSubtypeMaxBytes = 64
	// localExecTraceTruncatedNotice introduces the trace-integrity clause
	// awaitCompletion appends when the per-episode trace could not be written in
	// full. Deliberately worded so it cannot be mistaken for something claude
	// said, and deliberately free of the vocabulary construction's
	// deriveFailureReason matches on ("timed out") — see the KNOWN INTERACTION
	// note in this block's header.
	localExecTraceTruncatedNotice = " — WARNING: the per-episode trace is INCOMPLETE, writing it failed: "
)

// claudeResultEnvelope is the SUBSET of claude's `--output-format json` result
// object this package reads. Decoding is deliberately tolerant: every field is
// optional, an unknown shape yields "" rather than an error, and a field claude
// stops emitting simply disappears from the diagnostic. This is a debugging
// convenience on a failure path — surviving upstream shape drift matters far
// more than decoding strictly.
//
// Result is the agent's own closing message (a JSON string in practice); Error
// may be either a string or a structured object, so both are held as raw JSON
// and rendered by jsonText.
type claudeResultEnvelope struct {
	Subtype string          `json:"subtype"`
	IsError bool            `json:"is_error"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

// claudeOutputDetail distils a finished claude invocation's captured output into
// ONE bounded, single-line, human-readable clause for the diagnostic, trying the
// most informative source first:
//
//  1. the JSON result envelope (structured: the subtype + the agent's own
//     result/error text — what an operator actually needs);
//  2. raw stdout, when claude died before emitting valid JSON (a crash, a
//     startup failure, a usage error) — the envelope is absent exactly when
//     something went badly enough to be worth reading verbatim;
//  3. stderr, only when stdout yielded nothing at all. Callers whose leading
//     sentence ALREADY carries a stderr tail pass stderrText="" to avoid
//     duplicating it.
//
// Returns "" when the process produced no output whatsoever — the caller then
// leaves its leading sentence untouched rather than appending an empty clause.
func claudeOutputDetail(stdoutText, stderrText string) string {
	if detail := envelopeDetail(stdoutText); detail != "" {
		return detail
	}
	if raw := singleLine(stdoutText); raw != "" {
		return outputTail(raw, localExecDetailMaxBytes)
	}
	return outputTail(singleLine(stderrText), localExecDetailMaxBytes)
}

// envelopeDetail renders the human clause from claude's JSON result envelope, or
// "" when stdout carries no decodable envelope (claude may die before emitting
// one). The whole of stdout is tried first; failing that, the LAST JSON-object
// line is tried, because claude can print warnings/progress ahead of the final
// envelope.
func envelopeDetail(stdoutText string) string {
	raw := strings.TrimSpace(stdoutText)
	if raw == "" {
		return ""
	}
	env, ok := decodeClaudeEnvelope(raw)
	if !ok {
		lines := strings.Split(raw, "\n")
		for i := len(lines) - 1; i >= 0 && !ok; i-- {
			if line := strings.TrimSpace(lines[i]); strings.HasPrefix(line, "{") {
				env, ok = decodeClaudeEnvelope(line)
			}
		}
	}
	if !ok {
		return ""
	}
	return env.detail()
}

// detail renders one envelope as "<subtype>: <message>", degrading to whichever
// half is present. The subtype alone is still worth surfacing: on a no-commit
// run, a bare "success" tells the operator claude believed it was DONE (an agent
// or prompt problem) rather than that it broke (an infrastructure problem).
func (env claudeResultEnvelope) detail() string {
	label := outputHead(env.Subtype, localExecSubtypeMaxBytes)
	if label == "" && env.IsError {
		label = "error"
	}
	text := singleLine(jsonText(env.Result))
	if text == "" {
		text = singleLine(jsonText(env.Error))
	}
	switch {
	case label != "" && text != "":
		return label + ": " + outputHead(text, localExecDetailMaxBytes-len(label)-2)
	case text != "":
		return outputHead(text, localExecDetailMaxBytes)
	default:
		return label
	}
}

// decodeClaudeEnvelope parses one candidate JSON object. A JSON value that is
// not an object (a bare string/number/array) fails to decode into the struct and
// is reported as not-an-envelope, which is what routes the caller to the raw
// fallback.
func decodeClaudeEnvelope(s string) (claudeResultEnvelope, bool) {
	var env claudeResultEnvelope
	if err := json.Unmarshal([]byte(s), &env); err != nil {
		return claudeResultEnvelope{}, false
	}
	return env, true
}

// jsonText renders an envelope field that may be EITHER a JSON string (the usual
// `result`) or an arbitrary JSON value (a structured `error`) as plain text: a
// string is unquoted, anything else passes through as its compact JSON so a
// structured error is still readable rather than silently dropped.
func jsonText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(raw))
}

// singleLine collapses every whitespace run (newlines, tabs, indentation) into a
// single space. The diagnostic lands in a ONE-LINE failure panel, and an agent's
// multi-paragraph result text would otherwise wreck that layout.
func singleLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// localExecLogDirPattern names the durable post-mortem log dir (os.MkdirTemp
// pattern). Grep-friendly on purpose: the operator finds every kept run with one
// glob under the OS temp dir.
const localExecLogDirPattern = "aiarch-localexec-logs-*"

// localExecTracePathFile names the one-line pointer file the durable log dir
// carries INSTEAD of a verbatim stdout copy: the absolute path of the run's
// per-episode trace (see the SP1 CAPTURE SEAM block).
const localExecTracePathFile = "trace_path.txt"

// persistFailedRunOutput writes the claude subprocess's stderr — and a POINTER
// to its per-episode trace file — to a fresh temp dir that deliberately
// OUTLIVES the run.
//
// LIFECYCLE — and why this is not simply the run's own parent temp dir: that dir
// hosts the git worktree and is removed on EVERY path (keeping it would strand a
// removed worktree's files and defeat the executor's own hygiene), so the logs
// go to a SEPARATE dir that nothing in this package ever deletes. Nothing is
// written inside the user's checkout — same rule as the worktree and mcp-config
// dirs. The OS temp reaper is the only collector, exactly as it already is for
// crash-leftover worktrees. A SUCCESSFUL run writes NOTHING, so normal operation
// accumulates no log litter; only genuine failures leave a trail.
//
// A partially-written dir is still returned (with the error) so the caller can
// point the operator at whatever DID land.
func persistFailedRunOutput(tracePath string, stderr []byte) (string, error) {
	dir, err := os.MkdirTemp("", localExecLogDirPattern)
	if err != nil {
		return "", err
	}
	// stdout is NO LONGER duplicated here: since the SP1 capture seam the whole
	// stream-json event stream is already durable, verbatim and untruncated, in the
	// per-episode trace file under the shared repo — a second full copy in the OS
	// temp dir would be a stale, unbounded duplicate of it. What the post-mortem
	// dir needs is the WAY IN, so it records the trace's path. stderr is claude's
	// own diagnostic stream, not part of that trace, so it is still kept verbatim.
	if err := os.WriteFile(filepath.Join(dir, localExecTracePathFile), []byte(tracePath+"\n"), 0o600); err != nil {
		return dir, err
	}
	if err := os.WriteFile(filepath.Join(dir, "stderr.log"), stderr, 0o600); err != nil {
		return dir, err
	}
	return dir, nil
}

// logFailedRun emits the server-side record of a failed local dispatch: the SAME
// enriched diagnostic the web UI shows, PLUS the durable log path. Both matter —
// the Managers log only the phase transition and the diagnostic they were handed,
// so without this the detail would be reconstructible from neither the log nor
// the UI once the run record is GC'd.
//
// Deliberately logged at ERROR: a local run that could not land its work is an
// operator-actionable fault, not routine noise (a CANCELLED run never reaches
// here — awaitCompletion short-circuits it).
//
// NOTHING from the run's environment is logged: not the AIARCH_* rig, not the
// process env allowlist, not the sandbox settings — only claude's own output.
func logFailedRun(branch, diagnostic, tracePath string, stderr []byte) {
	logDir, err := persistFailedRunOutput(tracePath, stderr)
	switch {
	case err != nil && logDir == "":
		slog.Error("localexec: construction run failed; the durable output log could NOT be written",
			"branch", branch, "diagnostic", diagnostic, "tracePath", tracePath, "cause", err.Error())
	case err != nil:
		slog.Error("localexec: construction run failed; the durable output log is INCOMPLETE",
			"branch", branch, "diagnostic", diagnostic, "outputLog", logDir, "tracePath", tracePath, "cause", err.Error())
	default:
		slog.Error("localexec: construction run failed; full claude output kept for post-mortem",
			"branch", branch, "diagnostic", diagnostic, "outputLog", logDir, "tracePath", tracePath)
	}
}

// ---------------------------------------------------------------------------
// SECURITY POSTURE (founder ruling — sandboxed-by-default local execution).
// This is the load-bearing doc block for the executor spawn site (dispatch,
// above): what confines an autonomous, --dangerously-skip-permissions
// headless `claude` run on the developer's OWN machine, what does not, and
// why. The founder's explicit ruling for this fix: Tier 1 (process/env/git
// isolation) PLUS Tier 2 (claude's native OS sandbox) are the FIXED, non-
// negotiable default for every local dispatch; a heavier Tier 3
// (devcontainer/VM around the WHOLE claude process, not just its Bash tool)
// is EXPLICITLY DEFERRED as a future opt-in — not required, not built here.
//
// WHAT CONFINES a dispatch, and how:
//
//   - cwd (Tier 1, WEAKENED by the worktree rework — founder-accepted): every
//     dispatch adds a throwaway git WORKTREE of the shared repo in a temp dir
//     (dispatch's workDir) and runs claude there; the worktree is removed
//     afterward (awaitCompletion) — no persistent working tree accumulates
//     state across dispatches. Unlike the original fresh-clone design, the
//     worktree is NOT an isolated copy: its .git file points INTO the shared
//     repo's own .git, so the run's git operations act on the user's real
//     repository object store and refs directly. This is a deliberate,
//     FOUNDER-ACCEPTED isolation tradeoff — speed (no full clone per
//     dispatch) over clone isolation.
//   - env (Tier 1): claudeSubprocessEnv below is a CONSTRUCTED ALLOWLIST —
//     PATH, HOME, TERM, and the AIARCH_* rig vars, nothing else — replacing
//     the former full-parent-env passthrough. A stray secret exported into
//     the archistrator-server process's OWN environment can no longer reach
//     an autonomous, permission-bypassed agent process.
//   - --strict-mcp-config (Tier 1): only the ONE ephemeral aiarch-state MCP
//     server this dispatch writes (writeStateMCPConfig) is attached; ambient
//     user-level (~/.claude.json) or project-level (.mcp.json in whatever
//     repo happens to be checked out on this machine) MCP configuration is
//     ignored, so a construction run can never inherit extra tool surface
//     the operator configured for their OWN interactive sessions.
//   - Tier 2 OS sandbox (claudeCommand + writeClaudeSettings below): claude's
//     BUILT-IN native sandbox — macOS Seatbelt (nothing to install) or Linux/
//     WSL2 bubblewrap — is turned on via an ephemeral --settings file
//     (sandbox.enabled=true). It confines the Bash TOOL's subprocess tree at
//     the OS level: filesystem writes restricted to the working directory +
//     session temp dir (the sandbox's own default) PLUS, since the worktree
//     rework, two explicit sandbox.filesystem.allowWrite entries: the
//     worktree dir and the SHARED repo's .git dir — a worktree's git
//     operations write .git/worktrees metadata, shared objects, and the
//     activity branch ref there, all outside cwd. Widening the sandbox to
//     the user's real .git means a sandboxed Bash command can in principle
//     touch OTHER refs/objects of that repository too (git refuses hooks/
//     config writes for a worktree's shared .git under its native carve-out,
//     but our explicit allowWrite covers the whole dir) — this is the SAME
//     founder-accepted speed-over-clone-isolation tradeoff called out in the
//     cwd bullet above, stated here honestly rather than hidden. Network
//     remains DENIED BY DEFAULT except the allowlisted domains
//     (sandboxAllowedDomains: Anthropic's own API domain + the git remote's
//     host when repoURL is not file://; the worktree executor only ever
//     addresses a local repo, so in practice the list is the API domain).
//     sandbox.failIfUnavailable=true + allowUnsandboxedCommands=false close
//     the loop: if the OS sandbox cannot initialize, claude refuses to run
//     at all rather than silently degrading unsandboxed — see claudeCommand's
//     own THE INVARIANT doc comment for the full fail-closed argument.
//
// WHAT DOES NOT CONFINE (documented honestly, not swept under the rug):
//
//   - Claude's BUILT-IN file tools (Read/Edit/Write) are NOT covered by the
//     OS sandbox at all — per Anthropic's own sandboxing docs, OS-level
//     enforcement applies ONLY to the Bash tool and its subprocess tree;
//     Edit/Write go through Claude's permission system directly, which
//     --dangerously-skip-permissions bypasses entirely. cwd confinement
//     (Tier 1, above) is therefore the ONLY thing bounding where those
//     tools write in practice — there is no OS-level backstop for them the
//     way there is for Bash. This is Anthropic's documented sandbox SCOPE,
//     not a gap this package introduces.
//   - Toolchain build/module caches (Go's GOCACHE/GOPATH, npm's cache, ...)
//     sit OUTSIDE the sandbox's default filesystem-write allowlist (workDir
//     + session temp only). The job grants the agent a per-job GOCACHE and
//     GOLANGCI_LINT_CACHE beside the worktree; the Go module cache is the
//     operator's, read-only to the sandbox, which also has no module
//     network (the allowed domains are the API host and the git remote). A
//     module missing from that cache is expected, never fetched by the
//     agent: the gate runs the spec's module regenerations outside the
//     sandbox with the operator's module settings and commits their output
//     before the checks (runRegenerations). Any other toolchain that
//     insists on writing elsewhere may fail under the sandbox; widening
//     sandbox.filesystem.allowWrite is deliberately NOT guessed at here.
//   - claude's OWN model/API network traffic runs in the (unsandboxed)
//     PARENT process, never inside the Bash-tool sandbox boundary — the
//     network allowlist above governs ONLY what Bash-tool subprocesses can
//     reach, not claude's own calls to Anthropic's API.
//   - sandbox.credentials (masking/denying specific credential files or env
//     vars from the Bash tool) is NOT configured — the env allowlist above
//     already keeps this process from handing claude's Bash tool anything
//     beyond PATH/HOME/TERM/AIARCH_*, so there is no ambient credential in
//     the child's OWN env left to mask; a future caller that widens the env
//     allowlist should reconsider this.
//   - Tier 3 (devcontainer/VM) is NOT implemented — see the founder-ruling
//     paragraph above; tracked as a future opt-in, not a v1 requirement.
// ---------------------------------------------------------------------------

// localExecAllowUnsandboxedEnv is the ONLY escape hatch from THE INVARIANT
// (claudeCommand below): default unset/false — sandboxed-by-default is
// FAIL-CLOSED. Set ARCHISTRATOR_LOCAL_EXEC_ALLOW_UNSANDBOXED=true ONLY for a
// deployment/platform where the native OS sandbox genuinely cannot run at
// all (see the SECURITY POSTURE block above). This is an OPERATOR opt-out
// read fresh per dispatch, never a code-path default.
const localExecAllowUnsandboxedEnv = "ARCHISTRATOR_LOCAL_EXEC_ALLOW_UNSANDBOXED"

// allowUnsandboxedFromEnv reports whether the operator has explicitly set the
// escape hatch. Mirrors the plain os.Getenv-driven policy reads already
// established in this package (e.g. claudeSubprocessEnv's ANTHROPIC_API_KEY
// stripping precedent) rather than threading a new constructor parameter
// through NewLocalExecAgenticJobAccess for a rarely-used override.
func allowUnsandboxedFromEnv() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(localExecAllowUnsandboxedEnv)), "true")
}

// claudeCommand builds the headless claude invocation. This is the ONLY function in
// the package that constructs the flag list — there is no second, unguarded call site.
//
// THE ARGV IS FIXED but for the task spec's two values. Every value a dispatch varies
// reaches claude some other way, so nothing caller-derived can ever be parsed as a flag:
//
//   - the prompt rides STDIN (`-p` with no prompt argument reads it there);
//   - the model and the built-in tool allowlist ride --model and --tools, exactly as
//     the seated templates' claude_args pass them. Both come from the task spec the job
//     resolved itself (resolveTaskSpec), never from the dispatch, and each is held to a
//     plain shape first — the model starts with a letter or digit, the tool names use
//     no comma or space — so neither can be read as a flag or split. They are omitted
//     together for an answer job, which has no spec (ruling R30);
//   - the two config files sit at FIXED NAMES beside the worktree (claudeMCPConfigFile,
//     claudeSettingsFile, both in dispatch's parentDir): claude resolves a relative
//     --settings / --mcp-config path against its cwd (the worktree), so "../<name>"
//     addresses them. Beside, not inside: an agent running `git add -A` in the
//     worktree can never stage them, and the sandbox's write allowlist (the worktree
//     and the shared git dir) does not cover the parent;
//   - the sandbox, and an answer job's built-in tool deny list, are CONTENT of the
//     settings file (writeClaudeSettings): permissions.deny removes a tool from the
//     model's context exactly as --disallowedTools does.
//
// The binary is the one NewLocalExecAgenticJobAccess resolved on PATH at construction.
//
// THE INVARIANT (founder security-posture ruling, sandboxed-by-default — see the
// SECURITY POSTURE doc block above): --dangerously-skip-permissions is passed ONLY
// together with the --settings file, and that file carries an ACTIVE Tier-2 sandbox
// (sandbox.enabled=true + failIfUnavailable=true + allowUnsandboxedCommands=false —
// see writeClaudeSettings) unless the operator set the escape hatch. If claude's own
// sandbox init then fails (missing bubblewrap, unsupported platform, a corrupted
// settings file, ...), failIfUnavailable makes CLAUDE ITSELF refuse to run unsandboxed
// — the process exits non-zero and the failure flows through the SAME
// classifyLocalExecFailure path every other claude failure already takes, surfacing as
// PhaseFailed with an actionable diagnostic (the stderr tail). THERE IS NO SILENT
// UNSANDBOXED FALLBACK. The ONLY way to run without the sandbox is the operator-set
// ARCHISTRATOR_LOCAL_EXEC_ALLOW_UNSANDBOXED=true escape hatch
// (localExecAllowUnsandboxedEnv), which omits the file's sandbox block — for a platform
// where the mechanism cannot run at all. Even with the escape hatch active,
// --dangerously-skip-permissions is STILL required (headless construction has no human
// present to approve tool calls), so the escape hatch trades OS-level containment for
// NONE, not for a lesser tier — use it only when genuinely necessary, and never add a
// code path that passes --dangerously-skip-permissions outside this function.
//
// PROMPT-SURFACE ISOLATION (Tier 1, prompt side). --strict-mcp-config already keeps
// ambient MCP servers out. It does NOT isolate the rest of the prompt surface: skills,
// slash commands, subagents and plugins still load from the operator's ~/.claude
// because claudeSubprocessEnv forwards HOME (required for subscription auth). Measured
// on a real dispatch, that leaked the operator's personal plugin surface into every
// construction agent — superpowers, dataviz, xcodebuildmcp and 15 unrelated agents —
// which is both context the step cannot use and a REPRODUCIBILITY defect: a benchmark
// run's cost depended on which plugins the operator happened to have installed.
// --setting-sources project loads ONLY the seated worktree's own .claude tree and drops
// the user source (the --settings file is a flag source and still loads). It is
// preferred over --bare, which would also drop OAuth/keychain auth and force an
// ANTHROPIC_API_KEY — incompatible with the user's-own-subscription model construction
// runs on.
//
// --exclude-dynamic-system-prompt-sections moves the per-machine sections (cwd, env
// info, memory paths, git status) out of the system prompt and into the first user
// message, so the cached prefix is identical across episodes instead of being
// invalidated by machine-specific text. Pure cache-hit win; no behavior change.
//
// SP1 CAPTURE SEAM: --output-format stream-json asks for the EVENT STREAM, not the
// single-object result. stream-json emits one JSON object per line for the whole
// episode (system init, every assistant turn, every tool_use/tool_result, the terminal
// `result`), which is what the per-episode trace file captures. --verbose is REQUIRED
// alongside stream-json in headless (-p) mode — claude refuses the combination without
// it. The terminal `result` line carries the SAME subtype/is_error/result fields the old
// single-object format did and is the LAST line, so every stdout consumer
// (claudeOutputDetail → envelopeDetail's end-of-text scan) works against the bounded
// tail.
//
// model and builtin are the task spec's model id and built-in tool allowlist. An empty
// model means an answer job with no spec: neither flag is passed and the CLI resolves
// its own default model, as every dispatch did before the task spec. A spec always
// names a model, so its allowlist is passed even when empty (`--tools ""`: no
// built-ins at all).
//
// specPath is the task spec the dispatch resolved (empty for an answer job, which has none): the
// PreToolUse edit guard the seated settings name reads the edit scope from AIARCH_SPEC_PATH, which
// is set here, absolute, in the returned command's environment (the caller appends the rest).
func claudeCommand(ctx context.Context, l launcher, claudeBin, model string, builtin []string, specPath string) *exec.Cmd {
	args := []string{
		"--dangerously-skip-permissions",
		"--settings", "../" + claudeSettingsFile,
		"--setting-sources", "project",
		"--exclude-dynamic-system-prompt-sections",
		"--mcp-config", "../" + claudeMCPConfigFile,
		"--strict-mcp-config", // Tier 1: ignore ambient user/project MCP config; attach ONLY the rig's server.
		"--output-format", "stream-json",
		"--verbose",
	}
	if model != "" {
		args = append(args, "--model", model, "--tools", strings.Join(builtin, ","))
	}
	// claudeBin is the CLI resolved on PATH at construction; the only non-constant args are --model and
	// --tools, from the resolved task spec held to plain shapes (localGate.readSpec). No shell.
	cmd := l.command(ctx, claudeBin, append(args, "-p")...)
	if specPath != "" {
		cmd.Env = []string{specPathEnv + "=" + specPath}
	}
	return cmd
}

// specPathEnv names the spec file for the edit guard (aiarch-state-mcp guard-edit).
const specPathEnv = "AIARCH_SPEC_PATH"

// The fixed names of the two files dispatch writes beside the worktree (in its
// parentDir) for claudeCommand to read.
const (
	claudeSettingsFile  = "aiarch-settings.json"
	claudeMCPConfigFile = "aiarch-mcp.json"
)

// answerJobDeniedTools returns the built-in tools to switch off for an ANSWER job,
// the one job with no task spec and so no --tools allowlist (ruling R30). The
// candidate list and the per-step resolution both live in methodassets, beside the
// manifest, so this rail and the GitHub Actions rail's answer step (which asks
// `aiarch-state-mcp step-tools`) can never disagree about what the step may hold.
func answerJobDeniedTools(command string) []string {
	if command == "" {
		return nil
	}
	return methodassets.DisallowedBuiltinTools(command)
}

// claudeSettingsJSON / sandboxConfigJSON / sandboxNetworkJSON mirror the
// minimal shape `claude --settings <file>` expects for Tier-2 native OS
// sandboxing plus the per-step tool scoping. Discovered from the installed
// claude CLI (`claude --help` documents --settings <file-or-json>; the
// settings.json `sandbox` key shape was confirmed against Anthropic's current
// sandboxing docs and empirically verified with a live `claude --settings ...
// --dangerously-skip-permissions --strict-mcp-config -p ...` invocation against
// this exact JSON shape):
//
//   - sandbox.enabled            turns the OS sandbox on for this run.
//   - sandbox.failIfUnavailable  makes claude refuse to START rather than
//     silently degrading to unsandboxed when the mechanism cannot init
//     (missing bubblewrap, unsupported platform, ...) — THIS is what makes
//     THE INVARIANT (claudeCommand above) hold even on a platform that lacks
//     the sandbox: claude itself fails fast, so this package never has to
//     independently detect "sandbox unavailable" by parsing stderr text.
//   - sandbox.allowUnsandboxedCommands=false disables claude's OWN internal
//     dangerouslyDisableSandbox per-command retry escape hatch (its model
//     would otherwise be allowed to retry a sandbox-denied Bash command
//     WITHOUT the sandbox) — belt-and-braces against the outer
//     --dangerously-skip-permissions bypass, which would otherwise
//     auto-approve that retry with no prompt at all.
//   - sandbox.network.allowedDomains is the ONLY network the sandboxed Bash
//     tool's subprocesses can reach; see sandboxAllowedDomains below.
//   - permissions.deny lists the built-in tools an answer job may not hold
//     (answerJobDeniedTools); a bare tool name removes the tool entirely. A gated
//     run carries none: its spec's --tools allowlist is the whole built-in surface.
type claudeSettingsJSON struct {
	Sandbox     *sandboxConfigJSON   `json:"sandbox,omitempty"`
	Permissions *settingsPermissions `json:"permissions,omitempty"`
	// Hooks is the seated project settings' hooks block, carried verbatim (seatedHooks).
	Hooks json.RawMessage `json:"hooks,omitempty"`
}

type settingsPermissions struct {
	Deny []string `json:"deny,omitempty"`
}

type sandboxConfigJSON struct {
	Enabled                  bool                   `json:"enabled"`
	FailIfUnavailable        bool                   `json:"failIfUnavailable"`
	AllowUnsandboxedCommands bool                   `json:"allowUnsandboxedCommands"`
	Network                  *sandboxNetworkJSON    `json:"network,omitempty"`
	Filesystem               *sandboxFilesystemJSON `json:"filesystem,omitempty"`
}

type sandboxNetworkJSON struct {
	AllowedDomains []string `json:"allowedDomains,omitempty"`
}

// sandboxFilesystemJSON mirrors the documented sandbox.filesystem settings key
// (Claude Code sandboxing docs, "Configure sandboxing"): allowWrite entries are
// path prefixes (absolute here) the sandboxed Bash tool may write beneath, ON
// TOP of the sandbox's own defaults (cwd + session temp). Worktree mode uses it
// for the worktree dir + the shared repo's git dir — see writeClaudeSettings's
// caller (dispatch) and the SECURITY POSTURE doc block for the tradeoff.
type sandboxFilesystemJSON struct {
	AllowWrite []string `json:"allowWrite,omitempty"`
}

// claudeSettings is what one dispatch puts in its --settings file.
type claudeSettings struct {
	// sandboxed is false ONLY under the operator's escape hatch
	// (allowUnsandboxedFromEnv); the file then carries no sandbox block.
	sandboxed bool
	// allowedDomains is the Bash tool's network allowlist (sandboxAllowedDomains);
	// an empty list means Bash subprocess commands get NO outbound network at all,
	// which is exactly correct for the common local-mode case (repoURL is file://,
	// so there is no remote to reach and no allowlist entry beyond the fixed API
	// domain).
	allowedDomains []string
	// allowWritePaths is the worktree-mode filesystem widening (the worktree dir +
	// the shared repo's git dir — see dispatch); empty omits the filesystem block
	// entirely, keeping the sandbox's own default write scope.
	allowWritePaths []string
	// disallowedTools is an answer job's denied built-in tools (answerJobDeniedTools);
	// empty for a gated run, whose --tools allowlist scopes the built-ins.
	disallowedTools []string
	// hooks is the "hooks" value of the seated worktree's .claude/settings.json (seatedHooks), so
	// the PreToolUse edit guard rides in this file too and cannot be shadowed by it.
	hooks json.RawMessage
}

// withGuardOnPath is env with the guard's bin dir leading PATH, or env unchanged when that dir
// cannot be made (the hook is then a silent no-op and the gate stays the boundary).
func (a *localExecAccess) withGuardOnPath(env []string, parentDir string) []string {
	binDir, err := a.guardBinDir(parentDir)
	if err != nil {
		return env
	}
	return append(env, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// guardBinDir is a directory beside the worktree holding one entry, aiarch-state-mcp, a link to
// the job's state tool: the only directory added to the agent's PATH, so nothing else the tool's
// own directory holds is exposed.
func (a *localExecAccess) guardBinDir(parentDir string) (string, error) {
	bin, err := filepath.Abs(a.stateMCPBin)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(parentDir, "aiarch-bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	link := filepath.Join(dir, "aiarch-state-mcp")
	_ = os.Remove(link)
	return dir, os.Symlink(bin, link)
}

// seatedHooks is the "hooks" value of the seated worktree's .claude/settings.json, or nil when it
// has none. The platform seats the PreToolUse edit guard there; the --settings file this rail
// writes carries the same block so the guard holds whether or not Claude Code merges hook arrays
// across settings sources (identical hook commands are deduplicated when it does).
func seatedHooks(workDir string) json.RawMessage {
	raw, err := readFileInDir(filepath.Join(workDir, ".claude"), "settings.json")
	if err != nil {
		return nil
	}
	var doc struct {
		Hooks json.RawMessage `json:"hooks"`
	}
	if json.Unmarshal(raw, &doc) != nil || string(doc.Hooks) == "null" {
		return nil
	}
	return doc.Hooks
}

// writeClaudeSettings writes the ephemeral --settings file into dir (dispatch's
// parentDir, OUTSIDE the worktree — and the sandbox itself denies writes to
// settings.json paths as a matter of course) at the fixed name claudeCommand reads.
// When s.sandboxed it turns on Tier-2 sandboxing for this run — always enabled=true,
// failIfUnavailable=true, allowUnsandboxedCommands=false (see the type's own doc
// comment for why each matters).
func writeClaudeSettings(dir string, s claudeSettings) error {
	var cfg claudeSettingsJSON
	if s.sandboxed {
		cfg.Sandbox = &sandboxConfigJSON{
			Enabled:                  true,
			FailIfUnavailable:        true,
			AllowUnsandboxedCommands: false,
		}
		if len(s.allowedDomains) > 0 {
			cfg.Sandbox.Network = &sandboxNetworkJSON{AllowedDomains: s.allowedDomains}
		}
		if len(s.allowWritePaths) > 0 {
			cfg.Sandbox.Filesystem = &sandboxFilesystemJSON{AllowWrite: s.allowWritePaths}
		}
	}
	cfg.Hooks = s.hooks
	if len(s.disallowedTools) > 0 {
		cfg.Permissions = &settingsPermissions{Deny: s.disallowedTools}
	}
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "localexec: marshal claude settings")
	}
	if err := writeBesideWorktree(dir, claudeSettingsFile, body); err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "localexec: write claude settings file")
	}
	return nil
}

// writeBesideWorktree writes one of claude's config files at its fixed name in
// dispatch's parentDir, through an os.Root on that directory so the write cannot
// leave it.
func writeBesideWorktree(dir, name string, body []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.WriteFile(name, body, 0o600)
}

// anthropicAPIDomains is the Tier-2 sandbox's fixed network-allowlist entry
// for Anthropic's own API surface — included per the founder's "network
// limited to the API + git remote" ruling, defense-in-depth against a future
// claude version routing more of its own traffic through the (currently
// Bash-tool-only) sandbox boundary. As documented today (claude 2.1.x),
// claude's own model/API calls run in the unsandboxed parent process, so
// this entry is a no-op for the CLI's CURRENT actual behavior — it costs
// nothing to declare and is exactly correct if that scope ever widens.
var anthropicAPIDomains = []string{"api.anthropic.com"}

// sandboxAllowedDomains derives the Tier-2 sandbox's network allowlist:
// anthropicAPIDomains, PLUS the git remote's host, ONLY when repoURL is a
// real network URL (not file://, which local mode always passes — see the
// package doc comment's "WHY EVERY DISPATCH CLONES FRESH" note). A
// malformed/unparsable repoURL yields just the fixed API domain rather than
// failing the dispatch — the sandbox's own deny-by-default network policy
// stays SAFE either way; an unparsable host just means git-over-network
// inside the Bash tool cannot reach anything, no worse than the local-mode
// file:// norm.
func sandboxAllowedDomains(repoURL string) []string {
	domains := append([]string{}, anthropicAPIDomains...)
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme == "" || u.Scheme == "file" || u.Hostname() == "" {
		return domains
	}
	return append(domains, u.Hostname())
}

// claudeDisableAutoMemory turns Claude Code's auto-memory off for every agent run
// (see claudeSubprocessEnv).
const claudeDisableAutoMemory = "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1"

// claudeSubprocessEnv builds the CHILD claude process's environment as a
// CONSTRUCTED ALLOWLIST (Tier 1, see the SECURITY POSTURE doc block above) —
// replacing the former full-parent-env passthrough (which forwarded every
// secret/token exported into the archistrator-server process's OWN
// environment straight into an autonomous, permission-bypassed agent).
// EXACTLY these entries cross from the parent, each individually justified:
//
//   - PATH — required to resolve git/go/npm/... binaries this dispatch's own
//     `git` calls need, and that the sandboxed Bash tool's commands invoke
//     by name.
//   - HOME — required by git (global config lookup, credential helpers) and
//     most toolchains' cache/config directory resolution; without it even
//     basic subprocess tooling misbehaves.
//   - TERM — some CLI tooling (color detection, progress bars) misbehaves
//     under an unset TERM; carried through unchanged so subprocess output
//     stays sane for diagnostics.
//   - USER (and LOGNAME for parity) — the OS username. REQUIRED by claude's
//     headless SUBSCRIPTION-auth path: with no ANTHROPIC_API_KEY and no
//     ~/.claude/.credentials.json on the box, the operator's `claude` login
//     lives only in the OS login keychain, and that credential lookup is
//     USER-scoped — without USER the child claude reports "Not logged in ·
//     Please run /login" and EVERY local draft fails pre-work (empirically
//     bisected: stripped env → "Not logged in"; stripped+USER → authenticates).
//     The OS username is NOT a secret (same low-sensitivity class as HOME), so
//     forwarding it does not weaken the "no secrets to the autonomous agent"
//     posture the allowlist exists for. LOGNAME is the same value under a second
//     conventional name (some tools read it instead of USER); neither carries a
//     credential. This is the ONE var that separates a working local login from
//     a dead one.
//   - CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 — a FIXED value, not forwarded. HOME
//     crosses (above), so with Claude Code's auto-memory on, an autonomous
//     agent writes notes into the operator's own ~/.claude/projects/<path>/memory
//     and a later episode in the same worktree path reads them back: context
//     no episode recorded, which breaks per-episode determinism. It comes
//     before the rig so nothing the host exports can switch it back on.
//   - the AIARCH_* rig vars (rig, passed in from dispatch) — the SAME fixed
//     ambient-context envelope also carried on the attached aiarch-state MCP
//     server's OWN env (writeStateMCPConfig), so anything that inspects this
//     TOP-LEVEL process's env (rather than only the MCP server subprocess's)
//     sees identical values.
//
// The model is not in the env at all: it rides claudeCommand's --model, from the task
// spec, and nothing in the parent's env can override it.
//
// Nothing else crosses from the parent: no ANTHROPIC_API_KEY (this local
// executor rides the operator's own `claude` OAuth session, never a
// forwarded key — same rationale as
// framework-go-infrastructure-llm/claudecli.go's claudeCLIEnv), no
// GITHUB_TOKEN, no cloud credentials, no arbitrary operator-exported
// secret. A stray secret exported into archistrator-server's own
// environment can no longer leak into an autonomous,
// --dangerously-skip-permissions agent process.
func claudeSubprocessEnv(rig map[string]string) []string {
	out := make([]string, 0, 6+len(rig))
	if v := os.Getenv("PATH"); v != "" {
		out = append(out, "PATH="+v)
	}
	if v := os.Getenv("HOME"); v != "" {
		out = append(out, "HOME="+v)
	}
	if v := os.Getenv("TERM"); v != "" {
		out = append(out, "TERM="+v)
	}
	// The OS username — required by claude's headless subscription-auth keychain
	// lookup (USER-scoped); LOGNAME forwards the same value for tools that read it
	// instead. Neither is a secret. See the doc comment's per-var justification.
	if v := os.Getenv("USER"); v != "" {
		out = append(out, "USER="+v)
	}
	if v := os.Getenv("LOGNAME"); v != "" {
		out = append(out, "LOGNAME="+v)
	}
	out = append(out, claudeDisableAutoMemory)
	for k, v := range rig {
		out = append(out, k+"="+v)
	}
	return out
}

// ---------------------------------------------------------------------------
// git plumbing (`git` subprocesses with FIXED argv + go-git; production-hardened:
// errors are returned, never t.Fatalf'd).
//
// EVERY `git` argv IS FIXED AT ITS CALL SITE. Each caller-derived value — a branch
// name, the repo URL, a worktree path, a message naming a branch, a blob id —
// reaches git some other way: through go-git (refs, remotes, the worktree's HEAD,
// the index), through a fixed ref or path the value was pinned at, through stdin, or
// through the GIT_DIR environment variable. None is ever an argument git could parse
// as an option.
// ---------------------------------------------------------------------------

// localMainBranch is the flat git-forward base every activity branch forks from —
// the SAME "main" convention constructactivity.go's mainBranch constant fixes.
const localMainBranch = "main"

// localStateDocPath is the repo-relative path of the project-state document the
// projectstate GitStore owns (its statePathPrefix + projectFile). It is spelled out
// HERE rather than imported because an RA may not reach sideways to another RA
// (NoSideways) — the same reason the git plumbing here is duplicated from gitlocal's.
// It is needed because this path is the ONE file in the repo both refs of an
// activity necessarily rewrite, and its envelope is not mergeable text
// (resolveStateDocEnvelopeConflict below says why).
const localStateDocPath = ".aiarch/state/project.json"

// localWorktreeName is the fixed name of a dispatch's worktree inside its throwaway
// parent dir. `git worktree add` runs with the parent as its cwd and the shared repo
// named by GIT_DIR, so this relative name is the whole path argument.
const localWorktreeName = "wt"

// addWorktree adds a git worktree for `branch` at parentDir/localWorktreeName,
// operating directly on the shared repo at repoPath. If the branch already EXISTS (a
// prior construct phase's activity branch, or a mid-session design branch a prior
// draft/critique/answer job opened) the worktree re-attaches to its tip. If it does NOT
// exist, the branch is created fresh off main. BOTH arms rely on this identical behavior.
//
// CREATE-OFF-MAIN IS THE LOCAL STAND-IN FOR THE CLOUD BRANCH-STAGING RAIL (the
// cloud-vs-local asymmetry). On the cloud rail a design session branch is created
// SERVER-SIDE before dispatch (systemdesign beginSession → sourceControlAccess.OpenBranch;
// the Action's refresh-from-main step then rebases it on origin/main); the construct rail
// likewise opens activity/<id> upstream. On the LOCAL profile BOTH those rails are DORMANT
// (sourceControlAccess is nil — "disabled session, no branch/PR ops"), so nothing stages
// the branch and the executor — the only git-owning party locally — creates it off main on
// first use. A fresh branch off main == the cloud's refreshed-from-main state, so the
// drafting/constructing agent sees the same committed base either way.
//
// The cloud refresh ALSO merges origin/main into an EXISTING session branch on every job
// (stale-base heal / the F82 self-heal). Locally that is NOT done here: local mode grew
// concurrent writers (sibling activities in parallel), so the delivery walk now submits the
// refresh job (DispatchJobRefresh, FIX-038) before it hashes each task's spec. Doing it here,
// after the hash, would make the job refuse its own dispatch as "task spec drifted".
//
// HOW, with no branch name or path on git's argv: the branch is resolved (and, when
// missing, created at main's tip) through go-git; a branch some worktree already has
// checked out is refused, as `git worktree add <path> <branch>` refuses it; the worktree
// is added DETACHED and unpopulated (`--detach --no-checkout`, cwd = parentDir, the shared
// repo named by GIT_DIR); go-git points the new worktree's own HEAD at the branch; and
// `git reset --hard` populates the index and working tree from that tip.
//
// Returns the branch's tip SHA at attach time (the "before" anchor PhaseSucceeded's
// ref-advanced check compares against) and the shared repo's absolute git dir (the
// sandbox filesystem-scope entry — worktree commits write there).
func addWorktree(repoPath, branch, parentDir string) (beforeSHA, gitDir string, err error) {
	ref := plumbing.NewBranchReferenceName(branch)
	if verr := ref.Validate(); verr != nil {
		return "", "", fmt.Errorf("activity branch %q is not a valid branch name: %w", branch, verr)
	}
	repo, err := openSharedRepo(repoPath)
	if err != nil {
		return "", "", err
	}
	tip, err := branchTipOrCreateOffMain(repo, ref)
	if err != nil {
		return "", "", err
	}
	if err := refuseBranchCheckedOut(repoPath, ref); err != nil {
		return "", "", err
	}
	gitDir, err = absoluteGitDir(repoPath)
	if err != nil {
		return "", "", err
	}
	// Both git calls that touch the new worktree run isolated (ruling R44): the shared
	// git dir is in the agent's sandbox write allowlist, so a hook, fsmonitor command or
	// filter driver a PRIOR run planted in its config must not run here, and never with
	// this process's full environment.
	add := gateGit("worktree", "add", "--quiet", "--detach", "--no-checkout", localWorktreeName)
	add.Env = append(add.Env, "GIT_DIR="+gitDir)
	if _, err := gitExec(parentDir, add); err != nil {
		return "", "", err
	}
	workDir := filepath.Join(parentDir, localWorktreeName)
	if err := pointWorktreeHead(workDir, ref); err != nil {
		return "", "", err
	}
	reset, err := checkoutGit(workDir, "reset", "--quiet", "--hard")
	if err != nil {
		return "", "", err
	}
	if _, err := gitExec(workDir, reset); err != nil {
		return "", "", err
	}
	return tip.String(), gitDir, nil
}

// openSharedRepo opens the shared repo through go-git. EnableDotGitCommonDir lets
// the same call open a linked worktree (its .git file + commondir) as well as a
// main checkout.
func openSharedRepo(path string) (*git.Repository, error) {
	repo, err := git.PlainOpenWithOptions(path, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return nil, fmt.Errorf("open git repo %s: %w", path, err)
	}
	return repo, nil
}

// branchTipOrCreateOffMain resolves ref in repo; when it does not exist it is created
// at main's tip (what `git worktree add -b <branch> <path> main` did).
func branchTipOrCreateOffMain(repo *git.Repository, ref plumbing.ReferenceName) (plumbing.Hash, error) {
	got, err := repo.Reference(ref, true)
	if err == nil {
		return got.Hash(), nil
	}
	if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, fmt.Errorf("resolve %s: %w", ref, err)
	}
	main, err := repo.Reference(plumbing.NewBranchReferenceName(localMainBranch), true)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("create %s off %s: %w", ref.Short(), localMainBranch, err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(ref, main.Hash())); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("create %s off %s: %w", ref.Short(), localMainBranch, err)
	}
	return main.Hash(), nil
}

// refuseBranchCheckedOut fails when any worktree of the shared repo (its main
// checkout included) has ref checked out — two worktrees on one branch would each
// see the other's commits move their HEAD. It reads `git worktree list --porcelain`,
// whose `branch <ref>` lines name exactly that.
func refuseBranchCheckedOut(repoPath string, ref plumbing.ReferenceName) error {
	out, err := gitExec(repoPath, exec.Command("git", "worktree", "list", "--porcelain"))
	if err != nil {
		return err
	}
	want := "branch " + ref.String()
	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) == want {
			return fmt.Errorf("%s is already checked out in another worktree of %s", ref.Short(), repoPath)
		}
	}
	return nil
}

// pointWorktreeHead makes the linked worktree at workDir check out ref: its own HEAD
// (the worktree's private .git/worktrees/<id>/HEAD, which go-git writes there rather
// than to the shared repo's HEAD) becomes a symbolic ref to the branch.
func pointWorktreeHead(workDir string, ref plumbing.ReferenceName) error {
	wt, err := openSharedRepo(workDir)
	if err != nil {
		return err
	}
	if err := wt.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, ref)); err != nil {
		return fmt.Errorf("check out %s in the worktree: %w", ref.Short(), err)
	}
	return nil
}

// absoluteGitDir reports the repo's absolute git dir (`git rev-parse
// --absolute-git-dir` run in it).
func absoluteGitDir(repoPath string) (string, error) {
	out, err := gitExec(repoPath, exec.Command("git", "rev-parse", "--absolute-git-dir"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// revParseBranch resolves the branch's current tip SHA in the shared repo.
func revParseBranch(repoPath, branch string) (string, error) {
	repo, err := openSharedRepo(repoPath)
	if err != nil {
		return "", err
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", branch, err)
	}
	return ref.Hash().String(), nil
}

// ---------------------------------------------------------------------------
// WORKSPACE REPOS. A project is one repo, but its model may declare sibling repos
// (project.json workspaceRepos) that a service contract's ownedPaths name
// ("@<id>/<dir>"). A task whose edit scope names such a repo gets a SECOND worktree of it
// on the same activity branch, beside the primary one: the agent edits and commits there,
// the sandbox may write it and its git dir, the edit-scope gate judges its diff as
// "@<id>/<path>", the checks run in it, and the merge lands its branch with the primary's.
// The repo is chosen by id, never by a path in the edit scope (the grammar stays free of
// "..").
// ---------------------------------------------------------------------------

// workspaceRootsKey is the rig key carrying the workspace worktrees to the state tool and the
// agent: a JSON object, repo id -> worktree dir (aiarch-state-mcp's workspaceRootsEnv).
const workspaceRootsKey = "AIARCH_WORKSPACE_ROOTS"

// editScopeRangeKey is the rig key carrying the edit-scope gate's SHAs to the agent's state tool: a
// JSON object {"base","main","workspaces":[{"id","dir","base","main"}]}, exactly runGates'
// --base/--main/--workspace values minus the head. aiarch-state-mcp's run_checks runs the
// edit-scope gate in-session with it, so green in session means green at the job. A guardrail for
// the agent's own session: the job's gate never reads it (freshGate drops it), and judges in a fresh
// worktree of its own. Set on gated runs only.
const editScopeRangeKey = "AIARCH_EDIT_SCOPE_RANGE"

// editScopeRange is editScopeRangeKey's value.
type editScopeRange struct {
	Base       string                    `json:"base"`
	Main       string                    `json:"main"`
	Workspaces []editScopeRangeWorkspace `json:"workspaces,omitempty"`
}

type editScopeRangeWorkspace struct {
	ID   string `json:"id"`
	Dir  string `json:"dir"`
	Base string `json:"base"`
	Main string `json:"main"`
}

// stampEditScopeRange puts the gate's edit-scope range on the rig, once the gate's base (after the
// generated-output commit), main and the workspaces' tips are final.
func stampEditScopeRange(g *localGate, rig map[string]string) error {
	r := editScopeRange{Base: g.baseSHA, Main: g.mainSHA}
	for _, w := range g.workspaces {
		r.Workspaces = append(r.Workspaces, editScopeRangeWorkspace{ID: w.id, Dir: w.workDir, Base: w.beforeSHA, Main: w.mainSHA})
	}
	enc, err := json.Marshal(r)
	if err != nil {
		return err
	}
	rig[editScopeRangeKey] = string(enc)
	return nil
}

// workspaceWorktree is one workspace repo's worktree of a dispatch: the repo it came from, the
// worktree and git dir the sandbox opens, and the tips captured before the agent ran (R26).
type workspaceWorktree struct {
	id, repoPath, workDir, gitDir string
	beforeSHA, mainSHA            string
	// judgeOnly marks a repo the spec does not name that holds the activity branch anyway: its
	// worktree exists so the gates judge the branch there, and the agent is given neither it nor
	// its git dir.
	judgeOnly bool
}

// workspaceRepoIDPattern is a workspace repo id: a plain name (projectstate holds the same
// pattern; this RA imports no other component, so it reads and checks the declaration itself).
var workspaceRepoIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// declaredWorkspaceRepos is the project's declared workspace repos as absolute checkout paths (id
// -> path). THE DECLARATION IS READ FROM THE PROJECT'S MAIN, committed, and never from an
// activity branch or a worktree: the path it names is opened to the agent's sandbox for writing,
// and the state document is always inside the agent's edit scope, so a declaration read off the
// agent's own checkout would let one attempt grant the next write access to any repo it names.
// Each entry is held to the shape projectstate's decode holds (a plain id, relPath exactly
// "../<name>") and its resolved target must not be the project's own repo, nor another entry's.
// A project with no main, no state document or no declaration has no workspace repo (empty map);
// any other failure is an error, never "none".
func declaredWorkspaceRepos(repoPath string) (map[string]string, error) {
	declared, err := mainWorkspaceDeclaration(repoPath)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return nil, err
	}
	own, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("resolve the project's repo %s: %w", repoPath, err)
	}
	out := make(map[string]string, len(declared))
	owner := map[string]string{} // resolved checkout -> the id that declared it
	for _, r := range declared {
		if why := workspaceRepoShapeProblem(r.ID, r.RelPath); why != "" {
			return nil, errors.New(why)
		}
		if _, dup := out[r.ID]; dup {
			return nil, fmt.Errorf("workspace repo %q is declared twice", r.ID)
		}
		target := filepath.Join(abs, filepath.FromSlash(r.RelPath))
		resolvedTarget := target
		if r, err := filepath.EvalSymlinks(target); err == nil {
			resolvedTarget = r
		}
		switch other, dup := owner[resolvedTarget]; {
		case resolvedTarget == own || target == abs:
			return nil, fmt.Errorf("workspace repo %q resolves to the project's own repo", r.ID)
		case dup:
			return nil, fmt.Errorf("workspace repos %q and %q are the same repo", other, r.ID)
		}
		owner[resolvedTarget], out[r.ID] = r.ID, target
	}
	return out, nil
}

// declaredWorkspaceRepo is one workspaceRepos entry of the state document, as written.
type declaredWorkspaceRepo struct {
	ID      string `json:"id"`
	RelPath string `json:"relPath"`
}

// mainState is the part of the state document committed on the project's main that the workspace
// boundary is drawn from: the repos it declares and the directories its contracts own in them.
type mainState struct {
	WorkspaceRepos   []declaredWorkspaceRepo `json:"workspaceRepos"`
	ServiceContracts map[string]struct {
		OwnedPaths []string `json:"ownedPaths"`
	} `json:"serviceContracts"`
}

// mainWorkspaceDeclaration is the workspaceRepos the state document committed on the project's
// main holds. No main or no state document is no declaration.
func mainWorkspaceDeclaration(repoPath string) ([]declaredWorkspaceRepo, error) {
	doc, err := readMainState(repoPath)
	return doc.WorkspaceRepos, err
}

// mainWorkspaceGrants is the workspace directories main's committed contracts own, each spelled
// "@<repo>/<dir>" (cleaned). THIS IS THE WRITE GRANT: a task's spec is resolved over the activity
// branch, whose state document the agent may edit, so a spec that names a workspace directory is
// admitted only if main already grants it. An agent can therefore never widen its own sandbox or
// landing area by editing its contract on its branch; a grant is a change that reached main.
func mainWorkspaceGrants(repoPath string) (map[string]bool, error) {
	doc, err := readMainState(repoPath)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, sc := range doc.ServiceContracts {
		for _, e := range sc.OwnedPaths {
			if rest, ok := strings.CutPrefix(e, "@"); ok {
				id, dir, _ := strings.Cut(rest, "/")
				out["@"+id+"/"+strings.Trim(path.Clean(dir), "/")] = true
			}
		}
	}
	return out, nil
}

// readMainState reads the state document committed on the project's main. No main or no state
// document is the zero value; any other failure is an error, never "none".
func readMainState(repoPath string) (mainState, error) {
	var doc mainState
	fail := func(err error) (mainState, error) {
		return mainState{}, fmt.Errorf("read the state committed on %s: %w", localMainBranch, err)
	}
	repo, err := openSharedRepo(repoPath)
	if err != nil {
		return mainState{}, err
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(localMainBranch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return doc, nil
	}
	if err != nil {
		return fail(err)
	}
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return fail(err)
	}
	file, err := commit.File(localStateDocPath)
	if errors.Is(err, object.ErrFileNotFound) {
		return doc, nil
	}
	if err != nil {
		return fail(err)
	}
	raw, err := file.Contents()
	if err != nil {
		return fail(err)
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return fail(err)
	}
	return doc, nil
}

// workspaceRepoShapeProblem is why a declared workspace repo is not admitted, or "": its id is a
// plain name and its relPath exactly "../<name>", a clean sibling of the project's repo.
func workspaceRepoShapeProblem(id, relPath string) string {
	if !workspaceRepoIDPattern.MatchString(id) {
		return fmt.Sprintf("workspace repo id %q is not a plain name", id)
	}
	name, ok := strings.CutPrefix(relPath, "../")
	if !ok || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) ||
		strings.ContainsFunc(name, unicode.IsControl) || path.Clean(relPath) != relPath {
		return fmt.Sprintf("workspace repo %q has relPath %q, which is not a sibling of the project's repo (exactly \"../<name>\")", id, relPath)
	}
	return ""
}

// specWorkspaceGlobs is the sorted, unique "@<id>/..." globs of a resolved task spec's editScope and
// activityEditScope: every workspace directory the spec asks to open.
func specWorkspaceGlobs(specPath string) ([]string, error) {
	raw, err := readFileInDir(filepath.Dir(specPath), filepath.Base(specPath))
	if err != nil {
		return nil, err
	}
	type scope struct {
		Components []struct {
			Paths []string `json:"paths"`
		} `json:"components"`
		Extra []string `json:"extra"`
	}
	var spec struct {
		EditScope         scope `json:"editScope"`
		ActivityEditScope scope `json:"activityEditScope"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("read the task spec's scopes: %w", err)
	}
	seen := map[string]bool{}
	for _, sc := range []scope{spec.EditScope, spec.ActivityEditScope} {
		globs := slices.Clone(sc.Extra)
		for _, c := range sc.Components {
			globs = append(globs, c.Paths...)
		}
		for _, g := range globs {
			if strings.HasPrefix(g, "@") {
				seen[g] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// workspaceGlobProblem is why a spec's "@<id>/<glob>" is not covered by the grants main commits,
// or "". A glob is covered when the directory it names ("<dir>/**", or the directory of a literal
// path) is a granted directory of that repo or lies inside one; "@<id>/**" (a whole repo) never is.
func workspaceGlobProblem(glob string, grants map[string]bool) string {
	rest, _ := strings.CutPrefix(glob, "@")
	id, g, _ := strings.Cut(rest, "/")
	dir := strings.TrimSuffix(g, "/**")
	if id == "" || dir == "" || dir == "**" || path.Clean(dir) != dir || slices.Contains(strings.Split(dir, "/"), "..") {
		return "the task's edit scope glob " + strconv.Quote(glob) + " does not name a clean directory of a workspace repo"
	}
	for grant := range grants {
		gid, gdir, _ := strings.Cut(strings.TrimPrefix(grant, "@"), "/")
		if gid == id && (dir == gdir || strings.HasPrefix(dir, gdir+"/")) {
			return ""
		}
	}
	return "the task's edit scope names " + strconv.Quote(glob) + ", which no contract's ownedPaths on " + localMainBranch +
		" grants (a workspace directory is opened only when the committed project owns it, never because a branch's own contract claims it)"
}

// prepareGateAndWorkspaces resolves the gate and, for a gated task whose scope names workspace repos,
// adds their worktrees (addWorkspaceWorktrees); refused is why the job cannot start (a scope naming
// a repo the project does not declare, a repo without a usable checkout). The caller removes the
// returned worktrees on every completion path.
//
// An agent's gated run also gets the fill the last attempt on its branch offered (RUN-050 F6): the
// agent's state session keeps it in the branch's store (fillStorePath, stamped on the rig), and the
// worktree starts with it. It is seeded after prepareGate, so the fill dir is already kept out of
// every commit (excludeCheckOutput).
func (a *localExecAccess) prepareGateAndWorkspaces(s dispatchedTaskSpec, parentDir, workDir, gitDir, branch, beforeSHA string, rig map[string]string) (gate *localGate, ws []workspaceWorktree, refused string, err error) {
	gate, refused, err = a.prepareGate(s, parentDir, workDir, branch, beforeSHA, rig)
	if err != nil || refused != "" || gate == nil {
		return gate, nil, refused, err
	}
	ws, refused = a.addWorkspaceWorktrees(gate, rig, parentDir, branch)
	if refused != "" {
		return gate, ws, refused, nil
	}
	if err := stampEditScopeRange(gate, rig); err != nil {
		a.removeWorkspaceWorktrees(ws)
		return gate, nil, "", fwra.Wrap(fwra.Infrastructure, err, "localexec: stamp the edit scope range")
	}
	if !gate.isJob() {
		store := fillStorePath(gitDir, branch)
		rig[rigFillStoreKey] = store
		if err := seedFills(store, workDir); err != nil {
			a.removeWorkspaceWorktrees(ws)
			return gate, nil, "", fwra.Wrap(fwra.Infrastructure, err, "localexec: seed the last attempt's plan fills")
		}
	}
	return gate, ws, refused, nil
}

// addWorkspaceWorktrees adds a worktree on the branch in every workspace repo the task must be
// judged in, stamps the writable ones' roots on the rig and the gate's env, and returns them. The
// repo behind each id and the directories a task may open in it are the project's MAIN's
// (declaredWorkspaceRepos, mainWorkspaceGrants), never the agent's checkout or its branch's
// contract: the spec is resolved over the branch, so a glob it names is admitted only when main
// already grants that directory, and is refused before any worktree or sandbox path exists.
//
// Two kinds of worktree come back. A repo the spec names is the agent's (sandbox-writable). Every
// other declared repo that ALREADY holds the activity branch is added judge-only, so the gates
// see what the branch carries there under an edit scope that admits none of it: a leftover from
// an earlier attempt or a branch an agent planted goes red instead of reaching the merge, which
// lands every declared repo holding the branch (workspaceMergeLegs).
func (a *localExecAccess) addWorkspaceWorktrees(g *localGate, rig map[string]string, parentDir, branch string) (added []workspaceWorktree, refused string) {
	globs, err := specWorkspaceGlobs(g.specPath)
	if err != nil {
		return nil, "the task spec's workspace repos could not be read: " + err.Error()
	}
	declared, err := declaredWorkspaceRepos(a.repoPath)
	if err != nil {
		return nil, err.Error()
	}
	if len(declared) == 0 && len(globs) == 0 {
		return nil, ""
	}
	ids, named, refused := a.workspaceRepoIDs(globs, declared, branch)
	if refused != "" {
		return nil, refused
	}
	for _, id := range ids {
		repoPath := declared[id]
		holder := filepath.Join(parentDir, "ws-"+id)
		if err := os.MkdirAll(holder, 0o700); err != nil {
			a.removeWorkspaceWorktrees(added)
			return nil, "workspace repo " + id + ": " + err.Error()
		}
		a.gitMu.Lock()
		before, gitDir, addErr := addWorktree(repoPath, branch, holder)
		mainSHA, mainErr := revParseBranch(repoPath, localMainBranch)
		a.gitMu.Unlock()
		if addErr != nil {
			a.removeWorkspaceWorktrees(added)
			return nil, "workspace repo " + id + " (" + repoPath + "): add the worktree: " + addErr.Error()
		}
		if mainErr != nil {
			mainSHA = "" // no main: the edit scope judges the whole base..head diff
		}
		added = append(added, workspaceWorktree{id: id, repoPath: repoPath, workDir: filepath.Join(holder, localWorktreeName),
			gitDir: gitDir, beforeSHA: before, mainSHA: mainSHA, judgeOnly: !named[id]})
	}
	roots := map[string]string{}
	for _, w := range added {
		if !w.judgeOnly {
			roots[w.id] = w.workDir
		}
	}
	if len(roots) > 0 {
		enc, err := json.Marshal(roots)
		if err != nil {
			a.removeWorkspaceWorktrees(added)
			return nil, err.Error()
		}
		rig[workspaceRootsKey] = string(enc)
		g.env = append(g.env, workspaceRootsKey+"="+string(enc))
	}
	g.workspaces = added
	return added, ""
}

// workspaceRepoIDs are the declared repos to add worktrees for, sorted, and which of them the spec
// names (the agent's). Every glob the spec names must be of a declared repo and covered by main's
// grants; every other declared repo that already holds the branch is judged too. refused is why
// the job cannot start.
func (a *localExecAccess) workspaceRepoIDs(globs []string, declared map[string]string, branch string) (ids []string, named map[string]bool, refused string) {
	named = map[string]bool{}
	if len(globs) > 0 {
		grants, err := mainWorkspaceGrants(a.repoPath)
		if err != nil {
			return nil, nil, err.Error()
		}
		for _, glob := range globs {
			id, _, _ := strings.Cut(strings.TrimPrefix(glob, "@"), "/")
			if _, ok := declared[id]; !ok {
				return nil, nil, "the task's edit scope names workspace repo " + id + ", which the project does not declare"
			}
			if why := workspaceGlobProblem(glob, grants); why != "" {
				return nil, nil, why
			}
			named[id] = true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(declared)) {
		if named[id] {
			ids = append(ids, id)
			continue
		}
		switch _, err := revParseBranch(declared[id], branch); {
		case err == nil:
			ids = append(ids, id)
		case errors.Is(err, plumbing.ErrReferenceNotFound):
		default:
			return nil, nil, fmt.Errorf("workspace repo %s (%s): %w", id, declared[id], err).Error()
		}
	}
	return ids, named, ""
}

// removeWorkspaceWorktrees removes each workspace worktree and prunes its repo's registration of it.
func (a *localExecAccess) removeWorkspaceWorktrees(ws []workspaceWorktree) {
	a.gitMu.Lock()
	defer a.gitMu.Unlock()
	for _, w := range ws {
		_ = removeWorktree(w.repoPath, w.workDir) // best-effort cleanup, as the primary's
	}
}

// runAdvanced is whether the run moved any activity branch: ownAdvanced for the project's, or the
// branch in a workspace repo since the tips captured before the agent ran. An unreadable workspace
// branch is the run's verification error, unless one was already reported.
func (a *localExecAccess) runAdvanced(ws []workspaceWorktree, branch string, ownAdvanced bool, revErr error) (bool, error) {
	wsAdvanced, wsErr := a.workspaceBranchesAdvanced(ws, branch)
	if wsErr != nil && revErr == nil {
		revErr = wsErr
	}
	return ownAdvanced || wsAdvanced, revErr
}

// workspaceBranchesAdvanced reports whether the activity branch moved in any workspace repo since
// the tips captured before the agent ran; an error is a branch that cannot be read.
func (a *localExecAccess) workspaceBranchesAdvanced(ws []workspaceWorktree, branch string) (bool, error) {
	a.gitMu.Lock()
	defer a.gitMu.Unlock()
	advanced := false
	for _, w := range ws {
		tip, err := revParseBranch(w.repoPath, branch)
		if err != nil {
			return false, fmt.Errorf("workspace repo %s: %w", w.id, err)
		}
		advanced = advanced || tip != w.beforeSHA
	}
	return advanced, nil
}

// workspaceSandboxPaths are the paths the agent's sandbox may write besides the primary
// worktree's: each workspace worktree and its repo's git dir.
func workspaceSandboxPaths(ws []workspaceWorktree) []string {
	var out []string
	for _, w := range ws {
		if !w.judgeOnly {
			out = append(out, w.workDir, w.gitDir)
		}
	}
	return out
}

// workspacePromptNote tells the agent where each workspace repo's worktree is, because its
// edit scope names "@<id>/<path>" and that is not a path under its working directory.
func workspacePromptNote(ws []workspaceWorktree) string {
	granted := slices.DeleteFunc(slices.Clone(ws), func(w workspaceWorktree) bool { return w.judgeOnly })
	if len(granted) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nWORKSPACE REPOS. Your edit scope names paths as \"@<repo>/<path>\": <path> is inside that repo's worktree below, not under your working directory. Edit and commit there (the same activity branch), then call run_checks as usual.\n")
	for _, w := range granted {
		b.WriteString("- @" + w.id + ": " + w.workDir + "\n")
	}
	return b.String()
}

// workspaceGateFlags are the edit-scope gate's --workspace flags: each workspace repo's checkout and
// the tips captured before the agent ran, with the head read now off the gated branch.
func (g *localGate) workspaceGateFlags() ([]string, error) {
	var out []string
	for _, w := range g.workspaces {
		head, err := revParseBranch(w.repoPath, g.branch)
		if err != nil {
			return nil, fmt.Errorf("workspace repo %s: %w", w.id, err)
		}
		enc, err := json.Marshal(map[string]string{"id": w.id, "dir": w.workDir, "base": w.beforeSHA, "head": head, "main": w.mainSHA})
		if err != nil {
			return nil, err
		}
		out = append(out, "--workspace", string(enc))
	}
	return out, nil
}

// removeWorktree removes the worktree directory and then prunes the shared repo's
// registration of it (`git worktree prune` drops every registration whose directory
// is gone). Removing the directory outright is the --force the old `worktree remove`
// carried: the worktree may hold uncommitted debris a failed/cancelled run left
// behind — the commits that matter already live in the shared repo's refs.
func removeWorktree(repoPath, workDir string) error {
	if err := os.RemoveAll(workDir); err != nil {
		return fmt.Errorf("remove worktree %s: %w", workDir, err)
	}
	_, err := gitExec(repoPath, exec.Command("git", "worktree", "prune"))
	return err
}

// ---------------------------------------------------------------------------
// Policy-gated local merge job (local-merge-and-policy Commit 1). The Manager —
// the ONLY policy authority (the reviewEngine's ProposeReviews/RequiresHuman
// verdict + the Task-7 risk floor) — dispatches this job through the frozen
// Submit surface via DispatchInputs["job"]="merge" once its gate has cleared;
// this RA only EXECUTES the merge, mirroring the division of labor the PR rail
// has in the cloud profile (interventionEngine/policy DECIDES, the executor
// PERFORMS).
// ---------------------------------------------------------------------------

// DispatchInputJobKey is the DispatchInputs key that selects a non-default job
// for a local-executor dispatch. Absent/empty means the normal construction
// dispatch (a headless claude run).
const DispatchInputJobKey = "job"

// DispatchInputTaskBaseSHA is the OPTIONAL DispatchInputs key carrying the task base: the full SHA
// of the activity branch's tip before the task's first attempt, which a local gated run measures its
// net work from (WorkFacts). Absent, the run measures from its own worktree's base. The local arm
// refuses a value that is not a full commit SHA; the GitHub arm drops the key, as the seated workflow
// declares no such input.
const DispatchInputTaskBaseSHA = "task_base_sha"

// DispatchJobMerge is the DispatchInputJobKey value selecting the local merge
// job: merge activity/<id> into the repo's default branch (--no-ff) and delete
// the activity branch. Local-executor realisation only; the Manager never sends
// it to the GitHub-Actions arm (the PR rail owns merges there).
const DispatchJobMerge = "merge"

// submitMergeJob converges the caller-supplied idempotencyKey on a single merge
// run (same in-memory convergence as the claude dispatch path) and performs the
// merge SYNCHRONOUSLY — a local git merge is fast and bounded, so by the time
// Submit returns the run is terminal and the Manager's first observe reads the
// outcome. A merge failure (conflict included) is a FAILED run with a
// diagnostic, not a Submit error: retrying the Submit would re-run a
// deterministic conflict pointlessly, while the recorded failure flows into the
// Manager's existing intervention path.
func (a *localExecAccess) submitMergeJob(rc fwra.Context, activityID string) (PipelineHandle, error) {
	return a.runSyncGitJob(rc, "", func() (string, bool) {
		return a.mergeActivityBranch(rc.Context, localBranchName(activityID))
	}), nil
}

// runSyncGitJob is the shape both synchronous git jobs (merge, refresh) share: converge the
// idempotencyKey on one run record, do the work before Submit returns, and record the run
// terminal with its diagnostic. step is the FailedStep a failed run reports ("" for none).
func (a *localExecAccess) runSyncGitJob(rc fwra.Context, step string, work func() (string, bool)) PipelineHandle {
	token := dedupToken(rc.IdempotencyKey)
	handle := PipelineHandle(localHandlePrefix + token)

	a.mu.Lock()
	if existing, ok := a.runs[token]; ok {
		a.mu.Unlock()
		return existing.handle
	}
	run := &localRun{handle: handle, status: localRunRunning, agentStep: step}
	a.runs[token] = run
	a.mu.Unlock()

	diag, ok := work()

	run.mu.Lock()
	defer run.mu.Unlock()
	if ok {
		run.status = localRunSucceeded
	} else {
		run.status = localRunFailed
		run.diagnostic = diag
	}
	return handle
}

// mergeActivityBranch merges the activity branch into the repo's default branch
// with a real --no-ff merge commit and deletes the branch, via a THROWAWAY
// CLONE + push — the SAME write mechanism the projectstate GitStore uses for
// every server-side git write, so a non-bare shared repo (with
// receive.denyCurrentBranch=updateInstead) has its checked-out working tree
// updated by git's own receive machinery rather than left stale by a raw
// update-ref. Nothing is pushed unless the merge completed cleanly: a conflict
// aborts in the clone and the shared repo is untouched (no partial merge, ever).
// Idempotent under retry: an activity branch already an ancestor of the default
// branch (a prior attempt merged but crashed before deleting) skips straight to
// the branch delete. Returns ok=false with an operator-readable diagnostic on
// any failure.
//
// EVERY PASS HOLDS THE PER-REPO PUSH LOCK (FIX-002, INTERIM — removal condition in
// docs/bugs/2026-10-18-fix-002-interim-push-lock.md): the shared repo is the one
// `archistrator init` makes, main CHECKED OUT with updateInstead, and a push that loses
// the race there has already written its tree into the target's index — leaving staged
// changes that make git refuse every later push to main. So the pass — clone, merge,
// push and branch delete — runs inside fwgithub.PushLocal, the same process-wide lock
// projectstate's GitStore and sourcecontrol's local pushes take for this repo. The
// instance's own gitMu is NOT held here: it serialises worktree add/remove, which
// write no ref anyone pushes to. ctx is the caller's, so a parked waiter is
// cancellable.
func (a *localExecAccess) mergeActivityBranch(ctx context.Context, branch string) (diagnostic string, ok bool) {
	// A workspace repo that holds the activity branch lands with the project's own. Every leg
	// first merges in a throwaway clone and pushes nothing (the dry run: the merge is clean and
	// git would take the push), and only when every leg passes does anything land: the workspace
	// repos, then the project's own. That holds a conflict, a race or an unreachable repo to
	// landing nothing. It cannot hold a refusal only the receiving side can make (a hook, a
	// permission), which surfaces on the push itself; a leg that fails there after another landed
	// is reported as a PARTIAL LANDING naming what moved, and is retry-safe: a landed leg's
	// branch is gone (the retry skips it) and the project's own branch, merged last, is still
	// there to be merged.
	legs, err := a.workspaceMergeLegs(branch, true)
	if err != nil {
		return "local merge: " + err.Error() + "; nothing was merged", false
	}
	if len(legs) == 0 {
		return a.mergeLeg(ctx, mergeLeg{repoPath: a.repoPath, tidy: true}, branch, true)
	}
	all := append(slices.Clone(legs), mergeLeg{repoPath: a.repoPath, tidy: true})
	for _, leg := range all {
		if diag, ok := a.mergeLeg(ctx, leg, branch, false); !ok {
			return leg.describe(diag) + "; nothing was landed in any repo", false
		}
	}
	var landed []string
	for _, leg := range all {
		if diag, ok := a.mergeLeg(ctx, leg, branch, true); !ok {
			diag = leg.describe(diag)
			if len(landed) > 0 {
				diag += "; PARTIAL LANDING: " + strings.Join(landed, ", ") + " already took the merge (its activity branch is deleted), so retrying lands the rest"
			}
			return diag, false
		}
		landed = append(landed, leg.label())
	}
	return "", true
}

// mergeLeg is one repo's share of an activity's merge: repoPath is the repo, tidy whether main's
// module invariant is held across the merge (only the project's own repo has a module state),
// and id the workspace repo's id ("" for the project's own).
type mergeLeg struct {
	id       string
	repoPath string
	tidy     bool
}

// label names the leg's repo in a diagnostic.
func (l mergeLeg) label() string {
	if l.id == "" {
		return "the project's repo"
	}
	return "workspace repo " + l.id
}

// describe attributes a failure diagnostic to the leg's repo when it is a workspace repo's.
func (l mergeLeg) describe(diag string) string {
	if l.id == "" {
		return diag
	}
	return l.label() + ": " + diag
}

// workspaceMergeLegs are the project's declared workspace repos that hold the activity branch.
// A repo without it has nothing to land (its task never named it, or a prior pass landed it);
// that is concluded only from git saying the branch does not exist. A declaration that cannot be
// read, a repo that cannot be opened or any other failure is an error and stops the job before
// anything lands: dropping the leg would merge the project's half and report a success.
func (a *localExecAccess) workspaceMergeLegs(branch string, landing bool) ([]mergeLeg, error) {
	declared, err := declaredWorkspaceRepos(a.repoPath)
	if err != nil {
		return nil, err
	}
	var legs []mergeLeg
	var grants map[string]bool
	for _, id := range slices.Sorted(maps.Keys(declared)) {
		switch tip, err := revParseBranch(declared[id], branch); {
		case err == nil:
			// The backstop beside the dispatch gates (addWorkspaceWorktrees): whatever judged the
			// branch, a leg lands only content inside directories main's committed contracts own.
			if !landing {
				legs = append(legs, mergeLeg{id: id, repoPath: declared[id]})
				continue
			}
			if grants == nil {
				if grants, err = mainWorkspaceGrants(a.repoPath); err != nil {
					return nil, err
				}
			}
			if stray, err := workspaceLegStrays(declared[id], id, tip, grants); err != nil {
				return nil, fmt.Errorf("workspace repo %s (%s): %w", id, declared[id], err)
			} else if len(stray) > 0 {
				return nil, fmt.Errorf("workspace repo %s holds %s outside every directory %s grants (a leftover or planted commit no gate judged): %s",
					id, branch, localMainBranch, strings.Join(stray, ", "))
			}
			legs = append(legs, mergeLeg{id: id, repoPath: declared[id]})
		case errors.Is(err, plumbing.ErrReferenceNotFound):
		default:
			return nil, fmt.Errorf("workspace repo %s (%s): %w", id, declared[id], err)
		}
	}
	return legs, nil
}

// gitStdout runs cmd in dir and returns its standard output alone: a path list parsed from it
// must not have git's stderr advice mixed in, as gitExec's combined output would.
func gitStdout(dir string, cmd *exec.Cmd) (string, error) {
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", strings.Join(cmd.Args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// workspaceLegStrays are the "@<id>/<path>" paths the branch tip changes against main in a
// workspace repo (merge-base(main, tip)..tip, a tree diff) that lie outside every directory the
// grants hold for that repo. A repo with no main has no base to net against and every path of the
// tip counts.
func workspaceLegStrays(repoPath, id, tip string, grants map[string]bool) ([]string, error) {
	base := ""
	if out, err := gitStdout(repoPath, gateGit("merge-base", "--end-of-options", localMainBranch, tip)); err == nil {
		base = strings.TrimSpace(out)
	}
	var out string
	var err error
	if base == "" {
		out, err = gitStdout(repoPath, gateGit("ls-tree", "-r", "-z", "--name-only", tip))
	} else {
		out, err = gitStdout(repoPath, gateGit("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", base, tip))
	}
	if err != nil {
		return nil, err
	}
	var stray []string
	for p := range strings.SplitSeq(out, "\x00") {
		if p == "" {
			continue
		}
		covered := false
		for grant := range grants {
			gid, gdir, _ := strings.Cut(strings.TrimPrefix(grant, "@"), "/")
			if gid == id && strings.HasPrefix(p, gdir+"/") {
				covered = true
				break
			}
		}
		if !covered {
			stray = append(stray, "@"+id+"/"+p)
		}
	}
	slices.Sort(stray)
	return stray, nil
}

// mergeLeg merges (land=false: only proves the merge is clean, pushing nothing) or lands
// (land=true) the activity branch in one repo, re-running a pass that lost a push race.
func (a *localExecAccess) mergeLeg(ctx context.Context, leg mergeLeg, branch string, land bool) (diagnostic string, ok bool) {
	// THE PUSH IS A COMPARE-AND-SWAP ON main, SO A LOST RACE IS RE-RUN AND NOT A FAILURE
	// (wedge #7). Everything below is a clone→merge→push: a read-modify-write on a ref that
	// other writers advance — the pump's OpenActivity, a round-sweep heal, another activity's
	// tail across a pump chain boundary. Git already detects the lost race precisely, and
	// refusing the push is the RIGHT thing for it to do; what was wrong was treating that
	// refusal as the activity's terminal. A non-fast-forward rejection means the merge was
	// computed against a main that no longer exists, so the answer is to compute it again
	// against the one that does — which is exactly what a fresh pass of this body does, since
	// it clones main anew.
	//
	// IT IS NOT A DELAY AND NOT A POLL. Each pass re-reads the precondition and re-does the
	// work, the same shape the projectstate store's version CAS has always had; there is no
	// sleep, and a pass that loses the race again only loses it to a writer that really did
	// land. The bound is small because the clone is of a local repo and the loser does no
	// work: an exhausted budget is a project under write pressure no merge can get through,
	// and that is an honest failure with its own diagnostic.
	//
	// AND IT NEVER FORCES. --force would fix the symptom by deleting the concurrent write,
	// which is strictly worse than the wedge; the branch is re-merged on top of it instead.
	for attempt := 1; ; attempt++ {
		if err := fwgithub.PushLocal(ctx, leg.repoPath, func() error {
			diagnostic, ok = attemptMergeActivityBranch(leg, branch, land)
			return nil
		}); err != nil {
			return "local merge: wait for the shared repo's push lock: " + err.Error(), false
		}
		if ok || !pushRejectedStaleMain(diagnostic) {
			return diagnostic, ok
		}
		if attempt >= maxMergePushAttempts {
			return diagnostic + " — re-merged against a moving " + localMainBranch + " " +
				strconv.Itoa(maxMergePushAttempts) + " times and lost the race every time", false
		}
	}
}

// maxMergePushAttempts bounds the re-merge above. Four retries is generous for a race whose
// window is one local clone wide; what it buys is that the bound exists at all, so a project
// under continuous main-write pressure fails with a diagnostic instead of spinning.
const maxMergePushAttempts = 5

// pushRejectedStaleMain reports whether a failed push was refused because the ref was not
// what the pushing clone thought it was — git's `! [rejected] main -> main (fetch first)`.
//
// IT READS THE MARKER, NOT THE REASON, AND THAT IS DELIBERATE: git passes `[rejected]`
// through as a literal while the parenthetical beside it ("fetch first", "non-fast-forward",
// "stale info") goes through gettext, so keying on the marker makes the classification
// independent of the operator's locale. Every reason that prints under this marker is the
// same shape of fault — the clone's idea of the remote ref is out of date — and every one of
// them is answered by recomputing from a fresh clone.
//
// AND IT IS NARROW. `! [remote rejected]` is a DIFFERENT marker (a receive hook declining the
// push, which re-merging cannot help) and does not contain this one; neither do
// `! [remote failure]` or `! [no match]`. A rejection this does not recognise stays the
// terminal failure it has always been.
func pushRejectedStaleMain(diagnostic string) bool {
	return strings.Contains(diagnostic, "! [rejected]")
}

// attemptMergeActivityBranch is ONE pass of the merge: clone main, merge the branch, push,
// delete the branch. Every pass starts from a fresh clone, which is what makes re-running it
// after a lost push race a re-merge against the new main rather than a re-push of a stale one.
func attemptMergeActivityBranch(leg mergeLeg, branch string, land bool) (diagnostic string, ok bool) {
	parentDir, err := os.MkdirTemp("", "aiarch-merge-*")
	if err != nil {
		return "local merge: create work dir: " + err.Error(), false
	}
	defer func() { _ = os.RemoveAll(parentDir) }()

	cloneDir, clone, diag := cloneMainForMerge(parentDir, leg.repoPath)
	if diag != "" {
		return diag, false
	}
	found, err := pinMergeHead(clone, branch)
	if err != nil {
		return "local merge: activity branch " + branch + ": " + err.Error(), false
	}
	if !found {
		return "local merge: activity branch " + branch + " not found in the shared repo", false
	}

	// Already merged (a prior attempt landed the merge but failed before the
	// branch delete)? Skip straight to the delete — no second merge commit.
	if _, err := gitExec(cloneDir, exec.Command("git", "merge-base", "--is-ancestor", localMergeHeadRef, "HEAD")); err == nil {
		if !land {
			return "", true
		}
		if derr := deleteMergedBranch(clone, branch); derr != nil {
			return "local merge: branch " + branch + " already merged but could not be deleted: " + derr.Error(), false
		}
		return "", true
	}

	if diag, merged := mergePinnedHead(cloneDir, branch); !merged {
		return diag, false
	}
	if leg.tidy {
		if diag := canonicalizeMerge(cloneDir, branch+" into "+localMainBranch); diag != "" {
			return diag, false
		}
	}
	if !land {
		// The dry run also asks git whether the push would be taken (the remote is reachable and
		// main is still what this clone merged onto); the receiving side's own policy is only
		// known by pushing.
		if out, err := gitExec(cloneDir, exec.Command("git", "push", "--dry-run", localMergeRemote, localMainBranch)); err != nil {
			return "local merge: push of merged " + localMainBranch + " would fail: " + pushRejectionLines(out) + outputTail(out, 500), false
		}
		return "", true
	}
	if out, err := gitExec(cloneDir, exec.Command("git", "push", localMergeRemote, localMainBranch)); err != nil {
		// THE REJECTION LINE IS KEPT WHOLE, and that is load-bearing rather than cosmetic:
		// outputTail keeps the LAST 500 bytes, and git prints `! [rejected] … (fetch first)`
		// FIRST and five lines of `hint:` prose after it — so the tail alone dropped the one
		// line pushRejectedStaleMain reads, and the measured diagnostic began mid-word ("…r:
		// failed to push"). The classification must not depend on how long git's hints are.
		return "local merge: push of merged " + localMainBranch + " failed: " +
			pushRejectionLines(out) + outputTail(out, 500), false
	}
	if err := deleteMergedBranch(clone, branch); err != nil {
		// The merge IS landed; a retry takes the already-merged path above and
		// re-attempts only the delete.
		return "local merge: merged but branch " + branch + " could not be deleted: " + err.Error(), false
	}
	return "", true
}

// mergeTidyTimeout bounds the merge tail's tidy, which runs inside the repo's push lock.
const mergeTidyTimeout = 3 * time.Minute

// tidyMergedModule holds main's invariant, that it always passes `go mod tidy -diff`, across a
// merge. Siblings each add their own requires and .gitattributes unions the text, which is
// not the same as a tidy module. So when the merge touched the module files, tidy in the
// throwaway clone and fold the result into the merge commit. A tidy that cannot settle the
// graph is an honest conflict: nothing is pushed, so the shared repo is untouched. The
// return value is the failure diagnostic, or "". what names the merge ("<branch> into main",
// or "main into <branch>" for a refresh) in that diagnostic.
func tidyMergedModule(cloneDir, what string) string {
	// The merge commit is the truth. When the state document's bookkeeping conflict was
	// resolved through the index, the working copy still holds the conflict markers, so bring
	// it to the commit before reading the module dir from it or building in it.
	if _, err := gitExec(cloneDir, exec.Command("git", "reset", "--quiet", "--hard")); err != nil {
		return "local merge: sync the clone to the merge: " + err.Error()
	}
	moduleDir, err := projectModuleDir(cloneDir)
	if err != nil {
		return "local merge: read the module dir: " + err.Error()
	}
	files := []string{path.Join(moduleDir, "go.mod"), path.Join(moduleDir, "go.sum")}
	// git is the fixed binary; files are the module dir's go.mod and go.sum.
	changed, err := gitExec(cloneDir, toolLauncher.git(context.Background(), append([]string{"diff", "--name-only", "HEAD^1", "HEAD", "--"}, files...)...))
	if err != nil {
		return "local merge: diff the merged module files: " + err.Error()
	}
	if strings.TrimSpace(changed) == "" {
		return ""
	}
	// go.sum goes first: `go mod tidy` leaves the file alone when its SET of lines is right,
	// so a union merge's unsorted lines would survive it and fail the -diff check. Rebuilding
	// it gives the canonical order.
	if err := os.Remove(filepath.Join(cloneDir, moduleDir, "go.sum")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "local merge: clear the merged go.sum: " + err.Error()
	}
	ctx, cancel := context.WithTimeout(context.Background(), mergeTidyTimeout)
	defer cancel()
	tidy := exec.CommandContext(ctx, "go", "mod", "tidy")
	tidy.Dir = filepath.Join(cloneDir, moduleDir)
	tidy.Env = append(allowlistedEnv(), "GOWORK=off", "GOTOOLCHAIN=local")
	tidy.WaitDelay = localExecWaitDelay
	if out, err := tidy.CombinedOutput(); err != nil {
		return "local merge: merge conflict merging " + what +
			": the merged module does not tidy: " + err.Error() + ": " + outputTail(string(out), 500)
	}
	for _, f := range files {
		// A module with no dependencies has no go.sum after tidy, and `git add` refuses a path
		// that neither exists nor is tracked.
		stage := toolLauncher.git(context.Background(), "add", "--", f)
		if _, err := os.Stat(filepath.Join(cloneDir, filepath.FromSlash(f))); errors.Is(err, os.ErrNotExist) {
			stage = toolLauncher.git(context.Background(), "rm", "-q", "--cached", "--ignore-unmatch", "--", f)
		}
		if _, err := gitExec(cloneDir, stage); err != nil {
			return "local merge: stage the tidied module: " + err.Error()
		}
	}
	// --allow-empty: tidy usually changes nothing, and the amend must not fail for it.
	if _, err := gitExec(cloneDir, exec.Command("git",
		"-c", "user.name=aiarch", "-c", "user.email="+jobCommitterEmail,
		"commit", "--amend", "--no-edit", "--allow-empty")); err != nil {
		return "local merge: fold the tidied module into the merge: " + err.Error()
	}
	return ""
}

// THE SCENARIO TEST SUBJECT IS A WHOLE-TREE DERIVATION, SO A MERGE RE-DERIVES IT.
//
// internal/scenariocompose/compose.gen.go (appgen scenariocompose) builds every component the tree
// holds, so its text is a function of the WHOLE module, not of the activity that committed it:
// two integrations running in parallel (an Engine and a ResourceAccess) each insert their own
// import and constructor at the same anchors of the one file, which a text merge calls a conflict
// that no resolver can settle by choosing a side. It is the same shape go.sum has, and is handled
// the same way: the merge unions the two texts (a merge attribute seated in the throwaway clone, so
// no project needs a .gitattributes line) and the merge tail then regenerates the file from the
// merged tree, as it tidies the merged module. Nothing here edits a file by hand.

// cloneAttributesFile is the clone-relative scratch file holding attributes no checked-out
// .gitattributes can override or omit.
const cloneAttributesFile = ".git/info/attributes"

// scenarioSubjectRel is the module-relative path of the generated scenario test subject
// (composegen.ScenarioComposeFile, which the project's own go.mod pins; the RA names it here so the
// merge tail stays free of the generator's packages).
const scenarioSubjectRel = "internal/scenariocompose/compose.gen.go"

// scenarioSubjectMergeAttribute unions the subject's two sides in whatever module dir it lives.
const scenarioSubjectMergeAttribute = "**/" + scenarioSubjectRel + " merge=union\n" + scenarioSubjectRel + " merge=union"

// regenerateMergedSubject holds the scenario test subject current across a merge: when the merge
// changed it against its first parent, regenerate it from the merged tree and fold the result into
// the merge commit. A project whose merge left it alone costs one diff. A regeneration that
// fails is an honest conflict: nothing is pushed. what names the merge in that diagnostic.
func regenerateMergedSubject(cloneDir, what string) string {
	moduleDir, err := projectModuleDir(cloneDir)
	if err != nil {
		return "local merge: read the module dir: " + err.Error()
	}
	subject := path.Join(filepath.ToSlash(moduleDir), scenarioSubjectRel)
	// git is the fixed binary; subject is the module dir's fixed subject path.
	changed, err := gitExec(cloneDir, toolLauncher.git(context.Background(), "diff", "--name-only", "HEAD^1", "HEAD", "--", subject))
	if err != nil {
		return "local merge: diff the merged scenario test subject: " + err.Error()
	}
	if strings.TrimSpace(changed) == "" {
		return ""
	}
	state, err := filepath.Rel(filepath.Join(cloneDir, moduleDir), filepath.Join(cloneDir, filepath.FromSlash(localStateDocPath)))
	if err != nil {
		return "local merge: locate the state document from the module dir: " + err.Error()
	}
	ctx, cancel := context.WithTimeout(context.Background(), mergeTidyTimeout)
	defer cancel()
	// go is the fixed binary; the arguments are the fixed subcommand and the state document's relative path.
	gen := toolLauncher.command(ctx, "go", "tool", "appgen", "scenariocompose", "-project", filepath.ToSlash(state), "-root", ".")
	gen.Dir = filepath.Join(cloneDir, moduleDir)
	gen.Env = append(allowlistedEnv(), "GOWORK=off", "GOTOOLCHAIN=local")
	gen.WaitDelay = localExecWaitDelay
	if out, err := gen.CombinedOutput(); err != nil {
		return "local merge: merge conflict merging " + what +
			": the merged scenario test subject does not regenerate: " + err.Error() + ": " + outputTail(string(out), 500)
	}
	if _, err := gitExec(cloneDir, toolLauncher.git(context.Background(), "add", "--", subject)); err != nil {
		return "local merge: stage the regenerated scenario test subject: " + err.Error()
	}
	if _, err := gitExec(cloneDir, exec.Command("git",
		"-c", "user.name=aiarch", "-c", "user.email="+jobCommitterEmail,
		"commit", "--amend", "--no-edit", "--allow-empty")); err != nil {
		return "local merge: fold the regenerated scenario test subject into the merge: " + err.Error()
	}
	return ""
}

// mergePinnedHead runs the real --no-ff merge of the pinned activity-branch tip into the
// clone's main. The merge commit needs an author identity independent of whatever global
// config the host machine carries — pinned explicitly (-c), same spirit as the workflow
// agent's own bot identity — and its message names the branch, so it is read from a
// scratch file (-F). merged=false carries the failure diagnostic, with the clone's merge
// already abandoned; NOTHING was pushed, so the shared repo is untouched.
func mergePinnedHead(cloneDir, branch string) (diagnostic string, merged bool) {
	if err := writeCloneScratch(cloneDir, localMergeMsgFile, "aiarch: merge "+branch+"\n"); err != nil {
		return "local merge: stage the merge message: " + err.Error(), false
	}
	mergeOut, err := gitExec(cloneDir, exec.Command("git",
		"-c", "user.name=aiarch", "-c", "user.email="+jobCommitterEmail,
		"merge", "--no-ff", "-F", localMergeMsgFile, localMergeHeadRef))
	if err == nil {
		return "", true
	}
	// A CONFLICT may be nothing but the state document's own BOOKKEEPING
	// (resolveStateDocEnvelopeConflict says why that is not content); anything
	// else — including a genuine content conflict inside project.json — stays
	// the honest failure it has always been.
	conflict := strings.Contains(mergeOut, "CONFLICT")
	envDiag := ""
	if conflict {
		var resolved bool
		if envDiag, resolved = resolveStateDocEnvelopeConflict(cloneDir); resolved {
			return "", true
		}
	}
	// Abort cleanly (best-effort — a conflict leaves MERGE_HEAD in the clone;
	// the clone is throwaway either way) and surface the conflict through the
	// failure diagnostic.
	_, _ = gitExec(cloneDir, exec.Command("git", "merge", "--abort"))
	if conflict {
		return "local merge: merge conflict merging " + branch + " into " + localMainBranch + ": " +
			outputTail(mergeOut, 500) + envDiag, false
	}
	return "local merge: merge of " + branch + " failed: " + outputTail(mergeOut, 500), false
}

// localMergeRemote is the merge clone's name for the shared repo.
const localMergeRemote = "origin"

// localMergeHeadRef is the fixed ref a merge reads the activity branch through: the
// branch's tip is pinned here (go-git, from the clone's remote-tracking ref) before any
// `git merge`, so the branch name never reaches git's argv.
const localMergeHeadRef = "refs/aiarch/merge-head"

// localMergeMsgFile is the clone-relative scratch file under the merge clone's .git (never
// part of the working tree a commit stages) carrying the merge message naming the branch to
// git as file content rather than argv.
const localMergeMsgFile = ".git/AIARCH_MERGE_MSG"

// cloneMainForMerge materialises the shared repo's main in parentDir/clone. The clone is
// assembled rather than `git clone`d so the repo's location is configured through go-git,
// never git's argv: an empty repo, an origin remote fetching every branch to
// refs/remotes/origin/*, a fetch, and main checked out at origin/main. A non-empty
// diagnostic is the failure.
func cloneMainForMerge(parentDir, repoPath string) (cloneDir string, clone *git.Repository, diagnostic string) {
	remoteURL, err := filepath.Abs(repoPath)
	if err != nil {
		return "", nil, "local merge: resolve the shared repo path: " + err.Error()
	}
	cloneDir = filepath.Join(parentDir, "clone")
	if err := os.Mkdir(cloneDir, 0o700); err != nil {
		return "", nil, "local merge: create clone dir: " + err.Error()
	}
	if out, err := gitExec(cloneDir, exec.Command("git", "init", "--quiet")); err != nil {
		return "", nil, "local merge: clone failed: " + outputTail(out, 500)
	}
	clone, err = openSharedRepo(cloneDir)
	if err != nil {
		return "", nil, "local merge: clone failed: " + err.Error()
	}
	if err := writeCloneScratch(cloneDir, cloneAttributesFile, scenarioSubjectMergeAttribute+"\n"); err != nil {
		return "", nil, "local merge: clone failed: seat the merge attributes: " + err.Error()
	}
	if _, err := clone.CreateRemote(&gitconfig.RemoteConfig{Name: localMergeRemote, URLs: []string{remoteURL}}); err != nil {
		return "", nil, "local merge: clone failed: configure " + localMergeRemote + ": " + err.Error()
	}
	if out, err := gitExec(cloneDir, exec.Command("git", "fetch", "--quiet", localMergeRemote)); err != nil {
		return "", nil, "local merge: clone failed: " + outputTail(out, 500)
	}
	if out, err := gitExec(cloneDir, exec.Command("git", "checkout", "--quiet", "-B", localMainBranch,
		"refs/remotes/"+localMergeRemote+"/"+localMainBranch)); err != nil {
		return "", nil, "local merge: clone failed: " + outputTail(out, 500)
	}
	return cloneDir, clone, ""
}

// pinMergeHead resolves the activity branch's tip from the clone's remote-tracking ref
// and pins it at localMergeHeadRef; found=false when the shared repo has no such branch.
func pinMergeHead(clone *git.Repository, branch string) (found bool, err error) {
	if verr := plumbing.NewBranchReferenceName(branch).Validate(); verr != nil {
		return false, fmt.Errorf("not a valid branch name: %w", verr)
	}
	tip, err := clone.Reference(plumbing.NewRemoteReferenceName(localMergeRemote, branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := clone.Storer.SetReference(plumbing.NewHashReference(localMergeHeadRef, tip.Hash())); err != nil {
		return false, fmt.Errorf("pin its tip: %w", err)
	}
	return true, nil
}

// deleteMergedBranch deletes the activity branch from the shared repo, pushing the
// deletion through go-git. A branch already gone is success.
func deleteMergedBranch(clone *git.Repository, branch string) error {
	refspec := gitconfig.RefSpec(":" + plumbing.NewBranchReferenceName(branch).String())
	err := clone.Push(&git.PushOptions{RemoteName: localMergeRemote, RefSpecs: []gitconfig.RefSpec{refspec}})
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}

// writeCloneScratch writes one of the merge clone's .git scratch files (name is
// clone-relative, e.g. localMergeMsgFile) through an os.Root on the clone.
func writeCloneScratch(cloneDir, name, content string) error {
	root, err := os.OpenRoot(cloneDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.WriteFile(name, []byte(content), 0o600)
}

// pushRejectionLines pulls git's own per-ref rejection lines out of a push's output so they
// survive the tail truncation that follows them. Empty when the failure printed none, which
// leaves the diagnostic exactly as it was.
func pushRejectionLines(out string) string {
	var kept []string
	for line := range strings.SplitSeq(out, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "!") {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "; ") + " … "
}

// ---------------------------------------------------------------------------
// THE REFRESH JOB: main merged into an EXISTING activity branch (FIX-038).
//
// addWorktree's EARMARK named the gap and its condition: the local arm never brought main
// into a branch that already existed, "revisit if local mode grows concurrent writers". It
// did. Sibling activities now run in parallel, so a branch cut at 11:04 stayed at 11:04 while
// C-todo-mcp-server landed its /mcp mount on main at 11:13, and U-SPA-todo-mcp-app's
// integration 30 minutes later saw no mount, re-did it differently, and the merge tail then
// met a content conflict no resolver can settle.
//
// THE MANAGER ORDERS IT; THIS RA ONLY DOES IT. The delivery walk submits this job before it
// reads the branch to hash the task spec, so the spec the job checks out is the spec the
// server hashed. Running it inside addWorktree, after the hash, would trip "task spec
// drifted" (architect ruling, FIX-038).
//
// WHAT IT WRITES. Only activity/<id>, and only fast-forward from the tip it read: the clone
// checks the branch out, merges main into it, and pushes the result back. A state-document
// conflict that is nothing but bookkeeping or disjoint sibling records is settled by the same
// structural resolver the merge tail uses, unchanged — its "ours" stage is the ref being
// written, which here is the BRANCH, so the branch keeps its own envelope (its version token
// is the one the branch's own CAS writes compare against). Any other conflict pushes NOTHING:
// the branch stays exactly as it was and the failure names every conflicting path, with
// FailedStep = DispatchJobRefresh so the walk can tell it from a failed agent run and hold
// the activity for a human rather than retrying a conflict no retry can change.
//
// EARMARK (cloud arm). The GitHub-Actions arm answers this job with an immediate success,
// because the Action's own refresh-from-main step still owns it there — and that step runs
// AFTER the server has hashed the spec, the ordering this job exists to get right locally.
// ---------------------------------------------------------------------------

// DispatchJobRefresh is the DispatchInputJobKey value selecting the refresh job: merge the
// repo's default branch into activity/<id>. It is also the FailedStep a refused refresh
// reports.
const DispatchJobRefresh = "refresh"

// submitRefreshJob runs the refresh synchronously, exactly as submitMergeJob runs the merge.
func (a *localExecAccess) submitRefreshJob(rc fwra.Context, activityID string) (PipelineHandle, error) {
	return a.runSyncGitJob(rc, DispatchJobRefresh, func() (string, bool) {
		return a.refreshActivityBranch(rc.Context, localBranchName(activityID))
	}), nil
}

// refreshActivityBranch brings main into the activity branch of every repo that holds it: each
// declared workspace repo (a branch conflicting with its repo's main must be refreshable there
// too, or the activity wedges), then the project's own. It writes only the activity branches,
// never a main, so a failure on a later repo leaves nothing to undo.
func (a *localExecAccess) refreshActivityBranch(ctx context.Context, branch string) (diagnostic string, ok bool) {
	legs, err := a.workspaceMergeLegs(branch, false)
	if err != nil {
		return "local refresh: " + err.Error(), false
	}
	for _, leg := range append(slices.Clone(legs), mergeLeg{repoPath: a.repoPath, tidy: true}) {
		if diag, ok := a.refreshLeg(ctx, leg, branch); !ok {
			return leg.describe(diag), false
		}
	}
	return "", true
}

// localRefreshResultRef is the fixed ref the refreshed tip is pinned at before it is pushed
// to the branch, so the branch name never reaches git's argv.
const localRefreshResultRef = "refs/aiarch/refresh-result"

// refreshLeg is the refresh of one repo under that repo's push lock, re-run when the branch
// moved between the clone and the push (the same compare-and-swap discipline as the merge).
func (a *localExecAccess) refreshLeg(ctx context.Context, leg mergeLeg, branch string) (diagnostic string, ok bool) {
	for attempt := 1; ; attempt++ {
		var raced bool
		if err := fwgithub.PushLocal(ctx, leg.repoPath, func() error {
			diagnostic, ok, raced = attemptRefreshActivityBranch(leg, branch)
			return nil
		}); err != nil {
			return "local refresh: wait for the shared repo's push lock: " + err.Error(), false
		}
		if ok || !raced {
			return diagnostic, ok
		}
		if attempt >= maxMergePushAttempts {
			return diagnostic + " — re-merged against a moving " + branch + " " +
				strconv.Itoa(maxMergePushAttempts) + " times and lost the race every time", false
		}
	}
}

// attemptRefreshActivityBranch is ONE pass of the refresh: clone, merge main into the branch,
// push the branch. raced reports a push the branch's own movement refused.
func attemptRefreshActivityBranch(leg mergeLeg, branch string) (diagnostic string, ok, raced bool) {
	parentDir, err := os.MkdirTemp("", "aiarch-refresh-*")
	if err != nil {
		return "local refresh: create work dir: " + err.Error(), false, false
	}
	defer func() { _ = os.RemoveAll(parentDir) }()

	cloneDir, clone, diag := cloneMainForMerge(parentDir, leg.repoPath)
	if diag != "" {
		return "local refresh: " + strings.TrimPrefix(diag, "local merge: "), false, false
	}
	found, err := pinMergeHead(clone, branch)
	if err != nil {
		return "local refresh: activity branch " + branch + ": " + err.Error(), false, false
	}
	if !found {
		// Nothing cut the branch yet: addWorktree creates it off main's tip, which is current.
		return "", true, false
	}
	// main is already in the branch: nothing to bring in.
	if _, err := gitExec(cloneDir, exec.Command("git", "merge-base", "--is-ancestor", "HEAD", localMergeHeadRef)); err == nil {
		return "", true, false
	}
	if err := refuseBranchCheckedOut(leg.repoPath, plumbing.NewBranchReferenceName(branch)); err != nil {
		return "local refresh: " + err.Error(), false, false
	}
	if diag := mergeMainIntoPinnedHead(cloneDir, branch, leg.tidy); diag != "" {
		return diag, false, false
	}
	head, err := clone.Head()
	if err != nil {
		return "local refresh: read the refreshed tip: " + err.Error(), false, false
	}
	if err := clone.Storer.SetReference(plumbing.NewHashReference(localRefreshResultRef, head.Hash())); err != nil {
		return "local refresh: pin the refreshed tip: " + err.Error(), false, false
	}
	refspec := gitconfig.RefSpec(localRefreshResultRef + ":" + plumbing.NewBranchReferenceName(branch).String())
	err = clone.Push(&git.PushOptions{RemoteName: localMergeRemote, RefSpecs: []gitconfig.RefSpec{refspec}})
	switch {
	case err == nil, errors.Is(err, git.NoErrAlreadyUpToDate):
		return "", true, false
	case errors.Is(err, git.ErrNonFastForwardUpdate):
		return "local refresh: push of refreshed " + branch + " was refused: the branch moved", false, true
	default:
		return "local refresh: push of refreshed " + branch + " failed: " + err.Error(), false, false
	}
}

// mergeMainIntoPinnedHead checks the pinned branch tip out (detached) and merges main into
// it. A branch with no commits of its own simply takes main's tip; otherwise it is a real
// --no-ff merge, tidied as the merge tail tidies. "" is success; anything else is the refusal,
// and the clone is abandoned with nothing pushed.
func mergeMainIntoPinnedHead(cloneDir, branch string, tidy bool) string {
	mainRef := "refs/remotes/" + localMergeRemote + "/" + localMainBranch
	if _, err := gitExec(cloneDir, exec.Command("git", "merge-base", "--is-ancestor", localMergeHeadRef, "HEAD")); err == nil {
		// The branch holds nothing main lacks: its refreshed tip IS main's (HEAD is main).
		return ""
	}
	if out, err := gitExec(cloneDir, exec.Command("git", "checkout", "--quiet", "--detach", localMergeHeadRef)); err != nil {
		return "local refresh: check out " + branch + ": " + outputTail(out, 500)
	}
	if err := writeCloneScratch(cloneDir, localMergeMsgFile, "aiarch: refresh "+branch+" from "+localMainBranch+"\n"); err != nil {
		return "local refresh: stage the merge message: " + err.Error()
	}
	mergeOut, err := gitExec(cloneDir, exec.Command("git",
		"-c", "user.name=aiarch", "-c", "user.email="+jobCommitterEmail,
		"merge", "--no-ff", "-F", localMergeMsgFile, mainRef))
	if err != nil {
		if !strings.Contains(mergeOut, "CONFLICT") {
			_, _ = gitExec(cloneDir, exec.Command("git", "merge", "--abort"))
			return "local refresh: merge of " + localMainBranch + " into " + branch + " failed: " + outputTail(mergeOut, 500)
		}
		unmerged, _ := gitExec(cloneDir, exec.Command("git", "diff", "--name-only", "--diff-filter=U"))
		envDiag, resolved := resolveStateDocEnvelopeConflict(cloneDir)
		if !resolved {
			_, _ = gitExec(cloneDir, exec.Command("git", "merge", "--abort"))
			return "local refresh: merging " + localMainBranch + " into " + branch + " conflicts on " +
				strings.Join(nonEmptyLines(unmerged), ", ") + envDiag +
				"; nothing was pushed and the branch is as it was. Resolve it on the branch with main's landed work as the baseline, then retry"
		}
	}
	if !tidy {
		return ""
	}
	return canonicalizeMerge(cloneDir, localMainBranch+" into "+branch)
}

// canonicalizeMerge brings what a text merge cannot settle back to its canonical form: the merged
// module (tidyMergedModule) and the merged scenario test subject (regenerateMergedSubject). "" is
// success; anything else is the refusal, with nothing pushed.
func canonicalizeMerge(cloneDir, what string) string {
	if diag := tidyMergedModule(cloneDir, what); diag != "" {
		return diag
	}
	return regenerateMergedSubject(cloneDir, what)
}

// ---------------------------------------------------------------------------
// THE STATE DOCUMENT'S ENVELOPE IS NOT MERGEABLE TEXT (wedge #4).
//
// `.aiarch/state/project.json` carries the projectstate store's OWN bookkeeping
// inline in the document git merges: `version` (the optimistic-concurrency token
// every main-scoped CAS compares against) and `updatedAt` (the write timestamp).
// Within ONE activity the delivery rail writes its row/review ledger to main while
// the agent stages artifacts on activity/<id>, so BOTH refs advance those two lines
// away from the merge base — and a 3-way TEXT merge has nothing to pick. The result
// is `CONFLICT (content): .aiarch/state/project.json` every single time, for every
// activity whose walk dispatches work. The first paid todomvc run died exactly
// there: four artifacts drafted, reviewed and staged, then ten merge attempts burned
// in 1.4 seconds (123 ms apart — far too fast to be contention) and
// VarianceExhausted.
//
// This is NOT a contention problem and NOT a retry-bound shortfall: the two writers
// are on DIFFERENT refs, so there is no race to serialise and no number of attempts
// that helps. The fix is to stop submitting bookkeeping to a text merge.
//
// SIBLINGS DO NOT DISAGREE EITHER. A document is one file holding many activities' records,
// so siblings appending to the same array (testingState.checkRuns) or filing different
// contracts land on adjacent lines, and a text merge calls that a conflict. Git only knows
// lines; the document has structure. So the state document is merged structurally: objects
// key by key, id-carrying arrays by id.
//
// WHAT IT DOES NOT DO. It resolves ONLY when project.json is the sole conflicted path, and
// ONLY when all three stages are in the form the store's own encoder writes. A leaf changed
// differently on both sides, the same id added with different content, a conflict in any
// other file, or a stage it does not recognise all keep failing exactly as before: nothing
// is pushed and the branch survives. "Take main" would have been a one-line fix and would
// have silently discarded the agent's work.
//
// EARMARK. The GitHub PR venue merges through the host and has this same conflict shape;
// this resolver covers the local merge tail only.
// ---------------------------------------------------------------------------

// stateDocEnvelopeKeys are the top-level project.json members that are store
// bookkeeping rather than content.
var stateDocEnvelopeKeys = []string{"version", "updatedAt"}

// resolveStateDocEnvelopeConflict tries to finish a conflicted merge whose ONLY
// unmerged path is the state document, merging it structurally. It returns resolved=true
// having COMMITTED the merge in the clone (the caller then pushes), or
// resolved=false with a diagnostic SUFFIX explaining why it declined — the caller
// aborts and fails. Nothing is pushed from here.
func resolveStateDocEnvelopeConflict(cloneDir string) (diagnosticSuffix string, resolved bool) {
	if diag, only := stateDocIsTheOnlyConflict(cloneDir); !only {
		return diag, false
	}
	merged, diag, ok := mergeStateDocWithMainsEnvelope(cloneDir)
	if !ok {
		return diag, false
	}
	return commitResolvedStateDoc(cloneDir, merged)
}

// stateDocIsTheOnlyConflict reports whether the state document is the sole unmerged
// path. Anything else in conflict is not this resolver's business.
func stateDocIsTheOnlyConflict(cloneDir string) (diagnosticSuffix string, only bool) {
	unmerged, err := gitExec(cloneDir, exec.Command("git", "diff", "--name-only", "--diff-filter=U"))
	if err != nil {
		return " (could not list the unmerged paths)", false
	}
	paths := nonEmptyLines(unmerged)
	if len(paths) != 1 || paths[0] != localStateDocPath {
		return " (the conflict is not confined to " + localStateDocPath + ")", false
	}
	return "", true
}

// mergeStateDocWithMainsEnvelope is the structural 3-way merge of the state document:
// object members merge key by key, an array whose elements all carry an id merges as a
// set by id, and the envelope keeps MAIN's value. It returns the resolved document, or
// ok=false, naming what disagrees, when a value changed differently on both sides or a
// stage is not in the form the store's encoder writes.
func mergeStateDocWithMainsEnvelope(cloneDir string) (merged, diagnosticSuffix string, ok bool) {
	// The three merge stages: 1=base, 2=ours (main), 3=theirs (the activity branch).
	base, bok := stateDocStage(cloneDir, 1)
	ours, ook := stateDocStage(cloneDir, 2)
	theirs, tok := stateDocStage(cloneDir, 3)
	if !bok || !ook || !tok {
		return "", " (" + localStateDocPath + " has no common base — it was added on both sides)", false
	}
	resolved, conflicts, err := mergeStateDocStages(base, ours, theirs)
	if err != nil {
		return "", " (" + localStateDocPath + "'s envelope is not in the form the state store writes: " + err.Error() + ")", false
	}
	if len(conflicts) > 0 {
		return "", " (the conflict is in " + localStateDocPath + "'s CONTENT, not its envelope: " + summarizeConflicts(conflicts) + ")", false
	}
	return resolved, "", true
}

// summarizeConflicts names the first few conflicting document paths.
func summarizeConflicts(paths []string) string {
	const named = 5
	if len(paths) <= named {
		return strings.Join(paths, ", ")
	}
	return strings.Join(paths[:named], ", ") + fmt.Sprintf(" and %d more", len(paths)-named)
}

// mergeStateDocStages merges the three stages' text. A stage that does not print back to
// its own bytes was not written by the store's encoder (hand-edited, reformatted), and
// splicing into a document whose shape is unknown is exactly the kind of guess that loses
// state, so it is refused. version: main's token is the one every later main-scoped CAS
// compares against, and the branch's counter belongs to a different write sequence.
// updatedAt: main's stamp for the same reason, and because the branch's is routinely the
// zero time.
func mergeStateDocStages(base, ours, theirs string) (merged string, conflicts []string, err error) {
	baseDoc, err := parseStateDoc(base)
	if err != nil {
		return "", nil, fmt.Errorf("the base stage: %w", err)
	}
	oursDoc, err := parseStateDoc(ours)
	if err != nil {
		return "", nil, fmt.Errorf("main's stage: %w", err)
	}
	theirsDoc, err := parseStateDoc(theirs)
	if err != nil {
		return "", nil, fmt.Errorf("the branch's stage: %w", err)
	}
	for _, key := range stateDocEnvelopeKeys {
		mainValue := oursDoc.root.member(key)
		if mainValue == nil || baseDoc.root.member(key) == nil || theirsDoc.root.member(key) == nil {
			return "", nil, fmt.Errorf("a stage has no %s", key)
		}
		baseDoc.root.setMember(key, mainValue)
		theirsDoc.root.setMember(key, mainValue)
	}
	m := &stateDocMerge{}
	root := m.value("", baseDoc.root, oursDoc.root, theirsDoc.root)
	if len(m.conflicts) > 0 {
		return "", m.conflicts, nil
	}
	out := root.print() + oursDoc.trailer
	if !json.Valid([]byte(out)) {
		return "", nil, errors.New("the merge result is not valid JSON")
	}
	return out, nil, nil
}

// stateDocNode is one JSON value, its leaves kept as their exact source text so the merge
// never re-encodes what it did not change (the store's encoder has its own escaping).
type stateDocNode struct {
	kind stateDocKind
	keys []string        // an object's member names, as source text with their quotes
	kids []*stateDocNode // an object's member values, or an array's elements
	leaf string          // a string, number, bool or null, as source text
}

type stateDocKind int

const (
	stateDocLeaf stateDocKind = iota
	stateDocObject
	stateDocArray
)

// stateDocTree is a parsed document and the bytes after its root value.
type stateDocTree struct {
	root    *stateDocNode
	trailer string
}

// parseStateDoc parses a stage, refusing anything that does not print back to itself.
func parseStateDoc(doc string) (stateDocTree, error) {
	if !json.Valid([]byte(doc)) {
		return stateDocTree{}, errors.New("it is not valid JSON")
	}
	p := stateDocParser{s: doc}
	root, err := p.value()
	if err != nil {
		return stateDocTree{}, err
	}
	if root.kind != stateDocObject {
		return stateDocTree{}, errors.New("its root is not an object")
	}
	tree := stateDocTree{root: root, trailer: doc[p.i:]}
	if root.print()+tree.trailer != doc {
		return stateDocTree{}, errors.New("it is not in the encoder's indentation")
	}
	return tree, nil
}

// stateDocParser is a recursive-descent reader over text json.Valid already accepted, so
// it only has to find token boundaries.
type stateDocParser struct {
	s string
	i int
}

func (p *stateDocParser) skipSpace() {
	for p.i < len(p.s) && strings.IndexByte(" \t\r\n", p.s[p.i]) >= 0 {
		p.i++
	}
}

func (p *stateDocParser) value() (*stateDocNode, error) {
	p.skipSpace()
	switch p.s[p.i] {
	case '{':
		return p.object()
	case '[':
		return p.array()
	case '"':
		return &stateDocNode{leaf: p.str()}, nil
	}
	start := p.i
	for p.i < len(p.s) && strings.IndexByte(",]} \t\r\n", p.s[p.i]) < 0 {
		p.i++
	}
	return &stateDocNode{leaf: p.s[start:p.i]}, nil
}

// str consumes one string token and returns it with its quotes.
func (p *stateDocParser) str() string {
	start := p.i
	for p.i++; p.s[p.i] != '"'; p.i++ {
		if p.s[p.i] == '\\' {
			p.i++
		}
	}
	p.i++
	return p.s[start:p.i]
}

func (p *stateDocParser) object() (*stateDocNode, error) {
	n := &stateDocNode{kind: stateDocObject}
	seen := map[string]bool{}
	p.i++ // {
	for {
		p.skipSpace()
		switch p.s[p.i] {
		case '}':
			p.i++
			return n, nil
		case ',':
			p.i++
			continue
		}
		key := p.str()
		if seen[key] {
			return nil, fmt.Errorf("member %s appears twice", key)
		}
		seen[key] = true
		p.skipSpace()
		p.i++ // :
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		n.keys, n.kids = append(n.keys, key), append(n.kids, v)
	}
}

func (p *stateDocParser) array() (*stateDocNode, error) {
	n := &stateDocNode{kind: stateDocArray}
	p.i++ // [
	for {
		p.skipSpace()
		switch p.s[p.i] {
		case ']':
			p.i++
			return n, nil
		case ',':
			p.i++
			continue
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		n.kids = append(n.kids, v)
	}
}

// print writes the node the way json.MarshalIndent(doc, "", "  ") lays it out.
func (n *stateDocNode) print() string {
	var b strings.Builder
	n.write(&b, "")
	return b.String()
}

func (n *stateDocNode) write(b *strings.Builder, indent string) {
	if n.kind == stateDocLeaf {
		b.WriteString(n.leaf)
		return
	}
	open, closing := "{", "}"
	if n.kind == stateDocArray {
		open, closing = "[", "]"
	}
	b.WriteString(open)
	inner := indent + "  "
	for i, kid := range n.kids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("\n" + inner)
		if n.kind == stateDocObject {
			b.WriteString(n.keys[i] + ": ")
		}
		kid.write(b, inner)
	}
	if len(n.kids) > 0 {
		b.WriteString("\n" + indent)
	}
	b.WriteString(closing)
}

// member is the value of an object member named name (without quotes), or nil.
func (n *stateDocNode) member(name string) *stateDocNode {
	if n == nil || n.kind != stateDocObject {
		return nil
	}
	if i := slices.Index(n.keys, `"`+name+`"`); i >= 0 {
		return n.kids[i]
	}
	return nil
}

// setMember replaces an existing object member's value.
func (n *stateDocNode) setMember(name string, v *stateDocNode) {
	if i := slices.Index(n.keys, `"`+name+`"`); i >= 0 {
		n.kids[i] = v
	}
}

// id is an array element's identity: its id member, when that is a string.
func (n *stateDocNode) id() (string, bool) {
	v := n.member("id")
	if v == nil || v.kind != stateDocLeaf || !strings.HasPrefix(v.leaf, `"`) {
		return "", false
	}
	return v.leaf, true
}

func stateDocEqual(a, b *stateDocNode) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.kind == b.kind && a.leaf == b.leaf && slices.Equal(a.keys, b.keys) &&
		slices.EqualFunc(a.kids, b.kids, stateDocEqual)
}

// stateDocMerge collects the document paths that changed differently on both sides.
type stateDocMerge struct {
	conflicts []string
}

// value merges one value; a nil node is an absent one, so a deletion on one side against
// an unchanged other is honoured and a deletion against a change is a conflict.
func (m *stateDocMerge) value(path string, base, ours, theirs *stateDocNode) *stateDocNode {
	switch {
	case stateDocEqual(ours, theirs), stateDocEqual(base, theirs):
		return ours
	case stateDocEqual(base, ours):
		return theirs
	case ours == nil || theirs == nil || ours.kind != theirs.kind:
	case ours.kind == stateDocObject && stateDocMergeableBase(base, stateDocObject):
		return m.object(path, base, ours, theirs)
	case ours.kind == stateDocArray && stateDocMergeableBase(base, stateDocArray) && stateDocIdentified(base, ours, theirs):
		return m.array(path, base, ours, theirs)
	}
	m.conflicts = append(m.conflicts, stateDocPathLabel(path))
	return ours
}

func stateDocPathLabel(path string) string {
	if path == "" {
		return "the document"
	}
	return strings.TrimPrefix(path, ".")
}

// stateDocMergeableBase reports whether base can stand under two values of kind: the same
// kind, or nothing yet (absent, or the null an unset pointer encodes to).
func stateDocMergeableBase(base *stateDocNode, kind stateDocKind) bool {
	return base == nil || base.kind == kind || (base.kind == stateDocLeaf && base.leaf == "null")
}

// stateDocIdentified reports whether every element of every given array carries a unique id.
func stateDocIdentified(arrays ...*stateDocNode) bool {
	for _, a := range arrays {
		if a == nil || a.kind != stateDocArray {
			continue
		}
		seen := map[string]bool{}
		for _, e := range a.kids {
			id, ok := e.id()
			if !ok || seen[id] {
				return false
			}
			seen[id] = true
		}
	}
	return true
}

// object merges key by key, keeping main's order. A key only the branch has takes its
// sorted place in a map (every map the encoder writes is sorted) and otherwise follows
// its predecessor on the branch, which keeps a struct's field order.
func (m *stateDocMerge) object(path string, base, ours, theirs *stateDocNode) *stateDocNode {
	out := &stateDocNode{kind: stateDocObject}
	for i, key := range ours.keys {
		name := stateDocKeyName(key)
		if v := m.value(path+"."+name, base.member(name), ours.kids[i], theirs.member(name)); v != nil {
			out.keys, out.kids = append(out.keys, key), append(out.kids, v)
		}
	}
	sorted := slices.IsSorted(ours.keys) && slices.IsSorted(theirs.keys)
	for i, key := range theirs.keys {
		if slices.Contains(ours.keys, key) {
			continue
		}
		name := stateDocKeyName(key)
		if v := m.value(path+"."+name, base.member(name), nil, theirs.kids[i]); v != nil {
			out.insert(key, v, stateDocInsertAt(out.keys, theirs.keys[:i], key, sorted))
		}
	}
	return out
}

// stateDocKeyName is a member's source text without its quotes.
func stateDocKeyName(key string) string {
	return key[1 : len(key)-1]
}

// stateDocInsertAt is where a key new to out goes.
func stateDocInsertAt(keys, predecessors []string, key string, sorted bool) int {
	if sorted {
		at, _ := slices.BinarySearch(keys, key)
		return at
	}
	for i := len(predecessors) - 1; i >= 0; i-- {
		if at := slices.Index(keys, predecessors[i]); at >= 0 {
			return at + 1
		}
	}
	return 0
}

func (n *stateDocNode) insert(key string, v *stateDocNode, at int) {
	n.keys = slices.Insert(n.keys, at, key)
	n.kids = slices.Insert(n.kids, at, v)
}

// array merges id-carrying elements as a set by id, keeping main's order and appending the
// branch's new elements in its order. Two sides adding one id with different content is a
// conflict; an element both sides inherited merges member by member, so only a leaf changed
// differently on both is.
func (m *stateDocMerge) array(path string, base, ours, theirs *stateDocNode) *stateDocNode {
	baseByID, theirsByID := stateDocElements(base), stateDocElements(theirs)
	inOurs := map[string]bool{}
	out := &stateDocNode{kind: stateDocArray}
	for _, e := range ours.kids {
		id, _ := e.id()
		inOurs[id] = true
		if v := m.element(path, id, baseByID[id], e, theirsByID[id]); v != nil {
			out.kids = append(out.kids, v)
		}
	}
	for _, e := range theirs.kids {
		id, _ := e.id()
		if inOurs[id] {
			continue
		}
		if v := m.element(path, id, baseByID[id], nil, e); v != nil {
			out.kids = append(out.kids, v)
		}
	}
	return out
}

func (m *stateDocMerge) element(path, id string, base, ours, theirs *stateDocNode) *stateDocNode {
	label := path + "[" + strings.Trim(id, `"`) + "]"
	if base == nil && ours != nil && theirs != nil && !stateDocEqual(ours, theirs) {
		m.conflicts = append(m.conflicts, stateDocPathLabel(label))
		return ours
	}
	return m.value(label, base, ours, theirs)
}

// stateDocElements indexes an id-carrying array by id; nil and null index to nothing.
func stateDocElements(a *stateDocNode) map[string]*stateDocNode {
	out := map[string]*stateDocNode{}
	if a == nil || a.kind != stateDocArray {
		return out
	}
	for _, e := range a.kids {
		id, _ := e.id()
		out[id] = e
	}
	return out
}

// commitResolvedStateDoc lands the resolved document as the merge commit. The write
// goes through git's own plumbing — hash-object stages a blob from stdin, update-index
// --index-info (also stdin) puts a resolved stage-0 entry for the path, which replaces
// its three conflict stages — so the commit is built from the index git itself
// maintains rather than from a file this process edits inside the clone's working tree.
func commitResolvedStateDoc(cloneDir, merged string) (diagnosticSuffix string, resolved bool) {
	hash := exec.Command("git", "hash-object", "-w", "--stdin")
	hash.Stdin = strings.NewReader(merged)
	sha, herr := gitExec(cloneDir, hash)
	if herr != nil {
		return " (could not hash the resolved " + localStateDocPath + ": " + outputTail(sha, 200) + ")", false
	}
	update := exec.Command("git", "update-index", "--index-info")
	update.Stdin = strings.NewReader("100644 " + strings.TrimSpace(sha) + "\t" + localStateDocPath + "\n")
	if out, uerr := gitExec(cloneDir, update); uerr != nil {
		return " (could not resolve " + localStateDocPath + " in the index: " + outputTail(out, 200) + ")", false
	}
	// --no-edit reuses the MERGE_MSG the conflicted `merge -F` already wrote, so the
	// landed commit is the same two-parent "aiarch: merge <branch>" the clean path
	// produces.
	if out, cerr := gitExec(cloneDir, exec.Command("git",
		"-c", "user.name=aiarch", "-c", "user.email="+jobCommitterEmail,
		"commit", "--no-edit")); cerr != nil {
		return " (could not commit the resolved merge: " + outputTail(out, 200) + ")", false
	}
	return "", true
}

// stateDocStage reads one merge stage of the state document out of the index
// (1=base, 2=ours, 3=theirs).
func stateDocStage(cloneDir string, stage int) (string, bool) {
	var show *exec.Cmd
	switch stage {
	case 1:
		show = exec.Command("git", "show", ":1:"+localStateDocPath)
	case 2:
		show = exec.Command("git", "show", ":2:"+localStateDocPath)
	case 3:
		show = exec.Command("git", "show", ":3:"+localStateDocPath)
	default:
		return "", false
	}
	out, err := gitExec(cloneDir, show)
	if err != nil {
		return "", false
	}
	return out, true
}

// nonEmptyLines splits git's line-oriented output, dropping blanks.
func nonEmptyLines(out string) []string {
	var got []string
	for l := range strings.SplitSeq(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			got = append(got, l)
		}
	}
	return got
}

// gitExec runs one git invocation in dir and returns its combined output, wrapped into
// the error on failure for a debuggable diagnostic. Every invocation's argv is fixed at
// its call site (see the git plumbing block's header): the caller builds the
// *exec.Cmd, this only places and runs it.
func gitExec(dir string, cmd *exec.Cmd) (string, error) {
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", strings.Join(cmd.Args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// ---------------------------------------------------------------------------
// --mcp-config authoring — the SAME envelope shape aiarch-construct.yml's "Write
// the aiarch-state MCP config" step emits, over the SAME AIARCH_* env vocabulary
// cmd/aiarch-state-mcp/session.go reads.
// ---------------------------------------------------------------------------

// mcpServerConfigJSON / mcpConfigFileJSON mirror the minimal shape `claude
// --mcp-config` expects: {"mcpServers": {"<name>": {"command": ..., "env": {...}}}}.
type mcpServerConfigJSON struct {
	Command string            `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
}

type mcpConfigFileJSON struct {
	MCPServers map[string]mcpServerConfigJSON `json:"mcpServers"`
}

// writeStateMCPConfig writes the ephemeral --mcp-config file OUTSIDE the worktree
// (in dir, dispatch's parentDir, at the fixed name claudeCommand reads) so an agent
// running `git add -A` inside the worktree can never accidentally pick it up. rig is
// the SAME fixed AIARCH_* envelope dispatch also stamps on claude's own process
// env (claudeSubprocessEnv), mirroring the seated workflow's MCP-config env for
// whichever arm built it:
//   - CONSTRUCT (aiarch-construct.yml): AIARCH_JOB_MODE=construct + AIARCH_COMPONENT_ID/
//     AIARCH_ACTIVITY_ID from the dispatch (constructDispatchPlan).
//   - DESIGN (aiarch-design.yml): AIARCH_JOB_MODE=<draft|critique|answer> +
//     AIARCH_ARTIFACT_KIND (designDispatchPlan).
//
// Both carry AIARCH_PROJECT_ID + AIARCH_TARGET_BRANCH (the branch this realisation just
// checked out) and AIARCH_STATE_ROOT pointed at the worktree (workDir) so
// cmd/aiarch-state-mcp reads/writes the SAME .aiarch/state/project.json claude's own git
// commits land next to.
func writeStateMCPConfig(dir, stateMCPBin string, rig map[string]string) error {
	cfg := mcpConfigFileJSON{MCPServers: map[string]mcpServerConfigJSON{
		"aiarch-state": {
			Command: stateMCPBin,
			Env:     rig,
		},
	}}
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "localexec: marshal mcp config")
	}
	if err := writeBesideWorktree(dir, claudeMCPConfigFile, body); err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "localexec: write mcp config file")
	}
	return nil
}

// ---------------------------------------------------------------------------
// THE WRITE-REFUSAL CHANNEL, the venue half. The agent's aiarch-state session appends each state
// write the Method write gate refuses to a sidecar file, one WriteRefused JSON line per refusal, at
// the path the dispatch stamps in AIARCH_REFUSALS_FILE; the run reads it after the agent and turns it
// into the failed run's typed cause and the sentence its diagnostic carries. Without the channel a
// refusal reached supervision only inside the agent's own prose, and ten attempts that could not
// succeed were each classified agentGaveUp.
// ---------------------------------------------------------------------------

// rigRefusalsKey is the dispatch's env name for the refusals sidecar; refusalsFileName its file in the
// run's parent dir, which sits outside the worktree and is removed with the run.
const (
	rigRefusalsKey   = "AIARCH_REFUSALS_FILE"
	refusalsFileName = "write-refusals.jsonl"
)

// rigFillStoreKey is the dispatch's env name for the branch's fill store (fillStorePath); seededFillDir
// the worktree dir the stp writes its fills in (aiarch-state-mcp's fillpath.go), which seedFills fills
// from the store.
const (
	rigFillStoreKey = "AIARCH_FILL_STORE"
	seededFillDir   = ".aiarch/fill"
	// maxSeededFill bounds one seeded fill: a plan form runs to hundreds of KB, never this.
	maxSeededFill = 16 << 20
)

// fillStorePath is the fill store of branch (RUN-050 F6): under the shared repo's git dir, so it
// outlives every worktree of the branch and is never part of a commit, one per activity branch. The
// state session keeps the latest fill each plan verb was offered there, one file per plan key, and
// drops it once the plan records; the next dispatch on the branch seeds its worktree from it.
func fillStorePath(gitDir, branch string) string {
	return filepath.Join(gitDir, "aiarch-fill", url.PathEscape(branch))
}

// seedFills copies every fill the store keeps into the worktree's fill dir, leaving a file the
// branch already holds there alone. Only plain *.json files are seeded: the store sits in the git dir,
// which the agent's sandbox may write, so a link planted there is never followed. Nor is one in the
// worktree: the branch is the agent's to write, so a committed link at .aiarch or .aiarch/fill (or a
// file there) means no seeding at all, and every write goes through an os.Root of the worktree with
// O_EXCL, which neither follows a link at the file's name nor replaces a file.
func seedFills(store, workDir string) error {
	entries, err := os.ReadDir(store)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if ok, err := plainDirIn(root, seededFillDir); err != nil || !ok {
		return err
	}
	for _, e := range entries {
		if err := seedFill(root, store, e); err != nil {
			return err
		}
	}
	return nil
}

// seedFill is seedFills for one store entry: a plain *.json file under maxSeededFill, written new
// into the worktree's fill dir through root, or skipped.
func seedFill(root *os.Root, store string, e os.DirEntry) error {
	name := e.Name()
	if !e.Type().IsRegular() || strings.HasPrefix(name, ".") || filepath.Ext(name) != ".json" {
		return nil
	}
	info, err := e.Info()
	if err != nil || info.Size() > maxSeededFill {
		return nil
	}
	b, err := readFileInDir(store, name)
	if err != nil {
		return err
	}
	f, err := root.OpenFile(path.Join(seededFillDir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	return errors.Join(werr, f.Close())
}

// plainDirIn makes rel (slash-separated) a directory inside root, one component at a time, and
// reports false when a component already exists as anything but a plain directory (a link above all):
// the caller then writes nothing there.
func plainDirIn(root *os.Root, rel string) (bool, error) {
	cur := ""
	for _, part := range strings.Split(rel, "/") {
		cur = path.Join(cur, part)
		info, err := root.Lstat(cur)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := root.Mkdir(cur, 0o750); err != nil {
				return false, err
			}
		case err != nil:
			return false, err
		case !info.IsDir():
			return false, nil
		}
	}
	return true, nil
}

// maxRefusalLine bounds one sidecar line: a refusal of every rule of a large state is still one line.
const maxRefusalLine = 16 << 20

// refusalsPath is where the run whose parent dir is parentDir keeps its refusals.
func refusalsPath(parentDir string) string { return filepath.Join(parentDir, refusalsFileName) }

// readWriteRefusals is every refusal the run's sessions recorded, folded into one cause: the first
// refusal's verb and every finding in the order recorded, a finding a later refusal repeats (the
// agent tried the same write again) named once. Nil when the sidecar is absent, empty or holds no
// finding. A line that is not a refusal is skipped: the sidecar is evidence, and one bad line must
// not hide the rest.
func readWriteRefusals(path string) *WriteRefused {
	raw, err := readFileInDir(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return nil
	}
	var out WriteRefused
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), maxRefusalLine)
	for sc.Scan() {
		var line WriteRefused
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue
		}
		if out.Verb == "" {
			out.Verb = line.Verb
		}
		for _, f := range line.Findings {
			if !slices.Contains(out.Findings, f) {
				out.Findings = append(out.Findings, f)
			}
		}
	}
	if len(out.Findings) == 0 {
		return nil
	}
	return &out
}

// refusalSuffix is what a failed run's diagnostic gains for its refusals: "" unless the agent itself
// failed after a write was refused, else the refusal's sentence behind its separator.
func refusalSuffix(agentFailed bool, wr *WriteRefused) string {
	if !agentFailed || wr == nil {
		return ""
	}
	return "; " + refusalDiagnostic(wr)
}

// refusalDiagnostic is the sentence a failed run's diagnostic carries for its refusals: the rule ids,
// then the first finding's message, so an operator reads what refused the write without opening the
// agent's trace.
func refusalDiagnostic(wr *WriteRefused) string {
	if wr == nil || len(wr.Findings) == 0 {
		return ""
	}
	ids := make([]string, 0, len(wr.Findings))
	for _, f := range wr.Findings {
		if !slices.Contains(ids, f.RuleID) {
			ids = append(ids, f.RuleID)
		}
	}
	return fmt.Sprintf("the Method write gate refused the agent's %s write (%s): %s",
		wr.Verb, strings.Join(ids, ", "), wr.Findings[0].Message)
}
