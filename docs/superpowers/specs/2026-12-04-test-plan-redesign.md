# Test-plan redesign: generated scenarios, a generated plan form, black-box setup, sequencing-only diagrams

Date: 2026-12-04. Status: design spec, for build. Author: system-architect. No code, rule or prompt was
changed to write it.

Inputs:
- the stp review `docs/superpowers/specs/2026-12-04-test-plan-step-review.md` (cited below as REVIEW §n);
- the first-pass-correctness spec `2026-11-06-first-pass-correctness-design.md` (FPC) and its plan index
  `docs/superpowers/plans/2026-11-06-fpc-0-index.md` (GC-1 declarative-only agent inputs, GC-2 sum types
  with exhaustive handling, GC-3 no prose where a rule reads, GC-5 own project conforms, ruling 8 own-project
  waivers);
- the deterministic-component-testing design `2026-10-02-deterministic-component-testing-design.md` (DCT),
  §2.2 IOAD, which this spec partly reverses;
- three founder rulings of 2026-12-04, quoted in §0.

Code is cited at platform `b3111a61` as **PLAT** (`/Users/davidmarne/mixofrealitystudio/fpcwt/archistrator-platform`)
and app `418f2f9c` as **APP** (this worktree). Calls I made where the rulings are silent are marked
**[my call]** and are collected in §15.

---

## 0. The rulings, and how this spec reads them

The founder read the review and said "proceed with this context & the system architect's suggestions".
The review's proposals are therefore adopted. That includes its answer to its own question Q1: vacuity is
judged per operation, not per scenario (REVIEW §5d). Three rulings were given on top of the review. Where
they conflict with the review or the current system, the rulings win.

**R1. Scenarios are generated, and the engineer fills a generated interface.**
> "the test cases and scenarios, ie the expected paths through the use case are auto generated completely.
> the test engineer implements the details of the actual expected inputs/outputs but the scenarios are auto
> generated. perhaps we generate test interface or similar for the test engineer to implement that forces
> them to write tests that align to the generated scenarios"

How this spec reads R1:
- Scenarios, paths, steps, step operations and step order all come from derivation. The engineer never
  authors or chooses any of them.
- The engineer's work product is a typed artifact that the platform generates: the **plan form** (§5.8).
  It has exactly one hole per required value or choice.
- The engineer's answer to the form is the **fill**. Because the platform owns the form's shape, the fill
  cannot drift from the scenarios.
- The "test interface" is data, not code. A Go or TypeScript interface for the engineer to implement would
  put agent-written code inside a test, which GC-1 forbids. The generated JSON form gives the same forcing
  property without breaking GC-1 [my call].

**R2. Tests are black-box, and setup goes through the real APIs.**
> "test are blackbox and should know nothing about the database. they should only be using the contract
> models/inputs/outputs to test and validate against. u never seed db with sql, u seed db by setup func that
> uses the real apis to get the app in the state needed to test against"

How this spec reads R2:
- Every seeding path is deleted: `seedResource`, `ResourceSeed` and all three of its variants (postgres,
  github, gitRepo), along with any SQL or fixture loading.
- A precondition is reached only by setup steps that call real contract operations on the component's
  public surface (§5.3). Outputs are threaded between steps by typed references.
- Assertions are made only on contract outputs and on contract reads. For a browser surface, the published
  UI-design elements count as its contract outputs.

**R3. Activity diagrams show sequencing only.**
> "activity diagrams should not include observed values, inputs/outputs etc. that is the job of the test
> engineer, not the architect. activity diagrams show the sequencing of steps & calls, while the test
> plan/implementation works out the details of the inputs/outputs/observed values"

How this spec reads R3:
- A diagram keeps actors and lanes, actions, calls (through the dynamic views), decisions and guards, and
  structural events: start, end, time and accept events, and a *reply* to an actor.
- All data detail leaves the diagram: `objectNode`, `inState`, the anchored-note hints, and every typed or
  labelled observable.
- "The path ends in a reply to the actor" is sequencing, so it stays. "The reply carries value X" now
  belongs to the test engineer.

---

## 1. Intent

Make the test-plan step (stp) a step that **cannot fail for structural reasons**. To get there:
- the platform derives everything that follows from the design: scenarios, steps, operations, the bindings
  they need, what must be observed, what must be set up, and who runs each step;
- the platform proves at design time that a correct plan *can* exist;
- the engineer supplies only what derivation cannot know, which is the values and the choices among
  platform-computed legal options;
- one engine with one predicate per concept checks the result, so the design gate, the plan gate and the
  test generator cannot disagree.

The engineer becomes a blind author of values, as R5 of the testing doctrine intends, and stops building
structure. The architect becomes the author of sequencing only. The rule set shrinks from about 45 ids to
6 plan-facing families, and a CI suite proves that those families can all be satisfied together.

---

## 2. Goals, non-goals, anti-goals

### Goals

- **G1.** Every stp passes on task attempt 1, and no stp halts on the next todomvc paid run (§13).
- **G2.** No plan rule can be violated by structure. Coverage, step count, operation names, parameter
  names, principal keys, reference paths and probe-able operations are all given by the form, so they
  cannot be represented wrongly.
- **G3.** Every plan obligation is checked twice by **the same code**. At design time the check is
  existential (∃: at least one legal discharge exists). At plan time it is universal (∀: the chosen
  discharge holds). Twins with their own predicates are deleted.
- **G4.** Every finding names an **owner** and at least one typed **remedy**. A finding the plan cannot fix
  routes upstream instead of ending the run as `noProgress`.
- **G5.** Black-box tests only (R2): no seeding, setup through the public surface, assertions on contract
  outputs and reads.
- **G6.** Sequencing-only diagrams (R3), with a mechanical migration for every existing project.
- **G7.** The rules are provably jointly satisfiable: a witness plan exists for every fixture that passes
  the design gates, and every remedy, applied mechanically, clears its finding without raising another
  family's (§12).

### Non-goals

- No change to scenario *enumeration*: elementary paths, loops unrolled once, fork/join serialisation, and
  Amendment A's projection all stay (DCT §2.3–2.4, §11).
- No change to the UI dialect (role/name targets, observables) or to the UI-design record. Only where the
  plan points into them changes.
- No change to the acceptance doctrine of FPC W1 (`ForAcceptance`, the residual, M-ACCEPT). The acceptance
  plan adopts the same form-and-fill mechanism (§5.12).
- No new Manager or Engine in archistrator's own architecture. The new package is a platform library
  (§5.1).
- No change to the review gates themselves (`stpReview` stays a review task).

### Anti-goals (things this design must never do)

- **A1.** The engineer must never choose or edit a scenario, a step, a step operation or the step order.
- **A2.** No agent-written code runs inside a test. That covers hooks, implemented interfaces and helper
  scripts (GC-1).
- **A3.** A test must never touch a store or a substrate directly: no SQL, no fixture load, no reading of
  ResourceAccess tables, no git or GitHub double seeding (R2).
- **A4.** The diagram must never carry a value, a payload, an object state or an expected output (R3).
- **A5.** Two predicates must never decide the same concept. Readability, blocking, minting, probe-ability
  and null-survival each have exactly one function (§5.2, §12 gate 2).
- **A6.** A plan-owned finding must never offer a remedy outside the plan's edit scope. This is a typed
  invariant, not a convention (§5.10).
- **A7.** No rule may read prose. Labels, notes and guards are rendered for humans; a rule or generator
  reads only typed fields (GC-3).

---

## 3. What changes at a glance

| Concern | Today | After |
|---|---|---|
| Who writes structure | The engineer writes bindings, steps, ops, args and refs as free JSON, often generated by Python in Bash (REVIEW §3a: 222 Python runs in 89 episodes) | The platform generates the **form**; the engineer writes a **fill** keyed by hole id |
| Expectation wire | `TestExpect.Result` is a JSON-encoded *string* (PLAT `framework-go/methodcheck/project.go:851-855`); 52 of 60 decode refusals | `Expect` is a sum: `Returns{json.RawMessage}` \| `Fails{Code}` \| `Succeeds{}` |
| Refs | String path with an untaught grammar (`[]` means the first element; REVIEW §1c) | A closed `RefTarget` catalog with typed `[]PathSeg`; the engineer picks by id |
| Setup | 4 arrange kinds including `seedResource` (`bindings.go:183-230`, `resourceseed.go:12-76`) | Setup calls through the component's **surface** (§5.3) plus two environment steps; seeding deleted |
| Observation source | Diagram `objectNode`/`sendSignal` labels attached by the A1 performer rule (`scenario/derive.go:297-381`) | Sequencing only: every write is observed by a surface read; every reply to the asker is observed at the surface (§5.4) |
| Vacuity | 4 predicates (c1, c2, c3, EXPECT-ZERO) plus a narrower twin (TP-OP-DISTINGUISHABLE) | One evaluator: `Kill` per operation, plus `Separate` per branch pair (§5.11) |
| Design-time prediction | Twins with their own predicates, silent when a peer is uncontracted (REVIEW §2c) | `Unsatisfiable` is the same obligation code, quantified ∃, over drawn ops before contracts exist |
| Dry run | None; agents record partial plans to probe the gate (52 writes) | `checkTestPlan` returns every finding, with no write |
| A design defect found at the stp | No route; the run ends `noProgress` (REVIEW §2e) | `reportPlanBlocker`, owner-routed, server-admitted (§9) |
| Diagram data | `objectNode`+`inState`, `note.anchor` → hints, `sendSignal` label as the expected output | Deleted; `sendSignal` is a payload-free reply event (§4) |

---

## 4. The diagram schema after the cut (R3)

### 4.1 What remains

An activity node after the cut:

```go
// ActivityNode (PLAT framework-go/methodcheck/project.go:258-284; APP projectstateaccess.go:5576-5588).
type ActivityNode struct {
    ID            string `json:"id"`
    Kind          string `json:"kind"`          // closed enum, below
    Label         string `json:"label"`         // rendered for humans; read by no rule except UC-START-NOT-ACTION's "is it empty"
    RoleName      string `json:"roleName"`      // the lane
    LinkedActorID string `json:"linkedActorId"` // who performs the node, or who receives a reply (sendSignal)
    DecidedBy     string `json:"decidedBy"`     // decision/switch only: who resolves the branch
}
```

Node kinds that remain, all of them sequencing:

