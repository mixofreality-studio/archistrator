package internal_test

// staleplan_restage_test.go — a recorded test plan made stale by a design amendment is re-filled, not
// left behind (test-plan redesign Task 6.11, fix rounds 2-3): an activity whose own plan is stale
// restages its stp before anything scheduled after the plan's review dispatches (the seeded first pass
// included, and again whenever main moves the form under a running walk); a Manager amendment that
// stales a machine client's plan is refused when that client already passed, and re-opens the
// client's plan review once it has landed on main when it has not.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-conformance"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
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

// gitIn runs git in dir as the seed identity.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=seed", "-c", "user.email=seed@aiarch.local"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// mainMu serialises the tests' own writes to a repo's main.
var mainMu sync.Mutex

// commitOnMain commits main's document mutated by mutate, the way a merge lands a branch: through a
// clone pushed back, as the stores write main.
func commitOnMain(t *testing.T, url string, mutate func(map[string]any)) {
	t.Helper()
	commitOn(t, url, "main", mutate)
}

// commitOn commits branch's document mutated by mutate, through a clone pushed back.
func commitOn(t *testing.T, url, branch string, mutate func(map[string]any)) {
	t.Helper()
	mainMu.Lock()
	defer mainMu.Unlock()
	clone := filepath.Join(t.TempDir(), "land")
	gitIn(t, filepath.Dir(clone), "clone", "-q", "-b", branch, url, clone)
	path := filepath.Join(clone, ".aiarch", "state", "project.json")
	raw, err := os.ReadFile(path) //nolint:gosec // the test's own clone
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	mutate(top)
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil { //nolint:gosec // a repo file
		t.Fatal(err)
	}
	gitIn(t, clone, "commit", "-q", "--allow-empty", "-am", "landed")
	gitIn(t, clone, "push", "-q", "origin", branch)
}

// docOn is branch's document.
func docOn(t *testing.T, url, branch string) map[string]any {
	t.Helper()
	var top map[string]any
	if err := json.Unmarshal([]byte(gitIn(t, strings.TrimPrefix(url, "file://"), "show", branch+":.aiarch/state/project.json")), &top); err != nil {
		t.Fatal(err)
	}
	return top
}

// landBranch lands activity's branch design on main: its contracts and plans replace main's.
func landBranch(t *testing.T, url, activity string) {
	t.Helper()
	branch := docOn(t, url, "activity/"+activity)
	commitOnMain(t, url, func(top map[string]any) {
		top["serviceContracts"], top["phaseArtifacts"] = branch["serviceContracts"], branch["phaseArtifacts"]
	})
}

// staleOnMain is whether plan's recorded fill is stale on main.
func staleOnMain(t *testing.T, url, plan string) bool {
	t.Helper()
	p, _, err := projectstate.DecodeProjectJSON([]byte(gitIn(t, strings.TrimPrefix(url, "file://"), "show", "main:.aiarch/state/project.json")), "")
	if err != nil {
		t.Fatal(err)
	}
	stale, err := projectstate.StalePlans(context.Background(), &p, []string{plan})
	if err != nil {
		t.Fatal(err)
	}
	return len(stale) > 0
}

// everyServiceTaskPassed is a service walk's start with every task passed: the walk goes straight to
// its tail (the merge).
func everyServiceTaskPassed(activity string) map[string]any {
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview", "stp", "stpReview", "construction", "codeReview", "integration", "testing"} {
		passed[id] = 2
	}
	return map[string]any{"byTask": passed, "produced": map[string]any{
		"detailedDesign": map[string]any{"AttemptID": activity + ":detailedDesign:1"},
	}}
}

