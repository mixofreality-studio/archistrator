package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/testgen"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// testgenDiscriminateLog is a real `testgen -discriminate` log: testgen.DiscriminateSampleLog, the
// golden the platform pins its own output to (TestDiscriminate_OutputGolden). It prints every line
// kind: TP-BROKEN, a survivor with its holes and the broken scenario it was not judged in, an unjudged
// op, TP-KILLED, a skip notice and the summary. A change to testgen's format changes it at the pin
// bump, and the tests below break.
func testgenDiscriminateLog(*testing.T) string { return testgen.DiscriminateSampleLog() }

func discriminateRunner(out string, runErr error) checkRunner {
	return checkRunner{root: "", outDir: "", now: time.Now,
		exec: func(context.Context, string, []string, ...string) ([]byte, error) {
			return []byte(out), runErr
		}}
}

func runDiscriminateCommand(t *testing.T, id, out string, runErr error) CheckResult {
	t.Helper()
	r := discriminateRunner(out, runErr)
	r.root, r.outDir = t.TempDir(), t.TempDir()
	return r.Run(context.Background(), []review.SpecCheck{
		{ID: id, Kind: projectstate.CheckKindCommand, Source: review.SpecCheckSource{Argv: []string{"make", "test-discriminate"}}, TimeoutSec: 5},
	})[0]
}

// The real log records exactly what testgen printed: one survivor per survivor line (with the scenarios
// that stimulate it, the holes expected to kill it and the broken scenarios it was not judged in), one
// unjudged op per unjudged line, one broken scenario per TP-BROKEN line, each in log order.
func TestDiscriminateRecordsTestgenLog(t *testing.T) {
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, testgenDiscriminateLog(t), errors.New("exit status 1"))
	wantSurvivors := []projectstate.DiscriminateSurvivor{{
		Contract: "orderManager", Operation: "PlaceOrder",
		Scenarios:   []string{"process-order-P1"},
		Holes:       []string{"process-order-P1/s1/expect", "process-order-P1/s1/effect"},
		NotJudgedIn: []string{"process-order-P2"},
	}}
	wantUnjudged := []projectstate.DiscriminateUnjudged{{Contract: "billingManager", Operation: "RecordPayment", Broken: []string{"process-order-P2"}}}
	wantBroken := []projectstate.DiscriminateBroken{
		{Contract: "billingManager", Scenario: "process-order-P2"},
		{Contract: "orderManager", Scenario: "process-order-P2"},
	}
	if res.Status != checkFail {
		t.Errorf("status %q, want fail", res.Status)
	}
	if !reflect.DeepEqual(res.Survivors, wantSurvivors) {
		t.Errorf("survivors %+v, want %+v", res.Survivors, wantSurvivors)
	}
	if !reflect.DeepEqual(res.Unjudged, wantUnjudged) {
		t.Errorf("unjudged %+v, want %+v", res.Unjudged, wantUnjudged)
	}
	if !reflect.DeepEqual(res.Broken, wantBroken) {
		t.Errorf("broken %+v, want %+v", res.Broken, wantBroken)
	}
}

// Every TP- line of the real log is one the parser knows: a survivor or an unjudged op
// (TP-DISCRIMINATE), a broken scenario (TP-BROKEN) or a kill (TP-KILLED, informational), and each
// TP-DISCRIMINATE and TP-BROKEN line becomes exactly one record. A line kind testgen adds, or a line
// whose shape changes, fails here instead of being skipped as noise.
func TestDiscriminateParserKnowsEveryTestgenLine(t *testing.T) {
	log := testgenDiscriminateLog(t)
	discriminate, broken := 0, 0
	for line := range strings.SplitSeq(log, "\n") {
		if !strings.HasPrefix(line, "TP-") {
			continue
		}
		switch {
		case strings.HasPrefix(line, discriminateSurvivorLine+" "):
			discriminate++
		case strings.HasPrefix(line, discriminateBrokenLine+" "):
			broken++
		case strings.HasPrefix(line, discriminateKilledLine+" "):
		default:
			t.Errorf("testgen printed a line kind the parser does not know: %q", line)
		}
		if strings.HasPrefix(line, discriminateSurvivorLine+" ") || strings.HasPrefix(line, discriminateBrokenLine+" ") || strings.HasPrefix(line, discriminateKilledLine+" ") {
			if _, ok := parseDiscriminateLine(line); !ok {
				t.Errorf("the parser does not read testgen's line %q", line)
			}
		}
	}
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, log, errors.New("exit status 1"))
	if got := len(res.Survivors) + len(res.Unjudged); got != discriminate {
		t.Errorf("%d TP-DISCRIMINATE lines became %d survivors and unjudged ops", discriminate, got)
	}
	if len(res.Broken) != broken {
		t.Errorf("%d TP-BROKEN lines became %d broken scenarios", broken, len(res.Broken))
	}
}

