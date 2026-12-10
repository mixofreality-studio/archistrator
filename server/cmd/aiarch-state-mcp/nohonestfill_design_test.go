package main

// nohonestfill_design_test.go — a no-honest-fill claim the design gates answer is never a dead end
// (review of 8c925e59, Important 1). The gates name the contract's design findings; the agent reports
// again naming the claim beside them, and the report is admitted: the claimed finding no longer refuses
// it, and the claim and the findings are routed to the findings' owners, also when the run itself does
// not raise them (the gates refuse the contract at another scope).

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// unsplittableTitleRuling makes listRulingEngine's JudgeTitle answer one value only (a TitleRuling of
// just reason "", and no error): the design gates then raise DISC-E/separate and DISC-E/no-kill on it,
// and the plan's add-a-todo P1/P2 can no longer differ. The plan's JudgeTitle expectations are rewritten
// to that one value.
func unsplittableTitleRuling(contract map[string]any) {
	defs := contract["$defs"].(map[string]any)
	defs["TitleRuling"] = map[string]any{"type": "object", "required": []any{"reason"},
		"properties": map[string]any{"reason": map[string]any{"type": "string", "enum": []any{""}}}}
	for _, o := range contract["interface"].(map[string]any)["operations"].([]any) {
		if m := o.(map[string]any); m["name"] == "JudgeTitle" {
			m["error"] = false
		}
	}
}

// oneTitleRulingPlan is plan with every JudgeTitle expectation answered the one value it can take.
func oneTitleRulingPlan(t *testing.T, plan map[string]any) map[string]any {
	t.Helper()
	holes := holesOf(t, plan)
	for id, h := range holes {
		hm := h.(map[string]any)
		if v, ok := hm["model"].(map[string]any)["value"].(map[string]any); ok && hm["kind"] == "returns" {
			if _, isRuling := v["accepted"]; isRuling {
				holes[id] = map[string]any{"kind": "returns", "model": map[string]any{"value": map[string]any{"reason": ""}}}
			}
		}
	}
	return plan
}

// designRig is claimRig with listRulingEngine's committed contract made unsplittable
// (unsplittableTitleRuling), written straight into the document as a committed design (its record verb
// would refuse it).
func designRig(t *testing.T, revision string) planRig {
	t.Helper()
	r := claimRig(t, revision)
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	unsplittableTitleRuling(doc["serviceContracts"].(map[string]any)[planKey].(map[string]any))
	proj, _, err := projectstate.DecodeProjectJSON(mustMarshal(t, doc), "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.writeProjectBytes(out); err != nil {
		t.Fatal(err)
	}
	return r
}

// discRefs is every DISC/separate and DISC/kill reference the plan's own check raises on plan.
func discRefs(t *testing.T, r planRig, plan map[string]any) []string {
	t.Helper()
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, f := range testplan.Check(p, planKey, mustMarshal(t, plan), testplan.CheckOptions{}) {
		if _, _, ok := projectstate.ClaimOf(f.Code + "@" + f.ToMethodcheck().Location.Section); ok {
			refs = append(refs, f.Code+"@"+f.ToMethodcheck().Location.Section)
		}
	}
	if len(refs) == 0 {
		t.Fatal("the plan raises no DISC finding: the case proves nothing")
	}
	return refs
}

