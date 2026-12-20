package main

// freshplankey_test.go is the regression for the wall RUN-008 hit: a fresh project's component
// id is kebab-case and its contract key camelCase, and a plan filed under the id made testgen
// write verdicts to test-results/<id> while run_checks read test-results/<contract>, so every
// scenario reported "no verdict recorded". It uses the plan and the contract an agent really
// recorded in that run (testdata/fresh/run008.*), recorded through the verb under the kebab id.

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

const (
	run008Activity  = "C-change-notice-access"
	run008Component = "change-notice-access"
	run008Contract  = "changeNoticeAccess"
)

// run008State is the state document as the plan's task found it: the contract recorded, no plan
// yet, and none of the run's own check evidence.
func run008State(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "run008.project.json"))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	top["phaseArtifacts"].(map[string]any)["testPlan"] = map[string]any{}
	delete(top, "testingState")
	var anyProject projectstate.ProjectID
	mid, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	mid = conformClientDesign(t, mid)
	proj, _, err := projectstate.DecodeProjectJSON(mid, anyProject)
	if err != nil {
		t.Fatal(err)
	}
	out, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// run008Contracts is the contract key of each RUN-008 component whose plan the fixture keeps.
var run008Contracts = map[string]string{run008Component: run008Contract, "list-record-access": "listRecordAccess"}

func run008Plan(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "run008.plan."+name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	// RUN-008's agent filed its plans under the kebab ids; a fill names its contract key (S6, Task 6.12).
	if want := run008Contracts[name]; plan["contract"] != want {
		t.Fatalf("the %s plan must be the fill of contract %q, got %v", name, want, plan["contract"])
	}
	return plan
}