// The check's verdict follows what the log records: a survivor (or a broken scenario, or an op no
// scenario could judge) is red even when the command exits 0, so a wrapper that swallows testgen's exit
// status cannot pass a vacuous plan.
func TestDiscriminateSurvivorIsRedWhateverTheExit(t *testing.T) {
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, testgenDiscriminateLog(t), nil)
	if res.Status != checkFail || len(res.Survivors) == 0 {
		t.Fatalf("status %q survivors %+v, want fail with the survivors recorded", res.Status, res.Survivors)
	}
}

// A run whose every op is killed is green and records nothing: TP-KILLED is evidence, not a finding.
func TestDiscriminateKilledOnlyRunIsGreen(t *testing.T) {
	var killedOnly []string
	for line := range strings.SplitSeq(testgenDiscriminateLog(t), "\n") {
		if strings.HasPrefix(line, discriminateKilledLine+" ") {
			killedOnly = append(killedOnly, line)
		}
	}
	if len(killedOnly) == 0 {
		t.Fatal("the testgen log has no TP-KILLED line")
	}
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, strings.Join(killedOnly, "\n")+"\n", nil)
	if res.Status != checkPass || res.Survivors != nil || res.Unjudged != nil || res.Broken != nil {
		t.Fatalf("status %q survivors %+v unjudged %+v broken %+v, want pass and nil", res.Status, res.Survivors, res.Unjudged, res.Broken)
	}
}

// readLog reads a check log runDiscriminateCommand wrote (its outDir is outside its root, so the ref is
// the absolute path).
func readLog(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // a log this test wrote
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A marked line of no known shape (here the per-scenario line testgen printed before Task 6.6) is not
// noise: the check is red even on exit 0, and its output names the line.
func TestDiscriminateUnreadableLineIsRed(t *testing.T) {
	const old = "TP-DISCRIMINATE todoListAccess createList CreateList"
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, "discriminate: 1 scenario(s)\n"+old+"\n", nil)
	if res.Status != checkFail || res.Survivors != nil {
		t.Fatalf("status %q survivors %+v, want fail and no survivor recorded", res.Status, res.Survivors)
	}
	if res.OutputRef == nil {
		t.Fatal("no log written")
	}
	if got := checkLogTail(readLog(t, *res.OutputRef)); !strings.Contains(got, "unreadable null-subject line, not recorded: "+old) {
		t.Fatalf("the output does not name the unreadable line:\n%s", got)
	}
}

// A survivor stimulated by several scenarios, with holes from each and two broken scenarios it was not
// judged in, records every list whole and in order (the golden's survivor has one of each).
func TestDiscriminateMultiScenarioSurvivor(t *testing.T) {
	line := "TP-DISCRIMINATE listManager AddTodo: no scenario kills it (stimulated by add-P1, add-P2, edit-P1); " +
		"the assertions expected to kill it are add-P1/s1/expect, add-P2/s1/effect, edit-P1/s2/expect " +
		"(not judged in broken scenario(s): edit-P2, edit-P3)"
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, line+"\n", errors.New("exit status 1"))
	want := []projectstate.DiscriminateSurvivor{{
		Contract: "listManager", Operation: "AddTodo",
		Scenarios:   []string{"add-P1", "add-P2", "edit-P1"},
		Holes:       []string{"add-P1/s1/expect", "add-P2/s1/effect", "edit-P1/s2/expect"},
		NotJudgedIn: []string{"edit-P2", "edit-P3"},
	}}
	if !reflect.DeepEqual(res.Survivors, want) {
		t.Fatalf("survivors %+v, want %+v", res.Survivors, want)
	}
}

