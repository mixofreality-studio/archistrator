package main

// checktestplan_test.go — checkTestPlan is the no-write dry run of the plan gate the record verb runs.
// The proof is four-fold: it writes nothing, it gives the verdict the record gives, it groups what
// it finds by scenario, and it drops the per-scenario TP-BOUND lines while other findings exist.

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// planRig is the todomvc fixture's birth state with every contract and UI design recorded through
// the verbs, so any component's plan can be checked or recorded next.
type planRig struct {
	s     *Session
	fg    *fakeGit
	fx    conformanceFixtureDoc
	birth projectstate.Project
}

func newPlanRig(t *testing.T) planRig {
	t.Helper()
	spyAdmission(t, func(string) []review.AdmissionProblem { return nil })
	return newPlanRigReal(t)
}

// newPlanRigReal is the rig with Tier 1 admission left as it is: the real generators judge the plan.
func newPlanRigReal(t *testing.T) planRig {
	t.Helper()
	fx, birth := admissionFixture(t)
	s, fg := seedProject(t, birth, jobModeConstruct, 0)
	for _, key := range conformanceRecordOrder(t, birth, fx.ServiceContracts) {
		if conformanceComponentOf(t, birth, key).Kind == projectstate.CompClient {
			continue
		}
		if err := recordContract(t, s, birth, key, fx.ServiceContracts[key]); err != nil {
			t.Fatalf("recordServiceContract(%s): %v", key, err)
		}
	}
	for _, mapKey := range slices.Sorted(maps.Keys(fx.PhaseArtifacts.UIDesign)) {
		s.ComponentID, s.ActivityID = mapKey, "C-"+mapKey
		if err := s.recordPhaseArtifact(mapKey, map[string]any{"uiDesign": fx.PhaseArtifacts.UIDesign[mapKey]}); err != nil {
			t.Fatalf("recordPhaseArtifact(uiDesign %s): %v", mapKey, err)
		}
	}
	return planRig{s: s, fg: fg, fx: fx, birth: birth}
}

// planKey is the engine whose plan the tests mutate: twelve bindings, no principals.
const planKey = "listRulingEngine"

// plan is a deep copy of the fixture's plan for planKey.
func (r planRig) plan(t *testing.T) map[string]any {
	t.Helper()
	return deepCopy(t, r.fx.PhaseArtifacts.TestPlan[planKey])
}

// as makes the rig's session the planKey component's own job.
func (r planRig) as(t *testing.T) {
	t.Helper()
	c := conformanceComponentOf(t, r.birth, planKey)
	r.s.ComponentID, r.s.ActivityID = c.ID, "C-"+c.ID
}

func (r planRig) check(t *testing.T, plan map[string]any) (string, error) {
	t.Helper()
	b, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return r.s.checkTestPlan(checkTestPlanInput{Component: planKey, Plan: b})
}

func (r planRig) record(plan map[string]any) error {
	return r.s.recordPhaseArtifact(planKey, map[string]any{"testPlan": plan})
}

// bindings returns the plan's bindings.
func bindingsOf(t *testing.T, plan map[string]any) []any {
	t.Helper()
	b, ok := plan["bindings"].([]any)
	if !ok || len(b) == 0 {
		t.Fatal("the plan has no bindings")
	}
	return b
}

// blankExpect makes the first step of the binding assert nothing, which TP-EXPECT refuses.
func blankExpect(t *testing.T, binding any) string {
	t.Helper()
	bm := binding.(map[string]any)
	steps := bm["steps"].([]any)
	steps[0].(map[string]any)["expect"] = map[string]any{"kind": "returns", "model": map[string]any{}}
	return bm["scenario"].(string)
}