// End to end: the Manager's amendment stales its machine client's plan; the client is not re-opened
// while the amendment is only the Manager's branch, and once the Manager's merge lands it on main the
// client's walk is started re-opened at stpReview, over a main that derives the NEW form (its stp
// refreshes from main before it dispatches). The test stops once the start is seen; the re-opened walk
// itself is the reopen machinery's own (TestRestage_ReopenInputRestagesThePassedConsumers).
func TestStalePlan_ManagerMergeReopensTheClientAgainstTheNewForm(t *testing.T) {
	url := repoWith(t, managerActivity, noMutation, amendManager(t), map[string]any{})
	r := newVarianceRunOn(t, url, nil, nil)
	merged := false
	*r.onSubmit = func(spec agenticjob.PipelineSpec) {
		if spec.DispatchInputs[agenticjob.DispatchInputJobKey] == agenticjob.DispatchJobMerge && spec.DispatchInputs["activity_id"] == managerActivity {
			landBranch(t, url, managerActivity)
			merged = true
		}
	}
	// The re-opened client walks run on, abandoned: the test does not wait for them.
	r.env.SetDetachedChildWait(false)
	var reopened []string
	newForm := false
	r.env.SetOnChildWorkflowStartedListener(func(_ *workflow.Info, _ workflow.Context, args converter.EncodedValues) {
		var in struct {
			ActivityID string
			Reopen     *struct{ TaskID string }
		}
		if args.Get(&in) == nil && in.Reopen != nil {
			reopened = append(reopened, in.ActivityID+"@"+in.Reopen.TaskID)
			if in.ActivityID == "C-todo-api" {
				newForm = merged && staleOnMain(t, url, "todoApi")
			}
		}
	})
	if staleOnMain(t, url, "todoApi") {
		t.Fatal("todoApi's plan is stale on main before the amendment lands: the case proves nothing")
	}
	r.runActivity(t, managerActivity, activityOf(t, managerActivity), everyServiceTaskPassed(managerActivity), func() bool {
		return slices.Contains(reopened, "C-todo-api@stpReview") || rowOf(t, r, managerActivity).FailureReason != projectstate.FailureReasonUnknown
	})
	if row := rowOf(t, r, managerActivity); row.FailureReason != projectstate.FailureReasonUnknown {
		t.Fatalf("the manager's walk ended (%v: %s)", row.FailureReason, row.FailureDetail)
	}
	if !merged {
		t.Fatal("the manager's walk never merged: the case proves nothing")
	}
	if !slices.Contains(reopened, "C-todo-api@stpReview") {
		t.Fatalf("todoApi's walk was not started re-opened at stpReview after the merge; re-opened: %v", reopened)
	}
	if !newForm {
		t.Fatal("todoApi's walk was re-opened before main held the amendment: its stp would re-fill the old form")
	}
}

// Before the merge, the Manager's passed design review re-opens nothing: the amendment is only its
// branch's, and a client re-filled now would fill the old form main still derives.
func TestStalePlan_ManagerDesignReviewReopensNothingBeforeTheMerge(t *testing.T) {
	url := repoWith(t, managerActivity, noMutation, amendManager(t), map[string]any{})
	r := newVarianceRunOn(t, url, nil, nil)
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
		return len(r.attemptsOf(t, managerActivity, "stp")) > 0 || rowOf(t, r, managerActivity).FailureReason != projectstate.FailureReasonUnknown
	})
	if row := rowOf(t, r, managerActivity); row.FailureReason != projectstate.FailureReasonUnknown {
		t.Fatalf("the manager's walk ended (%v: %s)", row.FailureReason, row.FailureDetail)
	}
	if len(r.attemptsOf(t, managerActivity, "stp")) == 0 {
		t.Fatal("the manager's design review never passed: the case proves nothing")
	}
	if len(reopened) > 0 {
		t.Fatalf("the manager's design review re-opened %v before the amendment landed on main", reopened)
	}
}

// activityOf is the service walk input of activity, for the fixture's list-manager.
func activityOf(t *testing.T, activity string) map[string]any {
	t.Helper()
	in, _ := managerWalk(t)
	in["ActivityID"] = activity
	return in
}

// seededPastThePlanReview is the service walk's start with its design and plan passed: construction is
// next.
func seededPastThePlanReview() map[string]any {
	passed := map[string]int{}
	for _, id := range []string{"srs", "srsReview", "detailedDesign", "designReview", "stp", "stpReview"} {
		passed[id] = 2
	}
	return map[string]any{"byTask": passed, "produced": map[string]any{"stp": map[string]any{"AttemptID": varActivity + ":stp:1"}}}
}

