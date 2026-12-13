# aiarch server — developer make targets.

.PHONY: test test-short fmt vet fix fix-check lint sumtype-check method-check encapsulation-check gen-models gen-models-check gen-fakes gen-fakes-check gen gen-client gen-client-check gen-internal-tools gen-internal-tools-check gen-temporal gen-temporal-check gen-config gen-config-check gen-lifecycles gen-lifecycles-check gen-tests gen-tests-check test-scenarios claude-assets derived-plan-check derived-plan-write construction-state-reset

# claude-assets — materialize the .claude method prompt surface (agents/commands/
# skills) into the repo root from the method-assets lib pinned in go.mod. The
# method tree is NOT vendored (it is gitignored); pull it in here after checkout.
# Uses the same aiarch-state-mcp seat-assets path the construction runner uses,
# so the materialized version always tracks go.mod. method-assets
# now owns .claude/settings.json (the PreToolUse edit-guard hook), so re-seating
# OVERWRITES it: re-add the app's own enabledPlugins entry afterwards. Other
# app-local files (skills/grillme) are left untouched.
claude-assets:
	GOWORK=off go run ./cmd/aiarch-state-mcp seat-assets --dest ..

# Contract codegen pipeline, all-Go (jsonschema-go). project.json
# (.serviceContracts) is the OWNER of every built component's contract; modelgen
# generates contract.gen.go straight from it.
# All targets run GOWORK=off — the server builds against the PUBLISHED platform
# tags (framework-go v0.3.0 + the framework-go-{http,mcp}-generator modules), so
# the Go workspace is no longer required for server build/codegen/test.
#   gen-models  — generate contract.gen.go from project.json .serviceContracts
#                 (go tool modelgen). project.json is the source of truth.
#   gen-fakes   — generate each contract's Fake<Iface> test double
#                 (<goPackage>/fake/fake.gen.go). Alias of gen-models — same
#                 `go tool modelgen` run emits both outputs.
#   gen         — steady-state regen (idempotent); gen-models + gen-fakes + …
#                 + gen-tests (the scenario tests; Makefile.scenarios.mk)
gen-models:
	GOWORK=off go tool modelgen -project ../.aiarch/state/project.json -root .

# gen-models-check — drift gate for the generated model/interface layer
# (`go tool modelgen`, driving the published framework-go-app-generator/modelgen), same
# shape as gen-temporal-check: regenerate, then fail on any diff. GOWORK=off-safe
# (see gen-models above), so it runs in CI (server-checks.yml).
gen-models-check: gen-models
	git diff --exit-code -- 'internal/**/contract.gen.go'

# gen-fakes — generate each contract's Fake<Iface> test double
# (<goPackage>/fake/fake.gen.go, `go tool modelgen` driving the published
# framework-go-app-generator/modelgen's GenerateFakes). `go tool modelgen` emits BOTH
# contract.gen.go and fake.gen.go from a single project.json read, so gen-fakes
# is an ALIAS of gen-models rather than a second invocation. Kept as its own
# target (not silently folded into gen-models) so gen-fakes-check can scope its
# diff to just the fake tree, and so the generated files' own header comment
# ("re-run `make gen-fakes`") names a real target.
gen-fakes: gen-models

# gen-fakes-check — drift gate for the generated Fake<Iface> test-double layer,
# same shape as gen-models-check: regenerate, then fail on any diff.
# GOWORK=off-safe (see gen-fakes above), so it runs in CI (server-checks.yml).
gen-fakes-check: gen-fakes
	git diff --exit-code -- 'internal/**/fake/fake.gen.go'

# gen-client — generate the entire CLIENT layer (internal/client/{web,mcp}) +
# the merged api/openapi.yaml from project.json .serviceContracts, with the knobs in
# appgen.json (go tool appgen clients, as every app runs it), then archistrator's own
# typed slot models spliced into the document (cmd/oasmodels). Reproducible + idempotent;
# internal/client carries ZERO hand-written Go.
gen-client:
	GOWORK=off go tool appgen clients -project ../.aiarch/state/project.json
	GOWORK=off go run ./cmd/oasmodels

# gen-client-check — drift gate for the generated CLIENT layer + merged OAS, same shape as gen-models-check/gen-temporal-check: regenerate, then fail on any
# diff. GOWORK=off-safe (see gen-client above), so it runs in CI (server-checks.yml).
gen-client-check: gen-client
	git diff --exit-code -- api/openapi.yaml api/openapi.generated.yaml internal/client