// snapshot is every file under the checkout and its bytes.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		out[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A check writes nothing: not the document, not any file of the checkout, and it runs no git
// command (no add, no commit), whether the plan passes or not.
func TestCheckTestPlan_WritesNothing(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	before, calls, wrote := snapshot(t, r.s.StateRoot), len(r.fg.calls), r.s.wroteState

	failing := r.plan(t)
	failing["bindings"] = bindingsOf(t, failing)[:0]
	out, err := r.check(t, failing)
	if err != nil || !strings.Contains(out, "TP-BOUND") {
		t.Fatalf("the failing plan must be reported, not written: %q, %v", out, err)
	}
	out, err = r.check(t, r.plan(t))
	if err != nil || !strings.Contains(out, "No findings") {
		t.Fatalf("the fixture's own plan must pass: %q, %v", out, err)
	}
	bad := r.plan(t)
	bad["bogus"] = true
	if _, err := r.check(t, bad); err == nil {
		t.Fatal("a plan that does not decode must be refused")
	}

	if !maps.Equal(before, snapshot(t, r.s.StateRoot)) {
		t.Error("a check changed the checkout")
	}
	if len(r.fg.calls) != calls {
		t.Errorf("a check ran git: %v", r.fg.calls[calls:])
	}
	if r.s.wroteState != wrote {
		t.Error("a check marked the session as having written")
	}
}

// The dry run and the record verb give one verdict on every plan: the check is clean exactly when
// the record writes, for a clean plan, a plan that does not decode and a plan a rule refuses.
func TestCheckTestPlan_SameVerdictAsRecord(t *testing.T) {
	clean := func(r planRig, t *testing.T) map[string]any { return r.plan(t) }
	decodeRefused := func(r planRig, t *testing.T) map[string]any {
		p := r.plan(t)
		p["scenarios"] = p["bindings"]
		delete(p, "bindings")
		return p
	}
	ruleRefused := func(r planRig, t *testing.T) map[string]any {
		p := r.plan(t)
		blankExpect(t, bindingsOf(t, p)[0])
		return p
	}
	for _, c := range []struct {
		name  string
		build func(planRig, *testing.T) map[string]any
		want  bool
	}{
		{"clean", clean, true},
		{"decode-refused", decodeRefused, false},
		{"rule-refused", ruleRefused, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newPlanRig(t)
			r.as(t)
			plan := c.build(r, t)
			out, checkErr := r.check(t, plan)
			passes := checkErr == nil && strings.HasPrefix(out, "No findings")
			recordErr := r.record(plan)
			if passes != c.want {
				t.Errorf("check passes = %v, want %v: %q, %v", passes, c.want, out, checkErr)
			}
			if wrote := recordErr == nil; wrote != passes {
				t.Errorf("check passes = %v but record wrote = %v (record: %v; check: %q, %v)", passes, wrote, recordErr, out, checkErr)
			}
		})
	}
}

// Two findings on two bindings are two "scenario <id>:" blocks, each holding its own finding.
func TestCheckTestPlan_GroupsByScenario(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	plan := r.plan(t)
	bs := bindingsOf(t, plan)
	first, second := blankExpect(t, bs[0]), blankExpect(t, bs[1])
	out, err := r.check(t, plan)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out, "\nscenario "); n != 2 || !strings.Contains(out, "finding(s)") {
		t.Fatalf("want two scenario blocks, got %d:\n%s", n, out)
	}
	for _, id := range []string{first, second} {
		i := strings.Index(out, "scenario "+id+":\n")
		if i < 0 {
			t.Fatalf("no block for %s:\n%s", id, out)
		}
		block := out[i:]
		if j := strings.Index(block[1:], "\nscenario "); j >= 0 {
			block = block[:j+1]
		}
		if !strings.Contains(block, "[TP-EXPECT") {
			t.Errorf("the block for %s holds no TP-EXPECT finding:\n%s", id, block)
		}
	}
}

