package internal_test

// staleplan_restage_test.go — a recorded test plan made stale by a design amendment is re-filled, not
// left behind (test-plan redesign Task 6.11, fix round 2): an activity whose own plan is stale restages
// its stp before construction runs against it (the seeded first pass included); a Manager amendment
// that stales a machine client's plan is refused when that client already passed, and re-opens the
// client's plan review when it has not.

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-conformance"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// addParam adds a required string param named note to operation op of contract key in the generic
// document top: every step on op gains an input hole, so the contract's recorded plan goes stale.
func addParam(t *testing.T, top map[string]any, key, op string) {
	t.Helper()
	sc := top["serviceContracts"].(map[string]any)[key].(map[string]any)
	for _, o := range sc["interface"].(map[string]any)["operations"].([]any) {
		om := o.(map[string]any)
		if om["name"] == op {
			params, _ := om["params"].([]any)
			om["params"] = append(params, map[string]any{"name": "note", "schema": map[string]any{"type": "string"}})
			return
		}
	}
	t.Fatalf("contract %s has no operation %s", key, op)
}

// staleOwnPlan amends todoListAccess so the fixture's recorded plan of it is stale.
func staleOwnPlan(t *testing.T) func(map[string]any) {
	return func(top map[string]any) { addParam(t, top, "todoListAccess", "RecordTodo") }
}

// An activity seeded past its plan review with a stale own plan restages the stp before construction
// runs: the plan is re-filled against the amended form first.
func TestStalePlan_SeededActivityRestagesItsStp(t *testing.T) {
	r := newVarianceRunOn(t, mainRepo(t, staleOwnPlan(t)), nil, nil)
	activity, _ := serviceActivityInput(t)
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview", "stp", "stpReview"} {
		passed[id] = 2
	}
	resume := map[string]any{"byTask": passed, "produced": map[string]any{"stp": map[string]any{"AttemptID": varActivity + ":stp:1"}}}
	r.runActivity(t, varActivity, activity, resume, func() bool {
		return len(r.attemptsOf(t, varActivity, "stp")) > 0 || len(r.attemptsOf(t, varActivity, "construction")) > 0 || r.rowFailureOK()
	})
	if r.rowFailureOK() {
		t.Fatalf("the walk ended (%v: %s)", r.rowFailure(t), r.rowDetail(t))
	}
	stp, built := r.attemptsOf(t, varActivity, "stp"), r.attemptsOf(t, varActivity, "construction")
	if len(stp) == 0 || stp[0].EndedAt == nil {
		t.Fatalf("the stale plan's stp was not restaged (stp attempts %d)", len(stp))
	}
	if len(built) > 0 && (built[0].StartedAt == nil || built[0].StartedAt.Before(*stp[0].EndedAt)) {
		t.Fatalf("construction started before the restaged stp ended: the stale plan must be re-filled first")
	}
}

// Control: the same seeded walk over a current plan runs construction and does not restage the stp.
func TestStalePlan_CurrentPlanIsNotRestaged(t *testing.T) {
	r := newVarianceRunOn(t, mainRepo(t, noMutation), nil, nil)
	activity, _ := serviceActivityInput(t)
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview", "stp", "stpReview"} {
		passed[id] = 2
	}
	resume := map[string]any{"byTask": passed, "produced": map[string]any{"stp": map[string]any{"AttemptID": varActivity + ":stp:1"}}}
	r.runActivity(t, varActivity, activity, resume, func() bool {
		return len(r.attemptsOf(t, varActivity, "stp")) > 0 || len(r.attemptsOf(t, varActivity, "construction")) > 0 || r.rowFailureOK()
	})
	if stp, built := r.attemptsOf(t, varActivity, "stp"), r.attemptsOf(t, varActivity, "construction"); len(stp) > 0 || len(built) == 0 {
		t.Fatalf("stp attempts %d, construction attempts %d: a current plan must not be restaged", len(stp), len(built))
	}
}

// managerActivity is list-manager's activity and its walk input, resumed with its detailed design
// drafted and its design review still to pass.
const managerActivity = "C-list-manager"

func managerWalk(t *testing.T) (activity, resume map[string]any) {
	t.Helper()
	activity, _ = serviceActivityInput(t)
	activity["ActivityID"], activity["ComponentID"], activity["Layer"] = managerActivity, "list-manager", "Manager"
	passed := map[string]int{"srs": 2, "srsReview": 2, "detailedDesign": 2}
	return activity, map[string]any{"byTask": passed, "produced": map[string]any{
		"detailedDesign": map[string]any{"AttemptID": managerActivity + ":detailedDesign:1"},
	}}
}

