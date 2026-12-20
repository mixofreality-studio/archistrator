# Archistrator three-phase strategy: dev cycle, correctness, bench apps

Status: **APPROVED** by the founder on 2026-12-20, with the §9 rulings below. Still no paid runs and no merge to main without the founder.

## 0. Decisions already made (founder, 2026-12-19)

1. **Fewer agent-written parts, not smarter gates.** When an agent is stuck because a form or contract can't express something, fix the form. Do not add a claim route that then needs anti-gaming checks.
2. **No paid bench runs until the cheap small-app rung (Rung 2, §4.1) passes.**
3. **Merge the repos.** Fold `archistrator-platform` and `archistrator-bench` into the `archistrator` repo as one multi-module monorepo.
4. **Park objectives 3, 5, 8 and 10** (operations revenue, cost forecasting, programmatic access, hard operations) until the bench apps build well. This strategy serves objectives **2** (verifiable standard), **4** (agents play every role), **7** (audit and intervention) and **11** (configurable oversight).
5. **Libraries and stress tests are first-class things archistrator manages.** Then archistrator can, in time, edit its own libraries and its own bench, and so can any customer who needs libraries or load tests.
6. **The strategy must follow The Method.** See §2.

Earlier input: the December 16 system-architect report on libraries and stress testing. It was extracted from that session to `docs/superpowers/specs/2026-12-16-libraries-and-stress-testing-investigation.md`. The Method-alignment review is in `2026-12-19-three-phase-strategy-method-review.md`, and its fixes are folded in.

## 1. Where we are, measured (2026-12-19)

| Measure | Today |
|---|---|
| Plan start → last commit | median **40 h**, worst **157 h** (last 5 plans) |
| Full local verify (build, lint, method-check, all tests) | **~76 min**, and **red** |
| `cmd/aiarch-state-mcp` tests alone | **61 min** (most recent changes touch it) |
| Focused verify, typical package | ~21 s (~76 s with method-check) |
| Static checks (build, vet, lint, method-check, gen-checks) | ~80 s |
| Main CI | **red**: Server Checks stops at `go fix -diff` (6 files), so later steps never run. UI Tests red on 10 of 10 main runs. |
| Release trains | 7 in 16 days at ~1.5 h each. 75 pin-bump commits since 11-01. 301 platform tags. |
| Bench run | median 1.1 h, worst 15.4 h. Latest: 83 min and $20, failed. |
| Self-host fixes | **0 verified ever.** One attempt took 8.5 h (3.5 h of it on setup). The one self-fix that landed weakened a gate and was reverted (4034b92d). |

Where the time went over the last ~3 weeks (the categories overlap):
- ~98 h of overnight parking;
- ~60 h of implement, review and fix loops;
- ≥19 h of the slow hook (removed 12-16);
- ~60 h of bench runs;
- ~10 h of release trains;
- ~6 h of test waits;
- ~5 h of rework.

The root causes of bench failures were mostly **tool and form defects**, not weak agents:
- the test-plan form can't express a principal or a server-minted value;
- the checker accepted invented values;
- the server refused a true defect report;
- a `find /` held sessions for 28 min.

The sources are `/private/tmp/claude-501/s/308212801203/scratchpad/devloop-timings.md` and `devcycle-history.md`, in the same directory.

## 2. Principles, aligned with The Method

1. **Decomposition by volatility stays the backbone.** The system is Managers, Engines, ResourceAccess, Resources and Utilities, with contracts designed before construction.
   - Platform code (framework-go, the generators, scenariohost, method-assets) sits outside the call chain (platform-runtime-doctrine §8).
   - A **Library** is a *packaging unit*, like a container in the Deployment & Operations Model. It is not a new kind of component.
   - **A runtime library must `realize` an existing Utility, Engine or ResourceAccess.** That gives it a volatility trace. It is built under that component's single `C-` activity, so its work is never counted twice.
   - **An `L-<id>` activity is derived only for a library that realizes no component**, for example a build tool, a generator or method assets. `L-` is added to the closed activity baseline (activity-list §"What derives").
   - Releasing is the last phase of the owning activity's lifecycle. It is never an activity of its own.
2. **The design is the authority, and agents fill in what it leaves open.**
   - Contracts come from the schema, and agents write component internals and test-plan fills.
   - Whatever can be derived (contracts, scaffolds, scenarios, activity lists) is generated, never agent-written.
   - **When an agent cannot express a true fact, we fix the form.** The agent never gets an argue-with-the-design route.
