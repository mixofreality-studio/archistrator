package main

// planblocked.go — what blocks a test plan, shown to the engineer who fills it (Task 6.13 I-2). The
// plan gate judges only the plan's own findings, so a design finding that keeps the plan from being
// written honestly never reaches the engineer through it. checkTestPlan and the record's refusal list
// those findings in a section of their own, each by the exact reference reportPlanBlocker admits
// (projectstate.PlanBlockers is AdmitBlockerRefs' own admission, read for every reference), so the
// engineer can report them and stop. The section is information: it changes no verdict.

import (
	"fmt"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// blockedSectionHeading heads the section on a contract's plan.
const blockedSectionHeading = "Blocked by findings this plan does not own — report them with reportPlanBlocker (they do not change the verdict above):"

// blockedAcceptanceHeading heads the section on the acceptance plan, whose step holds no
// reportPlanBlocker: the operator routes what blocks it.
const blockedAcceptanceHeading = "Blocked by findings this plan does not own — name them in your task summary for the operator to route (they do not change the verdict above):"

// blockedSection is the section for the plan of key in candidate (the document with the fill in it), ""
// when nothing blocks it. A contract's plan needs the job's component (whose scope a blocker must sit
// in); without one, nothing is listed.
func (s *Session) blockedSection(candidate []byte, key string) string {
	heading := blockedSectionHeading
	if key == testplan.AcceptanceKey {
		heading = blockedAcceptanceHeading
	} else if s.ComponentID == "" {
		return ""
	}
	blockers, err := projectstate.PlanBlockers(candidate, validateOptions(), waiverToday(), s.ComponentID, key)
	if err != nil {
		return fmt.Sprintf("\nThe findings that block this plan could not be listed: %v\n", err)
	}
	if len(blockers) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", heading)
	for _, f := range blockers {
		fmt.Fprintf(&b, "  - %s (owner: %s)\n      %s\n", f.Ref, projectstate.FindingOwnerText(f.Owner), f.Text)
	}
	return b.String()
}
