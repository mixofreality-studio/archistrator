# testdata/fresh

Recorded state from real bench runs, used as fixtures by the `aiarch-state-mcp` fresh-project tests.

## run008.project.json: actor-door migration

framework-go v0.27.0 added two Tier-1 rules over the core use cases, which the run008 recording
(made before them) failed at admission with 40 findings:

- `UC-ACTOR-DOOR` (14): a clientAction use case needs a node linked to a declared actor
  (`linkedActorId`/`decidedBy`); the recording linked none.
- `UC-LANE-RESOLVES` (26): a node's lane (`roleName`) must name a declared actor of the use case
  or a System component; the recording used the lanes `Caller`, `Hosted Workspace` and `Todo System`.

The fixture data was migrated, not waived, by `migrate_run008_actor_door.sh` (which runs
`migrate_run008_actor_door.jq`). It changes only `roleName` and `linkedActorId` on the activity nodes
in `slots["4"]`; node ids, edges, contracts, plans and dynamic views are untouched. Re-running it is a
no-op.

Rules applied, per use case:

- A node in the `Caller` or `Hosted Workspace` lane is redrawn in the lane of the use case's FIRST
  declared actor (`roleName` = that actor's role). Where a use case declares several actors the lane is
  ambiguous: `tend-the-list` and `take-stock-of-the-list` declare `user` and `agent-tooling`, and both are
  linked to `user` (the first declared).
- An `action` node in a declared actor's lane gets `linkedActorId` = that actor's id (14 nodes, one per
  use case: its `n2`). The other nodes of the lane (start, note, end) only change lane.
- A node in the `Todo System` lane is redrawn in the System component that performs it: the callee of
  the first call of the dynamic-view step whose `activityNodeId` is the node. A node with no step
  (decisions, merges, notes, and actions without a step) takes the Manager component's name, `ListManager`.

Reproduce from the pre-migration file (git history) with
`./migrate_run008_actor_door.sh run008.project.json` (needs `jq` and `perl`).

## run010, run011, run013, run016 and the fresh-systems predecessors: actor-door migration

Same two rules as run008 (`UC-ACTOR-DOOR`, `UC-LANE-RESOLVES`, framework-go v0.27.0), same answer:
the fixture data was migrated, not waived, by `migrate_actor_door.py` (`./migrate_actor_door.py
run013.project.json`; for a `fresh-systems/<name>.predecessors.json`, which carries only slots 0-4,
name the System file as the second argument). The migrated files are `run010`, `run011`, `run013`
and `run016` here and the two `../fresh-systems/*.predecessors.json` (their System files are
untouched, verbatim as the agent drafted them). It edits only `roleName` and `linkedActorId` on the activity nodes in
`slots["4"]`, as text (the files mix literal and `\u`-escaped non-ASCII, so a JSON round trip would
rewrite bytes the migration does not own). Node ids, edges, contracts, plans and dynamic views are
untouched. Re-running it is a no-op.

These recordings draw no action node in an actor's lane (their `Caller`-lane nodes are the start,
the outcome notes and the end), so the run008 rule "an action node in an actor's lane gets the link"
has nothing to link. The rules applied, per use case:

- A node in the `Caller` lane is redrawn in the lane of the use case's FIRST declared actor.
- A node in any other lane that is neither a declared actor's role nor a System component's name
  (`Todo List`, `Other Open Views`, `Team Todo Record`, ...) is redrawn in the System component that
  performs it: the callee of the first call, of the dynamic-view step whose `activityNodeId` is the
  node, whose caller is not a declared actor (an actor-to-client call only names the surface the
  actor used); a node with no step takes the Manager component's name.
- The actor's act is found from the dynamic view: the use case's FIRST action or decision node whose
  step carries a call from a declared actor, and the diagram's ENTRY (the first action or decision
  after the start, past notes and merges; a branch can skip the first node, and `UC-ACTOR-DOOR` wants
  every elementary path through an actor node), when its step, if it has one, touches an actor
  (`CC-ACTOR-LANE` requires that of a node laned to an actor). Each such node is drawn in the lane of
  the actor the call names (else the first declared actor) and gets `linkedActorId` = that actor's
  id. (The recorded diagrams put a check or a lookup there; the step is where the actor's request
  enters, which is what the door rule asks the diagram to show.)

## run008, run010, run011, run013, run016 and the fresh-systems predecessors: actor-outcome migration