// run_checks shows each survivor (op, scenarios, holes) ahead of the log's tail, so the tail cap can
// never cut off what reportPlanDefect names.
func TestDiscriminateDigestPrecedesTheTail(t *testing.T) {
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, strings.Repeat("noise line\n", 5*tailLines)+testgenDiscriminateLog(t), errors.New("exit status 1"))
	digest := discriminateDigest(res)
	for _, want := range []string{
		"orderManager.PlaceOrder: scenarios process-order-P1; holes process-order-P1/s1/expect, process-order-P1/s1/effect; not judged in broken process-order-P2",
		"billingManager.RecordPayment: broken process-order-P2",
		"orderManager process-order-P2",
		"reportPlanDefect",
	} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest does not show %q:\n%s", want, digest)
		}
	}
	if discriminateDigest(CheckResult{CheckId: "command:vet", Status: checkFail}) != "" {
		t.Error("a result with no survivors, unjudged ops or broken scenarios has a digest")
	}
}

func TestDiscriminateOtherCommandCarriesNoSurvivors(t *testing.T) {
	res := runDiscriminateCommand(t, "command:vet", testgenDiscriminateLog(t), errors.New("exit status 1"))
	if res.Survivors != nil || res.Unjudged != nil || res.Broken != nil {
		t.Fatalf("command:vet carries survivors %+v unjudged %+v broken %+v", res.Survivors, res.Unjudged, res.Broken)
	}
}

