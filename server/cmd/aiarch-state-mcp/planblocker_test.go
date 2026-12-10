package main

// planblocker_test.go — reportPlanBlocker is admitted only when it is true (SPEC §9): every named
// finding is a finding of a fresh whole-document run and none of that run, nor of the offered plan, is
// the plan's own; and each admitted finding is routed by its owner (RouteByOwner), never by a guess
// from its rule id. The rig is the todomvc conformance project with the bus's reads declared blocking,
// so the bus contract carries an OBS-E its detailed design owns. The reporting stp is listManager's,
// which calls the bus (so the finding is in its plan's scope); listRulingEngine's never touches it.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// busObsERef is the reference the bus's OBS-E carries: its code, then its location section.
const busObsERef = "OBS-E/no-reader@contract messageBus op Publish"

// reporterKey is the contract of the stp that reports the bus's OBS-E: listManager calls the bus.
const reporterKey = "listManager"

// blockedRig is the plan rig as the listManager stp's job, with the bus's reads declared blocking,
// under attempt revision.
func blockedRig(t *testing.T, revision string) planRig {
	t.Helper()
	return blockedRigAs(t, revision, reporterKey)
}

// blockedRigAs is blockedRig as the stp of the component owning contract key.
func blockedRigAs(t *testing.T, revision, key string) planRig {
	t.Helper()
	r := newPlanRig(t)
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	bus := proj.ServiceContracts["messageBus"]
	for i, op := range bus.Interface.Operations {
		if op.ReadOnly {
			bus.Interface.Operations[i].Blocking = ptr(true)
		}
	}
	proj.ServiceContracts["messageBus"] = bus
	raw, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.writeProjectBytes(raw); err != nil {
		t.Fatal(err)
	}
	c := conformanceComponentOf(t, r.birth, key)
	r.s.ComponentID, r.s.ActivityID = c.ID, "C-"+c.ID
	r.s.TaskID = "stp"
	t.Setenv(envRevision, revision)
	return r
}

// keyOf is the contract key of the rig's ambient component.
func (r planRig) keyOf(t *testing.T) string {
	t.Helper()
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	key, ok := projectstate.ContractKeyOf(&proj, r.s.ComponentID)
	if !ok {
		t.Fatalf("component %s has no contract key", r.s.ComponentID)
	}
	return key
}

// ownPlan is a deep copy of the fixture's plan for the rig's ambient component.
func (r planRig) ownPlan(t *testing.T) map[string]any {
	t.Helper()
	return deepCopy(t, r.fx.PhaseArtifacts.TestPlan[r.keyOf(t)])
}

// report is the ambient component's plan reported as blocked by refs.
func (r planRig) report(t *testing.T, plan map[string]any, refs ...string) (string, error) {
	t.Helper()
	b, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return r.s.reportPlanBlocker(reportPlanBlockerInput{
		Contract: r.keyOf(t), Plan: b, FindingRefs: refs, Rationale: "the bus's only reads block, so no step can observe a publish",
	})
}

// blockers is the plan blockers the rig's document holds.
func (r planRig) blockers(t *testing.T) []projectstate.PlanBlockerReport {
	t.Helper()
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	if proj.TestingState == nil {
		return nil
	}
	return proj.TestingState.PlanBlockers
}

// The rig's document carries the bus's OBS-E under busObsERef, owned by the bus's detailed design:
// without it every case below proves nothing.
func assertBusObsE(t *testing.T, r planRig) {
	t.Helper()
	proj, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	res, err := validate.Run(raw, validateOptions())
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, f := range projectstate.BlockerCandidates(&proj, r.s.ComponentID, res.Plan) {
		if d, ok := f.Owner.(testplan.DetailedDesign); ok && f.Ref == busObsERef && d.Component == "messageBus" {
			return
		}
		refs = append(refs, f.Ref)
	}
	t.Fatalf("the rig carries no %s owned by the bus's detailed design; its refs are %v", busObsERef, refs)
}

