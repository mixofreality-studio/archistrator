package internal_test

// staleplan_reread_test.go — the delivery walk pairs a document with the plans stale in it (Task 6.15
// A2.1): the stale read names the version it judged, and a walk whose document read is another version
// (main moved between the two reads) reads both again rather than acting on one version's plans beside
// another's rows. Each test answers main's first stale read with the judgment of the previous version, as
// a read made just before main moved would, and the walk must act on the version it then reads.

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// raceOnMain answers main's first stale read once armed() holds with the judgment of the version
// before the one it read (plans: what that older judgment held), then every read as the repo does.
type raceOnMain struct {
	projectstate.DesignSessionAccess
	armed func() bool
	plans map[string]string
	mu    sync.Mutex
	raced bool
	reads int // main's stale reads after the race, the re-read among them
}

func (r *raceOnMain) ReadStalePlansOnBranch(rc fwra.Context, id projectstate.ProjectID, branch string) (projectstate.StalePlanDigests, error) {
	got, err := r.DesignSessionAccess.ReadStalePlansOnBranch(rc, id, branch)
	if err != nil || branch != "" || !r.armed() {
		return got, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.raced {
		r.reads++
		return got, nil
	}
	r.raced = true
	return projectstate.StalePlanDigests{Version: got.Version - 1, Plans: r.plans}, nil
}

// After the Manager's merge, main's stale plans are judged on the version restageStalePlansOnMain read:
// a judgment of the version before the merge (nothing stale yet) is read again, and the client whose
// plan the merge staled is re-opened at its plan review.
func TestStalePlan_RestageRereadsAJudgmentOfAnotherVersion(t *testing.T) {
	url := repoWith(t, managerActivity, noMutation, amendManager(t), map[string]any{})
	merged := false
	race := &raceOnMain{DesignSessionAccess: projectstate.NewGitLocalDesignSessionAccess(url), armed: func() bool { return merged }, plans: map[string]string{}}
	r := newVarianceRunSeen(t, url, nil, nil, race)
	*r.onSubmit = func(spec agenticjob.PipelineSpec) {
		if spec.DispatchInputs[agenticjob.DispatchInputJobKey] == agenticjob.DispatchJobMerge && spec.DispatchInputs["activity_id"] == managerActivity {
			landBranch(t, url, managerActivity)
			merged = true
		}
	}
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
	r.runActivity(t, managerActivity, activityOf(t, managerActivity), everyServiceTaskPassed(managerActivity), func() bool {
		return slices.Contains(reopened, "C-todo-api@stpReview") || rowOf(t, r, managerActivity).FailureReason != projectstate.FailureReasonUnknown
	})
	if row := rowOf(t, r, managerActivity); row.FailureReason != projectstate.FailureReasonUnknown {
		t.Fatalf("the manager's walk ended (%v: %s)", row.FailureReason, row.FailureDetail)
	}
	if !race.raced {
		t.Fatal("main's stale plans were never read after the merge: the case proves nothing")
	}
	if !slices.Contains(reopened, "C-todo-api@stpReview") {
		t.Fatalf("todoApi's walk was not re-opened: the walk acted on a judgment of the version before the merge (re-opened: %v)", reopened)
	}
	if race.reads == 0 {
		t.Error("main's stale plans were not read again after the mismatched judgment")
	}
}

// At the Manager's design review, the plans already stale on main are judged on the version the walk
// read: a judgment of another version (one in which todoApi's plan was already stale, so the amendment
// would not be the one staling it) is read again, and the amendment that stales the finished client's
// plan is refused.
func TestStalePlan_PeerRefusalRereadsAJudgmentOfAnotherVersion(t *testing.T) {
	url := repoWith(t, managerActivity, withFinishedPeers(t), func(top map[string]any) {
		withFinishedPeers(t)(top)
		amendManager(t)(top)
	}, map[string]any{})
	race := &raceOnMain{DesignSessionAccess: projectstate.NewGitLocalDesignSessionAccess(url), armed: func() bool { return true }, plans: map[string]string{"todoApi": ""}}
	r := newVarianceRunSeen(t, url, nil, nil, race)
	activity, resume := managerWalk(t)
	r.runActivity(t, managerActivity, activity, resume, func() bool {
		return rowOf(t, r, managerActivity).FailureReason != projectstate.FailureReasonUnknown ||
			len(r.attemptsOf(t, managerActivity, "stp")) > 0
	})
	if !race.raced {
		t.Fatal("main's stale plans were never read: the case proves nothing")
	}
	row := rowOf(t, r, managerActivity)
	if row.FailureReason == projectstate.FailureReasonUnknown || !strings.Contains(row.FailureDetail, "todoApi") || !strings.Contains(row.FailureDetail, "C-todo-api") {
		t.Fatalf("the amendment must be refused naming todoApi's plan and its finished activity (the walk read a judgment of another version as main's), got %v: %s", row.FailureReason, row.FailureDetail)
	}
}
