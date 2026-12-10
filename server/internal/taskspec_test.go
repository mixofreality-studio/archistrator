package internal_test

import (
	"encoding/json"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/appgen"
	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/plan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/testgen"
	conformance "github.com/mixofreality-studio/archistrator-platform/framework-go-conformance"
	fweng "github.com/mixofreality-studio/archistrator-platform/framework-go/engine"
	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// The agent task spec (projectstate.TaskSpecFor) over archistrator's own committed
// project.json. These tests live here, not beside the resolver, because a component
// package may hold only its generated scenarios file and its hooks file
// (TestFileLayout's scenario-tests-only rule).

func TestTaskSpecForServiceIntegration(t *testing.T) {
	p := ownProject(t)
	s, err := deriveSpecErr(p, "C-agentic-job-access", "integration")
	if err != nil {
		t.Fatal(err)
	}
	if s.Identity.Command != "service-integration" || s.Model.ID == "" || s.Prompt.Text == "" {
		t.Fatalf("identity/model/prompt: %+v", s.Identity)
	}
	if s.EditScope.StateOnly || len(s.EditScope.Components) != 1 ||
		!slices.Contains(s.EditScope.Components[0].Paths, "server/internal/resourceaccess/agenticjob/**") {
		t.Fatalf("edit scope: %+v", s.EditScope)
	}
	// Review focus 1: a legitimate wiring change touches the composition root and the
	// module files, so integration's scope must admit them.
	for _, want := range []string{"server/cmd/server/hooks.go", "server/go.mod", "server/go.sum"} {
		if !slices.Contains(s.EditScope.Extra, want) {
			t.Fatalf("integration extras %v lack %s", s.EditScope.Extra, want)
		}
	}
	scen := scenarioCheckCount(t, s, "scenario:agenticJobAccess:")
	want, _ := projectstate.ComponentScenarios(p, "agenticJobAccess")
	if scen != len(want) || scen == 0 {
		t.Fatalf("scenario checks %d, projected %d", scen, len(want))
	}
	for _, id := range []string{"command:gofmt", "command:build", "command:vet", "command:lint", "command:arch", "command:gen-tests-check"} {
		if !hasCheck(s, id) {
			t.Errorf("integration lacks %s: %v", id, checkIDs(s))
		}
	}
	if !slices.IsSortedFunc(s.Checks, func(a, b review.SpecCheck) int {
		return strings.Compare(checkSortKey(a), checkSortKey(b))
	}) {
		t.Errorf("checks not sorted by kind then id: %v", checkIDs(s))
	}
}

// scenarioCheckCount counts the spec's scenario checks, each of which must carry the
// contract's id prefix and the 900s scenario cap.
func scenarioCheckCount(t *testing.T, s review.TaskSpec, idPrefix string) int {
	t.Helper()
	n := 0
	for _, c := range s.Checks {
		if c.Kind != projectstate.CheckKindScenario {
			continue
		}
		n++
		if !strings.HasPrefix(c.ID, idPrefix) {
			t.Errorf("scenario id %q", c.ID)
		}
		if c.TimeoutSec != 900 {
			t.Errorf("scenario %s timeout %d, want 900", c.ID, c.TimeoutSec)
		}
	}
	return n
}

func TestTaskSpecForServiceConstructionCommands(t *testing.T) {
	s, err := deriveSpecErr(ownProject(t), "C-agentic-job-access", "construction")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(checkIDs(s), []string{"command:arch", "command:build", "command:gen-models-check", "command:gofmt", "command:lint", "command:tidy", "command:vet"}) {
		t.Fatalf("construction checks %v", checkIDs(s))
	}
	arch := checkByID(t, s, "command:arch")
	if (arch.Source.RequireTests == nil || !*arch.Source.RequireTests) || !slices.Contains(arch.Source.Argv, "-v") {
		t.Fatalf("a gate named after its tests must fail when none ran: %+v", arch)
	}
	models := checkByID(t, s, "command:gen-models-check")
	if !slices.Contains(models.Source.Argv, "../.aiarch/state/project.json") || !slices.Contains(models.Source.Argv, "agenticJobAccess") {
		t.Fatalf("the drift gate must name the component's own contract, from the module dir: %+v", models)
	}
	if !slices.Equal(s.Contracts, []string{"agenticJobAccess"}) {
		t.Fatalf("the job generates the component's own contracts, got %v", s.Contracts)
	}
	requireBuildAndLintChecks(t, s)
	if slices.Contains(s.EditScope.Extra, "server/cmd/server/hooks.go") ||
		!slices.Contains(s.EditScope.Extra, "server/go.mod") {
		t.Fatalf("construction extras %v", s.EditScope.Extra)
	}
	if s.Model.Estimate.TokensIn == 0 || s.Model.Estimate.USD == 0 {
		t.Fatalf("estimate %+v", s.Model.Estimate)
	}
}

// requireBuildAndLintChecks pins the construction build check's scope and both timeouts.
func requireBuildAndLintChecks(t *testing.T, s review.TaskSpec) {
	t.Helper()
	build := checkByID(t, s, "command:build")
	if !slices.Equal(build.Source.Argv, []string{"go", "build", "./internal/resourceaccess/agenticjob/..."}) ||
		specStr(build.Source.Dir) != "server" || build.TimeoutSec != 300 {
		t.Fatalf("build check %+v", build)
	}
	if lint := checkByID(t, s, "command:lint"); lint.TimeoutSec != 600 {
		t.Fatalf("lint timeout %d", lint.TimeoutSec)
	}
}

func TestTaskSpecForDesignDraftIsStateOnlyWithSlotRules(t *testing.T) {
	p := ownProject(t)
	act := firstActivityOfType(t, p, "requirements") // the design prefix activity
	s, err := deriveSpecErr(p, act, "glossaryDraft")
	if err != nil {
		t.Fatal(err)
	}
	if !s.EditScope.StateOnly || len(s.Checks) != 1 || s.Checks[0].ID != "rule:glossary" ||
		!slices.Equal(s.Checks[0].Source.RulePrefixes, []string{"GLOSS-"}) {
		t.Fatalf("design spec: %+v %+v", s.EditScope, s.Checks)
	}
	if specStr(s.Checks[0].Source.RuleSlot) != "glossary" || s.Checks[0].TimeoutSec != 120 {
		t.Fatalf("rule check source: %+v", s.Checks[0])
	}
	if strings.Contains(s.Prompt.Text, "$ARGUMENTS") {
		t.Fatal("design prompt left $ARGUMENTS unsubstituted")
	}
}

func TestTaskSpecForStateTaskAndTestPlan(t *testing.T) {
	p := ownProject(t)
	srs, err := deriveSpecErr(p, "C-agentic-job-access", "srs")
	if err != nil {
		t.Fatal(err)
	}
	if !srs.EditScope.StateOnly || !slices.Equal(checkIDs(srs), []string{"rule:project"}) {
		t.Fatalf("srs spec: %+v %v", srs.EditScope, checkIDs(srs))
	}
	if !strings.Contains(srs.Prompt.Text, "agentic-job-access C-agentic-job-access") {
		t.Fatal("construction-style prompt does not carry <component> <activity>")
	}
	stp, err := deriveSpecErr(p, "C-agentic-job-access", "stp")
	if err != nil {
		t.Fatal(err)
	}
	assertStpChecks(t, stp, ownedContractKeys(t, p, "agenticJobAccess"))
}

// ownedContractKeys is the sorted contract keys the component files its facets under (at least one).
func ownedContractKeys(t *testing.T, p *projectstate.Project, component string) []string {
	t.Helper()
	var keys []string
	for name, sc := range p.ServiceContracts {
		if sc.Component == component {
			keys = append(keys, name)
		}
	}
	slices.Sort(keys)
	if len(keys) == 0 {
		t.Fatalf("fixture: %s owns no service contract", component)
	}
	return keys
}

// assertStpChecks holds a test plan task's spec to its checks. The merge commits the plan testgen
// reads: Tier 2 admission rides beside the rule check. Each contract the component owns is required
// to have a recorded plan: one rule check per key.
func assertStpChecks(t *testing.T, stp review.TaskSpec, keys []string) {
	t.Helper()
	// The contract rules (CONTRACT-*, TP-* until S5) keep gating the plan under their own check, scoped
	// to each contract as the plan's check is.
	wantIDs := []string{"admission:tier2"}
	for _, k := range keys {
		wantIDs = append(wantIDs, "rule:contract:"+k)
	}
	for _, k := range keys {
		wantIDs = append(wantIDs, "rule:tp:"+k)
	}
	if !stp.EditScope.StateOnly || !slices.Equal(checkIDs(stp), wantIDs) {
		t.Fatalf("stp spec: %+v %+v, want checks %v", stp.EditScope, stp.Checks, wantIDs)
	}
	for _, k := range keys {
		c := checkByID(t, stp, "rule:contract:"+k)
		if !slices.Equal(c.Source.RulePrefixes, []string{"CONTRACT-"}) || len(c.Source.RuleIDs) != 0 || c.Source.Contract == nil || *c.Source.Contract != k {
			t.Fatalf("stp check %s: prefixes %v ids %v contract %v, want CONTRACT- and %q", c.ID, c.Source.RulePrefixes, c.Source.RuleIDs, c.Source.Contract, k)
		}
		assertPlanFamilies(t, checkByID(t, stp, "rule:tp:"+k), &k)
	}
}

// planFamilies are the test plan's rule ids, which a plan check keeps exactly (SPEC §5.10): a prefix
// "OBS" would also keep the design twin OBS-E, so the families are ids, never prefixes.
var planFamilies = []string{"OBS", "PRE", "RUNAS", "DISC", "VALUE", "STALE"}

// assertPlanFamilies holds a plan's rule check to the six families by exact id, no prefix, scoped to
// contract (nil: the document).
func assertPlanFamilies(t *testing.T, c review.SpecCheck, contract *string) {
	t.Helper()
	if !slices.Equal(c.Source.RuleIDs, planFamilies) || len(c.Source.RulePrefixes) != 0 {
		t.Fatalf("check %s: ids %v prefixes %v, want ids %v and no prefix", c.ID, c.Source.RuleIDs, c.Source.RulePrefixes, planFamilies)
	}
	if (contract == nil) != (c.Source.Contract == nil) || (contract != nil && *c.Source.Contract != *contract) {
		t.Fatalf("check %s: contract %v, want %v", c.ID, c.Source.Contract, contract)
	}
}

// The review engine's plan checks keep the six plan families by exact id and no prefix: rule:tp:<c>
// for each contract of an stp (findings scoped to c's plan by their hole), rule:tp for a component
// with no contract, and rule:atp for the acceptance plan.
func TestReviewEngine_RuleTPUsesFamilies(t *testing.T) {
	p := todomvcProject(t)
	stp := deriveSpec(t, p, "C-list-manager", "stp")
	key := "listManager"
	assertPlanFamilies(t, checkByID(t, stp, "rule:tp:"+key), &key)
	list, ok := p.ActivityList.Model.(*projectstate.ActivityList)
	if !ok || list == nil {
		t.Fatal("the fixture's activity list did not decode")
	}
	list.Activities = append(list.Activities, projectstate.ActivityItem{
		Name: "N-ATP", Title: "Use-case acceptance test plan", EffortDays: 5, WorkerClass: "test-engineer", RiskBucket: 2,
	})
	atp, err := deriveSpecErr(p, "N-ATP", "stp")
	if err != nil {
		t.Fatal(err)
	}
	assertPlanFamilies(t, checkByID(t, atp, "rule:atp"), nil)
}

func TestTaskSpecForFrontendIntegration(t *testing.T) {
	s, err := deriveSpecErr(ownProject(t), "U-SPA-web-client", "integration")
	if err != nil {
		t.Fatal(err)
	}
	if s.EditScope.StateOnly || len(s.EditScope.Components) != 1 ||
		!slices.Equal(s.EditScope.Components[0].Paths, []string{"webApp/src/shared/**", "webApp/src/web-client/**"}) {
		t.Fatalf("frontend scope: %+v", s.EditScope)
	}
	for _, want := range []string{"webApp/package.json", "webApp/package-lock.json", "uitests/package.json"} {
		if !slices.Contains(s.EditScope.Extra, want) {
			t.Errorf("frontend integration extras %v lack %s", s.EditScope.Extra, want)
		}
	}
	for _, id := range []string{"command:install", "command:install-uitests", "command:gen-ops-check", "command:typecheck", "command:lint", "command:gen-tests-check"} {
		if !hasCheck(s, id) {
			t.Errorf("frontend integration lacks %s: %v", id, checkIDs(s))
		}
	}
}

// R19: a frontend contract with a Go package (the MCP-client case) puts that package in
// the integration scope; construction may touch the package manifests.
func TestTaskSpecFrontendScopeCarriesContractPackagesAndManifests(t *testing.T) {
	p := ownProject(t)
	cons, err := deriveSpecErr(p, "U-SPA-web-client", "construction")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cons.EditScope.Extra, "webApp/package.json") || !slices.Contains(cons.EditScope.Extra, "webApp/package-lock.json") {
		t.Fatalf("frontend construction extras %v", cons.EditScope.Extra)
	}
	contracts := make(map[string]projectstate.ServiceContract, len(p.ServiceContracts)+1)
	maps.Copy(contracts, p.ServiceContracts)
	contracts["webClientMcp"] = projectstate.ServiceContract{
		Component: "webClient", Layer: "Client", GoPackage: "internal/client/mcp/webclient", Title: "webClientMcp contract",
		Interface: projectstate.ContractInterface{Name: "WebClientMcp", Layer: "client", Operations: []projectstate.ContractOperation{
			{Name: "WebOpen", Params: []projectstate.ContractParam{{Name: "id", Schema: json.RawMessage(`{"type":"string"}`)}}, Error: true},
		}},
	}
	p.ServiceContracts = contracts
	integ, err := deriveSpecErr(p, "U-SPA-web-client", "integration")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(integ.EditScope.Components[0].Paths, "server/internal/client/mcp/webclient/**") ||
		!slices.Contains(integ.EditScope.Components[0].Paths, "webApp/src/web-client/**") {
		t.Fatalf("frontend integration paths %v", integ.EditScope.Components[0].Paths)
	}
	// FPC GC-1: the generated Playwright tree is the platform's output, not an agent's scope.
	if slices.Contains(integ.EditScope.Extra, "uitests/generated/webClientMcp/**") || !slices.Contains(integ.EditScope.Extra, "uitests/package.json") {
		t.Fatalf("frontend integration extras %v", integ.EditScope.Extra)
	}
}

