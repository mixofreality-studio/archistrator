# Attempt Credit at a Green Tip, and Scenarios Through the Changed Component: Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** (1) A construction attempt is credited when the branch carries net work since the task's base AND a fresh gate is green at exactly the current tip SHA, whichever attempt made the commit and whether or not the run timed out. (2) A component's integration gate also runs the scenarios of every component upstream of it (its transitive callers) whose chains pass through it, in the caller's own package, and skips a caller whose tests do not exist yet, saying so in the check output.

**Architecture:** Founder Task 1 is split by layer. The agentic-job ResourceAccess reports FACTS on the observation (a new `WorkFacts` on `PipelineObservation`). The delivery Manager DECIDES credit from those facts in one pure function. It keeps the task base in workflow state and records it on the attempt ledger (`TaskAttempt.baseSha`) so a resumed run reloads it. Founder Task 2 is app-side only. The review Engine derives the extra checks from the scenarios it already derives (`scenario.Derive`), reading each scenario's call stimuli. The check runner skips a batch only when it is all upstream checks and the caller's generated tests are absent.

**Tech Stack:** Go (GOWORK=off, pinned platform framework-go v0.70.0), Temporal workflow code (GetVersion fences), local git executor, modelgen contract codegen from `.aiarch/state/project.json`.

**Spec:** Founder-approved scope in the dispatch of 2026-12-16 (two tasks, nothing more). Its requirements are restated where each task uses them.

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

## Decisions This Plan Makes (founder may overrule)

