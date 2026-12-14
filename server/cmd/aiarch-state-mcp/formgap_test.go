package main

// formgap_test.go — BENCH-0A07 D: a plan form that cannot express the truthful answer is claimed
// through reportPlanBlocker (FORM-GAP/<need>@hole <id>, FORM-GAP/principal@form), verified against the
// contract's own form and routed as a platform gap. The fixture is the todoListAccess stp's project of
// bench run run-20261214T122836Z-0a07ddf0 (testingState and research dropped).

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

const (
	gapContract = "todoListAccess"
	gapHole     = "add-a-todo-P1/s1/expect"
	gapRevision = "C-todo-list-access:stp:1"
)

// formGapRig is the real run's todoListAccess stp, offering the platform witness as its best plan.
func formGapRig(t *testing.T) (planRig, map[string]any) {
	t.Helper()
	spyAdmission(t, func(string) []review.AdmissionProblem { return nil })
	raw, err := os.ReadFile("testdata/formgap_todo_list_access.project.json")
	if err != nil {
		t.Fatal(err)
	}
	proj, ok, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil || !ok {
		t.Fatalf("the fixture does not decode: ok=%v %v", ok, err)
	}
	s, fg := seedProject(t, proj, jobModeConstruct, 0)
	s.ComponentID, s.ActivityID, s.TaskID = "todo-list-access", "C-todo-list-access", "stp"
	t.Setenv(envRevision, gapRevision)
	r := planRig{s: s, fg: fg}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	w, err := testplan.Witness(p, gapContract)
	if err != nil {
		t.Fatal(err)
	}
	b, err := w.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	if err := json.Unmarshal(b, &plan); err != nil {
		t.Fatal(err)
	}
	return r, plan
}

func (r planRig) formGap(t *testing.T, plan map[string]any, refs ...string) (string, error) {
	t.Helper()
	return r.s.reportPlanBlocker(reportPlanBlockerInput{
		Contract: gapContract, Plan: mustMarshal(t, plan), FindingRefs: refs,
		Rationale: "the write returns an opaque revision no design can spell, and the hole offers only returns or fails",
	})
}

func TestReportPlanBlocker_FormGapAdmittedStopsOnThePlatform(t *testing.T) {
	for name, ref := range map[string]string{
		"a write step's expect hole needs succeeds": "FORM-GAP/succeeds@hole " + gapHole,
		"the form offers no principal holes":        "FORM-GAP/principal@form",
	} {
		t.Run(name, func(t *testing.T) {
			r, plan := formGapRig(t)
			if _, err := r.formGap(t, plan, ref); err != nil {
				t.Fatalf("the form gap was refused: %v", err)
			}
			b := r.blockers(t)
			if len(b) != 1 || len(b[0].Findings) != 1 || b[0].Findings[0].Ref != ref {
				t.Fatalf("blockers %+v, want one report naming %s", b, ref)
			}
			if !isPlatformStop(b[0].Findings[0].Route) {
				t.Errorf("the route = %#v, want a platform stop", b[0].Findings[0].Route)
			}
			if d := r.defects(t); len(d) != 1 || !strings.Contains(d[0].Note, ref) {
				t.Errorf("defects %+v, want the one platform defect naming %s", d, ref)
			}
		})
	}
}

// Many holes with one missing answer are one platform gap: one defect.
func TestReportPlanBlocker_FormGapsOfOneNeedFileOneDefect(t *testing.T) {
	r, plan := formGapRig(t)
	if _, err := r.formGap(t, plan, "FORM-GAP/succeeds@hole "+gapHole, "FORM-GAP/succeeds@hole add-a-todo-P1/s2/expect"); err != nil {
		t.Fatalf("the form gaps were refused: %v", err)
	}
	if b := r.blockers(t); len(b) != 1 || len(b[0].Findings) != 2 {
		t.Fatalf("blockers %+v, want one report with two findings", b)
	}
	if d := r.defects(t); len(d) != 1 {
		t.Errorf("defects %+v, want one", d)
	}
}

func TestReportPlanBlocker_FalseFormGapRefused(t *testing.T) {
	for name, c := range map[string]struct {
		ref  string
		want []string
	}{
		"the hole accepts the kind":     {"FORM-GAP/returns@hole " + gapHole, []string{"accepts returns", "returns, fails"}},
		"the hole is not in the form":   {"FORM-GAP/succeeds@hole no-such-scenario/s1/expect", []string{"has no hole"}},
		"the need is no fill kind":      {"FORM-GAP/anything@hole " + gapHole, []string{"not a fill kind"}},
		"only principal is about @form": {"FORM-GAP/succeeds@form", []string{"FORM-GAP/principal@form"}},
		"malformed":                     {"FORM-GAP/succeeds", []string{"FORM-GAP/<need>@hole <hole id>"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, plan := formGapRig(t)
			_, err := r.formGap(t, plan, c.ref)
			if err == nil {
				t.Fatal("a false form-gap claim was admitted")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the refusal does not say %q:\n%s", w, err)
				}
			}
			if b, d := r.blockers(t), r.defects(t); len(b) != 0 || len(d) != 0 {
				t.Errorf("a refused claim filed %d blocker(s) and %d defect(s)", len(b), len(d))
			}
		})
	}
}

// A form that does offer principal holes has no @form principal gap.
func TestReportPlanBlocker_PrincipalGapRefusedWhereTheFormHasPrincipals(t *testing.T) {
	r := claimRig(t, "C-list-ruling-engine:stp:9")
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	keys := slices.Sorted(maps.Keys(r.fx.ServiceContracts))
	i := slices.IndexFunc(keys, func(k string) bool {
		f, err := testplan.Form(p, k)
		return err == nil && len(f.Principals) > 0
	})
	if i < 0 {
		t.Fatal("no contract of the rig has a principal hole: the case proves nothing")
	}
	_, err = projectstate.AdmitPlanBlocker(raw, validateOptions(), waiverToday(), conformanceComponentOf(t, r.birth, keys[i]).ID, keys[i],
		[]string{"FORM-GAP/principal@form"}, projectstate.PlanBlockerClaim{})
	if err == nil || !strings.Contains(err.Error(), "offers principal holes") {
		t.Fatalf("got %v, want a refusal saying the form offers principal holes", err)
	}
}

func TestReportPlanBlockerDescriptionTeachesTheFormGap(t *testing.T) {
	for _, w := range []string{"FORM-GAP/<need>@hole <hole id>", "FORM-GAP/principal@form", "no option of the hole can state the truthful answer", "never as a shortcut"} {
		if !strings.Contains(reportPlanBlockerDescription, w) {
			t.Errorf("the description does not say %q", w)
		}
	}
}