| Kind | Meaning after the cut | Derivation role |
|---|---|---|
| `start`, `end`, `merge`, `fork`, `join`, `loop`, `goto`, `interruptEdge`, `swimLane` | Control structure | structural (unchanged) |
| `action` | A step. In an actor's lane it is the actor's act; otherwise the system's work, realized by the dynamic view's calls | input when actor-linked; calls from the dynamic view become stimuli (unchanged) |
| `decision`, `switch` | A branch point; guards on the outgoing `guardedFlow` edges name the condition | input when `decidedBy` is an actor; otherwise internal (unchanged) |
| `timeEvent`, `acceptEvent` | Entry events | input (unchanged) |
| `sendSignal` | **A reply**: the system tells the linked actor something here. It carries **no payload**. The label names the event ("confirm the todo was added"), never its content | **Reply** (new, §4.3) |
| `note` | A human comment. Free prose | **Nothing.** Never derived, never read by a rule |

Edges are unchanged: `controlFlow` and `guardedFlow` with a `guard` string. A guard is a branch
*condition*, which is sequencing, so it stays. Only its rendering reads it.

### 4.2 What is removed

| Removed | Where it lives today | Why it goes |
|---|---|---|
| `objectNode` kind | `project.go:97-106` (`kindObjectNode`); APP `projectstateaccess.go:8632` enum; DCT §2.2 table | It states an object *in a state*, which is an observed value |
| `inState` field | `project.go:279-283`; APP `projectstateaccess.go:5586`, shape check `requireIOKindShape` at `:7779-7787` | It is the observed value itself |
| `anchor` field and anchored-note hints | `project.go:283`; `scenario/derive.go:620-631` `hintsByAnchor`; `Outcome.Hints` | Hints were prose detail fed to the test engineer from the architect's diagram; the engineer now gets detail from the contract, the SRS and the glossary instead (§10.1) |
| The "inferred output" (an action whose step calls an actor or leaves the component graph) | `scenario/classify.go:57-77` `classifyAction`, `callsOutward`; `derive.go:646-653` `outputOf` | Its only content was the node's label offered as an expected output. The calls themselves remain stimuli of their callees |

The codec refuses `objectNode`, `inState` and `anchor` as unknown kind or unknown fields. There is no
tolerant decode and no compatibility shim (memory: "break freely"); migration is a one-shot rewrite (§11).

### 4.3 The scenario after the cut

`scenario.Scenario` (PLAT `framework-go/scenario/scenario.go:6-83`) loses every data-bearing field and gains
a sequencing-only `Reply`:

```go
type Scenario struct {
    ID      string     `json:"id"`
    UseCase string     `json:"useCase"`
    Title   string     `json:"title"`
    Path    []string   `json:"path"`
    Guards  []Guard    `json:"guards"`
    Stimuli []Stimulus `json:"stimuli"`
    // removed: Preconditions Outcome
}

type Stimulus struct {
    Seq   int     `json:"seq"`
    Node  string  `json:"node"`
    Input InputEv `json:"input"`
    // Replies are the sendSignal nodes addressed to this stimulus's asking actor (Input.Actor) that the path
    // reaches before the next actor-originated stimulus. Set only on actor-originated stimuli; zeroed by
    // ForComponentAs for a non-Client projection (as ActorOutcome is today, derive.go:693-706).
    Replies []Reply `json:"replies"`
    // removed: embedded Outcome{ExpectedOutputs, ExpectedStates, Hints}, ActorOutcome
}

// Reply is a sequencing fact: the system tells actor To something at Node. What it tells is the test
// engineer's to state.
type Reply struct {
    Node      string `json:"node"`
    To        string `json:"to"`        // the actor id (LinkedActorID)
    Lane      string `json:"lane"`      // RoleName as drawn; UC-OUTCOME-AT-ASKING-SURFACE reads it
    Immediate bool   `json:"immediate"` // no component call lies between the asking stimulus and this reply (derive.go:347-365 logic, unchanged)
}
```

The derivation changes:
- `classify` (`classify.go:22-43`) keeps `classInput` and `classStructural`. `classOutput` survives only
  for `sendSignal`, renamed `classReply`. `classState` and `classHint` are deleted, and `classInternal`
  absorbs the old inferred-output actions.
- `observe`, `observeOutput` and `observeState` (`derive.go:332-381`) collapse into one `observeReply`:
  attach the reply to the actor stimuli of the nearest actor-originated stimulus (`actorStimuli`,
  `derive.go:284-295`), with `Immediate` computed as today.
- The **A1 performer rule** (`cur()`, `derive.go:297-315`) is **deleted**. It existed only to attach
  diagram observations to a component stimulus, and nothing attaches to an Engine, ResourceAccess or
  Utility stimulus any more. Their observation duties come from the contract (§5.4). This removes the whole
  ISS-044-1 class, where a Manager's reply outputs were attributed to the `Publish` stimulus
  (REVIEW §4c, RUN-044).
- `ForAcceptance` (`scenario/acceptance.go:21, 51-53, 218`) reads `Replies` where it read `ActorOutcome`.
  The residual reason `LaterOutcome` becomes "a reply to an actor who did not make the stimulus",
  computed from `Reply.To` against `Input.Actor`.

### 4.4 The use-case rules after the cut

| Rule (PLAT file:line) | Fate | New predicate |
|---|---|---|
| UC-PATH-OUTCOME (`rules_uc_path.go:197-211`) | **Kept, narrowed** | Every path with an actor-classified node has a `sendSignal` after the first one. `objectNode` no longer counts, because it no longer exists |
| UC-PATH-OUTCOME-DISTINCT (`rules_uc_path.go:222-289`) | **Deleted from the diagram rules.** Its intent moves to the plan as DISC `Separate` (§5.11) and to the design as DISC-∃ | It judged distinctness by *node identity* as a proxy for *value*. Under R3 the value is the engineer's, so distinctness is checked where the values are |
| UC-OUTCOME-TO-ASKER (`rules_uc_path.go:339-405`) | **Kept, narrowed** | Some `sendSignal` after the first actor node is addressed to the asker or to nobody |
| UC-OUTCOME-AT-ASKING-SURFACE (`rules_uc_path.go:407-505`) | **Kept, narrowed** | Clause 2 only: a `sendSignal` linked to the asking actor, unlaned or drawn in the asking Client's or the actor's lane. Clause 1 (an `objectNode` after a call back into the Client, or drawn in its lane; `outcomeAt` `:460-469`, `laneIsSurface` `:472-480`) is deleted with `objectNode` |
| UC-ACTOR-UNSERVED (`rules_uc_door.go:183-256`) | **Kept, narrowed** | The outcome half becomes "a `sendSignal` linked to the actor". The "`objectNode` in its lane" alternative (`outcomeShownTo`, `:202-212`) is deleted |
| UC-IO-KINDS (`rules_usecase_io.go:65-85`) | **Kept, narrowed** | Only "a `sendSignal` names a declared receiving actor" remains. The `objectNode`/`inState` and `note.anchor` clauses go to the codec, which refuses those kinds and fields |
| UC-ACTOR-DOOR, UC-LANE-RESOLVES, UC-START-NOT-ACTION, UC-NO-IO, UC-START-REDUNDANT, UC-ACTDIAG, UC-ACT-PRESENT, UC-GUARD-LABEL, UC-NODE-UNIQUE, UC-VARIATION-REF, CC-DECIDED-BY, CC-DECIDED-BY-ACTOR-STEP | **Unchanged** | They already read sequencing only. `isActorNodeOf` (`rules_uc_path.go:178-184`) drops `kindObjectNode` from its exclusion list |
| CC-COVERAGE | **Kept** | Its "no step on an `objectNode`" clause (comment at `rules_uc_path.go:33-38`) disappears with the kind |
| SCN-UNADDRESSED, SCN-ACTOR-PATH-CLIENT | **Unchanged** | Pure sequencing: a stimulus resolves to an op, and an actor path reaches a contracted Client |

The coverage table that the core-use-cases critique reads (`getUseCaseCoverage`; APP
`server/cmd/aiarch-state-mcp/scenarioverbs.go:86`, `PathCoverage.OutcomeNodes` at
`projectstateaccess.go:12848-12850`, built by `outcomeNodesOf` at `:13068-13090`) renames its column
**Outcomes the actor sees** to **Replies**. Each cell is "<reply label> → <actor>", with no state suffix.

### 4.5 What this reverses in DCT, and what replaces it

DCT §2.2 added three things "so authors state I/O intent directly". This spec removes two of them and
redefines the third:

| DCT §2.2 addition | Fate | Replacement |
|---|---|---|
| `objectNode` + `inState` → **expected state** (classification rule 3) | **Removed** | The `ObserveEffect` obligation: every stimulus on a writing operation must be followed by a read of the component's surface whose answer the engineer states (§5.4). The state is now *the engineer's expectation over a contract read*, not the architect's drawing |
| `note.anchor` → **hints** (rule 4) | **Removed** | The form shows the engineer the use case, the path (lanes, actions, guards, replies), the contract (schemas and descriptions), the component's SRS and the glossary. Prose hints from the architect are no longer a channel |
| `sendSignal` → **output** (rule 2) | **Redefined** as a payload-free **reply** event | The `ObserveReply` obligation on a Client: what the actor is shown at that reply is the engineer's to state, as UI observations or the machine-client response |
| Rule 2's inference fallback (an action calling an actor or an external resource is an output) | **Removed** | The callee's stimulus carries the obligation through its contract |
| A1 performer attachment (DCT §11) | **Removed** | Contract-derived obligations per stimulus (§5.4) |

The rest of DCT §2 stands: classification rules 1, 5, 6, 7 and 8, the path enumeration, the projection
(`ForComponentAs`, `derive.go:676-706`) and the determinism guarantees.

---

## 5. Data model

### 5.1 Where it lives

The new package is **`framework-go/testplan`**. It imports `framework-go/scenario` and the `methodcheck`
Project mirror types. Because `methodcheck` must not import it (that would make a cycle), the whole-document
validation that the write gates call moves one level up:

- `framework-go/validate.ProjectJSON(raw, opts) []Finding` = `methodcheck` findings (design) ∪ `testplan`
  findings (the design-time ∃ gates and the plan-time ∀ gates).
- APP `constructverbs.go:71-77` (`writeGateErrors`) and `putDraftModel` call it in place of
  `methodcheck.ValidateProjectJSON`.

The TP-* code in `methodcheck` (`rules_testplan*.go`, `bindings.go`, `resourceseed.go`) is deleted once the
families replace it (§14).

**The plan write gate is scoped [my call].** A `recordPhaseArtifact` of `testPlan[c]` is refused only by
findings located in plan `c` (hole loci) and by loadability. A design finding elsewhere in the document no
longer blocks a plan write; it is refused at its own record. This removes the latent cross-coupling of
REVIEW §1, where a twin that turns red on another component's contract blocked this plan.

### 5.2 One access predicate

