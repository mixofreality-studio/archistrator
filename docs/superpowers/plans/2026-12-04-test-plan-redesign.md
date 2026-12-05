# Test-Plan Redesign Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the test-plan step (stp) unable to fail for structural reasons: the platform derives scenarios, steps, obligations and a typed plan form; the test engineer fills only values and choices; one engine with one predicate per concept checks the fill at design time (∃) and plan time (∀); tests are black-box (no seeding) and use-case diagrams carry sequencing only.

**Architecture:** Seven independently shippable stages, each a platform release plus an APP pin bump. S1–S3 change the wire (typed `Expect`), delete seeding, and cut the diagram to sequencing. S4 adds a new read-only library `framework-go/testplan` (access, surface, obligations, discharges, form, witness). S5 moves the design-time twins onto that engine with typed owners and remedies and adds the upstream route. S6 replaces the binding record with form + fill, `Check`, `testgen.Lower` and per-op discrimination. S7 makes the rule algebra blocking in CI. A final stage restarts the todomvc bench loop.

**Tech Stack:** Go 1.25 (sealed-interface sum types, `gochecksumtype`, `go/ast`, `go/types`), JSON Schema (`oneOf` + `x-go-sumtype`, modelgen), TypeScript/React (discriminated unions + `assertNever`), Playwright, method-assets markdown prompts, the bench analysis in TypeScript/vitest.

**Spec:** `docs/superpowers/specs/2026-12-04-test-plan-redesign.md` (binding; cited as SPEC §n). Background: `docs/superpowers/specs/2026-12-04-test-plan-step-review.md` (REVIEW §n) and the conventions of `docs/superpowers/plans/2026-11-06-fpc-0-index.md`. Executors read the spec section a task cites; this plan records only the decisions the spec leaves open and the exact files, names, tests and commands.

**Founder decisions after the spec (binding):** the spec is approved as written, including setup through the component's own layer only (SPEC §5.3) and Bash removed from the test-plan task (SPEC §10.1). A stub/fake service for read-only external feeds (SPEC §16) is **DEFERRED**: no stage needs it (neither todomvc nor archistrator has such a component), so this plan does not build it.

---

## Global Constraints (every task's requirements include these)

**GC-1 Declarative-only agent inputs.** An agent never writes code that runs inside a test, a gate, or a generator. The only agent-authored artifacts in the test pipeline are typed records in `project.json` (`testPlan`, `acceptancePlan`, `uiDesign`, `deliverySurfaces`). Every record is complete by schema: `required` on every field that carries an assertion, and non-emptiness enforced in Go at the record verb (`required` is presence-only; see memory "contract strictness"). A record that could describe a vacuous test is unrepresentable, not merely refused.

**GC-2 Sum types for every choice; exhaustive handling everywhere.**
- Go: a closed choice is a sealed interface with an unexported marker method and a `//sumtype:decl` comment; every variant is a struct; every `switch v := x.(type)` over it has no `default` and is checked by `gochecksumtype` (already in the lint set). JSON wire form is `{"kind": "<variant>", ...}` via a generated `UnmarshalJSON` that refuses unknown kinds. modelgen emits these from JSON Schema `oneOf` + `discriminator.propertyName = "kind"` (Plan 1 Task 1.1 adds that capability if absent).
- TypeScript: discriminated unions on `kind`, consumed only through a `switch` whose `default` is `assertNever(x)`.

**Wire envelope [resolved].** "`{"kind": "<variant>", ...}`" is realised as the house envelope already used by `methodcheck/bindings.go` and modelgen: `{"kind": "<variant>", "model": {...}}` (`marshalEnvelope`/`openEnvelope`). Every new sum in this plan (`Expect`, `Fill`, `EnvStep`, `PathSeg`, `RefSource`, `Discharge`, `Remedy`, …) uses it.

**Root-cause fixes, never weaken a gate.** A failing gate is fixed at its cause. No rule is downgraded, skipped, or given a tolerant decode to make a task pass. A rule is deleted only in the same commit that lands the rule or the unrepresentability that replaces it (SPEC §6). The one sanctioned exception is UC-PATH-OUTCOME-DISTINCT, which SPEC §14 S3 and §15.6 delete in S3 explicitly, before DISC/DISC-E land in S5/S6 (preflight F-27; the spec wins).

**Renamed or deleted rule ids [preflight F-13].** A commit that renames or deletes a rule id updates every reference to it in that repo in the same commit: Go code and tests, testdata, prompts, `method-assets/doctrine/registry.json`, workflow files and own `ruleWaivers`. Before committing, the executor runs `grep -rn '<old id>' $PLAT` (and `$APP` for an APP commit), excluding `.git`, and records "zero hits" per old id in the commit body. The APP side of a PLAT rename lands in the APP task named for it.

**Build green at every task end.** A task that changes a package's exported surface or removes a field or type ends with an explicit build-and-vet step naming the affected modules, and it is not committed until that step is clean. `go build ./...` and `go vet ./...` at a module root are allowed (they compile and do not run tests; the "never `./...`" rule below is about `go test`). `go vet` is used because it also compiles the test files. "Affected modules" means the edited module plus every module whose code the edit can break at the pins it resolves. A downstream PLAT module resolves the released upstream under `GOWORK=off`, so it stays green; under the PLAT workspace it may not build until the task named in its consumer list lands. The preflight accepted exactly these workspace windows, each inside one stage with no release between: testgen and scenariohost between 2.1 and 2.3 (P24, P25), and testgen between 3.3 and 3.5 (P38). Testgen between 1.1 and 1.2 is the same class (the retyped `Expect` is consumed by the next task) and is accepted on the same terms. Every other red window was closed by moving work (F-02, F-04, F-12, F-18).

**Commits.** Author `David Marne <davemarne@gmail.com>` in both repos (PLAT's repo-local identity is "uitests": always pass `-c user.name="David Marne" -c user.email=davemarne@gmail.com`). Stage with explicit paths only (`git add <path> <path>`; never `-A`, `.`, or a directory glob). Every message ends with exactly:
```
Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>
Claude-Session: https://claude.ai/code/session_01WNRKaz39jDFP5QpjCTpZWY
```
Never reset, rebase or stash on a shared tree; check `ListAgents` and `git fetch` before any push to a main branch (fpc-0 GC-8).

**Go environment.** Every Go command runs with
```bash
export PLAT=/Users/davidmarne/mixofrealitystudio/fpcwt/archistrator-platform
export APP=/Users/davidmarne/mixofrealitystudio/archistrator/.claude/worktrees/first-pass-correctness-plan
export TMP=/Users/davidmarne/.claude/jobs/a7cfb4f6/tmp
export GOMODCACHE=$TMP/tprd-gomodcache GOFLAGS=-modcacherw   # a fresh cache for this plan; never ~/go/pkg/mod
export GOPRIVATE=github.com/mixofreality-studio/archistrator-platform   # never ask proxy.golang.org for an unpublished version
```
- A task that changes one PLAT module tests it with `GOWORK=off`.
- A task in a downstream PLAT module that consumes an unreleased upstream change uses the plan's PLAT workspace `GOWORK=$TMP/tprd-plat.work` [resolved: PLAT's own `go.work` omits `framework-go-app-generator` and `framework-go-projectmodel`]. Create it once:
  ```bash
  { echo "go 1.25.4"; echo "use ("; for m in framework-go framework-go-app-generator framework-go-conformance framework-go-projectmodel framework-go-scenariohost method-assets framework-go-infrastructure-github framework-go-infrastructure-postgres framework-go-infrastructure-temporal framework-go-infrastructure-otel framework-go-infrastructure-keycloak framework-go-infrastructure-llm framework-go-http-generator framework-go-mcp-generator; do echo "  $PLAT/$m"; done; echo ")"; } > $TMP/tprd-plat.work
  ```
  The file does not exist yet; create it before Task 1.2 [preflight F-32].
- APP over unreleased PLAT runs through `$TMP/ws-gotest.sh <go args>` (workspace mode, cwd `APP/server`). After a release, APP runs `GOWORK=off`. [preflight F-32] `ws-gotest.sh` sets its own `GOMODCACHE=$TMP/loop2-gomodcache` and `GOCACHE=$TMP/loop2-gocache` and overrides the export above. That is accepted: the script is session-owned and isolated from `~/go`. `$TMP/tprd-gomodcache` applies to every other Go command.
- Run ONLY the packages a task changes (`-run` the named tests, then the touched packages once). Never `./...` at a module root, never the full APP suite: they take hours.
- Lint the touched packages with golangci-lint **v2.13.2**: `cd <module> && GOWORK=off golangci-lint run ./<pkg>/...` (0 issues). `gochecksumtype` is in the set.

**Own project conforms.** Every schema change conforms archistrator's own `.aiarch/state/project.json` in the same stage (memory "break freely, update own state": no compat shims, no tolerant decode). New rule families are Error for every project; the own project carries them as Warnings only through `ruleWaivers` entries with `"expires": "2026-12-31"` (FPC ruling 8). A waiver on a deleted rule id is removed in the commit that deletes the rule.

**Sum types used across packages [resolved].** `gochecksumtype` requires every variant in the interface's package. So the S1 `Expect` sum lives in `methodcheck` while bindings live there, and in S6 `Returns`/`Fails`/`Succeeds` become `testplan.Fill` variants with the same wire kinds (`returns`, `fails`, `succeeds`) and the same model shape, so a recorded expect decodes unchanged.

## Review Focus

1. **A fill recorded, then the contract changes under it** (an op gains a parameter). Expected: STALE-MISSING Error on the new hole, STALE-EXTRA Warning on a vanished hole, never a silent pass. Pinned by Task 6.2 `TestCheck_StaleMissingIsError`, `TestCheck_StaleExtraIsWarning`.
2. **A JSON value sent as a JSON-encoded string** (`"{\"active\":0}"` where an object is required): the 52-of-60 decode class. Expected: VALUE refusal naming the hole and the schema path. Pinned by Task 1.1 `TestExpect_StringResultRefused` and Task 6.2 `TestCheck_StringEncodedJSONRefused`.
3. **A reference to a later step or to the step's own result as an input.** Expected: it is not in the hole's `RefTargets`, so the fill is refused. Pinned by Task 4.5 `TestForm_RefTargetsOnlyEarlier` and Task 6.2 `TestCheck_RefNotInCatalogRefused`.
4. **A cyclic mint chain** (creating X needs Y's id, creating Y needs X's id). Expected: `Form` terminates and PRE-E names the cycle. Pinned by Task 4.3 `TestObligations_CyclicMintTerminates` and Task 5.2 `TestUnsatisfiable_PreE_Cycle`.
5. **A partial fill reaching the write verb.** Expected: `checkTestPlan(partial:true)` summarises missing holes in one line; `recordPhaseArtifact` never accepts a partial fill. Pinned by Task 6.11 `TestRecordPhaseArtifact_RefusesPartialFill`.

---

## File map

PLAT (`$PLAT`, branch `fpc/main`):
- `framework-go/methodcheck/`: `expect.go` (S1, moved out in S6); `project.go`, `bindings.go`, `rules_testplan*.go` (incl. `rules_testplan_v2.go`, `rules_testplan_probes.go`, `rules_testplan_distinguishable.go`), `rules_acceptance.go`, `resourceseed.go` (deleted S2), `rules_uc_path.go`, `rules_uc_door.go`, `rules_usecase_io.go`, `rules_statevalidation.go` (SYS-LEAF-UNOBSERVED, SYS-RESOURCE-UNREAD), `rules_contract.go` (S6), `scenario_adapter.go`, `readonly.go`, `validate.go`, `testdata/*.json`.
- `framework-go/scenario/`: `scenario.go`, `classify.go`, `derive.go`, `acceptance.go`, `testdata/*`.
- `framework-go/testplan/` (new, S3–S7): `migrate/strip.go`, `migrate/convert.go`, `access.go`, `surface.go`, `obligation.go`, `discharge.go`, `capabilities.go`, `hole.go`, `fill.go`, `fillwire.go`, `form.go`, `formschema.go`, `record.go`, `unsatisfiable.go`, `witness.go`, `finding.go`, `remedy.go`, `remedyapply.go`, `check.go`, `principal.go`, `disc.go`, `zero.go`, `acceptance.go`, `rulespec.go`, `teach.gen.go`, `testdata/{kits,halts}/`, `testdata/archives.txt`.
- `framework-go/validate/` (new, S5): `validate.go`.
- `framework-go/cmd/stripobs/` (S3), `framework-go/cmd/testplan-baseline/` (S4), `framework-go/cmd/gen-teach/` (S6).
- `framework-go-app-generator/`: `testgen/{testgen.go,lower.go,emit_go.go,emit_steps.go,emit_arrange.go,emit_null.go,emit_playwright.go,emit_rest.go,emit_mcp.go,emit_acceptance*.go,tsruntime/runtime.ts}`, `cmd/testgen/discriminate.go`, `composegen/emit_arrange_http.go`, `modelgen/testdata`, `composegen/testdata`, `testgen/testdata`.
- `framework-go-scenariohost/{arrange.go,arrangeserver.go,cmd/webscenarios/main.go,results.go}` and the seed tests `{arrange,arrangeserver,gitreset,postgresreset}_test.go`.
- `framework-go-conformance/`: `testdata/todomvc/{project.json,README.md}`, `seedresource_test.go` (deleted), `noseed_test.go`, `testplan_fill_test.go`, `generator_agreement_test.go`, `usecase_wire_prompts_test.go`, `critique_prerequisites_test.go`, `slotprefix_test.go`.
- `method-assets/`: `assets/claude/commands/{service,frontend,acceptance}-test-plan.md`, `{core-use-cases-draft,core-use-cases-critique,add-use-case,system-draft,system-critique,service-detailed-design,service-integration,frontend-integration,testing-harness-detailed-design,testing-harness-construction,testing-perf-detailed-design}.md`, `agents/{test-engineer,system-architect}.md`, `skills/{the-method-testing,the-method-core-use-cases,the-method-architecture,the-method-service-contract,the-method-review-routing}/SKILL.md`, `doctrine/registry.json`, `lifecycles.json`, `stepmanifest.go`, `stepmanifest.gen.go`, `cmd/gen-stepmanifest/`, `testplan_prompts_test.go`, `designgate_prompts_test.go`, `usecase_prompts_test.go`, `stepmanifest_test.go`, `lifecycles_test.go`.
- `.github/workflows/platform-checks.yml`, `.github/workflows/release-gate.yml` (S7).

APP (`$APP`):
- `.aiarch/state/project.json` (`serviceContracts.projectStateAccess.$defs`, `serviceContracts.deliveryManager.$defs`, `serviceContracts.mcpClient.$defs`, `serviceContracts.reviewEngine.$defs.SpecCheckSource`, diagrams, `phaseArtifacts.testPlan` (33 plans; own `phaseArtifacts.acceptancePlan` is absent), `ruleWaivers`).
- `server/internal/resourceaccess/projectstate/{projectstateaccess.go,contract.gen.go}`, `server/internal/manager/delivery/{deliverymanager.go,deliveryactivity.go,contract.gen.go}`, `server/internal/engine/review/{reviewengine.go,contract.gen.go}`.
- `server/cmd/aiarch-state-mcp/{tools.go,constructverbs.go,recordtestplan.go,scenarioverbs.go,validate.go,state.go,crossartifact.go,checks.go,refusals.go,staleness.go,checktestplan.go,testplanform.go,planblocker.go}`, tests and `testdata/`.
- `server/cmd/server/arrange.gen.go` (regenerated).
- `webApp/src/components/usecase/{ActivityNode.tsx,ActivityFlow.tsx,UseCaseWalkthrough.tsx,nodeDims.ts}`, `webApp/src/contracts/{schema.ts,types.ts,wire.ts,useCaseViews.ts}`, `webApp/src/components/construction/renderers/{ScenarioBrowser.tsx,scenarioPresentation.ts,ScenarioPlanView.tsx,ScenarioRow.tsx}`, `webApp/scripts/{use-case-coverage,scenario-row}.test.mjs`.

BENCH (`/Users/davidmarne/mixofrealitystudio/archistrator-bench`): `analysis/todomvc/2026-12-testplan-baseline.md` (S4), `src/analysis/stpCriteria.ts` + `test/stpCriteria.test.ts` (S8; bench tests are flat under `test/`).

---

## Stage S1 — Wire quick wins (SPEC §14 S1)

### Task 1.1: `Expect` sum in methodcheck

**Files:**
- Create: `$PLAT/framework-go/methodcheck/expect.go`, `expect_test.go`
- Modify: `$PLAT/framework-go/methodcheck/project.go` (delete `TestExpect` at :851-855; `StepBinding.Expect`, `StepBinding.Before`, `Probe.Expect`), `bindings.go` (`ContractCall.Expect`; strict decode), every reader of `TestExpect` in `rules_testplan*.go`, `rules_acceptance.go`
- Modify: `$PLAT/framework-go/methodcheck/testdata/*.json` carrying `"expect"`/`"before"`, rewritten by a scratch converter at `$TMP/expectmigrate/main.go` (raw JSON, imports nothing from PLAT; never committed)

**Interfaces (Produces):**
```go
type ExpectKind string // "returns" | "fails" | "succeeds"
//sumtype:decl
type Expect interface{ Kind() ExpectKind; isExpect() }
type Returns struct{ Value json.RawMessage `json:"value"` }  // a subset of the result
type Fails struct{ Code string `json:"code"` }              // "" allowed only when the contract declares no error model
type Succeeds struct{}
func UnmarshalExpect(raw []byte) (Expect, error) // envelope; unknown kind → `unknown kind "<k>" (want returns|fails|succeeds)`
// StepBinding.Expect Expect; StepBinding.Before Expect (nil = absent; deleted in S6); Probe.Expect Expect; ContractCall.Expect Expect
```
Converter mapping: `errorExpected:true` → `fails{code:errorCode}`; `result:""` and not error → `succeeds`; otherwise `returns{value: json.Unmarshal(result)}`. [preflight F-23] A result that does not parse as JSON (e.g. the bare string `activity/C-SCA`) becomes `returns{value:"<s>"}` only when the op's result schema in the same document's contract is `{"type":"string"}`. Otherwise it is reported, not guessed.
Rule semantics (existing ids, now on the sum): TP-EXPECT refuses `Fails` on an op with `Error=false` and `Succeeds` on an op with a `Result` (a `ContractCall` arrange may `Succeeds`); TP-EXPECT-REQUIRED refuses a missing expect and a `Returns` whose value is empty, `null` or `{}` [resolved: "non-empty" = not those three; `[]`, `0`, `false` are legal values].

