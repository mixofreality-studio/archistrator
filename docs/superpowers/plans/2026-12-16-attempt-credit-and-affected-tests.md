# Attempt Credit at a Green Tip, and the Test Cache for Scenario Runs: Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** (1) A construction attempt is credited when the branch carries net work since the task's base AND a fresh gate is green at exactly the current tip SHA, whichever attempt made the commit and whether or not the run timed out. (2) The agent's in-loop `run_checks` lets the Go test cache serve scenario batches; the gate stays uncached, because no cache it could use is out of reach of the code it judges (Task 3 records the evidence).

**Architecture:** Founder Task 1 is split by layer. The agentic-job ResourceAccess reports FACTS on the observation (a new `WorkFacts` on `PipelineObservation`). The delivery Manager DECIDES credit from those facts in one pure function. It keeps the task base in workflow state and records it on the attempt ledger (`TaskAttempt.baseSha`) so a resumed run reloads it. The test set is unchanged. Only the in-session check runner drops `-count=1`, and it learns to read a cached batch's verdicts from the replayed `go test -json` stream.

**Tech Stack:** Go 1.26 (GOWORK=off, pinned platform framework-go v0.70.0, framework-go-scenariohost v0.25.0), Temporal workflow code (GetVersion fences), local git executor, modelgen contract codegen from `.aiarch/state/project.json`.

