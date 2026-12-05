# Agent Correctness Hardening — Roadmap + Wave 1 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking. Wave 1 is fully specified; Waves 2–3 are scoped workstreams that each get their own plan before execution.

**Goal:** Close the gap between "the agent passed archistrator's gates" and "the agent's code is correct". The approach is to separate whoever writes a check from whoever must pass it, and to make every gate failure tell the agent how to fix it.

**Architecture:**
- **Wave 1 (this document, detailed):**
  - Move the gates off the runner the agent controlled, closing R27.
  - Block out-of-scope file edits at tool-call time with a seated PreToolUse hook.
  - Ban ways to suppress lint findings or detect test mode in hand-written code.
  - Attach a required remediation line to every methodcheck and arch rule.
- **Wave 2:** turns "do the tests catch anything?" into measured numbers: a mutation score and generated property tests.
- **Wave 3:** an independent construction reviewer, agent-visible observability, built apps get the same gates as archistrator, garbage-collection agents, and a formal model of the dispatcher.

**Tech Stack:**
- Go 1.26 with GOWORK=off and golangci-lint v2.13.2
- GitHub Actions workflow templates in method-assets
- Claude Code hooks (`.claude/settings.json`, PreToolUse, exit 2 blocks the call)
- framework-go `methodcheck` / `arch`
- app-generator `testgen`

**Spec:** this document is its own spec. The research basis (2026-12-04) is summarised in "Evidence" under each item, and the sources are listed at the end.

## Global Constraints

- **Platform before app.**
  - Release framework-go, then app-generator and method-assets, then bump the app's pins in `server/go.mod`.
  - Never move a tag; fix forward.
  - Commit, tag and push are authorized with no PRs (founder, 2026-11-23).
- **Work in a FRESH platform checkout at `main`.**
  - `/Users/davidmarne/mixofrealitystudio/archistrator-platform` is stale (it is on branch `agent-task-spec`).
  - Current app pins: method-assets v0.54.0, framework-go v0.58.0, framework-go-app-generator v0.39.3.
- **Run every Go command as `GOWORK=off`.**
  - App regress baseline: `GOWORK=off go test -p 1 ./...` in `server/`.
- **Platform commits are authored as the founder,** never as the repo-local "uitests" identity.
- **Never weaken an existing gate,** and add no waivers. Every new rule comes with a mutation test that proves it fires.
- **Every schema change also conforms archistrator's own `project.json`** (no compat shims).
- **Test-plan rulings (2026-12-04) bind Wave 2:**
  - Scenarios are fully generated.
  - Tests are black-box and touch only the contract.
  - Setup goes through real APIs, never DB seeds.
  - Activity diagrams express sequencing only.
- **Sandbox ruling (2026-11-29):** construction agents stay offline. Anything needing the network runs in the out-of-sandbox gate.

## Review Focus