- [ ] **Step 1: Write the failing tests** in `expect_test.go` and `rules_testplan_test.go`:
```go
func TestExpect_DecodeVariants(t *testing.T)           // three envelopes → Returns{Value:`{"a":1}`}, Fails{Code:"notFound"}, Succeeds{}
func TestExpect_StringResultRefused(t *testing.T)      // {"result":"{\"a\":1}","errorExpected":false} → DecodeProject error naming "expect" and listing returns|fails|succeeds
func TestExpect_UnknownKindRefused(t *testing.T)       // {"kind":"maybe","model":{}} → error contains `unknown kind "maybe"`
func TestTP_Expect_FailsOnErrorlessOp(t *testing.T)    // finding TP-EXPECT, Error
func TestTP_Expect_SucceedsOnResultOp(t *testing.T)    // finding TP-EXPECT, Error
func TestTP_ExpectRequired_EmptyReturnsRefused(t *testing.T) // Value `{}` and `null` → TP-EXPECT-REQUIRED; `[]` → no finding
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./methodcheck -run 'TestExpect_|TestTP_Expect' -count=1` — Expected: FAIL (undefined `Expect`).
- [ ] **Step 3: Implement** `expect.go` with the house envelope; retype the fields; switch every rule reading `TestExpect` to an exhaustive type switch; run the converter over `methodcheck/testdata`.
- [ ] **Step 4: Run** the Step 2 command, then `GOWORK=off go test ./methodcheck -count=1` and `GOWORK=off golangci-lint run ./methodcheck/...` — Expected: PASS, 0 issues.
- [ ] **Step 4b: Build** (exported `TestExpect` removed): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...` — Expected: clean. (framework-go-app-generator resolves the released framework-go under `GOWORK=off`; it is retargeted in Task 1.2.)
- [ ] **Step 5: Commit** `feat(methodcheck): Expect is a sum (returns|fails|succeeds); the JSON-in-a-string result is gone`

### Task 1.2: Generators, host and the todomvc fixture consume `Expect`

**Files:**
- Modify: the `Expect` readers in `$PLAT/framework-go-app-generator/testgen/`: `emit_go.go` (:699-700 `expectJSON` → `expectSpec(e methodcheck.Expect) string`), `emit_steps.go` (:32, :41 `Expect.ErrorExpected`, :46, :84-92), `emit_arrange.go` (:175), `emit_playwright.go` (:210, :297, :387), `emit_acceptance_playwright.go` (:160, :255, :265); `testgen/tsruntime/runtime.ts` (the runtime matcher reads the envelope); `testgen/testdata/*.json`. (`emit_rest.go` and `emit_mcp.go` read no `Expect` and are not edited.)
- No scenariohost edit: `grep -rn TestExpect $PLAT/framework-go-scenariohost` is empty. Its tests run in Step 4 only as a regression check.
- Modify: `$PLAT/framework-go-conformance/testdata/todomvc/project.json` (9 plans, via `$TMP/expectmigrate`)

**Interfaces:** Consumes Task 1.1's `Expect`. The generated Go `expect(t, id, seq, out, err, spec)` reads `spec` as the envelope; `Returns` is a subset match (unchanged comparator), `Fails` asserts a non-nil error and, when `Code != ""`, its code, `Succeeds` asserts a nil error and ignores the result.

- [ ] **Step 1: Write the failing tests** in `testgen/emit_go_v2_test.go`:
```go
func TestEmit_ExpectReturnsIsSubsetMatch(t *testing.T) // generated test passes on a superset result, fails on a differing field
func TestEmit_ExpectFailsChecksCode(t *testing.T)      // Fails{Code:"notFound"} fails against a nil error and against code "conflict"
func TestEmit_ExpectSucceedsIgnoresResult(t *testing.T)
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go test ./testgen -run TestEmit_Expect -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** the emitter and runtime changes; convert testgen testdata and the todomvc fixture.
- [ ] **Step 4: Run** Step 2, then `GOWORK=$TMP/tprd-plat.work go test ./testgen -count=1`; `cd $PLAT/framework-go-scenariohost && GOWORK=$TMP/tprd-plat.work go test . -count=1`; `cd $PLAT/framework-go-conformance && GOWORK=$TMP/tprd-plat.work go test -run 'TestFixtures_LoadUnderProjectmodelAndMethodcheck|TestConformance_Chain' -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (closes the 1.1 workspace window): `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./...`; the same two commands in `$PLAT/framework-go-scenariohost` and `$PLAT/framework-go-conformance` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testgen,conformance): consume the Expect sum`

### Task 1.3: Prompts teach the sum and the dry run

**Files:**
- Modify: `$PLAT/method-assets/assets/claude/commands/{service,frontend,acceptance}-test-plan.md`, `skills/the-method-testing/SKILL.md`, `agents/test-engineer.md` (tools: add `mcp__aiarch-state__checkTestPlan`), regenerate `stepmanifest.gen.go` (`cd $PLAT/method-assets && GOWORK=off go run ./cmd/gen-stepmanifest`)
- Test: `$PLAT/method-assets/testplan_prompts_test.go`, `stepmanifest_test.go`

Prompt content: every expect example becomes an envelope (`{"kind":"returns","model":{"value":{...}}}`, `fails`, `succeeds`), the string `"result":` example is deleted, and the procedure says "call `checkTestPlan` until it reports nothing, then `recordPhaseArtifact` once".

- [ ] **Step 1: Write the failing tests:**
```go
func TestPrompts_TeachExpectSum(t *testing.T)            // each *-test-plan.md contains `"kind":"returns"` and no `"result":` and no `errorExpected`
func TestPrompts_TestPlanDryRunsBeforeRecording(t *testing.T) // each *-test-plan.md names checkTestPlan before recordPhaseArtifact
func TestManifest_TestPlanStepsGrantCheckTestPlan(t *testing.T) // service/frontend/acceptance-test-plan manifests list mcp__aiarch-state__checkTestPlan
```
(The first two pins are retargeted at the testing SKILL in Task 6.13, when the commands become pointers [preflight F-24].)
- [ ] **Step 2: Run** `cd $PLAT/method-assets && GOWORK=off go test . -run 'TestPrompts_TeachExpectSum|TestPrompts_TestPlanDryRuns|TestManifest_TestPlanStepsGrant' -count=1` — Expected: FAIL.
- [ ] **Step 3: Edit** the prompts and charter; regenerate the manifest.
- [ ] **Step 4: Run** Step 2, then `GOWORK=off go test . -count=1` — Expected: PASS.
- [ ] **Step 5: Commit** `feat(method-assets): test-plan prompts teach the Expect sum and checkTestPlan`

### Task 1.4: APP schema, codec, own plans and renderers on `Expect`

**Files:**
- Modify: `$APP/.aiarch/state/project.json`: `serviceContracts.projectStateAccess.$defs.TestExpect` → `Expect` (`oneOf` Returns|Fails|Succeeds, `x-go-sumtype`, discriminator `kind`); `StepBinding.before`/`expect`, `Probe.expect`, `ContractCall.expect` → `$ref: Expect`; the same rename (`TestExpectView` → `ExpectView`, the same `oneOf`) in `serviceContracts.deliveryManager.$defs` and `serviceContracts.mcpClient.$defs`, both of which carry `TestExpectView`; the 33 own plans converted with `$TMP/expectmigrate` (own `phaseArtifacts.acceptancePlan` is absent, so there is no acceptance plan to convert [preflight F-22]).
  [preflight F-23] Converter outcome on own data (1,353 expects): 255 have an empty result and become `succeeds`, and 16 are bare strings. A bare string becomes `returns{value:"<s>"}` only when the op's result schema is `string`, per Task 1.1's mapping. Every remaining case is either resolved from the contract and the component's SRS in this task (the expect becomes the `returns` value the contract and SRS imply), or carried under one dated waiver `{"rule":"TP-EXPECT","expires":"2026-12-31","reason":"ruling 8: own expects converted mechanically; re-authoring scheduled"}`. Both cases cover a `succeeds` on a result-bearing op, which TP-EXPECT refuses, and an unmapped bare string. The commit body lists each waived (plan, scenario, seq).
- Regenerate: `server/internal/resourceaccess/projectstate/contract.gen.go`, `server/internal/manager/delivery/contract.gen.go` (`$TMP/ws-gotest.sh go tool modelgen -project ../.aiarch/state/project.json -root .`); the `mcpClient` `$defs` have no generated Go and reach only `webApp/src/contracts/*` through `npm run gen:api` below
- Modify: `server/cmd/aiarch-state-mcp/recordtestplan.go` (`canonicalPlanRecord`), `server/internal/manager/delivery/deliverymanager.go` (`scenariosToContract`)
- Modify: `webApp/src/contracts/{types.ts,wire.ts,schema.ts}` (`npm run gen:api`), `webApp/src/components/construction/renderers/{ScenarioPlanView.tsx,scenarioPresentation.ts}`: render an expect through `switch (e.kind)` with `default: assertNever(e)`
- Test: `server/cmd/aiarch-state-mcp/recordtestplan_test.go`, `webApp/scripts/scenario-row.test.mjs`

- [ ] **Step 1: Write the failing tests:**
```go
func TestRecordTestPlan_StringResultRefusedNamingKinds(t *testing.T) // a plan with "result":"{...}" → refusal text contains "returns", "fails", "succeeds"
func TestRecordTestPlan_ExpectSumRoundTrips(t *testing.T)            // record → read back → byte-identical canonical plan
```
and in `scenario-row.test.mjs`: a `fails` expect renders as "fails with <code>", `succeeds` as "succeeds", `returns` as the value.
- [ ] **Step 2: Run** `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestRecordTestPlan_StringResult|TestRecordTestPlan_ExpectSum' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**: edit `$defs`, regenerate, convert own plans, update the codec, delivery view and webApp.
- [ ] **Step 4: Run** Step 2; `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestOwnProject|TestAdmit_PassesOwnProject|TestRecordTestPlan' -count=1`; `$TMP/ws-gotest.sh go test ./internal/manager/delivery -run Scenario -count=1`; `cd $APP/webApp && npm run typecheck && npm run lint && node --test scripts/scenario-row.test.mjs` — Expected: PASS.
- [ ] **Step 4b: Build** (generated `TestExpect`/`TestExpectView` types removed): `$TMP/ws-gotest.sh go build ./...` and `$TMP/ws-gotest.sh go vet ./cmd/aiarch-state-mcp ./internal/resourceaccess/projectstate ./internal/manager/delivery` — Expected: clean.
- [ ] **Step 5: Commit** (APP) `feat(projectstate): Expect sum on the wire; own plans converted`

### Task 1.5: `checkTestPlan`, the no-write dry run

**Files:**
- Create: `$APP/server/cmd/aiarch-state-mcp/checktestplan.go`, `checktestplan_test.go`
- Modify: `server/cmd/aiarch-state-mcp/tools.go` (register, construct mode), `recordtestplan.go` (extract the shared gate)

**Interfaces (Produces):**
```go
type checkTestPlanInput struct {
    Component string          `json:"component"`
    Plan      json.RawMessage `json:"plan"` // the same payload recordPhaseArtifact's testPlan field takes
}
func (s *Session) checkTestPlan(in checkTestPlanInput) (string, error) // writes nothing; same function as the record gate
func planGate(raw []byte, component string, rec []byte) (findings []methodcheck.Finding, err error) // extracted from gateTestPlanRecord; both verbs call it
func renderPlanFindings(fs []methodcheck.Finding) string // grouped "scenario <id>:" blocks
```
Rendering rule [resolved: SPEC §14 S1 "drop the TP-BOUND lines"]: when any finding other than TP-BOUND exists, the per-scenario TP-BOUND "has no binding" lines collapse into one line `N scenarios have no binding yet (listed once the findings above are fixed)`. The verdict is unchanged; only the text shrinks.
Tool description: "Check a test plan without writing it. Returns every finding at once, grouped by scenario. Call it until it reports nothing, then record the plan once with recordPhaseArtifact."

- [ ] **Step 1: Write the failing tests:**
```go
func TestCheckTestPlan_WritesNothing(t *testing.T)                 // checkout HEAD and working tree unchanged after a failing and a passing check
func TestCheckTestPlan_SameVerdictAsRecord(t *testing.T)           // for 3 plans (clean, decode-refused, rule-refused): check passes ⟺ recordPhaseArtifact writes
func TestCheckTestPlan_GroupsByScenario(t *testing.T)              // two findings on two bindings → two "scenario <id>:" blocks
func TestCheckTestPlan_TPBoundCollapsedWhenOtherFindings(t *testing.T) // 5 unbound + 1 TP-EXPECT → exactly one TP-BOUND summary line; 5 unbound alone → 5 lines
```
(Task 6.11 rewrites these against form + fill, or deletes the TP-BOUND one, whose subject becomes unrepresentable [preflight F-25].)
- [ ] **Step 2: Run** `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run TestCheckTestPlan -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** the verb on the extracted gate.
- [ ] **Step 4: Run** Step 2, plus `-run 'TestRecordTestPlan|TestPromptSurface'` — Expected: PASS.
- [ ] **Step 5: Commit** (APP) `feat(aiarch-state-mcp): checkTestPlan dry run, findings grouped by scenario`

### Task 1.6: S1 release and verification

- [ ] **Step 1: Lint** the touched PLAT packages: `methodcheck`, `testgen`, scenariohost root, `method-assets` root (golangci-lint v2.13.2, 0 issues).
- [ ] **Step 2: Dry run** `bash $TMP/release-train.sh --dry-run` — Expected: train lists framework-go, framework-go-app-generator, framework-go-scenariohost, method-assets, framework-go-conformance; no proxy query; exits 0.
- [ ] **Step 3: Release:** run the release-train script /Users/davidmarne/.claude/jobs/a7cfb4f6/tmp/release-train.sh (the founder runs it if the agent push is denied). It tags in dependency order, bumps the APP pins, runs `make claude-assets` and `make method-check`, and pushes PLAT, APP and BENCH.
- [ ] **Step 4: Verify** on the released pins: `cd $APP/server && GOWORK=off go test ./cmd/aiarch-state-mcp -run 'TestCheckTestPlan|TestRecordTestPlan|TestOwnProject|TestAdmit_PassesOwnProject' -count=1` and `GOWORK=off make gen-models-check` — Expected: PASS, no diff. Optional measurement (SPEC §14 S1): a replay of one RUN-039..044 stp harvest through `checkTestPlan` shows zero decode refusals.

---

## Stage S2 — Delete seeding (R2; SPEC §11.2)

### Task 2.1: methodcheck drops `SeedResource`

**Files:**
- Delete: `$PLAT/framework-go/methodcheck/resourceseed.go`, `resourceseed_test.go`
- Modify: `bindings.go` (delete `SeedResource`, `ArrangeSeedResource`, its decode case and `Seed()`), `rules_testplan_v2.go` (TP-ARRANGE seed half: the `DecodeResourceSeed` comment at :412 and the `case SeedResource` at :435-440), `rules_testplan_probes.go` (`seedsAResource` :661-663 and its callers; the `seedResource` advice text at :402)
- Modify (tests that build `SeedResource`, preflight F-01): `arrange_ref_test.go` (:62, :72 "a seedResource target" case), `rules_testplan_probes_test.go` (:399), `rules_testplan_v2_test.go` (:162-203 seed cases deleted)
- Test: `bindings_test.go`

- [ ] **Step 1: Write the failing test:** `func TestArrange_SeedResourceKindRefused(t *testing.T)` — `{"kind":"seedResource","model":{...}}` → error contains `unknown kind "seedResource"` and lists `contractCall|advanceClock|failNext`.
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./methodcheck -run TestArrange_SeedResource -count=1` — Expected: FAIL.
- [ ] **Step 3: Delete** the code; the remaining `switch` over `ArrangeCall` stays exhaustive.
- [ ] **Step 4: Run** `GOWORK=off go test ./methodcheck -count=1` + lint — Expected: PASS.
- [ ] **Step 4b: Build:** `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...` — Expected: clean; `grep -rniE 'seedResource|ResourceSeed' framework-go` is empty.
- [ ] **Step 5: Commit** `feat(methodcheck)!: delete seedResource (R2: setup goes through real contract calls)`

### Task 2.2: Generators drop seeding; setup runs on the real constructor

**Files:**
- Modify: `$PLAT/framework-go-app-generator/testgen/emit_arrange.go` (delete `arrangeSeedResource`, :44 case, :194-207), `testgen/tsruntime/runtime.ts` (seed path), `testgen/emit_null.go` + `emit_arrange.go` (arrange calls construct the component through `real<Iface>`, never `nullSubject<Iface>`), `composegen/emit_arrange_http.go` (seed route deleted; the arrange route calls the composed real component, outside the null-op middleware), `testgen/emit_playwright.go` (6 seed hits: the browser arrange's seed path) [preflight F-01]
- Modify (tests that build `SeedResource`, preflight F-01): `testgen/emit_go_v2_test.go`, `testgen/emit_playwright_v2_test.go`, `testgen/emit_arrange_ref_test.go`, `testgen/compile_harness_test.go`
- Test: `testgen/emit_null_test.go`, `composegen/composegen_test.go`

- [ ] **Step 1: Write the failing tests:**
```go
func TestNull_ArrangeUsesRealConstructor(t *testing.T)          // generated scenarios file: every arrange call site references real<Iface>, none references nullSubject<Iface>
func TestComposegen_ArrangeRouteBypassesNull(t *testing.T)      // with AIARCH_NULL_OPS naming the op, a POST to the arrange route still runs the real op
func TestComposegen_NoSeedRoute(t *testing.T)                    // emitted arrange.gen.go has no "seed" identifier
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go test ./testgen ./composegen -run 'TestNull_ArrangeUsesReal|TestComposegen_ArrangeRoute|TestComposegen_NoSeed' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `GOWORK=$TMP/tprd-plat.work go test ./testgen ./composegen -count=1` + lint — Expected: PASS.
- [ ] **Step 4b: Build:** `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./...` — Expected: clean; `grep -rniE 'seedResource|ResourceSeed' framework-go-app-generator` is empty.
- [ ] **Step 5: Commit** `feat(testgen,composegen)!: no seeding; setup calls run on the real constructor under the null`

### Task 2.3: scenariohost and conformance drop seeding

[preflight F-01] The grep gate `TestNoSeedCode` moves to Task 2.4 Step 1, so no commit lands red.

**Files:**
- Modify: `$PLAT/framework-go-scenariohost/arrange.go` (delete :159-243 `SeedResource`, `seedResource`, `seedPostgres`, `seedGitHub`, `seedGitRepo`, `writeAndStageFiles`, `commitAndPush` if unused), `arrangeserver.go` (the `POST /seedResource` route :42, :56 and handler :161-171; the doc comment :17), `cmd/webscenarios/main.go`
- Modify (seed tests, preflight F-01): `arrange_test.go` (the `TestSeedResource_*` tests :136-230 deleted), `arrangeserver_test.go` (`TestArrangeServer_SeedsPostgres` :122 deleted), `gitreset_test.go` (:15) and `postgresreset_test.go` (:28). The last two call `h.SeedResource` only to dirty the resource before the reset under test; they now dirty it directly in the test (a SQL exec or a git commit on the test's own handle) with no `seed*` identifier.
- Delete: `$PLAT/framework-go-conformance/seedresource_test.go`

- [ ] **Step 1: Write the failing test:** `func TestArrangeServer_NoSeedRoute(t *testing.T)` in `arrangeserver_test.go`: a `POST /seedResource` to the arrange server returns 404.
- [ ] **Step 2: Run** `cd $PLAT/framework-go-scenariohost && GOWORK=$TMP/tprd-plat.work go test . -run TestArrangeServer_NoSeedRoute -count=1` — Expected: FAIL (the route answers).
- [ ] **Step 3: Delete** the scenariohost code and rewrite its seed tests.
- [ ] **Step 4: Run** `cd $PLAT/framework-go-scenariohost && GOWORK=$TMP/tprd-plat.work go test . -count=1` + lint — Expected: PASS.
- [ ] **Step 4b: Build** (exported `SeedResource` removed): `GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./...` in `$PLAT/framework-go-scenariohost` and in `$PLAT/framework-go-conformance` — Expected: clean (closes the P24/P25 window).
- [ ] **Step 5: Commit** `feat(scenariohost)!: delete resource seeding`

### Task 2.4: Prompts drop seed shapes; grep gate; APP regenerated

**Files:**
- Modify: `$PLAT/method-assets/assets/claude/commands/{service,frontend}-test-plan.md`, `skills/the-method-testing/SKILL.md`, `agents/test-engineer.md` (:66-71, 4 hits) [preflight F-01] (delete every seed shape and the sentence offering `seedResource`)
- Modify: `$PLAT/method-assets/testplan_prompts_test.go`: delete the old seed pins (:53-54, :66, :74-77, the seven `seedResource` phrases); add `TestPrompts_NoSeedShapes`
- Create: `$PLAT/framework-go-conformance/noseed_test.go` (moved here from Task 2.3, preflight F-01)
- Modify: `$APP/.aiarch/state/project.json` (`ArrangeCall.oneOf` loses `SeedResource`; `$defs.SeedResource` deleted), regenerate `contract.gen.go` and `server/cmd/server/arrange.gen.go` (`$TMP/ws-gotest.sh go tool appgen compose -project ../.aiarch/state/project.json -root .`)

Needles [preflight F-01, F-33]: both tests build every needle by concatenation (`"seed" + "Resource"`), so neither test file matches its own pattern and the gate skips no file by path. The prompt test uses word-bounded wire tokens, not the broad words `fixture` and `postgres`.

- [ ] **Step 1: Write the failing tests:**
```go
// framework-go-conformance/noseed_test.go
func TestNoSeedCode(t *testing.T) // walks every .go, .ts, .md and .tmpl file under $PLAT (from `..`, skipping `testdata/` and `.git`); zero matches of (?i)seedResource|ResourceSeed|seedPostgres|seedGitHub|seedGitRepo; lists each hit as path:line
// method-assets/testplan_prompts_test.go
func TestPrompts_NoSeedShapes(t *testing.T) // no test-plan command, testing skill or test-engineer charter matches \bseedResource\b or "kind":\s*"(postgres|github|gitRepo)"
```
- [ ] **Step 2: Run** `cd $PLAT/method-assets && GOWORK=off go test . -run TestPrompts_NoSeedShapes -count=1` and `cd $PLAT/framework-go-conformance && GOWORK=$TMP/tprd-plat.work go test -run TestNoSeedCode -count=1` — Expected: FAIL, listing only `method-assets` paths (Tasks 2.1–2.3 cleared the rest).
- [ ] **Step 3: Edit** prompts, the charter and the old pins; edit APP `$defs`; regenerate.
- [ ] **Step 4: Run** Step 2; `cd $PLAT/method-assets && GOWORK=off go test . -count=1`; `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestOwnProject|TestAdmit_PassesOwnProject' -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (generated `SeedResource` removed): `$TMP/ws-gotest.sh go build ./...` and `$TMP/ws-gotest.sh go vet ./cmd/server ./cmd/aiarch-state-mcp ./internal/resourceaccess/projectstate` — Expected: clean.
- [ ] **Step 5: Commit** both repos: (PLAT) `feat(method-assets,conformance): prompts drop seed shapes; no-seed grep gate` and (APP) `chore(projectstate): drop SeedResource from ArrangeCall; regenerate arrange route`

### Task 2.5: S2 release and verification

- [ ] **Step 1: Lint** touched packages (methodcheck, testgen, composegen, scenariohost, method-assets).
- [ ] **Step 2: Dry run** `bash $TMP/release-train.sh --dry-run` — Expected: exit 0.
- [ ] **Step 3: Release:** run the release-train script /Users/davidmarne/.claude/jobs/a7cfb4f6/tmp/release-train.sh (the founder runs it if the agent push is denied).
- [ ] **Step 4: Verify:** `cd $PLAT/framework-go-conformance && GOWORK=off go test -run 'TestNoSeedCode|TestConformance_Chain' -count=1` and `cd $APP/server && GOWORK=off go build ./cmd/server && GOWORK=off go test ./cmd/aiarch-state-mcp -run 'TestOwnProject|TestAdmit_PassesOwnProject' -count=1` — Expected: PASS with zero seed code.

---

## Stage S3 — Diagram cut (R3; SPEC §4, §10.3, §11.1)

**Execution order [preflight F-05]:** 3.1, **3.6**, 3.2, 3.3, 3.4, 3.5, 3.7, 3.8, 3.9. Task 3.6 runs before 3.2: the stripped SKILL examples still decode under the old codec, and the conformance pin `TestCoreUseCasesSkill_ExampleJSONDecodesStrictlyIntoTheSchemaTypes` would go red the moment 3.2's codec refuses `objectNode`. Numbering is unchanged.

**Testdata ownership [preflight F-03]:** 17 JSON files carry `objectNode`. Task 3.2 strips the 11 under `framework-go/methodcheck/testdata`, Task 3.3 the 3 under `framework-go/scenario/testdata`, and Task 3.5 the 3 under `framework-go-app-generator`.

**Build check:** every S3 framework-go task (3.2, 3.3, 3.4) ends with `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...` (a build and vet, not a test run) [preflight F-02, F-04].

### Task 3.1: The stripper and its CLI

[resolved] SPEC §14 lists the stripper under S4, but S3's own migration (§11.1) needs it, so it is built here and S4 reuses it.

**Files:**
- Create: `$PLAT/framework-go/testplan/migrate/strip.go`, `strip_test.go`, `testdata/strip_{in,out}.json`
- Create: `$PLAT/framework-go/cmd/stripobs/main.go` (`stripobs [-w] <file>...`: prints the report; `-w` rewrites in place)

**Interfaces (Produces):**
```go
type NodeRef struct{ UseCase, Node string }
type StripReport struct {
    ObjectNodes     []NodeRef // deleted nodes
    Fields          int       // inState + anchor fields deleted
    MalformedGuards []NodeRef // an objectNode with a guarded out-edge: refused, the document is not rewritten
}
// StripObservations works on raw JSON (it must read documents the new codec refuses). For each objectNode:
// every (in-edge, out-edge) pair becomes in→out keeping the in-edge's guard; edges touching the node are
// deleted. inState and anchor are deleted everywhere; notes stay. Idempotent.
func StripObservations(raw []byte) ([]byte, StripReport, error)
```
The "paths that lost their only outcome" list (SPEC §11.1) is printed by `stripobs` after stripping by running `methodcheck.ValidateProjectJSON` on the output and listing UC-PATH-OUTCOME findings.

- [ ] **Step 1: Write the failing tests:**
```go
func TestStrip_RewiresThroughObjectNode(t *testing.T)   // a→obj→b becomes a→b; the in-edge guard "[found]" survives
func TestStrip_FanInFanOut(t *testing.T)                // 2 in-edges × 2 out-edges → 4 edges, no duplicates
func TestStrip_GuardedOutEdgeIsMalformed(t *testing.T)  // returns error; StripReport.MalformedGuards names the node
func TestStrip_DeletesInStateAndAnchorKeepsNotes(t *testing.T)
func TestStrip_Idempotent(t *testing.T)                 // Strip(Strip(x)) == Strip(x) byte for byte
func TestStrip_Golden(t *testing.T)                     // strip_in.json → strip_out.json
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./testplan/migrate -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** `strip.go` over `map[string]any` with key order preserved via `json.Decoder` tokens (output is re-indented with two spaces, as project.json is).
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan/migrate): StripObservations + stripobs CLI`

### Task 3.2: Codec refuses `objectNode`, `inState`, `anchor` (gate 8, PLAT half)

**Files:**
- Modify: `$PLAT/framework-go/methodcheck/project.go` (:97-106 drop `kindObjectNode`; :258-284 `ActivityNode` to SPEC §4.1 exactly; decode with unknown-field refusal for activity nodes), `scenario_adapter.go`
- Modify [preflight F-02: the minimum needed to compile once `kindObjectNode`, `InState` and `Anchor` are gone]: delete the objectNode/InState/Anchor branches in `rules_uc_path.go` (:180, :203, :324, :373, :464), `rules_usecase_io.go` (:72-78, the `kindObjectNode` case with its `InState` and note-`Anchor` checks), and `rules_uc_door.go` (:206). Also delete the tests whose subject was an objectNode, inState or anchor clause of these rules. The predicate narrowing to SPEC §4.4 and the UC-PATH-OUTCOME-DISTINCT deletion stay in Task 3.4.
- Modify: the 11 `methodcheck/testdata` files carrying `objectNode` [preflight F-03]: `atp_badref.json`, `atp_clean.json`, `atp_unbound.json`, `run026_todomvc_through_core_use_cases.json`, `run030_todomvc_through_core_use_cases.json`, `scenario_project.json`, `tp_clean.json`, `tp_drift.json`, `tp_legacy.json`, `tp2_clean.json`, `tp2_vacuous.json`, stripped with `go run ./cmd/stripobs -w` (the scenario and app-generator files belong to Tasks 3.3 and 3.5)
- Test: `methodcheck/decode_test.go`

- [ ] **Step 1: Write the failing tests:**
```go
func TestDecode_ObjectNodeKindRefused(t *testing.T) // error contains `unknown node kind "objectNode"`
func TestDecode_InStateFieldRefused(t *testing.T)   // error contains `unknown field "inState"`
func TestDecode_AnchorFieldRefused(t *testing.T)    // error contains `unknown field "anchor"`
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./methodcheck -run 'TestDecode_ObjectNode|TestDecode_InState|TestDecode_Anchor' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; delete the objectNode branches and their tests; strip the 11 fixtures.
- [ ] **Step 4: Run** `GOWORK=off go test ./methodcheck -run TestDecode -count=1` — Expected: PASS (the UC rule tests are narrowed in Task 3.4).
- [ ] **Step 4b: Build:** `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...` — Expected: clean.
- [ ] **Step 5: Commit** `feat(methodcheck)!: activity diagrams are sequencing only; objectNode/inState/anchor refused`

### Task 3.3: Scenario derivation emits `Replies`; A1 deleted; interim TP-STATE and TP-ACTOR-OBSERVED

[preflight F-04] `methodcheck` imports `scenario`, and `rules_testplan.go` and `rules_testplan_v2.go` read the deleted `Stimulus`/`Scenario` fields. The interim TP-STATE and TP-ACTOR-OBSERVED rebase (SPEC §14 S3) therefore lands here, in the same commit as the field deletions, instead of in Task 3.4.

**Files:**
- Modify: `$PLAT/framework-go/scenario/{scenario.go,classify.go,derive.go,acceptance.go,input.go,paths.go}`; goldens regenerated
- Modify: `scenario/testdata/{execute_activity,immediate,ordering}.json` stripped with `stripobs -w` [preflight F-03]
- Modify: `$PLAT/framework-go/methodcheck/rules_testplan.go` (TP-STATE, TP-ACTOR-OBSERVED), `rules_testplan_v2.go` (every read of `ActorOutcome`/`ExpectedOutputs`/`ExpectedStates`/`Preconditions`), `rules_testplan_probes_test.go`, `rules_resourceobservable_test.go` (the fixtures that set those fields)
- Test: `scenario/derive_test.go`, `derive_actor_test.go`, `derive_performer_test.go` (deleted: its subject is A1), `acceptance_test.go`; `methodcheck/rules_testplan_test.go`
- Create: `scenario/testdata/run044_reply.json` (RUN-044's message-bus use case, stripped: Manager calls `Publish`, then a `sendSignal` to the actor)

**Interfaces (Produces):** `Scenario`, `Stimulus`, `Reply` exactly as SPEC §4.3. Deleted: `Outcome`, `Output`, `State`, `Scenario.Preconditions`, `Stimulus.Outcome`, `Stimulus.ActorOutcome`, `cur()`, `observeOutput`, `observeState`, `outputOf`, `hintsByAnchor`, `classState`, `classHint`. `classOutput` → `classReply` (sendSignal only); `classifyAction`'s inferred-output branch → `classInternal`. New `func (w *stimulusWalk) observeReply(n Node)`. `ResidualReason` `LaterOutcome` is computed from `Reply.To != Input.Actor`.

Interim plan predicates until S6 (SPEC §14 S3): **TP-STATE** = every step whose operation's contract `ReadOnly` is false carries ≥1 probe; **TP-ACTOR-OBSERVED** = on a Client plan, every step whose stimulus has non-empty `Replies` asserts the reply (a UI observation, or for a machine client an `Expect` that is `Returns` or `Fails`).

- [ ] **Step 1: Write the failing tests:**
```go
func TestDerive_ReplyOnAskingStimulus(t *testing.T)     // immediate.json: the actor's client stimulus has Replies=[{Node:"told",To:"user",Immediate:false}]
func TestDerive_ReplyImmediate(t *testing.T)            // second path (no call between act and reply) → Immediate:true
func TestDerive_NoA1Attachment(t *testing.T)            // run044_reply.json: the Publish (call) stimulus has len(Replies)==0
func TestForComponentAs_NonClientZeroesReplies(t *testing.T)
func TestAcceptance_LaterOutcomeFromReplyTo(t *testing.T) // a reply To another actor → LaterOutcome residual; To the asker → none
func TestTP_State_EveryWriteStepHasProbe(t *testing.T)        // methodcheck; interim predicate
func TestTP_ActorObserved_OnReplies(t *testing.T)             // methodcheck; machine client: Succeeds on a replying step → finding; Returns → clean
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./scenario -count=1` and `GOWORK=off go test ./methodcheck -run 'TestTP_State|TestTP_ActorObserved' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; regenerate goldens with `-update` and inspect: only `replies` appears where `actorOutcome`/`expectedOutputs`/`expectedStates`/`hints`/`preconditions` were.
- [ ] **Step 4: Run** `GOWORK=off go test ./scenario -count=1`; `GOWORK=off go test ./methodcheck -run 'TestTP_|TestScenario' -count=1`; lint — Expected: PASS.
- [ ] **Step 4b: Build:** `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...` — Expected: clean. (testgen is retargeted in Task 3.5; the P38 workspace window.)
- [ ] **Step 5: Commit** `feat(scenario,methodcheck)!: sequencing-only derivation; payload-free Replies; A1 performer rule deleted; interim TP-STATE/TP-ACTOR-OBSERVED`

### Task 3.4: UC rules narrowed

**Files:**
- Modify: `$PLAT/framework-go/methodcheck/rules_uc_path.go` (UC-PATH-OUTCOME, delete UC-PATH-OUTCOME-DISTINCT :222-289, UC-OUTCOME-TO-ASKER, UC-OUTCOME-AT-ASKING-SURFACE clause 1 :460-480, `isActorNodeOf` :178-184), `rules_uc_door.go` (UC-ACTOR-UNSERVED `outcomeShownTo`), `rules_usecase_io.go` (UC-IO-KINDS), `rules.go` (registry)
- Test: `rules_uc_path_test.go`, `rules_uc_door_test.go`, `rules_uc_unserved_test.go`, `rules_usecase_io_test.go`

Predicates exactly as SPEC §4.4. (The interim TP-STATE and TP-ACTOR-OBSERVED moved to Task 3.3, preflight F-04.) UC-PATH-OUTCOME-DISTINCT is deleted here, ahead of its replacement DISC/DISC-E in S5/S6. This is the one sanctioned exception to "deleted only with its replacement" (SPEC §14 S3, §15.6; preflight F-27): record it in the commit body.

- [ ] **Step 1: Write the failing tests:**
```go
func TestUC_PathOutcome_SendSignalOnly(t *testing.T)          // a path whose only outcome-like node is a reply → clean; no reply → finding
func TestUC_PathOutcomeDistinct_IsGone(t *testing.T)          // RuleID absent from the registry
func TestUC_OutcomeAtAskingSurface_ReplyClauseOnly(t *testing.T)
func TestUC_ActorUnserved_ReplyToActor(t *testing.T)
func TestUC_IOKinds_SendSignalNamesReceiver(t *testing.T)
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./methodcheck -run 'TestUC_' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.** Apply the GC rename/deletion rule to UC-PATH-OUTCOME-DISTINCT. Its other references are `methodcheck/prerequisites_test.go` and `rules_uc_location_test.go`; `framework-go-conformance/testdata/todomvc/README.md`; and, in `method-assets`, `commands/core-use-cases-draft.md`, `commands/core-use-cases-critique.md`, `skills/the-method-core-use-cases/SKILL.md` and `usecase_prompts_test.go`. All of them are edited in this commit. APP has no reference.
- [ ] **Step 4: Run** `GOWORK=off go test ./methodcheck ./scenario -count=1` + lint — Expected: PASS.
- [ ] **Step 4b: Build:** `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...` — Expected: clean.
- [ ] **Step 5: Commit** `feat(methodcheck)!: UC rules read sequencing only; UC-PATH-OUTCOME-DISTINCT deleted`

### Task 3.5: Generators consume `Replies`

**Files:**
- Modify: `$PLAT/framework-go-app-generator/testgen/emit_playwright.go` (:476, the only read of `ActorOutcome.ExpectedOutputs` → `Replies`; the Layer A immediacy flag comes from `Reply.Immediate`) and any `emit_acceptance_playwright.go` caller of that helper; `composegen/testdata/todomvc_authorizing_engine_project.json`, `modelgen/testdata/run027_main_project.json`, `testgen/testdata/project_tp.json` (stripped)
- Test: `testgen/emit_playwright_v2_test.go` (:334 builds a `scenario.Outcome`; rewritten to `Replies`)

- [ ] **Step 1: Write the failing test:** `func TestPlaywright_ImmediateFromReply(t *testing.T)` — a reply with `Immediate:true` emits the short-timeout assertion under injected latency; `Immediate:false` the normal timeout.
- [ ] **Step 2: Run** `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go test ./testgen -run TestPlaywright_ImmediateFromReply -count=1` — Expected: FAIL (compile).
- [ ] **Step 3: Implement**; strip the three testdata files.
- [ ] **Step 4: Run** `GOWORK=$TMP/tprd-plat.work go test ./testgen ./composegen ./modelgen -count=1`; `cd $PLAT/framework-go-conformance && GOWORK=$TMP/tprd-plat.work go test -run 'TestFixtures_|TestConformance_Chain' -count=1` — Expected: PASS; todomvc fixture unchanged (`git diff --stat testdata/todomvc` empty).
- [ ] **Step 4b: Build** (closes the P38 window): `GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./...` in `$PLAT/framework-go-app-generator`, `$PLAT/framework-go-scenariohost` and `$PLAT/framework-go-conformance` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testgen): read Replies; fixtures stripped`

### Task 3.6: Use-case and architect prompts (SPEC §10.3; `system-draft.md:25`)

Runs before Task 3.2 (see the S3 execution order).

**Files:**
- Modify: `$PLAT/method-assets/assets/claude/commands/{core-use-cases-draft,core-use-cases-critique,add-use-case,system-draft}.md`, `skills/the-method-core-use-cases/SKILL.md` (:200, :225, :257, :283-287), `skills/the-method-architecture/SKILL.md` (it also teaches objectNode/inState) [preflight F-05]
- Test: `$PLAT/method-assets/usecase_prompts_test.go`; `$PLAT/framework-go-conformance/usecase_wire_prompts_test.go` (update phrases it pins; `TestCoreUseCasesSkill_ExampleJSONDecodesStrictlyIntoTheSchemaTypes` :72 must stay green on the stripped examples)

Content per SPEC §10.3 (the doctrine sentence verbatim; `sendSignal` = "a reply to the linked actor", label an imperative event name; the two-reply example; critique column **Replies**; the W2 "timing qualifiers verbatim" line deleted). `system-draft.md:25` keeps only the reply clause of UC-OUTCOME-AT-ASKING-SURFACE.

- [ ] **Step 1: Write the failing tests:**
```go
func TestUseCasePrompts_NoObservationVocabulary(t *testing.T) // no use-case command/skill, no system-draft.md, no the-method-architecture SKILL.md contains objectNode, inState, anchor (as a node field), "expected state"
func TestUseCasePrompts_DoctrineSentence(t *testing.T)        // the-method-core-use-cases SKILL.md contains SPEC §10.3's sentence verbatim
func TestUseCasePrompts_CoverageColumnIsReplies(t *testing.T) // core-use-cases-critique.md names the "Replies" column and not "Outcomes the actor sees"
```
- [ ] **Step 2: Run** `cd $PLAT/method-assets && GOWORK=off go test . -run TestUseCasePrompts -count=1` — Expected: FAIL.
- [ ] **Step 3: Edit** the prompts; drop every existing pin on an `objectNode`/`inState`/`anchor` phrase.
- [ ] **Step 4: Run** `GOWORK=off go test . -count=1`; `cd $PLAT/framework-go-conformance && GOWORK=$TMP/tprd-plat.work go test -run TestCoreUseCasesSkill_ExampleJSON -count=1 -v` (the output must show the test RAN; a "no tests to run" line is a failure) — Expected: PASS.
- [ ] **Step 5: Commit** `feat(method-assets): use-case diagrams teach sequencing only; replies carry no payload`

### Task 3.7: APP codec, coverage view and own diagrams (gate 8, APP half)

**Files:**
- Modify: `$APP/.aiarch/state/project.json`: `projectStateAccess.$defs.ActivityNodeKind` (the integer enum drops `objectNode`; there is no `ActivityNode` `$def`, the node struct is hand-written, see below) [preflight F-17], `deliveryManager.$defs` scenario views (`ScenarioView.preconditions` deleted; `ScenarioStimulusView` loses outcome fields, gains `replies: [ReplyView{node,to,lane,immediate}]`), the coverage view's `outcomeNodes` → `replies`; own 27 diagrams stripped with `go run $PLAT/framework-go/cmd/stripobs -w` (run from `$PLAT/framework-go` with `GOWORK=off`)
- Regenerate: both `contract.gen.go` files
- Modify: `server/internal/resourceaccess/projectstate/projectstateaccess.go` (:5573-5588 the hand-written `ActivityNode` struct: drop `InState`, `Anchor` and their doc lines; :6381 drop `NodeObjectNode` from the kind case list; delete `requireIOKindShape` :7780-7787; :8632 drop `NodeObjectNode: "objectNode"` from the `activityNodeKindNames` wire map (the `NodeObjectNode` const at `contract.gen.go:99` disappears on regeneration); :12848-12850 `PathCoverage.Replies`; :13068-13090 `outcomeNodesOf` → `repliesOf` rendering `"<reply label> → <actor>"`), `server/cmd/aiarch-state-mcp/scenarioverbs.go` (coverage column "Replies"; `listComponentScenarios` prints replies), `server/internal/manager/delivery/deliverymanager.go` (`scenariosToContract`)
- Test: `server/internal/resourceaccess/projectstate/codec_diagram_test.go` (new), `server/cmd/aiarch-state-mcp/scenarioverbs_test.go`

Own-project fallout: paths that lost their only outcome raise UC-PATH-OUTCOME, already waived (`ruleWaivers` entry, expires 2026-12-31). Record the stripobs list in the commit message body.

- [ ] **Step 1: Write the failing tests:**
```go
func TestCodec_ObjectNodeRefused(t *testing.T)
func TestCodec_InStateRefused(t *testing.T)
func TestCodec_AnchorRefused(t *testing.T)
func TestUseCaseCoverage_RepliesColumn(t *testing.T) // header "Replies"; a cell "tell the customer the assignment → customer", no state suffix
```
- [ ] **Step 2: Run** `$TMP/ws-gotest.sh go test ./internal/resourceaccess/projectstate -run TestCodec_ -count=1` and `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run TestUseCaseCoverage_Replies -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; strip own diagrams; regenerate.
- [ ] **Step 4: Run** Step 2; `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestOwnProject|TestAdmit_PassesOwnProject|TestUseCaseCoverage' -count=1`; `$TMP/ws-gotest.sh go test ./internal/manager/delivery -run Scenario -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (`NodeObjectNode`, `ActivityNode.InState`/`Anchor` and scenario view fields removed): `$TMP/ws-gotest.sh go build ./...` and `$TMP/ws-gotest.sh go vet ./cmd/aiarch-state-mcp ./internal/resourceaccess/projectstate ./internal/manager/delivery` — Expected: clean.
- [ ] **Step 5: Commit** (APP) `feat(projectstate)!: sequencing-only diagrams; own diagrams stripped; coverage column Replies`

### Task 3.8: webApp renders sequencing only

**Files:**
- Modify: `$APP/webApp/src/components/usecase/{ActivityNode.tsx,ActivityFlow.tsx,UseCaseWalkthrough.tsx,nodeDims.ts}` (delete the `objectNode` branch and its dims; `sendSignal` renders as a reply: label plus "→ <actor>"), `webApp/src/contracts/{schema.ts (npm run gen:api),types.ts,wire.ts,useCaseViews.ts}`, `components/construction/renderers/{ScenarioBrowser.tsx,scenarioPresentation.ts,ScenarioRow.tsx}` (render `replies`; drop preconditions/expected states/hints)
- Test: `webApp/scripts/use-case-coverage.test.mjs`, `scenario-row.test.mjs`

Every `switch` over the node kind ends in `default: assertNever(kind)`.

- [ ] **Step 1: Write the failing tests:** in `use-case-coverage.test.mjs`, the coverage table renders a "Replies" column; in `scenario-row.test.mjs`, a stimulus with one immediate reply renders "replies to <actor> (immediate)".
- [ ] **Step 2: Run** `cd $APP/webApp && node --test scripts/use-case-coverage.test.mjs scripts/scenario-row.test.mjs` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `npm run typecheck && npm run lint && npm run format:check && node --test scripts/use-case-coverage.test.mjs scripts/scenario-row.test.mjs` — Expected: PASS.
- [ ] **Step 5: Review stop (memory "UI work review loop").** Boot the app on own state (memory "run app locally"), take Playwright screenshots of one use-case diagram and one component's scenario browser, and present them for founder review before committing.
- [ ] **Step 6: Commit** (APP) `feat(webApp): use-case diagrams and scenario views render sequencing only`

### Task 3.9: S3 release and verification

- [ ] **Step 1: Lint** touched packages (methodcheck, scenario, testplan/migrate, cmd/stripobs, testgen, method-assets).
- [ ] **Step 2: Dry run** `bash $TMP/release-train.sh --dry-run` — Expected: exit 0.
- [ ] **Step 3: Release:** run the release-train script /Users/davidmarne/.claude/jobs/a7cfb4f6/tmp/release-train.sh (the founder runs it if the agent push is denied).
- [ ] **Step 4: Verify** (SPEC §14 S3 "Gate 8 green; own project loads; todomvc unchanged"): `cd $PLAT/framework-go && GOWORK=off go test ./methodcheck -run TestDecode_ -count=1`; `cd $APP/server && GOWORK=off go test ./internal/resourceaccess/projectstate -run TestCodec_ -count=1 && GOWORK=off go test ./cmd/aiarch-state-mcp -run 'TestOwnProject|TestAdmit_PassesOwnProject' -count=1`; `cd $PLAT/framework-go-conformance && GOWORK=off go test -run TestConformance_Chain -count=1` — Expected: PASS.

---

## Stage S4 — Obligation engine, read-only (SPEC §5.1–5.8, §12 gate 1 report mode)

Package `framework-go/testplan` imports `framework-go/scenario` and `framework-go/methodcheck`; `methodcheck` never imports it. Nothing in S4 changes a gate or a record.

**Kits.** Each task below creates the kits its tests need under `framework-go/testplan/testdata/kits/`, each a minimal stripped project.json (SPEC §12 gate 1): `bus_longpoll.json`, `engine_zero_refusal.json`, `ra_empty_list.json`, `first_stimulus_minted.json`, `agent_actor.json`, `browser_surface.json`, `cross_manager_precondition.json`, `failnext_branch.json`.

### Task 4.1: `Access`, `AccessOf`, `Mints`

**Files:**
- Modify: `$PLAT/framework-go/methodcheck/project.go` (`ContractOperation.Blocking bool json:"blocking"`) [resolved: the mirror field lands here because `AccessOf` reads it; the APP schema and prompts follow in S5]
- Modify: `$PLAT/framework-go/methodcheck/rules_testplan_probes.go` (:160 `pollingOperation` → exported `PollingOperation`, renamed in place with its callers) [preflight F-06]
- Create: `framework-go/testplan/access.go`, `access_test.go`; kits `bus_longpoll.json`, `first_stimulus_minted.json`

**Interfaces (Produces):** `Access`, `Reads`, `Writes`, `AccessOf` exactly as SPEC §5.2, plus
```go
type Source int
const ( SourceContract Source = iota + 1; SourceDrawn )
type Def string                       // a $defs name
type OpRef struct{ Component, Op string }
func Mints(p methodcheck.Project, component string) map[Def][]OpRef // a Writes op whose result carries Def and that takes no parameter of Def
```
`AccessOf` delegates the drawn classification to the existing `methodcheck.OperationReadOnly` (`readonly.go:35`) and `methodcheck.PollingOperation` (exported here). Task 6.7 moves both into `testplan`, unexported, when their last methodcheck caller is deleted. [preflight F-06] `Mints` re-implements `methodcheck.mintedDefs` (`rules_testplan_probes.go:736`) while that lives on, so two minting predicates coexist from S4 to Task 6.7. This is an accepted transient twin, earmarked: Task 6.7 deletes `mintedDefs` with its last caller, and gate 4 (Task 7.1) holds the line after that.

- [ ] **Step 1: Write the failing tests:**
```go
func TestAccessOf_DeclaredReadOnly(t *testing.T)    // ReadOnly:true → Reads{Blocking:false}, SourceContract
func TestAccessOf_DeclaredBlocking(t *testing.T)    // ReadOnly:true, Blocking:true → Reads{Blocking:true}
func TestAccessOf_DeclaredWriteIgnoresName(t *testing.T) // op "GetOrCreate" ReadOnly:false → Writes
func TestAccessOf_DrawnByName(t *testing.T)         // bus_longpoll drawn "Subscribe" (uncontracted) → Reads{Blocking:true}, SourceDrawn
func TestMints_ReturnsMintingOps(t *testing.T)      // first_stimulus_minted: Mints(listManager)["ListId"] == [{listManager CreateList}]
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./testplan -run 'TestAccessOf|TestMints' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 4b: Build** (`ContractOperation` gains a field; `pollingOperation` renamed): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testplan): one access predicate (AccessOf) and one minting function (Mints)`

### Task 4.2: `Surface`

**Files:** Create `framework-go/testplan/surface.go`, `surface_test.go`; kits `cross_manager_precondition.json`, `browser_surface.json`

**Interfaces (Produces):** `SurfaceOp` and `Surface(p, contractKey) []SurfaceOp` exactly as SPEC §5.3. Order: own contract's ops in declaration order, then peers by component id, then (browser) machine-client siblings by id. Declared ops first; drawn uncontracted peer ops carry `Declared:false`.

- [ ] **Step 1: Write the failing tests:**
```go
func TestSurface_OwnOpsFirst(t *testing.T)
func TestSurface_SameLayerPeerSharingResource(t *testing.T) // cross_manager_precondition: approvalManager's surface includes requestManager.CreateRequest
func TestSurface_ExcludesLowerLayer(t *testing.T)           // no ResourceAccess, Resource or Utility op in a Manager's surface
func TestSurface_ExcludesPeerNotSharingResource(t *testing.T)
func TestSurface_BrowserIncludesMachineSiblings(t *testing.T) // browser_surface: web surface includes restApi ops over the same Manager
func TestSurface_Authorizes(t *testing.T)                   // Manager and Client ops Authorizes:true; Engine false
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run TestSurface -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** (reachability over the System's drawn call chains, shared with nothing else).
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): Surface — same-layer peers sharing state, never a lower layer`

### Task 4.3: `Obligations`

**Files:** Create `framework-go/testplan/obligation.go`, `obligation_test.go`; kits `agent_actor.json`, `engine_zero_refusal.json`, `ra_empty_list.json`

**Interfaces (Produces):** `Obligation`, `StepRef`, `ObserveEffect`, `ObserveReply`, `Precondition`, `RunAs`, `Kill`, `Separate`, `Obligations` exactly as SPEC §5.4, plus
```go
type Family string
const ( OBS Family = "OBS"; PRE Family = "PRE"; RUNAS Family = "RUNAS"; DISC Family = "DISC"; VALUE Family = "VALUE"; STALE Family = "STALE";
        OBSE Family = "OBS-E"; PREE Family = "PRE-E"; RUNASE Family = "RUNAS-E"; DISCE Family = "DISC-E" )
type SurfaceKind int
const ( Browser SurfaceKind = iota + 1; Machine )
type SetupRef struct{ Scenario, Param string; Parent *SetupRef } // a nested mint's locus
```
`Precondition.At` is `StepRef` for a step parameter; nested mints use `SetupRef` [resolved: the spec's "or a SetupRef" is a second field `Nested *SetupRef`, nil for a step parameter]. Recursion stops at a Def already being minted on the stack; the cycle is returned as `ErrMintCycle{Defs []Def}` from an internal helper and surfaced by PRE-E (Task 5.2); `Obligations` itself returns the acyclic prefix and no error.

- [ ] **Step 1: Write the failing tests:**
```go
func TestObligations_ObserveEffectOnWritesNotEngine(t *testing.T)
func TestObligations_ObserveReplyOnClientOnly(t *testing.T)  // browser_surface: Surface==Browser; restApi: Machine; Manager projection: none
func TestObligations_PreconditionOnUnmintedDef(t *testing.T) // first_stimulus_minted: Precondition{At:{s,1}, Param:"listId", Def:"ListId"}
func TestObligations_PreconditionNested(t *testing.T)        // CreateList needs OwnerId minted by CreateOwner → nested
func TestObligations_CyclicMintTerminates(t *testing.T)      // returns within the test timeout; no Precondition repeats a Def on one chain
func TestObligations_RunAsAgent(t *testing.T)                // agent_actor: RunAs{Actor:"team-agent", Agent:true}
func TestObligations_KillPerStimulatedOp(t *testing.T)       // one Kill per distinct op, not per step
func TestObligations_SeparatePairs(t *testing.T)             // engine_zero_refusal: Separate{A:P1,B:P2,Decision:"d1",From:1}
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run TestObligations -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** over `scenario.DeriveReport` + `ForComponentAs`.
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): Obligations — OBS, PRE, RUNAS, DISC derived from sequencing and contracts`

### Task 4.4: Discharges and `HarnessCapabilities`

**Files:** Create `framework-go/testplan/discharge.go`, `capabilities.go`, `discharge_test.go`; kit `failnext_branch.json`

**Interfaces (Produces):** `Discharge`, `ProbeVia`, `UIObserve`, `ResponseIsReply`, `MintBySetup`, `PrincipalFor` exactly as SPEC §5.5, plus
```go
type HarnessCapabilities struct {
    FaultSeam    map[string]bool   // component → a FailNext seam exists
    Clock        bool
    BrowserEntry map[string]string // browser surface → entry route
}
func DefaultCapabilities(p methodcheck.Project) HarnessCapabilities // FaultSeam: every non-Engine component with an Error op; Clock: true; BrowserEntry: the UI design's first route
func Discharges(p methodcheck.Project, contractKey string, o Obligation, h HarnessCapabilities) []Discharge // closed, ordered; exactly one constructor per Obligation variant, exhaustive switch
```
`PathSeg`, `Member`, `Index` (SPEC §5.6) are defined here because `MintBySetup.Path` uses them. [preflight F-07] `PrincipalFor` is the spec's Discharge variant, `type PrincipalFor struct{...}`, and keeps that name. The function that keys a stimulus's principal is `PrincipalKey` (Task 6.2), so the two never collide.

- [ ] **Step 1: Write the failing tests:**
```go
func TestDischarges_ProbeExcludesBlockingReads(t *testing.T) // bus_longpoll declared: Subscribe(Blocking) not offered
func TestDischarges_ProbeOwnContractFirst(t *testing.T)
func TestDischarges_MintPathIsTyped(t *testing.T)            // MintBySetup{listManager, CreateList, [Member{"listId"}]}
func TestDischarges_MachineReplyIsResponse(t *testing.T)     // ResponseIsReply only
func TestDischarges_NoOfferWithoutCapability(t *testing.T)   // with FaultSeam empty, no failNext-dependent option anywhere
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run TestDischarges -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): one discharge constructor per obligation; harness capabilities gate offers`

### Task 4.5: Holes, fills (types only), `Form`, `FormSchema`

**Files:** Create `framework-go/testplan/hole.go`, `fill.go`, `record.go`, `form.go`, `formschema.go`, `form_test.go`, `testdata/form_todomvc_listmanager.golden.json`

**Interfaces (Produces):** `HoleID`, `Hole`, `Option`, `RefTarget`, `RefSource` (+ variants), `Fill` (+ every variant), `ExtraSubject`, `SetupCall`, `EnvStep`, `AdvanceClock`, `FailNext`, `PlanForm`, `ScenarioForm`, `StepForm`, `Form`, `FormSchema`, `TestPlanRecord` exactly as SPEC §5.6–5.9. Decisions the spec leaves open:
```go
type HoleKind string // "input" "expect" "effect" "reply" "act" "pre" "setup" "env" "principal" "subjects"
type FillKind string // "literal" "ref" "omit" "returns" "fails" "succeeds" "choose" "principal" "uiActions" "uiObservations" "setup" "env" "subjects" — also the wire kinds
type OptionID string    // "probe:<component>.<Op>", "mint:<component>.<Op>#/<path>", "setup:<component>.<Op>", "principal:<key>"
type RefTargetID string // "s<seq>.result<path>", "setup<i>.result<path>", "probe<seq>.<n>.result<path>"; <path> rendered ".name" / "[n]"
type DerivedSkip struct{ Blocking, Component string } // blocking = the activity id
type PathNodeView struct{ Node, Kind, Lane, Label, Guard string; Step *int; Reply *scenario.Reply }
type FormContext struct{ Contract, SRS, Glossary json.RawMessage; UseCases map[string]string }
// HoleID constructors (the one grammar renderer, SPEC §5.6):
func InputHole(scn string, seq int, param string) HoleID; func ExpectHole(scn string, seq int) HoleID
func EffectHole(scn string, seq int) HoleID; func ReplyHole(scn string, seq int, node string) HoleID
func ActHole(scn string, seq int) HoleID; func PreHole(scn string, seq int, param string, nested ...string) HoleID
func SetupHole(scn string) HoleID; func EnvHole(scn string) HoleID; func PrincipalHole(actor string) HoleID
const SubjectsHole HoleID = "subjects"
```
`Digest` [preflight F-09; founder-flagged reading of SPEC §5.8 "sha256 of the canonical form" as the canonical **structure**] = hex sha256 of `json.Marshal(formStructure(form))`. `formStructure` keeps only the structure: the contract; each scenario's id; each step's seq and op; and every hole's id, kind, accepts, schema, options and ref targets, in form order. It excludes `Teach`, `Context` (contract prose, SRS, glossary, use-case names) and the rendered `Path`, so regenerated teaching or an SRS or glossary edit never changes the digest. A digest mismatch alone is not a finding: SPEC §5.8 phase 2 re-derives and diffs hole ids. `RefTargets` of an input hole at step k = results of setup calls and steps 1..k-1 and their probes, whose schema fits the parameter schema (one fit function, `schemaFits(param, target json.RawMessage) bool`, `$defs` inlined). `Teach` is a placeholder line per `FillKind` from a hand map (`teachPlaceholder` in `hole.go`). [preflight F-08] Task 6.13's generator deletes that map in its own commit. A parameter fixed by a Precondition has no input hole.

- [ ] **Step 1: Write the failing tests:**
```go
func TestForm_OneScenarioFormPerProjectedScenario(t *testing.T)
func TestForm_OneInputHolePerUnfixedParam(t *testing.T)   // first_stimulus_minted: no input hole for listId at s1; a pre hole instead
func TestForm_RefTargetsOnlyEarlier(t *testing.T)         // step 3's targets contain s1/s2 results, never s3 or s4
func TestForm_EffectHoleIffObserveEffect(t *testing.T)
func TestForm_HoleIDGrammar(t *testing.T)                 // every id matches the SPEC §5.6 grammar regex
func TestForm_DeterministicDigest(t *testing.T)           // two builds → equal Digest; a contract edit (op gains a param) → different Digest; an SRS, glossary or Teach edit → equal Digest
func TestFormSchema_ClosedEverywhere(t *testing.T)        // every object node has additionalProperties:false
func TestForm_Golden(t *testing.T)                        // todomvc listManager form → golden
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run 'TestForm' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): the plan form — one hole per required value or choice`

### Task 4.6: `Unsatisfiable` (report form) and `Witness`

**Files:** Create `framework-go/testplan/unsatisfiable.go`, `witness.go`, `witness_test.go`

**Interfaces (Produces):**
```go
type Gap struct{ Family Family; Obligation Obligation; Why string } // Task 5.2 replaces Gap with the typed Finding (and updates witness.go, witness_test.go and cmd/testplan-baseline with it)
func Unsatisfiable(p methodcheck.Project, contractKey string) []Gap // ∃ over the same discharge constructors: an obligation with zero discharges, a cyclic mint, a DISC obligation with no possible kill
func Witness(p methodcheck.Project, contractKey string) (TestPlanRecord, error) // SPEC §12 gate 1 filling rules
```
- [ ] **Step 1: Write the failing tests:**
```go
func TestWitness_ExistsForSatisfiableFixtures(t *testing.T) // todomvc (all 9 contracts), greenfield, every kit: Unsatisfiable empty ⇒ Witness err == nil and every form hole filled
func TestWitness_SeparatePairsGetDistinctValues(t *testing.T)
func TestUnsatisfiable_BusLongPollOnly(t *testing.T)        // bus_longpoll declared: Gap{Family:OBSE} on Publish (rewritten to the typed Finding in Task 5.2)
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run 'TestWitness|TestUnsatisfiable' -count=1` — Expected: FAIL. (The test reads todomvc/greenfield from `../../framework-go-conformance/testdata/*/project.json`.)
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): existential gaps and a deterministic witness plan`