// A plan that owns a finding is not blocked, whatever design findings sit beside it: the admission
// refuses while any Error finding of the run is ThisPlan's, even when the report names only a design's.
func TestReportPlanBlocker_RefusedWhilePlanOwnedFindingExists(t *testing.T) {
	own := []string{reporterKey}
	run := []projectstate.BlockerCandidate{
		{Ref: busObsERef, Owner: testplan.DetailedDesign{Component: "messageBus"}, IsError: true, InScope: true},
		{Ref: "OBS/no-reader@hole add-a-todo/1/effect", Owner: testplan.ThisPlan{}, IsError: true, InScope: true},
	}
	_, err := projectstate.AdmitBlockerRefs(run, []string{busObsERef}, own, reporterKey)
	if err == nil || !strings.Contains(err.Error(), "the plan owns 1 finding") || !strings.Contains(err.Error(), "OBS/no-reader@hole add-a-todo/1/effect") {
		t.Fatalf("a run with a plan-owned finding must refuse naming it, got %v", err)
	}
	// Control: the same run without the plan's finding admits the design's, once.
	got, err := projectstate.AdmitBlockerRefs(run[:1], []string{busObsERef, " " + busObsERef}, own, reporterKey)
	if err != nil || len(got) != 1 || got[0].Ref != busObsERef {
		t.Fatalf("the design finding alone must be admitted once, got %v, %v", got, err)
	}
	// A warning (STALE/extra) is the plan's but blocks nothing, so it does not refuse the report; naming
	// one does.
	warn := projectstate.BlockerCandidate{Ref: "STALE/extra@hole x", Owner: testplan.ThisPlan{}, InScope: true}
	if _, err := projectstate.AdmitBlockerRefs([]projectstate.BlockerCandidate{warn, run[0]}, []string{busObsERef}, own, reporterKey); err != nil {
		t.Errorf("a plan-owned warning refused the report: %v", err)
	}
	if _, err := projectstate.AdmitBlockerRefs([]projectstate.BlockerCandidate{warn, run[0]}, []string{warn.Ref}, own, reporterKey); err == nil || !strings.Contains(err.Error(), "warning") {
		t.Errorf("a report naming a warning must be refused, got %v", err)
	}
	assertAmbiguousAndOutOfScopeRefused(t, run[0], own)
}

// A reference naming findings of different owners is refused (no first match decides whose design is
// re-opened), and so is a finding outside the reported plan's scope.
func assertAmbiguousAndOutOfScopeRefused(t *testing.T, bus projectstate.BlockerCandidate, own []string) {
	t.Helper()
	twin := bus
	twin.Owner = testplan.Architecture{}
	if _, err := projectstate.AdmitBlockerRefs([]projectstate.BlockerCandidate{bus, twin}, []string{bus.Ref}, own, reporterKey); err == nil || !strings.Contains(err.Error(), "different owners") {
		t.Errorf("a reference naming two owners must be refused, got %v", err)
	}
	same := bus
	if got, err := projectstate.AdmitBlockerRefs([]projectstate.BlockerCandidate{bus, same}, []string{bus.Ref}, own, reporterKey); err != nil || len(got) != 1 {
		t.Errorf("a reference naming one owner twice must be admitted once, got %v, %v", got, err)
	}
	outside := bus
	outside.InScope = false
	if _, err := projectstate.AdmitBlockerRefs([]projectstate.BlockerCandidate{outside}, []string{bus.Ref}, own, reporterKey); err == nil || !strings.Contains(err.Error(), "outside this plan's scope") {
		t.Errorf("a finding outside the plan's scope must be refused, got %v", err)
	}
}