1. **A skipped gate job reads as green.** If the agent job is cancelled or times out, GitHub reports a skipped `needs:` job as success. The gate job must turn "agent pushed nothing" into an explicit red CheckRun, never into no CheckRun at all (precedent: `aiarch-design.yml.tmpl` comment near line 940). Pinned in Task 2, Step 1.
2. **The agent edits a file through Bash (`sed -i`, `cat >`) instead of Edit/Write.** The PreToolUse hook only sees file tools. The fresh-runner gate must still catch the change, and the hook's own docs must say it is early feedback, not the boundary. Pinned in Task 3, Step 1, test `TestGuardEditBashNotJudged`.
3. **A hook input path that is relative, uses `..`, or is a symlink.** The guard must clean the path and resolve it against the worktree root before matching globs. `../../outside.go` must be refused, not let through as a non-match. Pinned in Task 3, Step 1.
4. **The spec file is missing or unreadable when the hook fires** (for example, when an operator runs claude by hand in the seated repo). The guard must allow the call and print a warning. It must not block every edit, because the authoritative gate is the fresh runner. Pinned in Task 3, Step 1.
5. **A generated file legitimately contains `//go:build` or `//nolint`** (for example, testgen's `null.gen_test.go`). The ban covers hand-written files only. Generated files are already covered by byte-for-byte drift checks. Pinned in Task 4, Step 1.

---

# Wave 1 — Agents can't game the gates, and gate failures say how to fix them

## Task 1: A remediation line on every rule (framework-go)

**Evidence:**
- OpenAI "Harness engineering" (2026-02-11): custom lint messages carry remediation instructions so the agent fixes the violation itself.
- Böckeler, "Maintainability sensors" (2026-05-27): write sensor output for the LLM.
- Today, methodcheck has about 132 rule IDs and arch has 12, and none carries a fix. The layering checks in `arch.go` have no rule ID at all.

**Files (platform, framework-go):**
- Modify `framework-go/methodcheck/finding.go`: add a field to `Finding`.
- Create `framework-go/methodcheck/remediation.go`: `var remediations = map[RuleID]string{...}` and `func Remediation(id RuleID) string`.
- Modify `framework-go/methodcheck/check.go` (`formatFinding`, about line 245): append the fix line.
- Create `framework-go/arch/remediation.go`: the same pattern, keyed by arch rule ID.
- Modify `framework-go/arch/arch.go` (free-text `arch: ...` errors at about 268/356/367/370/390/401/429): give each one a rule ID, register it in `ruleids.go` (`RuleIDs()`), and print in `pkg: RULE file: detail` form.
- Modify `framework-go/arch/filelayout.go:104,117`, `contractdup.go:112`: append the fix.
- Test: `framework-go/methodcheck/remediation_test.go`, `framework-go/arch/remediation_test.go`.

**Interfaces:**
- **Produces:**
  - `methodcheck.Finding.Fix string` with JSON tag `"fix,omitempty"`.
  - `methodcheck.Remediation(RuleID) string`.
  - `arch.Remediation(rule string) string`.
- **Rendered format:**
  - methodcheck: `SEV  [RULE-ID]  message  (at Section)\n         → fix: <text>`
  - arch: `pkg: RULE file: detail\n  → fix: <text>`

- [ ] **Step 1: Write the failing completeness tests**

```go
func TestEveryEmittedRuleHasRemediation(t *testing.T) {
	for _, id := range methodcheck.EmittedRuleIDs() {
		if strings.TrimSpace(methodcheck.Remediation(id)) == "" {
			t.Errorf("%s: no remediation — add one to remediations in remediation.go", id)
		}
	}
}
func TestRemediationsHaveNoOrphans(t *testing.T) { /* every map key ∈ EmittedRuleIDs() */ }
func TestFindingCarriesFix(t *testing.T) { /* run Check on a fixture that trips one known rule; assert f.Fix == Remediation(f.RuleID) && formatFinding output contains "→ fix: " */ }
```

The arch tests mirror these against `arch.RuleIDs()`. Add `TestLayeringViolationsHaveRuleIDs`: on a fixture with an upward import, assert the error line matches `^\S+: ARCH-[A-Z-]+ `.

- [ ] **Step 2: Run them and confirm they fail.** `GOWORK=off go test ./methodcheck/ ./arch/ -run 'Remediation|Fix|RuleIDs'`. Expected: FAIL, listing every rule ID.
- [ ] **Step 3: Write the remediation text.** One imperative sentence per rule, saying what to change and where, written to an agent.
  - Example: "Move the call into a Manager; Engines never call ResourceAccess sideways."
  - Draft the text from each rule's existing message, its doctrine registry entry (`method-assets/doctrine/registry.json`, `Statement`), and its book reference. Where a rule's only fix is "ask for a design amendment", say exactly that.
  - Set `Fix` where findings are built: one central place in `reportFindings` that stamps `Fix` from the map, not at each emitter.
- [ ] **Step 4: Run them and confirm they pass.** Same command: PASS. Then the full `GOWORK=off go test ./...` in framework-go: PASS. golangci-lint: 0 issues.
- [ ] **Step 5: Commit, tag framework-go `v0.59.0`, and push.**

## Task 2: A gate job on a fresh runner (closes R27, earmark E3)

**Evidence:**
- R27 (`aiarch-construct.yml.tmpl:686-694`; `docs/bugs/2026-10-11-agent-task-spec-earmarks.md:41-45`) concedes the gates can be rewritten by the agent they judge.
- Reward-hacking literature: ImpossibleBench (arXiv 2510.20270), METR 2025-06-05, and the Claude 4 system card show agents edit tests and patch scorers. The countermeasure that works is a separate runner that receives only the pushed branch.

**Files:**
- Modify `method-assets/assets/workflows/aiarch-construct.yml.tmpl`: split the single `construct:` job.
  - Job `construct` keeps every step up to and including the agent step and the log upload (current lines 115–684).
  - It then pushes the agent's HEAD to `refs/aiarch/candidate/<activity_id>/<run_id>` and exposes `outputs.candidate_sha` and `outputs.agent_ran`.
  - The edit-scope, run-checks, record and fail-on-red steps (current 696–811) move to a new job `gate`:
    - `needs: construct`, `runs-on: ubuntu-24.04`, `if: ${{ !cancelled() }}`.
    - It does its own `actions/checkout@v4` of `candidate_sha`.
    - It re-resolves the spec with `aiarch-state-mcp task-spec` (the spec is never passed from the construct job as an artifact).
    - It re-installs toolchains and the pinned MCP binary. It never downloads anything the construct job produced, except the agent execution log, for reporting only.
  - If `agent_ran != 'true'` or `candidate_sha == ''`, `gate` records a red CheckRun with cause `agent-produced-nothing` and fails.
  - Delete the R27 POSTURE comment. Replace it with a short note on why the gate job is the boundary.
- Modify the local rail, `server/internal/resourceaccess/agenticjob/agenticjobaccess.go`.
  - `runGates` (3313) currently runs in the agent's `workDir`. Change it to run in a fresh clone: `git worktree add --detach <gateDir> <headSHA>` under a gate-owned temp root that the agent's process tree never had as a writable path.
  - Re-resolve the spec there (`resolveTaskSpec`, 2832) rather than reusing `g` built before the agent ran. Compare the hash to the dispatched one.
  - Add `func (a *localExecAccess) freshGateDir(headSHA string) (dir string, cleanup func(), err error)`.
- Modify `server/cmd/aiarch-state-mcp/editscope.go:16-21` and `agenticjobaccess.go:2327,3026,6168`: update the R27 comments to name the boundary that now exists.
- Modify `docs/bugs/2026-10-11-agent-task-spec-earmarks.md`: close E3 with the commit SHA.
- Tests:
  - method-assets template test: extend the existing workflow-template golden/structure test, or create `method-assets/workflows_construct_test.go`.
  - App: `server/internal/resourceaccess/agenticjob/freshgate_test.go`.

**Interfaces:**
- **Produces:**
  - construct-job outputs: `candidate_sha`, `agent_ran`.
  - Candidate ref: `refs/aiarch/candidate/<activity_id>/<run_id>`.
  - Local: `freshGateDir`.
- **Consumes:** the existing `edit-scope`, `run-checks --gate`, `record-check-run` CLI verbs, unchanged.

- [ ] **Step 1: Write the failing tests**

```go
// method-assets: parse the rendered template as YAML.
func TestConstructGateRunsOnSeparateJob(t *testing.T) {
	// jobs.gate exists; jobs.gate.needs == "construct"; jobs.gate.if contains "!cancelled()"
	// no step in jobs.construct runs "edit-scope", "run-checks", or "record-check-run"
	// jobs.gate has its own checkout step whose ref is "${{ needs.construct.outputs.candidate_sha }}"
	// jobs.gate re-runs "task-spec" and does not use actions/download-artifact for spec.json
}
func TestConstructGateRecordsRedWhenAgentProducedNothing(t *testing.T) {
	// a gate step guarded on agent_ran != 'true' || candidate_sha == '' calls record-check-run with cause agent-produced-nothing and exits 1
}
```

```go
// app, local rail: the agent tampers inside workDir after it commits; the gate must not see the tampering.
func TestRunGatesIgnoresAgentWorkdirTampering(t *testing.T) {
	// set up a localGate + repo; commit a clean head; then overwrite workDir/spec.json and an
	// untracked check script in workDir; runGates(g, workDir, head) must judge only the committed tree
	// (verdict red on a seeded scope violation that the tampered spec would have admitted).
}
func TestFreshGateDirIsOutsideAgentTree(t *testing.T) { /* dir not under workDir or parentDir; cleanup removes the worktree */ }
```

- [ ] **Step 2: Run them and confirm they fail.**
  - Platform: `GOWORK=off go test ./... -run ConstructGate` in method-assets.
  - App: `GOWORK=off go test ./internal/resourceaccess/agenticjob/ -run 'FreshGate|Tampering' -p 1`.
  - Expected: FAIL.
- [ ] **Step 3: Implement the template split and `freshGateDir`.** Follow the `aiarch-design.yml.tmpl` `validate:` job (about line 953) as the in-repo precedent, including its warning that a skipped required check counts as passing.
- [ ] **Step 4: Run them and confirm they pass,** plus the full regress in both repos.
- [ ] **Step 5: Commit and tag method-assets `v0.55.0`.** Then, in the app: bump the pin, regenerate the seated workflows, commit, push.

## Task 3: A PreToolUse edit guard seated into every runner

**Evidence:**
- Claude Code docs and "Steering Claude Code" (2026-06-18): hooks are the deterministic layer, while CLAUDE.md, rules and skills are requests the agent can ignore.
- Osmani (2026-04-19) and tdd-guard: block test and gate edits at the tool call.
- Today no hooks are seated (`seat-assets` writes no settings.json).
- This task gives fast, in-loop feedback. Task 2 stays the boundary.

**Files:**
- Create `server/cmd/aiarch-state-mcp/guardedit.go`: subcommand `guard-edit`.
  - It reads the hook JSON from stdin (`tool_name`, `tool_input.file_path` / `notebook_path`, `cwd`) and the spec from `$AIARCH_SPEC_PATH`.
  - Exit 0 means allow. Exit 2 means block, with stderr reading: `edit refused: <path> is outside this task's edit scope (<globs>). Edit only paths inside the scope; if the task truly needs this path, stop and report it — the scope comes from the design, not from you.`
  - It reuses `outsideScope` (editscope.go:351) and `projectstate.IsTestCodePath`.
- Modify `server/cmd/aiarch-state-mcp/main.go` (or wherever the verbs are dispatched): register `guard-edit`.
- Create `method-assets/assets/claude/settings.json` with this hooks block. It is always seated, per `ClaudeFilesFor` in `stepmanifest.go:219`.

```json
{ "hooks": { "PreToolUse": [ { "matcher": "Edit|Write|MultiEdit|NotebookEdit",
  "hooks": [ { "type": "command", "command": "aiarch-state-mcp guard-edit" } ] } ] } }
```

- Modify `aiarch-construct.yml.tmpl`, agent step: set `AIARCH_SPEC_PATH: ${{ runner.temp }}/spec.json` and make sure the `aiarch-state-mcp` binary is on `PATH`.
- Modify the local rail, `writeClaudeSettings` (agenticjobaccess.go:5807) / `claudeSettingsJSON` (5750): set the env var in `claudeCommand` (5686).
  - The project settings.json is read through `--setting-sources project`.
  - Assert the seated hook survives `--settings ../aiarch-settings.json` merging.
- Test: `server/cmd/aiarch-state-mcp/guardedit_test.go`.

**Interfaces:**
- **Produces:** `func guardEdit(stdin io.Reader, specPath, root string) (allow bool, reason string, err error)`, and CLI verb `guard-edit`.
- **Consumes:** `outsideScope(review.SpecEditScope, []scopedPath)`, `projectstate.IsTestCodePath`.

- [ ] **Step 1: Write the failing tests** (table-driven, `TestGuardEdit`):

| case | input | expect |
|---|---|---|
| in scope | `Write internal/engine/foo/foo.go` with scope `internal/engine/foo/**` | allow |
| out of scope | `Edit internal/manager/bar/bar.go` | block, reason contains the path and "outside this task's edit scope" |
| generated test | `Edit internal/engine/foo/foo_scenarios.gen_test.go` | block |
| traversal | `Write ../../outside.go` | block |
| absolute inside root | `/root/internal/engine/foo/x.go` | allow |
| state path | `.aiarch/state/project.json` | allow (`statePathPrefix`) |
| no spec | `AIARCH_SPEC_PATH` unset/missing | allow, warning on stderr |
| Bash tool | `tool_name: Bash` | allow (`TestGuardEditBashNotJudged`; the gate is the boundary) |

Also add `TestSeatedSettingsCarriesGuard` in method-assets: `ClaudeFilesFor(anyStep)` includes `settings.json`, and its PreToolUse matcher contains `Edit` and `Write`.

- [ ] **Step 2: Run them and confirm they fail.** `GOWORK=off go test ./cmd/aiarch-state-mcp/ -run GuardEdit -p 1`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement `guardEdit` and the verb.** Resolve the path with `filepath.Clean(filepath.Join(cwd, p))`, then `filepath.Rel(root, …)`. A result that starts with `..` means block.
- [ ] **Step 4: Run them and confirm they pass.** Full regress. Then one local-rail dry run (`CONSTRUCTION_DRYRUN`) to confirm the hook fires: the trace shows a blocked Edit on a seeded out-of-scope path.
- [ ] **Step 5: Commit** (app verb, then platform settings asset). Release method-assets together with Task 2's tag if they ship in sequence.

## Task 4: Ban lint suppression and test-mode detection in hand-written code (framework-go/arch)

**Evidence:**
- ImpossibleBench and EvilGenie catalogue special-casing of tests and hiding state.
- Tan (2026-11-14): make the bad pattern impossible to write.
- Today golangci allows `//nolint`, and nothing stops production code from branching on `testing.Testing()`.

**Files:**
- Create `framework-go/arch/antigaming.go`: `func CheckAntiGaming(root string, handWritten func(path string) bool) []fileLayoutViolation`. It only scans the hand-written files the file-layout gate already lists.
- Rule IDs (register in `ruleids.go`, with remediation text in Task 1's map):
  - `ARCH-NO-NOLINT`: a `//nolint` comment.
  - `ARCH-NO-BUILD-CONSTRAINT`: `//go:build` or `// +build`.
  - `ARCH-NO-TEST-DETECT`: an import of `testing` from non-test code; a call to `testing.Testing`; `flag.Lookup("test.` in strings; any use of `os.Args[0]` together with a `.test` suffix.
  - `ARCH-NO-ENV-BRANCH-ON-CI`: `os.Getenv` with a literal `"CI"`, `"GITHUB_ACTIONS"` or `"AIARCH_*"` in a Manager, Engine or ResourceAccess package.
- Wire it into the seated `TestFileLayout`, or add `TestAntiGaming` to `method-assets/assets/scaffold/aiarch_arch_test.go.tmpl` and extend `archGateRun` (`server/internal/engine/review/reviewengine.go:615`) to include it.
- Also run it over archistrator's own code from `server/internal/arch_test.go`. Expect real hits and fix them in the same task; never waive.
- Test: `framework-go/arch/antigaming_test.go` with fixtures under `testdata/antigaming/`.

- [ ] **Step 1: Write the failing tests.** Add one fixture per rule that must fire, and one clean fixture. Also add a fixture where `null.gen_test.go` (generated) contains `//go:build`, which must NOT fire. Assert the violation's `Rule` and `File`, and that `Remediation(rule) != ""`.
- [ ] **Step 2: Run them and confirm they fail.**
- [ ] **Step 3: Implement it using `go/parser` with comments.** For comments and imports, use AST walks, not regexes. For `os.Getenv` literals, match the CallExpr.
- [ ] **Step 4: Run them and confirm they pass.** Then run the gate over the app (`GOWORK=off go test ./internal/ -run 'TestFileLayout|TestAntiGaming'`), fix every hit, and run the full regress.
- [ ] **Step 5: Commit and tag** (framework-go next minor, then method-assets). Bump the app pins, commit, push.

## Task 5: Measure Wave 1 on the bench

**Files:**
- Create `archistrator-bench/experiments/plans/<id>.md`.
- Append to `analysis/todomvc/ledger.jsonl`.

- [ ] **Step 1: Write the experiment plan** per `experiments/PROTOCOL.md` §6 (line 313).
  - Primary metric: the number of construction attempts per activity before green (a lower attempt count is the predicted effect of remediation text).
  - Guard metrics: T0 and T1 must not regress.
  - k ≥ 3 runs, because infrastructure noise alone moved Terminal-Bench by 6 points (Anthropic, "infrastructure noise").
- [ ] **Step 2: Run the baseline (current main) and the treatment (Wave 1 pins).** Stay within the ≤$150-per-run budget.
- [ ] **Step 3: Record the outcome in the ledger.** Accept only under the PROTOCOL decision rule at line 322.

---

# Wave 2 — Measure whether the tests catch anything (one plan per item, written after Wave 1 lands)

## 2a. A mutation-score gate on integration

- **Why:**
  - `test-discriminate` (app-generator `cmd/testgen/discriminate.go`) only nulls whole operations, so a scenario that asserts "returned something" survives every subtler bug.
  - Meta's ACH (FSE 2025, arXiv 2501.12862) shows that tests chosen by mutation score, not coverage, keep 2× more useful tests; 73% were accepted.
- **Shape:**
  - Extend `testgen -discriminate` from nulling whole operations to operator-level mutants of the component's hand-written files: conditional boundaries, negated conditions, return-value swaps, removed statements.
  - Mutate only the files changed in the activity.
  - A new check `test-mutation` reports `TP-MUTANT-SURVIVED <component> <file:line> <mutation>` and fails below a threshold the review policy carries.
- **Design question to settle first:** run an existing Go mutation tool (gremlins, go-mutesting; check that each still compiles with Go 1.26) on the generated scenario package, or emit mutants ourselves through the null-switch machinery (`emit_null.go`).
  - Recommendation: our own emitter. It reuses `AIARCH_NULL_OPS`-style switching, stays offline (sandbox ruling), and keeps rule IDs consistent.
- **Who acts on a survivor:**
  - The fix is a better test plan, so a surviving mutant routes back to the test-plan task as a send-back, not to construction.
  - Because the oracle is written by an agent, this is the main check on the test-engineer's expected values.
- **Measure:** the mutation score per component on the bench before and after; the T0 escape rate.

## 2b. Schema-derived property tests (generated, black-box)

- **Why:**
  - Anthropic, "Agentic Property-Based Testing" (2026-01-14; arXiv 2510.09907) found real bugs in numpy and similar libraries.
  - The Claude Code team runs property and differential tests as standard verification (2026-11).
  - AWS Kiro turns requirements into properties.
  - Archistrator already owns the type schemas, so it can generate input generators for free.
- **Shape:**
  - modelgen emits a `rapid`-style generator per model type.
  - testgen emits, without any agent involvement:
    - (i) a codec round-trip property for every contract type;
    - (ii) an idempotency property for every op the design marks idempotent;
    - (iii) a state-machine property for every manager workflow derived from the dynamic views: random legal sequences of ops through the real API must never produce an error class the contract doesn't declare.
  - Fully generated and contract-only, consistent with the 2026-12-04 test-plan rulings.
- **Where an agent fits:** the test-engineer may propose named invariants in the STP, as a new typed slot that methodcheck validates (rule `TP-INVARIANT-*`). The architect approves them in review. Construction never authors properties.
- **Ruling needed:** does a test-engineer invariant count as a "value" that the 2026-12-04 rulings exclude from activity diagrams? Proposed: invariants live on the STP, not on the diagrams, so no conflict.

## 2c. A benchmark of the pipeline with hidden acceptance

- **Why:**
  - UTBoost (arXiv 2506.09289): 15.7% of patches that "pass" SWE-bench were wrong.
  - METR (2026-03-10): about half of test-passing agent PRs would not be merged.
- **Shape:** the bench's T0 Playwright acceptance already serves as the hidden test. Add a second hidden layer: a maintainer-style merge rubric, applied by a judge on a different model (T2-like). Report pass^k (every run succeeds), not pass@k (any run succeeds).

---

# Wave 3 — Independent review, the agent can see the app, gates match, upkeep

## 3a. An independent construction reviewer

- **Gap:** reviewEngine runs agent reviewers only on mission, glossary, core use cases and architecture. Code, STP and testing reviews rely on gates plus a human, or are auto-approved under `vibes`.
- **Evidence:**
  - Anthropic harness design (2026-03-24): the generator rates its own work generously; a separate, calibrated evaluator works.
  - The Claude Code team's reviewer reads REVIEW.md from the BASE branch, so a PR can't change its own judge.
  - LLM judges are reliable for triage and less so as a correctness gate (arXiv 2603.00539).
- **Shape:**
  - A fresh-context `code-reviewer` agent on a different model tier from the writer.
  - Rubric seated from the base commit, built from `the-method-code-health` plus the frozen contract.
  - Output is a typed verdict with file:line citations.
  - Its power is limited to sending work back (it consumes the existing retry budget of 3); it never approves. Approval stays with the gates and the human policy.
- **Measure:** bench T2 and the rate at which escaped bugs are caught.

## 3b. Agents can see and run the app

- **Gap:** construction agents get only `run_checks`.
- **Evidence:**
  - Cherny: giving Claude a way to verify its work is his top tip (an estimated 2–3× quality gain).
  - OpenAI: a per-worktree logs/metrics/traces stack queryable with LogQL/PromQL, plus CDP.
  - Anthropic: browser testing "dramatically improved" bug detection.
- **Shape:**
  - A `verify` skill and MCP verb that boots the composed app in a dry-run profile and replays one scenario.
  - It returns the OTel spans and logs for that run as a compact digest (head and tail only, full output to a file).
  - Frontend activities get Playwright screenshots.
  - It runs offline, inside the sandbox.

## 3c. Built apps get archistrator's gates

- **Gap:** built apps get scaffold `golangci.yml` at gocyclo 15, without gocognit, nestif, funlen, maintidx or interfacebloat. paramguard and the `arch_*_test` files are app-only and never seated.
- **Evidence:** Tan reports that agents copy whatever patterns exist and fix every warning, so stricter gates are cheap with agents. Böckeler makes the same point.
- **Shape:**
  - Bring the scaffold up to the platform config.
  - Move paramguard into `framework-go/arch` as a seated rule.
  - Add a drift test that fails if the scaffold config is looser than the platform's.

## 3d. Garbage-collection and doc-gardening agents

- **Evidence:** OpenAI's recurring background tasks open small refactor and doc-fix PRs against the "golden principles"; most are auto-merged. This replaced manual cleanup that took about 20% of team time.
- **Shape:**
  - A scheduled job per project that runs a read-only scan: stale specs and skill references, dead rules, doc registry entries whose `EnforcedBy` rule no longer fires.
  - It opens one small, scoped fix per finding, through the normal edit-scope and gate path.

## 3e. A TLA+ model of the pump and dispatch protocol

- **Why:**
  - Two pump double-start bugs and the child-start race (2026-09-12, 2026-10-02) are exactly the class of bug model checking finds.
  - Datadog (2026-03-09) layers TLA+, deterministic simulation and model checking, and says the spec effort paid off.
- **Shape:** a hand-written `docs/formal/pump.tla` with TLC run in CI. Invariants: at most one live pump per project, and no activity started twice. This is limited to the dispatcher, not general code.

## 3f. Remove harness pieces to see which ones still pay

- **Evidence:** Anthropic (2026-03-24) dropped sprints and context resets once newer models stopped needing them. Generated context files lowered success (arXiv 2602.11988).
- **Shape:** one bench experiment per prompt-surface component (a skill, a command section, an agent charter paragraph). Delete it, measure, and keep it only if T0 or attempts-to-green regress.

---

## Sources (fetched 2026-12-04)

- **OpenAI, "Harness engineering"** (2026-02-11): https://openai.com/index/harness-engineering/
- **Anthropic:**
  - "Effective harnesses for long-running agents" (2025-11-26): https://www.anthropic.com/engineering/effective-harnesses-for-long-running-agents
  - "Harness design for long-running apps" (2026-03-24): https://www.anthropic.com/engineering/harness-design-long-running-apps
  - "Demystifying evals for AI agents" (2026-01-09): https://www.anthropic.com/engineering/demystifying-evals-for-ai-agents
  - "Agentic property-based testing" (2026-01-14): https://www.anthropic.com/research/property-based-testing
  - "Building verification loops in Claude Code with skills" (2026-07-22): https://claude.com/blog/building-verification-loops-in-claude-code-with-skills
  - "Steering Claude Code" (2026-06-18): https://claude.com/blog/steering-claude-code-skills-hooks-rules-subagents-and-more
- **Lauren Tan, "All Code Is Slop (Except Mine)"** (AI Engineer, 2026-11-14), secondary summary: https://www.teamday.ai/ai/lauren-tan-spacexsi-grok-bot-11000-agent-prs-lint-rules
- **Böckeler:**
  - Harness engineering (2026-04-02): https://martinfowler.com/articles/harness-engineering.html
  - Sensors (2026-05-27): https://martinfowler.com/articles/sensors-for-coding-agents.html
- **Meta ACH, mutation-guided test generation** (FSE 2025): https://arxiv.org/abs/2501.12862
- **ImpossibleBench:** https://arxiv.org/abs/2510.20270 · **METR reward hacking:** https://metr.org/blog/2025-06-05-recent-reward-hacking
- **METR, SWE-bench-passing PRs not mergeable** (2026-03-10): https://metr.org/notes/2026-03-10-many-swe-bench-passing-prs-would-not-be-merged-into-main/
- **Context files reduce performance:** https://arxiv.org/abs/2602.11988
- **Datadog, harness-first agents** (2026-03-09): https://datadoghq.com/blog/ai/harness-first-agents
- **Osmani, Agent harness engineering** (2026-04-19): https://addyosmani.com/blog/agent-harness-engineering/
