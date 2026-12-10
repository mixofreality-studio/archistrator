package main

// nohonestfill_guard_test.go — the session's guards on the claim (review of 8c925e59, minors): a
// dispute is taken only for a claim this session has seen refused with a counter-example, and only up
// to maxDisputeBytes; a claim refused again and again stops re-sending its counter-example; and a fill
// recorded under a key the plan gate refuses is never kept for a retry.

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReportPlanBlocker_DisputeOnlyAfterACounterExample(t *testing.T) {
	r := claimRig(t, "C-list-ruling-engine:stp:6")
	plan, ref, _ := separated(t, r)
	if _, err := r.claim(t, plan, "the witness is wrong", ref); err == nil || !strings.Contains(err.Error(), "dispute only after a counter-example") {
		t.Fatalf("a dispute before any counter-example must be refused, got %v", err)
	}
	if b, d := r.blockers(t), r.defects(t); len(b) != 0 || len(d) != 0 {
		t.Fatalf("a refused dispute filed %d blocker(s) and %d defect(s)", len(b), len(d))
	}
	if _, err := r.claim(t, plan, "", ref); err == nil {
		t.Fatal("the undisputed claim was admitted")
	}
	if _, err := r.claim(t, plan, strings.Repeat("x", maxDisputeBytes+1), ref); err == nil || !strings.Contains(err.Error(), "dispute") {
		t.Fatalf("an oversized dispute must be refused, got %v", err)
	}
	if _, err := r.claim(t, plan, "the witness answers P2 refused on a [permitted] path", ref); err != nil {
		t.Fatalf("a dispute after the counter-example was refused: %v", err)
	}
}

func TestReportPlanBlocker_RepeatedRefusalsStopResendingTheCounterExample(t *testing.T) {
	r := claimRig(t, "C-list-ruling-engine:stp:7")
	plan, ref, sp := separated(t, r)
	hole := filepath.ToSlash(sp.A) + "/s"
	for i := 1; i <= maxClaimRefusals; i++ {
		_, err := r.claim(t, plan, "", ref)
		if err == nil || !strings.Contains(err.Error(), hole) {
			t.Fatalf("refusal %d does not carry the counter-example: %v", i, err)
		}
	}
	_, err := r.claim(t, plan, "", ref)
	if err == nil || !strings.Contains(err.Error(), "adopt the counter-example or dispute it") || strings.Contains(err.Error(), hole) {
		t.Fatalf("refusal %d must only say to adopt or dispute, got %v", maxClaimRefusals+1, err)
	}
}

func TestFillStore_NeverKeepsAFillUnderARefusedKey(t *testing.T) {
	r := claimRig(t, "C-list-ruling-engine:stp:8")
	store := filepath.Join(t.TempDir(), "store")
	r.s.FillStore = store
	rel := r.writeFill(t, fillDir+"/ghost.json", mustMarshal(t, r.plan(t)))
	if err := r.s.recordPhaseArtifactJSON("ghostContract", nil, rel); err == nil {
		t.Fatal("a plan under no contract key was recorded")
	}
	if got := storedFill(t, store, "ghostContract"); got != "" {
		t.Errorf("a fill under a refused key was kept (%d bytes)", len(got))
	}
}
