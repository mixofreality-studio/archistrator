# Method-alignment review: archistrator three-phase strategy (draft 2026-12-19)

Reviewer: system-architect (read-only). Spec reviewed:
`archistrator/.claude/worktrees/bench-fixes/docs/superpowers/specs/2026-12-19-archistrator-three-phase-strategy-design.md`.
Prior input: `/private/tmp/claude-501/s/308212801203/scratchpad/libs-stress-report.md` (2026-12-16).

Authority: the skills under `archistrator/.claude/worktrees/bench-fixes/.claude/skills/`. Citations give
`<skill>/SKILL.md` + section (line numbers in that worktree). `platform-runtime-doctrine` is
`.claude/method-assets/platform-runtime-doctrine.md`.

---

## Aligned

1. **Libraries stay out of the call chain.**
   - Spec §2.1 says platform code is "not a box inside" the layered system and never takes part in a call chain.
   - This matches how the platform already treats substrate. `platform-runtime-doctrine.md` §8 says the durable runtime "is how a service runs, not a component in the design".
   - It also keeps the layer model closed: six layers, every component in exactly one (`the-method-layers/SKILL.md` §"The six layers", l.18-29).
   - It avoids the anti-pattern of a "Logging because we always have one" reflex component (system-architect persona §6).

2. **The work is planned when someone builds it.**
   - A per-library coding activity follows the "who builds it" rule: `the-method-activity-list/SKILL.md` §"Doctrine corrections (a)", l.282-284.
   - Löwy's Table 11-1 #6-8 gives *built* Utilities their own coding activities, and gives *provided* ones none.
   - archistrator hand-builds its platform, so that work must appear in the plan. Today it is hidden inside `C-design-health-engine` and `C-review-engine` (report §1(d)).

3. **Release is a phase, never an activity.**
   - Spec §4.4 makes release a gated phase of `L-`. This matches "integration is a phase, not an activity" (`the-method-activity-list/SKILL.md` §Step 2, l.103-110).
   - Publishing is a human gate under every preset. That matches the non-overridable risk floor (`platform-runtime-doctrine.md` §14).

4. **Running a stress test is not construction.**
   - Spec §5.1 makes a stress run "a budget-gated venue job, never a construction phase".
   - That matches the rule that nobody is dispatched just to run tests: the job runs them and the workflow records the run (`the-method-testing/SKILL.md` §3, l.96-101; §4, l.105-112).

5. **Fewer agent-written parts, and fix the form rather than add a claim.**
   - This is the enforcement ladder applied: codegen beats lint, and lint beats judgment (`the-method-code-health/SKILL.md` §1, l.20-33).
   - It matches the test-plan doctrine. A fill has "no hooks and no escape hatches" (`the-method-testing/SKILL.md` §"Deterministic component scenarios", l.161-163).
   - It matches the plan blocker route: when the design blocks a plan, the design is reopened, not argued with (§4 "Writing a test plan" step 7, l.293-334).
   - It matches the closed vocabulary with no exclusions (`the-method-activity-list/SKILL.md` l.261).

6. **Gates are judged at their released version.**
   - This keeps the drift-gate guarantee true: committed output must equal what the generator produces (`the-method-code-health/SKILL.md` §1 corollary, l.35-39).
   - It makes "never weaken a gate" a mechanical check, tier (b), instead of a convention.
   - The review requirement matches the fixed risk floor: high-risk changes always reach a human (`platform-runtime-doctrine.md` §14).

7. **Green main comes first (1a).**
   - "Ignoring a red daily build + smoke" is a named anti-pattern. A defect-free codebase "accelerates the schedule like nothing else" (`the-method-testing/SKILL.md` §Anti-patterns, l.507-508).
   - Build automation is indirect cost, not an activity (§6, l.413-416), so putting Phase 1 outside the activity network is correct.

8. **The test ladder puts the weight on interactions, not units.**
   - Rungs 1-2 exercise the real workflow and gates. That follows "the only way to verify change is full regression testing … and finally its units" (`the-method-testing/SKILL.md` §1, l.21-28).
   - Rung 0 unit tests on platform modules are allowed today, because "the platform's own modules keep their tests" (§7 R6, l.494-495). See Misaligned 5 for what changes once archistrator builds those modules.