// A reference the fresh run does not hold is refused, naming the run's findings, and nothing is
// written.
func TestReportPlanBlocker_RefusedOnUnknownFindingRef(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:1")
	assertBusObsE(t, r)
	for _, ref := range []string{"OBS-E/no-reader@contract messageBus op Subscribe", "OBS-E/no-reader", busObsERef + " "} {
		_, err := r.report(t, r.ownPlan(t), ref)
		if strings.TrimSpace(ref) == busObsERef {
			if err != nil {
				t.Errorf("surrounding blanks are not part of a reference: %v", err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "no finding of the current run is") || !strings.Contains(err.Error(), busObsERef) {
			t.Errorf("%q must be refused naming the run's findings, got %v", ref, err)
		}
	}
	if _, err := r.report(t, r.ownPlan(t)); err == nil || !strings.Contains(err.Error(), "needs the findings") {
		t.Errorf("a report naming nothing must be refused, got %v", err)
	}
	r2 := blockedRig(t, "C-list-manager:stp:2")
	if _, err := r2.report(t, r2.ownPlan(t), "PRE-E/no-mint@contract ghost op X"); err == nil {
		t.Fatal("an unknown reference was admitted")
	}
	if got := r2.blockers(t); len(got) != 0 {
		t.Errorf("a refused report wrote %d blocker(s)", len(got))
	}
}

// The report naming the bus's OBS-E from the listManager stp (listManager calls the bus) is admitted:
// the plan has no finding of its own and no finding of the run is the plan's. The verb stamps the
// attempt and the route the owner earns (another component's detailed design: re-open its design
// review, park this task), and the report survives the codec's read-back. The same finding reported
// by listRulingEngine's stp, which never touches the bus, is outside its scope and refused.
func TestReportPlanBlocker_AdmittedWhenAllUpstream(t *testing.T) {
	const revision = "C-list-manager:stp:3"
	r := blockedRig(t, revision)
	assertBusObsE(t, r)
	out, err := r.report(t, r.ownPlan(t), busObsERef)
	if err != nil {
		t.Fatalf("the report was refused: %v", err)
	}
	if !strings.Contains(out, "admitted") || !r.s.wroteState {
		t.Errorf("the admitted report says %q and wroteState=%v", out, r.s.wroteState)
	}
	assertBusBlocker(t, r, revision)
	// A repeat under the same attempt replaces the report.
	if _, err := r.report(t, r.ownPlan(t), busObsERef); err != nil {
		t.Fatal(err)
	}
	if n := len(r.blockers(t)); n != 1 {
		t.Errorf("a repeat under one attempt left %d reports", n)
	}
	other := blockedRigAs(t, "C-list-ruling-engine:stp:1", planKey)
	if _, err := other.report(t, other.ownPlan(t), busObsERef); err == nil || !strings.Contains(err.Error(), "outside this plan's scope") {
		t.Errorf("listRulingEngine's stp reopened the bus it never calls: %v", err)
	}
}

// The report takes its plan by fillPath as checkTestPlan does (the stp never resends a fill inline), and
// files the file's plan; a plan given both inline and by path is refused.
func TestReportPlanBlocker_TakesThePlanByFillPath(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:6")
	rel := r.writeFill(t, ".aiarch/fill/"+reporterKey+".json", mustMarshal(t, r.ownPlan(t)))
	in := reportPlanBlockerInput{Contract: reporterKey, FillPath: rel, FindingRefs: []string{busObsERef}, Rationale: "the bus's only reads block"}
	if _, err := r.s.reportPlanBlocker(in); err != nil {
		t.Fatalf("the report by fillPath was refused: %v", err)
	}
	if b := r.blockers(t); len(b) != 1 || b[0].Plan == nil || !jsonEqual(*b[0].Plan, mustMarshal(t, r.ownPlan(t))) {
		t.Fatalf("the report does not carry the file's plan: %+v", b)
	}
	in.Plan = mustMarshal(t, r.ownPlan(t))
	if _, err := r.s.reportPlanBlocker(in); err == nil {
		t.Error("a plan given both inline and by fillPath was taken")
	}
}

// Once the plan of a contract is recorded, the plans its earlier blocker reports offered are spent: the
// record clears them, so a report's plan lives only while its plan is blocked.
func TestRecordPhaseArtifact_ClearsTheOfferedPlansItSupersedes(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:5")
	if _, err := r.report(t, r.ownPlan(t), busObsERef); err != nil {
		t.Fatalf("the report was refused: %v", err)
	}
	if b := r.blockers(t); len(b) != 1 || b[0].Plan == nil {
		t.Fatalf("the report does not carry its plan: %+v", b)
	}
	if err := r.s.recordPhaseArtifact(reporterKey, map[string]any{"testPlan": r.ownPlan(t)}); err != nil {
		t.Fatalf("record the plan: %v", err)
	}
	for _, b := range r.blockers(t) {
		if b.Plan != nil {
			t.Errorf("report %s still carries its offered plan after the plan was recorded", b.ID)
		}
	}
}

// assertBusBlocker checks the one report on the document: the verb's stamps, the bus's OBS-E and the
// route its owner earns (another component's detailed design), with the finding's change request.
func assertBusBlocker(t *testing.T, r planRig, revision string) {
	t.Helper()
	got := r.blockers(t)
	if len(got) != 1 {
		t.Fatalf("the document holds %d blockers, want 1", len(got))
	}
	b := got[0]
	if b.ID != revision+":"+reporterKey || b.Revision != revision || b.Task != "stp" || b.Activity != r.s.ActivityID || b.Contract != reporterKey {
		t.Errorf("the report's stamps = %+v", b)
	}
	if len(b.Findings) != 1 || b.Findings[0].Ref != busObsERef {
		t.Fatalf("the report's findings = %+v, want the bus's OBS-E", b.Findings)
	}
	// The offered plan is filed with the report, for the Manager's re-admission over it (final-review A4).
	if b.Plan == nil || !jsonEqual(*b.Plan, mustMarshal(t, r.ownPlan(t))) {
		t.Errorf("the report does not carry the plan it offered")
	}
	want := &projectstate.ReopenPeerDesign{Component: "messageBus", Park: "designReview"}
	if !reflect.DeepEqual(b.Findings[0].Route, projectstate.OwnerRoute(want)) {
		t.Errorf("the route = %#v, want %#v", b.Findings[0].Route, want)
	}
	for _, w := range []string{"AddReadOp", "detailed design of messageBus"} {
		if !strings.Contains(b.Findings[0].Message, w) {
			t.Errorf("the finding's change request does not carry %q: %s", w, b.Findings[0].Message)
		}
	}
}

// A finding the plan gate locates in the offered fill is the plan's own, so a fill with one is refused
// (naming it), however true the design findings it names are.
func TestReportPlanBlocker_RefusedWhilePlanFindingExists(t *testing.T) {
	r := blockedRig(t, "C-list-manager:stp:4")
	assertBusObsE(t, r)
	bad := r.ownPlan(t)
	blankReturns(t, bad, returnsHoles(t, bad)[0])
	_, err := r.report(t, bad, busObsERef)
	if err == nil || !strings.Contains(err.Error(), "finding(s) of its own") || !strings.Contains(err.Error(), "VALUE/empty-returns") {
		t.Fatalf("a fill with a VALUE finding must be refused naming it, got %v", err)
	}
	if got := r.blockers(t); len(got) != 0 {
		t.Errorf("a refused report wrote %d blocker(s)", len(got))
	}
	// Outside a test-plan task the verb is refused whatever it names.
	r.s.TaskID = "construction"
	if _, err := r.report(t, r.ownPlan(t), busObsERef); err == nil || !strings.Contains(err.Error(), "drafts no test plan") {
		t.Errorf("a construction task's report must be refused, got %v", err)
	}
	// The test-plan steps are granted the verb; integration and the test engineer's harness and perf steps are not.
	for cmd, want := range map[string]bool{"service-test-plan": true, "frontend-test-plan": true, "acceptance-test-plan": false, "service-integration": false, "testing-harness-construction": false, "testing-perf-detailed-design": false} {
		if got := grantedTools(&Session{Command: cmd}).allows(reportPlanBlockerTool); got != want {
			t.Errorf("%s granted reportPlanBlocker = %v, want %v", cmd, got, want)
		}
	}
}

// The reporting component's own detailed design goes back through the stp's own send-back route: the
// route names the component, and the lifecycle the stp walks sends it back to the gate that judges
// the detailed design.
func TestRouteByOwner_SelfDetailedDesign(t *testing.T) {
	got := projectstate.RouteByOwner(planKey, testplan.DetailedDesign{Component: planKey})
	if !reflect.DeepEqual(got, projectstate.OwnerRoute(&projectstate.SendBackToDesign{Component: planKey})) {
		t.Fatalf("RouteByOwner(self) = %#v, want SendBackToDesign{%s}", got, planKey)
	}
	for _, typ := range []string{"service", "frontend"} {
		lc, ok := methodassets.LifecycleFor(typ)
		if !ok {
			t.Fatalf("no %s lifecycle", typ)
		}
		for _, task := range lc.Tasks {
			if projectstate.IsTestPlanTask(task) && task.SendsBackTo != projectstate.ReviewGateOf(lc, "DetailedDesign") {
				t.Errorf("%s.%s sends back to %q, want the detailed design's gate %q", typ, task.ID, task.SendsBackTo, projectstate.ReviewGateOf(lc, "DetailedDesign"))
			}
		}
	}
}

// Another component's detailed design re-opens that component's design review, and the reporting task
// is parked behind that gate (the walk holds it, it does not fail).
func TestRouteByOwner_PeerDetailedDesign(t *testing.T) {
	got := projectstate.RouteByOwner(planKey, testplan.DetailedDesign{Component: "messageBus"})
	want := projectstate.OwnerRoute(&projectstate.ReopenPeerDesign{Component: "messageBus", Park: "designReview"})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RouteByOwner(peer) = %#v, want %#v", got, want)
	}
	// A facet of the reporting component is its own design, not a peer's.
	facet := projectstate.BlockerCandidate{Ref: "r", Owner: testplan.DetailedDesign{Component: "facetB"}, IsError: true, InScope: true}
	got2, err := projectstate.AdmitBlockerRefs([]projectstate.BlockerCandidate{facet}, []string{"r"}, []string{"facetA", "facetB"}, "facetA")
	if err != nil || len(got2) != 1 || !reflect.DeepEqual(got2[0].Route, projectstate.OwnerRoute(&projectstate.SendBackToDesign{Component: "facetB"})) {
		t.Errorf("a facet's own design routes %v, %v; want SendBackToDesign{facetB}", got2, err)
	}
}

// The architecture and the use cases re-open the gate that judges them on the design rail. The gate
// ids are the lifecycles' own: the System's is architectureReview (SPEC §9's "systemReview" names the
// same gate), the core use cases' coreUseCasesReview.
func TestRouteByOwner_ArchitectureAndUseCases(t *testing.T) {
	for _, tc := range []struct {
		owner testplan.Owner
		gate  string
	}{
		{testplan.Architecture{}, "architectureReview"},
		{testplan.UseCases{}, "coreUseCasesReview"},
	} {
		got := projectstate.RouteByOwner(planKey, tc.owner)
		if !reflect.DeepEqual(got, projectstate.OwnerRoute(&projectstate.UpstreamDefectRoute{Gate: tc.gate})) {
			t.Errorf("RouteByOwner(%T) = %#v, want UpstreamDefect{%s}", tc.owner, got, tc.gate)
		}
	}
	if got := projectstate.RouteByOwner(planKey, testplan.ThisPlan{}); got != nil {
		t.Errorf("a plan-owned finding has no route, got %#v", got)
	}
}

// A platform gap stops the task: its route names the capability, the cause it ends with is the
// gate's (so it consumes no attempt), and the report files a platform defect once per capability.
func TestRouteByOwner_PlatformConsumesNoAttempt(t *testing.T) {
	got := projectstate.RouteByOwner(planKey, testplan.Platform{Capability: "witness-value"})
	if !reflect.DeepEqual(got, projectstate.OwnerRoute(&projectstate.PlatformStop{Capability: "witness-value"})) {
		t.Fatalf("RouteByOwner(platform) = %#v, want PlatformStop{witness-value}", got)
	}
	if k := (&agenticjob.PlatformGapCause{}).Kind(); k != agenticjob.FailurePlatformGap {
		t.Errorf("the platform gap's cause kind = %q", k)
	}
	report := projectstate.PlanBlockerReport{
		Activity: "C-x", Task: "stp", Revision: "C-x:stp:2", Contract: "x",
		Findings: []projectstate.PlanBlockerFinding{
			{Ref: "VALUE/platform@hole a", Message: "m", Route: got},
			{Ref: "VALUE/platform@hole b", Message: "m", Route: got},
			{Ref: busObsERef, Message: "m", Route: &projectstate.ReopenPeerDesign{Component: "messageBus", Park: "designReview"}},
		},
	}
	var p projectstate.Project
	filePlatformDefects(&p, report)
	filePlatformDefects(&p, report)
	if p.TestingState == nil || len(p.TestingState.Defects) != 1 {
		t.Fatalf("defects = %+v, want one platform defect for the one capability", p.TestingState)
	}
	if d := p.TestingState.Defects[0]; !strings.Contains(d.Title, "witness-value") || d.Severity != "high" {
		t.Errorf("the platform defect = %+v", d)
	}
	// The route survives the wire as its sum's envelope.
	raw, err := json.Marshal(report.Findings[0])
	if err != nil {
		t.Fatal(err)
	}
	var back projectstate.PlanBlockerFinding
	if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back, report.Findings[0]) {
		t.Errorf("round trip %s = %#v, %v", raw, back, err)
	}
	if err := json.Unmarshal([]byte(`{"ref":"r","message":"m","route":{"kind":"ghost","model":{}}}`), &back); err == nil {
		t.Error("an unknown route kind decoded")
	}
}