framework-go's `UC-ACTOR-UNSERVED` (PLAT 333f0612) asks EACH declared actor of a use case somebody
initiates for a door (a node it performs or decides; an agent actor acts through its principal and
is exempt) and an outcome: a `sendSignal` linked to it. None of these recordings draws a
`sendSignal` (the caller's outcome is a note in its lane, or nothing), so every declared actor was
"shown no outcome". The fixture data was migrated, not waived, by `migrate_actor_outcome.py`
(`./migrate_actor_outcome.py run013.project.json`; a `../fresh-systems/<name>.predecessors.json` takes
the same call, its System file is untouched). Per use case the rule judges, for each declared actor
(kind other than `system`) linked to no `sendSignal`:

- a `sendSignal` node `out-<actor id>` is drawn in the actor's lane, linked to it, labelled with
  what it is told (the list as its request left it);
- it is chained in right before the end node: every edge into the end now enters the first new
  `sendSignal`, they follow one another in the actors' declaration order, and the last flows into
  the end. A diagram with several end nodes (run016 `work-the-kept-list`) gets the chain before
  each, its ids suffixed `-<end id>`.

Every path still runs start to end through the nodes it did, now passing the outcomes on the way
out, so no branch, dynamic view, contract or plan changes. It edits the file as text at the parsed
positions (only the inserted nodes and edges and the `to` of each edge into an end). Re-running it
is a no-op.

One use case needed more than an outcome. run011 `let-the-team-s-agent-tooling-drive-the-list`
declared `team-member` beside `team-assistant`, but only the assistant acts (it acts for the
member). `UC-ACTOR-UNSERVED` asks a human actor for a door of its own, which this diagram does not
draw, so the declaration was dropped (the rule's own remedy) and its note `n7` ("The acting channel
shows the updated list and items left"), drawn in the dropped actor's lane, was redrawn in the
assistant's lane (the acting channel is the assistant's). That edit was made by hand before the
script ran.

## OBS-E (S5 design ∃): the remedy fixpoint

`../../designremedies_test.go` (`TestFixtureDesignsAreAtTheirFixpoint`) is the OBS-E migration and its
drift gate. For each fixture it applies, round by round (at most 5, as framework-go's gate 3), the first
typed remedy of every OBS-E finding with `testplan.ApplyRemedy`. It judges each fixture together with the
contracts its tests record onto it (`run0NN.contract.*.json`). It refuses a result that leaves a finding
or that makes the gate raise an Error it did not raise before. Run with `AIARCH_MIGRATE_FIXTURES=1`, it
writes the fixture and those contracts back as text splices (only the added calls, ops and flags).
Re-running it changes nothing.

Migrated (framework-go at PLAT 2d9251ee, after Task 5.3c fixed the remedies):

- **run013**:
  - `capture-a-todo` node id draws `todo-list-manager → member-identity-access` `ReadTeamIdentityProvider`.
  - `capture-a-todo` t1 draws `todo-list-manager → message-bus` `ReadPublished`.
  - `curate-the-list` zb draws `todo-web-app → todo-list-manager` and
    `todo-list-manager → member-identity-access` `ReadTeamIdentityProvider`.
  - The recorded `run013.contract.message-bus.json` gains the read-only op `ReadPublished`.
  - Final-review A5 (CONTRACT-BLOCKING-DECLARED): the recorded contract's `Subscribe` declares
    `"blocking": true`. A read-only op named for a long poll must say whether it blocks, and RUN-013's
    agent never did; its notes (c) describe a bounded wait for a Publish, so it blocks, and
    `ReadPublished` stays the non-blocking read OBS-E asks for.

Migrated in S6 (Task 6.12): run008, run010, run011 and run016. Their designs were migrated with their
recorded plans set aside (the companions judged as the verb records them: layer and a leaf's readOnly
flags stamped), then their old-format plans were converted to fills with `migrate.ConvertPlan` against
the remedied design, and the holes the conversion left unfilled were completed by hand. The gate now holds
every fixture converged: at its fixpoint, and every plan it records current (`projectstate.StaleForms`).

- **run008** (2 remedies): `add-a-todo` n3 draws `identity-access` over `identity-provider`; n2 draws
  `list-manager` over `change-notice-channel`. RUN-008's own document filed its change-notice-access plan
  under the kebab id, which S6 makes unrepresentable: it is filed under `changeNoticeAccess`. The plan
  files: change-notice-access 12 unfilled of 67 holes, list-record-access 30 of 257 (0 lost).
- **run010** (3 remedies): `find-my-list-still-there-when-i-come-back` a0 draws `list-manager` over
  `list-store` (`ReadListStore`); `identityAccess` gains `ReadActingParty`, `messageBus` gains
  `ReadMessage`. listAccess: 129 unfilled of 557 (0 lost).
- **run011** (4 remedies): `actorIdentityAccess` gains `ReadRecognition`, `messageBus` `ReadMessage`,
  `todoListAccess` `ReadTodo`, and the recorded Manager contract `ReadAddOutcome`. actorIdentityAccess 27
  of 127, messageBus 21 of 97, todoKeepingManager 78 of 333, todoListAccess 68 of 250 (1 lost: add-a-todo-P1
  s2 TallyItemsLeft, a step the form no longer has). The agent's implementations in `run011/` gain the
  three leaf reads (each answers what its write recorded last).
- **run016** (3 remedies): two views draw `caller-access` / `kept-list-manager` over `identity-provider`;
  the recorded `message-bus` contract gains `ReadListChanged`. messageBus: 11 of 51 (0 lost).

The unfilled holes were almost all the effect of a write the remedies made observable (each with one
option: the probe through the read the remedy added), plus the new read's own step, a few Precondition
choices and the principals. They were answered black-box from the contract's schemas and the scenario's
own values: an effect chooses its probe, run as the step's actor, and expects the value of that schema the
scenario last wrote or was answered; a Precondition takes its first mint option with inputs from the
scenario's values; a principal is the actor's subject and role (an agent acts on behalf of `alice`).

The replayed runs' `TP-DISCRIMINATE` waiver (a rule S6 deleted) is now the `DISC` family waiver it became,
same reason and expiry: the converted assertions do not separate every pair of branches (DISC/separate on
run010 and run011).

## run053.project.json and run053.contract.list-manager.json: RUN-053 Cause B (Manager readOnly)

Both files are taken verbatim; neither was migrated.

- `run053.project.json` is `main` of the RUN-053 state repo (run-20261210T192909Z-e2eb1a36). Todo-list-access and reconciling-engine are recorded there; list-manager's detailed design is not yet recorded.
- `run053.contract.list-manager.json` is list-manager's contract exactly as its detailed-design agent passed it to recordServiceContract (trace e3ef813e, L95). The agent authored ListTodos and GetItemsLeft as readOnly.

The agent-reviews-a-list view draws its two alternative clients interleaved. `run053_test.go` replays that record and checks two things: ListTodos derives as read-only, and an authored readOnly that the call chain contradicts is refused.
