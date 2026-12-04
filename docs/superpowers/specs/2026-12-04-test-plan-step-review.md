# Test-plan step (stp) review: why first-try plans fail, and one coherent rule set

Date: 2026-12-04. Author: system-architect (review and design write-up; no code, rule or prompt was changed).
Scope: the `stp` task of the service and frontend construction lifecycles, the rules that judge its
record (`.phaseArtifacts.testPlan[<contractKey>]`), the design rules those rules depend on, the prompt
the test-engineer agent works from, and the evidence of RUN-033..RUN-044.

Platform at `b3111a61` (fpcwt/archistrator-platform), app at `f62bf0a8` (this worktree).

Legend. **[M]** marks a measured fact (from code, traces, ledger or journals, with its source).
**[J]** marks my judgement.

---

## 0. Conclusions first

1. **The halts are not agent error. [M]** RUN-039..044 halted 4 times at a test plan (RUN-039, 042, 043,
   044) and 2 times at integration on a plan every rule had admitted (RUN-040, 041). In all 4 stp halts
   the agent stopped on purpose, said the plan was impossible, and was right: under the rules and
   derivation of that day, no plan that was both legal and truthful existed. In both integration halts,
   the rules admitted a plan that the generator or the harness could not run.

2. **The friction is mostly agent error that the schema invites. [M]** Across 89 stp episodes
   (RUN-033..044), only 16 first writes were accepted (18%). 53 of 89 first writes (60%) were refused
   by the decoder before any rule ran. 52 of those 60 decode refusals were the same defect:
   `TestExpect.result` is a JSON-encoded *string*, and the agent sends the JSON value. Another 52 of the
   121 rule refusals were partial plans that the agent recorded to probe the gate, because there is no
   dry-run check.

3. **The three root causes. [J, backed by M]**
   - **RC1. The rules predict runtime truths, one hand-written predicate at a time.** The predicates
     cover null-subject discrimination, probe executability and what the generator does. Each
     design-time "twin" re-implements its plan-time rule with a different predicate. That drift caused
     6 issues (ISS-035-1, 036-1, 037-1, 037-2, 039-1, 044-2). Remedy messages offered moves that a
     sibling rule forbids, 4 times (ISS-032-4, 033-2, 039-2, 043-1). The rules and the generator
     disagreed once (ISS-041-1).
   - **RC2. The agent builds structure the platform already knows.** The bindings, the step count, the
     operations, the parameter names, the principal keys, the nodes that need probes and the legal
     probe operations are all derivable from the scenario derivation and the contract. Yet the agent
     writes them free-form, in an unfriendly wire shape: a string-encoded `result`, stringly-typed ref
     paths, and no dry run. It does so through Python scripts it writes in Bash (222 Python
     invocations in 89 episodes).
   - **RC3. No gate proves, before the stp, that a plan can exist.** The design gates check some
     consequences of plannability, through twins. None checks the existence of a plan as such. And the
     stp has no upstream route when the design is at fault. Its lifecycle task has no `sendsBackTo`,
     TP findings have no owner slot, and `reportUpstreamDefect` is a design-rail tool only. So a design
     defect found at the stp ends the run as `noProgress`.

4. **The proposal: obligations, not rules.** One derivation turns (scenario, contract, system) into
   typed **obligations**. The obligations are bind, step, observe, precondition, run-as and
   discriminate. Each has a **closed set of discharge choices**, computed by one shared predicate per
   concept. The design gates check that every obligation has at least one choice (∃). The plan record
   becomes a **holes record**: the agent fills values and picks choices, and the structure is
   generated. The plan-time check confirms that each chosen discharge holds (∀). About 31 TP-* ids
   collapse into 6 obligation families plus value validation. Every finding carries typed **remedies**
   with an **owner**. A conformance suite proves that the rules are jointly satisfiable: it runs a
   *witness* per fixture and checks *remedy closure*.

5. **First step:** (a) make `expect`/`before` a sum type that carries raw JSON, and add a no-write
   `checkTestPlan` verb; (b) build the read-only obligation engine and its witness harness, run over
   the 12 archived `project.json` files. (a) takes days and removes most wasted writes. (b) measures how
   many projected scenarios are unsatisfiable at HEAD before anything is refactored.

6. **Success criterion for the next bench run after step 1:** zero decode refusals and zero
   partial-plan probes. Every stp records its plan within 2 `recordPhaseArtifact` calls, or stops with
   a finding whose owner is not the plan. After step 4: every stp passes on task attempt 1, first-write
   acceptance is at least 80%, and no stp halts.

---

## 1. Inventory: every rule that judges a test plan or the design it binds to

**Conclusion.** About 45 rule ids judge a plan or the design it binds to: 31 `TP-*`, 1 `CLIENT-*`,
2 runtime ids, 4 `ATP-*`, 2 `SCN-*`, the `SYS-*` observability twins and the `UID-*` design rules that
browser steps resolve against. Every binding rule runs on the same prerequisite set and fires at the
same write gate. Five concepts are each checked by 2 to 6 rules: coverage, observation, vacuity,
preconditions and identity. The prompt cites about 19 of the ids and teaches none of the wire shapes
that refuse most writes.

How the rules are enforced [M]:

- **Record-time write gate.** `recordPhaseArtifact`, `recordServiceContract` and `putDraftModel` run
  `methodcheck.ValidateProjectJSON` over the **whole** document and refuse on any Error
  (`server/cmd/aiarch-state-mcp/constructverbs.go:71-77, 116-122`). So a design twin that turns red on
  another component's contract also blocks a plan write. [J] This is latent cross-coupling.
- **`rule:tp:<contract>`** is the stp task's check: prefix `TP-` scoped to the contract, and it requires
  that a plan is recorded (`server/internal/engine/review/reviewengine.go:1561-1595`).
- **Tier 1** emits the generators that read the plan on every record. **Tier 2** runs the full build
  chain at merge (`cmd/aiarch-state-mcp/admission.go:6-31`; `reviewengine.go commitsAdmittedArtifact`).
- **Run time** (integration): `gen-tests-check`; the generated scenario tests, including the
  probe-before/after *vacuous* differential (`framework-go-app-generator/testgen/emit_go.go:948`) and
  the probe deadlines; and `testgen -discriminate`, which reports `TP-DISCRIMINATE` survivors and
  `TP-BROKEN` (`cmd/testgen/discriminate.go:19-24, 374-425`).

Prerequisites [M]. Every binding rule and every design twin is registered under `onContracts`
(coreUseCases + system + at least one contract). `TP-KEY` alone is under `onTestPlan`. `SCN-UNADDRESSED`,
`SCN-ACTOR-PATH-CLIENT` and `TP-CLIENT-CONTRACTED` sit in the `RequiresContractsSettled` full-severity
tier: they report a Warning until every contract is in. The `SYS-*` twins are under `onArchitecture`
(`framework-go/methodcheck/prerequisites.go`, `ruleFullSeverity` and the "service contracts" and
"test plans" blocks of `rulePrerequisites`).

"Taught" column: **S** = `commands/service-test-plan.md` cites the id; **F** = `frontend-test-plan.md`;
**A** = `agents/test-engineer.md`; **K** = `skills/the-method-testing`; **D** = `service-detailed-design.md`
and the service-contract skill; **Ar** = `system-draft`/`system-critique`. The source is
`method-assets/testplan_prompts_test.go:139-210`, which pins these citations. "—" means the id is
taught nowhere.

### 1a. Plan rules (judge `.phaseArtifacts.testPlan[c]`)