// The test-plan families are attributed by exact id, before the prefix table: a plan family is the
// testing state's, a design twin is no slot's by id (its owner names it), and AttributeOwned resolves
// a design twin from its typed owner. No prefix bleeds between a family and its twin.
func TestAttributeRule_ExactFamilyIds(t *testing.T) {
	for _, id := range []string{"OBS", "PRE", "RUNAS", "DISC", "VALUE", "STALE"} {
		if kind, class := projectstate.AttributeRule(id); class != projectstate.AttribTesting || kind != 0 {
			t.Errorf("AttributeRule(%s) = %v/%v, want the testing state", id, kind, class)
		}
	}
	for _, id := range []string{"OBS-E", "PRE-E", "RUNAS-E", "DISC-E"} {
		if _, class := projectstate.AttributeRule(id); class != projectstate.AttribNone {
			t.Errorf("AttributeRule(%s) = %v, want no attribution by id", id, class)
		}
	}
	for _, tc := range []struct {
		owner testplan.Owner
		kind  projectstate.ArtifactKind
		class projectstate.RuleAttribution
	}{
		{testplan.Architecture{}, projectstate.KindSystem, projectstate.AttribSlot},
		{testplan.UseCases{}, projectstate.KindCoreUseCases, projectstate.AttribSlot},
		{testplan.DetailedDesign{Component: "messageBus"}, 0, projectstate.AttribContract},
		{testplan.ThisPlan{}, 0, projectstate.AttribTesting},
		{testplan.Platform{Capability: "principal"}, 0, projectstate.AttribNone},
	} {
		if kind, class := projectstate.AttributeOwned("OBS-E", tc.owner); kind != tc.kind || class != tc.class {
			t.Errorf("AttributeOwned(OBS-E, %T) = %v/%v, want %v/%v", tc.owner, kind, class, tc.kind, tc.class)
		}
	}
	// The prefix table still answers the rest, and no new prefix shadows a family's twin.
	if kind, class := projectstate.AttributeRule("STP-ANY"); class != projectstate.AttribTesting || kind != 0 {
		t.Errorf("AttributeRule(STP-ANY) = %v/%v: the prefix table no longer answers", kind, class)
	}
	if _, class := projectstate.AttributeRule("OBS-EXTRA"); class != projectstate.AttribNone {
		t.Errorf("AttributeRule(OBS-EXTRA) = %v: the exact table bled into a prefix", class)
	}
	assertNoPrefixClaimsAFamily(t)
}

