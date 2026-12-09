package internal_test

import (
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
)

// An incomplete scenario of a committed fill (testplan.IncompleteScenarios: legacy state, since Check
// refuses every unanswered hole at a write) reaches the scenarios view as the platform's Incomplete skip,
// with the platform's own bounded reason (testplan.Incomplete.Reason), the one the generated test skips
// with: never a hand-rolled copy (Task 6.12b fix M-2).
func TestScenarioViewCarriesTheIncompleteSkip(t *testing.T) {
	proj := *ownProject(t)
	key, pid := "deliveryManager", "archistrator"
	v, err := viewManager(proj, nil).QueryProjectView(viewCtx(), delivery.ProjectViewQuery{Kind: delivery.ProjectViewScenarios, ProjectID: &pid, ComponentID: &key})
	if err != nil {
		t.Fatal(err)
	}
	skipped, elided := 0, 0
	for _, sv := range v.Scenarios {
		if sv.Lowered == nil || sv.Lowered.Skip == nil {
			continue
		}
		inc, ok := (*sv.Lowered.Skip).(*delivery.IncompleteSkipView)
		if !ok {
			continue
		}
		skipped++
		if !strings.HasPrefix(inc.Reason, "incomplete plan: ") || len(inc.Holes) == 0 {
			t.Errorf("%s: reason %q over %d holes", sv.Id, inc.Reason, len(inc.Holes))
		}
		if strings.HasSuffix(inc.Reason, ", …") {
			elided++
			if n := strings.Count(inc.Reason, ", "); n != 5 || len(inc.Holes) <= 5 {
				t.Errorf("%s: reason %q names more than five holes, or elides none of %d", sv.Id, inc.Reason, len(inc.Holes))
			}
		}
	}
	if skipped == 0 || elided == 0 {
		t.Fatalf("%s: %d scenarios carry the Incomplete skip, %d of them bounded; the own plan is incomplete, so the test proves nothing", key, skipped, elided)
	}
}