| Id | Sev | What it demands (one line) | Where enforced | Taught | Source |
|---|---|---|---|---|---|
| TP-KEY | E | The plan key is exactly a `serviceContracts` key | write gate, rule:tp | (S step 4, untagged) | rules_testplan.go:93-107 |
| TP-BOUND | E | Every projected scenario is bound exactly once; no unknown ids | write gate, rule:tp | — (implicit "every scenario") | rules_testplan.go:111-151 |
| TP-STEP | E | One step per projected stimulus, `seq` equal to the stimulus seq | write gate | S, F | rules_testplan.go:167-169, 235-237 |
| TP-STEP-OP | E | The step op exists on the contract and equals the call chain's op | write gate | — | rules_testplan.go:239-245 |
| TP-ARG-NAME | E | Every input names a parameter; every non-pointer parameter is supplied | write gate | — | rules_testplan.go:939-963 |
| TP-ARG-TYPE | E | Coarse kind of a literal agrees with the parameter (best effort) | write gate | — | rules_testplan.go:969-998 |
| TP-ARG-REF | E | A ref/arrangeRef names an earlier result and a path that exists in its schema | write gate | S, A | rules_testplan_v2.go:164-276 |
| TP-EXPECT | E | An error expectation requires `error:true`; result kind agrees (coarse) | write gate | (S, untagged) | rules_testplan.go:1005-1024 |
| TP-EXPECT-REQUIRED | E | A step (or its probes) asserts something non-empty | write gate | S, A | rules_testplan_v2.go:137-155 |
| TP-EXPECT-ZERO | **W** | An expectation equal to the op's zero result is likely vacuous | write gate (warning) | S, A, K | rules_testplan_probes.go:194-217 |
| TP-PROBE | E | A probe calls a designed **readOnly** op, `for` a node on the path, args typed | write gate | S | rules_testplan.go:268-295 |
| TP-PROBE-SELF | E | A probe may not re-call the step's own op with the same inputs | write gate | S, A, K | rules_testplan_probes.go:87-97 |
| TP-PROBE-POLLING | E | A probe may not call Subscribe/Await/Wait* (decided by **name**) | write gate | S, A, K | rules_testplan_probes.go:156-180 |
| TP-STATE | E | Every expected state/output of a mutating stimulus has a probe `for` its node | write gate | S, K | rules_testplan.go:306-322 |
| TP-FALSIFIABLE | E | A success step on a readOnly op carries no probe | write gate | S, A | rules_testplan_probes.go:74-80 |
| TP-ACTOR-OBSERVED | E | What the actor sees after a Client stimulus is observed (UI observation or probe) | write gate | S, F | rules_testplan_v2.go:601-649 |
| TP-HOOK | E | No hook fields (decode); an arrange may not perform a mutating stimulus, nor a read-only one with a step's inputs | decode + write gate | S, A, K | rules_testplan_v2.go:553-587; bindings.go |
| TP-ARRANGE | E | Arrange is one of 4 kinds; contractCall `as` iff Manager/Client; failNext not into an Engine; seed is a typed fixture on a Resource | write gate | S, A | rules_testplan_v2.go:416-535 |
| TP-PRINCIPAL | E | Every originating actor of a live scenario has a principal (Manager/Client plans) | write gate | S, F | rules_testplan_v2.go:703-718 |
| TP-PRINCIPAL-RESOLVES | E | Principal keys are originating actors (or an `as`); in an Engine/RA plan, every authorizing call resolves | write gate | S | rules_testplan_v2.go:751-829 |
| TP-PRINCIPAL-DELEGATION | E | An agent actor's principal sets `onBehalfOf`; intents need it | write gate | S, A, K | rules_testplan_v2.go:721-731 |
| TP-NULL-SATISFIED | E | No stimulus op is indistinguishable from a null subject (c1 repeat, c2 inert minted id, c3 read-only all-zero) | write gate | S, A, K | rules_testplan_probes.go:334-418 |
| TP-SKIP | E | A skip has reason + until; until is a dated day or an upstream, not-yet-integrated activity that can integrate first | write gate | S, A | rules_testplan.go:788-807; rules_testplan_skip.go |
| TP-UI-TARGET | E | A browser step's targets resolve in the UI design and fit the action's role | write gate | F | rules_uidesign.go:25-29 |
| TP-UI-ACTION | E | A browser step carries at least 1 action input | write gate | F | rules_testplan.go:1240-1245 |
| TP-DISCRIMINATE | (exit 1) | Every Go scenario fails when its stimulus op is nulled | integration run time | S, K | cmd/testgen/discriminate.go:19, 425 |
| TP-BROKEN | (exit 1) | A scenario that fails against the real subject is reported, not nulled | integration run time | — | cmd/testgen/discriminate.go:24, 381 |
| (vacuous) | test fail | A step whose every probe already held before it fails | integration run time | S, A ("vacuous") | testgen/emit_go.go:948 |
| ATP-BOUND, ATP-REF, ATP-BROWSER, ATP-PROBE-AS | E | Acceptance plan coverage, planRef, browser actor, probe `as` | write gate | acceptance-test-plan | rules_acceptance.go:20-30 |

### 1b. Design rules a plan depends on (fire on the contract or the architecture)

| Id | Sev | What it demands | Where enforced | Twin of | Taught | Source |
|---|---|---|---|---|---|---|
| TP-OP-REACHED | E | Every contract op is called by some dynamic view | contract write | — | D | rules_testplan.go:351-372 |
| TP-OP-OBSERVABLE | E | A non-readOnly op owing outputs has a probeable reader (own contract, other RA on the same Resource, or downstream) | contract write | TP-STATE | D | rules_testplan.go:401-457 |
| TP-OP-DISTINGUISHABLE | E | A read-only op whose answer alone decides a branch has a non-zero answer per branch | contract write | TP-NULL-SATISFIED c3 | D, S | rules_testplan_distinguishable.go:22-69 |
| TP-CLIENT-CONTRACTED | E→W until settled | Every Client has a contract | any write | — | core-use-cases-critique | rules_testplan.go:628-649 |
| TP-LABEL-OP | E | A label's op alternative resolves | architecture | — | — | rules_testplan.go:655-674 |
| TP-CLIENT-OPS | E | A browser contract's ops equal the ops its labels derive | UI design | — | — | rules_testplan.go:678-693 |
| CLIENT-MACHINE-MIRROR | E | A machine client's ops mirror its Manager | contract | — | — | rules_testplan.go:728-747 |
| SCN-UNADDRESSED, SCN-ACTOR-PATH-CLIENT | E→W until settled | A stimulus resolves to an op; an actor path reaches a contracted Client | any write | — | core-use-cases-critique | rules_uc_path.go:60-61 |
| SYS-RESOURCE-UNREAD | E | Every written Resource has a drawn read (read verb by name) | architecture | TP-OP-OBSERVABLE (RA) | Ar | rules_statevalidation.go:37, 197-225 |
| SYS-LEAF-UNOBSERVED | E | A Utility op a use case expects an effect from has a drawn non-blocking read | architecture | TP-OP-OBSERVABLE (Utility) | Ar | rules_statevalidation.go:40, 238-300 |
| UID-ROUTE, -ROLE, -NAME, -ID-UNIQUE, -WITHIN | E | UI design completeness the browser steps resolve against | UI design | — | frontend-detailed-design | rules_uidesign.go:14-24 |

### 1c. Implicit "rules" no id names [M]