// assertNoPrefixClaimsAFamily checks no slot's rule prefix claims a test-plan family or its twin.
func assertNoPrefixClaimsAFamily(t *testing.T) {
	t.Helper()
	for _, k := range projectstate.AllArtifactKinds() {
		for _, prefix := range projectstate.RulePrefixesFor(k) {
			for _, id := range []string{"OBS", "OBS-E", "PRE-E", "RUNAS-E", "DISC-E"} {
				if strings.HasPrefix(id, prefix) {
					t.Errorf("prefix %s of %s claims %s", prefix, k.WireName(), id)
				}
			}
		}
	}
}

// The stp's lifecycle carries a send-back route (stp.sendsBackTo designReview), yet reportPlanDefect
// from the stp is refused: that route re-opens the detailed design, and only an admitted plan blocker
// may take it (preflight F-16). Integration's route re-opens the plan, so its report is admitted.
func TestReportPlanDefect_RefusedFromStp(t *testing.T) {
	r := blockedRigAs(t, "C-list-ruling-engine:stp:5", planKey)
	if err := r.record(r.plan(t)); err != nil {
		t.Fatal(err)
	}
	lc, ok := methodassets.LifecycleFor("service")
	if !ok {
		t.Fatal("no service lifecycle")
	}
	for _, task := range lc.Tasks {
		if task.ID == "stp" && task.SendsBackTo == "" {
			t.Fatal("the stp declares no send-back route: the case proves nothing")
		}
	}
	in := reportPlanDefectInput{Contract: planKey, Holes: returnsHoles(t, r.plan(t))[:1], Rationale: "the expected result contradicts the contract"}
	if err := r.s.reportPlanDefect(in); err == nil || !strings.Contains(err.Error(), `no test plan for task "stp" to send back to`) {
		t.Fatalf("reportPlanDefect from the stp must be refused, got %v", err)
	}
	r.s.TaskID = "integration"
	t.Setenv(envRevision, "C-list-ruling-engine:integration:1")
	if err := r.s.reportPlanDefect(in); err != nil {
		t.Fatalf("integration's report must still be admitted: %v", err)
	}
	for _, tc := range []struct {
		task string
		want bool
	}{{"integration", true}, {"stp", false}, {"construction", false}} {
		for _, task := range lc.Tasks {
			if task.ID == tc.task && projectstate.ReopensTestPlan(lc, task) != tc.want {
				t.Errorf("ReopensTestPlan(%s) = %v, want %v", tc.task, !tc.want, tc.want)
			}
		}
	}
}

