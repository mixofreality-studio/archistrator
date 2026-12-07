package internal_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"go.temporal.io/sdk/client"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// The restage of a re-open lives in the walk's memory; these cases hold the walk to it across a fresh
// run (the ledger seed) and across a re-open input, and hold a peer re-open to the network's stale-pass
// rule. Every walk here is the REAL todo-list-access service walk, seeded from the ledger (no Resume).

// mainRepo is the variance repo whose main holds the fixture mutated by mutate.
func mainRepo(t *testing.T, mutate func(map[string]any)) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "variance")
	if err := os.MkdirAll(filepath.Join(dir, ".aiarch", "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".aiarch", "state", "project.json"), pbDoc(t, mutate), 0o644); err != nil { //nolint:gosec // a repo file
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-q", "-m", "arranged state"}, {"checkout", "-q", "-b", "checkout"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=seed", "-c", "user.email=seed@aiarch.local"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return "file://" + dir
}

// natpWaitsOnTheBus makes the acceptance test plan (N-ATP) depend on the bus's activity in the network:
// a pass of N-ATP then stands behind C-message-bus without depending on C-todo-list-access.
func natpWaitsOnTheBus(top map[string]any) {
	var walk func(v any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			if x["activity"] == "N-ATP" {
				if deps, ok := x["dependsOn"].([]any); ok {
					x["dependsOn"] = append(deps, "C-message-bus")
					return true
				}
			}
			for _, c := range x {
				if walk(c) {
					return true
				}
			}
		case []any:
			for _, c := range x {
				if walk(c) {
					return true
				}
			}
		}
		return false
	}
	if !walk(top["slots"]) {
		panic("the fixture's network has no N-ATP dependency")
	}
}

// completeActivity records activity's row as completed on main.
func completeActivity(t *testing.T, r *varianceRun, activity string, typ projectstate.ActivityType, variant projectstate.TestingVariant) {
	t.Helper()
	rc := fwra.Context{Context: context.Background()}
	_, err := r.ae.OpenActivity(rc, varProject, 0, activity, typ, variant, projectstate.LifecyclePin{
		TypeKey: projectstate.LifecycleKeyFor(typ, variant), AssetsVersion: "test",
	}, projectstate.RepoCredential{}, fwra.IdempotencyKey("seed-open-"+activity))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ae.RecordActivityOutcome(rc, varProject, 1, activity, projectstate.ActivityOutcomeCompleted,
		projectstate.FailureReasonUnknown, "", projectstate.RepoCredential{}, fwra.IdempotencyKey("seed-done-"+activity)); err != nil {
		t.Fatal(err)
	}
}

// A peer re-open is held to the same network rule as an upstream one: N-ATP depends on the bus's
// activity, not on the reporter, and has already passed, so re-opening the bus's design review would
// leave its pass stale. The write refusal the bus's design owns is not routed, and says why.
func TestVariance_PeerReopenRefusedWhenAPassBehindItWouldGoStale(t *testing.T) {
	r := newVarianceRunOn(t, mainRepo(t, natpWaitsOnTheBus), []agenticjob.PipelineObservation{failure(refusedBy("serviceContracts.messageBus"), true), success()}, nil)
	completeActivity(t, r, "N-ATP", projectstate.ActivityTypeTesting, projectstate.TestVariantAcceptancePlan)
	reopened := childStarts(t, r, varProject+":activity:C-message-bus")
	r.run(t, func([]projectstate.TaskAttempt) bool { return r.settled() })
	if len(*reopened) != 0 {
		t.Fatalf("the bus's walk was re-opened with N-ATP's pass behind it")
	}
	if got := r.rowFailure(t); got != projectstate.UpstreamDesignDefect {
		t.Fatalf("the activity's failure = %v, want UpstreamDesignDefect (%s)", got, r.rowDetail(t))
	}
	if d := r.rowDetail(t); !strings.Contains(d, "not routed") || !strings.Contains(d, "N-ATP already passed behind C-message-bus") {
		t.Errorf("the failure detail %q does not say the stale pass refused the re-open", d)
	}
}

// fullPass walks the activity from scratch until its testing gate holds (every work task passed),
// then stops; it returns the repo for a second walk.
func fullPass(t *testing.T, url string, byTask map[string][]agenticjob.PipelineObservation, done func(r *varianceRun) bool) {
	t.Helper()
	r := newVarianceRunOn(t, url, nil, byTask)
	activity, _ := serviceActivityInput(t)
	r.runActivity(t, varActivity, activity, nil, func() bool { return done(r) })
}

// runWith starts the walk with the raw input in, under its own workflow id, and stops it when done
// first holds. A second walk of the same activity in a fresh environment must not reuse the first
// one's (default) workflow and run ids: the facets key their idempotency on them, so the second walk's
// writes would be absorbed as replays of the first's.
func runWith(t *testing.T, r *varianceRun, id string, in map[string]any, done func() bool) {
	t.Helper()
	r.env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: id})
	r.started = r.env.Now()
	var poll func()
	poll = func() {
		if done() {
			r.env.CancelWorkflow()
			return
		}
		r.env.RegisterDelayedCallback(poll, time.Minute)
	}
	r.env.RegisterDelayedCallback(poll, time.Minute)
	r.env.ExecuteWorkflow("deliveryActivity", in)
}