# gen-internal-tools — generate the INTERNAL MCP tool surface (one tool per
# ResourceAccess/Engine contract operation) from project.json .serviceContracts
# into internal/resourceaccess/projectstate/toolcatalog.gen.go (cmd/internaltoolsgen).
# NEVER merged into api/openapi.yaml — this is the internal surface aiarch-state-mcp
# registers, scoped per task by the agentic sub-workflow's tool palette.
gen-internal-tools:
	GOWORK=off go run ./cmd/internaltoolsgen

# gen-internal-tools-check — drift gate for the generated internal MCP tool
# catalog (cmd/internaltoolsgen), same regenerate-then-diff shape as the other
# gen-*-check gates. GOWORK=off-safe (see gen-internal-tools above), so it runs
# in CI (server-checks.yml).
gen-internal-tools-check: gen-internal-tools
	git diff --exit-code -- internal/resourceaccess/projectstate/toolcatalog.gen.go

gen: gen-models gen-fakes gen-client gen-internal-tools gen-temporal gen-config gen-lifecycles gen-tests

# gen-temporal — ONE appgen run (`go tool appgen`, driving framework-go-app-generator's
# temporalgen + configgen + composegen) that emits, from a single project.json
# read:
#   1. the per-manager Temporal layer (activities/invokers/worker .gen.go) for
#      the 5 managers,
#   2. the archistrator-server container config (cmd/server/config.gen.go)
#      (gen-config),
#   3. the archistrator-server composition root (cmd/server/main.gen.go)
#      (gen-main).
# gen-config and gen-main are therefore ALIASES sharing this prerequisite rather
# than invoking appgen again; the three -check targets keep their distinct diff
# scopes. Release-backed and GOWORK=off like the other gen targets:
# framework-go-app-generator + framework-go-projectmodel are published platform
# tags pinned in go.mod, so `go tool appgen` builds from the module cache with no
# build tag and no ../archistrator-platform workspace checkout. Folded into the
# `gen` aggregate so `make gen` regenerates the whole codegen surface.
# (The stdlib-only client SDK appgen once emitted into a sibling systemtests
# module went with that module — deterministic component testing, spec §7.)
gen-temporal:
	GOWORK=off go tool appgen temporal -project ../.aiarch/state/project.json -root .
	GOWORK=off go tool appgen config -project ../.aiarch/state/project.json -root .
	GOWORK=off go tool appgen compose -project ../.aiarch/state/project.json -root .

# gen-temporal-check — drift gate for the generated Temporal layer, same shape
# as the other gen-*-check gates (regenerate, then fail on any diff). Now
# GOWORK=off-safe (see gen-temporal above), so it runs in CI (server-checks.yml).
gen-temporal-check: gen-temporal
	git diff --exit-code -- 'internal/manager/**/*.gen.go'

# gen-config — the archistrator-server container config (cmd/server/config.gen.go)
# from project.json's deployment model (`go tool appgen`, driving the published
# framework-go-app-generator/configgen — v0.4.0 shipped it, so the former
# workspace-only cmd/configgen bridge is folded into `go tool appgen` tag-free and this
# is GOWORK=off like every other gen target). `go tool appgen` emits it in the SAME run
# as the Temporal layer (one project.json read), so gen-config shares the
# gen-temporal prerequisite rather than invoking appgen a second time.
gen-config: gen-temporal

# gen-config-check — drift gate for the generated config, same
# regenerate-then-diff shape as the other gen-*-check gates. GOWORK=off-safe
# (see gen-config), so it runs in CI (server-checks.yml).
gen-config-check: gen-temporal
	git diff --exit-code -- cmd/server/config.gen.go

# gen-main — the archistrator-server composition root (cmd/server/main.gen.go)
# from project.json's deployment model + service contracts (`go tool appgen`, driving
# the published framework-go-app-generator/composegen — v0.5.0 shipped it, so this
# is GOWORK=off like every other gen target). `go tool appgen` emits it in the SAME run
# as the Temporal layer + SDK + config (one project.json read), so gen-main shares
# the gen-temporal prerequisite rather than invoking appgen a second time.
gen-main: gen-temporal

# gen-main-check — drift gate for the generated composition root, same
# regenerate-then-diff shape as the other gen-*-check gates. GOWORK=off-safe
# (composegen ships in the pinned v0.5.0 app-generator release), so it runs in CI
# (server-checks.yml).
gen-main-check: gen-temporal
	git diff --exit-code -- cmd/server/main.gen.go