```go
// Access is how a contract operation touches state. Exactly one function computes it, and the design gates,
// the plan gates, the form builder and testgen all call that function (§12 gate 2).
//
//sumtype:decl
type Access interface{ access() }

type Reads struct{ Blocking bool } // changes nothing; Blocking = it waits for something to happen (a long poll)
type Writes struct{}               // may change state

// AccessOf answers for a declared op from its contract (ContractOperation.ReadOnly plus the new Blocking
// flag) and for a drawn-but-uncontracted op from its name and layer (OperationReadOnly, readonly.go:12-44,
// plus the pollingVerbs, rules_testplan_probes.go:156-171). Source says which.
func AccessOf(p methodcheck.Project, component, op string) (Access, Source)
```

- `ContractOperation` (`project.go:736-744`) gains `Blocking bool json:"blocking"`. The name list
  `pollingOperation` stays only as the *drawn* classifier. A contracted op is blocking only if its contract
  says so.
- `probeable` and `probeableOp` (`rules_testplan.go:341-345`) and `pollingOperation` are deleted as
  separate predicates.

`Mints(p, component) map[Def][]OpRef` is the one minting function. It is today's `mintedDefs`
(`rules_testplan_probes.go:736-755`) extended to return which ops mint each Def: a Writes op returns the Def
and takes no parameter of it.

### 5.3 The surface: what a test may call (R2)

```go
// Surface is every operation a test of contract c may call, for setup (Writes, and Reads to fetch an id)
// and for observation (non-blocking Reads):
//   - the operations of c itself;
//   - the operations of every component IN c's LAYER whose drawn call chains reach a Resource that c's
//     drawn call chains reach (the peers that share c's state);
//   - for a browser surface, whose own contract is UI actions: its machine-client siblings over the same
//     Manager (CLIENT-MACHINE-MIRROR guarantees they mirror the Manager).
// Never a component in another layer, never a Resource, never a substrate.
type SurfaceOp struct {
    Component string
    Op        string
    Access    Access
    Declared  bool // false: drawn, uncontracted peer (design-time only)
    Authorizes bool // the callee is a Manager or a Client, so a call carries a principal
}
func Surface(p methodcheck.Project, contractKey string) []SurfaceOp
```

**[my call]** I read R2's "real apis … public surface" as *the component's own layer*. A Manager's test sets
up through Managers that share its state, and a Client's test through Clients. A call into a lower layer
(a Manager test arranging through the ResourceAccess) is knowledge of the component's internals, which R2's
black-box principle forbids. The same-layer peers are allowed because the use cases legitimately cross
Managers: "approve a request" needs a request that another Manager's use case created. This is the one
interpretation in the spec that costs migration. 306 of the 371 todomvc arranges are Manager or Client plans
calling `todoListAccess` (§11.3).

### 5.4 Obligations

An obligation is one thing a component's plan must prove. All of them are derived from (projected
scenarios, contract, System, UI design). None reads a label or a note.

```go
// Obligation is sealed; every switch over it is exhaustive (gochecksumtype, GC-2).
//
//sumtype:decl
type Obligation interface {
    obligation()
    Family() Family
}

type StepRef struct {
    Scenario string
    Seq      int
}

// ObserveEffect (OBS): a stimulus on a Writes operation of a stateful component (anything but an Engine)
// is followed by a non-blocking Reads operation of the surface, whose answer the engineer states and which
// must differ from its answer before the step (the generated differential).
type ObserveEffect struct{ At StepRef }

// ObserveReply (OBS): on a Client projection, an actor-originated stimulus whose Replies are non-empty.
// What the actor is shown is asserted at the surface that asked.
type ObserveReply struct {
    At      StepRef
    Reply   scenario.Reply
    Surface SurfaceKind // Browser | Machine
}

// Precondition (PRE): a step's parameter is a Def that the component mints (Mints), and no earlier step of
// the scenario mints it. The parameter's value is then the minted id; the engineer does not write it.
// Recursive: the minting call's own parameters can raise further Preconditions.
type Precondition struct {
    At    StepRef // or a SetupRef for a nested mint
    Param string
    Def   string
}

// RunAs (RUNAS): an originating actor (scenario.InputEv.Actor) of a projected stimulus on a component that
// authorizes its caller needs a principal. Agent=true when the actor is an agent (isAgentActor), which then
// needs a delegator.
type RunAs struct {
    Actor string
    Agent bool
}

// Kill (DISC): every operation the plan stimulates is killed by some assertion in the plan (§5.11).
type Kill struct{ Op string }

// Separate (DISC): two projected scenarios of one use case that a component-decided decision separates,
// and whose projected op sequences are equal, assert differently at or after the separating step (§5.11).
type Separate struct {
    A, B     string
    Decision string
    From     int // the separating step's seq
}

func Obligations(p methodcheck.Project, contractKey string) ([]Obligation, error)
```

Steps and their inputs are not obligations. They are the **skeleton**, given and fixed. Each projected
stimulus is one step with a fixed `Seq` and a fixed `Op`, and each step has one input hole per parameter and
one `Expect` hole.

### 5.5 Discharges

Each obligation has a **closed, ordered** set of legal discharges, computed by exactly one constructor per
obligation kind.

```go
//sumtype:decl
type Discharge interface{ discharge() }

// For ObserveEffect: a non-blocking Reads op of Surface, excluding the step's own op called with the
// step's own inputs (the old TP-PROBE-SELF, now enforced on the fill). Ordered own contract first.
type ProbeVia struct{ Component, Op string }

// For ObserveReply on a Browser surface: UI observables over UI-design elements on the asking screen.
type UIObserve struct{}

// For ObserveReply on a Machine surface: the reply IS the response; the step's Expect must be Returns or
// Fails (never Succeeds, unless the call mints its whole response: erratum RUN-047, §5.6). No extra hole.
type ResponseIsReply struct{}

// For Precondition: a Writes op of Surface whose result carries Def at Path.
type MintBySetup struct {
    Component, Op string
    Path          []PathSeg
}

// For RunAs: a principal record.
type PrincipalFor struct{}
```

`Kill` and `Separate` have no discharge *choice*. They are discharged by evaluating the plan's own
assertions (§5.11), and their ∃ form is a property of the contract.

**HarnessCapabilities** is a typed platform table: which components have a fault seam, whether clock
control exists, and the browser entry route per surface. The discharge constructors consult it, so a
discharge the harness cannot execute is never offered. With seeding gone, the table has no seed kinds.

### 5.6 Holes and fills

```go
// HoleID is canonical and derived; its grammar is fixed and rendered by one function:
//   <scenario>/s<seq>/in/<param>        a step input
//   <scenario>/s<seq>/expect            a step's own outcome
//   <scenario>/s<seq>/effect            an ObserveEffect choice
//   <scenario>/s<seq>/reply/<node>      an ObserveReply
//   <scenario>/s<seq>/act               a browser step's UI actions
//   <scenario>/pre/s<seq>/<param>       a Precondition choice (nested mints append /pre/<param>)
//   <scenario>/setup                    the free setup list
//   <scenario>/env                      the environment list
//   principal/<actor>                   a RunAs
//   subjects                            the extra-subjects map
type HoleID string

type Hole struct {
    ID         HoleID
    Kind       HoleKind        // closed enum, mirrors the Fill variants it accepts
    Accepts    []FillKind      // e.g. an input hole: Literal | Ref (| Omit when the param is a pointer)
    Schema     json.RawMessage // a value hole: the param or result schema with $defs inlined
    Options    []Option        // a choice hole: closed and ordered
    RefTargets []RefTarget     // an input hole: the closed catalog of earlier results whose schema fits
    Teach      string          // one line, generated from the accepted Fill variants' doc comments (§12 gate 3)
}

type Option struct {
    ID        OptionID  // "probe:todoListAccess.RecallList", "mint:listManager.CreateList#/listId"
    Discharge Discharge
    Holes     []Hole    // the option's own holes: the probe's inputs and expect, the mint call's inputs and as
}

type RefTarget struct {
    ID     RefTargetID // canonical, e.g. "s2.result.todos[0].id", "setup1.result.id"
    From   RefSource
    Path   []PathSeg
    Schema json.RawMessage
}

//sumtype:decl
type RefSource interface{ refSource() }
type StepResult struct{ Seq int }
type SetupResult struct{ Index int }
type ProbeResult struct{ Seq, N int }
type PlanLiteral struct{ Component, Scenario string; Hole HoleID } // acceptance plan only (replaces PlanRef)

//sumtype:decl
type PathSeg interface{ pathSeg() }
type Member struct{ Name string }
type Index struct{ N int } // explicit; the "[] means first" convention ends (emit_go.go:955-994)
```

The fill:

```go
// Fill is one answer to one hole. Wire form {"kind": "<variant>", ...}, strict decode, unknown kind refused (GC-2).
//
//sumtype:decl
type Fill interface{ fill() }

type Literal struct{ JSON json.RawMessage } // validated against Hole.Schema with full JSON Schema
type Ref struct{ Target RefTargetID }       // must be one of Hole.RefTargets
type Omit struct{}                          // a pointer (optional) parameter only

// The typed expect: the sum the review asked for (REVIEW §5, step 1a). Raw JSON, never a JSON-in-a-string.
type Returns struct{ Value json.RawMessage } // a subset of the result; non-empty; schema-valid; never a minted part
type Fails struct{ Code string }             // only on an op with Error; Code from the contract's error model when declared
type Succeeds struct{}                       // on an op with no result, on an op whose result is wholly a Def it mints, or on a setup call
```

**Erratum (RUN-047, revised after review): minted ids.** A minted id is a string id `$def` (`isIDSchema`,
type string, no const) that a write of the contract mints (`mintedBy`, `mintedIDs`). No design can know one
before the call, so no literal states it:
- an input whose parameter is a minted id (`mintedInput`) takes a `Ref` only (`Hole.Minted: ["value"]`),
  with one exception: a step expected to `Fails` may state a literal id at its own such input, one no step
  minted (`"absent-1"`), to reach a not-found refusal. A probe parameter that the step's own Precondition
  mints is fixed to that mint (`Option.Fixed`, no hole). Known limit: an id a Precondition fixes on a
  scenario's first stimulus has no input hole either, so "the first step on an unknown id → NotFound" is not
  reachable there (not built; the not-found refusal is planned only at an id the step takes as an input);
- an expect hole names the minted ids of its call's result (`Hole.Minted`: `result`, `result.id`,
  `result.todos[0].id`), and a `Returns` never states one. An array matches element by element, its length
  exact, so each element leaves the id out. Check refuses a literal at either (`VALUE/minted`, plan-owned);
- an op whose result is wholly minted is expected as `Succeeds` (or `Fails`), never `Returns`, on a machine
  reply too, and a later step refs the result (`s<n>.result`). A number id is never refused; an op minting
  one also offers `Succeeds`;