// amendManager is the manager's branch: AddTodo gains a param, and so does its machine client
// todoApi's derived ListAddTodo (as recording the Manager re-derives it), whose recorded plan goes
// stale.
func amendManager(t *testing.T) func(map[string]any) {
	return func(top map[string]any) {
		addParam(t, top, "listManager", "AddTodo")
		addParam(t, top, "todoApi", "ListAddTodo")
		// The manager's own plan is the manager's stp to re-fill (TestStalePlan_SeededActivityRestagesItsStp);
		// here it is not drafted yet, so only the peers' plans are judged.
		delete(top["phaseArtifacts"].(map[string]any)["testPlan"].(map[string]any), "listManager")
	}
}

// withFinishedPeers is main with every activity of the fixture recorded done but the manager's own.
func withFinishedPeers(t *testing.T) func(map[string]any) {
	return func(top map[string]any) {
		raw, err := conformance.Fixture("todomvc")
		if err != nil {
			t.Fatal(err)
		}
		var fx map[string]any
		if err := json.Unmarshal(raw, &fx); err != nil {
			t.Fatal(err)
		}
		rows := fx["activityExecution"].(map[string]any)
		delete(rows, managerActivity)
		top["activityExecution"] = rows
	}
}

// A Manager amendment that stales a finished machine client's plan is refused: the client's pass would
// stand on the old form. The manager's walk ends naming the client.
func TestStalePlan_ManagerAmendmentRefusedWhenTheClientPassed(t *testing.T) {
	url := repoWith(t, managerActivity, withFinishedPeers(t), func(top map[string]any) {
		withFinishedPeers(t)(top)
		amendManager(t)(top)
	}, map[string]any{})
	r := newVarianceRunOn(t, url, nil, nil)
	activity, resume := managerWalk(t)
	r.runActivity(t, managerActivity, activity, resume, func() bool {
		return rowOf(t, r, managerActivity).FailureReason != projectstate.FailureReasonUnknown ||
			len(r.attemptsOf(t, managerActivity, "stp")) > 0
	})
	row := rowOf(t, r, managerActivity)
	if row.FailureReason == projectstate.FailureReasonUnknown || !strings.Contains(row.FailureDetail, "todoApi") || !strings.Contains(row.FailureDetail, "C-todo-api") {
		t.Fatalf("the amendment must be refused naming todoApi's plan and its finished activity, got %v: %s", row.FailureReason, row.FailureDetail)
	}
}

// The same amendment while the client has not run yet re-opens the client's plan review: the manager
// starts the client's walk (a child it does not wait for) re-opened at stpReview, and goes on. The test
// stops once the start is seen; the re-opened walk itself is the reopen machinery's own
// (TestRestage_ReopenInputRestagesThePassedConsumers).
func TestStalePlan_ManagerAmendmentReopensAnUnfinishedClient(t *testing.T) {
	url := repoWith(t, managerActivity, noMutation, amendManager(t), map[string]any{})
	r := newVarianceRunOn(t, url, nil, nil)
	// The re-opened client walks run on, abandoned: the test does not wait for them.
	r.env.SetDetachedChildWait(false)
	var reopened []string
	r.env.SetOnChildWorkflowStartedListener(func(_ *workflow.Info, _ workflow.Context, args converter.EncodedValues) {
		var in struct {
			ActivityID string
			Reopen     *struct{ TaskID string }
		}
		if args.Get(&in) == nil && in.Reopen != nil {
			reopened = append(reopened, in.ActivityID+"@"+in.Reopen.TaskID)
		}
	})
	activity, resume := managerWalk(t)
	r.runActivity(t, managerActivity, activity, resume, func() bool {
		return slices.Contains(reopened, "C-todo-api@stpReview") || rowOf(t, r, managerActivity).FailureReason != projectstate.FailureReasonUnknown
	})
	if row := rowOf(t, r, managerActivity); row.FailureReason != projectstate.FailureReasonUnknown {
		t.Fatalf("the manager's walk ended (%v: %s)", row.FailureReason, row.FailureDetail)
	}
	if !slices.Contains(reopened, "C-todo-api@stpReview") {
		t.Fatalf("todoApi's walk was not started re-opened at stpReview; re-opened: %v", reopened)
	}
}