### Task 4.7: Baseline over the archives; halt fixtures

[resolved] The 12 archives live outside the repo (`/Users/davidmarne/mixofrealitystudio/archistrator-bench-scratch/archive/`) and are not readable in CI. Gate 1 over the archives runs locally through a command; CI uses todomvc, greenfield, the kits and six committed halt fixtures.

**Files:**
- Create: `framework-go/cmd/testplan-baseline/main.go` (`testplan-baseline -archives <dir> -list testplan/testdata/archives.txt [-trim <outdir>]`), `framework-go/testplan/testdata/archives.txt` (RUN-033..RUN-044 → runId, resolved from `/Users/davidmarne/mixofrealitystudio/archistrator-bench/analysis/todomvc/ledger.jsonl` by `id`), `framework-go/testplan/testdata/halts/run0{39,40,41,42,43,44}.json` (stripped and trimmed to `coreUseCases`, `systemDesign`, `serviceContracts`, `glossary`, `phaseArtifacts.{srs,uiDesign}`, `mission`)
- Create: `/Users/davidmarne/mixofrealitystudio/archistrator-bench/analysis/todomvc/2026-12-testplan-baseline.md`

Each archive is read through `migrate.StripObservations` in memory and never rewritten. Output table columns: run, contract, obligations by family, gaps by family, witness yes/no.