func recordedPlans(t *testing.T, repo string) map[string]struct {
	Contract string `json:"contract"`
} {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repo, ".aiarch/state/project.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		PhaseArtifacts struct {
			TestPlan map[string]struct {
				Contract string `json:"contract"`
			} `json:"testPlan"`
		} `json:"phaseArtifacts"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.PhaseArtifacts.TestPlan
}

// A plan is filed only under its contract key (a kebab id, the way RUN-008's agent filed its plan, is
// refused: TP-KEY is unrepresentable since S6), and integration's real scenario checks then find every
// verdict under that key, green. The component is the conformance fixture's TodoListAccess, its plan
// the fixture's own fill.
func TestFreshPlanRecordedUnderItsIDRunsGreen(t *testing.T) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(freshState(t), &top); err != nil {
		t.Fatal(err)
	}
	var artifacts struct {
		TestPlan map[string]map[string]any `json:"testPlan"`
		UIDesign json.RawMessage           `json:"uiDesign"`
	}
	if err := json.Unmarshal(top["phaseArtifacts"], &artifacts); err != nil {
		t.Fatal(err)
	}
	plan := artifacts.TestPlan[freshContract]
	if plan == nil {
		t.Fatalf("the fixture has no plan for %s", freshContract)
	}
	planned := len(artifacts.TestPlan)
	delete(artifacts.TestPlan, freshContract)
	var err error
	if top["phaseArtifacts"], err = json.Marshal(artifacts); err != nil {
		t.Fatal(err)
	}
	state, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	// Every other component is built and integrated; this one's plan is the stp task's to record.
	repo := integratedRepoFrom(t, state)
	s := &Session{Mode: jobModeConstruct, StateRoot: repo, ActivityID: freshActivity, TaskID: "stp", ComponentID: freshComponent, git: runGit}
	if err := s.recordPhaseArtifact(freshComponent, map[string]any{"testPlan": plan}); err == nil || !strings.Contains(err.Error(), "no serviceContracts key") {
		t.Fatalf("a plan under the kebab id must be refused, got %v", err)
	}
	if err := s.recordPhaseArtifact(freshContract, map[string]any{"testPlan": plan}); err != nil {
		t.Fatal(err)
	}
	plans := recordedPlans(t, repo)
	if p, ok := plans[freshContract]; !ok || p.Contract != freshContract || len(plans) != planned {
		t.Fatalf("the plan must be filed under the contract key, got %+v", plans)
	}

	inRepo(t, repo, "make", "gen-tests")
	inRepo(t, repo, "go", "mod", "tidy")
	inRepo(t, repo, "git", "add", "-A")
	inRepo(t, repo, "git", "commit", "-q", "-m", "bind the component")

	runIntegrationScenarios(t, repo)
	if _, err := os.Stat(filepath.Join(repo, "test-results", freshContract, "results.json")); err != nil {
		t.Errorf("the verdicts must land under the contract key: %v", err)
	}
}

// runIntegrationScenarios gates the integration's scenario checks (plus the gen-tests drift
// check) in repo and requires every verdict green.
func runIntegrationScenarios(t *testing.T, repo string) {
	t.Helper()
	spec := activitySpec(t, repo, freshActivity, "integration")
	kept := spec.Checks[:0:0]
	for _, c := range spec.Checks {
		if c.Kind == projectstate.CheckKindScenario || c.ID == "command:gen-tests-check" {
			kept = append(kept, c)
		}
	}
	scenarios := len(kept) - 1
	if scenarios < 1 {
		t.Fatalf("integration has no scenario checks: %+v", spec.Checks)
	}
	spec.Checks = kept
	statuses, logs := gate(t, repo, spec)
	requirePassed(t, statuses, logs)
	if len(statuses) != scenarios+1 {
		t.Errorf("got %d results, want %d", len(statuses), scenarios+1)
	}
}

// The archived list-record-access plan is refused before its contract exists: a plan with no
// contract has nothing to be filed under. Once the contract is recorded it is filed under the
// contract key.
func TestFreshPlanWithoutItsContractIsRefused(t *testing.T) {
	repo := bornRepo(t, run008State(t))
	s := &Session{Mode: jobModeConstruct, StateRoot: repo, ActivityID: "C-list-record-access", TaskID: "stp", ComponentID: "list-record-access", git: runGit}
	plan := run008Plan(t, "list-record-access")
	err := s.recordPhaseArtifact("listRecordAccess", map[string]any{"testPlan": plan})
	if err == nil || !strings.Contains(err.Error(), "no serviceContracts key") {
		t.Fatalf("got %v, want a refusal", err)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "run008.contract.list-record-access.json"))
	if err != nil {
		t.Fatal(err)
	}
	var contract map[string]any
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	s.ActivityID = "C-list-record-access"
	if err := s.recordServiceContract(contract); err != nil {
		t.Fatal(err)
	}
	if err := s.recordPhaseArtifact("listRecordAccess", map[string]any{"testPlan": plan}); err != nil {
		t.Fatal(err)
	}
	if p, ok := recordedPlans(t, repo)["listRecordAccess"]; !ok || p.Contract != "listRecordAccess" {
		t.Fatalf("the plan must be filed under the contract key, got %+v", recordedPlans(t, repo))
	}
}

// Integration's allegation carries what the verb stamps, so the agent cannot report for another
// attempt or set the baseline it is judged against, and it refuses what no run could make good.
func TestFreshReportPlanDefect(t *testing.T) {
	repo := bornRepo(t, run008State(t))
	s := &Session{Mode: jobModeConstruct, StateRoot: repo, ActivityID: run008Activity, TaskID: "stp", ComponentID: run008Component, git: runGit}
	if err := s.recordPhaseArtifact(run008Contract, map[string]any{"testPlan": run008Plan(t, run008Component)}); err != nil {
		t.Fatal(err)
	}
	const scenarioID = "add-a-todo-P1"
	const holeID = scenarioID + "/s1/expect"
	valid := reportPlanDefectInput{Contract: run008Contract, Holes: []string{holeID}, Rationale: "clause 2 refuses an empty owner"}

	s.TaskID = "integration"
	if err := s.reportPlanDefect(valid); err == nil || !strings.Contains(err.Error(), "attempt") {
		t.Errorf("with no ambient attempt the verb must refuse, got %v", err)
	}
	const revision = run008Activity + ":integration:3"
	t.Setenv(envRevision, revision)
	assertReportRefusals(t, s, holeID)
	s.TaskID = "construction"
	if err := s.reportPlanDefect(valid); err == nil || !strings.Contains(err.Error(), "no test plan") {
		t.Errorf("a task with no route must be refused, got %v", err)
	}
	s.TaskID = "integration"
	if err := s.reportPlanDefect(valid); err != nil {
		t.Fatal(err)
	}
	if err := s.reportPlanDefect(valid); err != nil {
		t.Fatal(err)
	}
	assertReportStamped(t, s, revision, holeID)
}

// "Binding stands" is a legal answer to a report, and the job fails a run that leaves the branch
// where it was, so an unchanged re-record must still advance it, with the plan's digests unmoved:
// they are how the upheld binding is recognised and the re-plan judged.
func TestFreshPlanReRecordedUnchangedAdvancesTheBranch(t *testing.T) {
	repo := bornRepo(t, run008State(t))
	session := func() *Session {
		return &Session{Mode: jobModeConstruct, StateRoot: repo, ActivityID: run008Activity, TaskID: "stp", ComponentID: run008Component, git: runGit}
	}
	plan := run008Plan(t, run008Component)
	first := session()
	if err := first.recordPhaseArtifact(run008Contract, map[string]any{"testPlan": plan}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.publishDraft("the plan"); err != nil {
		t.Fatal(err)
	}
	digests := func() map[string]string {
		proj, _, err := session().readProject()
		if err != nil {
			t.Fatal(err)
		}
		d, err := projectstate.PlanHoleDigests(&proj, []string{run008Contract})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	before, tip := digests(), inRepo(t, repo, "git", "rev-parse", "HEAD")

	redraft := session()
	if _, err := redraft.publishDraft("nothing recorded"); err == nil {
		t.Fatal("a redraft that records nothing must be refused, which is why the prompt says to re-record")
	}
	if err := redraft.recordPhaseArtifact(run008Contract, map[string]any{"testPlan": run008Plan(t, run008Component)}); err != nil {
		t.Fatal(err)
	}
	if _, err := redraft.publishDraft("binding stands"); err != nil {
		t.Fatal(err)
	}
	if got := inRepo(t, repo, "git", "rev-parse", "HEAD"); got == tip {
		t.Error("the branch did not advance, so the job would fail the redraft")
	}
	if !maps.Equal(before, digests()) {
		t.Error("re-recording an unchanged plan moved its digests, so the binding would read as changed")
	}
}

// assertReportRefusals checks what the verb refuses whatever the run says.
func assertReportRefusals(t *testing.T, s *Session, holeID string) {
	t.Helper()
	for name, tc := range map[string]struct {
		in   reportPlanDefectInput
		want string
	}{
		"no rationale":     {reportPlanDefectInput{Contract: run008Contract, Holes: []string{holeID}}, "rationale"},
		"no holes":         {reportPlanDefectInput{Contract: run008Contract, Rationale: "x"}, "hole ids"},
		"another contract": {reportPlanDefectInput{Contract: "ghostAccess", Holes: []string{holeID}, Rationale: "x"}, "not one of this activity's contracts"},
		"an unknown hole":  {reportPlanDefectInput{Contract: run008Contract, Holes: []string{"ghost-P1/s1/expect"}, Rationale: "x"}, "answers no hole"},
		"a hole twice":     {reportPlanDefectInput{Contract: run008Contract, Holes: []string{holeID, holeID}, Rationale: "x"}, "named twice"},
	} {
		if err := s.reportPlanDefect(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want a refusal naming %q", name, err, tc.want)
		}
	}
}

// assertReportStamped checks the one report on the document: the verb's stamps, a baseline over
// every answer, and that it alone may write one and that its digests survive the workflow boundary.
func assertReportStamped(t *testing.T, s *Session, revision, holeID string) {
	t.Helper()
	proj, _, err := s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	if proj.TestingState == nil || len(proj.TestingState.PlanDefects) != 1 {
		t.Fatalf("a repeat under one attempt must replace: %+v", proj.TestingState)
	}
	got := proj.TestingState.PlanDefects[0]
	if got.ID != revision+":"+run008Contract || got.Revision != revision || got.Activity != run008Activity || got.Task != "integration" {
		t.Errorf("the verb's stamps are wrong: %+v", got)
	}
	digests, err := projectstate.PlanHoleDigests(&proj, []string{run008Contract})
	if err != nil {
		t.Fatal(err)
	}
	if len(digests) == 0 || len(got.Baseline) != len(digests) || got.Baseline[run008Contract+":"+holeID] != digests[run008Contract+":"+holeID] {
		t.Errorf("the baseline must digest every answer: %v vs %v", got.Baseline, digests)
	}
	assertOnlyTheSystemWritesEvidence(t, s)
	assertDigestsCrossTheBoundary(t, proj, digests)
}

// assertOnlyTheSystemWritesEvidence: both agent-facing verbs reach the routing that stores a report
// and a run, so both must refuse them, or an agent could forge the attempt or the baseline.
func assertOnlyTheSystemWritesEvidence(t *testing.T, s *Session) {
	t.Helper()
	for field, want := range map[string]string{"PlanDefect": "reportPlanDefect", "CheckRun": "record-check-run"} {
		forged := map[string]any{field: map[string]any{"id": "forged"}}
		if err := s.recordTestingState(forged); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("recordTestingState must refuse %s, got %v", field, err)
		}
		if err := s.recordPhaseArtifact("k", forged); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("recordPhaseArtifact must refuse %s, got %v", field, err)
		}
	}
}

// assertDigestsCrossTheBoundary: a workflow reads the plan's digests through the envelope, which
// does not carry the plans, and they must read as what the verb took as the baseline.
func assertDigestsCrossTheBoundary(t *testing.T, proj projectstate.Project, digests map[string]string) {
	t.Helper()
	env, err := projectstate.EncodeProject(proj)
	if err != nil {
		t.Fatal(err)
	}
	through, err := env.Decode()
	if err != nil {
		t.Fatal(err)
	}
	same, err := projectstate.PlanHoleDigests(&through, []string{run008Contract})
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range digests {
		if same[k] != v {
			t.Errorf("the digest of %s changed across the workflow boundary", k)
		}
	}
}

// A rule the document waives still refuses a test plan's write: a waiver is a conscious exception to
// committed state, never to a plan being written (ruling 2 of Task 6.12; under the waivers a wrong-key or
// emptied plan recorded). RUN-008's plan, with its only assertion on ReadChangeNoticeChannel (add-a-todo-P1
// s2) stating the null's own answer, trips DISC/kill (no assertion tells a broken read from a working
// one). The replayed run waives DISC, and the record is refused naming DISC all the same; the plan as
// RUN-008 filled it records. (The trip was once a copy of the first rewording scenario onto the second,
// a DISC/separate; since framework-go v0.67.0, PLAT 4fbc7099, a Separate is owed only where the subject
// can affect the decision, and changeNoticeAccess affects none, so its form owes no Separate at all.)
func TestPlanWrite_WaivedRuleIsStillRefused(t *testing.T) {
	record := func(t *testing.T, plan map[string]any) error {
		t.Helper()
		repo := bornRepo(t, run008State(t))
		s := &Session{Mode: jobModeConstruct, StateRoot: repo, ActivityID: run008Activity, TaskID: "stp", ComponentID: run008Component, git: runGit}
		return s.recordPhaseArtifact(run008Contract, map[string]any{"testPlan": plan})
	}
	proj, _, err := projectstate.DecodeProjectJSON(run008State(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(proj.RuleWaivers, func(w projectstate.RuleWaiver) bool { return w.Rule == "DISC" }) {
		t.Fatal("RUN-008 no longer waives DISC: the test has no waiver to hold the write to")
	}
	if err := record(t, run008Plan(t, run008Component)); err != nil {
		t.Fatalf("RUN-008's plan must record: %v", err)
	}
	plan := run008Plan(t, run008Component)
	const readExpect = "add-a-todo-P1/s2/expect" // the plan's one step on ReadChangeNoticeChannel
	holes := plan["holes"].(map[string]any)
	if _, ok := holes[readExpect]; !ok {
		t.Fatalf("RUN-008's plan no longer answers %s: the test has no assertion to empty", readExpect)
	}
	holes[readExpect] = map[string]any{"kind": "returns", "model": map[string]any{"value": ""}} // the null's zero result
	if err := record(t, plan); err == nil || !strings.Contains(err.Error(), "[DISC]") {
		t.Fatalf("a waived rule must still refuse the plan's write, naming DISC; got %v", err)
	}
}