- **Wire shape.** `TestExpect.Result` is a `string` that holds JSON (`framework-go/methodcheck/project.go:851-855`),
  and the server's `PhaseArtifactPayload` codec decodes it strictly. Sending a JSON object is refused
  before any rule runs. No prompt says so. The decoder's own hint,
  `expect:{result, errorExpected, errorCode}`, reads as if `result` were an object.
- **Ref path grammar.** Members are separated by dots, and a trailing `[]` means *the first element*
  (`testgen/emit_go.go:955-994`). There is no index, and no prompt teaches it.
- **Readability.** "Read-only" is classified by the op's *name prefix* and layer (`methodcheck/readonly.go`).
  A Utility's `Subscribe…` is read-only, but the name-based `pollingOperation` makes it
  non-probeable (`rules_testplan_probes.go:156-171`).

---

## 2. Interaction map

**Conclusion.** The 31 TP rules constrain 9 facets of one record. Five facets are constrained by 3 or
more rules each, and the observation and vacuity facets are each split between a plan-time rule and a
separately coded design-time twin. All 8 historical contradictions sit on those two shared facets.
Each was a remedy, or a twin predicate, that disagreed with a sibling. That is the expected result of
writing predicates one at a time with no joint-satisfiability check.

### 2a. Rules that constrain the same facet [M, from the code above]

| Facet | Plan-time rules | Design-time twins | Runtime truth |
|---|---|---|---|
| Coverage (which bindings and steps exist) | TP-BOUND, TP-STEP, TP-STEP-OP, TP-KEY, TP-SKIP | SCN-UNADDRESSED, TP-OP-REACHED | gen-tests-check |
| Inputs | TP-ARG-NAME, TP-ARG-TYPE, TP-ARG-REF | — | Tier 1 compile |
| Observation (what proves an effect) | TP-STATE, TP-PROBE, TP-PROBE-SELF, TP-PROBE-POLLING, TP-FALSIFIABLE, TP-ACTOR-OBSERVED, TP-EXPECT-REQUIRED | TP-OP-OBSERVABLE, SYS-LEAF-UNOBSERVED, SYS-RESOURCE-UNREAD | vacuous differential, probe deadline |
| Vacuity (does the test tell the op from nothing) | TP-NULL-SATISFIED (c1, c2, c3), TP-EXPECT-ZERO, TP-PROBE-SELF, TP-FALSIFIABLE | TP-OP-DISTINGUISHABLE | TP-DISCRIMINATE |
| Preconditions (setup) | TP-ARRANGE, TP-HOOK, TP-ARG-REF (arrangeRef) | — | scenariohost seeding, fault registry |
| Identity (who runs it) | TP-PRINCIPAL, TP-PRINCIPAL-RESOLVES, TP-PRINCIPAL-DELEGATION, TP-ARRANGE (`as`), ATP-PROBE-AS | — | testgen `stepPrincipal` |

### 2b. Known contradictions (each shipped, each fixed by a point patch) [M]

| # | Rules in conflict | What happened | Issue / fix |
|---|---|---|---|
| 1 | TP-ARRANGE vs the scenario host | `seedResource` had to name a Resource component, but the host seeds only the postgres, github and gitRepo substrates | ISS-032-4, `2eab3aff` (sealed `ResourceSeed`) |
| 2 | TP-ACTOR-OBSERVED vs the vacuity differential | The rule required a probe on a machine-client read step; the generated differential fails every probe on a read | ISS-033-2, `046ffa8e` (TP-FALSIFIABLE added; a read discharges its own outputs) |
| 3 | TP-OP-OBSERVABLE vs TP-STATE/TP-PROBE | The twin counted "a write that returns a result" as an observer and told the designer to "return a receipt"; TP-PROBE accepts only readOnly | ISS-036-1, `9d53ba51` |
| 4 | SYS-RESOURCE-UNREAD vs TP-OP-OBSERVABLE | The architecture counted any call with a result arrow as a read; the contract counted only read-verb names | ISS-037-1, `13daf8f5` |
| 5 | TP-NULL-SATISFIED c3 remedy vs TP-STEP | The c3 message said "add a step of X"; TP-STEP fixes the step count | ISS-039-2, `7100626a`, `e5df32aa` |
| 6 | TP-NULL-SATISFIED c3 remedy vs TP-FALSIFIABLE | The message offered "a probe of the read"; TP-FALSIFIABLE refuses a probe on a read | ISS-039-2 / ISS-043-1 analysis, `e5df32aa` |
| 7 | TP-NULL-SATISFIED c3 remedy vs TP-HOOK | The message offered "an own-component arrange call of the read"; TP-HOOK refused any arrange of a stimulus op | ISS-043-1, `bcf41010` |
| 8 | TP-OP-OBSERVABLE vs TP-PROBE-POLLING | The twin counted a readOnly long poll (`Subscribe`) as an observer, so the bus contract passed; TP-PROBE-POLLING then refused every probe | ISS-044-2, `2572aba4` |

One more conflict sat across the rule/generator boundary rather than between two rules: **TP-PRINCIPAL vs
testgen**. The rule keyed principals by actor, while `stepPrincipal` keyed them by `Input.From`, which
for a Manager is a component (ISS-041-1, `cc73b69d`). Every plan the rule accepted ran anonymously.

### 2c. Latent contradictions and holes still in HEAD [J, with code cites]

- **The "no prediction" escapes.** TP-OP-OBSERVABLE is silent when a downstream or sibling component is
  uncontracted (`rules_testplan.go:462-467`, `raReaders` `known` at 558-572). Contracts arrive one
  component at a time, so the twin is structurally blind for the first components built. Those are
  exactly the leaves (a bus, an RA) that RUN-036, 037 and 044 failed on. When the sibling contract
  lands later, the finding appears on a different author's write, because the gate is whole-document.
- **TP-OP-DISTINGUISHABLE is strictly narrower than c3.** It fires only if *every* stimulus of the
  scenario is the op **and** the result's value count is finite (`rules_testplan_distinguishable.go:40-55, 105-118`).
  `RecallItemsLeft → {active:int,total:int}` (RUN-043) has an infinite value count, so the twin can
  never fire there. That is correct for the contract but means the twin is not a twin.
- **Readability is decided by name in two places with different word lists.** `OperationReadOnly`
  (`readonly.go`) and `pollingOperation` (`rules_testplan_probes.go:156-171`) are separate lists. The
  contract's `readOnly` flag is a third source. `probeable` unifies the plan and contract sides only
  (`rules_testplan.go:337-345`). The architecture side still reads names from labels.
- **Reference paths are strings with an untaught grammar.** `schemaHasPath` accepts `todos[].id`,
  which selects element 0 at run time (`emit_go.go:957`). An agent that writes `todos.0.id`,
  `todos[0].id` or `todos.id` is refused with "does not resolve" and no grammar (RUN-039 `0fed0293`:
  3 forms tried; RUN-041 `0a5fa717`: 4 forms tried). An accepted `todos[].todoId` silently means "first".
- **Outputs are prose.** `scenario.Output.Label` is free text, such as "Team Agent receives the new
  active todo at the end of the list and the updated items-left count" (`framework-go/scenario/scenario.go:67-76`).
  TP-STATE demands a probe *for the node* but cannot check that the probe observes *that* output, so
  any readOnly probe on the node satisfies it (RUN-040 `52fa02ab`: one `Subscribe` probe per node, then
  accepted).
