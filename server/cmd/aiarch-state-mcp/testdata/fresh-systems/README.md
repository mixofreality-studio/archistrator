# Fresh-project System corpus

Each file is one paid bench run's slot-5 `System` model **exactly as the
architecture agent drafted it** — the shape the server receives at
`putDraftModel`, never a hand-keyed document like archistrator's own
`.aiarch/state/project.json`. Tests that reach a contract-keyed path
(`TestRig_FreshSystemReachesRecordServiceContract`, delivery's
`TestFreshSystem_EveryPlannedActivityResolvesItsContracts`) run over every file here.

| file | run | components |
|---|---|---|
| `todomvc-20261025.json` | run-20261025T171725Z-0dc4cb93 (walled on `no contractKey`, FIX-007) | 8 |
| `todomvc-20261017.json` | run-20261017T211949Z-30a6612c (3 clients) | 8 |

Each `<name>.json` has a `<name>.predecessors.json`: a minimal project document
carrying the run's committed Phase-1 predecessor slots (0, 1, 3, 4) the System
was drafted against — the draft gate's call-chain rules (CC-*) resolve the
System's dynamic views through them.

To add a run's System (do it for every paid run that commits an architecture):

    S='git -C <archive>/<run>/state-repo show main:.aiarch/state/project.json'
    $S | jq '.slots["5"].model' > todomvc-<yyyymmdd>.json
    $S | jq '{id:"rigproj", version:1, owner:"owner", name:"Test Project",
              slots: (.slots|with_entries(select(.key|IN("0","1","3","4"))))}' \
      > todomvc-<yyyymmdd>.predecessors.json

The `.predecessors.json` files (committed slots, not the agent's System) were migrated onto
framework-go v0.27.0's `UC-ACTOR-DOOR` / `UC-LANE-RESOLVES` by
`../fresh/migrate_actor_door.py` (see `../fresh/README.md`); a new run's predecessors need the same:
`../fresh/migrate_actor_door.py <name>.predecessors.json <name>.json`. The System files stay verbatim.
They were then migrated onto `UC-ACTOR-UNSERVED` (every declared actor is shown an outcome) by
`../fresh/migrate_actor_outcome.py <name>.predecessors.json`; a new run's predecessors need it too.

Keep it verbatim: do not add `contractKey` or any other server-derived field —
the point of the corpus is what the agent writes, not what the server stores. These runs
predate `SYS-CLIENT-SURFACE`, so their Clients state no `surface` and the draft gate now
refuses them as they stand: `TestRig_DraftRefusesAClientWithNoStatedSurface` proves that, and the
tests that need to get past the gate state the field first (`statingClientSurfaces`).
