package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// appGeneratorModule is the platform module whose testgen prints the null-subject run's log.
const appGeneratorModule = "github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator"

// testgenDiscriminateLog is a real `testgen -discriminate` log: the golden the platform pins its own
// output to (cmd/testgen/testdata/discriminate.golden, TestDiscriminate_OutputGolden), read from the
// app-generator module this server resolves. It prints every line kind: TP-BROKEN, a survivor with its
// holes and the broken scenario it was not judged in, an unjudged op, TP-KILLED, a skip notice and the
// summary. A change to testgen's format changes this file at the pin bump, and the tests below break.
func testgenDiscriminateLog(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", appGeneratorModule)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -m %s: %v", appGeneratorModule, err)
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		t.Fatalf("go list -m %s: no module directory", appGeneratorModule)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "cmd", "testgen", "testdata", "discriminate.golden"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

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
