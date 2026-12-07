package main

// checktestplan_test.go — a plan is a fill of its contract's generated plan form (SPEC §5.8).
// getTestPlanForm hands the engineer the form; checkTestPlan is the no-write dry run of the plan gate
// the record verb runs. The proof: the form is testplan.Form's, the check writes nothing, it gives the
// verdict and the findings the record refuses with, it groups what it finds by hole, the record keeps
// the fill's digest and holes, refuses a fill with holes missing, and files a plan only under a
// contract key.

import (
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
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
	for _, mapKey := range uiDesignOrder(fx) {
		s.ComponentID, s.ActivityID = mapKey, "C-"+mapKey
		if err := s.recordPhaseArtifact(mapKey, map[string]any{"uiDesign": fx.PhaseArtifacts.UIDesign[mapKey]}); err != nil {
			t.Fatalf("recordPhaseArtifact(uiDesign %s): %v", mapKey, err)
		}
	}
	return planRig{s: s, fg: fg, fx: fx, birth: birth}
}

// planKey is the engine whose plan the tests mutate: sixty holes over twelve scenarios, no principals.
const planKey = "listRulingEngine"

// plan is a deep copy of the fixture's fill for planKey.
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
	return r.checkAs(t, plan, false)
}

func (r planRig) checkAs(t *testing.T, plan map[string]any, partial bool) (string, error) {
	t.Helper()
	b, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, Fill: b, Partial: partial})
}

func (r planRig) record(plan map[string]any) error {
	return r.s.recordPhaseArtifact(planKey, map[string]any{"testPlan": plan})
}

// holesOf is the fill's holes.
func holesOf(t *testing.T, plan map[string]any) map[string]any {
	t.Helper()
	h, ok := plan["holes"].(map[string]any)
	if !ok || len(h) == 0 {
		t.Fatal("the fill has no holes")
	}
	return h
}

