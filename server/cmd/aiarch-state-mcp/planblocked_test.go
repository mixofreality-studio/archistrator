package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// blockedRefs is the references checkTestPlan's blocked section lists, in order.
func blockedRefs(out string) []string { return blockedRefsUnder(out, blockedSectionHeading) }

// blockedRefsUnder is the references the section under heading lists, in order.
func blockedRefsUnder(out, heading string) []string {
	_, section, ok := strings.Cut(out, heading)
	if !ok {
		return nil
	}
	var refs []string
	for line := range strings.SplitSeq(section, "\n") {
		item, isItem := strings.CutPrefix(line, "  - ")
		if !isItem {
			continue
		}
		if i := strings.LastIndex(item, " (owner: "); i >= 0 {
			refs = append(refs, item[:i])
		}
	}
	return refs
}

// The testing skill teaches step 7 against the section this file prints: the seated skill names its
// heading, so the procedure and the output cannot drift apart.
func TestBlockedSection_TheSkillNamesItsHeading(t *testing.T) {
	skill, err := os.ReadFile(filepath.Join(repoRoot(t), ".claude", "skills", "the-method-testing", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, heading := range []string{blockedSectionHeading, blockedAcceptanceHeading} {
		name, _, _ := strings.Cut(heading, " — ")
		if !strings.HasPrefix(heading, "Blocked by findings this plan does not own") || !strings.Contains(string(skill), name) {
			t.Errorf("the testing skill does not name the blocked section %q", name)
		}
	}
}

// checkTestPlan shows the stp what blocks it (Task 6.13 I-2): the design findings its plan does not own,
// each by the exact reference reportPlanBlocker admits, in a section of its own that changes no verdict,
// on the full check, the partial check and the record's refusal alike. A plan whose component never
// touches the finding is shown nothing.
func TestCheckTestPlan_ListsTheBlockersReportPlanBlockerAdmits(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:5")
	assertBusObsE(t, r)
	fill, err := json.Marshal(r.ownPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, partial := range []bool{false, true} {
		out, err := r.s.checkTestPlan(checkTestPlanInput{Contract: reporterKey, Fill: fill, Partial: partial})
		if err != nil {
			t.Fatalf("partial=%v: %v", partial, err)
		}
		if !strings.HasPrefix(out, "No findings") {
			t.Errorf("partial=%v: the blocked section changed the verdict:\n%s", partial, out)
		}
		refs := blockedRefs(out)
		if !slices.Contains(refs, busObsERef) || !strings.Contains(out, "(owner: ") {
			t.Fatalf("partial=%v: the check lists no %s with its owner:\n%s", partial, busObsERef, out)
		}
		if partial {
			continue
		}
		if _, err := r.report(t, r.ownPlan(t), refs...); err != nil {
			t.Fatalf("reportPlanBlocker refused the references checkTestPlan printed %v: %v", refs, err)
		}
	}
}

// countBlockerRuns swaps the blocker computation for one that counts its runs and returns the real
// answer, restored when the test ends.
func countBlockerRuns(t *testing.T) *int {
	t.Helper()
	runs, compute := 0, planBlockersFor
	planBlockersFor = func(raw []byte, o validate.Options, today time.Time, componentID, contract string) ([]projectstate.BlockerCandidate, error) {
		runs++
		return compute(raw, o, today, componentID, contract)
	}
	t.Cleanup(func() { planBlockersFor = compute })
	return &runs
}

// The blocked section is built only beside a clean own verdict: a check the plan still fails, and the
// record's refusal (which always carries the plan's own Errors), never run the whole-document blocker
// computation and print no section.
func TestBlockedSection_NotBuiltBesideOwnErrors(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:6")
	runs := countBlockerRuns(t)
	bad := r.ownPlan(t)
	holes, ok := bad["holes"].(map[string]any)
	if !ok || len(holes) == 0 {
		t.Fatalf("the fixture's plan has no holes: %v", bad["holes"])
	}
	for id := range holes {
		delete(holes, id) // one unanswered hole: a finding of the plan's own
		break
	}
	b, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.s.checkTestPlan(checkTestPlanInput{Contract: reporterKey, Fill: b})
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(out, "No findings") || strings.Contains(out, "Blocked by findings") {
		t.Errorf("a check with an own Error must report it and no blocked section:\n%s", out)
	}
	if err := r.s.planGateRefusal(reporterKey, b); err == nil || strings.Contains(err.Error(), "Blocked by findings") {
		t.Errorf("the record must refuse the plan, without a blocked section: %v", err)
	}
	if *runs != 0 {
		t.Errorf("the blocker computation ran %d time(s) beside the plan's own Errors", *runs)
	}
	// Control: the clean plan runs it once.
	good, err := json.Marshal(r.ownPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.checkTestPlan(checkTestPlanInput{Contract: reporterKey, Fill: good}); err != nil {
		t.Fatal(err)
	}
	if *runs != 1 {
		t.Errorf("a clean check ran the blocker computation %d time(s), want 1", *runs)
	}
}

// The acceptance plan's section sends its blockers to the operator: its step holds no
// reportPlanBlocker.
func TestBlockedSection_AcceptanceHeading(t *testing.T) {
	planBlockersFor = func([]byte, validate.Options, time.Time, string, string) ([]projectstate.BlockerCandidate, error) {
		return []projectstate.BlockerCandidate{{Ref: busObsERef, Owner: testplan.DetailedDesign{Component: "messageBus"}, IsError: true, InScope: true, Text: "the bus has no reader"}}, nil
	}
	t.Cleanup(func() { planBlockersFor = projectstate.PlanBlockers })
	out := (&Session{}).blockedSection(nil, testplan.AcceptanceKey)
	if !strings.Contains(out, blockedAcceptanceHeading) || strings.Contains(out, "report them with reportPlanBlocker") {
		t.Errorf("the acceptance section is not headed for the operator:\n%s", out)
	}
	if !slices.Contains(blockedRefsUnder(out, blockedAcceptanceHeading), busObsERef) {
		t.Errorf("the acceptance section does not list the blocker by its reference:\n%s", out)
	}
}

// The acceptance plan's verdict carries the document's design Errors, and when those are its only
// Errors (none is the plan's own) the check reports them AND lists them in the acceptance section, by
// the reference the operator routes, under the verdict, on the real rig: the bus's OBS-E, owned by the
// bus's detailed design, beside the fixture's clean acceptance fill. The whole-document blocker run is
// made once.
func TestBlockedSection_AcceptanceVerdictOfDesignErrorsOnly(t *testing.T) {
	r := blockedRig(t, "C-acceptance:atp:1")
	assertBusObsE(t, r)
	runs := countBlockerRuns(t)
	fill, err := json.Marshal(deepCopy(t, r.fx.PhaseArtifacts.AcceptancePlan))
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.s.checkTestPlan(checkTestPlanInput{Contract: testplan.AcceptanceKey, Fill: fill})
	if err != nil {
		t.Fatal(err)
	}
	verdict, section, ok := strings.Cut(out, blockedAcceptanceHeading)
	if !ok {
		t.Fatalf("a verdict of design Errors only prints no acceptance section:\n%s", out)
	}
	if strings.HasPrefix(verdict, "No findings") || !strings.Contains(verdict, "finding(s); fix them all") || !strings.Contains(verdict, "OBS-E") {
		t.Errorf("the acceptance verdict must carry the document's design Error (the bus's OBS-E):\n%s", verdict)
	}
	if !slices.Contains(blockedRefsUnder(out, blockedAcceptanceHeading), busObsERef) || !strings.Contains(section, "(owner: ") {
		t.Errorf("the acceptance section does not list %s with its owner:\n%s", busObsERef, out)
	}
	if strings.Contains(out, blockedSectionHeading) {
		t.Errorf("the acceptance plan is shown the contract plan's reportPlanBlocker heading:\n%s", out)
	}
	if *runs != 1 {
		t.Errorf("the blocker computation ran %d time(s), want 1", *runs)
	}
}

// A plan whose component never touches the finding is shown nothing of it.
func TestCheckTestPlan_ListsNoBlockerOutsideItsScope(t *testing.T) {
	other := blockedRigAs(t, "C-list-ruling-engine:stp:2", planKey)
	ofill, err := json.Marshal(other.ownPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	out, err := other.s.checkTestPlan(checkTestPlanInput{Contract: planKey, Fill: ofill})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(blockedRefs(out), busObsERef) {
		t.Errorf("listRulingEngine's check lists the bus it never calls:\n%s", out)
	}
}