// R18: a construct-mode task whose scope cannot be derived gets an explicit "any path",
// never a stateOnly scope that would reject its legitimate output.
func TestTaskSpecUnderivableScopeIsAnyPath(t *testing.T) {
	s, err := deriveSpecErr(ownProject(t), "R-github", "construction")
	if err != nil {
		t.Fatal(err)
	}
	if s.EditScope.StateOnly || !slices.Equal(s.EditScope.Extra, []string{"**"}) {
		t.Fatalf("R-github construction scope %+v", s.EditScope)
	}
}

// R20: every commanded task (dispatches and agentic critiques) shares its phase's weight,
// so for a lifecycle whose every phase has a commanded task the task estimates add up to
// the whole activity: Σ tokensIn / (class throughput) = effort days.
func TestTaskSpecCommandedSharesSumToTheActivity(t *testing.T) {
	p := ownProject(t)
	pa := p.PlanningAssumptions.Model.(*projectstate.PlanningAssumptions)
	list := p.ActivityList.Model.(*projectstate.ActivityList)
	days := map[string]float64{}
	for _, it := range list.Activities {
		days[it.Name] = it.EffortDays
	}
	checked := 0
	for _, a := range allActivities(t, p) {
		l, _ := methodassets.LifecycleFor(projectstate.LifecycleKeyFor(a.typ, a.variant))
		if !everyPhaseCommanded(l) {
			continue
		}
		var agentDays float64
		for _, task := range l.Tasks {
			if task.Command == "" {
				continue
			}
			s, err := deriveSpecErr(p, a.id, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			rate, ok := pa.RateCard[s.Identity.WorkerClass]
			if !ok {
				rate = projectstate.DefaultRateSpec(s.Identity.WorkerClass)
			}
			agentDays += float64(s.Model.Estimate.TokensIn) / (rate.MegatokensInPerDay * 1e6)
		}
		if math.Abs(agentDays-days[a.id]) > 1e-3 {
			t.Errorf("%s: commanded tasks estimate %.4f agent-days, activity is %.4f", a.id, agentDays, days[a.id])
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no activity whose every phase has a commanded task")
	}
}

func everyPhaseCommanded(l methodassets.Lifecycle) bool {
	for _, ph := range l.Phases {
		if !slices.ContainsFunc(l.Tasks, func(t methodassets.LifecycleTask) bool { return t.Phase == ph.ID && t.Command != "" }) {
			return false
		}
	}
	return true
}

func TestTaskSpecForHumanReviewHasNoPromptOrChecks(t *testing.T) {
	s, err := deriveSpecErr(ownProject(t), "C-agentic-job-access", "codeReview")
	if err != nil {
		t.Fatal(err)
	}
	if s.Prompt.Text != "" || len(s.Checks) != 0 || len(s.Tools.MCP) != 0 || !s.EditScope.StateOnly {
		t.Fatalf("review spec: %+v", s)
	}
}

func TestTaskSpecSkillsGrantTheSkillTool(t *testing.T) {
	s, err := deriveSpecErr(ownProject(t), "C-agentic-job-access", "construction")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Prompt.Skills) == 0 {
		t.Skip("service-construction seats no skills")
	}
	if !slices.Contains(s.Tools.Builtin, "Skill") || !slices.IsSorted(s.Tools.Builtin) {
		t.Fatalf("builtin tools %v must hold Skill, sorted", s.Tools.Builtin)
	}
	if len(slices.Compact(slices.Clone(s.Tools.Builtin))) != len(s.Tools.Builtin) {
		t.Fatalf("builtin tools %v carry a duplicate", s.Tools.Builtin)
	}
}

func TestTaskSpecHashIsStableAndSensitive(t *testing.T) {
	p := ownProject(t)
	a, _ := deriveSpecErr(p, "C-agentic-job-access", "construction")
	b, _ := deriveSpecErr(p, "C-agentic-job-access", "construction")
	if a.Hash == "" || a.Hash != b.Hash || specHashMust(a) != a.Hash {
		t.Fatal("hash unstable")
	}
	b.Model.ID = "haiku"
	if specHashMust(b) == a.Hash {
		t.Fatal("hash ignores the model")
	}
}

// R13: the server and the job compute the hash from the same project.json, so it must
// survive the project's own encode/decode round trip and the spec's own JSON round trip.
func TestTaskSpecHashSurvivesJSONRoundTrips(t *testing.T) {
	p := ownProject(t)
	enc, err := projectstate.EncodeProjectJSON(*p)
	if err != nil {
		t.Fatal(err)
	}
	q, ok, err := projectstate.DecodeProjectJSON(enc, "")
	if err != nil || !ok {
		t.Fatalf("re-decode: ok=%v err=%v", ok, err)
	}
	for _, task := range []string{"glossaryDraft", "construction", "integration", "codeReview"} {
		act := "C-agentic-job-access"
		if task == "glossaryDraft" {
			act = firstActivityOfType(t, p, "requirements")
		}
		a, err := deriveSpecErr(p, act, task)
		if err != nil {
			t.Fatal(err)
		}
		b, err := deriveSpecErr(&q, act, task)
		if err != nil {
			t.Fatal(err)
		}
		if a.Hash != b.Hash {
			t.Errorf("%s: hash changed across the project round trip", task)
		}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		var back review.TaskSpec
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if specHashMust(back) != a.Hash {
			t.Errorf("%s: hash changed across the spec's JSON round trip", task)
		}
	}
}

func TestTaskSpecModelOverride(t *testing.T) {
	p := ownProject(t)
	setRateCardModel(t, p, "junior-developer", "haiku") // mutate the decoded PlanningAssumptions model
	s, _ := deriveSpecErr(p, "C-agentic-job-access", "construction")
	if s.Model.ID != "haiku" || s.Model.Source != "projectOverride" {
		t.Fatalf("model = %+v", s.Model)
	}
}

func TestTaskSpecModelFallsBackToTheCharter(t *testing.T) {
	p := ownProject(t)
	setRateCardModel(t, p, "junior-developer", "")
	s, _ := deriveSpecErr(p, "C-agentic-job-access", "construction")
	want, _ := methodassets.ModelForAgent("junior-developer")
	if s.Model.ID != want || s.Model.Source != "charter" {
		t.Fatalf("model = %+v, charter %q", s.Model, want)
	}
}

func TestTaskSpecForEveryActivityTask(t *testing.T) {
	p := ownProject(t)
	acts := allActivities(t, p)
	if len(acts) == 0 {
		t.Fatal("no committed activities to resolve")
	}
	for _, a := range acts {
		l, ok := methodassets.LifecycleFor(projectstate.LifecycleKeyFor(a.typ, a.variant))
		if !ok {
			t.Fatalf("%s: no lifecycle", a.id)
		}
		for _, task := range l.Tasks {
			if _, err := deriveSpecErr(p, a.id, task.ID); err != nil {
				t.Errorf("%s/%s: %v", a.id, task.ID, err)
			}
		}
	}
}

// The test-plan tasks fill their form by path (final-review A2): the agent writes the fill to
// .aiarch/fill/<planKey>.json, edits it, and Reads a form saved to a file in pages, with no Bash. So
// the --tools allowlist every test-plan task's claude runs with (the spec's tools.builtin, from the
// step manifest) grants Read, Write and Edit, on every command that fills a plan form.
func TestTaskSpec_TestPlanTasksReadWriteAndEditTheFill(t *testing.T) {
	p := ownProject(t)
	seen := map[string]bool{}
	for _, a := range allActivities(t, p) {
		l, ok := methodassets.LifecycleFor(projectstate.LifecycleKeyFor(a.typ, a.variant))
		if !ok {
			t.Fatalf("%s: no lifecycle", a.id)
		}
		for _, task := range l.Tasks {
			s, err := deriveSpecErr(p, a.id, task.ID)
			if err != nil {
				t.Fatalf("%s/%s: %v", a.id, task.ID, err)
			}
			switch cmd := s.Identity.Command; cmd {
			case "service-test-plan", "frontend-test-plan", "acceptance-test-plan":
				seen[cmd] = true
				for _, tool := range []string{"Read", "Write", "Edit"} {
					if !slices.Contains(s.Tools.Builtin, tool) {
						t.Errorf("%s/%s (%s): the builtin allowlist %v lacks %s", a.id, task.ID, cmd, s.Tools.Builtin, tool)
					}
				}
			}
		}
	}
	for _, cmd := range []string{"service-test-plan", "frontend-test-plan", "acceptance-test-plan"} {
		if !seen[cmd] {
			t.Errorf("no task of the own project runs %s: the case proves nothing for it", cmd)
		}
	}
}

// FPC plan 2 (GC-1): an agent writes no test code, so no integration task's edit scope admits a
// path the real testgen produces (the generated Go scenarios, the Playwright output), and no
// construction scope does either. The platform's pre-step regenerates them; gen-tests-check holds
// them current. This is the drift gate on projectstate's scope against testgen's output layout.
func TestEditScope_ConstructionExcludesUitests(t *testing.T) {
	_, raw := ownProjectJSON(t)
	p := ownProject(t)
	// archistrator's module is server/, and server/Makefile.scenarios.mk runs testgen with
	// its defaults from there: output paths are server-relative, Playwright under
	// ../uitests/generated.
	if p.ModuleDir != "server" {
		t.Fatalf("moduleDir %q: this test assumes archistrator's server/ module", p.ModuleDir)
	}
	generated := testgenOutputPaths(t, raw, p.ModuleDir)
	if !slices.ContainsFunc(generated, func(g string) bool { return strings.HasSuffix(g, "_scenarios.gen_test.go") }) ||
		!slices.ContainsFunc(generated, func(g string) bool { return strings.HasPrefix(g, "uitests/generated/") }) {
		t.Fatalf("testgen produced no Go and/or Playwright output for this repo: %v", generated)
	}
	checked := 0
	for _, a := range allActivities(t, p) {
		for _, task := range []string{"construction", "integration"} {
			s, err := deriveSpecErr(p, a.id, task)
			if err != nil || s.EditScope.StateOnly {
				continue
			}
			checked++
			assertScopeExcludesTestCode(t, s, a.id, task, generated)
		}
	}
	if checked == 0 {
		t.Fatal("no construction or integration task to check")
	}
	// The Playwright project's own manifests stay in a surface's scope: its dependencies are wiring.
	s, err := deriveSpecErr(p, "U-SPA-web-client", "integration")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"uitests/package.json", "uitests/package-lock.json"} {
		if !scopeAdmits(s.EditScope, want) {
			t.Errorf("a surface's integration lost %s", want)
		}
	}
}