- **Remedies point at artifacts the stp may not edit.** TP-PROBE says "mark ViewList readOnly in its
  contract" (RUN-033 `0acd9758`, `2c2efba6`). The stp's edit scope is state-only, and contracts are
  frozen.

### 2d. Design-time twins and when they speak

| Plan rule | Twin | Twin runs at | Shares its predicate? |
|---|---|---|---|
| TP-STATE | TP-OP-OBSERVABLE | contract write | Yes since `2572aba4` (`probeable`); escapes on uncontracted peers |
| TP-STATE (Utility) | SYS-LEAF-UNOBSERVED | architecture | Partly: `probeableOp(OperationReadOnly(name))` over *drawn labels* |
| TP-STATE (RA) | SYS-RESOURCE-UNREAD | architecture | Partly: read verb by name over drawn labels |
| TP-NULL-SATISFIED c3 | TP-OP-DISTINGUISHABLE | contract write | No: a narrower, separate value-count model |
| TP-PRINCIPAL | — | — | Generator-side `stepPrincipal` (shared since `cc73b69d`) |
| TP-ARG-REF / TP-ARRANGE (precondition) | **none** | — | RUN-042 had no design-time signal |
| harness capability (failNext, seeds, navigate) | **none** | — | RUN-038, 040 and 041 surfaced only at run time |

### 2e. Rules checked only late [M]

- Vacuity is proven only by `TP-DISCRIMINATE`, at integration. `TP-NULL-SATISFIED` predicts it at the
  stp, and the design twin `TP-OP-DISTINGUISHABLE` predicts it at contract time.
- Executability of the generated test is checked only at run time: it must open the app
  (ISS-040-1), run as a principal (ISS-041-1), and run against isolated Postgres (ISS-041-2).
- When a plan is impossible, the integration task has a route (`sendsBackTo: stpReview`), but the stp
  itself has none (`method-assets/lifecycles.json`, service lifecycle: `stp.dependsOn [designReview]`,
  no `sendsBackTo`). TP findings get no owner slot: `AttributeRule` keys on the latest prerequisite,
  which for TP rules is `serviceContracts`, a non-slot record
  (`server/internal/resourceaccess/projectstate/projectstateaccess.go:13648-13661`). So the delivery
  Manager's upstream-defect stop never fires for an stp.

---

## 3. What the agent sees

**Conclusion.** The agent works from about 25k tokens of context. That includes a 1,730-word Step 2
that tags 19 rule ids in nine dense bullets, written three times over: in the command, the agent file
and the skill. The context omits everything that refuses most writes: the wire shape, the path
grammar, the probe-able observer set, the obligation list and whether a scenario is satisfiable. The
agent compensates by writing Python, recording partial plans to probe the gate, and copying other
components' plans.

### 3a. Inputs [M]

- **Model:** `claude-sonnet-5-5` (trace `init`; `agents/test-engineer.md` frontmatter `model: sonnet`).
- **First-turn context:** median 25,060 tokens, range 24,134 to 26,842, over 89 stp episodes.
- **Prompt text:** `commands/service-test-plan.md` 2,415 words, with Step 2 (lines 20-28) at 1,730
  words. Also `agents/test-engineer.md` (1,592 words) and `skills/the-method-testing` (3,297 words).
  The c3 remedy paragraph appears almost verbatim in all three. `frontend-test-plan.md` has 1,637
  words.
- **Tools available** (stp trace `init`): `getOperatorNotes`, `listComponentScenarios`,
  `getCommittedSlot`, `projectStateReadProject`, `recordPhaseArtifact`, `recordTestingState`,
  `run_checks` and `publishDraft`. There is **no dry-run validation and no upstream-defect verb**.
  `reportUpstreamDefect` is registered for `jobModeDraft` only (`cmd/aiarch-state-mcp/tools.go:317`).
- **Tool use across 89 episodes:** `listComponentScenarios` 89/89 (2 KB to 43 KB of JSON); Bash 89/89
  (222 Python runs, 144 file writes, 99 direct `project.json` reads); `getCommittedSlot` 25/89. The
  agents build the "declarative" record with generator scripts (for example RUN-033
  `mkdir -p $TMPDIR/gen && cat > $TMPDIR/gen/g.py …`). One episode wrote a SQL seed that guessed a
  table name (`DELETE FROM todo_store_todos …`). Another rewrote `result` into a string after a decode
  refusal (`fix(e): e['result']=json.dumps(e['result'])`).
- **Copying:** RUN-040 `854ab6e5` (restApi) says "I adapted the bindings from the committed
  `listManager` plan". This is a blind author binding by copy.

### 3b. Order of teaching [M]

Step 2 teaches, in order: TP-HOOK, inputs and refs (ARG-REF, arrangeRef), expect (EXPECT-REQUIRED),
probes (PROBE, STATE, FALSIFIABLE, vacuous, PROBE-SELF, PROBE-POLLING), arrange (ARRANGE, seed shapes,
arrangeRef again), principals (PRINCIPAL, RESOLVES, DELEGATION), actor-observed, and last, vacuity
(EXPECT-ZERO, NULL-SATISFIED c1, c2 and c3 outlets, OP-DISTINGUISHABLE) in one 400-word bullet. The rule
that halted most runs is taught last and densest. The arrangeRef instruction appears twice. Rule ids
appear as citations, not as a procedure.

### 3c. What it omits [M]

1. That `expect.result` and `before.result` are **JSON-encoded strings**. This caused 52 of 60 decode
   refusals.
2. The ref path grammar (`[]` means the first element; no index).
3. The **set of legal probe operations** for each node. The agent must work out "probeable" (readOnly
   and not a long poll, across every contract) by reading `project.json`.
4. Which nodes owe a probe. This is visible only as `expectedOutputs` and `expectedStates` with prose
   labels.
5. Whether a scenario is satisfiable at all. Agents learn it by being refused: RUN-043 `2a8d5dcb`
   says "I tested this against the write gate with partial plans".
6. The ResourceAccess storage schema that a postgres `seedResource` needs. A blind author cannot know
   it (RUN-042), which is a doctrine contradiction with R5.
7. A way to say "this is the design's defect". `recordTestingState` Defects do not count
   (RUN-044 `43f9089d`: "a Defect in testingState is not a test plan").

### 3d. How refusals guide or misguide [M]

| Message | Effect | Episode |
|---|---|---|
| Decode: `cannot unmarshal object into … TestExpect.steps.expect.result of type string`, followed by a shape hint that does not say "string" | Most agents fix it on write 2 by stringifying; it costs 1 write in 60% of episodes | 52 refusals in 89 episodes |
| TP-NULL-SATISFIED c3: "add a step of AuthorizeListAccess…" | Agent adds a step → TP-STEP | RUN-039 `1b379f80`, `32199a05` |
| TP-NULL-SATISFIED c3: "…or add an own-component arrange call…" | Agent arranges the read → TP-HOOK | RUN-043 `2a8d5dcb`, `c2ef6c36` |
| TP-PROBE: "mark ViewList readOnly in its contract" | The remedy is outside the stp's scope | RUN-033 `0acd9758`, `2c2efba6`, `8e911fbe`, `e4c6e8a8` |
| TP-ARG-REF: "path \"todos.0.id\" does not resolve" | No grammar given; 3 to 4 guesses follow | RUN-039 `0fed0293`, RUN-041 `0a5fa717` |
| TP-STATE: "expected output … (node told-added) has no probe" on a Publish | Points at a probe that cannot exist; the real defect was derivation misattribution | RUN-044 `7e1b75f8`, RUN-040 `52fa02ab` |
| TP-OP-OBSERVABLE (pre-`9d53ba51`): "return a receipt from Publish" | The designer complied; TP-STATE still refused | ISS-036-1 |
| A whole-document refusal lists every Error | The 908 TP-BOUND "has no binding" lines from partial plans drown the substantive finding | 52 partial-plan writes |