// returnsHoles is the fill's holes answered by a returns, in id order.
func returnsHoles(t *testing.T, plan map[string]any) []string {
	t.Helper()
	var out []string
	for id, f := range holesOf(t, plan) {
		if f.(map[string]any)["kind"] == "returns" {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	if len(out) < 2 {
		t.Fatalf("the fill has %d returns holes; the cases need two", len(out))
	}
	return out
}

// blankReturns makes hole id assert nothing, which VALUE/empty-returns refuses.
func blankReturns(t *testing.T, plan map[string]any, id string) {
	t.Helper()
	holesOf(t, plan)[id] = map[string]any{"kind": "returns", "model": map[string]any{"value": map[string]any{}}}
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

// The form the verb returns is testplan.Form of the contract over the checkout's document, as JSON:
// the engineer reads exactly what the gate judges the fill against.
func TestGetTestPlanForm_MatchesTestplanForm(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	out, err := r.s.getTestPlanForm(getTestPlanFormInput{Contract: planKey})
	if err != nil {
		t.Fatal(err)
	}
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	form, err := testplan.Form(p, planKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(form.Scenarios) == 0 || len(form.Scenarios[0].Path) == 0 || len(form.Context.Contract) == 0 {
		t.Fatalf("the fixture form carries no scenario, path or context: the case proves nothing")
	}
	want, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	var got, wantV any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("the form is not JSON: %v\n%.300s", err, out)
	}
	if err := json.Unmarshal(want, &wantV); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, wantV) {
		t.Fatalf("getTestPlanForm differs from testplan.Form:\n got %.400s\nwant %.400s", out, want)
	}
	if _, err := r.s.getTestPlanForm(getTestPlanFormInput{Contract: "list-ruling-engine"}); err == nil {
		t.Error("a name that is no contract key must be refused")
	}
}

// A check writes nothing: not the document, not any file of the checkout, and it runs no git
// command (no add, no commit), whether the fill passes or not.
func TestCheckTestPlan_WritesNothing(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	before, calls, wrote := snapshot(t, r.s.StateRoot), len(r.fg.calls), r.s.wroteState

	failing := r.plan(t)
	blankReturns(t, failing, returnsHoles(t, failing)[0])
	out, err := r.check(t, failing)
	if err != nil || !strings.Contains(out, "VALUE/empty-returns") {
		t.Fatalf("the failing fill must be reported, not written: %q, %v", out, err)
	}
	out, err = r.check(t, r.plan(t))
	if err != nil || !strings.Contains(out, "No findings") {
		t.Fatalf("the fixture's own fill must pass: %q, %v", out, err)
	}
	partial := r.plan(t)
	delete(holesOf(t, partial), returnsHoles(t, partial)[0])
	if out, err = r.checkAs(t, partial, true); err != nil || !strings.Contains(out, "finding(s)") {
		t.Fatalf("a partial fill is checked and summarized, not written: %q, %v", out, err)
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

// findingsBlock is the rendered findings a check's report or a record's refusal carries: everything
// after the line that leads them.
func findingsBlock(t *testing.T, text string) string {
	t.Helper()
	i := strings.Index(text, ":\nhole ")
	if j := strings.Index(text, ":\nplan:"); j >= 0 && (i < 0 || j < i) {
		i = j
	}
	if i < 0 {
		t.Fatalf("no rendered findings in %q", text)
	}
	return text[i+2:]
}

// cutRelationship rewrites the rig's document with the System's first relationship removed: a
// methodcheck Error elsewhere in the document, outside every plan.
func (r planRig) cutRelationship(t *testing.T) {
	t.Helper()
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
}

// The dry run is the record's gate: for a clean fill, a fill that does not decode, a fill a rule
// refuses, a fill with a hole missing, a clean fill beside an Error elsewhere in the document, and
// the acceptance plan (whose gate is the plan gate, the whole-document gate and the vacuous refusal)
// with and without an Error elsewhere, the check passes exactly when the record writes, and a refused
// fill is refused with the very findings (or the very refusal) the check reports.
func TestCheckTestPlan_IsRecordGate(t *testing.T) {
	clean := func(r planRig, t *testing.T) map[string]any { return r.plan(t) }
	acceptance := func(r planRig, t *testing.T) map[string]any { return deepCopy(t, r.fx.PhaseArtifacts.AcceptancePlan) }
	decodeRefused := func(r planRig, t *testing.T) map[string]any {
		p := r.plan(t)
		holesOf(t, p)[returnsHoles(t, p)[0]] = map[string]any{"kind": "bogus", "model": map[string]any{}}
		return p
	}
	ruleRefused := func(r planRig, t *testing.T) map[string]any {
		p := r.plan(t)
		blankReturns(t, p, returnsHoles(t, p)[0])
		return p
	}
	missing := func(r planRig, t *testing.T) map[string]any {
		p := r.plan(t)
		delete(holesOf(t, p), returnsHoles(t, p)[0])
		return p
	}
	for _, c := range []struct {
		name      string
		key       string
		build     func(planRig, *testing.T) map[string]any
		elsewhere bool
		want      bool
	}{
		{"clean", planKey, clean, false, true},
		{"decode-refused", planKey, decodeRefused, false, false},
		{"rule-refused", planKey, ruleRefused, false, false},
		{"hole-missing", planKey, missing, false, false},
		{"clean-beside-an-error-elsewhere", planKey, clean, true, true},
		{"acceptance", testplan.AcceptanceKey, acceptance, false, true},
		{"acceptance-beside-an-error-elsewhere", testplan.AcceptanceKey, acceptance, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newPlanRig(t)
			r.as(t)
			if c.elsewhere {
				r.cutRelationship(t)
			}
			plan := c.build(r, t)
			b, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			out, checkErr := r.s.checkTestPlan(checkTestPlanInput{Contract: c.key, Fill: b})
			recordErr := r.s.recordPhaseArtifact(c.key, map[string]any{planField(c.key): plan})
			if checkErr != nil {
				// A refusal that is no finding (the vacuous acceptance refusal) is the record's too.
				if recordErr == nil || recordErr.Error() != checkErr.Error() {
					t.Fatalf("the check refused with %v, the record with %v", checkErr, recordErr)
				}
				return
			}
			passes := strings.HasPrefix(out, "No findings")
			if passes != c.want {
				t.Errorf("check passes = %v, want %v: %q", passes, c.want, out)
			}
			if wrote := recordErr == nil; wrote != passes {
				t.Fatalf("check passes = %v but record wrote = %v (record: %v; check: %q)", passes, wrote, recordErr, out)
			}
			if !passes && findingsBlock(t, out) != findingsBlock(t, recordErr.Error()) {
				t.Errorf("the record refuses with other findings than the check reports:\ncheck:\n%s\nrecord:\n%s", out, recordErr)
			}
		})
	}
}

// planField is the payload field a plan of key is recorded under.
func planField(key string) string {
	if key == testplan.AcceptanceKey {
		return "acceptancePlan"
	}
	return "testPlan"
}

// Two findings on two holes are two "hole <id>:" blocks, each holding its own finding.
func TestCheckTestPlan_GroupsByHole(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	plan := r.plan(t)
	ids := returnsHoles(t, plan)[:2]
	for _, id := range ids {
		blankReturns(t, plan, id)
	}
	out, err := r.check(t, plan)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out, "\nhole "); n != 2 || !strings.Contains(out, "2 finding(s)") {
		t.Fatalf("want two hole blocks, got %d:\n%s", n, out)
	}
	for _, id := range ids {
		i := strings.Index(out, "hole "+id+":\n")
		if i < 0 {
			t.Fatalf("no block for %s:\n%s", id, out)
		}
		block := out[i:]
		if j := strings.Index(block[1:], "\nhole "); j >= 0 {
			block = block[:j+1]
		}
		if !strings.Contains(block, "VALUE/empty-returns") {
			t.Errorf("the block for %s holds no VALUE/empty-returns finding:\n%s", id, block)
		}
	}
}

// The record never takes a partial fill: a fill with holes left out is refused and nothing is written,
// though the same fill's partial check reports nothing but the one line counting the missing holes.
func TestRecordPhaseArtifact_RefusesPartialFill(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	plan := r.plan(t)
	missing := returnsHoles(t, plan)
	for _, id := range missing {
		delete(holesOf(t, plan), id)
	}
	out, err := r.checkAs(t, plan, true)
	if err != nil || !strings.HasPrefix(out, "1 finding(s)") || !strings.Contains(out, strconv.Itoa(len(missing))+" holes are not filled yet") {
		t.Fatalf("the partial check must count the %d missing holes in one finding and report nothing else: %q, %v", len(missing), out, err)
	}
	err = r.record(plan)
	if err == nil || !strings.Contains(err.Error(), "VALUE/shape") || !strings.Contains(err.Error(), "hole "+missing[0]+":") {
		t.Fatalf("a partial fill must be refused naming the missing holes, got %v", err)
	}
	proj, _, rerr := r.s.readProject()
	if rerr != nil {
		t.Fatal(rerr)
	}
	if proj.PhaseArtifacts != nil {
		if _, ok := proj.PhaseArtifacts.TestPlan[planKey]; ok {
			t.Error("the refused partial fill was written")
		}
	}
}

// The record keeps the fill as given: its form digest, which is the current form's, and every hole's
// answer.
func TestRecordPhaseArtifact_StoresDigestAndHoles(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	plan := r.plan(t)
	if err := r.record(plan); err != nil {
		t.Fatal(err)
	}
	proj, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := proj.PhaseArtifacts.TestPlan[planKey]
	if !ok {
		t.Fatal("the plan was not written")
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	form, err := testplan.Form(p, planKey)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Contract != planKey || rec.FormDigest != form.Digest || rec.FormDigest != plan["formDigest"] {
		t.Errorf("stored contract %q digest %q, want %q and the form's %q", rec.Contract, rec.FormDigest, planKey, form.Digest)
	}
	want := holesOf(t, plan)
	if got := slices.Sorted(maps.Keys(rec.Holes)); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
		t.Fatalf("stored holes %v, want %v", got, slices.Sorted(maps.Keys(want)))
	}
	for id, f := range rec.Holes {
		b, err := projectstate.MarshalFill(f)
		if err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want[id]) {
			t.Errorf("hole %s stored as %s, want %v", id, b, want[id])
		}
	}
}

// TP-KEY is unrepresentable: a plan is filed only under a serviceContracts key, exactly, so the
// component's slot-5 id (which once resolved to its key) is refused before anything is judged, by
// the check and the record alike.
func TestRecordPhaseArtifact_KeyMustBeContract(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	id := conformanceComponentOf(t, r.birth, planKey).ID
	if id == planKey {
		t.Fatal("the fixture's id equals its key: the case proves nothing")
	}
	err := r.s.recordPhaseArtifact(id, map[string]any{"testPlan": r.plan(t)})
	if err == nil || !strings.Contains(err.Error(), "no serviceContracts key") || !strings.Contains(err.Error(), planKey) {
		t.Fatalf("a plan under the component id must be refused naming the keys, got %v", err)
	}
	b, _ := json.Marshal(r.plan(t))
	if _, err := r.s.checkTestPlan(checkTestPlanInput{Contract: id, Fill: b}); err == nil || !strings.Contains(err.Error(), "no serviceContracts key") {
		t.Fatalf("the check must refuse the same key, got %v", err)
	}
	proj, _, rerr := r.s.readProject()
	if rerr != nil {
		t.Fatal(rerr)
	}
	if proj.PhaseArtifacts != nil && len(proj.PhaseArtifacts.TestPlan) > 0 {
		t.Errorf("a plan was written: %v", slices.Sorted(maps.Keys(proj.PhaseArtifacts.TestPlan)))
	}
}

// Check and record share Tier 1 and projectmodel.Load too, and this case leaves admission to the
// real generators (no stub): the same appgen.json the generators cannot parse refuses the plan in
// both, and a clean module admits it in both.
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
// rule over the System), a clean fill still passes and records: a plan's write is held only to the
// findings located in that plan (SPEC §5.1), and the check and the record agree on it.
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

// uiDesignOrder is the order the fixture's UI designs are recordable in, one record at a time: the web
// app's first. Recorded before it, the MCP App's design is refused by the whole-document gate for
// DISC-E/no-kill on every todoMcpApp op.
func uiDesignOrder(fx conformanceFixtureDoc) []string {
	keys := slices.Sorted(maps.Keys(fx.PhaseArtifacts.UIDesign))
	slices.Reverse(keys)
	return keys
}