- [ ] **Step 1: Write the failing test:** `func TestBaseline_HaltFixturesLoad(t *testing.T)` in `testplan/witness_test.go` — each halt fixture decodes and `Obligations` succeeds for every contract.
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run TestBaseline -count=1` — Expected: FAIL (no fixtures).
- [ ] **Step 3: Implement** the command; run `GOWORK=off go run ./cmd/testplan-baseline -archives /Users/davidmarne/mixofrealitystudio/archistrator-bench-scratch/archive -list testplan/testdata/archives.txt -trim testplan/testdata/halts > <bench>/analysis/todomvc/2026-12-testplan-baseline.md`.
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS. Expected from REVIEW §4c: an OBS-E gap on RUN-044's message bus. Record whatever the table shows; never tune the engine to the table.
- [ ] **Step 5: Commit** PLAT `feat(testplan): baseline command; six halt fixtures` and BENCH `analysis(todomvc): test-plan obligation baseline over RUN-033..044`.

### Task 4.8: S4 release and verification

- [ ] **Step 1: Lint** `testplan/...`, `cmd/testplan-baseline`, `methodcheck`.
- [ ] **Step 2: Dry run** `bash $TMP/release-train.sh --dry-run`.
- [ ] **Step 3: Release:** run the release-train script /Users/davidmarne/.claude/jobs/a7cfb4f6/tmp/release-train.sh (the founder runs it if the agent push is denied).
- [ ] **Step 4: Verify:** `cd $PLAT/framework-go && GOWORK=off go test ./testplan/... -count=1` — Expected: PASS; the baseline file is committed in BENCH; APP builds on the new pin (`cd $APP/server && GOWORK=off go build ./...` on the touched module set: `./cmd/aiarch-state-mcp ./cmd/server`).

---

## Stage S5 — Design-time ∃ replaces the twins (SPEC §5.1, §5.10, §6, §9, §10.2)

### Task 5.1: Typed findings, owners, remedies

**Files:** Create `framework-go/testplan/finding.go`, `remedy.go`, `finding_test.go`

**Interfaces (Produces):** `Finding`, `Locus` (+4), `Owner` (+5), `Remedy` (+6), `ContractChange` (+5) exactly as SPEC §5.10, plus [resolved: the spec names `ViewChange` and `UseCaseChange` without variants]
```go
//sumtype:decl
type ViewChange interface{ viewChange() }
type DrawRead struct{ Over string }   // draw a non-blocking read of this state in the same layer
type DrawMint struct{ Def string }    // draw a call that creates this id in the same layer
//sumtype:decl
type UseCaseChange interface{ useCaseChange() }
type LinkActor struct{ Actor string }
//sumtype:decl
type PlanRemedy interface{ Remedy; planRemedy() } // FillHole, PickOption only
func planFinding(f Family, code string, h HoleID, r PlanRemedy, more ...PlanRemedy) Finding     // Owner ThisPlan
func contractFinding(f Family, code string, at ContractLocus, owner DetailedDesign, r AmendContract, more ...AmendContract) Finding
func viewFinding(f Family, code string, at ViewLocus, r AmendView, more ...AmendView) Finding  // Owner Architecture
func useCaseFinding(f Family, code string, at UseCaseLocus, r AmendUseCase, more ...AmendUseCase) Finding // Owner UseCases
func platformFinding(f Family, code string, at Locus, r PlatformGap) Finding                   // Owner Platform
func (f Finding) ToMethodcheck() methodcheck.Finding // RuleID = Family; Message = "<code>: <message>"; Severity Error except STALE-EXTRA (Warning)
```
- [ ] **Step 1: Write the failing tests:**
```go
func TestFinding_PlanRemedyRejectsContractRemedy(t *testing.T) // go/types check of `planFinding(OBS,"x","h",AmendContract{})` → error contains "does not implement PlanRemedy"
func TestFinding_ConstructorRequiresARemedy(t *testing.T)     // go/types: `planFinding(OBS,"x","h")` → "not enough arguments"
// [preflight F-11] Both snippets are typechecked as one more file INSIDE package testplan: the package's
// non-test .go files plus the snippet, all with `package testplan`, parsed together and checked with
// go/types (importer.ForCompiler "source"). An importing snippet would only ever report "not exported".
func TestFinding_ToMethodcheck(t *testing.T)                  // RuleID "OBS", Message prefix "OBS/no-reader:"
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run TestFinding -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): findings carry an owner and typed remedies; plan findings cannot offer contract changes`

### Task 5.2: OBS-E, PRE-E, RUNAS-E, DISC-E (additive)

[preflight F-12] This task is additive: it lands `Unsatisfiable` and its tests. The twin deletions and `TestTwinsDeleted` move to Task 5.4, whose commit wires `validate.ProjectJSON` and so makes OBS-E enforced, as GC requires ("deleted only in the same commit that lands the rule that replaces it").

**Files:**
- Modify: `framework-go/testplan/unsatisfiable.go` (`Gap` → `Finding`: `func Unsatisfiable(p methodcheck.Project, scope Scope) []Finding`; `Gap` deleted), create `unsatisfiable_test.go`
- Modify (consumers of the old signature, preflight F-10): `framework-go/testplan/witness.go` (Witness gates on `Unsatisfiable`), `witness_test.go` (`TestUnsatisfiable_BusLongPollOnly` now asserts the typed Finding: Family `OBS-E`, Owner `DetailedDesign{messageBus}`), `framework-go/cmd/testplan-baseline/main.go` (the gaps-by-family column reads `[]Finding`; re-run in Task 7.5)

```go
//sumtype:decl
type Scope interface{ scope() }
type ArchitectureScope struct{}               // drawn ops, classified by name (AccessOf SourceDrawn)
type ContractScope struct{ Contract string }  // declared ops + drawn ops of uncontracted peers
type UIDesignScope struct{ Surface string }   // browser replies
```
Fire conditions, owners and remedies exactly as SPEC §6 "The existential gates, precisely".

- [ ] **Step 1: Write the failing tests:**
```go
func TestUnsatisfiable_ObsE_BusLongPoll(t *testing.T)       // run044 halt fixture: OBS-E, DetailedDesign{messageBus}, remedies AddReadOp + MarkNonBlocking
func TestUnsatisfiable_ObsE_ArchitectureDrawn(t *testing.T) // ArchitectureScope: Owner Architecture, AmendView DrawRead
func TestUnsatisfiable_ObsE_ReplyWithoutResult(t *testing.T) // machine client op with a Reply, no result, no error → WidenResult
func TestUnsatisfiable_PreE_NoMint(t *testing.T)            // run042 halt fixture: AddMintOp{Def}
func TestUnsatisfiable_PreE_Cycle(t *testing.T)
func TestUnsatisfiable_PreE_ReadsWithoutWriter(t *testing.T) // AddWriterOp
func TestUnsatisfiable_RunAsE_EmptyActor(t *testing.T)      // UseCases, LinkActor
func TestUnsatisfiable_DiscE_NoKill(t *testing.T)           // a Reads op with no result
func TestUnsatisfiable_DiscE_SeparateBoolean(t *testing.T)  // run039 halt fixture: {permitted:bool} admits 2 values → no finding
func TestUnsatisfiable_DiscE_SeparateSingleton(t *testing.T) // result schema const → WidenResult
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run 'TestUnsatisfiable' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; retarget `witness.go`, `witness_test.go` and `cmd/testplan-baseline`.
- [ ] **Step 4: Run** `GOWORK=off go test ./testplan/... -count=1` + lint — Expected: PASS.
- [ ] **Step 4b: Build** (`Unsatisfiable` signature changed, `Gap` deleted): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./testplan/... ./cmd/testplan-baseline` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testplan): existential gates OBS-E, PRE-E, RUNAS-E, DISC-E with owners and remedies`

