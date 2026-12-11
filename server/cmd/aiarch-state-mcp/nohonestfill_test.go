package main

// nohonestfill_test.go — RUN-050 F3: a DISC/separate or DISC/kill the stp believes no honest fill can
// meet is claimed through reportPlanBlocker, and the platform judges the claim
// (testplan.ClaimNoHonestFill): refused with a counter-example (the platform witness meets it) or with
// the design findings to report instead, filing nothing; admitted as a Platform-owned stop, filed as a
// platform defect on the first report. A refused counter-example can be disputed: the dispute is admitted
// only as a platform stop carrying both texts, never as a pass. The rig is the todomvc conformance project
// as listRulingEngine's stp, whose add-a-todo P1/P2 pair the design owes a Separate.

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// claimRig is the plan rig as listRulingEngine's stp under attempt revision.
func claimRig(t *testing.T, revision string) planRig {
	t.Helper()
	r := newPlanRig(t)
	r.as(t)
	r.s.TaskID = "stp"
	t.Setenv(envRevision, revision)
	return r
}

// separated is the platform witness of planKey over the rig's document with the first Separate pair's
// later side answered as its earlier side: the plan's DISC/separate at that hole, which an honest fill
// (the witness) meets. It returns the plan, the claim's reference, and the pair.
func separated(t *testing.T, r planRig) (map[string]any, string, testplan.Separate) {
	t.Helper()
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	obs, err := testplan.Obligations(p, planKey)
	if err != nil {
		t.Fatal(err)
	}
	var sp testplan.Separate
	for _, o := range obs {
		if s, ok := o.(testplan.Separate); ok {
			sp = s
			break
		}
	}
	if sp.A == "" {
		t.Fatalf("%s owes no Separate: the claim cases prove nothing", planKey)
	}
	w, err := testplan.Witness(p, planKey)
	if err != nil {
		t.Fatal(err)
	}
	w.Holes[testplan.ExpectHole(sp.B, sp.From)] = w.Holes[testplan.ExpectHole(sp.A, sp.From)]
	b, err := w.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range testplan.Check(p, planKey, b, testplan.CheckOptions{}) {
		if h, ok := f.At().(testplan.HoleLocus); ok && f.Code == testplan.CodeDiscSeparateFill {
			var plan map[string]any
			if err := json.Unmarshal(b, &plan); err != nil {
				t.Fatal(err)
			}
			return plan, testplan.CodeDiscSeparateFill + "@hole " + string(h.Hole), sp
		}
	}
	t.Fatal("the altered witness raises no DISC/separate: the claim cases prove nothing")
	return nil, "", sp
}

// claim reports plan as blocked by refs, disputing with dispute ("" for none).
func (r planRig) claim(t *testing.T, plan map[string]any, dispute string, refs ...string) (string, error) {
	t.Helper()
	return r.s.reportPlanBlocker(reportPlanBlockerInput{
		Contract: planKey, Plan: mustMarshal(t, plan), FindingRefs: refs, Dispute: dispute,
		Rationale: "the pair takes one answer: no honest assertion parts it",
	})
}

// defects is the defects the rig's document holds.
func (r planRig) defects(t *testing.T) []projectstate.DefectRecord {
	t.Helper()
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	if proj.TestingState == nil {
		return nil
	}
	return proj.TestingState.Defects
}

// A claim the platform witness meets is refused with the witness's fills of the pair as the
// counter-example and the way on (adopt it, or dispute it), and nothing is filed: the agent goes on in
// the same episode.
func TestReportPlanBlocker_ClaimRefusedWithACounterExample(t *testing.T) {
	r := claimRig(t, "C-list-ruling-engine:stp:1")
	plan, ref, sp := separated(t, r)
	_, err := r.claim(t, plan, "", ref)
	if err == nil {
		t.Fatal("a claim the witness meets was admitted")
	}
	for _, w := range []string{"counter-example", string(testplan.ExpectHole(sp.A, sp.From)), string(testplan.ExpectHole(sp.B, sp.From)), "dispute"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the refusal does not carry %q:\n%s", w, err)
		}
	}
	var refusal *projectstate.HonestFillRefusal
	if !errors.As(err, &refusal) || len(refusal.Verdict.CounterExample) == 0 {
		t.Errorf("the refusal is %T, want a HonestFillRefusal with the counter-example", err)
	}
	if b, d := r.blockers(t), r.defects(t); len(b) != 0 || len(d) != 0 {
		t.Errorf("a refused claim filed %d blocker(s) and %d defect(s)", len(b), len(d))
	}
}