---

## 4. Failure analysis, RUN-039..RUN-044 (with RUN-033..038 for base rates)

**Conclusion.** The **halts** come from contradictions and from design or derivation gaps the stp cannot
cure. The **cost** comes from wire-shape agent errors and gate-probing. No run halted on agent error.

### 4a. Measurement method [M]

I parsed every `harvest/traces/*.jsonl` in the 12 run archives under
`archistrator-bench-scratch/archive/<runId>/`. An episode is an stp episode when its `init` lists
`service-test-plan` or `frontend-test-plan`. For each one I paired every `recordPhaseArtifact` call with
its result, classified it (accepted / decode / Tier 1 / Method rules) and counted the bracketed rule
ids in the refusal text. The scripts were ephemeral (`/tmp/tpreview/*.py`). This section is
reproducible from this description.

### 4b. Episode statistics [M]

| Window | stp episodes | plan recorded | first write accepted | refused writes | of which decode | stp cost |
|---|---|---|---|---|---|---|
| RUN-033..038 | 62 | 47 | 14 (23%) | 135 | 43 | $47.65 |
| RUN-039..044 | 27 | 19 | **2 (7%)** | 55 | 17 | $19.74 |
| All | 89 | 66 | 16 (18%) | 190 | 60 | $67.38 |

Writes until accepted (66 recorded episodes): 1 → 16 episodes, 2 → 23, 3 → 13, 4 → 2, 5 → 5, 6 → 3,
7 → 1, 8 → 1, 10 → 2. Mean 2.83.

First-write outcome, all episodes: decode 53, rules 15, Tier 1 1, accepted 16 (4 never recorded).
Decode causes: `expect.result` is a string, 52; `unknown field "before"` (RUN-033 codec skew), 5;
`before.result` is a string, 3.

Rule-refused writes (121): 52 carried TP-BOUND, meaning a partial plan recorded to test the gate (15 of
them were TP-BOUND only). Counting only the other rules, refused writes per rule were: TP-ARG-REF 28,
TP-STEP 25, TP-STATE 23, TP-NULL-SATISFIED 21, TP-HOOK 13, TP-ACTOR-OBSERVED 12, TP-PROBE 9,
TP-EXPECT-REQUIRED 3, UID-ROUTE 2, TP-SKIP 2, TP-STEP-OP 1, TP-EXPECT 1.

Per run, 039..044: RUN-039 4 episodes, 2 recorded, 16 of 18 writes refused. RUN-040 10/10, 18 of 28.
RUN-041 5/5, 9 of 14. RUN-042 2/0, 0 writes (the agent declined to record). RUN-043 2/0, 7 of 7.
RUN-044 4/2, 5 of 7.

### 4c. The halts, classified [M for the facts, J for the class]

| Run | Halted at | Episodes | What blocked | Class |
|---|---|---|---|---|
| RUN-039 | C-list-policy-engine **stp** | `1b379f80`, `32199a05` (0 recorded) | `AuthorizeListAccess → {permitted:false}` is the zero value. c3's remedies were "add a step" (TP-STEP) or arrange the read (TP-HOOK) | **Rule contradiction** plus a **design-gate gap** (no twin then; ISS-039-1/2) |
| RUN-040 | U-SPA-mcp-app / web-app **integration** | plans accepted (`5f58c719`, `042aa58b`) | 14 of 20 scenarios never open the app (emitter); 1,800 s check idle timeout; `/api/userinfo` never mounted | **Harness/tooling** plus a **rule–generator gap** (ISS-040-1/2/3) |
| RUN-041 | C-todo-list-manager **integration** | plan accepted | Principals keyed by actor (rule) but resolved by `From` (generator); Postgres not reset between scenarios | **Rule–generator contradiction** plus **harness** (ISS-041-1/2) |
| RUN-042 | C-list-access **stp** | `4522a267`, `d25ffab0` (no write) | 11 of 33 scenarios act first on a minted id; no arrangeRef; seed needs the private RA schema | **Expressiveness gap** in the binding language plus a **design-gate gap** (precondition obligations unchecked) (ISS-042-1) |
| RUN-043 | C-todo-list-access **stp** | `c2ef6c36`, `2a8d5dcb` (0 recorded) | Empty-list branch: `RecallItemsLeft` correctly answers zero; c3's arrange remedy was refused by TP-HOOK | **Rule contradiction** (ISS-043-1) |
| RUN-044 | C-message-bus **stp** | `7e1b75f8`, `43f9089d` (0 recorded) | 11 TP-STATE: the Manager's reply outputs were attributed to the Publish stimulus; the only read is a long poll, which the twin counted as an observer | **Derivation defect** plus a **design-gate gap** (twin predicate mismatch) (ISS-044-1/2) |

Tally over 6 halts: rule contradiction 2; design-gate or derivation gap 3 (039, 042, 044; 039 counted in
both); rule–generator or harness gap 2; **agent error 0**. In every one of the 8 unrecorded 039..044
episodes the agent's closing text names the exact contradiction later confirmed by triage. The agent
diagnosed better than the gate.

### 4d. First-try failures, ranked by measured frequency (039..044, 55 refused writes)

| Rank | Cause | Refused writes | Class | Would the prompt prevent it? |
|---|---|---|---|---|
| 1 | `expect.result` sent as JSON, not as a string | 17 (16 of 27 first writes) | Agent error the **schema** invites | Partly. A sum type with raw JSON removes it for good |
| 2 | Partial plans recorded to probe the gate (TP-BOUND) | 20 | **Tooling gap** (no dry run, whole-plan only) | No. Needs a `checkTestPlan` verb |
| 3 | Vacuity cluster: TP-NULL-SATISFIED, TP-STEP, TP-HOOK (6 writes each, overlapping) | about 12 | **Rule contradiction** (039, 043) plus agent error (arranging a mutating stimulus, 5 episodes) | The contradiction cannot be prevented; the agent error can |
| 4 | TP-STATE on outputs a leaf cannot produce | 6 | **Derivation defect / design gap** | No |
| 5 | TP-ARG-REF path guesses | 6 | Agent error the **untaught grammar** invites | Yes. Better still, a closed ref catalog |
| 6 | Tier 1 refusals | 4 | Tooling (generator emit on a plan) | — |
| 7 | TP-ACTOR-OBSERVED on machine clients | 2 (72 findings) | Agent error; the obligation is invisible until refused | Yes, if obligations were listed |

### 4e. The fix cadence is the symptom [M]

From 2026-11-20 to 2026-12-03, `framework-go/methodcheck` took 46 commits and
`service-test-plan.md` took 15 edits. TP-NULL-SATISFIED alone was changed in 9 commits (`53bd9346` …
`e5df32aa`). Each fix was a correct point fix, and each next run met a new corner, because the next
architecture exercised a different (component kind × obligation) cell.

---

## 5. Proposal: one coherent set

**Conclusion.** Stop writing rules about plans. Derive **obligations** from the design. Check that
every obligation **can** be discharged at design time (∃), and that every chosen discharge **does**
hold at plan time (∀). Each obligation family has one implementation. The agent fills **holes** in a
generated skeleton, so structure cannot be wrong. Every finding carries typed **remedies** with an
**owner**. A conformance suite proves that the set is jointly satisfiable and that remedies are
closed.