9. **The failure-intake ledger is QA work.**
   - It is Löwy's "track root causes" (ch. 9), which is the QA engineer's process work (`the-method-testing/SKILL.md` §3, l.94).

10. **Hard caps and paid runs only with the founder's go-ahead.**
    - This is consistent with Directive 7, which says management decides on quantified options (`the-method-doctrine/SKILL.md` §"The 9 Directives" #7). It is weak as a project design, though; see Missing 1.

---

## Misaligned

### M1. The stress test is called an "activity", and the spec says it is "declared like other test activities"

- **Where:** spec §2.3 says stress tests "are declared like other test activities". Spec §5.1 says "`N-STRESS-<id>` activities are declared in the Deployment & Operations Model". The report §4 proposes a *derived* `N-STRESS-<id>` per declaration, "amending" the additive rule.
- **Doctrine:**
  - `the-method-activity-list/SKILL.md` §Step 2b (l.124-138) and §"What derives" (l.270) say "**No `N-*`.** No noncoding activity derives". They also say no testing activity is ever derived or authored (l.71). There are no "other test activities" for a stress test to be declared like.
  - Performance testing enters **only** as a justified *additive* (l.138, l.166, l.308; `the-method-testing/SKILL.md` §4 "Not activities", l.138-140; anti-patterns l.503-505).
  - A derived N-STRESS would bring back a derived testing node, the same shape as the retired N-STP and N-IT.
- **Fix: split it into three, each in its Method home.**
  1. **Declaration.** Put a `stressTests[]` entry in the D&O Model (slot 6). As every per-project field must, each entry carries an `objectiveLinks` entry (`the-method-operational-concepts/SKILL.md` §Step 1, l.54, and Step 5 `DH-OBJ-RESOLVE`). It also carries a typed threshold or baseline. That is the *justification*, now typed rather than prose.
  2. **Rig construction.**
     - If the rig is the shared harness, it is a hand-built library, so it gets the library's own coding activity (M3).
     - Otherwise it is an **authored additive** (`N-STRESS-<id>`, test-engineer) whose `justification` cites the declaration id. It attaches by a `gates`/`gatedBy` selector (`the-method-activity-list/SKILL.md` l.38-62).
     - Add one new methodcheck rule, tier (b): each declaration has exactly one rig additive or library, and no rig exists without a declaration. This gives the "the declaration is the justification" guarantee without breaking "no N-* derives".
  3. **Execution.** Make it a venue job whose run is recorded **by the workflow, never by an agent**, the same as `.testingState.checkRuns[]` (`the-method-testing/SKILL.md` §4, l.109-110). Spec §5.1 should say so explicitly.
- **Also fix the wording.** Replace "declared like other test activities" with "declared in the D&O Model; its rig is a library or a justified additive; its runs are venue jobs".

### M2. The stress workload is not tied to derived scenarios

- **Where:** spec §5.1 defines a `load` rate profile and an `evaluation` corpus, but nothing about where the workload comes from.
- **Doctrine:**
  - "**Inventing scenarios** — the set is derived from the use cases; a missing case is a missing use-case path, fixed in system design" (`the-method-testing/SKILL.md` §Anti-patterns, l.514-515).
  - Every test is derived from the committed activity diagrams (§"Deterministic component scenarios", l.149-156).
- **Fix:**
  - A `load` workload must be a weighted mix of **derived scenario ids**, reusing the generated scenario tests as load units. Its thresholds come from `planningAssumptions.declaredUsage` (report §4).
  - An `evaluation` corpus is the exception, and it is honest: it is a corpus of *inputs to* archistrator's own core use case (product ideas), each scored by an acceptance suite.
  - Record which use case each corpus exercises, so a STRESS-* rule can check it.

### M3. Libraries are not traced to a volatility or to the component they realize

- **Where:**
  - Spec §4.4 gives a library only "an id, a kind, its consumers and a publish policy".
  - Spec §2.1 says "Modelling libraries as Utilities … was considered and rejected". The report rejected Utilities *only "for anything but runtime utilities"* (report §3, Model A).
  - Spec §2.1 also says platform code "is not a component of the system it builds", flatly.
- **Doctrine:**
  - Directive 2: each component encapsulates one area of volatility (`the-method-doctrine/SKILL.md` #2). The system architect persona says "CANNOT … Add components that don't encapsulate a volatility".
  - A code unit beside the layers with no volatility trace is the `util`/`shared` escape that arch rule 0 forbids (report §3, Model C con).
  - Runtime infrastructure that components *call* is exactly Löwy's Utility bar: cappuccino test, "all components can call Utilities" (`the-method-layers/SKILL.md` §"The six layers" l.29, §"Interaction rules" l.53).
  - For archistrator itself, methodcheck *is* the Design Conformance volatility made executable. It is the implementation of an Engine, not substrate (report §3).
- **Fix: make a Library a *packaging* concept, like the D&O Model's `containers`, not a design element.**
  - A container packages components for deployment (`the-method-operational-concepts/SKILL.md` §Draft-job, l.130). In the same way, a library packages code for build and release.
  - Required fields:
    - `realizes: [componentId]`, which keeps the volatility owner as the component; or
    - `kind ∈ {buildTool, testHost, assets}`, with a declared substrate role (no call-chain presence, as in `platform-runtime-doctrine.md` §8).
  - Required rules:
    - A `runtime` library must `realize` a Utility (or an Engine or ResourceAccess) that exists in the System. Runtime code that components call is never "beside" the layers.
    - Add the report's LIB-* rules: volatility trace, at least one consumer, dependencies form a DAG, and no imports from app code.
  - Reword §2.1. Platform code is substrate **for customer apps**. **In archistrator's own project**, each platform library realizes one of archistrator's own components.

### M4. A library that realizes a component would be charged twice

- **Where:** spec §4.4 gives "each library a derived `L-<id>` activity". Under M3, a library that `realizes` designHealthEngine would get `L-methodcheck`, while the Engine keeps `C-design-health-engine`.
- **Doctrine:**
  - There is exactly **one** coding activity per hand-built component (`the-method-activity-list/SKILL.md` §Step 1, l.77).
  - The skill rejects a second node that "would charge the same work twice" (§Step 2, l.108).
- **Fix:**
  - When a library `realizes` a component, the component's single `C-` activity covers it. The library's module is an extra owned location, and `release` becomes a phase of that `C-` lifecycle when its module is published.
  - Derive `L-<id>` **only** for libraries that realize no component (build tools, test hosts, assets). Those are hand-built work with no other home, the Table 11-1 #5-8 analogue.
  - Add `L-` explicitly to the closed baseline in `the-method-activity-list/SKILL.md` §"What derives". The prefix list there is "load-bearing" (l.81).
  - Size each `L-` activity under App C §4.4: 5-day quanta, ≤35 days (l.187-199).

### M5. §9.2 recommendation: a test engineer writes the library tests

- **Doctrine:**
  - Tests "have **no** human (or agent) author: they are **generated**". What is authored is a *fill*, blind to the implementation (`the-method-testing/SKILL.md` §7 R5, l.461-473).
  - Hand-written tests are removed before merge (R1, l.428-435).
  - The constitution "applies to archistrator itself" (l.425-426). The only carve-out is "the platform's own modules keep their tests" (R6, l.494-495). Once archistrator builds those modules through `L-` or `C-` activities, they *are* archistrator-built code, so the carve-out no longer cleanly applies.
  - The recommendation also loses the load-bearing tier: interaction regression through consumers (§1, l.24-28). The report's ruling 8 included "plus consumers' generated scenarios"; the spec dropped that.
- **Fix: Method-aligned answer.**
  1. **Libraries that realize a component** are verified by that component's derived scenarios and by every consumer's derived scenarios. No new test kind is needed. This is R2: "the load-bearing tier is the only routine tier".
  2. **Libraries that realize no component** (generators, arch, methodcheck, testgen) get a **typed fixture plan**, not test code.
     - The test-engineer authors fixture *data*: an input project state or fill, and the expected verdict, finding codes or generated output digest.
     - This is done blind to the library source, on the library's `test_plan` phase.
     - A generator turns the fixtures into tests. This keeps R5 (authored data, generated code) and author separation. The adversarial rung-1 suite becomes fixtures of exactly this kind.
     - `TP-DISCRIMINATE` has a direct analogue: each rule or generator branch must be killed by some fixture.
  3. **Make the scope of the R6 carve-out a ruling.** Either the carve-out is restricted to code not built through an activity, or it is retired once a library is declared. Do not leave a third, hand-written test tier.
  4. **Roles.** The construction agent of a library never authors its fixtures (R5). The QA engineer owns the fixture coverage gate (`the-method-testing/SKILL.md` §3).

### M6. §9.1 recommendation: the library contract is a declared surface checked by apidiff

- **Doctrine:**
  - A *service contract* is a facet. It has 3-5 operations, ≤12, and 20 or more is rejected without waiver. A service has 1-2 contracts and no property-like operations.
  - It is designed before construction by the architect or a senior developer: App C §6.5-6.6, non-waivable (`the-method-service-contract/SKILL.md` §Step 3, l.89-101; §Step 7, l.162-178).
  - A Go module's exported API (framework-go, for example) is not a facet. Judged by App B it fails outright. Calling it a "contract" either corrupts App B or exempts it silently.
- **Fix: two surfaces, named differently.**
  - **(a) The service contract.** A library that realizes a component gets no contract of its own. The realized component's `.serviceContracts` entry is the contract, schema-first and generated, with App B applying in full.
  - **(b) The module surface.** It applies only to non-component libraries, and it is explicitly *not* a service contract.
    - The surface is **derived** from the released tag (an apidiff baseline). It is generated, not recorded by hand into project.json (`the-method-code-health/SKILL.md` §1, tier (a)).
    - Only the *delta* is designed and approved in the library's detailed-design phase, by a senior developer or the architect, before construction (code-health §5, l.98-101).
    - The apidiff/semver gate compares the code against "released baseline + approved delta", tier (b).
  - This keeps "the design is the authority" and the agent writes less.

### M7. Phase 2 says an activity lands, but no project design runs first

- **Where:** spec §4.4 adds `systemDesign.libraries[]` and `L-` to archistrator's own project. Spec §4.5's exit requires "one verified self-fix … through an `L-` or component activity".
- **Doctrine:**
  - The project-design standard check is "the final gate before construction begins" (`the-method-project-design-standard-check/SKILL.md` l.3, l.8).
  - Directive 6 (design the project) and Directive 7 (≥3 options) apply (`the-method-doctrine/SKILL.md`).
  - Adding scope to a committed plan is a scope change: re-run project design and present options, "never silently absorb scope" (`the-method-scope-change` skill description).
- **Fix:** in Phase 2, before §4.4's self-fix, order the steps as:
  1. amend archistrator's own system design: volatilities, System libraries, and the D&O Model;
  2. re-derive the plan (`make derived-plan-check`);
  3. run the scope-change and SDP options;
  4. pass the standard check;
  5. only then dispatch the `L-` or `C-` activity.

### M8. The self-protection rule conflicts with the generator drift gates

- **Where:** spec §2.4 lists testgen and scenariohost as gate-defining, judged only at their released version.
- **Doctrine:**
  - Every generator has a drift gate: regenerate, then `git diff --exit-code` (`the-method-code-health/SKILL.md` §1, l.35-39).
  - `make gen-tests-check` compares generated tests against the committed fills (`the-method-testing/SKILL.md` §7 R6(b)).
  - If testgen judges only at its released version, a testgen change cannot regenerate its own output on the same branch. Either the drift gate fails, or someone hand-edits generated code, which code-health §1 forbids.
- **Fix:** name two roles.
  - **Judges** (arch, methodcheck, the testplan checker, the risk-floor policy and guard hooks) always run at the released version.
  - **Generators** (testgen, modelgen and the rest) run at the branch version for self-consistency drift. The tests they produce are then judged by released judges, plus the null-subject `TP-DISCRIMINATE` run at the released version.
  - A generator change therefore lands in one commit, but cannot relax a verdict.
  - State the "released judge" set in data, as a declared library attribute, not as a list in the arch test (`the-method-code-health/SKILL.md` §8: facts belong in data).

---

## Missing

1. **Project-design options for the strategy's own construction work** (Directives 6, 7 and 9; `the-method-doctrine/SKILL.md`).
   - Phases 2-3 change archistrator's product: libraries, stress tests and a release job.
   - That work needs a derived activity list, a network, at least 3 options and weekly earned value (`the-method-project-tracking`), as well as the loop's process metrics.
   - Phase 1 is legitimately indirect cost (infrastructure), so it is exempt.
2. **System-design amendment through `/add-use-case`.**
   - "Release a library" and "Run a stress test" are new archistrator use cases.
   - Each needs the core-or-permutation decision and a realized dynamic view through exactly one Manager (system-architect persona §5, §9; `the-method-layers/SKILL.md` §"Interaction rules").
   - Commit the report's conclusion explicitly: no new component. The derivation goes in EstimationEngine, the LIB/STRESS rules in DesignHealthEngine, the release job in AgenticJobAccess, and tags in SourceControl.
   - Spec §9 also needs a ruling on the generator → reviewEngine misattribution the report flagged (ruling 9).
3. **Objective trace for stress tests.**
   - `load` thresholds trace to Objective 10 (report §4), which spec §0.4 **parks**.
   - Either defer the `load` variant along with Objective 10, or link `stressTests` to Objective 2 or 7 in `objectiveLinks`. An unresolved link is `DH-OBJ-RESOLVE` (`the-method-operational-concepts/SKILL.md` §Step 5).
4. **Generic stress harness with no archistrator specifics in its code** (`the-method-code-health/SKILL.md` §8).
   - When the bench becomes a test-host library, its archistrator-specific parts must be *declaration data* of archistrator's own stress test, never branches in the generic library.
   - Those parts are the `delivery*` operator, the gate policies, the Claude-trace INVALID clauses and the 3-binary stamp (report §2 table).
5. **Named QA role and gate ownership.**
   - The ladder, the escape ledger and the adversarial suite are quality gates and a defect taxonomy. Their home is `.testingState.qualityGates`, owned by the `qa-engineer` as an indirect-cost role (`the-method-testing/SKILL.md` §3-4). The spec names no role.
6. **Author separation for self-fixes.**
   - §6 "Self-fixes" should state R5: the agent that fixes a library or component never authors the fixtures or fills that judge it.
   - The failure-intake regression (§4.2) is a platform-suite test or a new use-case path. It is never a hand-written test inside archistrator-built component code (`the-method-testing/SKILL.md` §7 R1, and the anti-pattern at l.514).
7. **Hand-off model for library surfaces.**
   - Module-surface deltas and realized contracts are designed by a senior developer or the architect, never a junior: App C §6.5-6.6 is non-waivable (`the-method-service-contract/SKILL.md` §Step 7). See also `the-method-handoff`.

---

## Verdict

**Approve the direction, with eight fixes before the spec is final.**

What already follows the Method:
- the backbone: libraries outside the call chain, release as a phase, runs as venue jobs;
- the form-not-claim stance;
- the green-main-first ordering and the test ladder;
- gate self-protection.

What contradicts it:
- **M1:** "N-STRESS activity" and "declared like other test activities" break "no N-* derives".
- **M5:** test-engineer-written library tests break R1 and R5.
- **M3, M4:** libraries with no volatility trace, and double-charged `L-` plus `C-` activities, break Directive 2 and the one-activity-per-component rule.
- **M6:** "library contract" conflates a Go module API with an App B service contract.
- **M7:** Phase 2 lands an activity with no SDP.

Top fixes, in priority order:
1. Stress test = D&O declaration + library or justified additive rig + workflow-recorded venue job.
2. Library = packaging unit, either with `realizes` or as substrate. Derive `L-` only for non-component libraries.
3. Library tests = consumers' derived scenarios, plus typed fixture plans that a generator turns into tests.
4. Split the service contract from the derived module surface (apidiff on the approved delta).
5. Split judges from generators in the released-version rule.
6. Run scope change and SDP for archistrator's own plan before the first `L-` activity.