// An admitted claim is the Platform's DISC/no-honest-fill: routed as a platform stop and filed as a
// platform defect on the first report. The plan's claimed finding no longer refuses the report.
func TestReportPlanBlocker_ClaimAdmittedStopsOnThePlatform(t *testing.T) {
	const revision = "C-list-ruling-engine:stp:3"
	r := claimRig(t, revision)
	plan, ref, _ := separated(t, r)
	hole := testplan.HoleID(strings.TrimPrefix(ref, testplan.CodeDiscSeparateFill+"@hole "))
	r.s.honestFill = func(methodcheck.Project, string, json.RawMessage, string, testplan.HoleID) (testplan.HonestFillVerdict, error) {
		return testplan.HonestFillVerdict{Admitted: true, Reason: "admitted: stand-in", Finding: testplan.EmitFinding(hole, "stand-in: no witness meets it")}, nil
	}
	if _, err := r.claim(t, plan, "", ref); err != nil {
		t.Fatalf("the admitted claim was refused: %v", err)
	}
	b := r.blockers(t)
	if len(b) != 1 || len(b[0].Findings) != 1 || b[0].Findings[0].Ref != ref {
		t.Fatalf("blockers %+v, want one report naming %s", b, ref)
	}
	if _, stop := b[0].Findings[0].Route.(*projectstate.PlatformStop); !stop {
		t.Errorf("the route = %#v, want a platform stop", b[0].Findings[0].Route)
	}
	if d := r.defects(t); len(d) != 1 || !strings.Contains(d[0].Note, "stand-in") {
		t.Errorf("defects %+v, want the one platform defect", d)
	}
}

// Every other finding of the plan's own still refuses the report: the relaxation covers exactly the
// claimed finding.
func TestReportPlanBlocker_ClaimDoesNotCoverOtherPlanFindings(t *testing.T) {
	r := claimRig(t, "C-list-ruling-engine:stp:4")
	plan, ref, sp := separated(t, r)
	for _, h := range returnsHoles(t, plan) {
		if !strings.HasPrefix(h, sp.A+"/") && !strings.HasPrefix(h, sp.B+"/") {
			blankReturns(t, plan, h)
			break
		}
	}
	_, err := r.claim(t, plan, "", ref)
	if err == nil || !strings.Contains(err.Error(), "finding(s) of its own") {
		t.Fatalf("a plan with another finding of its own must be refused, got %v", err)
	}
	if b := r.blockers(t); len(b) != 0 {
		t.Errorf("a refused report wrote %d blocker(s)", len(b))
	}
}

// A refused counter-example can be disputed (the ruling: a refusal is never a dead end), and a dispute goes
// up the same ladder a repeated plan defect does (RUN-056: the dispute was a contract-versus-use-case
// contradiction, the design's to fix, and a platform stop kept its owner from hearing of it). The first
// dispute is routed to the component's own design, carrying the counter-example and the rebuttal, and
// files no platform defect; a dispute after the design was re-opened for it (an escalation round on its
// gate) stops on the platform and files the defect with both texts. The Manager's re-admission agrees.
func TestReportPlanBlocker_DisputedClaimGoesToTheDesignFirst(t *testing.T) {
	const revision = "C-list-ruling-engine:stp:5"
	const rebuttal = "the witness answers P2 refused on a path whose guard is [permitted]"
	r := claimRig(t, revision)
	plan, ref, sp := separated(t, r)
	if _, err := r.claim(t, plan, "", ref); err == nil {
		t.Fatal("the undisputed claim was admitted; the witness meets it")
	}
	if _, err := r.claim(t, plan, rebuttal, ref); err != nil {
		t.Fatalf("the disputed claim was refused: %v", err)
	}
	b := r.blockers(t)
	if len(b) != 1 || len(b[0].Findings) != 1 {
		t.Fatalf("blockers %+v, want one report with one finding", b)
	}
	if b[0].Dispute == nil || *b[0].Dispute != rebuttal {
		t.Errorf("the report's dispute = %v, want the rebuttal", b[0].Dispute)
	}
	f := b[0].Findings[0]
	if !reflect.DeepEqual(f.Route, projectstate.OwnerRoute(&projectstate.SendBackToDesign{Component: planKey})) || f.Ref != ref {
		t.Errorf("the finding = %+v, want %s routed to the component's own design", f, ref)
	}
	assertCarries(t, "the design send-back", f.Message, rebuttal, string(testplan.ExpectHole(sp.A, sp.From)), "counter-example")
	if d := r.defects(t); len(d) != 0 {
		t.Errorf("a first dispute filed %d platform defect(s); the design hears it first", len(d))
	}
	assertReadmissionAgrees(t, r, b[0], ref, rebuttal)

	// The design was re-opened for it, and the same dispute comes back: the platform's.
	escalatedOnDesign(t, r)
	if _, err := r.claim(t, plan, rebuttal, ref); err != nil {
		t.Fatalf("the repeated dispute was refused: %v", err)
	}
	b = r.blockers(t)
	if f = b[len(b)-1].Findings[0]; !isPlatformStop(f.Route) {
		t.Errorf("the repeated dispute routes %#v, want a platform stop", f.Route)
	}
	d := r.defects(t)
	if len(d) != 1 {
		t.Fatalf("defects %+v, want one platform defect", d)
	}
	assertCarries(t, "the defect", d[0].Note, rebuttal, string(testplan.ExpectHole(sp.A, sp.From)), "counter-example")
	assertReadmissionAgrees(t, r, b[len(b)-1], ref, rebuttal)
}