3. **Stress tests are not activities.** Testing is a phase of every activity's lifecycle, never an activity (activity-list §Step 2b; no `N-*` derives). A stress test is split three ways:
   - **Declaration.** It lives in the Deployment & Operations Model, with `objectiveLinks` and a threshold or a baseline.
   - **Rig.** It is a Library, or a justified additive activity.
   - **Run.** It is a venue job that the workflow records. An agent never records it.

   The workload is built from the **derived** use-case scenarios, never invented (testing anti-pattern "Inventing scenarios").
4. **Gates are the product, so they are protected. Judges and generators are treated differently:**
   - **Judges run at their released version**: framework-go/arch, methodcheck, the test-plan checker, and the risk-floor and review policies. A change to a judge is never judged by its own edit.
   - **Generators run at the branch version**: testgen, the app, HTTP and MCP generators, and scenariohost. Otherwise a generator change could never regenerate its own output for the drift gates. Their output is still judged by the released judges.
   - **Author separation (testing §7 R5).** Whoever changes a part never writes what judges it.
   - Every change to a judge needs an independent review and the founder's approval, whoever wrote it: archistrator or Claude.
5. **No non-contract exports.** Values cross layers through typed contract fields. Nothing is added to an allowlist (memory `no-non-contract-exports`).

## 3. Phase 1: a fast dev cycle

**Goal:** a change to archistrator is cheap to make, check and land.

**Baseline → target:**

| Metric | Baseline | Phase-1 exit |
|---|---|---|
| Plan start → merged | median 40 h | **median ≤ 8 h** over 5 consecutive plans |
| Focused verify after a change (any package, including the state tool) | 21 s to 61 min | **≤ 2 min** |
| Full pre-merge verify | ~76 min, red | **≤ 20 min, green**, run in CI in parallel |
| Main CI | red | **green on 10 consecutive main commits** |
| Cross-module release | ~1.5 h train, 3 repos | **one commit, tags cut automatically** |

**Work, in order:**

1. **1a. Green main.**
   - Apply the pending `go fix` rewrites, and fix `gen-tests-check` ("no answer" at `expectedVersion`).
   - Fix the UI scenario ("Activity amend architecture" button, and the `@preview-fixtures` glob).
   - Fix the `internal` hang (admissionrail_test.go:288, 11 min per run).
   - Fix the ~20 known reds, or quarantine each one with a named owner and a ledger entry. Nobody should be re-proving them for 8 minutes per plan.
2. **1b. Test tiers.**
   - Move the expensive state-tool tests behind an `integration` build tag: fresh-app composition, the npm and Chromium acceptance job, and the gate-timeout waits. They still run in CI and pre-merge, so no check is dropped. Only *when* they run changes.
   - Build each fixture once per test binary. `buildBinary` is called 40 times today, and `bornRepo`/`builtRepo` 58 times.
   - Give each Temporal scenario package its own sqlite file, so tests can run with `-p` greater than 1.
   - Add `make verify`, which checks only the affected packages, plus method-check when design or layer code changed.
   - Clean up the ~55 leaked postgres containers, and make tests remove their own.
   - Stop the `claude-assets` test step from overwriting the tracked `.claude/settings.json`.
3. **1c. Monorepo fold**, stage 1 of the December 16 report.
   - Fold platform and bench into `archistrator` and rename the module paths. No mirror repos.
   - Use `go.work` for in-repo development. A separate **consumer-view CI job** keeps `GOWORK=off` against the tags, so outside apps still see what they will really get.
   - One green commit tags every changed module, which retires pin trains and `release-train.sh`.
   - The §2.4 gate-library rule is enforced here as an architecture test. While the workspace is active, gate-defining modules are resolved at their released tag for judging.
   - Keep the bench rig in TypeScript for now.
4. **1d. Process.**
   - **Review scaled to risk.** Ordinary changes get one mid-tier reviewer. Opus multi-round review is for gate-defining code, contracts, and anything §2.4 protects.
   - **No overnight parking.** The loop (§6) keeps running unattended and stops only at a founder decision point (§8).
   - The self-host procedure becomes a script (`scripts/selfhost.sh`), with a preflight check that the stack is healthy and that the state-tool binary is current.

## 4. Phase 2: archistrator works correctly

**Goal:** archistrator behaves correctly, proven by fast, cheap, mostly deterministic tests rather than nightly paid benches.

### 4.1 The test ladder

| Rung | What | Agent | Cost and time | Runs |
|---|---|---|---|---|
| 0 | Contract, unit and arch tests | none | free, minutes | every change |
| 1 | One component, one activity, end to end through the real workflow and gate | **scripted or replayed** agent (recorded session or a fake that writes known code, including known-bad code) | free, ≤ 10 min | every change touching delivery, gates or the state tool |
| 2 | A tiny app: 2-3 components, one per layer, one use case with a principal and one server-minted value | real agents | ≤ $5, ≤ 30 min | nightly and before phase-3 runs |
| 3 | todomvc | real | budget §5 | phase 3 |
| 4 | gtd | real | budget §5 | phase 3 |
| 5 | archistrator self-host | real | budget §5 | phase 3 exit |