### 5a. The obligation engine (one derivation, two quantifiers)

```go
package obligation // framework-go/obligation (new); reads scenario + methodcheck.Project

// Obligation is one thing a component's plan must prove, derived from
// (scenario.ForComponentAs, contract, System). Sealed; every switch is exhaustive (gochecksumtype).
//
//sumtype:decl
type Obligation interface{ obligation() }

type Step struct { Scenario string; Seq int; Op string; ReadOnly bool }       // one per stimulus
type Observe struct {                                                          // an effect someone must see
    Scenario string; Seq int; Node string
    Kind     ObserveKind   // ExpectedState | ExpectedOutput | ActorOutcome
    Label    string        // the use case's prose, shown to the agent
}
type Precondition struct {                                                     // a stimulus addresses a minted id
    Scenario string; Seq int; Param string; Def string                         // and no earlier step mints it
}
type RunAs struct { Actor string; Agent bool }                                // keyed by scenario.Input.Actor
type Discriminate struct { Op string; Scope DiscScope }                        // see 5d and founder Q1

// Discharge is a legal way to meet an obligation. Each obligation's choice set is computed by
// ONE function shared by design time, plan time and testgen; no second predicate exists anywhere.
//
//sumtype:decl
type Discharge interface{ discharge() }

type SelfObserved struct{}                                  // Observe on a ReadOnly step: assert the step's result
type ProbeVia struct { Component, Op string }               // probeable(op) && !sameAsStep && harness supports it
type UIObservation struct { Element string }                // browser surface: an element of the UI design
type ArrangeMint struct { Component, Op, ResultPath string } // an op that mints Def, legal under the HOOK rule
type SeedFixture struct { Resource string; Kind SeedKind }  // only where the harness seeds that substrate
type Contrast struct { /* founder Q1 */ }

type Choices struct { Obligation Obligation; Options []Discharge; Owner Owner }

// Obligations is the whole derivation for one contract.
func Obligations(p Project, contractKey string) ([]Choices, error)
```

- **Design-time check (∃), replacing every twin.** `Unsatisfiable(p) []Finding` is every obligation
  whose `Options` is empty, reported at the *earliest slot that can fix it*:
  - an `Observe` with no option → architecture (draw a read) or contract (add a readOnly op);
  - a `Precondition` with no `ArrangeMint` and no supported seed → contract (add a minting op) or
    architecture;
  - a `Discriminate` with no non-zero answer and no contrast → contract (founder Q1);
  - a `RunAs` with no actor attribution → use cases or architecture.

  It runs at the architecture record, over *drawn* ops, and again at each contract record, over
  declared ops. It is **the same code** as the plan-time check, so the twins cannot drift.
  TP-OP-OBSERVABLE, TP-OP-DISTINGUISHABLE, SYS-LEAF-UNOBSERVED, and the observability half of
  SYS-RESOURCE-UNREAD become views of `Unsatisfiable`.
- **No "no prediction" escape.** An uncontracted peer contributes the ops its dynamic views *draw*,
  classified by the same readability function. Every op a contract may have is already drawn
  (TP-OP-REACHED), so the drawn set bounds the contracted set, and the prediction is sound from the
  first contract onward.
- **Plan-time check (∀).** For each obligation, the plan chose one option, and the option's values
  are valid (5c). There is nothing else to check.

### 5b. The plan is a holes record over a generated skeleton

A new verb, `getTestPlanSkeleton(contractKey)`, returns everything derivable. The record the agent
writes holds only the values and the choices.

```go
type PlanSkeleton struct {
    Contract   string
    Principals []PrincipalHole          // key fixed = actor id; Agent ⇒ OnBehalfOf is a required hole
    Bindings   []BindingSkeleton        // one per projected scenario, in id order (no TP-BOUND)
}
type BindingSkeleton struct {
    Scenario string; Title string; Guards []scenario.Guard
    Preconditions []HoleID              // each a ChoiceHole over ArrangeMint | SeedFixture
    Steps []StepSkeleton                // one per stimulus; Seq and Operation fixed (no TP-STEP, -STEP-OP)
}
type StepSkeleton struct {
    Seq int; Operation string; ReadOnly bool
    Inputs       []InputHole            // one per param (no TP-ARG-NAME); Schema attached
    Expect       ExpectHole             // Allowed: Returns(schema) and/or Fails(codes ⊆ op.ErrorCodes)
    Observations []ObservationHole      // one per Observe obligation; For fixed; Options closed
}
type InputHole struct { ID HoleID; Param string; Schema json.RawMessage; RefTargets []RefTarget }
type RefTarget struct { ID string; From string /* "step 2" | "arrange 0" */; Path []PathSeg; Def string }

// What the agent writes: values for holes, nothing else.
type TestPlanFill struct {
    Contract  string
    Principal map[string]PrincipalFill     // keys must equal the skeleton's
    Holes     map[HoleID]Fill
    Skips     map[string]Skip              // scenario → {Reason, Until ∈ upstream activity enum}
}

//sumtype:decl
type Fill interface{ fill() }
type Literal struct{ JSON json.RawMessage }       // validated against the hole's schema (full JSON Schema)
type Ref struct{ Target string }                  // a RefTarget.ID from the catalog; no free-text path
type Returns struct{ Value json.RawMessage }      // an Expect: a subset of the result, raw JSON
type Fails struct{ Code string }                  // an Expect: a code from the op's error model
type Choose struct{ Option int; Fills map[HoleID]Fill } // a discharge choice plus its own holes
```

Effects:

- TP-KEY, TP-BOUND, TP-STEP, TP-STEP-OP, TP-ARG-NAME and the TP-PRINCIPAL-RESOLVES key half become
  **unrepresentable**. A hole id that no longer exists after a use-case edit is the only coverage
  finding left, and it names the stale scenario.
- TP-ARG-REF becomes a closed catalog. The path is a typed `[]PathSeg` (`{member}` / `{index}`),
  rendered once for the generator. The "`[]` is first" convention ends.
- `Expect` is a sum type. The 52 decode refusals and their whole class disappear.
- TP-PROBE, TP-PROBE-SELF, TP-PROBE-POLLING and TP-FALSIFIABLE become **choice-set constructors**, not
  checks. A read-only step gets `SelfObserved` and no probe hole. Polling ops, the step's own call and
  non-readOnly ops are not in `Options`.
- TP-HOOK (arrange form) and TP-ARRANGE's layer rules become the constructor of `ArrangeMint` and
  `SeedFixture` options. `as` is a hole only where the callee authorizes its caller.
- **The generator reads the skeleton plus the fill.** testgen consumes the same `Obligations` output,
  so the generator and the rules cannot key anything differently (closes the ISS-041-1 class).
  The browser `open the entry screen` precondition (ISS-040-1) becomes a skeleton precondition, not
  emitter folklore.

### 5c. Validation that remains: values

One family, **V-VALUE**. Every `Literal` and `Returns` is validated against its schema with real JSON
Schema validation, replacing the coarse `kindsConflict` best effort in TP-ARG-TYPE and TP-EXPECT. Every
`Returns` must be non-empty, which keeps TP-EXPECT-REQUIRED. UI fills must resolve in the UI design
(TP-UI-TARGET). A `Skip.Until` must be an upstream activity (TP-SKIP's cycle logic becomes the enum's
constructor).

### 5d. Vacuity: one evaluator, one adequacy unit