# gen-lifecycles — the per-activity-type lifecycle (phases + the dispatch/review
# task DAG, cmd/gen-lifecycles) emitted into the sibling webApp module at
# ../webApp/src/components/activity/lifecycles.gen.ts, straight from the
# lifecycles.json shipped in the method-assets release pinned in go.mod. No
# project.json read (the data is platform-fixed), so no -project/-id flags.
gen-lifecycles:
	GOWORK=off go run ./cmd/gen-lifecycles

# gen-lifecycles-check — drift gate for the generated lifecycles, the same
# regenerate-then-diff shape as the other gen-*-check gates. `git diff` is blind to an
# UNTRACKED file, so the ls-files line fails the gate when the generated file was
# never committed at all. A method-assets pin bump that changes lifecycles.json
# turns this red until `make gen-lifecycles` is re-run and committed.
gen-lifecycles-check: gen-lifecycles
	git ls-files --error-unmatch ../webApp/src/components/activity/lifecycles.gen.ts >/dev/null
	git diff --exit-code -- ../webApp/src/components/activity/lifecycles.gen.ts

# Everything, including the model-gated integration tests (need a live, capable
# Ollama-backed worker — see internal/manager/systemdesign/integration_test.go).
# These hang without a real model, so do NOT run this in CI.
# Depends on claude-assets: several tests read the .claude prompt surface, which
# is materialized from the method-assets lib (not vendored), so it must be
# present before the suite runs.
# -p 1: every scenario package's TestMain boots the scenario host, whose Temporal
# dev server (framework-go-infrastructure-temporal testinfra.StartDevServer) opens
# ONE fixed SQLite file, .temporal/aiarch-test.db. Two test binaries running at
# once both open it and one dies with SQLITE_BUSY ("database is locked") before
# any scenario runs, so packages must run one at a time. Measured 2026-10-04 with
# 16 scenario packages: parallel = 88 of 158 scenarios red, -p 1 = all green, the
# whole -short suite in ~2.5 min.
# GO_TEST_TIMEOUT: go test's per-binary default (10m) is shorter than one scenario
# package takes. Measured 2026-10-11 on the integrated head: deliveryManager's 37
# scenarios and mcpClient's 37 (internal/client/mcp/delivery, 51m alone) each panic
# with "test timed out after 10m0s" mid-suite, so `make test-scenarios` went red
# with no scenario failing. The bound covers the slowest package with headroom; it
# relaxes no assertion.
# 2026-11-11: cmd/aiarch-state-mcp now carries the two fresh-project integrations
# (TestFreshManagerIntegrationComposesTheServer ~35 min with smoke:composition and
# the scenario host; the package as a whole ~110 min measured), so 90m panicked
# with a test timeout in that one package. 180m covers it with headroom.
GO_TEST_TIMEOUT ?= 180m

test: claude-assets
	GOWORK=off go test -p 1 -timeout $(GO_TEST_TIMEOUT) ./...

# CI quality gate. `-short` makes the model-gated integration tests' TestMain
# skip (they require a live Ollama worker); everything else — including the
# fake-backed workflow gating tests — still runs. Depends on claude-assets (see
# `test`): the prompt-surface tests need the materialized .claude tree.
# -p 1: see `test`.
test-short: claude-assets
	GOWORK=off go test -short -p 1 -timeout $(GO_TEST_TIMEOUT) ./...

fmt:
	gofmt -w .

vet:
	GOWORK=off go vet ./...

# go fix (Go 1.26+ analyzer-based fixers, e.g. the x/tools modernizers): apply
# every suggested rewrite in place. Generated *.gen.go files are skipped by the
# tool, so this never fights the gen-*-check drift gates.
fix:
	GOWORK=off go fix ./...

# CI gate for `fix`: print pending rewrites as a unified diff and exit non-zero
# when any exist (server-checks.yml "Go fix check" step). Run `make fix` locally
# to apply them.
fix-check:
	GOWORK=off go fix -diff ./...

lint:
	golangci-lint run ./...

# Exhaustiveness check over generated sealed sum types (the //sumtype:decl
# interfaces emitted by `go tool modelgen`). Runs the pinned go-check-sumtype tool
# dependency (go.mod `tool` directive) in workspace mode. golangci-lint also runs
# this as its bundled `gochecksumtype` linter (.golangci.yml).
sumtype-check:
	GOWORK=off go tool go-check-sumtype ./...