// Integration's allegation names HoleIDs of the committed fill: an unknown hole is refused and nothing
// is written; a known one is recorded with the scenario it belongs to (what the attempt's run must
// fail) and a baseline digest per answer, keyed by contract and hole.
func TestReportPlanDefect_NamesHoleIDs(t *testing.T) {
	r := blockedRigAs(t, "C-list-ruling-engine:stp:6", planKey)
	if err := r.record(r.plan(t)); err != nil {
		t.Fatal(err)
	}
	r.s.TaskID = "integration"
	const revision = "C-list-ruling-engine:integration:2"
	t.Setenv(envRevision, revision)
	hole := returnsHoles(t, r.plan(t))[0]
	assertUnknownHolesRefused(t, r, hole)
	if err := r.s.reportPlanDefect(reportPlanDefectInput{Contract: planKey, Holes: []string{hole}, Rationale: "clause 2 refuses a blank title"}); err != nil {
		t.Fatal(err)
	}
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	got := proj.TestingState.PlanDefects
	scn, _, _ := strings.Cut(hole, "/")
	if len(got) != 1 || !reflect.DeepEqual(got[0].Holes, []string{hole}) || !reflect.DeepEqual(got[0].Scenarios, []string{scn}) ||
		got[0].Revision != revision || got[0].Reason != "clause 2 refuses a blank title" {
		t.Fatalf("the report = %+v", got)
	}
	if got[0].Baseline[planKey+":"+hole] == "" || len(got[0].Baseline) < len(holesOf(t, r.plan(t))) {
		t.Errorf("the baseline digests %d answers and none for %s: %v", len(got[0].Baseline), hole, got[0].Baseline[planKey+":"+hole])
	}
}