**Spec:** Founder-approved scope in the dispatches of 2026-12-16 and 2026-12-17: credit at a green tip (founder Task 1), and the test cache (founder Task 3). Founder Task 2 (callers' scenarios) is dropped, and the test set stays exactly as it is today.

## Global Constraints

- Every go command runs with `GOWORK=off`. Read platform code from the pinned module (`~/go/pkg/mod/github.com/mixofreality-studio/archistrator-platform/framework-go@v0.70.0`), not the `archistrator-platform` checkout, which is on another branch.
- Never weaken a gate. Add no waivers and no `//nolint`.
- Commit only on `bench-fixes`. No push, no tag. Every task ends with a commit made with `git -c user.name="David Marne" -c user.email=davemarne@gmail.com commit`, and its message ends with:
  ```
  Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>
  Claude-Session: https://claude.ai/code/session_01WNRKaxxwwFbr7Wkwk4GByH
  ```
- Contracts are owned by `.aiarch/state/project.json` `.serviceContracts.<key>.$defs`. Edit the schema there, then run `make gen-models gen-internal-tools` from `server/`. Never hand-edit `contract.gen.go`, `fake.gen.go` or `toolcatalog.gen.go`.
- Workflow decisions that change history go behind `workflow.GetVersion(ctx, changeCreditGreenTip, workflow.DefaultVersion, 1)`.
- These tests are red before this work starts. Do not count them as regressions:
  - `cmd/aiarch-state-mcp` (about 11): TestAdmitTier2_OwnProjectPasses, TestFixtureDesignsAreAtTheirFixpoint, TestPlanWrite_WaivedRuleIsStillRefused, TestAdmitTier1_OwnProjectAdmitsUnderItsOwnModuleDocuments, TestOwnProject_PlansDecodeAsFills, TestRig_FreshSystemReachesRecordServiceContract, TestRun010ManagerRecordKeepsTheLabelsResolved, TestRun011ManagerRecordDerivesDepsFromTheSystem, TestRecordServiceContractRefusesADepTheSystemDoesNotDraw, TestRun011ManagerGeneratesAndCompiles, TestAcceptanceJob_RedRunHoldsAndNamesTheRoute;
  - `cmd/migrate-activity-execution`: 6;
  - `cmd/server`: 1;
  - `internal`: TestCheckIdentity_SingleJoin, TestEditScope_ConstructionExcludesUitests.
- The full `cmd/aiarch-state-mcp` suite takes about 56 minutes. Verify with the focused `-run` commands each task names, plus `make method-check` and `golangci-lint run` on the touched packages.

## Decisions

1. **The base is per TASK (decided by the founder).** It is the activity-branch tip when the task's FIRST attempt created its worktree, before the job's generated-output commit. A per-activity base would count an earlier task's commits (for example the test plan) as this task's work.
2. **Work = `NetWorkSinceBase || AdvancedThisRun`.** `AdvancedThisRun` is today's success condition, so no run that succeeds today stops succeeding. The only new failure is a tip the gate did not judge.
3. **Net work counts paths, attributed to non-venue commits.** A path counts when all three hold: it differs between the base and the tip; it differs between merge-base(main, tip) and the tip, so content merged in from main is dropped; and some non-merge commit touched it whose committer is not a venue identity (`aiarch@local` for the job's generated output and regenerations, `checks@aiarch.invalid` for the CheckRun record). Paths in the spec's `Generated` list never count. An agent that forges a venue identity only loses credit, which is the safe direction.
4. **The ResourceAccess does not re-gate in place.** If the tip it reads after the gate is not the commit the gate judged (or the gate's own record on top of it), the Manager does not credit. The redispatch's gate is the fresh gate at the new tip.
5. **A run with workspace repos is reported unattested.** The gate verdict is not pinned to each workspace repo's SHA, so the Manager keeps today's phase for such runs.
6. **The cloud (GitHub) arm is unchanged (decided by the founder).** It only ignores the new dispatch input. See Known Gaps.
7. **The gate keeps `-count=1`.** Task 3 shows that condition (b) of the founder's design does not hold. Only the in-session `run_checks` drops the flag.

## Review Focus

1. **A refresh merge from main between attempts** must not read as work. The Task 1 test `TestWorkFacts_ARefreshFromMainIsNotWork` covers it.
2. **The job's generated-output commit and the gate's CheckRun record** must not read as work. Covered by `TestWorkFacts_NoWorkSinceBase`.
3. **A recorded base that is no longer an ancestor of the tip** (the branch was reset) must make the facts unattested, so today's rule applies. Covered by `TestWorkFacts_ABaseThatIsNotAnAncestorIsUnattested`.
4. **A cache hit on an in-session scenario batch** writes no `results.json` index entry, and the runner prunes the index before every batch (checks.go:1123-1125). Read naively, a hit is "no verdict", which is red. Covered by `TestScenarioBatch_ACachedBatchReadsItsVerdictsFromTheStream`.
5. **A batch whose package launches the composed app** (a machine client) must never take a cached verdict. That app is built by a `go run` subprocess, and the test cache does not see that subprocess's inputs. Covered by `TestScenarioBatch_ALaunchingContractStaysUncached`.

Known residual, not tested: the agent's subprocess is not in its own process group. A process the agent backgrounded could commit after the ResourceAccess reads the tip. This hole exists today; the next dispatch's gate judges such a commit.

---

### Task 1: The agentic-job ResourceAccess reports work facts (founder Task 1, part A)

**Files:**
- Modify: `.aiarch/state/project.json`: `.serviceContracts.agenticJobAccess.$defs`. Add `WorkFacts` and `GateFacts`, and add the property `Work` to `PipelineObservation` (beside `GateFailures`, ~line 18714).
- Regenerate: `server/internal/resourceaccess/agenticjob/contract.gen.go`, `fake/fake.gen.go`, `server/internal/resourceaccess/projectstate/toolcatalog.gen.go` if it changes.
- Modify: `server/internal/resourceaccess/agenticjob/agenticjobaccess.go`:
  - the dispatch input constants (~:2220);
  - local `SubmitAgenticJob` (~:1781-1845);
  - `dispatch` (~:2306-2340);
  - `completionScope` (~:2480);
  - `gateVerdict` and `runGates` (~:3474-3560);
  - `recordCheckRun` and `commitCheckRun` (~:4196-4255);
  - `awaitCompletion` (~:5220-5370);
  - the `localRun` record;
  - local `ObserveAgenticJob` (~:5430);
  - GitHub `SubmitAgenticJob` (~:284-330).
- Test: create `server/cmd/aiarch-state-mcp/workfacts_venue_test.go`. Extend `fakeClaude` in `failurecause_test.go`.

**Interfaces:**
- Produces (generated from the schema; property names camelCase with `x-go-name` for the SHA fields):
  ```go
  type GateFacts struct {
      Green     bool   `json:"green"`     // the gate ran to a verdict and every gate (edit scope, regeneration, checks, record) passed
      HeadSHA   string `json:"headSha"`   // the commit the checks judged (after any regeneration commit)
      RecordSHA string `json:"recordSha"` // the gate's CheckRun record commit on top of HeadSHA; "" when it committed none
  }
  type WorkFacts struct {
      Attested         bool       `json:"attested"`
      UnattestedReason string     `json:"unattestedReason"`
      AdvancedThisRun  bool       `json:"advancedThisRun"`
      TimedOut         bool       `json:"timedOut"`
      BaseSHA          string     `json:"baseSha"`   // the base net work is measured from
      TipSHA           string     `json:"tipSha"`    // the activity branch tip read after the gate
      NetWorkSinceBase bool       `json:"netWorkSinceBase"`
      NetWorkPaths     []string   `json:"netWorkPaths"` // sorted, at most 50
      Gate             *GateFacts `json:"gate,omitempty"`
  }
  // PipelineObservation gains: Work *WorkFacts `json:"Work,omitempty"`
  const DispatchInputTaskBaseSHA = "task_base_sha" // exported, beside DispatchInputJobKey
  ```
- `Work` is set only on a terminal observation of a LOCAL agent run that had gates (`awaitCompletion`). It is nil for answer, merge, refresh and job runs, and for every GitHub-arm observation.

- [ ] **Step 1: Extend the fake agent.** In `failurecause_test.go`, add two fields to `fakeClaude`:
  - `touchState bool`: append one `"\n"` to `.aiarch/state/project.json`, then `git add` and commit it as `agent <agent@example.com>`. The file stays valid JSON, so `rule:project` stays green.
  - `sleepSec int`: run `sleep N` after any commit and before printing the stream.

- [ ] **Step 2: Write the failing venue tests** in `workfacts_venue_test.go`. Use the srs task over `bornRepo(t, freshState(t))`. Add a helper `submitSRSWith(t, access, repo, n int, extra map[string]string) agenticjob.PipelineObservation`, which is `submitSRSAttempt` plus extra dispatch inputs. In every test, `tip := inRepo(t, repo, "git", "rev-parse", "activity/"+freshActivity)`.
  - `TestWorkFacts_CommitThenTimeoutIsGreenAtTheTip`. Setup: `fakeClaude{touchState: true, sleepSec: 120, stdout: streamReached}`, access built with runTimeout `20*time.Second`. Assert:
    - `Phase == PhaseFailed` and `Diagnostic` contains `"timed out"` (the ResourceAccess reports the run honestly);
    - `Work.Attested`, `Work.TimedOut`, `Work.AdvancedThisRun` and `Work.NetWorkSinceBase` are all true;
    - `Work.NetWorkPaths` contains `.aiarch/state/project.json`;
    - `Work.Gate.Green`;
    - `Work.TipSHA == tip`;
    - `Work.TipSHA` is `Gate.HeadSHA` or `Gate.RecordSHA`;
    - when `RecordSHA != ""`, `git rev-parse RecordSHA^` equals `HeadSHA`.
  - `TestWorkFacts_TimeoutRedIsRed`: `fakeClaude{breakState: true, sleepSec: 120}`, 20s timeout. Assert `Work.Attested`, `Work.TimedOut`, and `!Work.Gate.Green`.
  - `TestWorkFacts_EarlierWorkCountsWithoutANewCommit`:
    - Attempt 1 uses `touchState` and exits 0. Assert `PhaseSucceeded`; keep `b := obs1.Work.BaseSHA`.
    - Attempt 2: the agent does nothing; submit with `{"task_base_sha": b}`.
    - Assert `Diagnostic` contains `"produced no commits on the target branch"`, `!AdvancedThisRun`, `NetWorkSinceBase`, `BaseSHA == b`, `Gate.Green`, and `TipSHA == tip`.
  - `TestWorkFacts_NoWorkSinceBase`: one attempt that does nothing. Assert `Attested`, `!AdvancedThisRun`, `!NetWorkSinceBase` and `len(NetWorkPaths) == 0`. The job's generated commit and the record do not count.
  - `TestWorkFacts_ARefreshFromMainIsNotWork`:
    - Attempt 1 does nothing.
    - Main moves and is refreshed in, as `TestAgenticJob_FingerprintIgnoresARefreshFromMain` does.
    - Attempt 2 does nothing, submitted with attempt 1's `BaseSHA`.
    - Assert `!NetWorkSinceBase`, and `NetWorkPaths` does not contain `docs/unrelated-main-change.md`.
  - `TestWorkFacts_ABaseThatIsNotAnAncestorIsUnattested`: submit with `task_base_sha` set to a new commit on `main` that the branch lacks. Assert `!Attested` and `UnattestedReason` contains `"not an ancestor"`.
  - `TestSubmit_MalformedTaskBaseIsContractMisuse`: `{"task_base_sha": "zz"}`. Assert that `SubmitAgenticJob` returns an error and `fwra.KindOf(err) == fwra.ContractMisuse` (or the package's equivalent kind check).
  - `TestAgenticJob_GitHubDropsTheTaskBase`: on the fake GitHub server of `failurecause_test.go`, capture the workflow_dispatch request body on the dispatches endpoint. Assert that its `inputs` has no `task_base_sha` and still has `task_id`.

- [ ] **Step 3: Run the tests to verify they fail.**
  Run: `cd server && GOWORK=off go test ./cmd/aiarch-state-mcp/ -run 'TestWorkFacts_|TestSubmit_MalformedTaskBase|TestAgenticJob_GitHubDropsTheTaskBase' -count=1 -timeout 40m`
  Expected: build failure, `obs.Work undefined`.

- [ ] **Step 4: Add the contract.** Add `GateFacts` and `WorkFacts` to `agenticJobAccess.$defs`, with `additionalProperties: false`. Every field is required except `gate`, and `netWorkPaths` is `["null","array"]`. Give each a one-line description taken from the Interfaces block. Add `"Work": {"$ref": "#/$defs/WorkFacts", "description": "What the run left on the activity branch and what the gate found at its tip: facts only; the Manager decides credit. Absent where the venue cannot attest them."}` to `PipelineObservation`. Then run `cd server && make gen-models gen-internal-tools`.

- [ ] **Step 5: Carry the base in.**
  - Add `DispatchInputTaskBaseSHA`.
  - In local `SubmitAgenticJob`'s construct path, read it trimmed. If it is non-empty and fails `gateCommitShape`, return `fwra.New(fwra.ContractMisuse, `SubmitAgenticJob: DispatchInputs["task_base_sha"] is not a full commit SHA`)`.
  - Carry it on the dispatch plan into `completionScope.taskBase`.
  - In `dispatch`, before `beforeSHA = gate.baseOr(beforeSHA)`, keep `worktreeBase := beforeSHA` and put it on `completionScope.worktreeBase`.

- [ ] **Step 6: Make the gate say what it judged.**
  - Add `ran bool; headSHA, recordSHA string` to `gateVerdict`.
  - `runGates` sets `ran = true` once `freshGate` succeeds, and `headSHA` to the post-`runRegenerations` head.
  - `commitCheckRun` returns whether it committed.
  - `recordCheckRun` returns the gate worktree's `HEAD` after a commit it made, alongside its existing reason.
  - `runGates` stores that SHA in `recordSHA`.
  - Add `func (v gateVerdict) green() bool { return v.ran && v.failure() == "" }`.

- [ ] **Step 7: Compute the facts.** Add `func (a *localExecAccess) workFacts(scope completionScope, advanced, timedOut bool, revErr error, verdict gateVerdict) *WorkFacts`. Call it in `awaitCompletion` after `runGates` and BEFORE `removeWorktree`, and store the result on `run.work`. In order:
  - Return nil when `scope.gate == nil`.
  - Always fill `AdvancedThisRun` and `TimedOut`.
  - Return unattested with a reason when any of these holds:
    - `revErr != nil`;
    - `len(scope.workspaces) > 0` (reason: `"the run edits workspace repos; the gate's verdict is not pinned to their SHAs"`);
    - the tip, re-read under `gitMu` with `revParseBranch`, cannot be read;
    - `git merge-base --is-ancestor base tip` fails (reason: `"the task base <base> is not an ancestor of the branch tip <tip>"`).
  - Otherwise:
    - `base` is `scope.taskBase`, or `scope.worktreeBase` when that is empty;
    - fill `BaseSHA`, `TipSHA` and `Gate` (`Green: verdict.green()`, `HeadSHA`, `RecordSHA`);
    - set `NetWorkPaths` from `netWorkPaths(a.repoPath, base, tip, scope.gate.mainSHA, scope.gate.generated)`. To get `generated`, add `Generated []string `json:"generated"`` to `resolvedTaskSpec` (~:2614) and copy it onto a new `localGate.generated` field where `readSpec` (~:3095) copies `Contracts`. If `netWorkPaths` returns an error, the facts are unattested with the error as the reason;
    - set `NetWorkSinceBase = len(paths) > 0`.

  `func netWorkPaths(repo, base, tip, mainSHA string, generated []string) ([]string, error)` runs every git call through the isolated helpers this file already uses for the gate (`gitExec` with `gateGit`). It implements Decision 3:
  - (a) `diff --name-only -z --no-renames base tip`;
  - (b) when `mainSHA != ""`, `diff --name-only -z --no-renames $(merge-base mainSHA tip) tip`;
  - (c) `log --no-merges -z --format=%x01%ce --name-only base..tip`, keeping the paths of commits whose `%ce` is not in `venueCommitterEmails = []string{"aiarch@local", "checks@aiarch.invalid"}`.

  The result is a ∩ b ∩ c, minus `generated`, sorted and capped at 50. Name the two emails as constants and reuse them at the two commit sites (`commitAll` ~:2822 and `commitCheckRun` ~:4245), so the identities cannot drift apart.

- [ ] **Step 8: Report the facts.** In local `ObserveAgenticJob`, for `localRunSucceeded` and `localRunFailed`, set `obs.Work` to a deep copy of `run.work` (clone `NetWorkPaths` and `Gate`). Leave `localRunOutcome`, the status and the cause untouched. The run is reported as it happened.

- [ ] **Step 9: The GitHub arm drops the input.** In `(*access).SubmitAgenticJob`, dispatch a clone of `spec.DispatchInputs` without `DispatchInputTaskBaseSHA`. The seated workflow declares no such input, and GitHub refuses undeclared inputs.

- [ ] **Step 10: Document the cloud decision** in the doc comment of `remoteCause`, in two sentences:
  - The GitHub arm reports no `Work`. Its artifacts carry neither the SHA the checks judged nor the edit-scope verdict. The gate job records its CheckRun even when the edit scope is red.
  - The no-commit cascade does not occur there. Its "nothing to judge" means the branch was never pushed, and a run whose agent adds nothing is judged on the tip it holds.

  The remaining cloud gap is a timed-out construct job with a green gate. Closing it needs a change to the method-assets `aiarch-construct.yml.tmpl` (a platform release); see Known Gaps, item 1.

- [ ] **Step 11: Run the tests to verify they pass.**
  Run: `cd server && GOWORK=off go test ./cmd/aiarch-state-mcp/ -run 'TestWorkFacts_|TestSubmit_MalformedTaskBase|TestAgenticJob_|TestWorkspaceDispatch_|TestGateTimeoutVenue_' -count=1 -timeout 50m`
  Expected: PASS (none of these are pre-existing reds).

- [ ] **Step 12: Gates.**
  Run: `cd server && make gen-models-check gen-fakes-check gen-internal-tools-check && GOWORK=off go build ./... && make method-check && GOWORK=off golangci-lint run ./internal/resourceaccess/agenticjob/... ./cmd/aiarch-state-mcp/...`
  Expected: no diff and no findings.

- [ ] **Step 13: Commit.** Stage `.aiarch/state/project.json`, the regenerated files, `agenticjobaccess.go`, `failurecause_test.go` and `workfacts_venue_test.go`. Message: `agenticjob: report the run's work facts (net work since the task base, the tip, the gate's SHA and verdict)`, followed by the trailers.

---

### Task 2: The delivery Manager credits a green tip and keeps the task base durable (founder Task 1, part B)

**Files:**
- Modify: `.aiarch/state/project.json`: `.serviceContracts.activityExecutionAccess.$defs.TaskAttemptInput` (~line 17439). Add optional `"baseSha": {"type":"string","x-go-name":"BaseSHA","description":"The base the attempt's work was measured from: the activity branch tip when the task's first attempt began. NOT required."}`. Then run `make gen-models gen-internal-tools`.
- Modify: `server/internal/resourceaccess/projectstate/projectstateaccess.go`:
  - `TaskAttempt` (~:10650): add `BaseSHA string `json:"baseSha,omitempty"``;
  - `RecordAttemptOutcome` (~:13591): the fresh append copies `BaseSHA`, and the resolve sets it when the held attempt's is empty.
- Modify: `server/internal/manager/delivery/deliverymanager.go`:
  - `csPipelineObservation` (~:12689);
  - `pipelineSpec` (~:12650) and `dispatchInputsFor`;
  - `constructState` (~:14150);
  - `seedResumeFromLedger` (~:13105).
- Modify: `server/internal/manager/delivery/deliveryactivity.go`:
  - `dispatchConstructionOnce` (~:1641);
  - `submitConstructionJob` (~:2190);
  - `observePipeline` (~:5870);
  - `resolveWorkAttempt` (~:6810).
- Test: create `server/internal/variance_credit_test.go`, which reuses the `variance_test.go` harness.

**Interfaces:**
- Consumes: `agenticjob.WorkFacts`, `agenticjob.GateFacts` and `agenticjob.DispatchInputTaskBaseSHA` from Task 1.
- Produces:
  ```go
  const changeCreditGreenTip = "bench-credit-green-tip"
  // creditGreenTip is the credit decision; pure, so it replays.
  func creditGreenTip(obs csPipelineObservation) csPipelineObservation
  func (s *constructState) noteTaskBase(taskID string, w *agenticjob.WorkFacts)
  // csPipelineObservation gains: Work *agenticjob.WorkFacts; CreditNote string
  // pipelineSpec gains: TaskBaseSHA string
  // constructState gains: taskBase map[string]string  // task id -> base SHA
  ```

- [ ] **Step 1: Write the failing Manager tests.** Use `newVarianceRun` (task `srs`). Add a helper `facts(base, tip string, adv, net, timedOut, green bool, head, record string) *agenticjob.WorkFacts` (with `Attested: true`) and `withWork(obs, w)`. The SHAs are fixed 40-hex literals. Probe through `r.attempts(t)`.
  - `TestCredit_CommitThenTimeoutGreenIsCredited`:
    - Script: `failure(&agenticjob.AgentGaveUp{Detail: "construction pipeline timed out"}, true)` with `facts(b, r1, true, true, true, true, h1, r1)`.
    - Assert one attempt, `OutcomePassed`, `Detail` containing `"credited"` and `"timed out"`, `Cause == nil`, and `BaseSHA == b`.
  - `TestCredit_TimeoutRedIsNotCredited`:
    - Script: a `GateRed` failure with `facts(..., green=false, ...)` and repo runs naming the red check; then `success()`.
    - Assert attempts `[failed, passed]`; the first carries cause kind `gateRed`.
  - `TestCredit_EarlierWorkNoNewCommitGreenIsCredited`:
    - Script: `failure(&agenticjob.AgentGaveUp{Detail: "run completed but produced no commits on the target branch"}, true)` with `facts(b, r1, false, true, false, true, h1, r1)`.
    - Assert one attempt, passed.
  - `TestCredit_NoWorkSinceBaseStaysNoCommits`:
    - Script: the same failure with `facts(b, r1, false, false, false, true, h1, r1)`; then `success()`.
    - Assert the first attempt is failed and its `Detail` contains `"produced no commits on the target branch"`.
  - `TestCredit_TipMovedAfterGateIsNotCreditedUntilRegated`:
    - Script: (1) `success()` with `facts(b, t2, true, true, false, true, h1, r1)`, a tip the gate did not judge; (2) the no-commits failure with `facts(b, r2, false, true, false, true, t2, r2)`.
    - Assert attempts `[failed, passed]`. The first `Detail` contains `"is not the commit the gate judged"`.
  - `TestCredit_TaskBaseRidesLaterDispatchesAndTheLedger`:
    - Script: (1) the no-commits failure with `facts(b, r1, false, false, false, true, h1, r1)`; (2) `success()` with `facts(b, r2, true, true, false, true, h2, r2)`.
    - Use `onSubmit` to collect the construct specs that carry a `task_id`.
    - Assert the first construct dispatch has no `task_base_sha`, the second has `task_base_sha == b`, and both ledger attempts have `BaseSHA == b`.
  - `TestCredit_ObservationWithoutFactsIsUnchanged`:
    - Script: an `AgentGaveUp` failure with nil `Work`, then `success()` with nil `Work`.
    - Assert `[failed, passed]` and no `task_base_sha` on any dispatch. This is the cloud arm's path.

- [ ] **Step 2: Run them to verify they fail.**
  Run: `cd server && GOWORK=off go test ./internal/ -run 'TestCredit_' -count=1 -timeout 20m`
  Expected: compile failure on `BaseSHA` and `Work`, then assertion failures.

- [ ] **Step 3: Ledger field.** Make the contract and `TaskAttempt`/`RecordAttemptOutcome` changes listed under Files. A replayed resolve with the same outcome stays a no-op.

- [ ] **Step 4: Map the facts.** In `observePipeline`, copy `obs.Work` deeply onto `csPipelineObservation.Work`.

- [ ] **Step 5: Implement `creditGreenTip`** next to `settleFailureCause`. The rules:
  - **Unchanged:** `Work == nil || !Work.Attested`.
  - **covered** is `Gate != nil && Gate.Green && TipSHA != "" && (TipSHA == Gate.HeadSHA || (Gate.RecordSHA != "" && TipSHA == Gate.RecordSHA))`.
  - **work** is `NetWorkSinceBase || AdvancedThisRun` (Decision 2).
  - **covered && work:**
    - set `Phase = PipelineSucceeded`;
    - when it was not already succeeded, set `CreditNote = "credited: the branch carries work since " + short(Base) + " and the gate is green at " + short(Tip) + "; the run itself: " + Diagnostic`;
    - clear `Cause`, `GateFailures`, `Diagnostic` and `ProgressFingerprint`.
  - **Succeeded && !covered:** set `Phase = PipelineFailed`. Set both `Cause` (`&agenticjob.UnknownCause{Detail: d}`) and `Diagnostic` to `d = "the branch tip " + short(Tip) + " is not the commit the gate judged (" + short(Gate.HeadSHA) + "): nothing is credited without a fresh green gate at the tip"`.
  - **Otherwise:** unchanged.

  `short` is the first 12 characters.

- [ ] **Step 6: Wire the decision and the base.** In `dispatchConstructionOnce`, immediately after `unlock()` and before `judgePlanDefectReport`:
  ```go
  if workflow.GetVersion(ctx, changeCreditGreenTip, workflow.DefaultVersion, 1) >= 1 {
      obs = creditGreenTip(obs)
      tc.State.noteTaskBase(tc.Task.ID, obs.Work)
  }
  ```
  Credit comes first, so a credited run skips the plan-defect, plan-blocker and cause judges. All three already return early on a succeeded observation, so a credited run is treated exactly as a run that succeeded today.

  `noteTaskBase` sets the base only when the map lacks the task and `w` is attested with a non-empty `BaseSHA`.

  In `submitConstructionJob`, behind the same `GetVersion`, set `pipelineSpec.TaskBaseSHA = tc.State.taskBase[tc.Task.ID]`. In `dispatchInputsFor`, stamp `agenticjob.DispatchInputTaskBaseSHA` when it is non-empty.

- [ ] **Step 7: Make it durable.**
  - In `resolveWorkAttempt`, set `rec.BaseSHA` from `obs.Work` when it is attested.
  - When `rec.Outcome == OutcomePassed && obs.CreditNote != ""`, set `rec.Detail = obs.CreditNote`.
  - In `seedResumeFromLedger`, walk `acs.Attempts` in ledger order. Seed `state.taskBase[string(a.Task)]` from the first attempt per task that has a non-empty `BaseSHA`.

- [ ] **Step 8: Run the tests to verify they pass, plus the existing loop tests.**
  Run: `cd server && GOWORK=off go test ./internal/ -run 'TestCredit_|TestVariance_|TestGateRed_|TestCause_' -count=1 -timeout 30m`
  Expected: PASS.

- [ ] **Step 9: Gates.**
  Run: `cd server && make gen-models-check gen-fakes-check gen-internal-tools-check gen-temporal-check && GOWORK=off go build ./... && GOWORK=off go test ./internal/manager/delivery/... ./internal/resourceaccess/projectstate/... -count=1 && GOWORK=off go test ./cmd/migrate-activity-execution/ -count=1 && make method-check && GOWORK=off golangci-lint run ./internal/manager/delivery/... ./internal/resourceaccess/projectstate/...`
  Expected: generation clean, and lint clean. `migrate-activity-execution` shows only its 6 pre-existing reds; `baseSha` is omitempty, so no fixture changes.

- [ ] **Step 10: Commit.** Message: `delivery: credit an attempt whose branch carries work and whose tip the gate judged green`, followed by the trailers.


---

### Task 3: The in-session run_checks uses the Go test cache; the gate stays uncached (founder Task 3)

**What was verified (file:line as of commit ec265e2f):**

1. **Where `-count=1` is set.**
   - `server/cmd/aiarch-state-mcp/checks.go:1026` (`goScenarioBatch`) is the one scenario site. Every Go scenario batch carries it, in the gate and in the session alike.
   - `server/internal/engine/review/reviewengine.go:1893` (`archCheck`) is the architecture gate, not a scenario run. It is out of scope and stays as it is.
   - Web batches run Playwright under `go tool webscenarios` and never reach the Go test cache.
2. **Who builds the runner.**
   - The CLI `run-checks` builds it at `runchecks.go:250`. The local gate calls that CLI as `run-checks --gate` (`agenticjobaccess.go:3825`), and so does the cloud template.
   - The agent's in-loop `run_checks` verb builds its own runner at `runchecks.go:351` (`Session.runChecksOnSpec`).
3. **Which GOCACHE the gate uses today.**
   - The gate's subprocess env is `allowlistedEnv()` (`agenticjobaccess.go:3196`) over `gateEnvAllowlist` (`:3170-3173`). That list includes `GOCACHE`, so the gate uses the server process's own GOCACHE.
   - When the server has none set, that is Go's default user cache: `~/Library/Caches/go-build` on this host, as `GODEBUG=gocachetest=1` shows.
4. **Whether the sandbox can reach it.**
   - The agent's GOCACHE is `buildCacheDir(parentDir)` = `<parentDir>/gocache` (`:3274`, set at `:2423`).
   - The sandbox's `allowWrite` (`:2386`) is the worktree, the git dir, that gocache, the lint cache and the workspace paths. The sandbox's default writes are the working directory and the session temp dir (comment at `:6027-6038`).
   - **So the agent's sandbox cannot write the gate's cache**, unless the operator has pointed GOCACHE under one of those paths.
5. **Condition (b) still fails.**
   - The gate runs the candidate's code outside the sandbox, as the server's own uid, with that GOCACHE in its env. The scenario tests, and the package inits the arch test links in, all execute.
   - This is the residual already stated at `freshGate`, and in the `edit-scope` header (`editscope.go:15-22`).
   - A test in gate run N can therefore write a cache entry that gate run N+1 reads as an "ok" verdict. The gate's cache is not "written only by the server's gate process", so the gate keeps `-count=1` (Decision 7).
   - The same uid can already write compiled build outputs in that cache. That is a pre-existing residual, not new here.
6. **Even an out-of-reach gate cache would never hit, for two reasons.**
   - *The scenario host writes its own index.* It reads, then rewrites, `test-results/<component>/results.json` inside the test process (framework-go-scenariohost v0.25.0 `results.go:227` read, `:255` write). Go 1.26 refuses to cache a run that opened a file modified within the last 2 seconds (`$GOROOT/src/cmd/go/internal/test/test.go:2080`, `:2116`, `errFileTooNew`).
   - *Observed:* `GOWORK=off GODEBUG=gocachetest=1 go test ./internal/resourceaccess/episode/ -run TestScenario` prints `file used as input is too new` for that index, and a second run re-runs instead of printing `(cached)`.
   - *Fresh worktrees change every mtime.* Go keys every file a test opens by its size and mtime (`hashWriteStat`, `test.go:~2140`). Each gate run checks out a fresh worktree (`freshGateDir`), so every opened file is new to the cache.
7. **Inputs the cache key misses.**
   - **Machine-client batches** start the composed app as a subprocess: scenariohost `devstack.go:93` runs `go run ./cmd/devstack` (framework-go-app-generator `devstack/devstack.go:79`). The cache key sees the test binary, not that build, so an app change outside the client package's imports would hit the cache: a false green. They keep `-count=1`.
   - **The acceptance pseudo-contract** (`internal/acceptance`) keeps it too, conservatively.
   - **Postgres and Temporal:** the Postgres image tag (`postgres:16-alpine`, scenariohost `host.go:49`) and the Temporal dev server (`host.go:249`) are fixed in code compiled into the test binary. A re-push of that tag is outside the key. This is accepted only in the session, which is advisory.
   - **Env:** `AIARCH_SCENARIO_TIMEOUT` (`results.go:265`) and the null-ops variable (`host.go:179`) are read through `os.Getenv`, so they are in the key.
   - **Database and network state** are arranged fresh by the host on every run, so they carry nothing from one run to the next.
   - **The session's cache can be poisoned by the agent:** its GOCACHE is the sandbox-writable `<parentDir>/gocache`. That is acceptable because session results are advisory, and the gate re-judges with no cache.

**Effect:** with today's scenario host, the session gets no cache hits on Go scenario batches (point 6). This task makes the app side correct and ready for them. The speed comes only once the platform scenario host stops writing files inside the test process; see Known Gaps.

**Files:**
- Modify: `server/cmd/aiarch-state-mcp/checks.go`:
  - `checkRunner` (~:93);
  - `goScenarioBatch` (~:1018);
  - `scenarioBatch`;
  - `runBatch` (~:1095).
- Modify: `server/cmd/aiarch-state-mcp/runchecks.go:351`.
- Test: modify `server/cmd/aiarch-state-mcp/checks_test.go` and `server/cmd/aiarch-state-mcp/runchecks_test.go`. Create `server/cmd/aiarch-state-mcp/gatecache_venue_test.go`.

**Interfaces:**
- Produces:
  ```go
  // checkRunner gains: cacheScenarios bool  // zero value = the gate's behaviour (-count=1)
  // cacheableScenarios reports whether contract's Go scenario batch may be served from the test cache.
  func cacheableScenarios(proj projectstate.Project, contract string) bool
  // streamVerdicts reads a cached batch's per-scenario verdicts from its replayed go test -json stream.
  // ok is false when the stream does not show the package as served from the cache.
  func streamVerdicts(stream []byte, iface string, ids []string) (verdicts map[string]scenarioVerdict, ok bool)
  ```

- [ ] **Step 1: Write the failing tests.**
  - In `checks_test.go`, `TestScenarioBatch_InSessionGoBatchCarriesNoCountFlag`:
    - Use `goContractProject()` (billingStateAccess, a ResourceAccess) and capture `argv` in `exec`.
    - With `cacheScenarios: true`, argv has no `-count=1`.
    - With the zero value, argv still carries `-count=1`. All other argv is unchanged: `-p 1`, `-timeout`, the package, `-run` and `-json`.
  - `TestScenarioBatch_ALaunchingContractStaysUncached`: with `cacheScenarios: true`, argv still carries `-count=1` for:
    - a contract of `Layer: "Client"` with a GoPackage;
    - `projectstate.AcceptanceContract`.
  - `TestScenarioBatch_ACachedBatchReadsItsVerdictsFromTheStream`, with `cacheScenarios: true`:
    - The fake `exec` writes no index. It returns a `-json` stream with `pass` events for `TestScenario_<ident>` of scenario `bill-P1` and `skip` for `bill-P2`, plus an `output` event `ok  \t<pkg>\t(cached)\n` for the package.
    - Assert statuses `pass` and `skip`, `NoVerdict == nil`, and each log comes from the stream.
    - A second case drops the `bill-P2` events. Assert `bill-P2` is `fail` with `NoVerdict == true`: a cached batch never invents a verdict.
    - A third case has no `(cached)` marker and no index. Assert both scenarios fail as no verdict, which is today's behaviour.
  - In `runchecks_test.go`, `TestRunChecksVerb_ScenarioBatchesUseTheCache`: through the Session double's `checkExec` (as in `runchecks_test.go:241`), run a spec with one Go scenario check through `runChecksOnSpec`. Assert the scenario argv has no `-count=1`.
  - In `gatecache_venue_test.go`, `TestGateGoCache_NotWritableByTheAgentSandbox`, using `runLocalSRS`'s setup:
    - The fake claude copies the file after `--settings` in `"$@"` to `$RECORD/settings.json` and writes `env` to `$RECORD/env`.
    - Run twice: once with `GOCACHE` unset, once with `t.Setenv("GOCACHE", t.TempDir())`.
    - The gate's cache is `GOWORK=off go env GOCACHE` under the test process's env.
    - Assert it is not equal to, or under, any `sandbox.filesystem.allowWrite` entry, and differs from the agent's recorded `GOCACHE`.

- [ ] **Step 2: Run them to verify they fail.**
  Run: `cd server && GOWORK=off go test ./cmd/aiarch-state-mcp/ -run 'TestScenarioBatch_|TestRunChecksVerb_ScenarioBatchesUseTheCache|TestGateGoCache_' -count=1`
  Expected: the first four fail (the flag is always present, and a cached batch is read as no verdict). `TestGateGoCache_NotWritableByTheAgentSandbox` passes already; it pins point 4 so a later change cannot regress it.

- [ ] **Step 3: Implement.**
  - **`cacheableScenarios`** returns false for `projectstate.AcceptanceContract`, and for a contract whose `Layer` is `Client` in any letter case. Otherwise it returns true.
  - **`goScenarioBatch`** puts `-count=1` in argv unless `r.cacheScenarios && cacheableScenarios(proj, contract)`. Set `scenarioBatch.cacheable` to match.
  - **`runBatch`**, for a cacheable Go batch: when `streamVerdicts(out, b.iface, ids)` returns `ok`, build each result from that verdict instead of the index (same `finish`, log from `goTestOutputFor`). Missing ids keep today's no-verdict failure.
  - **`streamVerdicts`** is `ok` only when an `output` event for the batch's package matches `\t\(cached\)`.
  - **Test names:** a test's verdict is its terminal `Action` (`pass`, `fail` or `skip`), under either name that `goScenarioTestNames` gives.
  - **`runchecks.go:351`:** set `cacheScenarios: true`. The CLI runner (`:250`) and every other construction stay unchanged, so `run-checks --gate` keeps `-count=1`.

- [ ] **Step 4: Run the tests to verify they pass, with the existing batch tests.**
  Run: `cd server && GOWORK=off go test ./cmd/aiarch-state-mcp/ -run 'TestScenarioBatch_|TestRunChecksVerb_|TestGateGoCache_|TestScenario|TestRunCancelledScenarioBatchIsTimeout|TestGoScenarioRunRegexExact|TestRunCommandCheck' -count=1`
  Expected: PASS.

- [ ] **Step 5: Gates.**
  Run: `cd server && GOWORK=off go build ./... && make method-check && GOWORK=off golangci-lint run ./cmd/aiarch-state-mcp/...`
  Expected: clean.

- [ ] **Step 6: Final focused sweep.**
  Run: `cd server && GOWORK=off go test ./internal/... -count=1 -timeout 60m`
  Expected: the only failures are TestCheckIdentity_SingleJoin and TestEditScope_ConstructionExcludesUitests.

- [ ] **Step 7: Commit.** Message: `run-checks: let the in-session scenario batches use the test cache; the gate stays uncached`, followed by the trailers.

**Founder test not written:** "a second gate run on an unchanged tree hits the cache". The gate stays uncached (point 5). Even out of the candidate's reach, it could not hit (point 6). A test of it would have to assert a property this design rules out.

---

## Expected Effect (stated honestly)

**Task 1: safety and speed.**
- **What gets credited:** a credit needs a gate verdict that is green, that the ResourceAccess produced on a fresh worktree, and whose judged SHA (or its own record commit on top) is the tip read after it. Without that the Manager credits nothing, and a tip that moved after the gate demotes even a run the venue called succeeded.
- **The observed run:** attempt 2, which committed at minute 43 and timed out at 60, would have been credited if its gate was green. Attempts 3 to 9 (about 7 dispatches of up to 60 minutes each) would not have been spent.

**Task 3: no speed change today, and no loss of safety.**
- **No hits yet:** the session cannot get a cache hit until the scenario host changes (point 6).
- **When it can:** hits will cover resource-access, engine and manager batches whose tree did not change between two `run_checks` calls.
- **The gate:** it is unchanged and still runs every scenario fresh.

## Known Gaps

1. **Cloud credit (accepted by the founder).** The GitHub arm reports no work facts. Its artifacts carry neither the SHA the checks judged nor the edit-scope verdict, and the gate job records its CheckRun even when the edit scope is red. So a cloud run whose agent step timed out still fails, even when its gate is green. Closing it needs a method-assets `aiarch-construct.yml.tmpl` change: a `gate.json` holding `{candidate_sha, edit_scope_rc, checks_rc, record_sha}` in the check-results artifact. The cloud path does not suffer the "no commits" cascade, because its "nothing to judge" means the branch was never pushed.
2. **The cache gives no speed until a platform scenario-host change.** The host would have to stop reading and writing files inside the test process, for example by printing each verdict on stdout for the runner to read from the cached stream. That needs a framework-go-scenariohost release.
3. **The gate cache is not safe to enable** until the checks run under a separate uid, or in a sandbox that cannot write that cache. Even then, fresh worktrees defeat the cache key.