### Task 5.3: Remedy application and gate 3 (design-gate soundness)

**Files:** Create `framework-go/testplan/remedyapply.go`, `gate3_test.go`

```go
// ApplyRemedy applies one non-plan remedy to the design, mechanically. Test-and-tooling support for gates 2 and 3.
// AddReadOp{Over} adds op "Read<Over>" (ReadOnly, result = the state's $def); MarkNonBlocking clears Blocking;
// AddMintOp{Def} adds "Create<Def>" returning {<def>: Def}; AddWriterOp{Over} adds "Write<Over>"; WidenResult
// replaces the result with an object carrying the old result plus a string field "outcome"; AmendView DrawRead/DrawMint
// add the call to the dynamic view; AmendUseCase LinkActor sets linkedActorId.
func ApplyRemedy(p methodcheck.Project, at Locus, r Remedy) (methodcheck.Project, error)
```
- [ ] **Step 1: Write the failing test:** `func TestGate3_DesignRemedyYieldsWitness(t *testing.T)` — for every fixture and kit with a non-empty `Unsatisfiable`, apply the first remedy of every finding, iterate to a fixpoint (≤ 5 rounds), then assert `Unsatisfiable` is empty and `Witness` succeeds for every contract; a sub-test per (fixture, finding).
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run TestGate3 -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `test(testplan): gate 3 — every design remedy yields a witness`

### Task 5.4: `framework-go/validate`; scoped plan write gate; the twins deleted; CONTRACT-* renames

**Files:**
- Create: `$PLAT/framework-go/validate/validate.go`, `validate_test.go`
- Modify: `framework-go/methodcheck/rules_testplan*.go`, `rules_clientcontracted_test.go`, `rules_clientops_test.go`, `rules.go`: rename TP-OP-REACHED → CONTRACT-OP-REACHED, TP-CLIENT-CONTRACTED → CONTRACT-CLIENT, TP-LABEL-OP → CONTRACT-LABEL-OP, TP-CLIENT-OPS → CONTRACT-CLIENT-OPS [resolved: the renames land with the design gates in S5]
- Delete (the twins, moved here from Task 5.2, preflight F-12): `methodcheck/rules_testplan_distinguishable.go` + `rules_testplan_distinguishable_test.go` (TP-OP-DISTINGUISHABLE); TP-OP-OBSERVABLE in `rules_testplan.go` (`contractObservableFindings` :416 and its registration); SYS-RESOURCE-UNREAD and SYS-LEAF-UNOBSERVED in `rules_statevalidation.go` (ids :37, :40; `resourceUnread`, `isUtility`, `leafUnobserved` and helpers :140-290) [the plan previously said `rules_system.go`; preflight anchor 9]; `rules_resourceobservable_test.go`; the twin cases in `rules_testplan_readonly_test.go`, `rules_testplan_test.go`, and the twin mentions in `rules_testplan_probes.go` and `rules_testplan_skip.go`
- Modify (every other PLAT reference to a renamed or deleted id, preflight F-13; GC rename rule):
  - renames: `methodcheck/{project.go,rules_uc_path.go,check_test.go,emitters_test.go,scenario_adapter_test.go,rules_testplan_test.go}`, `framework-go-scenariohost/results.go`, `framework-go-conformance/{critique_prerequisites_test.go,slotprefix_test.go,testdata/todomvc/project.json}`, `method-assets/assets/claude/commands/{core-use-cases-critique,system-draft,service-detailed-design}.md`, `skills/{the-method-architecture,the-method-service-contract}/SKILL.md`, `method-assets/doctrine/registry.json`, `method-assets/testplan_prompts_test.go`
  - twins: `framework-go-conformance/testdata/todomvc/README.md`, `method-assets/assets/claude/agents/test-engineer.md`, `commands/{service-test-plan,service-detailed-design,system-critique,system-draft}.md`, `skills/{the-method-testing,the-method-architecture,the-method-service-contract}/SKILL.md`, `method-assets/testplan_prompts_test.go`. Only the id mentions are edited here; the drawing-duty teaching is Task 5.8's.
- Create: `$PLAT/method-assets/designgate_prompts_test.go` (`TestDesignPrompts_NoTwinIds`, moved here from Task 5.8)

**Interfaces (Produces):**
```go
type Options struct {
    Method methodcheck.ValidateOptions
    Tier1  func(f testplan.PlanForm, r testplan.TestPlanRecord) []testplan.Finding // same shape as testplan.CheckOptions.Tier1; nil until S6 Task 6.5
}
// [preflight F-14] The typed result: callers that route by owner read Plan; ProjectJSON is its flattening.
type Result struct {
    Method []methodcheck.Finding // methodcheck rules
    Plan   []testplan.Finding    // every testplan finding with Owner and Remedies: the ∃ design families now, the ∀ plan families from S6
}
func Run(raw []byte, o Options) (Result, error)                                    // methodcheck ∪ Unsatisfiable(ArchitectureScope, every ContractScope, every UIDesignScope) (∪ Check over every plan from S6)
func ProjectJSON(raw []byte, o Options) ([]methodcheck.Finding, error)            // Run, flattened: Method ++ ToMethodcheck(Plan)
func PlanWriteGate(raw []byte, contract string, o Options) (Result, error)        // loadability + findings located in plan `contract` only
```
In S5, "located in plan c" = methodcheck TP-*/ATP-* findings whose `Location` names `c`; S6 switches it to `HoleLocus` within `c`. [preflight F-18] `validate` extracts `phaseArtifacts.testPlan[c]` from the raw document itself; it never needs `methodcheck` to decode plans.