- its kill: an effect probe that reads with ids the step did not mint is a differential (k3); one keyed by
  the id the step mints (its own-result refs only on minted-id parameters) has no before-state and kills
  only by **k3′**: its `Returns` states, at an answer member of the same identity as a step parameter
  (`Option.Echoes`: the same `$def`, or an inline member of the parameter's name and schema), the literal
  the step wrote there, a non-zero scalar (string, number, true) no setup call or earlier step of the
  scenario also wrote. The null cannot answer it from fresh state. DISC, DISC-E (`probeKills`), the
  witness and testgen agree on it (static and runtime, testgen
  `TestDiscriminate_K3PrimeKillsAMintingOpAtRuntime`);
- k1 is honest (review round 4): a declared error says an op *can* fail, not that a scenario of it does.
  A step can honestly be expected to `Fails` only for one of three causes (`failCauseAt`): a decision the
  subject can affect splits its path at the step (a Separate pair's `From`: one side refuses); it takes a
  minted id as an input it can be given unminted (the not-found literal above); or the env offers a
  `failNext` on a call it makes, which no earlier step of the scenario makes. DISC-E (`killable`, and
  `DISC-E/no-outcome` for a step that could state nothing else), the witness (it writes exactly that `Fails`
  and arranges its cause: the absent id, or the `failNext` in the env) and the plan's DISC/kill remedies (a
  `Fails` is offered only there, said with its cause) read that one predicate. An op that declares an error
  and has none of the three on any step is DISC-E/no-kill unless a Returns, a probe or a reply kills it;
- a design that leaves such an op no honest kill is DISC-E/no-kill at design (remedy: a read that carries a
  value the step writes; when the read's answer already echoes a parameter under another name, one `$def`
  for the parameter and that member; or typing an echoed input with the result's `$def`). What gate 1 then
  guarantees, over the kits, the own snapshot, every recorded run fixture and todomvc: every contract
  `Unsatisfiable` admits has a witness that passes Check with every owed Kill killed, and that states no
  minted id, no write-back at a member of another identity and no `Fails` on a path that succeeds. It does
  not guarantee every assertion is the system's truth: the witness's synthetic values separate pairs only as
  far as its variants vary, and a plan's own `Fails` is still credited as k1 wherever it is written (Check
  steers by its remedies, it does not refuse one). An input object that embeds a minted id (a member of a literal) is not yet refused: the
  fill grammar has no ref inside a literal.

```go
type Choose struct {
    Option OptionID
    Holes  map[HoleID]Fill // the chosen option's own holes, all filled
}

type Principal struct {
    Subject    string
    Roles      []string
    OnBehalfOf string   // required iff the actor is an agent
    Intents    []string // only with OnBehalfOf
}

type UIActions struct{ Items []methodcheck.UIAction }          // ≥1; targets are UI-design element ids of the step's screen
type UIObservations struct{ Items []methodcheck.UIObservable } // ≥1; targets are UI-design element ids
type Setup struct{ Calls []SetupCall }                         // §5.7
type Env struct{ Steps []EnvStep }                             // §5.7
type Subjects struct{ Extra map[string]ExtraSubject }          // other identities of an actor role (e.g. "another member")
type ExtraSubject struct {
    Actor   string
    Subject string
    Roles   []string
}
```

Because a Precondition fixes the value of its parameter (the input becomes a generated `Ref` to the mint's
result path), **there is no input hole for that parameter**. That is how "one hole per required value or
choice" holds.

### 5.7 The setup-step model (R2)

```go
// SetupCall is one real contract call made before the first step, through Surface(c). Free setup calls
// run first, in order; then the Precondition mints run in obligation order. A mint's inputs may Ref a free
// setup result; a free setup call may Ref only an earlier free setup result.
type SetupCall struct {
    Op     OptionID         // "setup:<component>.<Op>", one of Surface(c) (Writes, or Reads to fetch an id)
    As     string           // a principal key or an extra-subject key; required iff the callee Authorizes, else empty
    Inputs map[HoleID]Fill  // Literal | Ref | Omit, keyed by the catalog option's input hole id (setup/in/<param>), all present (erratum RUN-047)
    Expect Fill             // Succeeds | Returns. Never Fails: a setup call that fails sets nothing up
}

// EnvStep changes the test's environment, never its stored state.
//
//sumtype:decl
type EnvStep interface{ envStep() }

type AdvanceClock struct{ Duration string } // offered only when HarnessCapabilities.Clock

// FailNext makes the next call of a component the subject calls (drawn), on an op with Error, fail with
// Code. Offered only where HarnessCapabilities has a fault seam. Never on the subject itself, never on an
// Engine. It is how a component-decided error branch is reached without touching state.
type FailNext struct{ Component, Op, Code string }
```

Execution semantics, fixed in the generator [my call]:
- **Setup calls and probes run against the real constructor, never the nulled subject.** Probes already
  work this way (`framework-go-app-generator/testgen/emit_null.go:26-31`); setup calls now do too. Setup is
  therefore authentic under `-discriminate`, and the old reason for TP-HOOK's arrange restriction (an
  arrange that performs the step's effect hides a null) is handled by DISC and the mandatory differential
  (§5.11).
- **The environment is reset between scenarios** (`scenariohost/postgresreset.go`, `gitreset.go`). Isolation
  stays; it is not seeding.
- **`Before` is deleted** (`emit_steps.go:28-33, 84-86`). The differential is mandatory on every probe that
  can be read before the step. A probe whose inputs reference the step's own result cannot be read before
  the step. It is not differenced, and its existence-after is itself the kill (§5.11 k3).

Reaching a guarded branch is a matter of values. "The list is empty" against "the list has items" is reached
by the free `Setup` list and `Env`, which the engineer composes from the closed op catalog. The engineer
never chooses *which* branch a scenario takes. The scenario fixes it, and the form shows its guards.

### 5.8 The generated engineer artifact: the plan form

**What it is.** `PlanForm` is a per-contract, platform-generated, typed document. It is rendered for the
engineer, and it is also emitted as a closed JSON Schema (`additionalProperties: false` everywhere), so the
fill can be checked structurally by any validator and by the engineer before writing.

```go
type PlanForm struct {
    Contract   string
    Digest     string          // sha256 of the canonical form; the fill stores it (§5.9)
    Context    FormContext     // what the engineer reads values from: the contract ($defs, op descriptions),
                               // the component's SRS (.phaseArtifacts.srs[c]), the glossary, the use cases' names
    Principals []Hole          // one RunAs hole per originating actor
    Subjects   Hole            // the extra-subjects map
    Scenarios  []ScenarioForm  // one per projected scenario, in id order
}

type ScenarioForm struct {
    ID     string
    Title  string
    Guards []scenario.Guard
    Path   []PathNodeView // lanes, actions, decisions with the guard taken, replies (with Immediate), the step markers; rendered
    Setup  Hole           // Setup list hole
    Env    Hole           // Env list hole
    Pre    []Hole         // Precondition choice holes
    Steps  []StepForm
    Skip   *DerivedSkip   // set by the platform, never by the engineer (§8)
}

type StepForm struct {
    Seq       int
    Op        string
    Access    Access
    Inputs    []Hole // one per parameter not fixed by a Precondition (browser: one Act hole)
    Expect    Hole
    Effect    *Hole  // present iff ObserveEffect
    Replies   []Hole // one per ObserveReply on a Browser surface; ResponseIsReply adds no hole
}

func Form(p methodcheck.Project, contractKey string) (PlanForm, error)
func FormSchema(f PlanForm) json.RawMessage
```

**How it is generated.**
1. `scenario.DeriveReport` builds the scenarios, and `ForComponentAs` projects them onto the contract
   (unchanged machinery).
2. `Obligations` derives the obligation list.
3. The discharge constructors compute each obligation's options from `Surface`, `AccessOf`, `Mints`, the UI
   design and `HarnessCapabilities`.
4. Holes are laid out by the canonical HoleID grammar, and each hole gets its schema, its ref targets and
   its teaching line.

The form is a **pure function of committed state**. It is never stored (render-on-read, like every other
derived view).

**How it is filled.**
- The engineer calls `getTestPlanForm(contract)`. It returns the form, with the path rendered and the
  context attached.
- The engineer writes a `PlanFill`: a map from HoleID to Fill, plus principals and subjects.
- The engineer calls `checkTestPlan(contract, fill, partial)` as often as needed. It writes nothing and
  returns every finding at once, grouped by hole. With `partial: true`, missing holes are summarized in one
  line instead of a finding each, so a large component can be filled scenario by scenario.
- The engineer calls `recordPhaseArtifact` once the check is clean.

**How it is admitted.** `checkTestPlan` and the `recordPhaseArtifact` gate are the **same function**,
`testplan.Check(p, contract, fill)`. It runs these phases in order, and every phase reports all of its
findings:

1. **Decode.** Strict sum types; an unknown kind or field is refused, with the kind list.
2. **STALE.** `fill.FormDigest == Form(p).Digest`. On a mismatch, re-derive and diff the hole ids. A hole
   in the fill but not in the form is STALE-EXTRA, a Warning dropped on the next record. A hole in the form
   but not in the fill is STALE-MISSING, an Error owned by the plan.
3. **Shape.** Every hole is present (unless partial), no hole is extra, each fill kind is in
   `Hole.Accepts`, and each `Choose.Option` is in `Hole.Options`.
4. **VALUE.** Full JSON Schema validation of every `Literal` and `Returns`. `Returns` must be non-empty.
   A `Ref` target's schema must fit the hole. UI targets must resolve in the UI design with a role that
   fits the action (UID dialect). `Fails.Code` must be in the contract's error model when it declares one.
5. **OBS, PRE, RUNAS (∀).** Each chosen option is still legal, and its nested holes pass phases 3–4. A
   probe must not repeat the step's own op with the step's own inputs. An agent principal must carry
   `OnBehalfOf`.
6. **DISC.** `Kill` per op and `Separate` per pair (§5.11).
7. **Tier 1 emit.** `testgen.Lower` plus emit and typecheck of the generated test package, in memory
   (FPC W7 Tier 1), so a plan the generator cannot emit is refused at record.

### 5.9 The stored record

```go
// .phaseArtifacts.testPlan[<contractKey>] — replaces TestPlanRecord/ScenarioBinding/StepBinding/Probe/
// TestExpect/TestArg/ArrangeCall/SkipReason (project.go:788-855, bindings.go, resourceseed.go).
type TestPlanRecord struct {
    Contract   string                  `json:"contract"`
    FormDigest string                  `json:"formDigest"`
    Principals map[string]Principal    `json:"principals"` // keys are exactly the form's RunAs actors
    Subjects   map[string]ExtraSubject `json:"subjects"`
    Holes      map[HoleID]Fill         `json:"holes"`
    AuthoredAt string                  `json:"authoredAt,omitempty"`
}
```

APP regenerates its `contract.gen.go` types from the `$defs` (modelgen, `oneOf` + `discriminator: kind`,
GC-2). The webApp's test-plan renderers (`ScenarioBrowser.tsx`, `scenarioPresentation.ts`) render
`Lower(form, fill)` (§8). The per-component flow diagrams stay; review aids are first-class.

### 5.10 Findings, owners, typed remedies

```go
type Finding struct {
    Family   Family // OBS | PRE | RUNAS | DISC | VALUE | STALE           (plan, ∀)
                    // OBS-E | PRE-E | RUNAS-E | DISC-E                     (design, ∃)
    Code     string // a sub-code, e.g. "OBS/no-reader", "VALUE/schema", "DISC/kill"
    At       Locus
    Owner    Owner
    Remedies []Remedy // ≥1
    Message  string
}

//sumtype:decl
type Locus interface{ locus() }
type HoleLocus struct{ Hole HoleID }
type ContractLocus struct{ Contract, Op string }
type ViewLocus struct{ UseCase, Node string }
type UseCaseLocus struct{ UseCase, Node string }

//sumtype:decl
type Owner interface{ owner() }
type ThisPlan struct{}
type DetailedDesign struct{ Component string } // a contract, possibly another component's
type Architecture struct{}
type UseCases struct{}
type Platform struct{ Capability string }      // a harness gap: never the agent's fault, never retried

//sumtype:decl
type Remedy interface{ remedy() }
type FillHole struct{ Hole HoleID; Constraint string }   // plan
type PickOption struct{ Hole HoleID; Options []OptionID } // plan
type AmendContract struct{ Contract, Op string; Change ContractChange }
type AmendView struct{ UseCase, Node string; Change ViewChange }
type AmendUseCase struct{ UseCase, Node string; Change UseCaseChange }
type PlatformGap struct{ Capability string }

//sumtype:decl
type ContractChange interface{ contractChange() }
type AddReadOp struct{ Over string }  // a non-blocking read over this state
type MarkNonBlocking struct{}
type AddMintOp struct{ Def string }
type AddWriterOp struct{ Over string }
type WidenResult struct{}             // the answer must be able to differ between branches
```

**Remedies are typed by owner** (A6). The constructors are:
- `planFinding(fam, hole, r PlanRemedy, more ...PlanRemedy)`, where `PlanRemedy` is the sub-sum
  `FillHole | PickOption`;
- `contractFinding(...)`, which takes `AmendContract`;
- `viewFinding(...)`, which takes `AmendView`;
- `useCaseFinding(...)`, which takes `AmendUseCase`;
- `platformFinding(...)`, which takes `PlatformGap`.

So a plan finding offering a contract change does not compile, and a finding with no remedy does not
compile. A plan-owned message can never again say "mark it readOnly in its contract" (REVIEW §3d).

Findings render into `methodcheck.Finding` with `RuleID = Family` (for example `OBS`) and the code in the
message. Waivers key on the family id.

### 5.11 DISC: one evaluator, per-op adequacy, plus branch separation

**Null semantics (static and runtime alike).** Null(O) replaces *the stimulus calls* of op O on the subject
with zero result, nil error and no effect. Setup calls and probes use the real constructor (§5.7).

**Kill(O)** holds iff some step k on O, in some scenario of the plan, has at least one *decidable* kill:

| | Kill | Why it is decidable |
|---|---|---|
| k1 | `Expect` is `Fails{…}` | The null returns a nil error |
| k2 | `Expect` is `Returns{v}` and `zeroResult(O)` does not satisfy v as a subset | `zeroResult` (`rules_testplan_probes.go:229`) is shared with testgen's comparator |
| k3 | Step k has an `Effect` probe (any `ProbeVia`) | The differential is mandatory, so under the null the after-state equals the before-state and the probe fails. A probe on the step's own result cannot be read, so it fails too |
| k4 | A browser step whose `Replies` observations include any observable that is not the gesture's own control state (Layer A, FPC W4) | The web null nulls the server op; only server-confirmed observations can fail |

An assertion that the evaluator cannot decide counts as **not** killing. The static gate is sound against
the runtime, so a plan it admits does not survive `TP-DISCRIMINATE`.

**Adequacy unit: the operation, across the component's whole plan** (REVIEW §5d, adopted). A legitimately
zero branch needs no contrived contrast:
- RUN-039's refusal (`{permitted:false}`) is killed by the scenario that expects `permitted:true`;
- RUN-043's empty list (`{active:0,total:0}`) is killed by any scenario with items.

**Separate(A, B, d)** holds iff the assertions at steps ≥ `From` differ between A and B as JSON values.
Assertions here are Returns values, Fails codes, probe expectations and UI observations. The pair is
defined as follows:
- A and B are projected scenarios of one use case;
- their paths agree up to decision d, which is decided by a component or left undecided;
- their projected op sequences are equal;
- `From` is the seq of the last projected step at or before d (the step whose answer the decision read), or
  the first step after d when there is none.

Separate is what UC-PATH-OUTCOME-DISTINCT and TP-OP-DISTINGUISHABLE both approximated. It now runs where
the values are.

**Runtime alignment.** `testgen -discriminate` (`cmd/testgen/discriminate.go:19-24`) changes its unit from
"each scenario under each of its stimulus ops" to "each op under the null, all scenarios stimulating it". A
survivor is an op that no scenario kills. `TP-BROKEN` and the vacuous differential are unchanged.

### 5.12 The acceptance plan

`AcceptancePlanRecord` (`project.go:773-786`) becomes the same `TestPlanRecord` shape, keyed `acceptance`.
Its form is built over the residual variants (`<scenario>@<client>`, `scenario.AcceptanceResidual`):
- shared steps offer a `PlanLiteral` ref target into the client plan's fill (this replaces `PlanRef`
  and ATP-REF);
