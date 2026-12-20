package internal_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// A no-honest-fill claim the design gates answer, reported beside those design findings, routes to the
// design's owner (review of 8c925e59, Important 1): listRulingEngine's JudgeTitle can answer one value
// only, so the gates raise DISC-E on it and the plan's DISC findings cannot be met; the Manager re-admits
// the claims with the DISC-E findings and sends the engine's own detailed design back.

const designClaimReporter = "C-list-ruling-engine"

// pbUnsplittableTitleRuling is the fixture with listRulingEngine's JudgeTitle answering one value (a
// TitleRuling of just reason "", no error) and its plan's JudgeTitle expectations answered that value.
func pbUnsplittableTitleRuling(top map[string]any) {
	sc := top["serviceContracts"].(map[string]any)["listRulingEngine"].(map[string]any)
	sc["$defs"].(map[string]any)["TitleRuling"] = map[string]any{"type": "object", "required": []any{"reason"},
		"properties": map[string]any{"reason": map[string]any{"type": "string", "enum": []any{""}}}}
	for _, o := range sc["interface"].(map[string]any)["operations"].([]any) {
		if m := o.(map[string]any); m["name"] == "JudgeTitle" {
			m["error"] = false
		}
	}
	holes := top["phaseArtifacts"].(map[string]any)["testPlan"].(map[string]any)["listRulingEngine"].(map[string]any)["holes"].(map[string]any)
	for id, h := range holes {
		hm := h.(map[string]any)
		if v, ok := hm["model"].(map[string]any)["value"].(map[string]any); ok && hm["kind"] == "returns" {
			if _, isRuling := v["accepted"]; isRuling {
				holes[id] = map[string]any{"kind": "returns", "model": map[string]any{"value": map[string]any{"reason": ""}}}
			}
		}
	}
}

// designClaimReport is list-ruling-engine's report: every DISC finding of its plan claimed, beside the
// DISC-E findings the gates answer with, its plan offered.
func designClaimReport(t *testing.T) map[string]any {
	t.Helper()
	const key = "listRulingEngine"
	doc := pbDoc(t, pbUnsplittableTitleRuling)
	p, _, err := methodcheck.DecodeProject(doc)
	if err != nil {
		t.Fatal(err)
	}
	plan := p.PhaseArtifacts.TestPlan[key]
	var refs []string
	for _, f := range testplan.Check(p, key, plan, testplan.CheckOptions{}) {
		if ref := f.Code + "@" + f.ToMethodcheck().Location.Section; strings.HasPrefix(ref, "DISC/") {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		t.Fatal("the plan raises no DISC finding: the case proves nothing")
	}
	refs = append(refs, "DISC-E/no-kill@contract listRulingEngine op JudgeTitle", "DISC-E/separate@contract listRulingEngine op JudgeTitle")
	report := pbReportOf(designClaimReporter, key, refs[0], "platformStop", map[string]any{"capability": "as the report stamped it"})
	findings := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		findings = append(findings, map[string]any{"ref": ref, "message": "as the report stamped it",
			"route": map[string]any{"kind": "platformStop", "model": map[string]any{"capability": "forged"}}})
	}
	report["findings"] = findings
	report["plan"] = mustUnmarshalAny(t, plan)
	return report
}

func TestPlanBlocker_DesignAnsweredClaimSendsTheDesignBack(t *testing.T) {
	report := designClaimReport(t)
	r := newVarianceRunOn(t, committedRepo(t, designClaimReporter, pbUnsplittableTitleRuling, map[string]any{"planBlockers": []map[string]any{report}}), nil, stpRed())
	activity := listManagerInput(t)
	activity["ActivityID"], activity["ComponentID"], activity["Layer"] = designClaimReporter, "list-ruling-engine", "Engine"
	sentBack := func() int {
		n := 0
		for _, rd := range rowOf(t, r, designClaimReporter).Reviews {
			if string(rd.TaskID) == "designReview" && rd.Outcome == projectstate.RoundSentBack {
				n++
			}
		}
		return n
	}
	r.runActivity(t, designClaimReporter, activity, pastDesignReviewOf(designClaimReporter), func() bool {
		return sentBack() > 0 || rowOf(t, r, designClaimReporter).FailureReason != projectstate.FailureReasonUnknown ||
			r.env.Now().Sub(r.started) > 5*time.Minute
	})
	row := rowOf(t, r, designClaimReporter)
	if row.FailureReason != projectstate.FailureReasonUnknown {
		t.Fatalf("the activity ended %v (%s), want the design sent back", row.FailureReason, row.FailureDetail)
	}
	if sentBack() != 1 {
		stp := r.attemptsOf(t, designClaimReporter, "stp")
		t.Fatalf("%d send-back rounds on designReview, want 1 (stp attempts %+v)", sentBack(), stp)
	}
	var steer strings.Builder
	for _, rd := range row.Reviews {
		for _, v := range rd.Verdicts {
			steer.WriteString(v.Summary)
		}
	}
	for _, want := range []string{"DISC-E/separate", "[plan blocker " + designClaimReporter + ":stp:1]"} {
		if !strings.Contains(steer.String(), want) {
			t.Errorf("the send-back does not carry %q: %s", want, steer.String())
		}
	}
}

// mustUnmarshalAny is raw decoded as JSON.
func mustUnmarshalAny(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}