- [ ] **Step 1: Write the failing tests:**
```go
func TestProjectJSON_UnionsDesignGates(t *testing.T)    // run044 fixture → contains RuleID "OBS-E"
func TestRun_PlanFindingsCarryOwner(t *testing.T)        // run044 fixture → Result.Plan has OBS-E with Owner DetailedDesign{messageBus}
func TestPlanWriteGate_IgnoresOtherContracts(t *testing.T) // an OBS-E on messageBus does not appear for contract todoListAccess
func TestPlanWriteGate_RefusesUnloadable(t *testing.T)
func TestContractRuleRenames(t *testing.T)               // registry has CONTRACT-OP-REACHED, CONTRACT-CLIENT, CONTRACT-LABEL-OP, CONTRACT-CLIENT-OPS; none of the TP- spellings
func TestTwinsDeleted(t *testing.T)                      // methodcheck registry has none of TP-OP-OBSERVABLE, TP-OP-DISTINGUISHABLE, SYS-LEAF-UNOBSERVED, SYS-RESOURCE-UNREAD
// method-assets/designgate_prompts_test.go
func TestDesignPrompts_NoTwinIds(t *testing.T)           // no command/skill/agent mentions SYS-LEAF-UNOBSERVED, SYS-RESOURCE-UNREAD, TP-OP-OBSERVABLE, TP-OP-DISTINGUISHABLE
func TestDesignPrompts_NoRenamedTPIds(t *testing.T)      // no command/skill/agent mentions TP-OP-REACHED, TP-CLIENT-CONTRACTED, TP-LABEL-OP, TP-CLIENT-OPS
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./validate ./methodcheck -run 'TestProjectJSON|TestRun_|TestPlanWriteGate|TestContractRuleRenames|TestTwinsDeleted' -count=1`; `cd $PLAT/method-assets && GOWORK=off go test . -run 'TestDesignPrompts_No' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; delete the twins; rename; update every reference listed above. Run the GC grep for each of the eight old ids and record zero hits in the commit body.
- [ ] **Step 4: Run** `GOWORK=off go test ./validate ./methodcheck -count=1` + lint; `cd $PLAT/method-assets && GOWORK=off go test . -count=1`; `cd $PLAT/framework-go-conformance && GOWORK=$TMP/tprd-plat.work go test -run 'TestCritiques_|TestSlotPrefixReplay_|TestConformance_Chain' -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (rule ids renamed, twins and their exported helpers deleted): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...`; `GOWORK=$TMP/tprd-plat.work go vet ./...` in `$PLAT/framework-go-scenariohost` and `$PLAT/framework-go-conformance` — Expected: clean.
- [ ] **Step 5: Commit** `feat(validate)!: one whole-document gate (design ∃ included) and a plan-scoped write gate; twins deleted; CONTRACT-* renames`

### Task 5.5: Lifecycle edge `stp.sendsBackTo: designReview`

**Files:** Modify `$PLAT/method-assets/lifecycles.json` (service stp :57, frontend stp :79), `lifecycles.go` if it validates edges; test `lifecycles_test.go`

[preflight F-16] Once the stp has a `sendsBackTo`, two existing generic APP paths would fire for it: `reportPlanDefect` admission (`constructverbs.go:901`, `planDefectRouteDeclared` :926-940) and the auto-route of a test-plan GenerationRefused (`deliveryactivity.go:1523`). Task 5.7 keys both to the integration task only. Until 5.7 lands, the new edge is in PLAT only: APP consumes it in the workspace, so 5.5 and 5.7 land before the S5 release with no APP commit between them that reads the edge.

- [ ] **Step 1: Write the failing test:** `func TestLifecycles_StpSendsBackToDesignReview(t *testing.T)` — for `service` and `frontend`, task `stp` has `sendsBackTo == "designReview"`; integration keeps `sendsBackTo == "stpReview"`.
- [ ] **Step 2: Run** `cd $PLAT/method-assets && GOWORK=off go test . -run TestLifecycles -count=1` — Expected: FAIL.
- [ ] **Step 3: Edit** `lifecycles.json`.
- [ ] **Step 4: Run** Step 2 — Expected: PASS.
- [ ] **Step 5: Commit** `feat(method-assets): the test-plan task can send back to design review`

### Task 5.6: APP adopts `validate`, `blocking`, own waivers

**Files:**
- Modify: `$APP/.aiarch/state/project.json` [preflight F-17: there is no `ContractOperation` `$def` in `projectStateAccess`]. Add `blocking: boolean` to every `ContractOp` `$def` that carries `recordServiceContract`'s input or a contract view: `serviceContracts.deliveryManager.$defs.ContractOp` and `serviceContracts.mcpClient.$defs.ContractOp`. It is required, default false on every own op; the own polling op(s) found by `AccessOf` SourceDrawn classification set it `true`. `ruleWaivers`: add OBS-E, PRE-E, RUNAS-E, DISC-E (reason "ruling 8: own design re-authoring scheduled", expires 2026-12-31); rename the TP-CLIENT-CONTRACTED waiver to CONTRACT-CLIENT
- Modify: `server/internal/resourceaccess/projectstate/projectstateaccess.go` :6107 the hand-written `ContractOperation` struct gains `Blocking bool \`json:"blocking"\`` (mirrors `methodcheck.ContractOperation.Blocking`)
- Regenerate: both `contract.gen.go` (`$TMP/ws-gotest.sh go tool modelgen ...`) and `webApp/src/contracts/*` (`npm run gen:api`)
- Modify: `server/cmd/aiarch-state-mcp/{constructverbs.go (writeGateErrors :71-77),validate.go (:134),state.go (:128, :349),crossartifact.go,recordtestplan.go (:82, :95)}` and `server/internal/resourceaccess/projectstate/projectstateaccess.go`: every `methodcheck.ValidateProjectJSON` call → `validate.ProjectJSON` (or `validate.Run` where the caller needs owners); the testPlan/acceptancePlan record path → `validate.PlanWriteGate`; `recordServiceContract` passes `blocking` through as declared. [preflight F-35] `markReadOnlyOperations` (`constructverbs.go:450-457`) name-forces `ReadOnly` for leaf layers; it must NOT name-force `blocking`, because SPEC §5.2 makes an op blocking only if the contract says so. `server/internal/engine/review/reviewengine.go` (:1581-1600 TP- prefixes unchanged in S5; the CONTRACT- rules gain their own `rule:contract` check)
- Modify (APP side of the Task 5.4 renames, preflight F-13): `server/cmd/aiarch-state-mcp/staleness.go` (:143), `server/internal/manager/delivery/deliveryactivity.go`, `server/internal/resourceaccess/projectstate/projectstateaccess.go`, tests `constructverbs_test.go`, `contractswindow_test.go`, `rig_test.go`, `run010_test.go`, and testdata `cmd/aiarch-state-mcp/testdata/fresh/run0{08,09,10,11,13,14,16}.project.json`, `fresh/run011.contract.todo-keeping-manager.json`, `fresh/run013.contract.message-bus.json`, `fresh-systems/todomvc-202610{17,25}.predecessors.json`
- Modify (APP side of the Task 5.4 twin deletion, preflight F-13): `server/cmd/aiarch-state-mcp/refusals.go` (:9-40 the `architectureTwins` map is deleted; the refusal names the owner from `validate.Run`'s `Result.Plan[i].Owner` instead of guessing from the twin id), `refusals_test.go` (`TestWriteRefusalAttributesTPOpObservableToItsArchitectureTwin` and `TestRecordRefusalOwnsEveryFindingOfAnArchitectureTwin` have the twin as their subject: deleted, superseded by `TestRefusal_OwnerFromFinding`)
- Test: `server/cmd/aiarch-state-mcp/designgates_test.go` (new)

- [ ] **Step 1: Write the failing tests:**
```go
func TestWriteGate_ObsERefusesContract(t *testing.T)          // recording a bus contract whose only read is Blocking → refused naming OBS-E and "AddReadOp"
func TestPlanWrite_NotBlockedByOtherContractsDesign(t *testing.T) // REVIEW §1 coupling: a plan write for c succeeds while c' has an OBS-E
func TestRecordServiceContract_CarriesBlocking(t *testing.T)   // declared blocking:true survives; an undeclared op named "Subscribe" stays blocking:false (never name-forced)
func TestOwnProject_LoadsUnderValidate(t *testing.T)          // validate.ProjectJSON over own project: zero Errors (all new families waived)
func TestRefusal_OwnerFromFinding(t *testing.T)               // an OBS-E refusal names the owner component from Result.Plan, not from a twin-id map
```
- [ ] **Step 2: Run** `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestWriteGate_ObsE|TestPlanWrite_NotBlocked|TestRecordServiceContract_CarriesBlocking|TestOwnProject|TestRefusal_OwnerFromFinding' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; update every APP reference listed above and run the GC grep for the eight old ids over `$APP` (zero hits, recorded in the commit body).
- [ ] **Step 4: Run** Step 2; `-run 'TestAdmit_PassesOwnProject|TestRecordTestPlan|TestCheckTestPlan|TestRefusal|TestValidate_|TestApplyStaleBasisDowngrades|TestAttributeRule_Table|TestRecordVerbVerdictIsTheGateVerdict|TestGateSeverityPolicies'`; `$TMP/ws-gotest.sh go test ./internal/engine/review -run Rule -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (validate API adopted; `ContractOperation` gains a field; `architectureTwins` deleted): `$TMP/ws-gotest.sh go build ./...` and `$TMP/ws-gotest.sh go vet ./cmd/aiarch-state-mcp ./internal/resourceaccess/projectstate ./internal/manager/delivery ./internal/engine/review`; `cd $APP/webApp && npm run typecheck` — Expected: clean.
- [ ] **Step 5: Commit** (APP) `feat(aiarch-state-mcp): design-time ∃ gates at every record; plan write gate scoped to its plan`

### Task 5.7: `reportPlanBlocker` and owner routing (SPEC §9)

**Files:**
- Create: `$APP/server/cmd/aiarch-state-mcp/planblocker.go`, `planblocker_test.go`
- Modify: `tools.go` (register `reportPlanBlocker` construct mode; register `reportUpstreamDefect` for construct mode too, :317), `server/internal/resourceaccess/projectstate/projectstateaccess.go` (`PlanBlockerReport` type + admit, beside `AdmitPlanDefects` :6482; `RouteByOwner` added), `server/internal/manager/delivery/deliverymanager.go` (routing), `.aiarch/state/project.json` `$defs` for `PlanBlockerReport`/`OwnerRoute` (regenerate)
- Modify [preflight F-15: `AttributeRule` is KEPT]: `projectstateaccess.go` `AttributeRule` (:13651) and `RulePrefixesFor` (:13666) gain an exact-id attribution table, consulted before the dash-terminated prefix table, because `OBS` and `OBS-E` break the disjoint-prefix assumption. The six plan families OBS, PRE, RUNAS, DISC, VALUE and STALE attribute to `AttribTesting`. The four ∃ families (OBS-E, PRE-E, RUNAS-E, DISC-E) attribute to their owner's slot, which an id alone cannot name. A sibling `AttributeOwned(ruleID string, o testplan.Owner) (ArtifactKind, RuleAttribution)` resolves them: Architecture → `KindSystem`, UseCases → `KindCoreUseCases`, DetailedDesign → the contract slot. Callers holding a typed finding (from `validate.Run`) use it. `AttributeRule`'s callers (`cmd/aiarch-state-mcp/checks.go:389` `ruleInScope`, `refusals.go:78`, `staleness.go:172`) are unchanged: they do slot attribution and severity, not routing. `RouteByOwner` replaces only the routing *guess* on the plan-blocker / send-back path (SPEC §9).
- Modify [preflight F-16]: `server/cmd/aiarch-state-mcp/constructverbs.go` (:901 / `planDefectRouteDeclared` :926-940: `reportPlanDefect` is admitted only from the lifecycle's `integration` task, never from `stp`) and `server/internal/manager/delivery/deliveryactivity.go` (:1523: the GenerationRefused auto-route to `SendsBackTo` fires only for the integration task). Only an admitted `reportPlanBlocker` uses `stp.sendsBackTo`.
- Modify: `$PLAT/method-assets/assets/claude/agents/test-engineer.md` tools (+`mcp__aiarch-state__reportPlanBlocker`), regenerate manifest

**Interfaces (Produces):**
```go
type reportPlanBlockerInput struct {
    Contract    string          `json:"contract"`
    Plan        json.RawMessage `json:"plan"`
    FindingRefs []string        `json:"findingRefs"` // "<code>@<locus>"; Code already carries the family ("OBS-E/no-reader") [preflight F-14]
    Rationale   string          `json:"rationale"`
}
func (s *Session) reportPlanBlocker(in reportPlanBlockerInput) (string, error)
// Admitted iff every ref names a finding of a fresh validate.Run on the committed state AND every finding of that run
// has Owner ≠ ThisPlan. Owners are read from Result.Plan (typed testplan.Finding). [preflight F-14] In S5, every
// methodcheck TP-*/ATP-* finding in Result.Method counts as Owner ThisPlan for admission.
// OwnerRoute sum (APP $defs, x-go-sumtype): SendBackToDesign{Component} | ReopenPeerDesign{Component, Park string} | UpstreamDefect{Gate string} | PlatformStop{Capability string}
func RouteByOwner(self string, o testplan.Owner) OwnerRoute
```
Routes exactly as SPEC §9's table. `PlatformStop` ends the task with failure cause `gate`/`platformGap` and consumes no attempt.

- [ ] **Step 1: Write the failing tests:**
```go
func TestReportPlanBlocker_RefusedWhilePlanOwnedFindingExists(t *testing.T)
func TestReportPlanBlocker_RefusedOnUnknownFindingRef(t *testing.T)
func TestReportPlanBlocker_AdmittedWhenAllUpstream(t *testing.T)
func TestRouteByOwner_SelfDetailedDesign(t *testing.T)   // SendBackToDesign → stp.sendsBackTo designReview
func TestRouteByOwner_PeerDetailedDesign(t *testing.T)   // ReopenPeerDesign; this stp parked, not failed
func TestRouteByOwner_ArchitectureAndUseCases(t *testing.T) // UpstreamDefect{systemReview} / {coreUseCasesReview}
func TestRouteByOwner_PlatformConsumesNoAttempt(t *testing.T)
func TestReportPlanBlocker_RefusedWhileTPFindingExists(t *testing.T) // S5: a methodcheck TP-* finding counts as ThisPlan
func TestAttributeRule_ExactFamilyIds(t *testing.T)      // AttributeRule("OBS") → AttribTesting; AttributeOwned("OBS-E", Architecture{}) → KindSystem; no prefix bleed between OBS and OBS-E
func TestReportPlanDefect_RefusedFromStp(t *testing.T)   // stp has sendsBackTo, yet reportPlanDefect from stp is refused
func TestGenerationRefused_StpDoesNotRoute(t *testing.T) // delivery: an stp test-plan generation refusal does not route to stp.sendsBackTo
```
- [ ] **Step 2: Run** `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp ./internal/manager/delivery -run 'TestReportPlanBlocker|TestRouteByOwner|TestAttributeRule_|TestReportPlanDefect_RefusedFromStp|TestGenerationRefused_StpDoesNotRoute' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; keep `AttributeRule`, add the exact-id table; key the two generic send-back paths to the integration task.
- [ ] **Step 4: Run** Step 2; `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestAttributeRule_Table|TestValidate_SlotScoping|TestRefusal' -count=1`; `$TMP/ws-gotest.sh go test ./internal/manager/delivery -run 'PlanDefect' -count=1`; `cd $PLAT/method-assets && GOWORK=off go test . -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (new `$defs` regenerated; projectstate exported surface grows): `$TMP/ws-gotest.sh go build ./...` and `$TMP/ws-gotest.sh go vet ./cmd/aiarch-state-mcp ./internal/resourceaccess/projectstate ./internal/manager/delivery` — Expected: clean.
- [ ] **Step 5: Commit** both repos: (PLAT) `feat(method-assets): test engineer may report a plan blocker`; (APP) `feat(delivery): reportPlanBlocker, server-admitted, routed by finding owner`

### Task 5.8: Architect and contract prompts (SPEC §10.2)

**Files:** Modify `$PLAT/method-assets/assets/claude/commands/{system-draft,system-critique,service-detailed-design}.md`, `agents/system-architect.md`, `skills/{the-method-service-contract,the-method-architecture}/SKILL.md`; test `designgate_prompts_test.go` (created in Task 5.4)

Content: the three drawing duties, one sentence each, verbatim from SPEC §10.2; replace the SYS-LEAF-UNOBSERVED and SYS-RESOURCE-UNREAD teaching (whose ids Task 5.4 already removed) with those duties; the contract prompts teach `blocking` and that findings arrive as typed `AmendContract` remedies. `TestDesignPrompts_NoTwinIds` moved to Task 5.4 with the deletion it guards (preflight F-13); it stays green here.

- [ ] **Step 1: Write the failing tests:**
```go
func TestDesignPrompts_TeachExistentialDuties(t *testing.T) // system-draft.md contains the three SPEC §10.2 sentences verbatim
func TestContractPrompts_TeachBlocking(t *testing.T)        // service-detailed-design.md and the service-contract skill mention "blocking" and "AmendContract"
```
- [ ] **Step 2: Run** `cd $PLAT/method-assets && GOWORK=off go test . -run 'TestDesignPrompts|TestContractPrompts' -count=1` — Expected: FAIL.
- [ ] **Step 3: Edit.**
- [ ] **Step 4: Run** `GOWORK=off go test . -count=1` — Expected: PASS.
- [ ] **Step 5: Commit** `feat(method-assets): architects and senior developers learn the existential gates as drawing duties`

### Task 5.9: S5 release and verification

- [ ] **Step 1: Lint** `testplan/...`, `validate`, `methodcheck`, method-assets.
- [ ] **Step 2: Dry run** `bash $TMP/release-train.sh --dry-run`.
- [ ] **Step 3: Release:** run the release-train script /Users/davidmarne/.claude/jobs/a7cfb4f6/tmp/release-train.sh (the founder runs it if the agent push is denied).
- [ ] **Step 4: Verify** (SPEC §14 S5): `cd $PLAT/framework-go && GOWORK=off go test ./testplan -run 'TestGate3|TestUnsatisfiable' -count=1` and the halt replay `func TestHalts_NoDesignCauseReachesStp(t *testing.T)` (add to `gate3_test.go` in this step, with its commit): for each of the six halt fixtures, every contract either has a non-empty `Unsatisfiable` at `ContractScope` (the stp is never dispatched) or `Witness` succeeds. `cd $APP/server && GOWORK=off go test ./cmd/aiarch-state-mcp -run 'TestWriteGate_ObsE|TestReportPlanBlocker|TestOwnProject' -count=1` — Expected: PASS.

---

## Stage S6 — Form and fill (SPEC §5.6–5.12, §8, §10.1, §11.3)

### Task 6.1: Fill wire codec and record decode; methodcheck stops decoding plans

[resolved] `methodcheck` cannot import `testplan` (cycle), so in the end `methodcheck.PhaseArtifacts.TestPlan` becomes `map[string]json.RawMessage` and `AcceptancePlan` becomes `json.RawMessage`, and `testplan` owns decoding. [preflight F-18] That retype lands in **Task 6.7**, together with the deletion of its last typed readers: every methodcheck TP/ATP rule and testgen's `planFor`/`bindSteps` (`testgen.go:307`, `:339`, deleted in 6.4) read the typed record until then. Until 6.7, `testplan` decodes from raw: `Check` already takes `raw json.RawMessage`, and `validate` extracts `phaseArtifacts.testPlan[c]` from the document itself. This task does not touch `methodcheck/project.go`.

**Files:**
- Create: `framework-go/testplan/fillwire.go`, `fillwire_test.go`
- Modify: `framework-go/testplan/record.go` (`func DecodePlan(raw json.RawMessage) (TestPlanRecord, error)`, `func DecodeAcceptancePlan(raw json.RawMessage) (TestPlanRecord, error)`)
- Move: `methodcheck/expect.go`'s variants become `testplan` Fill variants (same wire kinds); `methodcheck/expect.go` deleted in Task 6.7 with the last binding reader. [preflight F-19] From 6.1 to 6.7, `methodcheck.Returns/Fails/Succeeds` + `UnmarshalExpect` coexist with the `testplan` Fill variants. This is an accepted transient duplicate inside one stage with no release between, earmarked, and deleted in 6.7.

- [ ] **Step 1: Write the failing tests:**
```go
func TestFillWire_RoundTripEveryVariant(t *testing.T)   // one fixture per FillKind; Marshal(Unmarshal(x)) == x
func TestFillWire_UnknownKindRefused(t *testing.T)      // error lists the 13 kinds
func TestFillWire_UnknownFieldRefused(t *testing.T)     // {"kind":"literal","model":{"json":1,"hook":true}} → unknown field "hook"
func TestFillWire_ExpectKindsUnchanged(t *testing.T)    // an S1-recorded returns/fails/succeeds envelope decodes to testplan.Returns/Fails/Succeeds
func TestDecodePlan_Strict(t *testing.T)                // unknown top-level field refused
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./testplan -run 'TestFillWire|TestDecodePlan' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): strict fill codec; testplan owns the test-plan record`

### Task 6.2: `Check` phases 1–5

**Files:** Create `framework-go/testplan/check.go`, `check_test.go`, `principal.go` (moved here from Task 6.4: RUNAS is its first caller, preflight F-07)

**Interfaces (Produces):**
```go
type CheckOptions struct {
    Partial bool
    Tier1   func(f PlanForm, r TestPlanRecord) []Finding // phase 7, injected (Task 6.5)
}
func Check(p methodcheck.Project, contract string, raw json.RawMessage, o CheckOptions) []Finding // phases in SPEC §5.8 order, each reporting all its findings
// principal.go [preflight F-07]: the ONE principal-by-actor function, shared by RUNAS (here) and testgen.Lower (Task 6.4)
// [closes ISS-041-1]. Named PrincipalKey because PrincipalFor is the spec's Discharge variant type (Task 4.4).
func PrincipalKey(st scenario.Stimulus) string // keyed by InputEv.Actor
```
Phase rules exactly as SPEC §5.8 1–5. Sub-codes: `STALE/missing`, `STALE/extra`, `VALUE/shape`, `VALUE/schema`, `VALUE/empty-returns`, `VALUE/ref-target`, `VALUE/ui-target`, `VALUE/fails-code`, `OBS/probe-self`, `OBS/illegal-option`, `PRE/illegal-option`, `RUNAS/missing`, `RUNAS/delegation`. JSON Schema validation uses `github.com/google/jsonschema-go` (already the APP codegen dependency; add to framework-go `go.mod`). With `Partial`, all `STALE/missing` and shape-missing findings collapse into one finding listing the count.

- [ ] **Step 1: Write the failing tests:**
```go
func TestCheck_WitnessIsClean(t *testing.T)            // every fixture contract: Check(witness) == nil (phases 1–5)
func TestCheck_StaleMissingIsError(t *testing.T)
func TestCheck_StaleExtraIsWarning(t *testing.T)
func TestCheck_StringEncodedJSONRefused(t *testing.T)  // Literal `"{\"a\":1}"` for an object param → VALUE/schema naming the hole and "/a"
func TestCheck_RefNotInCatalogRefused(t *testing.T)    // Ref to s3 on an s2 input → VALUE/ref-target
func TestCheck_EmptyReturnsRefused(t *testing.T)
func TestCheck_FailsCodeOutsideErrorModel(t *testing.T)
func TestCheck_ProbeSelfRefused(t *testing.T)          // effect probe = the step's own op with the step's own inputs
func TestCheck_AgentPrincipalNeedsOnBehalfOf(t *testing.T)
func TestCheck_PartialSummarisesMissing(t *testing.T)  // Partial: exactly one finding for 40 missing holes
func TestCheck_AllFindingsAtOnce(t *testing.T)         // a fill with 3 independent defects → 3 findings in one call
func TestPrincipalKey_ByInputActor(t *testing.T)       // a stimulus From a component, InputEv.Actor "user" → "user"
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run 'TestCheck_|TestPrincipalKey' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan): Check phases 1–5 — decode, STALE, shape, VALUE, OBS/PRE/RUNAS`

### Task 6.3: DISC evaluator (phase 6)

**Files:** Create `framework-go/testplan/disc.go`, `zero.go`, `disc_test.go`; modify `framework-go/methodcheck/rules_testplan_probes.go` (exported `ZeroResult` wrapper)

[preflight F-19, anchor 11] The real function is `zeroResult(schema json.RawMessage, defs map[string]json.RawMessage, depth int) (any, bool)` (`rules_testplan_probes.go:229`). Its callers TP-EXPECT-ZERO and TP-NULL-SATISFIED live until 6.7 (and `rules_testplan_distinguishable.go` until 5.4), so it cannot be moved yet. This task adds an exported thin wrapper in place, `methodcheck.ZeroResult(schema json.RawMessage) json.RawMessage`, which resolves `$defs`, calls the existing body and marshals the result. `testplan.ZeroResult` delegates to it. Task 6.7 moves the body into `testplan` (unexported helper behind `testplan.ZeroResult`) and deletes the methodcheck wrapper, the same pattern as `PollingOperation` (F-06).

**Interfaces (Produces):**
```go
func ZeroResult(schema json.RawMessage) json.RawMessage           // testplan; delegates to methodcheck.ZeroResult until Task 6.7 moves the body here; the ONE zero function testgen's comparator also calls
func Satisfies(actual, expected json.RawMessage) bool             // the ONE subset comparator (testgen emits a call to its generated twin; gate 4 checks parity)
func killed(f PlanForm, r TestPlanRecord, op string) bool         // k1–k4, SPEC §5.11; undecidable ⇒ false
func separated(f PlanForm, r TestPlanRecord, s Separate) bool
```
- [ ] **Step 1: Write the failing tests:**
```go
func TestDisc_Run039_KilledByPermittedTrue(t *testing.T) // engine_zero_refusal: refusal scenario expects {permitted:false}, sibling expects true → no DISC finding
func TestDisc_Run043_EmptyBranchNeedsNoContrast(t *testing.T) // ra_empty_list: {active:0,total:0} branch + any with items → clean
func TestDisc_OnlyZeroExpectationsIsKillFinding(t *testing.T) // DISC/kill on the op, remedy PickOption/FillHole on its expect holes
func TestDisc_EffectProbeKills(t *testing.T)            // k3
func TestDisc_BrowserControlStateDoesNotKill(t *testing.T) // k4: only the gesture's own control state → not killed
func TestDisc_SeparateEqualAssertionsFinding(t *testing.T)
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan -run TestDisc -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** and wire phase 6 into `Check`.
- [ ] **Step 4: Run** `GOWORK=off go test ./testplan -count=1` + lint — Expected: PASS.
- [ ] **Step 4b: Build** (`methodcheck.ZeroResult` exported): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./methodcheck ./testplan/...` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testplan): one vacuity evaluator — Kill per op, Separate per branch pair`

### Task 6.4: `testgen.Lower` and the emitters on it

**Files:**
- Create: `$PLAT/framework-go-app-generator/testgen/lower.go`, `lower_test.go`
- Modify: `testgen/testgen.go` (delete `planFor` :307, `bindSteps` :339; `planOf` calls `Lower`), `emit_go.go`, `emit_steps.go` (delete `Before`; differential mandatory except a probe reading this step's result), `emit_arrange.go` (setup + env), `emit_playwright.go` (generated entry-screen precondition from `HarnessCapabilities.BrowserEntry`), `emit_rest.go`, `emit_mcp.go`. After this task the only testgen readers of methodcheck plan types are `emit_acceptance.go` and `emit_acceptance_playwright.go`, which Task 6.8 retargets.
- Consumes (no longer creates): `testplan.PrincipalKey` from Task 6.2 [preflight F-07]; `Lower` keys every principal with it, so RUNAS and `Lower` share one function [closes ISS-041-1]

**Interfaces (Produces):** `LoweredPlan`, `LoweredScenario`, `LoweredStep` exactly as SPEC §8, plus
```go
func Lower(form testplan.PlanForm, rec testplan.TestPlanRecord) (LoweredPlan, error)
type LoweredCall struct{ Component, Op, As string; Inputs []LoweredArg; Expect testplan.Fill }
//sumtype:decl
type LoweredArg interface{ loweredArg() }
type ArgLiteral struct{ Name string; JSON json.RawMessage }
type ArgRef struct{ Name string; From testplan.RefSource; Path []testplan.PathSeg }
type LoweredProbe struct{ Component, Op string; Inputs []LoweredArg; Expect testplan.Fill; Differential bool }
type LoweredUI struct{ Actions []methodcheck.UIAction; Observations []methodcheck.UIObservable; Immediate []bool }
```
Derived skip: a scenario whose lowered setup or probe names a component whose activity has not integrated (read from `testingState`/activity status in the project) gets `Skip{Blocking: <activity id>}`.

- [ ] **Step 1: Write the failing tests:**
```go
func TestLower_WitnessLowersEveryFixture(t *testing.T)
func TestLower_PrincipalByInputActor(t *testing.T)       // a stimulus From a component, Actor "user" → Principal "user" (== testplan.PrincipalKey)
func TestLower_DifferentialAlwaysOn(t *testing.T)        // every probe Differential:true except one whose inputs Ref the step's result
func TestLower_BrowserEntryPrecondition(t *testing.T)    // every browser scenario's emitted spec opens the entry route first
func TestLower_DerivedSkipNamesActivity(t *testing.T)
func TestEmit_NoBeforeField(t *testing.T)                // emitted Go has no "before" pre-assertion; vacuous differential still fails a probe already true
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go test ./testgen -run 'TestLower|TestEmit_NoBefore' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `GOWORK=$TMP/tprd-plat.work go test ./testgen -count=1` + lint — Expected: PASS.
- [ ] **Step 4b: Build** (`planFor`/`bindSteps` deleted; emitter signatures change): `GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./...` in `$PLAT/framework-go-app-generator` and `$PLAT/framework-go-conformance` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testgen)!: one lowering from form+fill; Before deleted; derived skips; browser entry`

### Task 6.5: Tier 1 at check time (phase 7)

[resolved] `framework-go` cannot import `framework-go-app-generator`, so phase 7 is injected (`CheckOptions.Tier1`, `validate.Options.Tier1`) by the caller that imports both (APP and conformance). A Tier 1 failure is a `platformFinding` with `PlatformGap{Capability:"testgen-emit"}`: the plan cannot fix a generator that cannot emit it, and no attempt is consumed.

**Files:** Create `$PLAT/framework-go-app-generator/testgen/tier1.go`, `tier1_test.go`

```go
func Tier1(f testplan.PlanForm, r testplan.TestPlanRecord) []testplan.Finding // Lower + emit + go/types over the in-memory package
```
- [ ] **Step 1: Write the failing tests:** `func TestTier1_WitnessIsClean(t *testing.T)` (every fixture); `func TestTier1_EmitFailureIsPlatformOwned(t *testing.T)` (a form whose op name collides with a Go keyword in a kit → Owner `Platform{"testgen-emit"}`).
- [ ] **Step 2: Run** `GOWORK=$TMP/tprd-plat.work go test ./testgen -run TestTier1 -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; `validate.ProjectJSON` and `PlanWriteGate` call `testplan.Check` with `o.Tier1` (Task 5.4's hook) and locate findings by `HoleLocus`.
- [ ] **Step 4: Run** Step 2; `cd $PLAT/framework-go && GOWORK=$TMP/tprd-plat.work go test ./validate -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (`validate.Run`/`PlanWriteGate` now report plan families by `HoleLocus`): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./validate`; `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go vet ./testgen` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testgen,validate): Tier 1 emit at check time, platform-owned on failure`

### Task 6.6: Runtime discrimination per operation

**Files:** Modify `$PLAT/framework-go-app-generator/cmd/testgen/discriminate.go` (unit: op), `testgen/emit_null.go` (null list per op over all scenarios stimulating it); test `cmd/testgen/discriminate_test.go`

- [ ] **Step 1: Write the failing tests:**
```go
func TestDiscriminate_UnitIsOp(t *testing.T)            // fake runner: op A survives in scenario 1 but is killed in scenario 2 → no survivor
func TestDiscriminate_SurvivorNamesOpAndHoles(t *testing.T) // message lists the op and the expect/effect HoleIDs expected to kill it
func TestDiscriminate_BrokenUnchanged(t *testing.T)     // TP-BROKEN when the real run fails
```
- [ ] **Step 2: Run** `GOWORK=$TMP/tprd-plat.work go test ./cmd/testgen -run TestDiscriminate -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testgen): -discriminate judges each operation across all its scenarios`

### Task 6.7: Delete the structural TP rules and the binding model

Runs after Task 6.8 (see 6.8's note), so that no testgen file reads a methodcheck plan type when this task deletes them.

**Files:**
- Delete from `$PLAT/framework-go/methodcheck`: `bindings.go`, `expect.go`, `rules_testplan.go`, `rules_testplan_probes.go`, `rules_testplan_v2.go`, `rules_testplan_skip.go`, `rules_acceptance.go` (ATP-*), `arrange_ref_test.go`, every `rules_testplan_*_test.go`, `rules_acceptance_test.go`, `bindings_test.go`; testdata `tp_*.json`, `tp2_*.json`, `atp_*.json`
- Delete from `methodcheck/project.go` [preflight F-18]: the plan record types `AcceptancePlanRecord` (:773), `TestPlanRecord` (:788), `ScenarioBinding` (:812), `StepBinding` (:828), `Probe` (:839) and the `TestExpect` remnant (:851). **Keep `TestPrincipal` (:799)**: SPEC §8's `LoweredPlan.Principals map[string]methodcheck.TestPrincipal` uses it.
- Modify `methodcheck/project.go` [preflight F-18, moved here from Task 6.1]: `PhaseArtifacts.TestPlan` (:761) → `map[string]json.RawMessage`, `PhaseArtifacts.AcceptancePlan` (:767) → `json.RawMessage`; `prerequisites.go` (:122-123 `RequiresTestPlan.recordedIn` reads the raw map's length, unchanged in meaning; :387 the `ruleTPKey` registration is dropped with TP-KEY)
- Move: the drawn access classifier into `framework-go/testplan/access.go` as unexported helpers called only by `AccessOf`: `OperationReadOnly` from `readonly.go:35` and `PollingOperation` (exported in Task 4.1). Move the `zeroResult` body (`rules_testplan_probes.go:229`) behind `testplan.ZeroResult` and delete the `methodcheck.ZeroResult` wrapper (Task 6.3). Delete `mintedDefs` (`:736`) with its last caller, which retires the transient `Mints` twin (F-06). `methodcheck.ContractOperation`, `ServiceContract`, `UIAction`, `UIObservable` stay.
- Keep: CONTRACT-* rules (move into `rules_contract.go`), CLIENT-MACHINE-MIRROR, SCN-*, UC-*, UID-*
- Modify (GC rename/deletion rule, preflight F-13): `$PLAT/method-assets/doctrine/registry.json`. Every entry whose `rule` is a deleted TP-/ATP- id (e.g. TP-HOOK :52 `firedBy` `TestTP_Arrange_FiresOnSelfStimulus`, TP-UI-TARGET :62 `firedBy` `TestTP_UITarget_RoleAgreement`) is either deleted or re-pointed at the family that replaces it, with a `firedBy` naming a test that exists after this task. Do the same for every other PLAT reference to a deleted TP-/ATP- id, prompts and `testplan_prompts_test.go` pins included. Here only the id citation is removed from the prompts; Task 6.13 rewrites the procedure.
- No scenariohost edit [preflight anchor 12]: after S2 no scenariohost file reads a methodcheck binding type (`grep -rn 'methodcheck\.\(TestPlanRecord\|ScenarioBinding\|StepBinding\|Probe\|ArrangeCall\|ContractCall\)' $PLAT/framework-go-scenariohost` is empty). Its tests run in Step 4 only as a regression check.

- [ ] **Step 1: Write the failing test:** `func TestRegistry_NoStructuralTPIds(t *testing.T)` in `methodcheck/rules_test.go` — the registry contains no id with prefix `TP-` or `ATP-`; it contains CONTRACT-OP-REACHED, CONTRACT-CLIENT, CONTRACT-LABEL-OP, CONTRACT-CLIENT-OPS, CLIENT-MACHINE-MIRROR.
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./methodcheck -run TestRegistry_NoStructuralTPIds -count=1` — Expected: FAIL.
- [ ] **Step 3: Delete, retype and move.** Run the GC grep for every deleted TP-/ATP- id over `$PLAT` and record zero hits in the commit body. (The APP side, i.e. own `ruleWaivers`, `reviewengine.go` and the record verbs, lands in Tasks 6.11 and 6.12, before the S6 release.)
- [ ] **Step 4: Run** `GOWORK=off go test ./methodcheck ./testplan/... ./validate -count=1`; `cd $PLAT/framework-go-scenariohost && GOWORK=$TMP/tprd-plat.work go test . -count=1`; `cd $PLAT/method-assets && GOWORK=off go test . -count=1`; lint — Expected: PASS.
- [ ] **Step 4b: Build** (methodcheck plan types and rules deleted, `PhaseArtifacts` retyped): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...`; `GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./...` in `$PLAT/framework-go-app-generator`, `$PLAT/framework-go-scenariohost` and `$PLAT/framework-go-conformance` — Expected: clean.
- [ ] **Step 5: Commit** `feat(methodcheck)!: delete the structural TP/ATP rules and the binding model; families own the plan`

### Task 6.8: The acceptance plan on forms (SPEC §5.12)

**Execution order:** this task runs **before Task 6.7** (S6 order: 6.1–6.6, 6.8, 6.7, 6.9–6.15; numbering unchanged). `emit_acceptance.go` and `emit_acceptance_playwright.go` are the last testgen readers of methodcheck plan types, and retargeting them here keeps the app-generator build green when 6.7 deletes those types.

**Files:** Create `framework-go/testplan/acceptance.go`, `acceptance_test.go`; modify `framework-go/testplan/form.go` (`Form` dispatch), `framework-go/methodcheck` contract-key rule (see below); modify `$PLAT/framework-go-app-generator/testgen/emit_acceptance.go`, `emit_acceptance_playwright.go`, `emit_acceptance_http.go`, `emit_acceptance_mcpwire.go` (consume `Lower` of the acceptance form)

```go
func AcceptanceForm(p methodcheck.Project) (PlanForm, error) // Contract "acceptance"; ScenarioForms over scenario.AcceptanceResidual variants "<scenario>@<client>"
```
Shared steps offer `PlanLiteral` ref targets into the client plan's fill; the browser actor is a RunAs choice hole (`principal/browser`); a probe's `As` is a principal-key choice.
[preflight F-30a] The key `acceptance` routes in one place. `Form(p, "acceptance")` dispatches to `AcceptanceForm`, so `Check`, `Witness` and STALE resolve the acceptance plan through `Form` with no special case of their own. A contract may not take that key: a new methodcheck rule `CONTRACT-KEY-RESERVED` (Error, beside the CONTRACT-* rules) refuses a `serviceContracts` key equal to `acceptance`.

- [ ] **Step 1: Write the failing tests:**
```go
func TestAcceptanceForm_OneFormPerResidualVariant(t *testing.T)
func TestAcceptanceForm_SharedStepOffersPlanLiteral(t *testing.T)
func TestAcceptanceForm_BrowserActorIsAChoice(t *testing.T)
func TestAcceptance_WitnessChecksClean(t *testing.T)   // todomvc acceptance witness → Check == nil
func TestForm_AcceptanceKeyDispatches(t *testing.T)    // Form(p,"acceptance") == AcceptanceForm(p); Check/Witness on key "acceptance" use it
func TestContractKey_AcceptanceReserved(t *testing.T)  // methodcheck: a serviceContracts key "acceptance" → CONTRACT-KEY-RESERVED Error
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=off go test ./testplan ./methodcheck -run 'TestAcceptance|TestForm_AcceptanceKey|TestContractKey_' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; update the acceptance emitters.
- [ ] **Step 4: Run** Step 2; `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go test ./testgen -run Acceptance -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (acceptance emitter inputs retyped): `GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./...` in `$PLAT/framework-go-app-generator`; `cd $PLAT/framework-go && GOWORK=off go build ./...` — Expected: clean; `grep -n 'methodcheck\.\(TestPlanRecord\|AcceptancePlanRecord\|ScenarioBinding\|StepBinding\)' $PLAT/framework-go-app-generator/testgen/*.go` is empty.
- [ ] **Step 5: Commit** `feat(testplan,testgen): the acceptance plan is a form and a fill`

### Task 6.9: `ConvertPlan`

**Files:** Create `framework-go/testplan/migrate/convert.go`, `convert_test.go`

```go
// ConvertPlan maps an old (S1–S5 shape, raw JSON) plan onto the form's holes per SPEC §11.3; anything it cannot map is listed.
func ConvertPlan(old json.RawMessage, form testplan.PlanForm) (fill testplan.TestPlanRecord, unfilled []testplan.HoleID, err error)
```
- [ ] **Step 1: Write the failing tests:**
```go
func TestConvert_InputsByScenarioSeqParam(t *testing.T)
func TestConvert_ProbeBecomesEffectChoice(t *testing.T)
func TestConvert_SurfaceArrangeBecomesSetup(t *testing.T)
func TestConvert_LowerLayerArrangeIsUnfilled(t *testing.T) // a Manager plan arranging todoListAccess → listed, not converted
func TestConvert_ArrangeRefBecomesPreChoice(t *testing.T)
func TestConvert_FailNextAndClockBecomeEnv(t *testing.T)
func TestConvert_BeforeIsUnfilled(t *testing.T)
```
- [ ] **Step 2: Run** `GOWORK=off go test ./testplan/migrate -run TestConvert -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 5: Commit** `feat(testplan/migrate): ConvertPlan — mechanical, lists what it cannot map`

### Task 6.10: The todomvc fixture as fills (cross-layer arranges rewritten)

**Files:**
- Modify: `$PLAT/framework-go-conformance/testdata/todomvc/project.json` (9 plans → fills via `ConvertPlan` + hand completion; the acceptance plan → fill)
- Create: `$PLAT/framework-go-conformance/testplan_fill_test.go`

Hand completion: each of the 306 arranges that a Manager or Client plan made into `todoListAccess` becomes a `Setup` call through that plan's own `Surface` (the Manager's own create/add ops, or a same-layer peer that shares the list store; for Client plans, the Client's own ops). Every unfilled hole is filled from the contract, the SRS and the use case, never from `impl/`. Record in the commit body the count of setup calls per plan.

- [ ] **Step 1: Write the failing tests:**
```go
func TestTodomvcFill_CheckClean(t *testing.T)     // for each of the 9 contracts + acceptance: testplan.Check(with testgen.Tier1) == nil
func TestTodomvcFill_NoLowerLayerSetup(t *testing.T) // every Setup/Pre option id names a component in Surface(c)
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go-conformance && GOWORK=$TMP/tprd-plat.work go test -run TestTodomvcFill -count=1` — Expected: FAIL.
- [ ] **Step 3: Convert and complete.**
- [ ] **Step 4: Run** Step 2; `GOWORK=$TMP/tprd-plat.work go test -run 'TestFixtures_|TestConformance_Chain' -count=1` — Expected: PASS. The run against harvested `impl/` (`-discriminate`) is verified in Task 6.14 and the release-tag job.
- [ ] **Step 5: Commit** `test(conformance): todomvc plans are fills; setup goes through each component's own layer`

### Task 6.11: APP verbs on form and fill

**Files:**
- Modify: `$APP/.aiarch/state/project.json`: `projectStateAccess.$defs` — `TestPlanRecord` per SPEC §5.9; `Fill` `oneOf` (13 variants, `x-go-sumtype`), `Principal`, `ExtraSubject`, `SetupCall`, `EnvStep` sum, `PathSeg` sum; delete `ScenarioBinding`, `StepBinding`, `Probe`, `TestArg*`, `ArrangeCall*`, `SkipReason`, `Expect`, `AcceptancePlanRecord` (acceptance uses `TestPlanRecord`); `deliveryManager.$defs.ScenarioView.binding` → `lowered: LoweredScenarioView`
- Regenerate: both `contract.gen.go`
- Create: `server/cmd/aiarch-state-mcp/testplanform.go` (`getTestPlanForm`)
- Modify: `checktestplan.go` (input becomes `{contract, fill, partial}`; body = `testplan.Check` with `testgen.Tier1`), `recordtestplan.go` + `constructverbs.go` (`recordPhaseArtifact` testPlan gate = `validate.PlanWriteGate`; refuses `partial`), `tools.go` (register `getTestPlanForm`; descriptions; `listComponentScenarios` stays registered until Task 6.13, preflight F-21), `constructverbs.go` `reportPlanDefect` (names `[]HoleID`), `server/internal/manager/delivery/deliverymanager.go` (`scenariosToContract` renders `testgen.Lower(form, fill)`)
- Modify [preflight F-20: `hasRulePrefix` (`cmd/aiarch-state-mcp/checks.go:396`) is `strings.HasPrefix`, so a prefix "OBS" would also admit "OBS-E", likewise PRE-E, RUNAS-E and DISC-E]: `.aiarch/state/project.json` `serviceContracts.reviewEngine.$defs.SpecCheckSource` gains `ruleIds: string[]` (exact rule ids; regenerates `server/internal/engine/review/contract.gen.go:98`); `checks.go` `ruleInScope` (:387) and its other `hasRulePrefix` caller (:376) take the exact-id list too: an id is admitted iff it is in `RuleIDs` (`id == p`) or matches a `RulePrefixes` entry; `server/internal/engine/review/reviewengine.go` `tpRuleCheck` (:1581-1592) and `atpRuleCheck` (:1597-1602): `rule:tp`, `rule:tp:<c>` and `rule:atp` set `RuleIDs: ["OBS","PRE","RUNAS","DISC","VALUE","STALE"]` and no `RulePrefixes`; findings are scoped to `c` by `HoleLocus` within `c`
- Modify [preflight F-25]: `checktestplan_test.go` (Task 1.5's tests). `TestCheckTestPlan_TPBoundCollapsedWhenOtherFindings` is deleted: TP-BOUND is unrepresentable once every hole is in the form. `TestCheckTestPlan_WritesNothing`, `TestCheckTestPlan_SameVerdictAsRecord` and `TestCheckTestPlan_GroupsByScenario` are rewritten against form + fill; the last becomes `TestCheckTestPlan_GroupsByHole` (SPEC §5.8 "grouped by hole"). `renderPlanFindings` groups by HoleID.

**Interfaces (Produces):**
```go
type getTestPlanFormInput struct{ Contract string `json:"contract"` }
func (s *Session) getTestPlanForm(in getTestPlanFormInput) (string, error) // the form JSON with Path rendered and Context attached
type checkTestPlanInput struct{ Contract string `json:"contract"`; Fill json.RawMessage `json:"fill"`; Partial bool `json:"partial"` }
type reportPlanDefectInput struct{ Contract string; Holes []string; Rationale string } // holes are HoleIDs of the committed fill
```
- [ ] **Step 1: Write the failing tests:**
```go
func TestGetTestPlanForm_MatchesTestplanForm(t *testing.T)   // JSON equals testplan.Form for a fixture contract
func TestCheckTestPlan_IsRecordGate(t *testing.T)           // same findings as the record refusal for 4 fills
func TestRecordPhaseArtifact_RefusesPartialFill(t *testing.T)
func TestRecordPhaseArtifact_StoresDigestAndHoles(t *testing.T)
func TestReportPlanDefect_NamesHoleIDs(t *testing.T)        // an unknown HoleID is refused
func TestReviewEngine_RuleTPUsesFamilies(t *testing.T)      // rule:tp:<c> RuleIDs == the six families exactly; RulePrefixes empty
func TestRuleInScope_ExactIdsDoNotAdmitDesignTwins(t *testing.T) // under rule:tp:<c>, OBS is in scope and OBS-E, PRE-E, RUNAS-E, DISC-E are not
func TestCheckTestPlan_GroupsByHole(t *testing.T)           // replaces TestCheckTestPlan_GroupsByScenario
func TestRecordPhaseArtifact_KeyMustBeContract(t *testing.T) // TP-KEY made unrepresentable: a testPlan mapKey that is not a serviceContracts key is refused by verb-argument validation
```
- [ ] **Step 2: Run** `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp ./internal/engine/review -run 'TestGetTestPlanForm|TestCheckTestPlan|TestRecordPhaseArtifact_|TestReportPlanDefect_NamesHoleIDs|TestReviewEngine_RuleTP|TestRuleInScope_' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; regenerate; rewrite or delete the Task 1.5 tests as listed.
- [ ] **Step 4: Run** Step 2; `$TMP/ws-gotest.sh go test ./internal/manager/delivery -run Scenario -count=1`; `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestPromptSurface|TestValidate_SlotScoping' -count=1` — Expected: PASS. Own plans are converted in Task 6.12, which lands immediately after this task with no release between; `TestOwnProject*` is run there.
- [ ] **Step 4b: Build** (generated plan types deleted; `SpecCheckSource` gains a field): `$TMP/ws-gotest.sh go build ./...` and `$TMP/ws-gotest.sh go vet ./cmd/aiarch-state-mcp ./internal/resourceaccess/projectstate ./internal/manager/delivery ./internal/engine/review` — Expected: clean.
- [ ] **Step 5: Commit** (APP) `feat(aiarch-state-mcp)!: getTestPlanForm, checkTestPlan and record on form+fill`

### Task 6.12: Own project converted and waived

**Files:**
- Create (scratch, not committed): `$TMP/ownconvert/main.go` calling `migrate.ConvertPlan` over the 33 own plans (own `phaseArtifacts.acceptancePlan` is absent; there is no acceptance plan to convert [preflight F-22])
- Modify: `$APP/.aiarch/state/project.json` (`phaseArtifacts.testPlan[*]`; `ruleWaivers`: drop TP-ACTOR-OBSERVED, TP-EXPECT-REQUIRED, TP-PRINCIPAL, TP-PROBE, TP-STATE, TP-UI-ACTION and the dated TP-EXPECT waiver if Task 1.4 added one (all their rules were deleted in Task 6.7); add OBS, PRE, RUNAS, DISC, VALUE, STALE with reason "ruling 8: own-plan rebinding scheduled", expires 2026-12-31)
- ATP-BOUND [preflight F-22]: drop its waiver only if `TestOwnProject_PlansDecodeAsFills` shows no Error for the absent acceptance plan once ATP-BOUND is gone. Otherwise replace it with a waiver on the family that finding carries (same reason, same expiry), and name that family in the commit body.

Unfilled holes stay absent from `holes`; they surface as `STALE/missing` Warnings under the STALE waiver. The record still decodes (GC-5).

- [ ] **Step 1: Write the failing test:** `func TestOwnProject_PlansDecodeAsFills(t *testing.T)` in `ownproject_test.go`. Every own plan decodes with `testplan.DecodePlan`. `validate.Run` over the own project reports zero Errors and **zero STALE findings of Error severity**, and no `STALE/extra` at all, because the converter writes only form holes. [preflight F-09] It does **not** assert `formDigest == Form(...).Digest`: a digest mismatch alone is not a finding (SPEC §5.8 phase 2 diffs hole ids), and the gate is what the test pins.
- [ ] **Step 2: Run** `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run TestOwnProject -count=1` — Expected: FAIL.
- [ ] **Step 3: Convert**; edit waivers.
- [ ] **Step 4: Run** `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestOwnProject|TestAdmit_PassesOwnProject' -count=1` — Expected: PASS. Record unfilled-hole counts per plan in the commit body.
- [ ] **Step 5: Commit** (APP) `chore(state): own test plans converted to fills; family waivers replace TP-* waivers`

### Task 6.13: Test-engineer prompts; Bash withdrawn from the stp (SPEC §10.1)

**Files:**
- Modify: `$PLAT/method-assets/assets/claude/commands/{service,frontend,acceptance}-test-plan.md` (delete Step 2 and every item SPEC §10.1 lists; each command points to the skill's procedure), `skills/the-method-testing/SKILL.md` (the ≈400-word procedure, SPEC §10.1 steps 1–7, plus the generated hole table between `<!-- teach:begin -->` and `<!-- teach:end -->`), `agents/test-engineer.md` (tools: `getTestPlanForm`, `checkTestPlan`, `recordPhaseArtifact`, `reportPlanBlocker`, `publishDraft`, `getOperatorNotes`, `run_checks`, reads)
- Create: `$PLAT/framework-go/cmd/gen-teach/main.go` → writes `framework-go/testplan/teach.gen.go` and the skill table block. [preflight F-08] It emits a teach line for **every Fill, Discharge and EnvStep variant**, which is what gate 6 (Task 7.3, SPEC §12.6) requires: `var teachFill = map[FillKind]string{...}`, `var teachDischarge = map[string]string{...}` and `var teachEnv = map[string]string{...}`, the last two keyed by the variant's wire kind. Each line is the first sentence of the variant's Go doc comment. `Hole.Teach` reads them. In the same commit: delete Task 4.5's hand map `teachPlaceholder` (`hole.go`) and regenerate `testplan/testdata/form_todomvc_listmanager.golden.json` (`go test ./testplan -run TestForm_Golden -update`); the golden changes only in `teach` text, so the structural `Digest` is unchanged (F-09).
- Modify [preflight F-21]: `$PLAT/method-assets/assets/claude/commands/{testing-harness-detailed-design,testing-harness-construction,testing-perf-detailed-design}.md` and `skills/the-method-review-routing/SKILL.md` still use `listComponentScenarios`; rewrite each to `getTestPlanForm` (or the delivery view's `lowered` scenarios, where the reader wants lowered steps) and regenerate their manifests here, in the same PLAT release as the stp commands.
- Modify (APP, moved here from Task 6.11 so APP never registers fewer tools than a manifest grants, preflight F-21): `$APP/server/cmd/aiarch-state-mcp/tools.go` (delete the `listComponentScenarios` registration), `scenarioverbs.go` (delete the verb), `scenarioverbs_test.go`, and `server/internal/resourceaccess/projectstate/projectstateaccess.go` (any helper used only by it)
- Modify [preflight F-28]: `$PLAT/method-assets/lifecycles.json` `exitCriterion` strings at :46, :68, :198 ("Every projected scenario is bound and the TP-* rules pass") → "Every form hole is filled and checkTestPlan reports nothing"; :133 ("Every residual use-case scenario is bound and the ATP-* and TP-* rules pass") → "Every acceptance form hole is filled and checkTestPlan reports nothing"
- Modify: `$PLAT/method-assets/cmd/gen-stepmanifest` + `stepmanifest.go`: a typed per-command withdrawal `var withdrawnTools = map[string][]string{"service-test-plan": {"Bash"}, "frontend-test-plan": {"Bash"}, "acceptance-test-plan": {"Bash"}}` subtracted from the charter tools; `"Bash"` added to `scopableBuiltinTools` so `DisallowedBuiltinTools` denies it where withdrawn [resolved: Bash is granted by the shared test-engineer charter and is not a deny candidate today, so the charter alone cannot withdraw it per step]; `stepmanifest_test.go`'s observed-superset check subtracts `withdrawnTools` explicitly (a declared withdrawal, not a silent starvation)
- Modify: `$PLAT/method-assets/assets/claude/commands/{service,frontend}-integration.md` (SPEC §8: the integration agent never edits the fill; `reportPlanDefect` names HoleIDs)
- Test: `testplan_prompts_test.go` (`TestPrompts_CiteTheRulesThatEnforceThem` deleted, SPEC §10.4). [preflight F-24] Task 1.3's `TestPrompts_TeachExpectSum` and `TestPrompts_TestPlanDryRunsBeforeRecording` are retargeted from the three `*-test-plan.md` commands, which are now pointers, to `skills/the-method-testing/SKILL.md`: the SKILL carries an envelope example with `"kind":"returns"` and names `checkTestPlan` before `recordPhaseArtifact`. Also `stepmanifest_test.go`, `lifecycles_test.go`, `$APP/server/cmd/aiarch-state-mcp/scenarioverbs_test.go`

Needles [preflight F-33]: word-bounded regexes on the wire tokens, never bare substrings, so teaching such as "derived skip" stays legal: `\bseedResource\b`, `"kind":\s*"skip"`, `\bskipReason\b`, `\barrangeRef\b`, `"hook"`, `\bc[123]\b`.

- [ ] **Step 1: Write the failing tests:**
```go
func TestPrompts_TestPlanProcedureWrittenOnce(t *testing.T) // the SKILL has the 7 steps; each *-test-plan.md references the skill and has no TP-/ATP- rule id
func TestPrompts_NoSeedNoSkipNoHook(t *testing.T)           // the stp prompts match none of the F-33 needles above
func TestManifest_StpHasNoBash(t *testing.T)                // the three test-plan manifests omit Bash; DisallowedBuiltinTools includes Bash for them and not for service-construction
func TestManifest_BashDeniedOnlyWhereWithdrawn(t *testing.T) // [preflight F-29] across every dispatchable command, DisallowedBuiltinTools contains Bash iff the command is one of the three test-plan commands
func TestManifest_StpTools(t *testing.T)                    // grants getTestPlanForm, checkTestPlan, reportPlanBlocker; not listComponentScenarios
func TestManifest_NoCommandGrantsListComponentScenarios(t *testing.T) // [preflight F-21] no manifest and no command/skill text names listComponentScenarios
func TestPrompts_IntegrationNamesHoleIDs(t *testing.T)      // {service,frontend}-integration.md: reportPlanDefect takes hole ids; no instruction to edit the plan
func TestLifecycles_ExitCriteriaNameNoRuleIds(t *testing.T) // [preflight F-28] no exitCriterion contains "TP-" or "ATP-"
func TestGenTeach_RegenerationIsNoOp(t *testing.T)          // framework-go: gen-teach over the tree reproduces teach.gen.go byte for byte; teachPlaceholder no longer exists
// APP
func TestToolSurface_NoListComponentScenarios(t *testing.T) // moved here from Task 6.11
```
- [ ] **Step 2: Run** `cd $PLAT/method-assets && GOWORK=off go test . -run 'TestPrompts_TestPlanProcedure|TestPrompts_NoSeedNoSkip|TestPrompts_IntegrationNamesHoleIDs|TestManifest_|TestLifecycles_ExitCriteria' -count=1`; `cd $PLAT/framework-go && GOWORK=off go test ./testplan -run TestGenTeach -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; run `GOWORK=off go run ./cmd/gen-teach` (from `framework-go`) and `go run ./cmd/gen-stepmanifest`; regenerate the form golden; delete `listComponentScenarios` in APP.
- [ ] **Step 4: Run** `GOWORK=off go test . -count=1` (method-assets); `cd $PLAT/framework-go && GOWORK=off go test ./testplan -count=1`; `$TMP/ws-gotest.sh go test ./cmd/aiarch-state-mcp -run 'TestToolSurface|TestPromptSurface|TestManifest' -count=1` — Expected: PASS.
- [ ] **Step 4b: Build** (`teachPlaceholder` deleted; APP verb deleted): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./testplan/... ./cmd/gen-teach`; `cd $PLAT/method-assets && GOWORK=off go vet ./...`; `$TMP/ws-gotest.sh go build ./...` and `$TMP/ws-gotest.sh go vet ./cmd/aiarch-state-mcp` — Expected: clean.
- [ ] **Step 5: Commit** (PLAT) `feat(method-assets)!: the test engineer fills a generated form; Bash withdrawn from the test-plan step` and (APP) `feat(aiarch-state-mcp)!: listComponentScenarios retired`

### Task 6.14: webApp renders the lowered plan

**Files:** Modify `$APP/webApp/src/contracts/{schema.ts (gen:api),types.ts,wire.ts}`, `components/construction/renderers/{ScenarioBrowser.tsx,ScenarioPlanView.tsx,ScenarioRow.tsx,scenarioPresentation.ts}` (render `lowered`: setup calls, env steps, steps with inputs/expect/probes, derived skip; `Fill` and `EnvStep` switches end in `assertNever`); `webApp/scripts/scenario-row.test.mjs`. The per-component flow diagrams stay (memory "review aids are first-class").

- [ ] **Step 1: Write the failing test** in `scenario-row.test.mjs`: a lowered step with a `ref` input renders "← s1.result.listId"; a derived skip renders "skipped until <activity>"; a setup call renders "<component>.<op> as <principal>".
- [ ] **Step 2: Run** `cd $APP/webApp && node --test scripts/scenario-row.test.mjs` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `npm run typecheck && npm run lint && npm run format:check && node --test scripts/scenario-row.test.mjs` — Expected: PASS.
- [ ] **Step 5: Review stop:** boot the app on own state; Playwright screenshots of one component's scenario browser; present for founder review.
- [ ] **Step 6: Commit** (APP) `feat(webApp): scenario views render the lowered plan`

### Task 6.15: S6 release and verification

- [ ] **Step 1: Lint** every touched package (testplan, validate, methodcheck, testgen, cmd/testgen, scenariohost, method-assets, cmd/gen-teach).
- [ ] **Step 2: Dry run** `bash $TMP/release-train.sh --dry-run`.
- [ ] **Step 3: Release:** run the release-train script /Users/davidmarne/.claude/jobs/a7cfb4f6/tmp/release-train.sh (the founder runs it if the agent push is denied).
- [ ] **Step 4: Verify** (SPEC §14 S6): `cd $PLAT/framework-go && GOWORK=off go test ./testplan/... ./validate -count=1`; `cd $PLAT/framework-go-app-generator && GOWORK=off go test ./testgen -run 'TestTier1|TestLower' -count=1`; `cd $PLAT/framework-go-conformance && GOWORK=off go test -run 'TestTodomvcFill|TestConformance_Chain' -count=1`; the `conformance-discriminate-impl` job (`platform-checks.yml:259`, whose check run `release-gate.yml:61-70` requires) green on the tag (todomvc fills run green against harvested `impl/`); `cd $APP/server && GOWORK=off make gen-models-check gen-tests-check && GOWORK=off go test ./cmd/aiarch-state-mcp -run 'TestOwnProject|TestGetTestPlanForm|TestCheckTestPlan' -count=1` — Expected: PASS.

---

## Stage S7 — Rule algebra in CI (SPEC §12)

### Task 7.1: `RuleSpec` registry; gates 4 and 5

**Files:** Create `framework-go/testplan/rulespec.go`, `gate4_test.go`, `gate5_test.go`

```go
type Tier int
const ( DesignExists Tier = iota + 1; PlanForAll )
type Facet string // Coverage, Input, Ref, Expect, Observe, Precondition, Identity, Vacuity, UI, ContractSurface, ViewSurface
type RuleSpec struct {
    ID              Family
    Facets          []Facet
    Tier            Tier
    Owners          []Owner // [preflight F-30b] the closed set of owners a family may name (OBS-E: DetailedDesign or Architecture)
    Partner         Family // the twin on the other tier ("" for VALUE, STALE)
    SharedPredicate string // "AccessOf" | "Mints" | "Discharges" | "killed" | "separated"
}
var Registry = []RuleSpec{ /* the 10 families */ }
type Interaction struct{ A, B Family; Mutation string } // the rows gate 2 enumerates
var Interactions = []Interaction{ /* filled in Task 7.2 */ }
```
- [ ] **Step 1: Write the failing tests:**
```go
func TestGate4_TwinsSharePredicate(t *testing.T)   // each DesignExists spec names a PlanForAll partner with the same SharedPredicate; go/ast: both families' entry functions call it
func TestGate4_OnePredicatePerConcept(t *testing.T) // go/ast over testplan, methodcheck, framework-go-app-generator/testgen: no function other than AccessOf/Mints/killed/ZeroResult/Satisfies decides access, blocking, minting, zero or subset (name + body heuristics: reads ContractOperation.ReadOnly/Blocking, or compares to a zero result)
func TestGate5_FacetPairsHaveInteractionRows(t *testing.T) // every pair of specs sharing a Facet appears in Interactions
func TestRegistry_OwnersCoverEmittedFindings(t *testing.T) // every Finding the fixtures and kits produce has an Owner in its family's RuleSpec.Owners
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go && GOWORK=$TMP/tprd-plat.work go test ./testplan -run 'TestGate4|TestGate5|TestRegistry_Owners' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** the registry; fix any second predicate found at its root (delete the duplicate, call the one function).
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 4b: Build** (a duplicate predicate deleted in Step 3 changes the surface of the package that held it): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./...`; `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go vet ./...` — Expected: clean.
- [ ] **Step 5: Commit** `feat(testplan): RuleSpec registry; gates 4 (one predicate) and 5 (facet matrix)`

### Task 7.2: Gate 2, remedy closure

**Files:** Create `framework-go/testplan/gate2_test.go`, `mutations_test.go`; extend `remedyapply.go` with plan remedies

```go
func ApplyPlanRemedy(f PlanForm, r TestPlanRecord, rem PlanRemedy) (TestPlanRecord, error) // FillHole: witness value satisfying Constraint; PickOption: first listed option with witness holes
```
Mutation catalog (each a named sub-test, per fixture witness): drop a probe; zero an expectation; make a Separate pair equal; remove a principal; delete a mint; switch a probe to a blocking read; point a setup at a lower layer; send a JSON value where a string is required. Plus REVIEW §2b contradictions 1–8 as named sub-tests (`contradiction1_..` – `contradiction8_..`), each built from the kit that reproduces it.

- [ ] **Step 1: Write the failing test:** `func TestGate2_RemedyClosure(t *testing.T)` — for each (fixture, contract, mutation): `Check` finds ≥1 finding; applying every remedy of every finding mechanically yields `Check == nil`, and no intermediate step introduces a finding of a family absent before; on failure the sub-test names both families. Populate `Interactions` with one row per (family pair, mutation) the test exercises.
- [ ] **Step 2: Run** `GOWORK=$TMP/tprd-plat.work go test ./testplan -run TestGate2 -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement** `ApplyPlanRemedy`; fix any family conflict at its cause.
- [ ] **Step 4: Run** Step 2; `-run TestGate5` again — Expected: PASS.
- [ ] **Step 5: Commit** `test(testplan): gate 2 — every remedy clears its finding without raising another family`