// assertScopeExcludesTestCode reports every generated test file and every hand-written test
// path the task's edit scope admits.
func assertScopeExcludesTestCode(t *testing.T, s review.TaskSpec, activity, task string, generated []string) {
	t.Helper()
	for _, g := range generated {
		if scopeAdmits(s.EditScope, g) {
			t.Errorf("%s %s (%s): the scope admits the generated test file %s; an agent writes no test code", activity, task, s.Identity.Command, g)
		}
	}
	for _, hand := range []string{"uitests/specs/added.spec.ts", "uitests/generated/webClient/hooks.ts", "server/internal/manager/delivery/manager_hooks_test.go"} {
		if scopeAdmits(s.EditScope, hand) {
			t.Errorf("%s %s: the scope admits %s, hand-written test code", activity, task, hand)
		}
	}
}

// The integration gates the platform added with binding model v2: the null-subject run for a Go
// component, the surface check for a browser surface.
func TestIntegrationChecksCarryDiscriminationAndSurfaceCheck(t *testing.T) {
	p := ownProject(t)
	svc, err := deriveSpecErr(p, "C-agentic-job-access", "integration")
	if err != nil {
		t.Fatal(err)
	}
	if !hasCheck(svc, "command:test-discriminate") {
		t.Errorf("a Go component's integration lacks command:test-discriminate: %v", checkIDs(svc))
	}
	web, err := deriveSpecErr(p, "U-SPA-web-client", "integration")
	if err != nil {
		t.Fatal(err)
	}
	surface := checkByID(t, web, "command:surface-check")
	// Under the scenario host, from the module directory: Playwright's own webServer would SIGKILL the
	// app and leak its Postgres container. The own module is nested (server/), so -C reaches the
	// repo-root uitests project upward.
	wantArgv := "go tool webscenarios -C ../uitests -config generated/webClient/playwright.config.gen.ts -project surface"
	if got := strings.Join(surface.Source.Argv, " "); got != wantArgv {
		t.Errorf("surface-check argv = %q, want %q", got, wantArgv)
	}
	if specStr(surface.Source.Dir) != p.ModuleDir {
		t.Errorf("surface-check runs in %q, want the module directory %q", specStr(surface.Source.Dir), p.ModuleDir)
	}
	if got := strings.Join(projectstate.WebScenariosArgv("", "c", "-grep", "g"), " "); got != "go tool webscenarios -C uitests -config generated/c/playwright.config.gen.ts -grep g" {
		t.Errorf("a module at the repo root reaches uitests as %q", got)
	}
	cons, err := deriveSpecErr(p, "C-agentic-job-access", "construction")
	if err != nil {
		t.Fatal(err)
	}
	if hasCheck(cons, "command:test-discriminate") {
		t.Error("construction does not run the discrimination: its tests are generated at integration")
	}
}