// assertUnknownHolesRefused: a hole the committed fill does not answer (an unknown scenario's, a
// misspelt one, a principal of an actor the plan has none for) and an empty list are refused, and a
// refused report writes nothing.
func assertUnknownHolesRefused(t *testing.T, r planRig, hole string) {
	t.Helper()
	for _, bad := range [][]string{{"no-such-scenario/s1/expect"}, {hole, hole + "x"}, {"principal/team-member"}} {
		err := r.s.reportPlanDefect(reportPlanDefectInput{Contract: planKey, Holes: bad, Rationale: "the answer contradicts the contract"})
		if err == nil || !strings.Contains(err.Error(), "no hole") {
			t.Errorf("holes %v must be refused as unknown, got %v", bad, err)
		}
	}
	if err := r.s.reportPlanDefect(reportPlanDefectInput{Contract: planKey, Rationale: "r"}); err == nil {
		t.Error("a report naming no hole must be refused")
	}
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	if proj.TestingState != nil && len(proj.TestingState.PlanDefects) != 0 {
		t.Fatalf("a refused report wrote %d defect(s)", len(proj.TestingState.PlanDefects))
	}
}

// Under rule:tp:<c> the plan families are kept by exact id: OBS is in scope, its design twins
// (OBS-E, PRE-E, RUNAS-E, DISC-E) are not, which a prefix match would admit.
func TestRuleInScope_ExactIdsDoNotAdmitDesignTwins(t *testing.T) {
	contract := planKey
	c := review.SpecCheck{ID: "rule:tp:" + contract, Kind: "rule", Source: review.SpecCheckSource{
		RuleIDs: []string{"OBS", "PRE", "RUNAS", "DISC", "VALUE", "STALE"}, Contract: &contract,
	}}
	scope := scopeOf(c)
	if _, ok := scope.(planScope); !ok {
		t.Fatalf("rule:tp:%s judges scope %T, want its plan", contract, scope)
	}
	for id, want := range map[string]bool{
		"OBS": true, "PRE": true, "RUNAS": true, "DISC": true, "VALUE": true, "STALE": true,
		"OBS-E": false, "PRE-E": false, "RUNAS-E": false, "DISC-E": false, "VALUE-X": false, "CONTRACT-OP": false,
	} {
		if got := ruleInScope(id, 0, false, c.Source.RuleIDs, c.Source.RulePrefixes); got != want {
			t.Errorf("ruleInScope(%s) = %v, want %v", id, got, want)
		}
		f := methodcheck.Finding{RuleID: methodcheck.RuleID(id), Severity: methodcheck.SeverityError}
		if got := findingInScope(f, scope, 0, false, c.Source); got != want {
			t.Errorf("findingInScope(%s) = %v, want %v", id, got, want)
		}
	}
	// A prefix still admits by prefix, and an id list and a prefix list together admit either.
	if !ruleInScope("CONTRACT-OP", 0, false, []string{"OBS"}, []string{"CONTRACT-"}) || ruleInScope("OBS-E", 0, false, []string{"OBS"}, []string{"CONTRACT-"}) {
		t.Error("ids and prefixes together must admit exactly an id or a prefix match")
	}
}