// TestDiscriminateSurvivorsSurviveFailedOnlyAndRecord: --failed-only keeps a passing check's
// previous result unchanged, and the results file round-trips survivors exactly.
func TestDiscriminateSurvivorsSurviveFailedOnlyAndRecord(t *testing.T) {
	dir := t.TempDir()
	prev := []CheckResult{{CheckId: projectstate.DiscriminateCheckID, Kind: projectstate.CheckKindCommand, Status: checkFail,
		Survivors: []projectstate.DiscriminateSurvivor{{Contract: "c", Operation: "O", Scenarios: []string{"s"}, Holes: []string{"s/s1/expect"}, NotJudgedIn: []string{"t"}}},
		Unjudged:  []projectstate.DiscriminateUnjudged{{Contract: "c", Operation: "P", Broken: []string{"t"}}},
		Broken:    []projectstate.DiscriminateBroken{{Contract: "c", Scenario: "t"}}}}
	if err := writeCheckResults(dir, prev); err != nil {
		t.Fatal(err)
	}
	got, err := readPrevResults(dir)
	if err != nil || !reflect.DeepEqual(got[0].Survivors, prev[0].Survivors) || !reflect.DeepEqual(got[0].Unjudged, prev[0].Unjudged) || !slices.Equal(got[0].Broken, prev[0].Broken) {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	// a check that passed before is not re-run and keeps its verdict whole
	passed := []CheckResult{{CheckId: "command:vet", Kind: projectstate.CheckKindCommand, Status: checkPass}, prev[0]}
	r := discriminateRunner("", nil)
	r.root, r.outDir = t.TempDir(), filepath.Join(dir, "out")
	checks := []review.SpecCheck{
		{ID: "command:vet", Kind: projectstate.CheckKindCommand, Source: review.SpecCheckSource{Argv: []string{"x"}}},
		{ID: projectstate.DiscriminateCheckID, Kind: projectstate.CheckKindCommand, Source: review.SpecCheckSource{Argv: []string{"y"}}},
	}
	out := runSpecChecks(context.Background(), r, checks, passed, true)
	if len(out) != 2 || out[0].Status != checkPass || out[1].Survivors != nil || out[1].Unjudged != nil || out[1].Broken != nil {
		t.Fatalf("failed-only: %+v", out)
	}
	// and a still-red previous discriminate result re-runs and is judged afresh
	r = discriminateRunner(testgenDiscriminateLog(t), errors.New("exit status 1"))
	r.root, r.outDir = t.TempDir(), filepath.Join(dir, "out2")
	out = runSpecChecks(context.Background(), r, checks, passed, true)
	if len(out[1].Survivors) != 1 || len(out[1].Unjudged) != 1 || len(out[1].Broken) != 2 {
		t.Fatalf("failed-only rerun: %+v", out[1])
	}
}

// PLAT F7 a's line, verbatim from framework-go-app-generator cmd/testgen
// (TestDiscriminate_WaitingKillersLeaveTheOpUnjudged): an operation whose killing scenarios all wait on
// an unintegrated component.
const (
	waitingLine      = "TP-DISCRIMINATE listManager AddTodo: unjudged — waits on todo-list-access (C-todo-list-access): every scenario expected to kill it is skipped until it integrates (add-P2, add-P3)"
	waitingLineTwoOn = "TP-DISCRIMINATE listManager ClearDone: unjudged — waits on todo-list-access (C-todo-list-access), message-bus (C-message-bus): every scenario expected to kill it is skipped until it integrates (clear-P1)"
)

// An operation waiting on an unintegrated component is unjudged-waiting (final-review A6): read, never a
// survivor nor a broken-unjudged op (so never routed to reportPlanDefect), and no failure on its own
// (testgen exits 0 for it: the plan cannot cure a component that has not integrated). Each wait and
// scenario is recorded whole and in order.
func TestDiscriminateWaitingOpIsUnjudgedWaiting(t *testing.T) {
	for _, line := range []string{waitingLine, waitingLineTwoOn} {
		if _, ok := parseDiscriminateLine(line); !ok {
			t.Errorf("the parser does not read testgen's line %q", line)
		}
	}
	res := runDiscriminateCommand(t, projectstate.DiscriminateCheckID,
		"TP-KILLED listManager OpenList: killed by open-P1\n"+waitingLine+"\n"+waitingLineTwoOn+"\n", nil)
	want := []projectstate.DiscriminateWaiting{
		{Contract: "listManager", Operation: "AddTodo", WaitsOn: []string{"todo-list-access (C-todo-list-access)"}, Scenarios: []string{"add-P2", "add-P3"}},
		{Contract: "listManager", Operation: "ClearDone", WaitsOn: []string{"todo-list-access (C-todo-list-access)", "message-bus (C-message-bus)"}, Scenarios: []string{"clear-P1"}},
	}
	if res.Status != checkPass {
		t.Errorf("status %q, want pass: an op waiting on an unintegrated component is no failure of the plan", res.Status)
	}
	if !reflect.DeepEqual(res.Waiting, want) {
		t.Errorf("waiting %+v, want %+v", res.Waiting, want)
	}
	if res.Survivors != nil || res.Unjudged != nil || res.Broken != nil {
		t.Errorf("a waiting op was recorded as survivor %+v / unjudged %+v / broken %+v", res.Survivors, res.Unjudged, res.Broken)
	}
	digest := discriminateDigest(res)
	for _, w := range []string{
		"Waiting operations",
		"listManager.AddTodo: waits on todo-list-access (C-todo-list-access); scenarios add-P2, add-P3",
		"listManager.ClearDone: waits on todo-list-access (C-todo-list-access), message-bus (C-message-bus); scenarios clear-P1",
	} {
		if !strings.Contains(digest, w) {
			t.Errorf("the digest does not show %q:\n%s", w, digest)
		}
	}
	if strings.Contains(digest, "reportPlanDefect") {
		t.Errorf("a digest of waiting ops alone sends the engineer to reportPlanDefect:\n%s", digest)
	}
	// Beside a survivor, a waiting op asks nothing of the plan defect report: naming the survivor's hole is
	// enough to admit it.
	red := runDiscriminateCommand(t, projectstate.DiscriminateCheckID, waitingLine+"\n"+
		"TP-DISCRIMINATE "+pdContract+" OpA: no scenario kills it (stimulated by a); the assertions expected to kill it are a/s1/expect\n", errors.New("exit status 1"))
	if len(red.Waiting) != 1 || len(red.Survivors) != 1 {
		t.Fatalf("waiting %+v survivors %+v, want one of each", red.Waiting, red.Survivors)
	}
	run := pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"), red)
	if err := projectstate.AdmitPlanDefects(pdReport("a"), nil, run, nil); err != nil {
		t.Errorf("a waiting op beside the reported survivor refused the report: %v", err)
	}
}

// ---- AdmitPlanDefects ----

const pdContract = "todoListAccess"

func pdScenario(id, status string) projectstate.CheckResult {
	c := pdContract
	return projectstate.CheckResult{CheckId: "scenario:" + pdContract + ":" + id, Kind: projectstate.CheckKindScenario, Status: status, Contract: &c}
}

// pdCmd is a command result; each survivor is one surviving operation of pdContract, written as the
// comma-joined scenarios that stimulate it ("a" or "a,b"), and named Op<scenarios>.
func pdCmd(id, status string, survivors ...string) projectstate.CheckResult {
	r := projectstate.CheckResult{CheckId: "command:" + id, Kind: projectstate.CheckKindCommand, Status: status}
	for _, s := range survivors {
		r.Survivors = append(r.Survivors, projectstate.DiscriminateSurvivor{Contract: pdContract, Operation: "Op" + s, Scenarios: strings.Split(s, ",")})
	}
	return r
}

// pdDisc is the discriminate result with survivors and broken scenarios of pdContract.
func pdDisc(status string, survivors, broken []string) projectstate.CheckResult {
	r := pdCmd("test-discriminate", status, survivors...)
	for _, b := range broken {
		r.Broken = append(r.Broken, projectstate.DiscriminateBroken{Contract: pdContract, Scenario: b})
	}
	return r
}

// pdHoledSurvivor is a failed discriminate result with one survivor of pdContract, Op, stimulated by
// scenarios and naming holes as the assertions expected to kill it.
func pdHoledSurvivor(scenarios, holes []string) projectstate.CheckResult {
	r := pdCmd("test-discriminate", "fail")
	r.Survivors = []projectstate.DiscriminateSurvivor{{Contract: pdContract, Operation: "Op", Scenarios: scenarios, Holes: holes}}
	return r
}

// pdUnjudged adds an operation of pdContract that the broken scenarios alone stimulate.
func pdUnjudged(r projectstate.CheckResult, broken ...string) projectstate.CheckResult {
	r.Unjudged = append(r.Unjudged, projectstate.DiscriminateUnjudged{Contract: pdContract, Operation: "Unjudged", Broken: broken})
	return r
}

// pdReport is one report naming each scenario's first expect hole (<scenario>/s1/expect).
func pdReport(scenarios ...string) []projectstate.PlanDefectReport {
	holes := make([]string, 0, len(scenarios))
	for _, s := range scenarios {
		holes = append(holes, s+"/s1/expect")
	}
	return []projectstate.PlanDefectReport{{ID: "r1:" + pdContract, Contract: pdContract, Holes: holes, Scenarios: projectstate.PlanDefectScenarios(holes), Baseline: map[string]string{}}}
}

func pdRun(results ...projectstate.CheckResult) *projectstate.CheckRun {
	return &projectstate.CheckRun{Results: results}
}

func TestAdmitPlanDefects(t *testing.T) {
	noVerdict := true
	upheldPrior := []projectstate.PlanDefectReport{{Contract: pdContract, Holes: []string{"a/s1/expect"}, Scenarios: []string{"a"}, Baseline: map[string]string{pdContract + ":a/s1/expect": "d1"}}}
	cases := []struct {
		name    string
		reports []projectstate.PlanDefectReport
		prior   []projectstate.PlanDefectReport
		run     *projectstate.CheckRun
		current map[string]string
		want    string // "" admitted, else a substring of the refusal
		today   string // what today's delivery predicate says: "same" or the difference
	}{
		{name: "no run", reports: pdReport("a"), run: nil, want: "no check run", today: "same"},
		{name: "old shape admitted", reports: pdReport("a"),
			run:  pdRun(pdCmd("build", "pass"), pdScenario("a", "fail"), pdScenario("b", "pass")),
			want: "", today: "same"},
		{name: "survivor-only report admitted", reports: pdReport("a"),
			run: pdRun(pdCmd("build", "pass"), pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdCmd("test-discriminate", "fail", "a")),
			want: "", today: "REFUSED today (named but passed; discriminate red and not named)"},
		{name: "RUN-031 shape: survivors plus verdict failures admitted", reports: pdReport("a", "c"),
			run: pdRun(pdCmd("build", "pass"), pdScenario("a", "pass"), pdScenario("b", "pass"), pdScenario("c", "fail"),
				pdCmd("test-discriminate", "fail", "a")),
			want: "", today: "REFUSED today (named but passed; discriminate red and not named)"},
		{name: "survivor with unrelated red refused", reports: pdReport("a"),
			run: pdRun(pdCmd("vet", "fail"), pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdCmd("test-discriminate", "fail", "a")),
			want: "command:vet is red and not named", today: "same (refused)"},
		{name: "unnamed survivor refused", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdCmd("test-discriminate", "fail", "a", "b")),
			want: "survivor " + pdContract + ".Opb (stimulated by scenario:" + pdContract + ":b)", today: "same (refused)"},
		{name: "survivor op is accounted for by one named scenario of those stimulating it", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdCmd("test-discriminate", "fail", "a,b")),
			want: "", today: "REFUSED today (no survivor recorded: the per-op line was not parsed)"},
		{name: "named survivor scenario passed is excused", reports: pdReport("b"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdCmd("test-discriminate", "fail", "a,b")),
			want: "", today: "REFUSED today (no survivor recorded: the per-op line was not parsed)"},
		{name: "survivor accounted for by naming one of its killing holes", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdHoledSurvivor([]string{"a", "b"}, []string{"b/s1/expect", "a/s1/expect"})),
			want: "", today: "REFUSED today (no survivor recorded: the per-op line was not parsed)"},
		{name: "survivor with killing holes refused when its scenario is named by another hole", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdHoledSurvivor([]string{"a"}, []string{"a/s2/expect"})),
			want: "survivor " + pdContract + ".Op whose killing holes (a/s2/expect) are none of them named", today: "same (refused)"},
		{name: "unjudged op of named broken scenarios admitted", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "fail"), pdScenario("b", "pass"),
				pdUnjudged(pdDisc("fail", nil, []string{"a"}), "a")),
			want: "", today: "same"},
		{name: "unjudged op with no broken scenario recorded refused", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "fail"), pdScenario("b", "pass"),
				pdUnjudged(pdDisc("fail", nil, nil), "b")),
			want: "red with unjudged " + pdContract + ".Unjudged (broken: scenario:" + pdContract + ":b)", today: "REFUSED today, but as red and not named"},
		{name: "named passed non-survivor refused", reports: pdReport("a"),
			run:  pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"), pdCmd("test-discriminate", "pass")),
			want: "named but passed", today: "same (refused)"},
		{name: "named passed while another survived refused", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdCmd("test-discriminate", "fail", "b")),
			want: "named but passed", today: "same (refused)"},
		{name: "discriminate red without survivors refused", reports: pdReport("a"),
			run:  pdRun(pdScenario("a", "fail"), pdScenario("b", "pass"), pdCmd("test-discriminate", "fail")),
			want: "command:test-discriminate is red and not named", today: "same (refused)"},
		{name: "discriminate timeout with survivors refused", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdCmd("test-discriminate", "timeout", "a")),
			want: "not a recorded failure", today: "same (refused)"},
		{name: "RUN-032 shape: broken scenarios only, all named, admitted", reports: pdReport("a", "c"),
			run: pdRun(pdCmd("build", "pass"), pdScenario("a", "fail"), pdScenario("b", "pass"), pdScenario("c", "fail"),
				pdDisc("fail", nil, []string{"a", "c"})),
			want: "", today: "REFUSED today (discriminate red and not named)"},
		{name: "broken plus survivors all named admitted", reports: pdReport("a", "c"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"), pdScenario("c", "fail"),
				pdDisc("fail", []string{"a"}, []string{"c"})),
			want: "", today: "REFUSED today (named but passed; discriminate red and not named)"},
		{name: "unnamed broken refused", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "fail"), pdScenario("b", "pass"),
				pdDisc("fail", nil, []string{"a", "b"})),
			want: "red with broken scenario scenario:" + pdContract + ":b which is not named", today: "REFUSED today, but as red and not named"},
		{name: "unnamed survivor refused before broken", reports: pdReport("a", "c"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"), pdScenario("c", "fail"),
				pdDisc("fail", []string{"a", "b"}, []string{"c"})),
			want: "red with survivor " + pdContract + ".Opb", today: "same (refused)"},
		{name: "named broken but discriminate timeout refused", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "fail"), pdScenario("b", "pass"),
				pdDisc("timeout", nil, []string{"a"})),
			want: "not a recorded failure", today: "REFUSED today, but as red and not named"},
		{name: "named broken plus red vet refused", reports: pdReport("a"),
			run: pdRun(pdCmd("vet", "fail"), pdScenario("a", "fail"), pdScenario("b", "pass"),
				pdDisc("fail", nil, []string{"a"})),
			want: "command:vet is red and not named", today: "same (refused)"},
		{name: "broken scenario named but passed refused", reports: pdReport("a"),
			run: pdRun(pdScenario("a", "pass"), pdScenario("b", "pass"),
				pdDisc("fail", nil, []string{"a"})),
			want: "named but passed", today: "same (refused)"},
		{name: "skip not named refused", reports: pdReport("a"),
			run:  pdRun(pdScenario("a", "fail"), pdScenario("b", "pass"), pdCmd("build", "skip")),
			want: "was skipped", today: "same (refused)"},
		{name: "named timeout refused", reports: pdReport("a"),
			run:  pdRun(pdScenario("a", "timeout"), pdScenario("b", "pass")),
			want: "not a recorded failure", today: "same (refused)"},
		{name: "named no verdict refused", reports: pdReport("a"),
			run: func() *projectstate.CheckRun {
				a := pdScenario("a", "fail")
				a.NoVerdict = &noVerdict
				return pdRun(a, pdScenario("b", "pass"))
			}(),
			want: "no verdict", today: "same (refused)"},
		{name: "named with no result refused", reports: pdReport("a", "z"),
			run:  pdRun(pdScenario("a", "fail"), pdScenario("b", "pass")),
			want: "holds no failure", today: "same (refused)"},
		{name: "every scenario red refused", reports: pdReport("a", "b"),
			run:  pdRun(pdScenario("a", "fail"), pdScenario("b", "fail")),
			want: "every scenario of " + pdContract + " failed", today: "same (refused)"},
		{name: "upheld unchanged refused", reports: pdReport("a"), prior: upheldPrior,
			run:     pdRun(pdScenario("a", "fail"), pdScenario("b", "pass")),
			current: map[string]string{pdContract + ":a/s1/expect": "d1"},
			want:    "upheld", today: "same (refused)"},
		{name: "changed binding since is admitted", reports: pdReport("a"), prior: upheldPrior,
			run:     pdRun(pdScenario("a", "fail"), pdScenario("b", "pass")),
			current: map[string]string{pdContract + ":a/s1/expect": "d2"},
			want:    "", today: "same"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := projectstate.AdmitPlanDefects(c.reports, c.prior, c.run, c.current)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused %v; today: %s", err, c.today)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("got %v, want a refusal containing %q", err, c.want)
			}
			t.Logf("today's delivery predicate: %s", c.today)
		})
	}
}