// testgenOutputPaths is every path the real testgen writes for raw, repo-relative, sorted.
func testgenOutputPaths(t *testing.T, raw []byte, moduleDir string) []string {
	t.Helper()
	out, err := testgen.Generate(raw, testgen.Config{
		ModulePath: "github.com/mixofreality-studio/archistrator/server",
		UITestsDir: "../uitests/generated",
	})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, m := range []map[string][]byte{out.Generated} {
		for k := range m {
			paths = append(paths, path.Join(moduleDir, k))
		}
	}
	slices.Sort(paths)
	return paths
}

// scopeAdmits matches p against the edit-scope grammar ("**", "<dir>/**", literal) the
// way the edit-scope gate does, over the spec's component paths and extras.
func scopeAdmits(scope review.SpecEditScope, p string) bool {
	globs := slices.Clone(scope.Extra)
	for _, c := range scope.Components {
		globs = append(globs, c.Paths...)
	}
	return slices.ContainsFunc(globs, func(g string) bool { return projectstate.EditScopeGlobMatch(g, p) })
}

func TestTaskSpecForUnknownActivityOrTask(t *testing.T) {
	p := ownProject(t)
	if _, err := deriveSpecErr(p, "no-such-activity", "construction"); err == nil {
		t.Error("an unknown activity resolved")
	}
	if _, err := deriveSpecErr(p, "C-agentic-job-access", "no-such-task"); err == nil {
		t.Error("an unknown task resolved")
	}
}