// The round trip: a claim the gates answer with design findings is refused naming them; the same report
// naming only them is still refused (the plan's DISC findings are its own); naming the claims beside them
// is admitted, every finding routed to the contract's own detailed design. The Manager re-admits it alike.
func TestReportPlanBlocker_DesignAnsweredClaimRoundTrip(t *testing.T) {
	r := designRig(t, "C-list-ruling-engine:stp:2")
	plan := oneTitleRulingPlan(t, r.plan(t))
	claims := discRefs(t, r, plan)
	designRefs := []string{"DISC-E/no-kill@contract listRulingEngine op JudgeTitle", "DISC-E/separate@contract listRulingEngine op JudgeTitle"}

	_, err := r.claim(t, plan, "", claims...)
	var refusal *projectstate.HonestFillRefusal
	if !errors.As(err, &refusal) || len(refusal.Verdict.DesignFindings) == 0 {
		t.Fatalf("the claims alone must be refused with the design findings, got %v", err)
	}
	for _, d := range designRefs {
		if !strings.Contains(err.Error(), d) {
			t.Errorf("the refusal does not name %s:\n%s", d, err)
		}
	}
	if _, err := r.claim(t, plan, "", designRefs...); err == nil || !strings.Contains(err.Error(), "finding(s) of its own") {
		t.Errorf("the design findings alone, with the plan's DISC findings unclaimed, must be refused as the plan's own: %v", err)
	}
	if b := r.blockers(t); len(b) != 0 {
		t.Fatalf("a refused report filed %d blocker(s)", len(b))
	}

	if _, err := r.claim(t, plan, "", append(slices.Clone(claims), designRefs...)...); err != nil {
		t.Fatalf("the claims named beside their design findings were refused: %v", err)
	}
	b := r.blockers(t)
	if len(b) != 1 || len(b[0].Findings) != len(claims)+len(designRefs) {
		t.Fatalf("blockers %+v, want one report of every claim and design finding", b)
	}
	want := projectstate.OwnerRoute(&projectstate.SendBackToDesign{Component: planKey})
	for _, f := range b[0].Findings {
		if !reflect.DeepEqual(f.Route, want) {
			t.Errorf("%s routed %#v, want the contract's own design sent back", f.Ref, f.Route)
		}
	}
	if d := r.defects(t); len(d) != 0 {
		t.Errorf("a design-routed claim filed %d platform defect(s)", len(d))
	}
	assertManagerReadmits(t, r, b[0])
}

// assertManagerReadmits: the Manager's re-admission over the document with the report's plan in it
// admits every finding the verb filed.
func assertManagerReadmits(t *testing.T, r planRig, b projectstate.PlanBlockerReport) {
	t.Helper()
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := projectstate.WithPlan(raw, planKey, *b.Plan)
	if err != nil {
		t.Fatal(err)
	}
	refs := make([]string, 0, len(b.Findings))
	for _, f := range b.Findings {
		refs = append(refs, f.Ref)
	}
	again, err := projectstate.AdmitPlanBlocker(doc, validateOptions(), waiverToday(), r.s.ComponentID, planKey, refs, projectstate.PlanBlockerClaim{})
	if err != nil || len(again) != len(refs) {
		t.Fatalf("the Manager's re-admission = %+v, %v; want the verb's %d findings", again, err, len(refs))
	}
}

// Design findings the gates name at another scope, which the current run does not raise, still route
// the claim: by the owners the findings name, never refused as "no finding of the current run".
func TestReportPlanBlocker_DesignAnsweredClaimOutsideTheRun(t *testing.T) {
	blocked := blockedRigAs(t, "C-list-ruling-engine:stp:9", planKey)
	_, braw, err := blocked.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	res, err := validate.Run(braw, validateOptions())
	if err != nil {
		t.Fatal(err)
	}
	var design []testplan.Finding
	for _, f := range res.Plan {
		if f.Code == "OBS-E/no-reader" && f.ToMethodcheck().Location.Section == "contract messageBus op Publish" {
			design = append(design, f)
		}
	}
	if len(design) == 0 {
		t.Fatal("the blocked rig raises no bus OBS-E: the case proves nothing")
	}
	r := claimRig(t, "C-list-ruling-engine:stp:3")
	plan, ref, _ := separated(t, r)
	r.s.honestFill = func(methodcheck.Project, string, json.RawMessage, string, testplan.HoleID) (testplan.HonestFillVerdict, error) {
		return testplan.HonestFillVerdict{DesignFindings: design, Reason: "refused: the design gates refuse the contract at another scope"}, nil
	}
	if _, err := r.claim(t, plan, "", ref, busObsERef); err != nil {
		t.Fatalf("a claim answered by findings outside the run was refused: %v", err)
	}
	b := r.blockers(t)
	if len(b) != 1 || len(b[0].Findings) != 2 {
		t.Fatalf("blockers %+v, want the claim and the bus finding", b)
	}
	want := projectstate.OwnerRoute(&projectstate.ReopenPeerDesign{Component: "messageBus", Park: "designReview"})
	for _, f := range b[0].Findings {
		if !reflect.DeepEqual(f.Route, want) {
			t.Errorf("%s routed %#v, want the bus's design re-opened", f.Ref, f.Route)
		}
	}
}
