package main

// planpolicy_test.go — the write policies around a recorded plan (Task 6.11 fix round 1): a stale plan
// does not lock the design amendment that made it stale, yet its own record, its rule:tp check and the
// dry run still refuse it; a platform-owned finding stays an Error through every gate under a waiver of
// its family; and a waiver never covers a plan being written (ruling 2 of Task 6.12): the plan's own
// waived Errors still refuse its write, its dry run and a blocker report that offers it.

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// withWaivers rewrites the rig's document with waivers added.
func (r planRig) withWaivers(t *testing.T, waivers ...projectstate.RuleWaiver) {
	t.Helper()
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	proj.RuleWaivers = append(proj.RuleWaivers, waivers...)
	raw, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.writeProjectBytes(raw); err != nil {
		t.Fatal(err)
	}
}

// amendedContract is the fixture's planKey contract with a required string param added to its first
// operation: every step on that operation gains an input hole, so a recorded plan goes stale.
func (r planRig) amendedContract(t *testing.T) (map[string]any, string) {
	t.Helper()
	c := deepCopy(t, r.fx.ServiceContracts[planKey])
	ops := c["interface"].(map[string]any)["operations"].([]any)
	op := ops[0].(map[string]any)
	params, _ := op["params"].([]any)
	op["params"] = append(params, map[string]any{"name": "note", "schema": map[string]any{"type": "string"}})
	return c, op["name"].(string)
}

// A design amendment that makes the component's recorded plan stale is not refused by that plan's own
// findings: they are Warnings for every write but the plan's own record, noting the re-fill the
// restaged stp owes. The plan's own record, its dry run and its rule:tp check still refuse it.
func TestRecordServiceContract_StalePlanDoesNotLockItsAmendment(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	if err := r.record(r.plan(t)); err != nil {
		t.Fatal(err)
	}
	amended, op := r.amendedContract(t)
	if err := recordContract(t, r.s, r.birth, planKey, amended); err != nil {
		t.Fatalf("the amendment adding a param to %s was refused: %v", op, err)
	}
	// Non-vacuity: the amendment made the plan stale, and the whole-document gate saw it.
	proj, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	findings, typed, err := documentFindings(raw)
	if err != nil {
		t.Fatal(err)
	}
	var downgraded int
	for _, f := range applyStalePlanDowngrades(proj, writeGatePolicies(proj, findings, typed), typed, "") {
		if strings.Contains(f.Message, "re-fill is owed by the component's restaged test-plan task") {
			downgraded++
		}
	}
	if downgraded == 0 {
		t.Fatal("the amendment left the plan current: the case proves nothing")
	}
	assertDocumentChecksOnAStalePlan(t, r, raw)
	r.as(t)
	if err := r.record(r.plan(t)); err == nil || !strings.Contains(err.Error(), "STALE/missing") {
		t.Errorf("the stale plan's own record must still be refused naming STALE/missing, got %v", err)
	}
	if out, err := r.check(t, r.plan(t)); err != nil || !strings.Contains(out, "STALE/missing") {
		t.Errorf("the dry run must still report the stale plan: %q, %v", out, err)
	}
	if status, log := runCheckOn(t, r.s.StateRoot, tpCheck(planKey)); status != checkFail || !strings.Contains(log, "STALE/missing") || strings.Contains(log, "re-fill is owed") {
		t.Errorf("rule:tp:%s must still fail on the stale plan at full severity (status %s):\n%s", planKey, status, log)
	}
}