// While any other finding exists the unbound scenarios are one summary line; alone they are one
// line each. Only the text shrinks: the unbound scenarios still refuse the plan either way.
func TestCheckTestPlan_TPBoundCollapsedWhenOtherFindings(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	const unbound = 5

	alone := r.plan(t)
	alone["bindings"] = bindingsOf(t, alone)[unbound:]
	out, err := r.check(t, alone)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out, "[TP-BOUND]"); n != unbound || strings.Contains(out, "have no binding yet") {
		t.Fatalf("%d unbound alone must be %d lines, got %d:\n%s", unbound, unbound, n, out)
	}

	mixed := r.plan(t)
	mixed["bindings"] = bindingsOf(t, mixed)[unbound:]
	blankExpect(t, bindingsOf(t, mixed)[0])
	out, err = r.check(t, mixed)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out, "[TP-BOUND]"); n != 0 {
		t.Errorf("TP-BOUND lines survive next to another finding:\n%s", out)
	}
	if n := strings.Count(out, "5 scenarios have no binding yet (listed once the findings above are fixed)"); n != 1 {
		t.Errorf("want exactly one summary line, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "[TP-EXPECT") {
		t.Errorf("the other finding is missing:\n%s", out)
	}
	if bytes.Contains([]byte(out), []byte("no binding for scenario")) {
		t.Errorf("a per-scenario unbound line survives:\n%s", out)
	}
}

// Check and record share Tier 1 and projectmodel.Load too, and this case leaves admission to the
// real generators (no stub): the same appgen.json the generators cannot parse refuses the plan in
// both, and a clean module admits it in both. (A plan-caused testgen refusal needs a plan the Method
// rules pass and testgen cannot emit; none is known, so the cause is the module's config.)
func TestCheckTestPlan_SameVerdictAsRecord_RealAdmission(t *testing.T) {
	for _, c := range []struct {
		name    string
		config  string
		wantErr string
	}{
		{"clean module", "", ""},
		{"generators refuse the module", "{not json", "admission"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newPlanRigReal(t)
			r.as(t)
			if c.config != "" {
				if err := os.WriteFile(filepath.Join(r.s.StateRoot, appgenConfigFile), []byte(c.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, checkErr := r.check(t, r.plan(t))
			recordErr := r.record(r.plan(t))
			passes := checkErr == nil && strings.HasPrefix(out, "No findings")
			if passes != (recordErr == nil) || passes != (c.wantErr == "") {
				t.Fatalf("check passes = %v (%q, %v), record: %v; want passes = %v", passes, out, checkErr, recordErr, c.wantErr == "")
			}
			if c.wantErr != "" && (!strings.Contains(checkErr.Error(), c.wantErr) || !strings.Contains(recordErr.Error(), c.wantErr)) {
				t.Errorf("both must refuse with %q: check %v, record %v", c.wantErr, checkErr, recordErr)
			}
		})
	}
}

// When the checkout already carries an Error elsewhere in the document (here a methodcheck design
// rule over the System), a clean plan still passes and records: a plan's write is held only to the
// findings located in that plan (SPEC §5.1), and the check and the record agree on it. Before S5
// the record's whole-document gate refused it and the check named the existing Errors.
func TestCheckTestPlan_ErrorsElsewhereDoNotBlockThePlan(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	sys := proj.SystemDesign.Model.(*projectstate.System)
	sys.Relationships = sys.Relationships[1:]
	raw, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.writeProjectBytes(raw); err != nil {
		t.Fatal(err)
	}
	// Non-vacuity: the document carries an Error the whole-document gate refuses.
	if whole, err := writeGateErrors(raw, proj); err != nil || len(whole) == 0 {
		t.Fatalf("the cut relationship raised no whole-document Error (%v); the case proves nothing", err)
	}
	out, err := r.check(t, r.plan(t))
	if err != nil || !strings.HasPrefix(out, "No findings") {
		t.Fatalf("the check is held to an Error outside the plan: %q, %v", out, err)
	}
	if recordErr := r.record(r.plan(t)); recordErr != nil {
		t.Fatalf("the record is held to an Error outside the plan: %v", recordErr)
	}
}

// The record's own component may be the slot-5 id while mapKey is the contract key: what must agree
// is the key each resolves to, and a refusal names both.
func TestCheckTestPlan_ComponentResolvesThroughTheKey(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	plan := r.plan(t)
	plan["component"] = conformanceComponentOf(t, r.birth, planKey).ID
	if plan["component"] == planKey {
		t.Fatal("the fixture's id equals its key: the case proves nothing")
	}
	if out, err := r.check(t, plan); err != nil || !strings.HasPrefix(out, "No findings") {
		t.Fatalf("an id spelling of the same component must pass: %q, %v", out, err)
	}
	plan["component"] = "todoListAccess"
	_, err := r.check(t, plan)
	if err == nil || !strings.Contains(err.Error(), `plan.component "todoListAccess" resolves to "todoListAccess", mapKey to "`+planKey+`"`) {
		t.Fatalf("want both resolved keys named, got %v", err)
	}
}
