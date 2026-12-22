# Invariants: a design step that generates TLA+ checks and property tests

Date: 2026-12-21. Status: design, awaiting founder approval. No code has been changed.

Code facts were read at app `ecd21586` and platform `a9e124cc`. Decisions marked **[my call]** were not discussed with the founder; they are collected in §13.

---

## 1. Intent

Archistrator builds apps from a spec the user approves step by step. The goal is that the app is **correct the first time, against that spec**.

Today the spec says what happens along each drawn path. It does not say which state changes are legal, or what must never happen. So:
- generated tests follow the drawn paths with example values, and nothing tries other orders, repeats, overlaps or odd inputs;
- a design that allows a bad order of events is only discovered after it is built, if at all;
- branch labels such as `[yes]` are prose, which no check may read. The test-plan rulings of 2026-12-04 name this as the remaining root cause of the RUN-050, 053 and 056 failures.

This design adds one step, **Invariants**, where the user approves states, arrows and rules. From that one definition archistrator generates:
- a **TLA+ model** that checks the *design* before code exists;
- **property tests** that check the *built code* with random inputs and call orders.

## 2. Goals, non-goals, anti-goals

**Goals**
- G1. The user can read, comment on and approve every state, arrow and rule without seeing TLA+ or code.
- G2. One definition in `project.json`. The diagram, sentences, TLA+ and property tests are all generated from it.
- G3. Every app built with archistrator gets both checks with no setup by its owner.
- G4. Branch conditions become machine-readable without putting data in use-case diagrams.
- G5. Archistrator's own project uses the step, starting with the construction pump.
- G6. The change removes existing checks where it makes them redundant, so the pipeline does not simply gain another place to stall.

**Non-goals**
- Proving the code correct for all sizes and inputs. Design checks are bounded; property tests sample.
- Property tests in the browser. Browser scenarios stay as they are; random browser runs are slow and flaky. **[my call]**
- Modelling Temporal internals such as history replay or continue-as-new.
- Replacing scenario tests. They still check the drawn paths and exact outputs.

**Anti-goals**
- A1. An agent never writes TLA+ or property-test code. It fills typed forms.
- A2. The app never shows a rule as checked when it was not, or was only partly checked.
- A3. Use-case diagrams never gain values, states or payloads (founder ruling 2026-12-04).
- A4. Tests never touch a database or any other store directly (same ruling).
- A5. A rule's sentence is never typed by hand beside its machine form, because the two would drift.

## 3. Constraints

- No production users: schema changes may break. No compatibility shims. Every schema change also updates archistrator's own `project.json`.
- Platform changes release before the app that consumes them, in dependency order, and tags never move.
- Construction agents run offline. Anything needing the network runs in the gate outside the sandbox.
- Every choice in the schema is a closed sum type with exhaustive handling, as elsewhere in the project model.
- No code is rendered in the web app. Models and tests appear as diagrams.
- Existing gates are not weakened. A check is removed only when §9 names what replaces it.

## 4. Approaches considered

