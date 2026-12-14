package main

// allred_test.go — BENCH-0A07 C: a plan defect that breaks every scenario of a contract is admitted
// when every one of them failed on a clean assertion mismatch (the component answered, and the plan's
// expect contradicts the answer), and refused for anything that points at wiring or a hook. The shape is
// the authorizingEngine integration of bench run run-20261214T122836Z-0a07ddf0: seventeen scenarios with
// no principal, each answered {refused, noPrincipal}, and a red discriminate check naming them broken.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

const allRedContract = "authorizingEngine"

var allRedScenarios = []string{
	"keep-list-current-P1", "keep-list-current-P10", "keep-list-current-P2", "keep-list-current-P3",
	"keep-list-current-P4", "keep-list-current-P5", "keep-list-current-P6", "keep-list-current-P7",
	"keep-list-current-P8", "keep-list-current-P9", "let-agent-tooling-drive-a-member-s-list-P1",
	"let-agent-tooling-drive-a-member-s-list-P2", "let-agent-tooling-read-a-member-s-list-P1",
	"let-agent-tooling-read-a-member-s-list-P2", "review-remaining-work-P1", "review-remaining-work-P2",
	"review-remaining-work-P3",
}

// testLog is a generated test's line as go test prints it under t.Fatal.
func testLog(line string) string { return "    engine_scenarios.gen_test.go:28: " + line + "\n" }

// recordedScenario is the result the runner records for a scenario whose go test output is body.
func recordedScenario(t *testing.T, id, status, body string) projectstate.CheckResult {
	t.Helper()
	name := "TestScenario_" + testIdent(id)
	var stream strings.Builder
	for line := range strings.SplitAfterSeq("=== RUN   "+name+"\n"+body+"--- FAIL: "+name+" (0.00s)\n", "\n") {
		if line == "" {
			continue
		}
		b, err := json.Marshal(map[string]string{"Action": "output", "Test": name, "Output": line})
		if err != nil {
			t.Fatal(err)
		}
		stream.Write(append(b, '\n'))
	}
	contract, scn := allRedContract, id
	c := review.SpecCheck{ID: "scenario:" + allRedContract + ":" + id, Kind: projectstate.CheckKindScenario}
	c.Source.Contract, c.Source.Scenario = &contract, &scn
	r := checkRunner{root: t.TempDir(), outDir: t.TempDir()}
	return r.scenarioResult(scenarioBatch{goTest: true, iface: "AuthorizingEngine"}, c,
		map[string]scenarioVerdict{id: {Scenario: id, Status: status}}, []byte(stream.String()), nil, false)
}

func mismatch(id string) string {
	return testLog(fmt.Sprintf(`%s step 1: result {"permitted":true,"basis":"owner"} is not a subset of {"permitted":false,"basis":"noPrincipal"}`, id))
}

// allRed is the run with every scenario failing as body says, plus the red discriminate check, and the
// report naming each scenario's expect hole.
func allRed(t *testing.T, body func(i int, id string) string) ([]projectstate.PlanDefectReport, *projectstate.CheckRun) {
	t.Helper()
	disc := projectstate.CheckResult{CheckId: projectstate.DiscriminateCheckID, Kind: projectstate.CheckKindCommand, Status: checkFail}
	run := &projectstate.CheckRun{}
	var holes []string
	for i, id := range allRedScenarios {
		run.Results = append(run.Results, recordedScenario(t, id, checkFail, body(i, id)))
		disc.Broken = append(disc.Broken, projectstate.DiscriminateBroken{Contract: allRedContract, Scenario: id})
		holes = append(holes, id+"/s1/expect")
	}
	disc.Unjudged = []projectstate.DiscriminateUnjudged{{Contract: allRedContract, Operation: "AuthorizeListChange", Broken: allRedScenarios[:12]}}
	run.Results = append(run.Results, disc)
	return []projectstate.PlanDefectReport{{ID: "r1", Contract: allRedContract, Holes: holes,
		Scenarios: projectstate.PlanDefectScenarios(holes), Baseline: map[string]string{}}}, run
}

func TestAdmitPlanDefects_AllRedOnAssertionMismatchesIsAdmitted(t *testing.T) {
	for name, body := range map[string]func(int, string) string{
		"wrong answers": func(_ int, id string) string { return mismatch(id) },
		"an expected refusal the component did not give, and a probe": func(i int, id string) string {
			if i%2 == 0 {
				return testLog(id + ` step 1: expected error "conflict", got nil`)
			}
			return testLog(id + ` probe 1.1 step 1: result {"n":1} is not a subset of {"n":0}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			reports, run := allRed(t, body)
			if err := projectstate.AdmitPlanDefects(reports, nil, run, nil); err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

// One scenario whose failure is anything but a clean assertion mismatch keeps the all-red refusal.
func TestAdmitPlanDefects_AllRedOnWiringIsRefused(t *testing.T) {
	for name, odd := range map[string]func(id string) string{
		"panic": func(id string) string { return mismatch(id) + "panic: runtime error: invalid memory address\n" },
		"not implemented": func(id string) string {
			return testLog(id + " step 1: unexpected error: authorizingEngine: AuthorizeListChange not implemented")
		},
		"dial": func(string) string {
			return testLog("scenariocompose: dial temporal: connection refused")
		},
		"unfilled hook":   func(string) string { return testLog("scenariocompose: hook newEngine is not filled") },
		"probe timed out": func(id string) string { return testLog(id + " step 1: probe timed out: context deadline exceeded") },
		"a harness error beside the mismatch": func(id string) string {
			return mismatch(id) + "    host.go:128: scenariohost: reset repo\n"
		},
		"another scenario's line": func(string) string { return mismatch("some-other-P1") },
		"no failure line":         func(string) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			reports, run := allRed(t, func(i int, id string) string {
				if i == 3 {
					return odd(id)
				}
				return mismatch(id)
			})
			err := projectstate.AdmitPlanDefects(reports, nil, run, nil)
			if err == nil || !strings.Contains(err.Error(), "every scenario of "+allRedContract+" failed") ||
				!strings.Contains(err.Error(), allRedScenarios[3]) {
				t.Fatalf("got %v, want the all-red refusal naming %s", err, allRedScenarios[3])
			}
		})
	}
}

// A scenario with no verdict is refused as today, and a discriminate check's broken list is not
// evidence of why a scenario failed.
func TestAdmitPlanDefects_AllRedWithoutAVerdictIsRefused(t *testing.T) {
	reports, run := allRed(t, func(_ int, id string) string { return mismatch(id) })
	noVerdict := true
	run.Results[0].NoVerdict = &noVerdict
	if err := projectstate.AdmitPlanDefects(reports, nil, run, nil); err == nil || !strings.Contains(err.Error(), "no verdict") {
		t.Fatalf("got %v, want the no-verdict refusal", err)
	}
}

// The run_checks tail of a scenario result carries no discriminate digest.
func TestDiscriminateDigestIsOnlyTheDiscriminateChecks(t *testing.T) {
	if d := discriminateDigest(recordedScenario(t, "review-remaining-work-P1", checkFail, mismatch("review-remaining-work-P1"))); d != "" {
		t.Errorf("a scenario result rendered a discriminate digest:\n%s", d)
	}
}