func TestDefaultModelFollowsTheCharter(t *testing.T) {
	for _, class := range []string{"system-architect", "junior-developer", "project-manager"} {
		want, _ := methodassets.ModelForAgent(class)
		if got := projectstate.DefaultRateSpec(class).ModelID; got != want {
			t.Errorf("%s: %q, charter %q", class, got, want)
		}
	}
}

// TestEditScope_EveryPlannedPathIsInSomeTaskScope (FIX-053): every path a generator's manifest says
// it writes (appgen.AllConsumers, the emission of a fully built tree) that no test-code rule excludes
// is admitted by the edit scope of at least one task of at least one committed activity, so no
// generated file is outside every task's reach. All the unmatched paths are reported at once.
func TestEditScope_EveryPlannedPathIsInSomeTaskScope(t *testing.T) {
	p := todomvcProject(t)
	raw, err := conformance.Fixture("todomvc")
	if err != nil {
		t.Fatal(err)
	}
	var globs []string
	for _, it := range p.ActivityList.Model.(*projectstate.ActivityList).Activities {
		lc, err := projectstate.ActivityLifecycle(p, it.Name)
		if err != nil {
			continue
		}
		for _, task := range lc.Tasks {
			s, err := deriveSpecErr(p, it.Name, task.ID)
			if err != nil {
				continue
			}
			for _, c := range s.EditScope.Components {
				globs = append(globs, c.Paths...)
			}
			globs = append(globs, s.EditScope.Extra...)
		}
	}
	in := appgen.Input{Project: raw, ModulePath: "example.com/app", ModuleDir: p.ModuleDir, Config: appgen.DefaultConfig()}
	var unmatched []string
	for _, c := range appgen.AllConsumers() {
		outs, err := c.Plan(in)
		if err != nil {
			t.Fatalf("%s: Plan: %v", c.Name, err)
		}
		for _, path := range plan.Paths(outs, plan.Generated{}) {
			if projectstate.IsTestCodePath(path) {
				continue
			}
			if !slices.ContainsFunc(globs, func(g string) bool { return projectstate.EditScopeGlobMatch(g, path) }) {
				unmatched = append(unmatched, c.Name+": "+path)
			}
		}
	}
	if len(unmatched) > 0 {
		t.Errorf("%d planned generated path(s) lie outside the edit scope of every task:\n  %s", len(unmatched), strings.Join(unmatched, "\n  "))
	}
}