// whileConstructing runs land once, the first time the activity's construction job is submitted: main
// moves while the walk is past its plan review. Every refresh of the activity's branch from main then
// does what the venue's refresh does to the design: main's contracts become the branch's.
func whileConstructing(t *testing.T, r *varianceRun, url string, land func()) {
	done := false
	*r.onSubmit = func(spec agenticjob.PipelineSpec) {
		switch {
		case spec.DispatchInputs[agenticjob.DispatchInputJobKey] == agenticjob.DispatchJobRefresh && spec.DispatchInputs["activity_id"] == varActivity:
			contracts := docOn(t, url, "main")["serviceContracts"]
			commitOn(t, url, "activity/"+varActivity, func(top map[string]any) { top["serviceContracts"] = contracts })
		case !done && spec.DispatchInputs["task_id"] == "construction":
			done = true
			land()
		}
	}
}

// A walk running past its plan review when an amendment lands on main (a peer's merge, which the
// peer's start of this walk could not reach: it was running) restages its stp at the next dispatch
// scheduled after the plan's review, over the branch refreshed from main.
func TestStalePlan_RunningWalkRestagesWhenMainMoves(t *testing.T) {
	url := branchRepo(t, varActivity, noMutation, map[string]any{})
	r := newVarianceRunOn(t, url, nil, nil)
	whileConstructing(t, r, url, func() { commitOnMain(t, url, staleOwnPlan(t)) })
	activity, _ := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, seededPastThePlanReview(), func() bool {
		return len(r.attemptsOf(t, varActivity, "stp")) > 0 || len(r.attemptsOf(t, varActivity, "integration")) > 0 || r.rowFailureOK()
	})
	if r.rowFailureOK() {
		t.Fatalf("the walk ended (%v: %s)", r.rowFailure(t), r.rowDetail(t))
	}
	built, stp := r.attemptsOf(t, varActivity, "construction"), r.attemptsOf(t, varActivity, "stp")
	if len(built) != 1 || built[0].EndedAt == nil {
		t.Fatalf("construction attempts %d: the walk must build once before main moves", len(built))
	}
	if len(stp) == 0 || stp[0].StartedAt == nil || stp[0].StartedAt.Before(*built[0].EndedAt) {
		t.Fatalf("the stp was not restaged after main moved the plan's form (stp attempts %d)", len(stp))
	}
	if got := r.attemptsOf(t, varActivity, "integration"); len(got) > 0 && got[0].StartedAt.Before(*stp[0].StartedAt) {
		t.Fatal("integration dispatched against the stale plan before its restaged stp")
	}
}

// A second staling within one walk restages again, once per form, and the walk goes on: seeded with a
// stale plan, the walk restages its stp (whose fake re-fill leaves the plan as it was: the same form
// is owed, so the walk does not restage again and builds); main then moves the form again under
// construction, and the next dispatch restages once more for the new form, then integrates.
func TestStalePlan_SecondStalingRestagesAgainWithoutALoop(t *testing.T) {
	url := committedRepo(t, varActivity, staleOwnPlan(t), map[string]any{})
	r := newVarianceRunOn(t, url, nil, nil)
	whileConstructing(t, r, url, func() {
		commitOnMain(t, url, func(top map[string]any) { addParam(t, top, "todoListAccess", "RetitleTodo") })
	})
	activity, _ := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, seededPastThePlanReview(), func() bool {
		return len(r.attemptsOf(t, varActivity, "integration")) > 0 || len(r.attemptsOf(t, varActivity, "stp")) > 2 || r.rowFailureOK()
	})
	if r.rowFailureOK() {
		t.Fatalf("the walk ended (%v: %s)", r.rowFailure(t), r.rowDetail(t))
	}
	stp, built, integrated := r.attemptsOf(t, varActivity, "stp"), r.attemptsOf(t, varActivity, "construction"), r.attemptsOf(t, varActivity, "integration")
	if len(stp) != 2 {
		t.Fatalf("stp attempts %d, want 2: one restage for each form main derived", len(stp))
	}
	if len(built) == 0 || stp[1].StartedAt.Before(*built[0].EndedAt) {
		t.Fatal("the second restage did not follow the construction under which main moved")
	}
	if len(integrated) == 0 {
		t.Fatal("the walk did not go on to integrate after the second restage")
	}
}
