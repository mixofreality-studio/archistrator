package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// blockedRefs is the references checkTestPlan's blocked section lists, in order.
func blockedRefs(out string) []string {
	_, section, ok := strings.Cut(out, blockedSectionHeading)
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

// The record's refusal of a plan with a finding of its own still lists the blockers beside it.
func TestRecordRefusal_ListsTheBlockers(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:6")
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
	if err := r.s.planGateRefusal(reporterKey, b); err == nil || !slices.Contains(blockedRefs(err.Error()), busObsERef) {
		t.Errorf("the record's refusal does not list the blockers: %v", err)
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