// TestTaskSpec_GeneratedIsThePlanOfItsConsumers (D6): an integrating Manager's spec names, as
// generated, exactly the Generated paths of the consumers its task runs (modelgen over its contracts,
// and the four composition consumers), and carries no generated-file glob any more.
func TestTaskSpec_GeneratedIsThePlanOfItsConsumers(t *testing.T) {
	p := todomvcProject(t)
	raw, err := conformance.Fixture("todomvc")
	if err != nil {
		t.Fatal(err)
	}
	s := deriveSpec(t, p, "C-list-manager", "integration")
	in := appgen.Input{Project: raw, ModulePath: "example.com/app", ModuleDir: p.ModuleDir, Config: appgen.DefaultConfig()}
	want := map[string]bool{}
	add := func(name string, only []string) {
		c, ok := appgen.ConsumerNamed(name)
		if !ok {
			t.Fatalf("no consumer %q", name)
		}
		in := in
		in.Only = only
		files, err := c.Emit(in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, path := range plan.Paths(plan.Outputs(files), plan.Generated{}) {
			want[path] = true
		}
	}
	if len(s.Contracts) == 0 {
		t.Fatal("an integrating Manager's spec names its contracts")
	}
	add("modelgen", s.Contracts)
	for _, name := range []string{"appgen temporal", "appgen clients", "appgen config", "appgen compose"} {
		add(name, nil)
	}
	got := slices.Clone(s.Generated)
	if !slices.IsSorted(got) {
		t.Errorf("Generated is not sorted: %v", got)
	}
	if wantSorted := slices.Sorted(maps.Keys(want)); !slices.Equal(got, wantSorted) {
		t.Errorf("Generated differs from the plan of its consumers:\n got  %v\n want %v", got, wantSorted)
	}
	for _, g := range s.EditScope.Extra {
		if strings.HasSuffix(g, generatedFilesGlobSuffix) {
			t.Errorf("the scope still carries the glob %q: generated files are named by the manifest", g)
		}
	}
}

// generatedFilesGlobSuffix is the generated-file glob the manifests replaced.
const generatedFilesGlobSuffix = "/**/*.gen.*"

// ---- helpers ----

// deriveSpecErr is TaskFactsFor + the review Engine, the path every caller of a task spec takes.
func deriveSpecErr(p *projectstate.Project, activity, task string) (review.TaskSpec, error) {
	facts, err := projectstate.TaskFactsFor(p, activity, task)
	if err != nil {
		return review.TaskSpec{}, err
	}
	raw, err := projectstate.EncodeProjectJSON(*p)
	if err != nil {
		return review.TaskSpec{}, err
	}
	return review.NewReviewEngine().DeriveTaskSpec(fweng.Context{}, string(raw), review.TaskFacts{
		Activity: facts.Activity, Task: facts.Task, ComponentID: facts.ComponentID, LifecycleKey: facts.LifecycleKey,
		Surface: string(facts.Surface),
		Model: review.SpecModelFacts{ID: facts.Model.ID, Source: facts.Model.Source, TokensIn: facts.Model.TokensIn,
			TokensOut: facts.Model.TokensOut, USD: facts.Model.USD},
		SlotRules: review.SlotRules{Slot: facts.SlotRules.Slot, Prefixes: facts.SlotRules.Prefixes},
	})
}

// deriveSpec is deriveSpecErr that fails the test on an error.
func deriveSpec(t *testing.T, p *projectstate.Project, activity, task string) review.TaskSpec {
	t.Helper()
	s, err := deriveSpecErr(p, activity, task)
	if err != nil {
		t.Fatalf("DeriveTaskSpec(%s, %s): %v", activity, task, err)
	}
	return s
}

// RULING-C: the declared module regenerations ride in the task spec, on exactly the service tasks
// that own the module they regenerate. A server service task carries the project's own
// `go mod tidy in server`; the method-assets entries (a workspace repo's) ride only on a task that
// owns a method-assets directory of that repo; a design, test-plan or frontend task carries none.
func TestTaskSpecCarriesTheDeclaredModuleRegenerations(t *testing.T) {
	p := ownProject(t)
	tidy := "go mod tidy in server"
	for _, task := range []string{"construction", "integration"} {
		s := deriveSpec(t, p, "C-agentic-job-access", task)
		if !slices.Equal(regenTitles(s), []string{tidy}) {
			t.Errorf("C-agentic-job-access/%s regenerations %v, want [%s] (no method-assets: the task does not own it)", task, regenTitles(s), tidy)
		}
		for _, r := range s.Regenerate {
			if r.Dir != "server" || !slices.Equal(r.Argv, []string{"go", "mod", "tidy"}) {
				t.Errorf("C-agentic-job-access/%s regeneration %+v", task, r)
			}
		}
	}
	// The owner of method-assets carries the server tidy and, after it, both declared platform
	// regenerations, each naming its repo by id.
	want := []string{
		tidy,
		"go mod tidy in @archistrator-platform/method-assets",
		"go run ./cmd/gen-scaffold-mod in @archistrator-platform/method-assets",
	}
	for _, task := range []string{"construction", "integration"} {
		if got := regenTitles(deriveSpec(t, p, "C-design-health-engine", task)); !slices.Equal(got, want) {
			t.Errorf("C-design-health-engine/%s regenerations %v, want %v", task, got, want)
		}
	}
	requireOnlyServiceBuildTasksRegenerate(t, p)
	design := deriveSpec(t, p, "requirements", designPrefixTasks(t, "requirements")[0])
	if len(design.Regenerate) != 0 {
		t.Errorf("a design task carries regenerations: %v", regenTitles(design))
	}
}

// requireOnlyServiceBuildTasksRegenerate: no task other than the service construction and
// integration of a component carries a regeneration.
func requireOnlyServiceBuildTasksRegenerate(t *testing.T, p *projectstate.Project) {
	t.Helper()
	for _, a := range allActivities(t, p) {
		l, ok := methodassets.LifecycleFor(projectstate.LifecycleKeyFor(a.typ, a.variant))
		if !ok {
			t.Fatalf("%s: no lifecycle", a.id)
		}
		for _, task := range l.Tasks {
			s, err := deriveSpecErr(p, a.id, task.ID)
			if err != nil {
				t.Fatalf("%s/%s: %v", a.id, task.ID, err)
			}
			serviceBuild := s.Identity.Command == "service-construction" || s.Identity.Command == "service-integration"
			if !serviceBuild && len(s.Regenerate) != 0 {
				t.Errorf("%s/%s (%s) carries regenerations %v; only a service build task may", a.id, task.ID, s.Identity.Command, regenTitles(s))
			}
		}
	}
}

func regenTitles(s review.TaskSpec) []string {
	var out []string
	for _, r := range s.Regenerate {
		out = append(out, r.Title)
	}
	return out
}

// specStr is an optional string of a spec's check source: "" when absent.
func specStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// specHashMust is the canonical hash of a spec (the Engine's TaskSpecHash).
func specHashMust(s review.TaskSpec) string {
	h, err := review.NewReviewEngine().TaskSpecHash(fweng.Context{}, s)
	if err != nil {
		panic(err)
	}
	return h
}

func ownProject(t *testing.T) *projectstate.Project {
	t.Helper()
	path, raw := ownProjectJSON(t)
	p, ok, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil || !ok {
		t.Fatalf("decode %s: ok=%v err=%v", path, ok, err)
	}
	return &p
}

// ownProjectJSON finds archistrator's committed project.json above the test directory
// and returns its path and bytes.
func ownProjectJSON(t *testing.T) (string, []byte) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		path := filepath.Join(dir, ".aiarch", "state", "project.json")
		if raw, err := os.ReadFile(path); err == nil {
			return path, raw
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no .aiarch/state/project.json above the test directory")
		}
		dir = parent
	}
}