- the browser actor is a RunAs choice hole (this replaces ATP-BROWSER);
- a probe's `as` is a principal-key choice (this replaces ATP-PROBE-AS);
- ATP-BOUND becomes unrepresentable.

---

## 6. The rule set after the change

The plan-facing rules become **6 families**: OBS, PRE, RUNAS, DISC, VALUE and STALE. Four existential
twins, OBS-E, PRE-E, RUNAS-E and DISC-E, run on the same code as their plan families. The design rules
that do not judge plans are re-prefixed `CONTRACT-*` and leave the `rule:tp` prefix check
(`APP reviewengine.go:1580-1595`).

| Old rule | Fate | Where it goes / how |
|---|---|---|
| TP-KEY | **Unrepresentable** | The record verb's key argument must be a `serviceContracts` key (verb-argument validation) |
| TP-BOUND | **Unrepresentable** | The form has one ScenarioForm per projected scenario; what remains is STALE-MISSING |
| TP-STEP, TP-STEP-OP | **Unrepresentable** | Steps are fixed in the form |
| TP-ARG-NAME | **Unrepresentable** | One input hole per parameter |
| TP-ARG-TYPE | **Merged → VALUE** | Full JSON Schema validation |
| TP-ARG-REF | **Unrepresentable + VALUE** | Closed RefTarget catalog with typed paths; VALUE checks schema fit |
| TP-EXPECT, TP-EXPECT-REQUIRED | **Merged → VALUE** | The `Expect` sum; `Returns` non-empty; `Fails` only on an op with Error |
| TP-EXPECT-ZERO (W) | **Merged → DISC** (Kill k2) | One evaluator |
| TP-STATE | **Merged → OBS** (ObserveEffect) | Re-based on "a write is observed", not on diagram `objectNode`s |
| TP-ACTOR-OBSERVED | **Merged → OBS** (ObserveReply) | Re-based on `Stimulus.Replies` |
| TP-PROBE, TP-PROBE-POLLING | **Merged → OBS** (option constructor) | Only non-blocking Reads of the Surface are offered |
| TP-PROBE-SELF | **Merged → OBS** (∀ on the fill) | The same op with the same inputs is refused |
| TP-FALSIFIABLE | **Merged → OBS** (constructor) | A Reads step has no ObserveEffect, so no probe hole exists |
| TP-HOOK (hook fields) | **Kept as decode** | The sum types have no hook field |
| TP-HOOK (arrange form) | **Deleted** | Setup runs on the real constructor; DISC and the differential own vacuity (§5.7) |
| TP-ARRANGE | **Merged → PRE** (Surface constructor + EnvStep legality); **seed half deleted** (R2) | |
| TP-PRINCIPAL, -RESOLVES, -DELEGATION | **Merged → RUNAS** | Keys are derived from `InputEv.Actor`; `OnBehalfOf` is required for agents |
| TP-NULL-SATISFIED (c1, c2, c3) | **Merged → DISC** (Kill) | One evaluator, per-op adequacy |
| TP-SKIP | **Deleted** | Skips are derived by the platform (§8); the engineer never skips |
| TP-UI-TARGET, TP-UI-ACTION | **Merged → VALUE** (+ form: the Act hole requires ≥1) | |
| TP-OP-OBSERVABLE | **Moved upstream → OBS-E** | Same code as OBS, ∃, at architecture and contract record |
| TP-OP-DISTINGUISHABLE | **Moved upstream → DISC-E** | Kill-∃ and Separate-∃ |
| SYS-LEAF-UNOBSERVED | **Moved → OBS-E** (deleted as a separate rule) | |
| SYS-RESOURCE-UNREAD | **Moved → OBS-E** (deleted as a separate rule) | OBS-E over drawn RA writes demands a same-layer non-blocking read on the same Resource, which is stronger |
| (none, RUN-042) | **New: PRE-E** | Mint chain exists and is acyclic; a stateful surface whose reads are asserted has a writer |
| (none) | **New: RUNAS-E** | Every actor-originated stimulus resolves an `Actor` |
| TP-OP-REACHED | **Kept, renamed CONTRACT-OP-REACHED** | |
| TP-CLIENT-CONTRACTED | **Kept, renamed CONTRACT-CLIENT** | |
| TP-LABEL-OP | **Kept, renamed CONTRACT-LABEL-OP** | |
| TP-CLIENT-OPS | **Kept, renamed CONTRACT-CLIENT-OPS** | |
| CLIENT-MACHINE-MIRROR | **Kept** | Also feeds Surface for browser setup |
| ATP-BOUND | **Unrepresentable** | Acceptance form |
| ATP-REF | **Unrepresentable + VALUE** | `PlanLiteral` ref targets |
| ATP-BROWSER, ATP-PROBE-AS | **Merged → RUNAS** | |
| TP-DISCRIMINATE (runtime) | **Kept, re-scoped per op** | §5.11 |
| TP-BROKEN (runtime) | **Kept** | |
| vacuous differential (runtime) | **Kept, mandatory**; `Before` deleted | |
| SCN-UNADDRESSED, SCN-ACTOR-PATH-CLIENT | **Kept** | Sequencing |
| UC-PATH-OUTCOME | **Kept, narrowed** (§4.4) | |
| UC-PATH-OUTCOME-DISTINCT | **Deleted → DISC Separate + DISC-E** | |
| UC-OUTCOME-TO-ASKER, UC-OUTCOME-AT-ASKING-SURFACE, UC-ACTOR-UNSERVED, UC-IO-KINDS | **Kept, narrowed** (§4.4) | |
| UC-ACTOR-DOOR, UC-LANE-RESOLVES, UC-START-NOT-ACTION, UC-NO-IO, UC-START-REDUNDANT, the other UC-*/CC-* rules | **Kept, unchanged** | |
| UID-ROUTE, -ROLE, -NAME, -ID-UNIQUE, -WITHIN | **Kept** | UI design; VALUE resolves targets against it |