1. **One definition generates both checks. Chosen by the founder.** Most platform work; rules outside the vocabulary are shown as not machine-checked.
2. **Agents write TLA+ per app.** Most expressive, least platform work. Rejected: the user would approve a summary rather than the real rules, and agents are weak at it. In a study of 30 models on 205 specs, the best reached 8.6% semantic correctness ([arXiv 2606.05792](https://arxiv.org/pdf/2606.05792)).
3. **Property tests only.** Cheapest. Rejected: design mistakes surface only after construction, and rare timing bugs are easily missed.

The founder also asked for a state machine diagram. It is included, generated from the same definition.

## 5. The step

### 5.1 Where it sits

In the `requirements` activity, after Core Use Cases and before Architecture:

```
Mission → Glossary → Volatilities → Core Use Cases → INVARIANTS → Architecture → …
```

It is an ordinary design step:

| | |
|---|---|
| Lifecycle phase | `invariants`, gate `invariantsReview` |
| Draft task | `invariantsDraft`, by the system-architect agent |
| Review task | `invariantsReview`, with a product-manager agent critique, then the user |
| Stored as | new artifact kind `Invariants = 17`, slot `"17"` (numbers are ids, not order) |
| Approval | the project's review policy decides, exactly as for Core Use Cases. Under `vibes`, agents approve |
| Going back | Architecture can send back to `invariantsReview`, as it can to `coreUseCasesReview` today |

The user approves the step as a whole and comments on individual states, arrows, rules and branch meanings, which matches the other steps. **[my call: no separate approve button per rule]**

`add-use-case` gains the same step, limited to what the new use case touches. 

**After a change to approved invariants** **[my call]**:
- The existing stale-basis mechanism marks every later design slot stale. It cannot target single rules, and this design does not add that. Instead run B (§7) runs again automatically. If it passes and no realization had to change, the stale marks clear without another review.
- Edits to `why` text do not count as a change.
- Test plans go stale through their form digest, which now includes the rules, branches and input classes that component uses. Contracts are rechecked by `INV-PROTECTION-PARAM` and `INV-UNOBSERVABLE`.

### 5.2 What the user sees

```
 INVARIANTS                                     Design check ✓ up to 2 lists, 3 todos

 TODO
            complete
   ●──▶ [Open] ─────────▶ [Done]          click an arrow → the use-case step behind it
          │   ◀─────────    │
          │      reopen     │
          └──▶ [Deleted] ◀──┘
                delete

 Never    a deleted todo reappears              design ✓   code –      [comment]
 Always   each todo belongs to one list         design ✓   code –      [comment]
 Only     the list's owner deletes a todo       design ✓   code –      [comment]
 Note     titles should read naturally          not machine-checked    [comment]

 BRANCHES   "Title OK?"  yes = title is valid · no = title is blank    [comment]
```

- One diagram per thing with a lifecycle, drawn with the web app's existing React Flow components. Things without a lifecycle appear only in rules.
- Each rule shows two results: **design** and **code**. A result is `✓`, `✗`, `–` (not run yet), or `not machine-checked`. The checked size is always shown.
- A failed rule opens a **step-through on the diagram**: each event in order, the states after it, and the broken rule highlighted. Design failures and property-test failures use the same player.
- The page keeps updating during construction, so the user can see which rules the built code has passed.

### 5.3 What the agents do

- The architect agent drafts from the glossary, core use cases and mission. Things are named with glossary terms.
- The product-manager critique asks what is *missing*, because no check can find a missing rule. Its checklist: deletion and undo, the same request twice, two people at once, permissions, money and totals, limits, and anything the mission promises. It must give an answer for each item, even if that is "does not apply".

## 6. The definition

Shapes are indicative; names may change in the plan, the content may not.

```go
type Invariants struct {
    Entities []Entity
    Steps    []StepEffect    // every action and event step of every use case, classified
    Branches []BranchMeaning // every guarded edge of every decision
    Rules    []Rule
}

type Entity struct {
    ID, Term  string     // Term is a glossary term
    Fields    []Field    // only fields a rule, guard or branch reads
    Lifecycle *Lifecycle // nil when it has no meaningful states
}
// Field type is a sum: Bool | Choice{values} | Number | Ref{entity, optional}

type Lifecycle struct {
    States      []State // id, label, final?
    Transitions []Transition
}
type Transition struct {
    ID, Label string
    From      []StateID   // empty = creates the entity
    To        StateID
    When      Condition   // what must hold for it to be legal
    Sets      []Assignment
}
// An entity without a lifecycle has Changes instead: the same shape without From and To.

// StepEffect is a sum:
//   Causes{step, []{transition, Which}}
//   ChangesUntracked{step, what}   // writes something no rule reads
//   ChangesNothing{step}
// Which is a sum: New | Named{role} | All{role, where Condition}
// BranchMeaning: useCase, decision node, edge → Condition
```

**Which one is meant.** Each use case names its participants as roles, for example `todo` and `list`. Conditions refer to entities by role. The acting person is always available as the role `actor`. "Complete all" is `All{todo, where Open}`: run A treats it as one indivisible action; run B follows the calls, so it is indivisible only if a single call commits it.

**Things no rule reads.** Renaming a todo, or publishing a notification, is `ChangesUntracked`. The page lists these under "Changes with no rule", so the user can spot one that deserves a rule. They are never findings.

`Steps` is complete by construction: the agent must classify every step, so a step that changes something but has no arrow cannot be skipped silently. Links live here and point *at* the use-case diagrams, which stay sequence-only.

**Conditions** (closed):

| Condition | Example |
|---|---|
| `InState` | the todo is Open |
| `FieldIs`, `Compare` | the invoice total is above 0 |
| `SameAs` | the actor is the list's owner |
| `InputIs{class}` | the title is blank. Input classes are named here and given real values in the test plan |
| `ActorChose{choice}` | the user chose "reject" |
| `Every`, `Some` over related entities | every todo in the list is Done |
| `And`, `Or`, `Not` | combinations of the above |
| `Unchecked{reason}` | an honest escape for a branch the vocabulary cannot express. Shown on the page and counted; the engine asks nothing of that branch's answers |

**Rules** (closed):

| Form | Reads as | Design check | Property test |
|---|---|---|---|
| `Never` | Never: *condition* | yes | yes |
| `While` | While a todo is Open, it has a list | yes | yes |
| `NeverAfter` | Once Deleted, never Open again | yes | yes |
| `AtMostOne` | At most one live pump per project | yes | yes |
| `Limit` | A list has at most N open todos | yes | yes |
| `OnlyBy` | Only the owner deletes a list | yes | yes |
| `Total` | An invoice's total equals the sum of its lines | yes, on small numbers | yes |
| `Eventually` | A started activity eventually finishes or fails | yes | no; shown as "design only" |
| `NotMachineChecked` | free sentence and the reason | no | no |

One function renders every form as a sentence. The agent's only free text on a rule is `why`, which links it to the mission, a use case or research.

## 7. Check 1: the design (TLA+)

### 7.1 Two runs

A lifecycle cannot break its own arrows, so checking the rules alone finds contradictions but not timing bugs. The check therefore runs twice.

**Run A, at the Invariants step.** Every transition is one indivisible action, tried in every order. It finds rules that contradict each other or the arrows, states that cannot be reached, non-final states with no way out, and rules that can never apply (so they check nothing).

**Run B, at the Architecture step.** Each use case becomes a sequence of separate calls, taken from its dynamic view. Several run at once. The model adds what the runtime really does: a call may be delivered twice, a workflow may crash between two calls and resume, and a decision may rest on data read earlier. This is where "delete, then a late sync makes it Open again" and "two starters, two pumps" are found.

### 7.2 What the architect adds for run B

For each transition, the architecture records where it takes effect and what protects it:

```go
type Realization struct {
    Transition TransitionID
    View, Call string       // the call that commits it
    Protection []Protection // sum, below
    OnRefused  Refusal      // sum: Adopt | RetryFromRead | ReportToCaller | Ignore
}
```

| Protection | Meaning | What the contract must then have |
|---|---|---|
| `VersionCheck` | the write fails if the data changed since it was read | an expected-version parameter |
| `Idempotent` | the same request twice has one effect | an idempotency key parameter |
| `UniqueKey` | a second one cannot be created or started | a key derived from the named entity |
| `Exclusive{per}` | one workflow handles all changes for that entity | the call is reached only through that workflow |

**`OnRefused`** says what the caller does when a protection refuses it: treat the existing one as its own, read again and retry, report it, or ignore it. It is required wherever a protection is declared. The 2026-10-02 pump failure was this kind of bug: the second start was correctly refused, and the pump treated the refusal as a failed activity and stopped.

The commit point is derived when a step makes exactly one writing call; otherwise the architect names it. Contracts do not exist yet, so whether a call writes is inferred from its drawn operation name, as today's design gates do, and rechecked when the contract is recorded. With no protection declared, the model assumes none. A design that needs one therefore fails with a playable example, and the architect picks a protection. Contract rules then require the matching parameter, so the choice cannot be lost before construction.

A step classified `ChangesNothing` whose calls include a writing operation is also reported here.

### 7.3 Tool and limits

- **Checker: TLC**, the standard TLA+ checker, on generated TLA+. It is pinned by version and checksum and shipped with the platform tooling so it runs offline. It needs Java, which joins the local preflight checks and the CI runner setup. **[my call]** Quint was considered: its default checker is downloaded on first use, its TLC route goes through TLA+ anyway, and it adds a second toolchain.
- **Model size.** Each rule is checked with only the entities it can reach. Defaults: up to 3 of the entity the rule is about and 2 of each other; 2 use cases at once; 1 duplicate delivery; 1 crash. The check starts at the smallest size and grows until those limits or a time budget (target: 60 seconds per rule, 5 minutes per project). The size reached is recorded and shown.
- **If even the smallest size does not finish,** the result is "incomplete", never a pass. It blocks, and is reported as a platform problem, not one the agent should fix by weakening a rule.
- **Where it runs.** Agents call a new dry-run tool, `checkInvariants`, while drafting. The gate runs it again outside the agent's control. Results are stored as check runs, which the page reads. The check-run record gains an `incomplete` status, the size reached, and a typed example to play back.

### 7.4 Findings

| Finding | Owner |
|---|---|
| `INV-VIOLATED`: a rule can be broken; carries the example | run A: invariants. Run B: architecture, or invariants if the rule is wrong |
| `INV-UNREACHABLE`, `INV-DEAD-END`, `INV-VACUOUS` | invariants |
| `INV-ARROW-NO-STEP`: an arrow no use-case step causes | invariants, or core use cases if a use case is missing |
| `INV-STEP-UNCLASSIFIED`, `INV-BRANCH-MEANING` | invariants |
| `INV-STEP-WRITES`: "changes nothing", but it writes | invariants or architecture |
| `INV-PROTECTION-PARAM`: a contract lacks the promised parameter | the component's contract |
| `INV-UNOBSERVABLE`: no read operation shows a state or field a rule needs | the component's contract |
| `INV-INCOMPLETE` | platform |

Each carries a typed remedy, as existing findings do. Every `INV-` finding blocks the step or record that owns it.

**When a failure during construction shows a rule is wrong** **[my call]**: the agent proposes the change with the failing example, and the invariants step reopens. Only activities whose component realizes an arrow the rule reads are parked; the rest continue. Run B must pass before parked work resumes. The round-trip limit is the one the existing send-back routes use. This is a new route in the delivery Manager.

An agent may not clear `INV-VIOLATED` by deleting or loosening a rule the user has approved: that sends the invariants step back to review.

## 8. Check 2: the code (property tests)

### 8.1 What is generated

| Component | Suite |
|---|---|
| **Manager** | Random sequences of its real operations. A generated Go model of the invariants runs alongside. After every call, the state read back must match the model and every rule must hold |
| **ResourceAccess** | Protection tests: two writes from the same version, exactly one wins; the same idempotency key twice has one effect |
| **Engine** | `Total` and `Never` rules over the values it computes, with random inputs |
| **Every contract** | Random valid inputs only ever produce declared errors; read-only operations change nothing; contract types survive encoding and decoding |
| **Whole app** | At acceptance, one suite drives all Managers together in the composed app, for rules that span Managers. It calls them directly, so it works for apps with no REST or MCP client. A failure goes to the component that realizes the last arrow in the example |

When a call is illegal in the model, the test requires only that the state did not change. What the caller is told stays the job of scenario tests.

Sequences include overlapping pairs of calls. The final state must match one of the two possible orders. They also inject failures. Today's generated fault seam only fails a call *before* it runs, and marks the failure as not retryable. Two new fault kinds are needed: "applied, but the reply was lost" and "delivered twice".

**Changes the app makes by itself.** Some arrows are caused by timers, incoming events or background workflows, not by a call. The model marks these from the use-case diagrams' event steps. After each call, the test accepts any state reachable by the call plus those arrows, and "never" rules must hold at every read. At the end of a sequence it fires due timers through the scenario host's clock, waits up to a fixed limit for the state to settle, and requires the settled state to be one the model allows. Outside systems use the stand-ins the scenario host already provides; one that is missing must be added before that Manager's suite can run.

The library is `pgregory.net/rapid`, which supports state-machine tests and shrinks a failure to a short example. The app module gains it as a test dependency.

### 8.2 What the test engineer fills in

Only what cannot be derived, as new holes in the existing generated test-plan form:
- **How to see it:** for each entity, which read operation, and where in its answer each state and field is. The platform lists the legal choices.
- **Input classes:** what "blank title" and "valid title" are, as examples, a pattern or a range.

Which operation causes which arrow is derived from the realization and the dynamic view. If no legal choice exists, the contract is at fault (`INV-UNOBSERVABLE`), and this is reported at design time rather than in the test plan.

### 8.3 Keeping it dependable

- **Repeatable.** The gate's seed is computed from the inputs (rules, contract, code revision), so a rerun gives the same result. A scheduled CI run uses fresh seeds and more sequences.
- **Failures are kept.** The shortened failing sequence is saved with the component's test record and replayed on every later run.
- **Not vacuous.** A suite fails (`PROP-NOT-EXERCISED`) if it never took one of its arrows or never reached a state where a rule applies.
- **Bounded.** Target: 60 seconds per component in the gate.
- **Isolated.** Each sequence starts from fresh data created through the real operations.

### 8.4 When a property test fails

The finding carries the shortened sequence. By default it goes back to construction. If the "how to see it" mapping is wrong, the integration agent sends it to the test plan through the existing plan-defect route. If the rule itself is wrong, it goes back to the invariants step, where the user decides.

## 9. What this replaces

| Existing | Becomes |
|---|---|
| Structural guessing about branches in the test-plan engine (guard-honest witness variants) and the "no honest fill" claims it needed | Branch meanings: an answer must satisfy its branch's typed condition |
| Extra scenarios made by unrolling each loop once | Random sequences, for loops whose steps are all covered by a Manager suite |
| Hardening plan item 2b (schema-derived property tests) | §8 |
| Hardening plan item 3e (a hand-written TLA+ pump model) | §7 and §11 |

Unchanged: scenario tests, the null-operation run (`test-discriminate`), UI checks and acceptance scenarios. Hardening item 2a (mutation score) remains separate.

If a branch is `Unchecked`, the engine asks for no branch-specific difference there, instead of guessing.

The removals ship in the same release as what replaces them. Loop unrolling is removed only after the seeded-bug set in §12 shows no loss.

## 10. Where it lives

- **Platform library** `framework-go/invariants`: types, validation, sentence rendering, TLA+ generation, reading checker results, and the Go model the property tests use. No new Manager, Engine or ResourceAccess in archistrator's architecture.
- **Two generators, one meaning.** Platform CI generates random runs from the Go model and checks the TLA+ model allows the same steps, on every fixture. Without this, the design and code checks could quietly disagree.
- **App generator** `testgen`: emits the property suites. `method-assets`: lifecycle, commands (`invariants-draft`, `invariants-critique`), a skill, and scaffold targets.
- **App:** the slot, its codec and contract types, the `checkInvariants` tool, the gate checks, and the page.
- The generated TLA+ is committed to the app's repository with a drift check, for anyone who wants to inspect it. The web app does not show it.

## 11. Archistrator's own invariants

Archistrator goes through the same step on its own project, with the founder approving. First set, for the construction pump:

- At most one live pump per project.
- An activity never has two live runs.
- At most one activity holds a project's main-write lease.
- While a project is halted or paused, no activity starts.
- An artifact is committed only after its review passed.
- Every eligible activity eventually starts, unless the project is paused or halted.

These are proposals for that review, not settled rules. Later sets cover design artifacts, operated systems and billing.

**Known limit.** Run B sees what the dynamic views draw. Bugs inside one workflow, such as a signal lost during continue-as-new, are below that level. The lease rule is only checkable once archistrator's dynamic views draw the lease request and grant, which they do not today; Part 1 adds those calls and both ways an activity can be started. The unbuilt designed-workflow spec (2026-10-04, uncommitted) would expose more of that detail; this design does not depend on it.

## 12. Delivery and success

Three parts, each with its own plan, in this order:

**Part 1: the step and its page.** Types, slot, lifecycle, draft and critique, static findings, diagram, sentences, comments, approval. Checks show `–`. Archistrator's own slot is filled for the pump so its project stays valid; uncovered use cases carry dated waivers. The page stops for founder review on real data before it merges. The step is required for every project from this release, and its static findings block that step. The todomvc reference and recorded fixtures are migrated; a project in flight reopens its requirements activity at this step.

**Part 2: the checks.** Starts with a throwaway trial of the riskiest piece: generate TLA+ for todomvc and for the pump, run TLC, and turn its output into the step-through. Then run A, run B, the property suites, and the removals in §9.

**Part 3: archistrator's remaining invariants.** This has a prerequisite: 62 of the 65 generated tests for archistrator's own Managers are skipped today (delivery 38 of 38, billing 11 of 11, operations 13 of 16) because their test plans were never refilled. Property suites need the same setup steps, so Part 3 first fills those plans and removes the skips. Then the rest of the slot, all waivers removed, property suites running on its own Managers.

Bench runs already planned for EXP-001 stay on their pinned versions; this work does not change them.

**Done means:**
1. Every use-case step and branch in todomvc and in archistrator is classified, with no waivers. Todomvc has no `Unchecked` branch.
2. Run B reproduces both known pump failures. Removing `UniqueKey` gives two pumps (2026-09-12). Setting `OnRefused` to report a failure instead of `Adopt` stops the cascade (2026-10-02). The current design passes.
3. A set of at least 10 seeded bugs in the todomvc reference app (for example a lost update, a double create, a resurrected item, a missing permission check) is caught by property tests, and the clean app passes 20 runs with different seeds.
4. On the next paid todomvc run, no activity stops because of the new step or its checks, and no failure traces to an unreadable branch label.
5. The founder can review the page and understand a failure without seeing TLA+ or code.

Paid runs still need the founder's go-ahead.

## 13. Calls I made

1. One approval for the step, with comments per item, rather than an approve button per rule (§5.1).
2. Plain TLA+ with TLC, which adds Java as a requirement for running archistrator locally (§7.3).
3. The architect must declare what protects each state change, and contracts must honour it (§7.2).
4. No property tests in the browser (§2).
5. `Eventually` rules are checked in the design only (§6).
6. An incomplete design check blocks instead of passing with a warning (§7.3).
7. An illegal call must leave state unchanged; the property test does not judge the message (§8.1).

## 14. Left to the builder

Exact type and finding names, package file layout, diagram layout, phase weights, the TLA+ encoding, sequence lengths and counts within the time targets, how fresh data is created per sequence, and how much of run B's calls can be merged to keep the model small.