Rung 1 also covers **adversarial** cases: scripted agents that try known gaming moves. These include no commit, editing outside scope, a forged record, false defect claims, and stubbed code that makes every test fail cleanly. Each gate must reject them. This is how a gate change shows it is safe without a paid run.

### 4.2 The failure-intake rule

Every failure found on a higher rung, a bench run, or by manual UX testing goes through four steps:
1. It is reproduced on the **lowest rung** that shows it.
2. That reproduction becomes a permanent regression test.
3. It is fixed at the root cause, preferring a form or contract fix (§2.2).
4. It is ledgered, with the rung it escaped from.

### 4.3 Shrinking the agent-written surface

- **First:** BENCH-0A07's real root cause. The test-plan form must be able to express (a) the acting principal and (b) a value the server minted earlier in the scenario, referenced by name.
  - The FORM-GAP claim route from ec265e2f is not reinstated. The form becomes expressive enough that the claim is unnecessary.
  - The reviewer's failure-format matching from ec265e2f can be reused where it helps.
- **Keep a ledger of agent-authored artifact kinds.** For each kind, record whether it could be derived instead, and shrink the list each phase.

### 4.4 Project design comes first, then a minimal library slice

Libraries and stress tests are **new scope for archistrator's own project** (Directives 6, 7 and 9). Before any construction:
1. Run `/add-use-case` for "Release a library" and "Run a stress test".
2. Re-derive the activity list and the network.
3. Present at least three options (normal, compressed, subcritical) at an **SDP review**, where the founder picks one.

Construction starts only after that pick.

The minimal slice covers stages 2-3 of the December 16 report, amended by §2.1:
- **`systemDesign.libraries[]`.** Each entry has an id, a kind (runtime, build tool, assets or test host), the component it `realizes` (required for runtime libraries), its consumers, and a publish policy.
- **Activities.** A library that realizes a component is built under that component's `C-` activity. Only a library with no component gets an `L-` activity. Either way, the lifecycle ends in a gated **release** phase, and publishing is a human gate under every preset.
- **Contracts.**
  - The realized component keeps its schema-first service contract (App B and C limits).
  - Every other library has a **module surface**, derived from its released tag. Only the change to it is designed and approved, and `apidiff` checks the code against it.
  - A Go module API is never treated as a service contract.
- **Tests.**
  - Libraries are verified through their **consumers' derived scenarios**, plus typed **fixture plans** that a generator turns into tests. That keeps "tests have no author" (testing §7 R1 and R5).
  - There is no test-engineer authorship.
- **Proof.** It is proven first on a fixture app, then on one real archistrator library (projectmodel).

### 4.5 Phase-2 exit

- Rungs 1 and 2 are green on **10 consecutive** runs.
- The adversarial rung-1 suite passes, and every gaming move is rejected.
- Zero open "escaped" defects at Critical or Important.
- **One verified self-fix** lands through an `L-` or component activity: produced by archistrator, independently reviewed, and approved by the founder.

## 5. Phase 3: archistrator builds the bench apps well

**Goal:** archistrator builds todomvc, then gtd, then itself, to the standard objective 2 promises, unattended.

### 5.1 Stress tests become first-class (stages 4-5 of the December 16 report)

- Stress tests are declared in the Deployment & Operations Model, following §2.3:
  - **`evaluation` variant:** a corpus, and a statistical verdict against a baseline. It links to objectives 2 and 4.
  - **`load` variant:** a rate profile, and a threshold verdict. It traces to the parked objective 10, so it is **deferred** until that objective is unparked.
- Runs are budget-gated venue jobs, recorded by the workflow.
- **The bench becomes archistrator's own declared `evaluation` stress test**, so archistrator can edit and run its own bench. Its rig is a test-host Library.
- No archistrator-specific logic lives in the generic harness (code-health §8). Delivery operator policy stays in archistrator's own declaration.
- The founder's experiment protocol (EXP-001: gate-red-after-agent-green rate and the rest) stays an operating procedure, not a product feature.

### 5.2 "Builds well": done for each app

All of the following must hold on **3 consecutive runs**:
1. It finishes with **no human rescue** and no self-host fix mid-run.
2. **The UX check passes.** A Playwright manual pass covers every use case, with no blocking UX defect.
3. **The architecture review is clean.** The system architect finds no Critical or Important Method violation.
4. **No gate escapes.** Nothing is found in steps 2-3 that the gates should have caught. Any escape goes through §4.2.
5. **It is inside the budget.** Proposed budgets, for the founder to set:

| App | Cost per run | Wall-clock |
|---|---|---|
| todomvc | ≤ $30 | ≤ 2 h |
| gtd | ≤ $100 | ≤ 6 h |
| self-host | set after gtd | set after gtd |

The order is todomvc, then gtd, then archistrator self-host. A paid run for an app happens only when every lower rung is green.

## 6. The loop, the same in every phase

1. **Measure** the phase metrics (§3, §4.5, §5.2), done by a script, not by recollection.
2. **Pick** the largest lever or the lowest-rung failure. Exactly one item per iteration.
3. **Plan** it as a short plan with a ledger.
4. **Implement** with one implementer subagent.
5. **Review, scaled to risk** (§3 1d). Anything §2.4 protects goes to an independent Opus review and then a founder decision point.
6. **Verify** against the phase metric and the ladder (§4.1).
7. **Land** on a branch. Merge to main only at founder decision points.
8. **Record** the result: metric before and after, any escape, and any rulings.

The loop runs as a workflow with hard caps:
- items per night;
- paid dollars per night, which is $0 until phase 3;
- wall-clock per item;
- an automatic stop when the same failure repeats twice.

**Self-fixes:** for a bench failure, archistrator tries first, then the system architect (memory `bench-issue-triage-order`). Every self-fix gets the same independent review as a human-written change before it lands.

## 7. Guardrails

1. Gate-defining libraries are judged only at their released version. Changes to them need an independent review and the founder's approval (§2.4). This is enforced by an architecture test, not by convention.
2. No waivers, no `//nolint`, no allowlist additions, and no new non-contract exports.
3. No real `claude` runs in tests. A `claude` stub that exits 99 comes first on the test PATH, in both CI and `make verify`.
4. Paid runs only with the founder's go-ahead, each under a dollar cap.
5. Pushes go to branches only, never to main, except at a founder merge decision.
6. Every claim of a metric quotes its measurement command and output.

## 8. Where Dave decides

| When | Decision |
|---|---|
| Now | Approve this spec, and rule on §9 |
| After 1a + 1b | Merge to main (green CI) |
| Before 1c | Go-ahead for the monorepo fold, which renames module paths |
| Each protected-gate change | Approve after the independent review |
| Phase 1 → 2 | Phase-1 exit metrics are met |
| Before library or stress construction | Pick an option at the SDP review for the new scope (§4.4) |
| Phase 2 → 3 | Rung 2 green 10 in a row, plus the first verified self-fix. Go-ahead for paid runs, with budgets |
| Each library publish | The human release gate |
| Each app "done" | Accept 3 consecutive passing runs |

## 9. Rulings needed (with recommendations)

1. **Library contracts.**
   - **Recommend:** keep the realized component's schema-first contract. Other libraries get a module surface derived from their released tag, where only the change is designed and approved and `apidiff` enforces it (§4.4).
2. **Library tests.**
   - **Recommend:** use consumer-derived scenarios plus generator-built fixture plans, with no authored tests (§4.4).
   - Also rule on whether the R6 carve-out for platform modules ends once archistrator builds them. I recommend that it ends for each module as its library slice lands.
3. **The gate rule** (§2.4): judges run at their released version, generators at the branch version, and authors are kept separate from judges.
   - **Recommend:** yes.
6. **Quality ownership.**
   - **Recommend:** the QA-engineer role owns the test ladder (§4.1) and the escape ledger (§4.2), separate from the implementers.
4. **Phase-3 budgets** (§5.2).
   - **Recommend:** the numbers in the table, revised after the first rung-2 measurements.
5. **Branch disposition today.** `bench-fixes` holds the attempt-credit work (reviewed and green) and the ec265e2f revert.
   - **Recommend:** merge it to main after 1a, once main CI is green, rather than now on a red main.

## 10. Founder rulings (2026-12-20)

All six §9 recommendations are **approved as written**:
1. **Library contracts.**
   - A library that realizes a component keeps its schema-first contract.
   - Other libraries get a module surface derived from their released tag. Only the change is designed and approved, and apidiff checks it.
2. **Library tests.**
   - No authored tests: consumer-derived scenarios plus generator-built fixture plans.
   - The platform-module exemption (R6) ends for each module as its library slice lands.
3. **Gate rule.**
   - Judges run at their released version, and generators at the branch version.
   - Whoever changes a part never writes what judges it.
4. **Phase-3 budgets.** todomvc: $30 and 2 h. gtd: $100 and 6 h.
5. **bench-fixes.** Merge after main CI is green, not before.
6. **Quality ownership.** The QA-engineer role owns the test ladder and the escape ledger.

Phase 1a has started.