**The existential gates, precisely** (each is `Unsatisfiable(p, scope)` over the obligation code):

| Gate | Fires when | Owner and remedy |
|---|---|---|
| OBS-E | A Writes op that some scenario stimulates, on a stateful component, has no non-blocking Reads op in its Surface (drawn or declared) | `DetailedDesign{c}`: `AddReadOp` / `MarkNonBlocking`; at architecture, `Architecture`: `AmendView` draw a read |
| OBS-E (reply) | A machine-client op that carries a Reply has neither a result nor an error | `DetailedDesign`: `WidenResult` |
| PRE-E | A Precondition has no mint option, or the mint chain is cyclic; or a stateful Surface has Reads that scenarios assert but no Writes | `DetailedDesign`: `AddMintOp` / `AddWriterOp` |
| RUNAS-E | An actor-originated stimulus has an empty `Actor` | `UseCases`: link the actor |
| DISC-E (kill) | An op admits no kill: a Reads op with no result, or a Writes op with no result, no error and no OBS option | `DetailedDesign`: `WidenResult` / `AddReadOp` |
| DISC-E (separate) | A Separate pair's step has no assertion able to differ: the result schema admits fewer than 2 values, there is no error, and there is no probe option | `DetailedDesign`: `WidenResult` |

Where the gates run:
- **at architecture record**, over drawn ops classified by name;
- **at every contract record**, over declared ops plus drawn ops for uncontracted peers. There is no "no
  prediction" escape (REVIEW §2c), because TP-OP-REACHED bounds a contract's ops by the drawn ops;
- **at UI-design record**, for browser replies.

---

## 7. The pipeline

```
 core use cases ─┐ (sequencing only: lanes, actions, decisions, guards, events, replies)
 system (views) ─┼─► architecture record ──► OBS-E/PRE-E/RUNAS-E/DISC-E over DRAWN ops
                 │
 contract[c] ────┴─► contract record ──────► same gates over DECLARED ops (+ drawn, uncontracted peers)
 uiDesign[s] ──────► UI design record ─────► OBS-E (browser replies)
                                  │
                                  ▼
   Obligations(p, c) ─► Form(p, c) ─────────► getTestPlanForm(c)   (pure, never stored)
                                  │
                                  ▼
   engineer fills holes ─► checkTestPlan(c, fill)   (Check, no write; loop until clean)
                                  │
                                  ▼
   recordPhaseArtifact(testPlan, c, fill) ─► Check + Tier 1 emit ─► write {formDigest, holes}
                                  │
                                  ▼
   stpReview ─► construction (independent) ─► integration:
        testgen: Lower(Form(p,c), fill) ─► emit Go / Playwright / REST / MCP scenarios + null switch
        gen-tests-check ─► scenario run ─► testgen -discriminate (per op) ─► TestRun recorded
```

Each arrow is one function, and the design, the plan and the generator all call `Obligations`.

---

## 8. How integration and test generation consume the fill

- **One lowering.** `testgen.Lower(form PlanForm, fill TestPlanRecord) (LoweredPlan, error)` turns the
  pair into the internal binding the emitters already walk. Stage 6 keeps the emitters
  (`emit_go.go`, `emit_playwright.go`, `emit_rest.go`, `emit_mcp.go`, `emit_acceptance*.go`), and only
  their input source changes from `planFor`/`bindSteps` (`testgen/testgen.go:307-358`) to `Lower`. testgen
  never decodes a fill itself.

```go
type LoweredPlan struct {
    Contract   string
    Principals map[string]methodcheck.TestPrincipal
    Scenarios  []LoweredScenario
}
type LoweredScenario struct {
    ID     string
    Env    []EnvStep
    Setup  []LoweredCall   // free setup, then mints, each with As, typed inputs and Expect
    Steps  []LoweredStep   // Op, Principal (by InputEv.Actor; one function shared with RUNAS, closing ISS-041-1)
    Skip   *DerivedSkip
}
type LoweredStep struct {
    Seq       int
    Op        string
    Principal string
    Inputs    []LoweredArg     // literal | ref(typed path)
    Expect    Fill             // Returns | Fails | Succeeds
    Probes    []LoweredProbe   // differential always on unless the probe reads this step's result
    UI        *LoweredUI       // actions + observations + Immediate flags (latency harness, FPC W4)
}
```

- **Browser entry.** The form emits a generated "open the entry screen" precondition for every browser
  scenario (`HarnessCapabilities.BrowserEntry`). This was emitter folklore before (ISS-040-1).
- **Derived skips.** A scenario whose lowered plan names a component, for setup or a probe, whose activity
  has not integrated is emitted as skipped, with the blocking activity named. The testing gate refuses a
  skip whose blocking activity has integrated. The engineer never writes a skip.
- **Integration agent.** It never edits the fill. A scenario that fails against the real subject
  (`TP-BROKEN`) and traces to a value is sent back to the stp through the existing route
  (`integration.sendsBackTo: stpReview`, `method-assets/lifecycles.json:59`) with the failing hole ids.
  `reportPlanDefect` names HoleIDs instead of free text.
- **Discrimination.** Per op (§5.11). Survivors name the op and the holes whose assertions were expected
  to kill it.
- **Tier 1 at record** runs the same `Lower` and emit, so integration can never meet a plan that the
  generator cannot emit.

---

## 9. The route back upstream from the stp

The design gates should make this route rare. It exists as defense in depth (REVIEW §5f, Q4 recommendation
adopted).

- **New verb `reportPlanBlocker(contract, fill, findingRefs, rationale)`**, construct mode, stp tasks only.
  The server re-runs `Check` and admits the report only if every named finding exists and **every** finding
  in the result has `Owner ≠ ThisPlan`. The report is pinned to the current committed state, as
  `reportUpstreamDefect` and `AdmitPlanDefects` (`projectstateaccess.go:6482`) are today. An agent cannot
  escape a plan-owned finding by calling it.
- **Routing, by owner.** The delivery Manager reads the owner, replacing `AttributeRule`'s
  latest-prerequisite guess (`projectstateaccess.go:13651`):

| Owner | Route |
|---|---|
| `DetailedDesign{c}` where c is this component | `stp.sendsBackTo: designReview`. New lifecycle edge in `lifecycles.json:57` (service) and `:79` (frontend). detailedDesign reopens with the typed remedies as review comments |
| `DetailedDesign{c'}` for another component | The scope-change rail reopens c's detailedDesign; this stp is parked (not failed) until c's designReview re-passes, then re-dispatched |
| `Architecture` / `UseCases` | `reportUpstreamDefect` semantics on the design rail (gate `systemReview` / `coreUseCasesReview`); the verb is registered for construct mode for this purpose (today it is draft-only, `tools.go:317`) |
| `Platform{cap}` | The task stops with failure cause `gate` / `platformGap` (FPC W7 typed causes); no attempt is consumed; a platform defect is filed |

---

## 10. Prompt and skill changes

All files are under PLAT `method-assets/assets/claude/`.

### 10.1 Test engineer

Files: `commands/service-test-plan.md`, `commands/frontend-test-plan.md`, `commands/acceptance-test-plan.md`,
`agents/test-engineer.md`, `skills/the-method-testing/SKILL.md`.

- **Delete:**
  - the 1,730-word Step 2 and its 19 rule-id citations;
  - the c1/c2/c3 essay;
  - the seed shapes;
  - the arrangeRef paragraph (written twice today);
  - the principal-key paragraph;
  - the skip instructions;
  - the three near-verbatim copies of the vacuity remedy (REVIEW §3).
- **New procedure, about 400 words, written once in the skill; the commands only point to it:**
  1. `getTestPlanForm(contract)`.
  2. For each scenario, read its title, guards and path to learn which branch it takes. Decide the state
     that makes the component take that branch, and build it with `Setup`/`Env` calls from the offered
     operations only. Never reach for storage: there is none to reach.
  3. Fill each hole. Each hole carries one teaching line generated from its accepted fill kinds.
  4. Take values from the contract's schemas and descriptions, the component's SRS, the glossary and the
     use case. Never from an implementation.
  5. Make the scenarios of a branch pair assert differently, and make each operation fail under a null
     somewhere in your plan (stated in plain words, without rule ids).
  6. `checkTestPlan` until clean, then `recordPhaseArtifact`.
  7. If every remaining finding names an owner other than this plan, call `reportPlanBlocker` and stop.
- **Remove Bash from the stp tool allowlist [my call].** With the structure given, there is nothing to
  script. Writing the fill as JSON is direct, and this also closes the implementation-peeking channel
  (REVIEW §3a: 99 direct `project.json` reads, 144 file writes).
- **Tool descriptions.** Replace `listComponentScenarios` ("expected outputs/states, hints",
  APP `tools.go:239-247`) with `getTestPlanForm`, and add `checkTestPlan` and `reportPlanBlocker`.

### 10.2 Architect

Files: `commands/system-draft.md`, `commands/system-critique.md`, `agents/system-architect.md`.

- `system-draft.md:25`: rewrite the UC-OUTCOME-AT-ASKING-SURFACE bullet to the reply clause only. Delete
  both `objectNode` alternatives.
- Teach the three ∃ gates as drawing duties. Each is one sentence:
  - "every state-changing call you draw needs a drawn non-blocking read of the same state in the same layer
    (OBS-E)";
  - "every id a use case acts on must be created by a call drawn in the same layer (PRE-E)";
  - "a component's decision on an answer needs an answer that can differ between branches (DISC-E)".
- Delete the SYS-LEAF-UNOBSERVED and SYS-RESOURCE-UNREAD teaching; OBS-E replaces both.

The senior developer's contract prompts (`commands/service-detailed-design.md`,
`skills/the-method-service-contract`) teach the new `blocking` flag and the same three gates at contract
granularity. They also say that findings arrive as typed `AmendContract` remedies.

### 10.3 Core-use-cases drafter, critic, and add-use-case

Files: `commands/core-use-cases-draft.md:19`, `commands/core-use-cases-critique.md:16-17, 34, 36`,
`skills/the-method-core-use-cases/SKILL.md:200, 225, 257, 283-287`, `commands/add-use-case.md`.