// A re-open input (a peer's or an upstream round's re-open of this activity) restages what consumes the
// re-opened gate: after a full pass, a second walk started with designReview re-opened runs construction
// again, not only the judged pair.
func TestRestage_ReopenInputRestagesThePassedConsumers(t *testing.T) {
	url := varianceRepo(t, nil)
	fullPass(t, url, nil, func(r *varianceRun) bool {
		return slices.ContainsFunc(rowOf(t, r, varActivity).Reviews, func(rd projectstate.ReviewRound) bool { return string(rd.TaskID) == "testing" })
	})
	r := newVarianceRunOn(t, url, nil, nil)
	before := r.attemptsOf(t, varActivity, "construction")
	if len(before) != 1 {
		t.Fatalf("the first walk left %d construction attempts, want its one pass", len(before))
	}
	activity, _ := serviceActivityInput(t)
	in := map[string]any{"ProjectID": varProject, "ActivityID": varActivity, "Activity": activity,
		"Reopen": map[string]any{"TaskID": "designReview", "Feedback": map[string]any{"notes": "the contract changed"}}}
	runWith(t, r, varProject+":activity:"+varActivity+":reopen-walk", in, func() bool {
		return len(r.attemptsOf(t, varActivity, "construction")) > 1 || r.rowFailureOK() || r.env.Now().Sub(r.started) > 6*time.Hour
	})
	if r.rowFailureOK() {
		t.Fatalf("the re-opened walk ended (%v: %s)", r.rowFailure(t), r.rowDetail(t))
	}
	if got := len(r.attemptsOf(t, varActivity, "construction")); got < 2 {
		t.Fatalf("construction has %d attempts after the re-open: its pass against the old design was not restaged", got)
	}
}

// A fresh run seeds from the ledger, and the ledger must not resurrect a stale pass: the first walk
// passes construction, then integration's plan defect re-opens the plan, the stp's blocker re-opens the
// design, the design re-passes, and the activity exits (the stp's next generation is refused) before
// construction runs again. The second walk, seeded from that ledger, runs construction again.
func TestRestage_FreshRunRestagesAPassThatPredatesTheDesignsReopen(t *testing.T) {
	ref := pbRef(t, pbBlockingRecall, "todo-list-access", isOwnDesign)
	main := projectstate.NewGitLocalProjectStateAccess(varianceRepo(t, nil))
	proj, err := main.ReadProject(fwra.Context{Context: context.Background()}, varProject)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := projectstate.PlanHoleDigests(&proj, []string{pdContract})
	if err != nil {
		t.Fatal(err)
	}
	blocker := pbReport(ref, "sendBackToDesign", map[string]any{"component": "todoListAccess"})
	blocker["revision"], blocker["id"] = varActivity+":stp:2", varActivity+":stp:2:todoListAccess"
	// The first walk's plan fills the branch's form (the design it passes construction against), so the
	// plan is current until the design's re-open: only that makes it stale.
	url := branchRepo(t, varActivity, currentPlans(t, pbBlockingRecall), map[string]any{
		"checkRuns": []map[string]any{pdRun(1)}, "planDefects": []map[string]any{pdReport(1, baseline)},
		"planBlockers": []map[string]any{blocker},
	})
	refused := failure(&agenticjob.GenerationRefused{Generator: "make gen-models", Detail: "make gen-models: exit status 2"}, true)
	fullPass(t, url, map[string][]agenticjob.PipelineObservation{
		"integration": {pdRedAttempt()},
		"stp":         {success(), failure(&agenticjob.GateRed{Checks: []string{"rule:tp:todoListAccess"}}, true), refused},
	}, (*varianceRun).rowFailureOK)
	r := newVarianceRunOn(t, url, nil, nil)
	designBack := lastSendBackDecided(t, r, "designReview")
	construction := r.attemptsOf(t, varActivity, "construction")
	if designBack.IsZero() || len(construction) != 1 || construction[0].EndedAt == nil || !construction[0].EndedAt.Before(designBack) {
		t.Fatalf("the first walk did not leave a construction pass behind the design's re-open (construction %v, re-open %v): the case proves nothing",
			causeKinds(construction), designBack)
	}
	// The exited row is re-armed the way an operator's requeue re-arms it (OverrideActivity's note).
	row := rowOf(t, r, varActivity)
	if _, err := r.ae.RecordOperatorNote(fwra.Context{Context: context.Background()}, varProject, row.Version, varActivity,
		projectstate.OperatorNoteInput{NoteID: varActivity + ":note:reopen:test", Kind: projectstate.NoteRequeue, Gate: "reopen", Text: "run it again"},
		"", projectstate.RepoCredential{}, "seed-requeue"); err != nil {
		t.Fatal(err)
	}
	activity, _ := serviceActivityInput(t)
	runWith(t, r, varProject+":activity:"+varActivity+":second-walk", map[string]any{"ProjectID": varProject, "ActivityID": varActivity, "Activity": activity}, func() bool {
		return len(r.attemptsOf(t, varActivity, "construction")) > 1 || r.env.Now().Sub(r.started) > 2*time.Hour
	})
	if got := r.attemptsOf(t, varActivity, "construction"); len(got) < 2 || slices.ContainsFunc(got[1:], func(a projectstate.TaskAttempt) bool {
		return a.StartedAt == nil || a.StartedAt.Before(designBack)
	}) {
		t.Fatalf("the fresh run seeded construction's stale pass as current (attempts %v)", causeKinds(got))
	}
}
