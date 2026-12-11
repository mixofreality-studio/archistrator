package internal_test

import (
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// assertFailedInView holds an activity that stopped to what a reader of the project view (the bench's
// drive among them, RUN-056) ends a blocked run on: the activity view's state is failed, and its row
// carries the failure reason and a non-empty detail.
func assertFailedInView(t *testing.T, r *varianceRun, activity string, reason projectstate.FailureReason) {
	t.Helper()
	view, err := r.mgr.QueryActivityView(viewCtx(), varProject, delivery.ActivityID(activity))
	if err != nil {
		t.Fatalf("the activity view of %s: %v", activity, err)
	}
	if view.State != delivery.ActivityViewFailed {
		t.Errorf("%s reads %q in the project view, want %q", activity, view.State, delivery.ActivityViewFailed)
	}
	row := rowOf(t, r, activity)
	if row.FailureReason != reason || row.FailureDetail == "" {
		t.Errorf("%s's row carries failureReason %v and detail %q, want %v and a detail", activity, row.FailureReason, row.FailureDetail, reason)
	}
}