- **The doctrine sentence, added to the skill:** "A use-case diagram shows *who does what in what order*:
  lanes, acts, decisions with guards, events, and the moments the system replies to an actor. It never says
  what a reply contains, what an object's state is, or what a value is; the test engineer states those."
- Remove `objectNode`, `inState` and `anchor` from the node shape (`SKILL.md:200`) and from every rule
  explanation.
- `sendSignal` becomes "a reply to the linked actor". Its label is an event name, written as an imperative
  verb phrase, with no contents. The examples at `SKILL.md:225, 257` ("Customer is told who was assigned,
  or that the request was escalated") are rewritten as two replies, "tell the customer the assignment" and
  "tell the customer the escalation". Each branch still gets its own reply node, because UC-OUTCOME-TO-ASKER
  and the asking-surface rule judge sequencing per path. "One reply per branch" is no longer *required*
  (UC-PATH-OUTCOME-DISTINCT is deleted), but it stays the recommended drawing.
- Critique: the coverage column becomes **Replies**. The PM judges that each reply the customer's raw use
  case promises *exists, on the path, to the right actor*. It does not judge what the reply says. FPC W2's
  "timing qualifiers verbatim on the outcome node" is retired: `Immediate` derives from sequencing.

### 10.4 Pins and tests

- `method-assets/testplan_prompts_test.go:139-210` (`TestPrompts_CiteTheRulesThatEnforceThem`) is replaced
  by §12 gate 3, which says hole kinds are taught.
- `usecase_prompts_test.go` pins drop every `objectNode`, `inState` and `anchor` phrase, and add a negative
  pin: no use-case prompt mentions them.

---

## 11. Migration

One-shot, mechanical, with no compatibility decode. Archistrator's own project follows GC-5 and FPC ruling 8:
the schema must load, and the new family rules are Warnings under dated waivers until the scheduled
own-plan rebinding.

### 11.1 Diagrams: `testplan/migrate.StripObservations(project.json) project.json`

- Delete every `objectNode` node. Rewire each pair (in-edge, out-edge) as in → out. A guard on the in-edge
  is kept; a guard on the out-edge (an objectNode does not branch) is refused as malformed and reported.
  Delete edges into or out of the node.
- Delete every `inState` and `anchor` field. Notes stay as comments.
- Then re-run the UC rules and report every path that lost its only outcome (UC-PATH-OUTCOME), as a list
  for the use-case owner.
- Apply the same function to fixtures and archives. One function serves all of them.

| Target | Counts (measured today) | Expected fallout |
|---|---|---|
| APP `.aiarch/state/project.json` | 27 diagrams: 90 `objectNode` (all with `inState`), 38 anchored notes, 27 `sendSignal` | Paths whose only outcome was an `objectNode` now fire UC-PATH-OUTCOME. They are waived under the own-project ruling-8 waiver (expires 2026-12-31); the own use-case re-authoring adds a reply per such path |
| PLAT `framework-go-conformance/testdata/todomvc/project.json` | 12 diagrams: 0 `objectNode`, 0 anchors, 23 `sendSignal`, 7 notes | None for the diagrams |
| PLAT `framework-go/methodcheck/testdata/*.json`, `framework-go/scenario/testdata/*.json`, testgen/composegen/modelgen testdata (16 files carry `objectNode`) | | Fixtures regenerated by the stripper; tests whose subject *was* the objectNode clause are deleted with the clause |
| The 12 archived runs `archistrator-bench-scratch/archive/<run>/harvest/project.json` | | Read through the stripper by the witness harness only; never rewritten in place |
| webApp `src/components/usecase/{ActivityNode,ActivityFlow,UseCaseWalkthrough,nodeDims}.tsx/ts`, `src/contracts/{schema,types,wire,useCaseViews}.ts`, `construction/renderers/{ScenarioBrowser,scenarioPresentation}` | | `objectNode` rendering deleted; `sendSignal` rendered as a reply; codec regen |

### 11.2 Seeds (R2)

Delete:
- `framework-go/methodcheck/resourceseed.go` (all three variants);
- `SeedResource` in `bindings.go:225-230`;
- `scenariohost/arrange.go:159-243` (`SeedResource`, `seedPostgres`, `seedGitHub`, `seedGitRepo`) and its
  arrange-server route (`arrangeserver.go`);
- `testgen/emit_arrange.go:44, 197`;
- the `tsruntime` seed path;
- `composegen/emit_arrange_http.go` and the generated APP `server/cmd/server/arrange.gen.go` seed route;
- `framework-go-conformance/seedresource_test.go`;
- the prompt text.

Measured use today: **zero** `seedResource` arranges in APP's own plans and in the todomvc fixture. All
424 arranges are `contractCall`. No data migration is needed. Isolation resets (`postgresreset.go`,
`gitreset.go`) stay.

### 11.3 Plans: `testplan/migrate.ConvertPlan(old TestPlanRecord, form PlanForm) (fill, unfilled []HoleID)`

The conversion maps:
- inputs to input holes, by (scenario, seq, param);
- `Expect` to `Returns`/`Fails`/`Succeeds` (the string `result` is parsed);
- probes to `Effect` or `Reply` `Choose`, when the probe's op is an option;
- `contractCall` arranges on the Surface to `Setup` calls;
- arrangeRef-minted inputs to Precondition choices;
- `failNext` and `advanceClock` to `Env`.

Anything else is left unfilled and listed. That includes arranges into a lower layer, which the Surface
excludes (§5.3), probes of a non-surface component, and `Before`.

| Target | Size | Plan |
|---|---|---|
| todomvc fixture | 9 plans, 277 steps, 178 probes, 371 arranges (306 target `todoListAccess` from Manager/Client plans) | Convert, then hand-complete the unfilled holes in the fixture commit. The fixture must pass `Check` with zero findings and run green in the release-tag conformance job against the harvested `impl/` bodies |
| APP own project | 33 plans, 848 steps, 452 probes, 53 arranges (52 own-component) | Convert. Unfilled holes and family findings are Warnings under waivers replacing the current per-TP-id waivers (`ruleWaivers`: ATP-BOUND, TP-ACTOR-OBSERVED, TP-EXPECT-REQUIRED, TP-PRINCIPAL, TP-PROBE, TP-STATE, …) with family ids OBS, PRE, RUNAS, DISC, VALUE, STALE and the same 2026-12-31 expiry. The record must decode (GC-5) |
| Waivers on deleted rule ids | | Dropped. A waiver on a nonexistent rule is a finding today and stays one |

---

## 12. Conformance gates that keep it coherent (rule algebra)

All of these run in platform CI on every PR touching `framework-go/{scenario,testplan,methodcheck}`,
`framework-go-app-generator/testgen`, `framework-go-scenariohost` or `method-assets`. They also gate the
pin bump into APP (FPC W8).

1. **Witness (∃ ⇒ ∀).** `Witness(p, c) (TestPlanRecord, error)` fills every hole deterministically:
   - the first option of every choice;
   - schema-generated literals (the first enum value, `"w-<hole>"` strings, `1`, `true`);
   - `Returns` set to a non-zero schema-valid value;
   - for every `Separate` pair, distinct values;
   - synthetic principals.

   The test asserts that for every contract of every fixture whose `Unsatisfiable` is empty,
   `Check(p, c, witness)` returns zero findings. If this fails, two families jointly refuse every plan, and
   the test names them.

   Fixtures:
   - todomvc;
   - greenfield;
   - the 12 archives (stripped);
   - one synthetic kit per known corner: a bus Utility with only a long poll; a pure Engine whose refusal
     is the zero value; an RA with an empty-list branch; a first stimulus on a minted id; an agent actor; a
     browser surface; a cross-Manager precondition; a FailNext error branch.
2. **Remedy closure.** For a catalog of mutations of each witness (drop a probe; zero an expectation; make
   a Separate pair equal; remove a principal; delete a mint; switch a probe to a blocking read; point a
   setup at a lower layer; send a JSON value where a string is required), apply **every** remedy of
   **every** finding mechanically. A remedy is typed data, so this can be done. Assert that the finding is
   gone and that no finding of another family appeared. This replays contradictions 1–8 of REVIEW §2b as
   named sub-tests.
3. **Design-gate soundness.** For each fixture where `Unsatisfiable` is non-empty, apply each finding's
   remedy to the *design*, then assert that a witness exists.
4. **Twin parity (one predicate).** Every `RuleSpec{ID, Family, Facets, Tier, Owner, SharedPredicate}`
   with `Tier = Design∃` names its `Plan∀` partner and the same `SharedPredicate`. A source-level (go/ast)
   test asserts that both call it, and that no other function in `testplan`, `methodcheck` or `testgen`
   classifies access, blocking, minting or null-survival.
5. **Facet matrix.** Two specs sharing a `Facet` (a closed enum: Coverage, Input, Ref, Expect, Observe,
   Precondition, Identity, Vacuity, UI, ContractSurface, ViewSurface) must appear together in the
   interaction table that test 2 enumerates. A new rule on a facet fails CI until its rows exist.
6. **Teaching is generated.** Every `Fill`, `Discharge` and `EnvStep` variant has exactly one teaching line,
   generated from its Go doc comment into the form's `Hole.Teach` and into the skill. A test asserts that
   the skill's hole table equals the generated one.
7. **No prose read (A7, GC-3).** A go/ast test asserts that no code in `testplan` or `testgen` reads
   `ActivityNode.Label`, `scenario.Node.Label`, `Guard.Guard` or `Reply` labels. They are rendered, never
   judged.
8. **Diagram schema.** Codec tests: `objectNode`, `inState` and `anchor` are refused, in both PLAT and APP
   decoders.
9. **Generator agreement.** For every fixture witness, Tier 1 (`Lower` plus emit plus `go/types`) is clean.
   On todomvc, the generated scenarios plus `-discriminate` run against the harvested `impl/`. A static
   DISC verdict that disagrees with the runtime verdict fails the release job.

---

## 13. Success criteria

**At $0, before any paid run (gates of stages 4–7):**
- A witness exists for every fixture contract that passes the design gates (gate 1). Remedy closure is
  100% (gate 2).
- Each of the six historical halts (REVIEW §4c), and RUN-047 since, is a fixture and closes:

| Halt | Closes because |
|---|---|
| RUN-039 | `AuthorizeListAccess` is Kill-ed by the `permitted:true` scenario. Separate is satisfied by true against false. No contrast is needed |
| RUN-042 | Precondition on the minted id, with MintBySetup on the component's own create op. No seed exists to guess |
| RUN-043 | The empty-list branch is legitimately zero; per-op Kill holds elsewhere. Arranging the read is legal |
| RUN-044 | No A1 attachment of Manager replies to `Publish`. ObserveEffect is discharged by the bus's non-blocking read; without it, OBS-E refuses the contract at design |
| RUN-040 / 041 | The entry-screen precondition and the principal-by-`InputEv.Actor` are one function shared by RUNAS and `Lower` |
| RUN-047 | `RecordTodo` mints its whole result (`TodoId`), so its step is expected as `succeeds`, and a later call refs the id. A minted id is never a literal (`VALUE/minted` at an input or an expectation), so the witness states none. The step is killed by an effect probe: a differential, or one keyed by the id itself that states, at the member of the same identity, the fresh value the step wrote (k3′). A design with neither is DISC-E at design, and the witness states no minted id and no write-back at another member's place |

**On the next todomvc paid run (after stage 7):**
- Every stp task passes on **attempt 1**. **No stp halts.**
- Zero decode refusals. Every stp records within **≤ 2** `recordPhaseArtifact` calls, and first-write
  acceptance is **≥ 90%**.
- Zero Bash invocations in stp episodes (the tool is not offered).
- Zero `reportPlanBlocker` reports whose findings the design gates should have caught. Every admitted
  blocker is logged as a design-gate defect, not as a rule to add.
- Integration has **zero failures that trace to a plan/generator disagreement**, and zero
  `TP-DISCRIMINATE` survivors among plans the static DISC admitted.
- stp cost per recorded plan is at most half the RUN-039..044 figure ($19.74 over 19 recorded plans, about
  $1.04 each).

---

## 14. Stages

Each stage is a platform release plus a pin bump (GC-6), with the own project conformed (GC-5). The stages
are independently shippable. S2 and S3 may run in parallel. The paid run comes after S7.

| # | Stage | Contents | Unblocks | Measured by |
|---|---|---|---|---|
| S1 | **Wire quick wins** | Today's `TestExpect` and `Before` become the `Returns`/`Fails`/`Succeeds` sum in methodcheck, projectstate and testgen together. Add the `checkTestPlan` no-write verb (same validation, per-binding findings). Drop the TP-BOUND "has no binding" lines whenever other findings exist | The 52-of-60 decode-refusal class ends at once. `checkTestPlan` and the `Expect` sum carry into S6 unchanged | Optional run: zero decode refusals and zero partial-plan writes |
| S2 | **Delete seeding (R2)** | §11.2 deletions; setup calls run on the real constructor (§5.7); prompts drop seed shapes | R2 enforced. The blind-author/schema contradiction (RUN-042 class) can no longer arise. S6's setup model has no seed variant to carry | Conformance green with zero seed code (a grep gate) |
| S3 | **Diagram cut (R3)** | §4 schema and codec; derivation `Replies`, A1 deleted; UC rules narrowed and UC-PATH-OUTCOME-DISTINCT deleted; TP-STATE re-based to "every Writes stimulus has a probe" and TP-ACTOR-OBSERVED to `Replies` (interim predicates until S6); coverage column; §10.3 prompts; §11.1 migration of the own project, fixtures and webApp | Obligations can be derived from sequencing alone (S4). The ISS-044-1 derivation-misattribution class is gone | Gate 8 green; own project loads; todomvc unchanged |
| S4 | **Obligation engine, read-only** | `framework-go/testplan`: `AccessOf`, `Mints`, `Surface`, `Obligations`, `Unsatisfiable`, `Form`, `Witness`, the migration stripper; run over the 12 archives, todomvc and the kits; publish the baseline table | Measurement before any rule changes. S5 and S6 consume the engine. Gate 1 can run in report mode | Baseline: unsatisfiable obligations per archive; witness exists per fixture |
| S5 | **Design-time ∃ replaces the twins** | OBS-E, PRE-E, RUNAS-E and DISC-E at architecture, contract and UI-design record. Delete TP-OP-OBSERVABLE, TP-OP-DISTINGUISHABLE, SYS-LEAF-UNOBSERVED and SYS-RESOURCE-UNREAD. Typed `Finding` with `Owner` and `Remedies`. The `framework-go/validate` split and the scoped plan write gate. `reportPlanBlocker`, `stp.sendsBackTo: designReview`, owner routing (§9). `ContractOperation.Blocking`. §10.2 prompts | No stp can be dispatched on a design that admits no plan. A design defect found anyway routes instead of halting | Gate 3 green; zero stp halts with a design cause in replay of the 6 halt fixtures |
| S6 | **Form and fill** | `getTestPlanForm`; the new `TestPlanRecord`; `Check` with phases 1–7; DISC per op plus Separate; runtime discriminate per op; `testgen.Lower`; derived skips; delete every structural TP id, TP-HOOK's arrange form, TP-SKIP and `Before`; acceptance plan to forms; Bash removed from the stp; §10.1 prompts; §11.3 conversion of todomvc (hand-completed) and the own project (waived) | The success criteria of §13 become reachable. The engineer authors values only | Witness and Tier 1 green on every fixture; the todomvc fixture fill passes `Check` with zero findings and runs green against `impl/` |
| S7 | **Rule algebra in CI** | `RuleSpec` registry; gates 2, 4, 5, 6, 7 and 9 made blocking; gate 1 blocking from report mode | No new rule can land without its interaction rows, a passing witness and a shared predicate. Then **one todomvc paid run** | §13 paid-run criteria |

---

## 15. Calls I made (where the rulings are silent)

1. **The "interface" is a generated JSON form, not code** (§0 R1). This preserves GC-1.
2. **Surface = the component's own layer, among peers sharing its state** (§5.3). The same catalog serves
   setup and probes, so no test reaches into a lower layer.
3. **The A1 performer rule is deleted.** Engine, RA and Utility observation duties come from the contract
   (Writes → ObserveEffect, plus the always-present Expect), not from the diagram (§4.3).
4. **`sendSignal` keeps its name** and is redefined as a payload-free reply. Renaming the kind would add a
   migration with no gain.
5. **Notes stay as unread comments; `anchor` and hints are deleted** (§4.2).
6. **UC-PATH-OUTCOME-DISTINCT is deleted**, not narrowed. Its intent is value-level, so it moves to DISC
   Separate and DISC-E (§4.4, §5.11).
7. **`Before` is deleted**, and the differential is mandatory (§5.7).
8. **Setup and probes run on the real constructor under the null** (§5.7). TP-HOOK's arrange restriction
   is deleted.
9. **`FailNext` and `AdvanceClock` remain** as environment steps. They touch neither stored state nor a
   substrate, and the earlier FPC ruling 10 adopted them.
10. **Skips are derived, never authored** (§8). TP-SKIP is deleted.
11. **The plan write gate is scoped to the plan's own loci** (§5.1).
12. **Bash is removed from the stp** (§10.1).
13. **Static DISC counts an undecidable assertion as not killing.** This keeps the static gate sound
    against the runtime.

---

## 16. Open questions

1. **A read-only external system.** R2 forbids seeding of every substrate, so an external system's state
   (for example a GitHub repository the app reads but did not create) is reachable only through a contract
   write op of the ResourceAccess over it. PRE-E then refuses a ResourceAccess whose asserted reads have no
   writer, and offers `AddWriterOp` (for GitHub, `CreateRepository`). That settles every external system
   the app can write to. It does not settle a truly read-only external feed, one the real system offers no
   write for. There are two choices:
   - (a) such a ResourceAccess is tested only on what an empty feed answers, and PRE-E is waived per
     component with a reason;
   - (b) the harness double of that external system exposes a typed control contract that the
     ResourceAccess's contract declares, which is the external system's own published API, not the app's
     storage.

   Neither todomvc nor archistrator's own architecture has such a component today. My recommendation is
   (a) now and (b) only when a project needs it.

---

## Appendix: code anchors

PLAT (`fpcwt/archistrator-platform` @ `b3111a61`):

**framework-go/scenario**
- `scenario.go:6-83`: Scenario, Stimulus, Outcome, Output, State.
- `input.go:26-35`: Node.
- `classify.go:9-77`: classes and `classifyAction`.
- `derive.go:144-171`: stimuli.
- `derive.go:284-381`: `actorStimuli`, `cur`, `observe*`.
- `derive.go:620-653`: hints, `outputOf`.
- `derive.go:676-706`: projection.
- `acceptance.go:21, 51-53, 218`.

**framework-go/methodcheck**
- `project.go:97-106`: IOAD kinds.
- `project.go:258-284`: ActivityNode.
- `project.go:736-855`: contract op and test-plan types.
- `bindings.go:36-230`: TestArg and arrange sums.
- `resourceseed.go:12-184`.
- `readonly.go:12-44`.
- `rules_testplan.go:341-345`: `probeable`.
- `rules_testplan_probes.go:156-171`: polling; `:229` `zeroResult`; `:334` null-satisfied; `:736-755`
  `mintedDefs`.
- `rules_testplan_distinguishable.go:22-69`.
- `rules_uc_path.go:13-38, 178-211, 222-289, 339-505`.
- `rules_uc_door.go:183-256`.
- `rules_usecase_io.go:65-99`.

**framework-go-app-generator**
- `testgen/testgen.go:136-358`.
- `testgen/emit_go.go:948-1068`: differential, path grammar, matchers.
- `testgen/emit_steps.go:22-56`: `Before` and the differential.
- `testgen/emit_arrange.go:22-200`.
- `testgen/emit_null.go:14-31`.
- `cmd/testgen/discriminate.go:19-24`.

**framework-go-scenariohost**
- `arrange.go:93-243`: FailNext, SeedResource.
- `arrangeserver.go`.

**method-assets**
- `lifecycles.json:57-59, 79-81`.
- `testplan_prompts_test.go:139-210`.
- The prompt files named in §10.

APP (this worktree @ `418f2f9c`):
- `server/cmd/aiarch-state-mcp/constructverbs.go:71-77`: `writeGateErrors`.
- `server/cmd/aiarch-state-mcp/tools.go:239-260`: `listComponentScenarios`, `getUseCaseCoverage`.
- `server/cmd/aiarch-state-mcp/tools.go:317`: `reportUpstreamDefect`, draft-only.
- `server/cmd/aiarch-state-mcp/scenarioverbs.go:27, 86`.
- `server/internal/engine/review/reviewengine.go:1561-1595`: `rule:tp` checks.
- `server/internal/resourceaccess/projectstate/projectstateaccess.go`:
  - `:5576-5588`: ActivityNode;
  - `:7779-7787`: `requireIOKindShape`;
  - `:8632`: kind enum;
  - `:12848-12850, 13068-13090`: coverage outcomes;
  - `:6482`: `AdmitPlanDefects`;
  - `:13651`: `AttributeRule`.
- `server/internal/resourceaccess/projectstate/contract.gen.go:1353, 1516, 1522`: generated plan types.
- `.aiarch/state/project.json`: own diagrams, plans and waivers (counts in §11).