1. **The base is per TASK, not per activity.** It is the activity-branch tip when the task's FIRST attempt created its worktree, before the job's generated-output commit. With a per-activity base, an earlier task's commits (for example the test plan) would count as this task's work. To switch to per-activity, change only the map key in Task 2 (`taskBase` keyed by activity) and the field doc.
2. **Work = `NetWorkSinceBase || AdvancedThisRun`.** `AdvancedThisRun` is today's success condition, so no run that succeeds today stops succeeding. The only new failure is a tip the gate did not judge.
3. **Net work counts paths, attributed to non-venue commits.** A path counts when all three hold: it differs between the base and the tip; it differs between merge-base(main, tip) and the tip, so content merged in from main is dropped; and some non-merge commit touched it whose committer is not a venue identity (`aiarch@local` for the job's generated output and regenerations, `checks@aiarch.invalid` for the CheckRun record). Paths in the spec's `Generated` list never count. An agent that forges a venue identity only loses credit, which is the safe direction.
4. **The ResourceAccess does not re-gate in place.** If the tip it reads after the gate is not the commit the gate judged (or the gate's own record on top of it), the Manager does not credit. The redispatch's gate is the fresh gate at the new tip. Re-gating inside the run could not be tested deterministically.
5. **A run with workspace repos is reported unattested.** The gate verdict is not pinned to each workspace repo's SHA, so the Manager keeps today's phase for such runs.
6. **The cloud (GitHub) arm is not changed beyond ignoring the new input.** See Task 1, Step 10.
7. **Upstream checks are added only where scenario checks run today**: the integration task of service and browser-surface activities (`scenarioChecks`). The construction task has no scenario checks today and gets none now.

## Review Focus

1. **A refresh merge from main between attempts** must not read as work. The Task 1 test `TestWorkFacts_ARefreshFromMainIsNotWork` covers it.
2. **The job's generated-output commit and the gate's CheckRun record** must not read as work. Covered by `TestWorkFacts_NoWorkSinceBase`.
3. **A recorded base that is no longer an ancestor of the tip** (the branch was reset) must make the facts unattested, so today's rule applies. Covered by `TestWorkFacts_ABaseThatIsNotAnAncestorIsUnattested`.
4. **An existing caller package whose scenario gives no verdict** (a stale or missing test function) must be RED, not skipped. Covered by `TestUpstreamScenario_AnExistingCallerIsRunAndItsRedIsRed`.
5. **A run whose only non-passes are skipped upstream scenarios** must still be green: no failure digest, and a qualifying CheckRun. Covered by `TestUpstreamScenario_SkippedCallersLeaveTheRunGreen`.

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

  The remaining cloud gap is a timed-out construct job with a green gate. Closing it needs a change to the method-assets `aiarch-construct.yml.tmpl` (a platform release); see the founder decisions.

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

### Task 3: The review Engine selects the scenarios that pass through the component (founder Task 2, part A)

**Files:**
- Modify: `.aiarch/state/project.json`: `.serviceContracts.reviewEngine.$defs.SpecCheckSource` (~line 43010). Add optional `"through": {"type":"string","description":"For a scenario check of an upstream caller: the task's own contract the scenario reaches through the caller. Absent on the component's own checks."}`. Then run `make gen-models gen-internal-tools`.
- Modify: `server/internal/engine/review/reviewengine.go`:
  - `scenarioChecks` (~:2074);
  - its two callers, `serviceScopeAndChecks` (~:1772) and the browser-surface path (~:1985);
  - new helpers next to `scenarioChecks`.
- Test: modify `server/internal/taskspec_test.go`.

**Interfaces:**
- Consumes: pinned `scenario.Derive`, `scenario.ForComponent`, `scenario.Normalize` and `Stimulus.Input.{Kind,From,To,Via}`. Nothing new from the platform.
- Produces:
  ```go
  // callersThrough is the normalized ids of every component that calls component, directly or
  // transitively, within s, by its "call" stimuli (From and Via -> To); component itself excluded.
  func callersThrough(s scenario.Scenario, component string) []string
  // SpecCheckSource gains: Through *string `json:"through,omitempty"`
  ```

- [ ] **Step 1: Write the failing tests** in `taskspec_test.go`.
  - Change `TestTaskSpecForServiceIntegration` to count only the own checks: Source.Contract `agenticJobAccess` and nil `Through`. The count still equals `len(projectstate.ComponentScenarios(p, "agenticJobAccess"))`.
  - New `TestTaskSpec_ResourceAccessIntegrationRunsItsCallersScenarios`, over `deriveSpecErr(p, "C-agentic-job-access", "integration")`:
    - (a) there is at least one check with Contract `deliveryManager` and one with Contract `webClient`, and every upstream check has `*Through == "agenticJobAccess"`;
    - (b) each upstream check's scenario id is among the own scenario ids. A scenario that passes through the component is in its own projection;
    - (c) the set of upstream contracts is exactly `{deliveryManager, webClient}`: no `billingManager`, `operationsManager` or `billingStateAccess`, and no component that `agenticJobAccess` itself calls;
    - (d) `command:install-uitests` is present, because a web caller is selected;
    - (e) every upstream check has `TimeoutSec == 900` and the id form `scenario:<Contract>:<scenario>`.
  - New `TestTaskSpec_ScenarioSetIsASupersetOfTheComponentsOwn`: for every activity of the own project whose lifecycle has an `integration` task over a Go contract, using the activity iteration of `TestTaskSpecForEveryActivityTask`:
    - every `ComponentScenarios` id of each own contract is present as `scenario:<contract>:<id>` with nil `Through`;
    - no own check is missing.

- [ ] **Step 2: Run them to verify they fail.**
  Run: `cd server && GOWORK=off go test ./internal/ -run 'TestTaskSpec' -count=1`
  Expected: FAIL. No upstream checks yet, and `Through` is undefined.

- [ ] **Step 3: Add the contract field** and regenerate.

- [ ] **Step 4: Implement the selection.**
  - Build a map once per `taskProject`: `scenario.Normalize(key)` → contract key over `tp.doc.ServiceContracts`, without `AcceptanceContract`.
  - Keep `scenarioChecks(contracts)`'s own loop unchanged.
  - Then, for each own contract `c`:
    - for each scenario `s` of `all` that has a stimulus whose `To` is `Normalize(c)`, for each `u` in `callersThrough(s, c)` that maps to a contract key `U` not among `contracts`, add `s.ID` to the selection of `U`;
    - for each `U` in sorted order, emit one check per scenario of `scenario.ForComponent(all, U)` whose ID is selected: `ID "scenario:"+U+":"+id`, `Source{Scenario, Contract: U, UseCase, Through: &c}`, `TimeoutSec: scenarioCheckTimeoutSec`, and the scenario's own Title.
  - Dedupe by ID; the first occurrence wins, so an own check always beats an upstream one.
  - In both callers, after `scen` is appended: when any check in `scen` has `Through` set and its `Contract` has `GoPackage == ""`, add `commandCheck(installUITestsCheck, ...)` with exactly the argv and dir of ~:1967, unless a check with that ID is already present.
  - Leave `discriminateTimeoutSec`, `gen-tests-check`, `test-discriminate`, `archCheck`/`archGateRun`, and every build, vet, lint and tidy check untouched.

- [ ] **Step 5: Run the tests to verify they pass.**
  Run: `cd server && GOWORK=off go test ./internal/ -run 'TestTaskSpec|TestIntegrationChecks|TestReviewEngine_' -count=1`
  Expected: PASS. TestEditScope_ConstructionExcludesUitests (a pre-existing red) is not in this run.

- [ ] **Step 6: Check consumers of scenario check ids.**
  Run: `cd server && grep -rn '"scenario:"\|CheckKindScenario' --include=*.go internal cmd | grep -v _test.go`
  Then read every consumer that attributes a result to a contract by the id prefix or by `Source.Contract`:
  - `selectCheckRun`, `gateTruth`, the coverage view, and the testing-gate qualification in projectstate;
  - `record-check-run`'s validation.

  Confirm each one reads results from the CheckRun of its own activity and task. If one reads across activities, scope it to its own activity in this task.

- [ ] **Step 7: Gates.**
  Run: `cd server && make gen-models-check gen-fakes-check gen-internal-tools-check && GOWORK=off go build ./... && GOWORK=off go test ./internal/engine/review/... -count=1 && make method-check && GOWORK=off golangci-lint run ./internal/engine/review/...`
  Expected: clean.

- [ ] **Step 8: Commit.** Message: `review: an integration gate also runs its callers' scenarios that pass through it`, followed by the trailers.

---

### Task 4: run-checks skips an absent caller and says so (founder Task 2, part B)

**Files:**
- Modify: `server/cmd/aiarch-state-mcp/checks.go`: `runScenarios` (~:1060), and a new method beside `newScenarioBatch`.
- Test: modify `server/cmd/aiarch-state-mcp/checks_test.go`.

**Interfaces:**
- Consumes: `review.SpecCheckSource.Through` (Task 3), `scenariosGenSuffix` (activityrecords.go:74) and `checkSkip`.
- Produces:
  ```go
  // absentCaller says why an upstream caller's scenarios cannot run yet ("" when they can):
  // a Go contract whose <moduleDir>/<goPackage> is missing or holds no *_scenarios.gen_test.go,
  // or a web contract with no uitests/generated/<contract>/playwright.config.gen.ts.
  func (r checkRunner) absentCaller(proj projectstate.Project, contract string) string
  ```

- [ ] **Step 1: Write the failing tests** with `repoWithProject(t, goContractProject())` and upstream checks that have `Source.Contract = "billingStateAccess"` and `Through = ptr("someAccess")`.
  - `TestUpstreamScenario_AnAbsentCallerIsSkippedVisibly`:
    - The package dir is missing. `exec` calls `t.Fatal` if it is ever invoked.
    - Assert every result has `Status == "skip"`.
    - `readCheckLog` contains `"skipped: the caller billingStateAccess has no scenario tests yet"` and the missing path.
  - `TestUpstreamScenario_APackageWithoutGeneratedScenariosIsSkipped`: the dir exists with only a `.go` file. Assert skip, and the log names `_scenarios.gen_test.go`.
  - `TestUpstreamScenario_AnExistingCallerIsRunAndItsRedIsRed`:
    - The dir holds `x_scenarios.gen_test.go`.
    - `exec` writes the batch index with one scenario failed and records nothing for the other.
    - Assert `exec` ran once with `./<goPackage>/` and the `-run` regex, and both results are `fail`.
  - `TestUpstreamScenario_OwnChecksAreNeverSkipped`: the same absent dir, but with `Through == nil`. Assert `exec` runs, and a missing verdict is `fail` (today's behaviour).
  - `TestUpstreamScenario_SkippedCallersLeaveTheRunGreen`: one passing command check and one absent-caller upstream batch. Assert `failureDigest(results, ...) == ""`.

- [ ] **Step 2: Run them to verify they fail.**
  Run: `cd server && GOWORK=off go test ./cmd/aiarch-state-mcp/ -run 'TestUpstreamScenario_' -count=1`
  Expected: FAIL. The absent caller is run and reads as `fail`.

- [ ] **Step 3: Implement.**
  - In `runScenarios`, after `proj` is read: when every check in `checks` has `Through != nil` and `r.absentCaller(proj, contract)` returns a reason `why`, return one `r.finish(c, checkSkip, 0, log)` per check, with this exact log:
    `"skipped: the caller " + contract + " has no scenario tests yet (" + why + "); it calls " + *c.Source.Through + " and is built later in bottom-up construction, so this scenario runs at its own integration\n"`
  - The path in `why` is relative to the repo, for example `server/internal/manager/delivery has no *_scenarios.gen_test.go`.
  - A batch that mixes own and upstream checks is never skipped.

- [ ] **Step 4: Run the tests to verify they pass, with the existing batch tests.**
  Run: `cd server && GOWORK=off go test ./cmd/aiarch-state-mcp/ -run 'TestUpstreamScenario_|TestScenario|TestRunCancelledScenarioBatchIsTimeout|TestGoScenarioRunRegexExact|TestWebScenarioGrepAnchored|TestRunCommandCheck' -count=1`
  Expected: PASS.

- [ ] **Step 5: Gates.**
  Run: `cd server && GOWORK=off go build ./... && make method-check && GOWORK=off golangci-lint run ./cmd/aiarch-state-mcp/...`
  Expected: clean.

- [ ] **Step 6: Final focused sweep.**
  Run: `cd server && GOWORK=off go test ./internal/... -count=1 -timeout 60m`
  Expected: the only failures are TestCheckIdentity_SingleJoin and TestEditScope_ConstructionExcludesUitests.

- [ ] **Step 7: Commit.** Message: `run-checks: skip an upstream caller whose scenario tests do not exist yet, and say why`, followed by the trailers.

---

## Expected Effect (stated honestly)

**Task 1: safety and speed.**
- **What gets credited:** a credit needs a gate verdict that is green, that the ResourceAccess produced on a fresh worktree, and whose judged SHA (or its own record commit on top) is the tip read after it. Without that the Manager credits nothing, and a tip that moved after the gate demotes even a run the venue called succeeded.
- **The observed run:** attempt 2, which committed at minute 43 and timed out at 60, would have been credited if its gate was green. Attempts 3 to 9 (about 7 dispatches of up to 60 minutes each) would not have been spent.
- **Cloud:** no change, apart from dropping the new input.

**Task 2: safety, at a speed cost. It is NOT faster.**
- **The set is a superset.** Today an integration gate runs only the scenarios that target the component. The new set adds the callers' scenarios, so the gate runs more tests, never fewer.
- **The Go test cache does not help.** The founder's premise was that callees' results come from the cache. In fact `goScenarioBatch` runs with `-count=1`, so nothing is cached. Callees were never in the set either.
- **Measured on archistrator's own project (64 derived scenarios):**

  | Integration of | Own scenarios | Upstream added | Upstream from |
  |---|---|---|---|
  | agenticJobAccess | 20 | 40 | deliveryManager 20, webClient 20 |
  | projectStateAccess | 42 | 61 | deliveryManager 36, webClient 19, operationsManager 4, billingManager 2 |
  | deliveryManager | 38 | 21 | webClient |
  | All contracts summed | 452 | 437 | (about +97% scenario executions over a full build) |

- **Where the extra time goes:** each upstream caller adds one batch process: a `go test` of the caller's package, or one Playwright run under the scenario host that boots the composed app. Many of the own project's manager scenarios are still `t.Skip` (ruling 8), so their added cost is mostly compile time and host start-up. Web-client batches are the expensive ones.
- **Timeouts:** the local gate's timeout grows with the spec (`checkGateBound`). The cloud gate's `Run the checks` step has a fixed `timeout-minutes: 45` in the method-assets template, which the larger set may exceed.
- **What it buys:** a component change that breaks a caller's behaviour is caught at the changed component's own gate. Today it is caught at the caller's next integration, or never if the caller is not re-integrated.

## Founder Decisions Needed

1. **Per-task or per-activity base** (Decision 1). The plan uses per-task.
2. **Cloud parity for Task 1 needs a platform release:**
   - method-assets `aiarch-construct.yml.tmpl` would have to upload `gate.json` with `{candidate_sha, edit_scope_rc, checks_rc, record_sha}` in the check-results artifact;
   - the construct job's agent-step timeout would have to stop deciding the run's conclusion.

   Until then, a timed-out cloud run stays failed even when its gate is green.
3. **The cloud gate's fixed 45-minute check step** (method-assets template) against Task 2's larger set. This also needs a platform change if cloud integration runs hit it.