// assertCarries fails for each of wants text does not contain.
func assertCarries(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("%s does not carry %q: %s", what, w, text)
		}
	}
}

// isPlatformStop reports whether route is a platform stop.
func isPlatformStop(route projectstate.OwnerRoute) bool {
	_, ok := route.(*projectstate.PlatformStop)
	return ok
}

// escalatedOnDesign lands, on the rig's activity row, the escalation round the delivery Manager opens on
// the component's design gate when it climbs the ladder (a system send-back on designReview).
func escalatedOnDesign(t *testing.T, r planRig) {
	t.Helper()
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	if proj.ActivityExecution == nil {
		proj.ActivityExecution = map[string]projectstate.ActivityExecution{}
	}
	row := proj.ActivityExecution[r.s.ActivityID]
	row.ActivityID = r.s.ActivityID
	row.Reviews = append(row.Reviews, projectstate.ReviewRound{
		RoundID: r.s.ActivityID + ":designReview:9", TaskID: "designReview", Reviews: "detailedDesign", Round: 9,
		SubjectRef: projectstate.SubjectRef{Kind: projectstate.SubjectCommit, Ref: "abc"}, Outcome: projectstate.RoundSentBack, DecidedBy: "system",
		Verdicts: []projectstate.ReviewVerdict{{ReviewerRole: projectstate.PlanDefectEscalationRole, Actor: "system", Verdict: projectstate.VerdictSendBack, Summary: "escalated"}},
		OpenedAt: "2026-12-11T00:00:00Z", DecidedAt: "2026-12-11T00:00:01Z",
	})
	proj.ActivityExecution[r.s.ActivityID] = row
	raw, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.writeProjectBytes(raw); err != nil {
		t.Fatal(err)
	}
}

// assertReadmissionAgrees: the Manager's re-admission over the same document and offered plan, with the
// report's dispute, routes the claim as the verb did; without the dispute it refuses, as the verb did.
func assertReadmissionAgrees(t *testing.T, r planRig, b projectstate.PlanBlockerReport, ref, rebuttal string) {
	t.Helper()
	f := b.Findings[0]
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := projectstate.WithPlan(raw, planKey, *b.Plan)
	if err != nil {
		t.Fatal(err)
	}
	again, err := projectstate.AdmitPlanBlocker(doc, validateOptions(), waiverToday(), r.s.ComponentID, planKey, []string{ref}, projectstate.PlanBlockerClaim{Dispute: rebuttal, Activity: r.s.ActivityID})
	if err != nil {
		t.Fatalf("the re-admission refused the disputed report: %v", err)
	}
	if len(again) != 1 || !reflect.DeepEqual(again[0].Route, f.Route) {
		t.Errorf("the re-admission = %+v, want the verb's route %#v", again, f.Route)
	}
	if _, err := projectstate.AdmitPlanBlocker(doc, validateOptions(), waiverToday(), r.s.ComponentID, planKey, []string{ref}, projectstate.PlanBlockerClaim{Activity: r.s.ActivityID}); err == nil {
		t.Error("the re-admission admitted the undisputed claim the witness meets")
	}
}