type committedActivity struct {
	id      string
	typ     projectstate.ActivityType
	variant projectstate.TestingVariant
}

// allActivities classifies every committed activity-list item the way QueryActivityView
// does (ResolveConstructionRow over the plan's item).
func allActivities(t *testing.T, p *projectstate.Project) []committedActivity {
	t.Helper()
	list, ok := p.ActivityList.Model.(*projectstate.ActivityList)
	if !ok || list == nil {
		t.Fatal("the committed activity list did not decode")
	}
	var out []committedActivity
	for _, it := range list.Activities {
		row := p.ActivityExecution[it.Name]
		row.ActivityID = it.Name
		typ, variant, _, classified := projectstate.ResolveConstructionRow(row, it)
		if !classified {
			t.Fatalf("activity %s does not classify", it.Name)
		}
		out = append(out, committedActivity{id: it.Name, typ: typ, variant: variant})
	}
	return out
}

func firstActivityOfType(t *testing.T, p *projectstate.Project, typ string) string {
	t.Helper()
	for _, a := range allActivities(t, p) {
		if a.typ.String() == typ {
			return a.id
		}
	}
	t.Fatalf("no committed activity of type %s", typ)
	return ""
}

func setRateCardModel(t *testing.T, p *projectstate.Project, class, model string) {
	t.Helper()
	pa, ok := p.PlanningAssumptions.Model.(*projectstate.PlanningAssumptions)
	if !ok || pa == nil {
		t.Fatal("the committed planning assumptions did not decode")
	}
	card := make(map[string]projectstate.WorkerRateSpec, len(pa.RateCard)+1)
	maps.Copy(card, pa.RateCard)
	spec := card[class]
	spec.ModelID = model
	card[class] = spec
	cp := *pa
	cp.RateCard = card
	p.PlanningAssumptions.Model = &cp
}

func checkIDs(s review.TaskSpec) []string {
	out := make([]string, len(s.Checks))
	for i, c := range s.Checks {
		out[i] = c.ID
	}
	slices.Sort(out)
	return out
}

func hasCheck(s review.TaskSpec, id string) bool {
	return slices.ContainsFunc(s.Checks, func(c review.SpecCheck) bool { return c.ID == id })
}

func checkByID(t *testing.T, s review.TaskSpec, id string) review.SpecCheck {
	t.Helper()
	for _, c := range s.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no check %s in %v", id, checkIDs(s))
	return review.SpecCheck{}
}

func checkSortKey(c review.SpecCheck) string {
	order := map[string]string{projectstate.CheckKindRule: "0", projectstate.CheckKindCommand: "1", projectstate.CheckKindSmoke: "2", projectstate.CheckKindAdmission: "2", projectstate.CheckKindScenario: "3"}
	return order[c.Kind] + c.ID
}

// TestEditScopeGlobGrammar pins the one glob grammar TaskSpecFor emits and the
// edit-scope gate matches (R25): "**", "<dir>/**", or a literal repo-relative path.
func TestEditScopeGlobGrammar(t *testing.T) {
	for _, g := range []string{"**", "webApp/src/**", "server/go.mod", "server/cmd/server/hooks.go"} {
		if !projectstate.ValidEditScopeGlob(g) {
			t.Errorf("%q must be in the grammar", g)
		}
	}
	for _, g := range []string{"", "server/*.go", "server/**/x.go", "a?/**", "a[b]/**", "/abs/**", "dir/", "../x/**", "**/x"} {
		if projectstate.ValidEditScopeGlob(g) {
			t.Errorf("%q must be outside the grammar", g)
		}
	}
}

// TestTaskSpecForRefusesAGlobOutsideTheGrammar: a derived scope glob the gate could not
// match exactly (here, a contract's goPackage carrying a wildcard) fails the resolve.
func TestTaskSpecForRefusesAGlobOutsideTheGrammar(t *testing.T) {
	p := ownProject(t)
	sc := p.ServiceContracts["agenticJobAccess"]
	if sc.GoPackage == "" {
		t.Fatal("fixture: agenticJobAccess has no goPackage")
	}
	sc.GoPackage = "internal/resourceaccess/agentic*"
	p.ServiceContracts["agenticJobAccess"] = sc
	if _, err := deriveSpecErr(p, "C-agentic-job-access", "construction"); err == nil || !strings.Contains(err.Error(), "edit-scope glob") {
		t.Fatalf("want an edit-scope glob error, got %v", err)
	}
}

// FIX-040: every task of an activity carries the SAME activity edit scope — the union of
// its lifecycle tasks' scopes — so the gate can hold the branch's net diff to it whichever
// task is running. A frontend activity's union admits what its construction and integration
// tasks may change and still keeps the composition root out.
func TestTaskSpecActivityEditScopeIsTheLifecycleUnion(t *testing.T) {
	p := ownProject(t)
	lc, err := projectstate.ActivityLifecycle(p, "U-SPA-web-client")
	if err != nil {
		t.Fatal(err)
	}
	var union review.SpecEditScope
	for i, task := range lc.Tasks {
		s, err := deriveSpecErr(p, "U-SPA-web-client", task.ID)
		if err != nil {
			t.Fatalf("%s: %v", task.ID, err)
		}
		if i == 0 {
			union = s.ActivityEditScope
		} else if !sameScope(union, s.ActivityEditScope) {
			t.Fatalf("task %s carries a different activity scope: %+v vs %+v", task.ID, s.ActivityEditScope, union)
		}
		for _, g := range scopeGlobs(s.EditScope) {
			if !slices.Contains(scopeGlobs(union), g) {
				t.Errorf("the union lacks %s from task %s", g, task.ID)
			}
		}
	}
	if union.StateOnly || slices.Contains(scopeGlobs(union), "server/cmd/server/hooks.go") || slices.Contains(scopeGlobs(union), "**") {
		t.Fatalf("a frontend activity's union must admit its files and not the composition root: %+v", union)
	}
	if !slices.IsSorted(union.Extra) {
		t.Errorf("union extras are not sorted: %v", union.Extra)
	}
	design, err := deriveSpecErr(p, "requirements", designPrefixTasks(t, "requirements")[0])
	if err != nil {
		t.Fatal(err)
	}
	if !design.ActivityEditScope.StateOnly {
		t.Errorf("a design activity's union is state-only: %+v", design.ActivityEditScope)
	}
}