// A waiver is the project's exception to its own design: it never waives a finding the platform owns.
// A VALUE waiver downgrades the plan's own VALUE Error, but not VALUE/emit (a generator gap). The same
// through the gates end to end: TestPlatformFindingIsNeverWaivedEndToEnd.
func TestApplyRuleWaivers_NeverWaivesAPlatformFinding(t *testing.T) {
	emit := testplan.EmitFinding("add-a-todo-P1/s1/expect", "the generator cannot emit it")
	r := newPlanRig(t)
	r.as(t)
	bad := r.plan(t)
	blankReturns(t, bad, returnsHoles(t, bad)[0])
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(bad)
	own := testplan.Check(p, planKey, b, testplan.CheckOptions{})
	if len(own) == 0 {
		t.Fatal("the blanked returns raised no finding: the case proves nothing")
	}
	typed := []*testplan.Finding{&emit, &own[0]}
	findings := []methodcheck.Finding{emit.ToMethodcheck(), own[0].ToMethodcheck()}
	waivers := []projectstate.RuleWaiver{{Rule: "VALUE", Expires: "2099-12-31", Reason: "test"}}
	out := projectstate.ApplyRuleWaivers(waivers, waiverToday(), findings, typed)
	if out[0].Severity != methodcheck.SeverityError || strings.Contains(out[0].Message, "downgraded") {
		t.Errorf("VALUE/emit was waived: %+v", out[0])
	}
	if out[1].Severity != methodcheck.SeverityWarning || !strings.Contains(out[1].Message, "waived until") {
		t.Errorf("the plan's own VALUE Error was not waived: %+v", out[1])
	}
	// Without the typed index nothing is known to be the platform's, as for a methodcheck finding.
	if plain := projectstate.ApplyRuleWaivers(waivers, waiverToday(), findings[:1], nil); plain[0].Severity != methodcheck.SeverityWarning {
		t.Errorf("an untyped VALUE Error was not waived: %+v", plain[0])
	}
}