### Task 7.3: Gates 6 and 7

**Files:** Create `framework-go/testplan/gate6_test.go`, `gate7_test.go`

- [ ] **Step 1: Write the failing tests:**
```go
func TestGate6_EveryVariantTaught(t *testing.T)    // every Fill, Discharge and EnvStep variant has exactly one teach line; teach.gen.go is regeneration-clean
func TestGate6_SkillTableMatches(t *testing.T)     // the block between teach markers in method-assets the-method-testing SKILL.md equals the generated table (reads ../../method-assets/...)
func TestGate7_NoProseRead(t *testing.T)           // go/ast over testplan and framework-go-app-generator/testgen: no selector read of ActivityNode.Label, scenario.Node.Label, Guard.Guard, or a Reply label outside the allowlisted renderers
func TestGate7_AllowlistIsExact(t *testing.T)      // every allowlist entry names a function that exists and reads a label; a stale or unused entry fails
```
[preflight F-31] The exemption is a **closed allowlist** of fully qualified renderer functions declared in `gate7_test.go` (`var proseRenderers = []string{"testplan.renderPath", ...}`), not a name pattern. A function named `render*` or `describe*` gets no exemption from its name, and adding an entry is a reviewed edit to the test file.
- [ ] **Step 2: Run** `GOWORK=$TMP/tprd-plat.work go test ./testplan -run 'TestGate6|TestGate7' -count=1` — Expected: FAIL until any offending read is moved into a renderer.
- [ ] **Step 3: Fix** offending reads at their cause.
- [ ] **Step 4: Run** Step 2 + lint — Expected: PASS.
- [ ] **Step 4b: Build** (moved reads may change function signatures): `cd $PLAT/framework-go && GOWORK=off go build ./... && GOWORK=off go vet ./testplan/...`; `cd $PLAT/framework-go-app-generator && GOWORK=$TMP/tprd-plat.work go build ./... && GOWORK=$TMP/tprd-plat.work go vet ./testgen` — Expected: clean.
- [ ] **Step 5: Commit** `test(testplan): gates 6 (teaching is generated) and 7 (no prose read)`