The four vacuity predicates (c1, c2, c3, EXPECT-ZERO), their outlets (contrast arranges, refs, probes)
and the narrower twin exist to predict per scenario what `TP-DISCRIMINATE` measures at run time. Replace
them with one static evaluator, **DISC**:

```go
// NullSurvives reports whether every assertion the plan makes in scope still holds when op is replaced
// by the null subject (zero result, nil error, no effect). It uses zeroResult (already shared with
// testgen's comparator) and the plan's own expectations; an assertion it cannot decide counts as killing.
func NullSurvives(sk PlanSkeleton, fill TestPlanFill, op string, scope DiscScope) bool
```

- `DiscScope = PerOp`: the op must be killed by **some** assertion in the component's plan. This is
  standard mutation adequacy. RUN-039's refusal scenario and RUN-043's empty-list branch are then simply
  correct: the zero answer is the truth, and other scenarios kill the null. No contrast hack is needed.
- `DiscScope = PerScenario` (today's semantics): the skeleton must then offer a `Contrast` discharge
  explicitly, as a typed hole ("arrange subject B whose answer is non-zero"). The ∃ check must then
  refuse a contract where no contrast is constructible.
- The runtime `TP-DISCRIMINATE` uses the **same scope**. `TP-BROKEN` is unchanged.

This is founder Q1. I recommend `PerOp` for component plans [J]: it removes the contradiction class
outright rather than routing around it, and it matches what mutation testing means by "the suite kills
the mutant".

### 5e. Rule disposition

| Today | Becomes | How |
|---|---|---|
| TP-KEY, TP-BOUND, TP-STEP, TP-STEP-OP, TP-ARG-NAME | **gone** (agent-facing) | Skeleton structure; a stale-hole finding remains |
| TP-ARG-REF | **gone** | Closed `RefTarget` catalog with typed paths |
| TP-ARG-TYPE, TP-EXPECT, TP-EXPECT-REQUIRED | **V-VALUE** | Full schema validation; Expect sum type |
| TP-STATE, TP-ACTOR-OBSERVED, TP-PROBE, TP-PROBE-SELF, TP-PROBE-POLLING, TP-FALSIFIABLE | **OBS** (∀ chosen) | `Observe` obligation; one `probeable`; options closed |
| TP-OP-OBSERVABLE, SYS-LEAF-UNOBSERVED, SYS-RESOURCE-UNREAD (observability half) | **OBS-∃** | Same code, existential, at architecture and contract record |
| TP-ARRANGE, TP-HOOK (arrange form) | **PRE** | `Precondition` obligation; `ArrangeMint`/`SeedFixture` constructors carry layer and harness legality |
| (none; RUN-042) | **PRE-∃** | A contract where a scenario addresses a minted Def with no minting op is refused at the contract |
| TP-PRINCIPAL, TP-PRINCIPAL-RESOLVES, TP-PRINCIPAL-DELEGATION, ATP-PROBE-AS | **RUNAS** | Keys derived from `Input.Actor`; holes for subject and `onBehalfOf` |
| TP-NULL-SATISFIED c1/c2/c3, TP-EXPECT-ZERO, TP-OP-DISTINGUISHABLE | **DISC** / **DISC-∃** | One evaluator, one scope (5d) |
| TP-SKIP | **V-VALUE** (enum) | `Until` chosen from upstream activities |
| TP-UI-TARGET, TP-UI-ACTION | **V-VALUE** + skeleton | Element-id enum; at least one action hole |
| TP-OP-REACHED, TP-CLIENT-CONTRACTED, TP-LABEL-OP, TP-CLIENT-OPS, CLIENT-MACHINE-MIRROR, SCN-* | **re-prefixed** `CONTRACT-*` / `SCN-*` | They judge the design, not a plan; take them out of the `rule:tp` prefix check (RUN-044's rule:tp output carried 4 TP-CLIENT-CONTRACTED warnings) |
| TP-DISCRIMINATE, TP-BROKEN, vacuous differential | unchanged (run-time truth) | DISC predicts them with the same scope |
| harness capability (failNext targets, seed kinds, browser entry) | **HARNESS** facts | A typed `HarnessCapabilities` table, consulted by the discharge constructors |

The result is 6 agent-facing families (OBS, PRE, RUNAS, DISC, V-VALUE, STALE), each existential
at design time where that applies, down from about 31 TP ids.

### 5f. Refusal messages always name a legal remedy

```go
type Finding struct {
    Family   Family      // OBS | PRE | RUNAS | DISC | VALUE | STALE
    Hole     HoleID      // or the design location
    Owner    Owner       // ThisPlan | DetailedDesign | Architecture | UseCases | Platform
    Remedies []Remedy    // at least 1; the constructor's signature requires one
}

//sumtype:decl
type Remedy interface{ remedy() }
type FillHole struct{ Hole HoleID; Constraint string }           // "a value of schema X; e.g. ..."
type PickOption struct{ Hole HoleID; Options []Discharge }       // closed list, rendered by name
type AmendContract struct{ Contract, Op string; Change ContractChange }   // Owner = DetailedDesign
type AmendViews struct{ View string; Change ViewChange }                  // Owner = Architecture
```

- The constructor is `newFinding(family, at, owner, first Remedy, more ...Remedy)`, so a finding
  without a remedy does not compile.
- A finding with `Owner == ThisPlan` may name only `FillHole` or `PickOption` remedies. That is a
  checked invariant, so a plan finding can never again say "mark it readOnly in its contract".
- The delivery Manager treats a refusal whose every finding has `Owner ≠ ThisPlan` as an **upstream
  defect**. It routes to that owner's task (detailedDesign or the architecture amendment) instead of
  retrying to `noProgress`. This gives the stp the route its lifecycle lacks today (founder Q4).

### 5g. Rule algebra: the conformance suite

1. **Satisfiability witness per fixture.** `SynthesizeWitness(p, contract) (TestPlanFill, error)` fills
   every hole deterministically: the first option of each choice, schema-generated literals, the first
   ref target, and `Returns` taken from a schema-valid example. The test asserts that
   `Validate(p, witness)` has zero findings for every contract of every fixture whose design passed
   OBS-∃, PRE-∃ and DISC-∃. If a fixture passes the design gates and still has no witness, then two
   families can jointly refuse every plan, and the test names them. Fixtures:
   - the 12 archived `project.json` from RUN-033..044 (they are already harvested);
   - the conformance todomvc fixture;
   - one synthetic kit per known corner: a bus Utility with only a long poll, a pure Engine whose
     refusal is the zero value, an RA with an empty-list branch, a first stimulus on a minted id, an
     agent actor, and a browser surface without an entry route.
2. **Remedy closure.** For a catalog of mutations of each witness (drop a probe, zero an expectation,
   arrange a mutating stimulus, stringify a value, remove a principal, …), apply **every** remedy of
   **every** finding mechanically. A remedy is typed data, so this is possible. Assert that the
   finding is gone and that no finding of **another** family appeared. This test would have caught
   contradictions 1, 2, 3, 5, 6 and 7 of §2b on the day they were written.
3. **Design-gate soundness.** For each fixture where the ∃ check reports an unsatisfiable obligation,
   assert that the finding's remedy, applied to the design, produces a fixture with a witness.

### 5h. Keeping the set coherent as it grows

- **A rule registry with facets.** Each family declares
  `RuleSpec{ID, Family, Facets []Facet, Tier (Design∃ | Plan∀ | Value | Runtime), Owner, SharedPredicate string}`.
  `Facet` is a closed enum: Coverage, Input, Ref, Expect, Observe, Precondition, Identity, Vacuity, UI,
  ContractSurface, ViewSurface.
- **Gate 1.** Two specs that share a facet must both appear in an interaction table whose rows the
  remedy-closure test enumerates. A new rule on a facet fails CI until it is in the matrix.
- **Gate 2.** A spec with Tier `Design∃` must name the `Plan∀` spec it quantifies, and both must
  reference the same `SharedPredicate` symbol. A source-level test confirms that both call it. This
  makes twin drift a compile-and-test failure.
- **Gate 3.** Prompts teach **hole kinds**, not rule ids. The current
  `TestPrompts_CiteTheRulesThatEnforceThem` phrase pins (`method-assets/testplan_prompts_test.go:139-210`)
  are replaced by a test that every `Fill` and `Discharge` variant has exactly one teaching line,
  generated from the Go doc comment. The prompt then cannot drift from the types.

### 5i. What the prompt becomes [J]

About 400 words. Call `getTestPlanSkeleton`. For each hole kind, one sentence on what a correct value
is: read the use case's prose label for an observation, choose the subject owners so scenarios are
independent, never copy from the implementation. Call `checkTestPlan` until clean, then
`recordPhaseArtifact`. If a finding's owner is not the plan, call `reportPlanBlocker` and stop. The
c1/c2/c3 essay, the arrangeRef paragraph and the principal-key paragraph go away, because the skeleton
carries their content.

---

## 6. Sequenced plan

**Conclusion.** Quick wins first, because they are independent and measurable. Next, measure today's
unsatisfiability with the engine before changing any rule. Then swap in the design-time ∃, then the
holes record, then the vacuity scope.

| Step | What | Size [J] | Measured by |
|---|---|---|---|
| 1 | **Quick wins.** (a) `TestExpect` and `Before` become the `Returns{json}` / `Fails{code}` sum type, in methodcheck, projectstate and testgen together. (b) A `checkTestPlan` verb (same validation, no write, per-binding findings). (c) Teach the ref path grammar in the TP-ARG-REF message itself. (d) Drop TP-BOUND "has no binding" lines from a refusal whenever other findings exist | days | Next run: 0 decode refusals, 0 partial-plan writes, stp records within ≤2 writes |
| 2 | **Obligation engine, read-only.** `Obligations`, `Unsatisfiable`, `SynthesizeWitness`; run over the 12 archived fixtures plus the synthetic kits; publish the table of unsatisfiable obligations at HEAD | 1 week | A baseline: how many projected scenarios have no witness today |
| 3 | **Design-time ∃ replaces the twins.** OBS-∃, PRE-∃, DISC-∃ at architecture and contract record; delete TP-OP-OBSERVABLE, TP-OP-DISTINGUISHABLE, SYS-LEAF-UNOBSERVED (observability); typed remedies with Owner; owner-routed upstream stop for the stp | 1–2 weeks | No stp halt whose cause is a design defect; witness exists for every fixture that passes design |
| 4 | **Skeleton + holes record.** `getTestPlanSkeleton`; `TestPlanFill`; testgen reads skeleton+fill; retire the structural TP ids; prompt rewrite (5i) | 2 weeks | Every stp passes on task attempt 1; first-write acceptance ≥80% |
| 5 | **DISC with the ruled scope** (after Q1); TP-DISCRIMINATE aligned to that scope | days | Zero TP-NULL-SATISFIED-class halts; zero TP-DISCRIMINATE survivors that the static check admitted |
| 6 | **Registry + gates 1–3**; remedy-closure suite in CI | 1 week | A new rule cannot land without its interaction rows and a passing witness |

**Success criterion for the next paid bench run (after step 1):**

- every stp episode records within ≤2 `recordPhaseArtifact` calls;
- zero decode refusals and zero writes carrying TP-BOUND;
- no stp halts except with a finding the triage classifies as design-owned. Each such halt is logged as
  a step-3 defect, not a rule to add.

**After step 4:**

- every stp passes on task attempt 1, and first-write acceptance is ≥80%;
- integration has no failure that traces to a plan/generator disagreement.

---

## 7. Open questions for the founder

1. **Vacuity adequacy unit.** Must each *scenario* fail under the null of its stimulus op (today), or
   is it enough that the component's *plan* kills each op's null (standard mutation adequacy)? The
   per-scenario rule makes every legitimately-zero branch (a refusal that is the zero value, an empty
   list) need a contrived contrast arrange. My recommendation is per op (5d).
2. **The plan record changes shape.** The test-engineer would fill holes in a platform-generated
   skeleton instead of authoring the binding structure. Values and choices stay authored and blind, so
   R5's author separation holds, but the record format and its rule ids change. This is consistent
   with "break freely", but it is your call on the doctrine wording.
3. **seedResource vs the blind author.** A postgres seed needs the ResourceAccess's private tables,
   which a blind author cannot know (RUN-042). Either (a) publish the storage schema as a design
   artifact, or (b) forbid postgres seeds in component plans now that `arrangeRef` exists, and keep
   them for state that no designed op can build, declared as such in the contract.
4. **An upstream route from the stp.** May the stp send back to detailedDesign or the architecture
   when every finding is design-owned (a lifecycle change: `stp.sendsBackTo`)? Or must such cases be
   prevented only by the design-time ∃ gate? I recommend both: prevention, plus a route as defense in
   depth.
5. **Typed observables in use cases.** Expected outputs are prose today. Should the activity-diagram
   notation carry a typed observable (the object and state, or the output's shape), so that OBS can
   check that a probe observes *that* output and not merely *a* read on the node? It is a larger
   notation change. It is the only remaining place where a plan can be legal and still vacuous.

---

## Appendix A: Evidence index

- Ledger: `archistrator-bench/analysis/todomvc/ledger.jsonl`, entries RUN-033..RUN-044 (run ids in §4c).
- Triage: `…/subagents/workflows/wf_b70eaf80-a84/journal.jsonl` (ISS-035-1..ISS-038-2) and
  `wf_47d1cc8f-4af/journal.jsonl` (ISS-039-1..ISS-044-1), plus `wf_9053d027-452` (ISS-032-4, 033-2,
  033-3, 034-1).
- Archives: `archistrator-bench-scratch/archive/<runId>/harvest/traces/<episode>.jsonl`. The episodes
  cited by 8-hex prefix are the trace file names.
- Platform code: `framework-go/methodcheck/{rules_testplan.go, rules_testplan_v2.go, rules_testplan_probes.go,
  rules_testplan_distinguishable.go, rules_testplan_skip.go, rules_statevalidation.go, readonly.go,
  prerequisites.go, bindings.go, project.go}`, `framework-go/scenario/scenario.go`,
  `framework-go-app-generator/{testgen/emit_go.go, cmd/testgen/discriminate.go}`.
- Prompts: `method-assets/assets/claude/{commands/service-test-plan.md, commands/frontend-test-plan.md,
  agents/test-engineer.md, skills/the-method-testing/SKILL.md}`, `method-assets/testplan_prompts_test.go`,
  `method-assets/lifecycles.json`.
- App: `server/cmd/aiarch-state-mcp/{constructverbs.go, admission.go, scenarioverbs.go, tools.go}`,
  `server/internal/engine/review/reviewengine.go`,
  `server/internal/resourceaccess/projectstate/projectstateaccess.go` (AdmitPlanDefects about line 6484,
  AttributeRule about line 13648).