// TestTaskSpecActivityRegeneratesTestsIsTheLifecycleProperty pins that every task of an
// activity whose lifecycle has an integration task (its stp task included) carries
// activityRegeneratesTests, and that a design activity does not.
func TestTaskSpecActivityRegeneratesTestsIsTheLifecycleProperty(t *testing.T) {
	p := ownProject(t)
	for _, id := range []string{"U-SPA-web-client", "C-review-engine"} {
		lc, err := projectstate.ActivityLifecycle(p, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range lc.Tasks {
			s, err := deriveSpecErr(p, id, task.ID)
			if err != nil {
				t.Fatalf("%s/%s: %v", id, task.ID, err)
			}
			if !s.ActivityRegeneratesTests {
				t.Errorf("%s/%s: activityRegeneratesTests is false, but the lifecycle has an integration task", id, task.ID)
			}
		}
	}
	for _, task := range designPrefixTasks(t, "requirements") {
		s, err := deriveSpecErr(p, "requirements", task)
		if err != nil {
			t.Fatal(err)
		}
		if s.ActivityRegeneratesTests {
			t.Errorf("requirements/%s: a design activity regenerates no tests", task)
		}
	}
}

// scopeGlobs is every glob a scope admits, its components' and its extras'.
func scopeGlobs(scope review.SpecEditScope) []string {
	out := slices.Clone(scope.Extra)
	for _, c := range scope.Components {
		out = append(out, c.Paths...)
	}
	return out
}

// sameScope reports whether two scopes are identical.
func sameScope(a, b review.SpecEditScope) bool {
	return a.StateOnly == b.StateOnly && slices.Equal(a.Extra, b.Extra) &&
		slices.EqualFunc(a.Components, b.Components, func(x, y review.SpecScopeComponent) bool {
			return x.ID == y.ID && slices.Equal(x.Paths, y.Paths)
		})
}

// The null-subject run is one `go test` process per Go package and phase (testgen's generated
// TestDiscriminate runs a package's runs as subtests, D13), so its budget is each Go package's
// process allowance plus its runs times the in-process allowance, never a constant (a todomvc-sized
// module outlasted the flat 900 s cap of a scenario check). A machine client's runs launch the
// composed app each (a devstack boot per run), and a web scenario is still one scenario-host run per
// scenario, so those add the boot allowance (and, for a web run, the whole per-process allowance).
func TestDiscriminateBudgetScalesWithTheModulesRuns(t *testing.T) {
	p := ownProject(t)
	spec, err := deriveSpecErr(p, "C-agentic-job-access", "integration")
	if err != nil {
		t.Fatal(err)
	}
	pkgRuns := map[string]int{} // Go package -> runs batched into it (a client's are counted apart)
	runs, clientRuns, webRuns := 0, 0, 0
	for key, c := range p.ServiceContracts {
		layer := c.Layer
		if layer == "" {
			layer = c.Interface.Layer
		}
		scs, err := projectstate.ComponentScenarios(p, key)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, s := range scs {
			n += 1 + len(s.Stimuli)
		}
		runs += n
		switch client := strings.EqualFold(layer, "client"); {
		case client && c.GoPackage == "":
			webRuns += n
		case client:
			clientRuns += n
			pkgRuns[c.GoPackage] += 0 // the package still costs its process
		default:
			pkgRuns[c.GoPackage] += n
		}
	}
	if runs < 100 {
		t.Fatalf("the own project has %d discriminate runs; the test needs a module big enough to outgrow the flat budget", runs)
	}
	if clientRuns+webRuns == 0 {
		t.Fatal("the own project has no client scenario runs; the test needs one to hold the boot allowance")
	}
	want := clientRuns*(projectstate.DiscriminateInProcessRunSec+projectstate.DevstackBootSec) +
		webRuns*(projectstate.DiscriminateRunTimeoutSec+projectstate.DevstackBootSec)
	for pkg, n := range pkgRuns {
		if pkg != "" {
			want += projectstate.DiscriminatePackageSec + n*projectstate.DiscriminateInProcessRunSec
		}
	}
	got := checkByID(t, spec, "command:test-discriminate").TimeoutSec
	if got < want {
		t.Errorf("test-discriminate budget = %ds, want at least %ds (per-package process + in-process runs + client boots)", got, want)
	}
	// The speed-up is the point: one process per package, not one per run, so the budget is no
	// longer the per-process one (runs x DiscriminateRunTimeoutSec + client boots).
	if perProcess := runs*projectstate.DiscriminateRunTimeoutSec + (clientRuns+webRuns)*projectstate.DevstackBootSec; got >= perProcess {
		t.Errorf("test-discriminate budget = %ds, not below the one-process-per-run budget of %ds", got, perProcess)
	}
}

// TestTaskSpecProjectStateAccessOwnsTheStateVerbRig pins that archistrator can change its own
// in-run verbs: the component whose contract the aiarch-state-mcp binary fronts owns that
// binary's tree and builds it, and the arch gate's code stays out of every service task's scope
// (an allowlist entry lives in the owning package's tree).
func TestTaskSpecProjectStateAccessOwnsTheStateVerbRig(t *testing.T) {
	s := deriveSpec(t, ownProject(t), "C-project-state-access", "construction")
	for _, p := range []string{
		"server/cmd/aiarch-state-mcp/state.go",
		"server/cmd/aiarch-state-mcp/tools.go",
		"server/internal/resourceaccess/projectstate/projectstateaccess.go",
		"server/internal/resourceaccess/projectstate/encapsulation.allowlist",
	} {
		if !scopeAdmits(s.EditScope, p) {
			t.Errorf("the edit scope of C-project-state-access construction must admit %s: %+v", p, s.EditScope)
		}
	}
	for _, p := range []string{
		"server/internal/engine/review/reviewengine.go",
		"server/internal/engine/review/encapsulation.allowlist",
		"server/internal/arch_test.go",
	} {
		if scopeAdmits(s.EditScope, p) {
			t.Errorf("the edit scope of C-project-state-access construction must not admit %s: %+v", p, s.EditScope)
		}
	}
	build := checkByID(t, s, "command:build")
	if !slices.Contains(build.Source.Argv, "./cmd/aiarch-state-mcp/...") {
		t.Errorf("the rig must build in its owner's checks: %v", build.Source.Argv)
	}
}