### Task 7.4: Gate 9 and CI wiring; gate 1 blocking

**Files:**
- Create: `$PLAT/framework-go-conformance/generator_agreement_test.go`
- Modify: `$PLAT/.github/workflows/platform-checks.yml`. Add a `testplan-algebra` job running `go test ./testplan -run 'TestWitness|TestGate'` on PRs touching `framework-go/{scenario,testplan,methodcheck}`, `framework-go-app-generator/testgen`, `framework-go-scenariohost` and `method-assets`. Add the gate 9 static-vs-runtime comparison (`TestGate9_StaticDiscAgreesWithRuntime` with `AIARCH_CONFORMANCE_IMPL=1`) to the existing `conformance-discriminate-impl` job at `platform-checks.yml:259`. [preflight F-26, anchor 13] That job lives here, not in `release-gate.yml`.
- Modify: `$PLAT/.github/workflows/release-gate.yml`. Add `testplan-algebra` to the required-check loop at :70 (`for check in conformance conformance-proof ... conformance-discriminate-impl; do`) and to the step name at :61 and the header comment at :7. `release-gate.yml` only requires check runs; it runs no tests.

- [ ] **Step 1: Write the failing tests:**
```go
func TestGate9_Tier1CleanOnEveryWitness(t *testing.T)        // every fixture contract
func TestGate9_StaticDiscAgreesWithRuntime(t *testing.T)    // todomvc: the ops static DISC admits == the ops -discriminate kills on harvested impl/ (runs only when AIARCH_CONFORMANCE_IMPL=1, as the release-tag job sets it)
```
- [ ] **Step 2: Run** `cd $PLAT/framework-go-conformance && GOWORK=$TMP/tprd-plat.work go test -run TestGate9_Tier1 -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; edit workflows; gate 1 (`TestWitness_ExistsForSatisfiableFixtures`) runs in the new job, blocking.
- [ ] **Step 4: Run** Step 2; `actionlint .github/workflows/platform-checks.yml .github/workflows/release-gate.yml` if installed — Expected: PASS.
- [ ] **Step 5: Commit** `ci: rule algebra gates 1, 2, 4–7, 9 are blocking`

### Task 7.5: S7 release and verification

- [ ] **Step 1: Lint** testplan, conformance.
- [ ] **Step 2: Dry run** `bash $TMP/release-train.sh --dry-run`.
- [ ] **Step 3: Release:** run the release-train script /Users/davidmarne/.claude/jobs/a7cfb4f6/tmp/release-train.sh (the founder runs it if the agent push is denied).
- [ ] **Step 4: Verify** the $0 success criteria (SPEC §13): on the tag's Platform Checks run, `testplan-algebra` and `conformance-discriminate-impl` are green; locally `cd $PLAT/framework-go && GOWORK=off go test ./testplan -run 'TestWitness|TestGate|TestHalts' -count=1` — Expected: PASS, including each of the six halt fixtures closing for the reason SPEC §13's table gives (assert one sub-test per halt in `TestHalts_NoDesignCauseReachesStp`). Run `go run ./cmd/testplan-baseline` over the archives again and commit the after-table beside the S4 baseline in BENCH.

---

## Stage S8 — Restart the todomvc bench loop (SPEC §13 paid-run criteria)

### Task 8.1: The stp criteria analyzer ($0)

**Files:** Create `/Users/davidmarne/mixofrealitystudio/archistrator-bench/src/analysis/stpCriteria.ts`, `test/stpCriteria.test.ts` (bench tests are flat under `test/`; there is no `test/analysis/`), and the mini-harvest fixture under `test/fixtures/stp-mini-harvest/`

```ts
export interface StpCriteria {
  stpTasks: number; firstAttemptPasses: number; halts: number;          // every stp passes on attempt 1; no halts
  decodeRefusals: number;                                                // 0
  recordCallsPerPlan: Record<string, number>;                            // each ≤ 2
  firstWriteAcceptance: number;                                          // ≥ 0.90
  bashCallsInStp: number;                                                // 0
  planBlockers: { admitted: number; designGateMisses: string[] };       // each admitted blocker listed as a design-gate defect
  integrationPlanGeneratorDisagreements: number; discriminateSurvivorsAdmittedStatically: number; // 0, 0
  stpCostPerRecordedPlanUsd: number;                                     // ≤ 0.52 (half of $19.74 / 19)
}
export function stpCriteria(harvestDir: string): StpCriteria; // reads harvest/traces/*.jsonl, run.json, serve.log (stp episode = init lists command *-test-plan)
export function verdict(c: StpCriteria): { pass: boolean; failures: string[] };
```
- [ ] **Step 1: Write the failing tests** over a committed mini-harvest fixture (two stp episodes: one passing first try, one with a decode refusal and a Bash call) asserting each field and `verdict(...).failures` naming `decodeRefusals` and `bashCallsInStp`.
  [preflight F-34] The same file also holds the historical check as an executable assertion: `it.runIf(existsSync(<RUN-0NN harvest dir>))` for each of RUN-039..044 (paths resolved from `analysis/todomvc/ledger.jsonl` by run id), asserting `verdict(stpCriteria(dir)).pass === false`. Where a harvest is absent the case is reported as skipped, never passed.
- [ ] **Step 2: Run** `cd /Users/davidmarne/mixofrealitystudio/archistrator-bench && npx vitest run test/stpCriteria.test.ts` — Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2 — Expected: PASS, with each present RUN-039..044 harvest asserted `pass:false`. Paste the vitest summary (passed/skipped per historical run) into the commit body.
- [ ] **Step 5: Commit** (BENCH) `analysis: stp first-pass criteria (test-plan redesign §13)`

### Task 8.2: One paid todomvc run and its verdict

Follow `archistrator-bench/experiments/PROTOCOL.md` exactly (memory "bench optimization loop": no PRs, push to main, ≤ $150/run).

- [ ] **Step 1: Hygiene and build** (PROTOCOL §3.1a, §3.2): disk hygiene, then `build-local.sh` on the released APP and PLAT shas; the build stamp must name them.
- [ ] **Step 2: $0 smoke and cheap probe** (PROTOCOL §3.3, §3.4) — Expected: both pass.
- [ ] **Step 3: Paid launch** (PROTOCOL §3.5): rate-window probe, detached launch (never a harness background task), ceiling $150.
- [ ] **Step 4: Evidence freeze and ledger** (PROTOCOL §3.6, §7): append the run to `analysis/todomvc/ledger.jsonl`.
- [ ] **Step 5: Verdict:** run `stpCriteria` on the harvest and record the result in the ledger notes. Success = every SPEC §13 paid-run criterion holds. On any miss, triage per PROTOCOL §4: an admitted `reportPlanBlocker` is filed as a design-gate defect (never as a new rule); a structural stp failure is a defect in this plan's engine and is fixed at its cause before the next paid run.
- [ ] **Step 6: Commit** (BENCH) the ledger entry and analysis; push per PROTOCOL (ListAgents + `git fetch` first).

---

## Success criteria (SPEC §13, restated for the executor)

**At $0, before any paid run (S4–S7 gates):** a witness exists for every fixture contract that passes the design gates (gate 1); remedy closure is 100% (gate 2); each of RUN-039, 040, 041, 042, 043, 044 is a fixture and closes for the reason SPEC §13's table gives.

**On the next todomvc paid run (after S7):** every stp passes on attempt 1 and no stp halts; zero decode refusals; every stp records within ≤ 2 `recordPhaseArtifact` calls and first-write acceptance ≥ 90%; zero Bash invocations in stp episodes; zero `reportPlanBlocker` reports the design gates should have caught (each admitted one logged as a design-gate defect); zero integration failures tracing to a plan/generator disagreement and zero `TP-DISCRIMINATE` survivors among statically admitted plans; stp cost per recorded plan ≤ half of $1.04.

## Deferred (not planned)

- SPEC §16 read-only external feeds ("write a stub/fake service to run in its place"): **DEFERRED** by founder decision. No stage needs it; when a project first has such a component, it gets its own spec and plan.
- [preflight F-35, earmark] APP's `projectstate.OperationReadOnly` (`projectstateaccess.go:14609`) duplicates `methodcheck.OperationReadOnly`, and gate 4 (Task 7.1) scans only PLAT. Out of this plan's scope. The one in-scope consequence is pinned in Task 5.6: `recordServiceContract` never name-forces `blocking`.

## Founder flags

- [preflight F-09] `Digest` hashes the form's **structure** only (scenarios, steps, ops, holes and their kinds, accepts, schemas, options, ref targets), not `Teach`, `Context` or the rendered `Path`. This reads SPEC §5.8's "sha256 of the canonical form" as the canonical structure. Task 6.12 asserts zero STALE Errors instead of digest equality.
- [preflight F-27] UC-PATH-OUTCOME-DISTINCT is deleted in S3, before DISC/DISC-E replace it, as SPEC §14 S3 / §15.6 direct. This is the one sanctioned exception to the "deleted with its replacement" rule.