# Run the FULL Method conformance gate. With -tags methoddesign this runs the
# layer rules (TestMethodLayering) AND the DESIGN-rule + design↔code
# ALIGNMENT/conformance gate over the committed .aiarch/state/project.json
# (TestMethodDesignArtifacts), against the PUBLISHED framework-go (alignment
# wired since v0.4.1), which decodes the C4 container deployment model and
# cross-checks it against the built code. -count=1 defeats the test cache:
# TestMethodDesignArtifacts reads an out-of-tree file
# (../.aiarch/state/project.json), so a green run would otherwise cache and a
# later project.json edit would never re-run. This is the FULL gate — layer
# rules + design rules + alignment/conformance — and it is CI-enforced (see
# the "Method conformance gate" step in server-checks.yml). It also runs the
# app-side activity-record rules (REC-*, cmd/aiarch-state-mcp/activityrecords.go,
# TestMethodActivityRecords): the activity execution ledger against what this
# checkout has built and the TestRuns it recorded.
method-check:
	GOWORK=off go test -tags methoddesign ./internal/... ./cmd/aiarch-state-mcp/ -run TestMethod -count=1 -v

# ENCAPSULATION GATE. Enforces that the ONLY exported symbols in the
# engine/resourceaccess/manager packages are the generated contract surface
# (contract.gen.go + the in-package types it structurally references) plus the
# small DOCUMENTED allowlist in internal/arch_test.go. Fails the moment any new
# non-generated public symbol appears in those layers. Also runs as part of
# `test`/`test-short` (it is an ordinary `go test`), but exposed here as a
# dedicated gate. To regenerate the allowlist after an intentional contract
# change: ENCAP_DUMP=1 GOWORK=off go test ./internal/ -run TestGeneratedOnlyPublic -v
encapsulation-check:
	GOWORK=off go test ./internal/ -run TestGeneratedOnlyPublic

# DERIVED-PLAN drift gate (Task 10b). Slot 9 (.aiarch/state/project.json
# .slots["9"].model) stores the COMPUTED Phase-2 activity list, not a delta document —
# same pattern as contract.gen.go + gen-models-check. This target re-derives the plan
# from the committed System (slot 5) and fails if the result differs from what slots 9
# and 10 hold. The authored-overrides sidecar is gone: founder F3 (2026-09-12) deleted
# all 25 overrides, so the plan is derived from the System alone. (project.json still
# carries an empty `.activityListOverrides` member; the gate decodes it, so a re-authored
# override could not slip past unnoticed.)
# TestDerivedPlanMatchesCommittedState reads project.json out-of-tree (same reason
# method-check uses -count=1: a green run would otherwise cache and a later
# project.json edit would never re-run).
# DERIVED_PLAN_PKG — the package that owns the plan-derivation gate and its writer
# (TestDerivedPlanMatchesCommittedState / TestWriteDerivedPlan / TestResetConstructionState).
# A variable rather than a literal because stage 4a MOVES that package: the three targets
# below are part of the self-amendment procedure ("slots 9 and 10 are never hand-edited"),
# and that procedure has to keep working DURING the one commit that relocates the package
# it points at. Flipping one default is a reviewable line; sed-ing three recipes inside a
# 40-file commit is not.
DERIVED_PLAN_PKG ?= ./internal/manager/delivery/

derived-plan-check:
	GOWORK=off go test $(DERIVED_PLAN_PKG)... -run TestDerivedPlanMatchesCommittedState -count=1 -v

# DERIVED-PLAN writer — the write half of derived-plan-check. Re-materializes slots 9
# and 10 of .aiarch/state/project.json from the committed System through the Manager's
# own staging seam (materializePhase2Draft) and writes them back through the projectstate
# codec, splicing only the members that changed. If the plan moves, the committed Phase-2
# slots downstream of the network are flagged staleBasis. project.json is never
# hand-edited; this is how slots 9/10 change. A no-op when the plan is current.
derived-plan-write:
	DERIVED_PLAN_WRITE=1 GOWORK=off go test $(DERIVED_PLAN_PKG) -run '^TestWriteDerivedPlan$$' -count=1 -v

# CONSTRUCTION-STATE reset (founder ruling D9, 2026-09-12). Empties .activityConstruction,
# recomputes .constructionProgress from the empty record, and flags the committed plan
# dependents (slots 11-16) staleBasis — caused by the activity list. DELETES construction
# history: run it only when the plan has been re-derived and the old records name
# activities it no longer holds.
construction-state-reset:
	CONSTRUCTION_STATE_RESET=1 GOWORK=off go test $(DERIVED_PLAN_PKG) -run '^TestResetConstructionState$$' -count=1 -v

# gen-tests / gen-tests-check / test-scenarios: the generated per-component
# scenario tests (deterministic component testing, spec 2026-10-02 §4.3, §5.3).
# Included LAST so none of its targets becomes the default goal.
include Makefile.scenarios.mk
