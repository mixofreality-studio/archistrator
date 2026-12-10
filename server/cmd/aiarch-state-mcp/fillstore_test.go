package main

// fillstore_test.go — RUN-050 F6: a retry runs in a fresh worktree, so the gitignored
// .aiarch/fill/<planKey>.json the last attempt wrote is gone and the stp refilled ~190 holes. The state
// tool keeps the latest fill each plan verb was offered in the venue's fill store (AIARCH_FILL_STORE,
// outside the worktree and outside git), one per plan key, and drops it once the plan records; the
// local venue seeds the next attempt's worktree from it (fillstore_venue_test.go).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// storedFill is the fill the store keeps for key, "" when none.
func storedFill(t *testing.T, store, key string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(store, key+".json")) //nolint:gosec // G304: the test's own temp store.
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Every plan verb keeps the fill it was offered (the latest wins), and recording the plan drops it.
func TestFillStore_KeepsTheLatestOfferedFillUntilThePlanRecords(t *testing.T) {
	r := claimRig(t, "C-list-ruling-engine:stp:1")
	store := filepath.Join(t.TempDir(), "store")
	r.s.FillStore = store

	bad := r.plan(t)
	blankReturns(t, bad, returnsHoles(t, bad)[0])
	rel := r.writeFill(t, fillDir+"/"+planKey+".json", mustMarshal(t, bad))
	if _, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, FillPath: rel}); err != nil {
		t.Fatal(err)
	}
	if got := storedFill(t, store, planKey); !jsonEqual([]byte(got), mustMarshal(t, bad)) {
		t.Fatalf("checkTestPlan kept %q, want the fill it was offered", got)
	}
	// A report the gates refuse still offered its fill: the latest offer is kept.
	plan, ref, _ := separated(t, r)
	if _, err := r.claim(t, plan, "", ref); err == nil {
		t.Fatal("the undisputed claim was admitted")
	}
	if got := storedFill(t, store, planKey); !jsonEqual([]byte(got), mustMarshal(t, plan)) {
		t.Fatal("reportPlanBlocker did not keep the fill it was offered")
	}
	good := r.writeFill(t, fillDir+"/"+planKey+".json", mustMarshal(t, r.plan(t)))
	if err := r.s.recordPhaseArtifactJSON(planKey, nil, good); err != nil {
		t.Fatalf("record the plan: %v", err)
	}
	if got := storedFill(t, store, planKey); got != "" {
		t.Errorf("the recorded plan's fill is still kept (%d bytes)", len(got))
	}
	// Without a store (the cloud venue, a hand-run session) nothing is kept anywhere.
	r.s.FillStore = ""
	if _, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, FillPath: rel}); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(store); len(entries) != 0 {
		t.Errorf("a session without a store kept %d file(s)", len(entries))
	}
}

// A key that is not one plan file's name is never written outside the store.
func TestFillStore_RefusesKeysThatLeaveTheStore(t *testing.T) {
	store := t.TempDir()
	s := &Session{FillStore: store}
	for _, key := range []string{"../escape", "a/b", "", ".hidden", ".."} {
		s.keepFill(key, []byte(`{"contract":"x"}`))
	}
	entries, err := os.ReadDir(filepath.Dir(store))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "escape") {
			t.Errorf("a key climbed out of the store: %s", e.Name())
		}
	}
	if inside, _ := os.ReadDir(store); len(inside) != 0 {
		t.Errorf("unsafe keys were kept: %d file(s)", len(inside))
	}
}