// assertDocumentChecksOnAStalePlan holds the document-scoped checks over a document whose plan of planKey
// is stale: the amending task's rule:project agrees with the write, and the built app's own gate
// (pinned) stays strict.
func assertDocumentChecksOnAStalePlan(t *testing.T, r planRig, raw []byte) {
	t.Helper()
	// The amending design task's own gate, rule:project (a document-scoped check), agrees with the write:
	// it is not red on the stale plan, whose findings it logs as downgraded Warnings.
	project := review.SpecCheck{ID: "rule:project", Kind: "rule", TimeoutSec: 120}
	if status, log := runCheckOn(t, r.s.StateRoot, project); status != checkPass || !strings.Contains(log, "re-fill is owed") {
		t.Errorf("rule:project must pass on the amendment, logging the stale plan as a Warning (status %s):\n%s", status, log)
	}
	// PINNED (EARMARK, Task 6.11 fix round 2 item 3): the built app's own Method gate (validate.Check,
	// whose design verdict is GateFindings) stays strict, so a component's archCheck during construction
	// or integration is red on another component's stale plan until that plan is re-filled. A GateRed
	// whose only Errors are a peer's stale-plan findings is today charged to the agent like any other.
	gate, err := validate.GateFindings(raw, methodcheck.ProjectSpec{SupportedSurfaces: methodcheckOptions().SupportedSurfaces})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(gate, func(f methodcheck.Finding) bool {
		return f.Severity == methodcheck.SeverityError && f.RuleID == "STALE" && strings.Contains(sectionOf(f), "phaseArtifacts.testPlan."+planKey)
	}) {
		t.Errorf("the built app's gate no longer holds the stale plan as an Error: the pinned behaviour changed, re-read the earmark")
	}
}

// A platform-owned finding stays an Error through the plan gate and the whole-document write gate
// under a waiver of its family; and the plan's own finding of that family still refuses the plan gate
// under the same waiver (a waiver never covers a plan being written).
func TestPlatformFindingIsNeverWaivedEndToEnd(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	if err := r.record(r.plan(t)); err != nil {
		t.Fatal(err)
	}
	r.withWaivers(t, projectstate.RuleWaiver{Rule: "VALUE", Expires: "2099-12-31", Reason: "test"})
	prev := tier1
	tier1 = func([]byte) func(testplan.PlanForm, testplan.TestPlanRecord) []testplan.Finding {
		return func(testplan.PlanForm, testplan.TestPlanRecord) []testplan.Finding {
			return []testplan.Finding{testplan.EmitFinding(testplan.RecordHole, "a stand-in generator gap")}
		}
	}
	t.Cleanup(func() { tier1 = prev })

	if out, err := r.check(t, r.plan(t)); err != nil || !strings.Contains(out, "finding(s);") || !strings.Contains(out, "VALUE/emit") {
		t.Errorf("the plan gate must refuse with the platform's VALUE/emit as an Error: %q, %v", out, err)
	}
	err := r.s.recordPhaseArtifact(planKey, map[string]any{"integrationNote": map[string]any{"component": planKey, "content": "# Integrated"}})
	if err == nil || !strings.Contains(err.Error(), "VALUE/emit") {
		t.Errorf("the whole-document write gate must refuse with the recorded plan's VALUE/emit, got %v", err)
	}
	// The plan's own VALUE Error is not waived either (the Tier 1 stand-in does not run over it).
	bad := r.plan(t)
	blankReturns(t, bad, returnsHoles(t, bad)[0])
	if out, err := r.check(t, bad); err != nil || !strings.Contains(out, "finding(s);") || !strings.Contains(out, "VALUE/empty-returns") {
		t.Errorf("the plan's own VALUE Error must refuse the plan gate under the waiver: %q, %v", out, err)
	}
}

// A plan whose own Error its document waives still refuses a plan blocker: the admission applies the
// waivers to the design findings only, as the plan gate applies none to the plan's own.
func TestReportPlanBlocker_WaivedPlanFindingStillRefuses(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:7")
	assertBusObsE(t, r)
	r.withWaivers(t, projectstate.RuleWaiver{Rule: "VALUE", Expires: "2099-12-31", Reason: "test"})
	bad := r.ownPlan(t)
	blankReturns(t, bad, returnsHoles(t, bad)[0])
	b, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.s.reportPlanBlocker(reportPlanBlockerInput{Contract: r.keyOf(t), Plan: b, FindingRefs: []string{busObsERef}, Rationale: "the bus's only reads block"})
	if err == nil || !strings.Contains(err.Error(), "VALUE/empty-returns") {
		t.Fatalf("a plan whose own Error is waived must still refuse the blocker, naming it: %v", err)
	}
}
