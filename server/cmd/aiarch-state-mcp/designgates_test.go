package main

// designgates_test.go — every record path runs the design ∃ gates (framework-go/validate): a contract
// whose writes nothing can observe is refused at its own record, naming the gate and its typed remedy;
// a test plan's write is held only to the findings located in that plan (SPEC §5.1, REVIEW §1); a
// contract's blocking flag is the contract's word, never its name's; the own project loads under the
// whole-document gate with every new family waived; and a refusal names the owner its typed finding
// carries, not one guessed from a twin rule's id.

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// blockingBus is RUN-013's bus contract with every read declared blocking (Subscribe, and the
// read-only ReadPublished OBS-E's migration added, testdata/fresh/README.md): Publish then has no
// non-blocking read on the bus's surface, which OBS-E refuses.
func blockingBus(t *testing.T) (*Session, map[string]any) {
	t.Helper()
	s, c := freshBus(t)
	c["component"] = "messageBus"
	var marked []string
	for _, op := range c["interface"].(map[string]any)["operations"].([]any) {
		if o := op.(map[string]any); o["name"] == "Subscribe" || o["readOnly"] == true {
			o["blocking"] = true
			marked = append(marked, o["name"].(string))
		}
	}
	if strings.Join(marked, ",") != "Subscribe,ReadPublished" {
		t.Fatalf("RUN-013's bus reads are %v, want Subscribe and ReadPublished", marked)
	}
	return s, c
}

// undrawRead removes from the session's System the drawn call from→to labelled label at node of
// useCase's view, so the write it observed is unobserved again.
func undrawRead(t *testing.T, s *Session, useCase, node, from, to, label string) {
	t.Helper()
	proj, _, err := s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	sys := proj.SystemDesign.Model.(*projectstate.System)
	removed := 0
	for vi, v := range sys.DynamicViews {
		if v.UseCaseID != useCase {
			continue
		}
		for si, st := range v.Steps {
			if st.ActivityNodeID != node {
				continue
			}
			calls := st.Calls[:0:0]
			for _, c := range st.Calls {
				if c.From == from && c.To == to && c.Label == label {
					removed++
					continue
				}
				calls = append(calls, c)
			}
			sys.DynamicViews[vi].Steps[si].Calls = calls
		}
	}
	if removed != 1 {
		t.Fatalf("view %s node %s draws %s→%s %q %d times, want once", useCase, node, from, to, label, removed)
	}
	raw, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeProjectBytes(raw); err != nil {
		t.Fatal(err)
	}
}

// The bus contract whose only read is blocking is refused at its own record by OBS-E, and the refusal
// carries the typed remedy (add a non-blocking read), not only the rule id.
func TestWriteGate_ObsERefusesContract(t *testing.T) {
	s, c := blockingBus(t)
	err := s.recordServiceContract(c)
	if err == nil {
		t.Fatal("a bus whose only read is blocking was recorded: OBS-E did not run at the contract's record")
	}
	for _, want := range []string{"OBS-E", "AddReadOp"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s:\n%v", want, err)
		}
	}
	if s.wroteState {
		t.Error("a refused contract latched wroteState")
	}
	// Control: the same contract with Subscribe left non-blocking raises no OBS-E on the bus (RUN-013's
	// fixture refuses it for reasons of its own design, so only the bus's finding is compared).
	s2, c2 := freshBus(t)
	c2["component"] = "messageBus"
	if err := s2.recordServiceContract(c2); err != nil && strings.Contains(err.Error(), "effect of Publish") {
		t.Errorf("the non-blocking bus is refused by OBS-E on Publish: the blocking flag is not what the gate read:\n%v", err)
	}
}

// REVIEW §1: a design finding on another component's contract does not block this component's plan.
// The todomvc bus has both its reads declared blocking, so Publish has no non-blocking reader (OBS-E,
// owned by the bus's detailed design); the listRulingEngine plan is still checked and recorded.
func TestPlanWrite_NotBlockedByOtherContractsDesign(t *testing.T) {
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
	// Non-vacuity: the whole-document gate refuses the document on the bus's OBS-E.
	whole, err := writeGateErrors(raw, proj)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(whole, "OBS-E", "messageBus") {
		t.Fatalf("the injected bus design raised no OBS-E on messageBus; the case proves nothing:\n%s", formatFindings(whole))
	}
	r.as(t)
	out, err := r.check(t, r.plan(t))
	if err != nil || !strings.HasPrefix(out, "No findings") {
		t.Fatalf("checkTestPlan is held to another contract's design: %q, %v", out, err)
	}
	if err := r.record(r.plan(t)); err != nil {
		t.Fatalf("the %s plan write is blocked by the bus's design:\n%v", planKey, err)
	}
	// The task's gate checks over the same state agree with the write: neither the plan's check nor
	// its contract's own check is red on the bus's design.
	for _, c := range []review.SpecCheck{tpCheck(planKey), contractCheck(planKey)} {
		if status, log := runCheckOn(t, r.s.StateRoot, c); status != checkPass {
			t.Errorf("%s is red on another contract's design (status %s):\n%s", c.ID, status, log)
		}
	}
}

// contractCheck is the contract rules' check of contract, as the review engine derives it.
func contractCheck(contract string) review.SpecCheck {
	return review.SpecCheck{
		ID: "rule:contract:" + contract, Kind: "rule", TimeoutSec: 120,
		Source: review.SpecCheckSource{RulePrefixes: []string{contractRulePrefix}, Contract: &contract},
	}
}

// runCheckOn runs one check over the checkout at root, returning its status and log.
func runCheckOn(t *testing.T, root string, check review.SpecCheck) (string, string) {
	t.Helper()
	r := checkRunner{root: root, outDir: t.TempDir(), now: time.Now}
	res := r.Run(context.Background(), []review.SpecCheck{check})
	logs, _ := filepath.Glob(filepath.Join(r.outDir, "checks", "*.log"))
	if len(res) != 1 || len(logs) != 1 {
		t.Fatalf("want one result and one log, got %v %v", res, logs)
	}
	log, _ := os.ReadFile(logs[0])
	return res[0].Status, string(log)
}

// Another contract's plan with Errors of its own (a fill that answers none of its holes) does not fail
// this contract's plan check: each rule:tp:<c> judges the findings located in plan c
// (validate.PlanWriteGate), as c's write does.
func TestPlanCheck_NotFailedByAnotherPlansErrors(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	if err := r.record(r.plan(t)); err != nil {
		t.Fatalf("record the %s plan: %v", planKey, err)
	}
	const other = "accessGrantingEngine"
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	proj.PhaseArtifacts.TestPlan[other] = projectstate.TestPlanRecord{Contract: other, FormDigest: "stale", Holes: map[string]projectstate.Fill{}}
	raw, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.writeProjectBytes(raw); err != nil {
		t.Fatal(err)
	}
	// Non-vacuity: the other plan's own check is red on its unanswered holes.
	if status, log := runCheckOn(t, r.s.StateRoot, tpCheck(other)); status != checkFail || !strings.Contains(log, "STALE/missing") {
		t.Fatalf("the empty %s plan's check is %s, want a STALE/missing fail:\n%s", other, status, log)
	}
	if status, log := runCheckOn(t, r.s.StateRoot, tpCheck(planKey)); status != checkPass {
		t.Errorf("rule:tp:%s is red on %s's plan (status %s):\n%s", planKey, other, status, log)
	}
}

// hasRule reports whether fs holds a finding of rule whose location or message names subject.
func hasRule(fs []methodcheck.Finding, rule, subject string) bool {
	for _, f := range fs {
		if string(f.RuleID) != rule {
			continue
		}
		if strings.Contains(f.Message, subject) || (f.Location != nil && strings.Contains(f.Location.Section, subject)) {
			return true
		}
	}
	return false
}

// A declared blocking:true survives the record; an op the author did not declare blocking stays
// false whatever its name, Subscribe included (SPEC §5.2: blocking only if the contract says so).
func TestRecordServiceContract_CarriesBlocking(t *testing.T) {
	fx, birth := admissionFixture(t)
	spyAdmission(t, func(string) []review.AdmissionProblem { return nil })
	s, _ := seedProject(t, birth, jobModeConstruct, 0)
	for _, key := range conformanceRecordOrder(t, birth, fx.ServiceContracts) {
		if conformanceComponentOf(t, birth, key).Kind == projectstate.CompClient {
			continue
		}
		contract := deepCopy(t, fx.ServiceContracts[key])
		if key == "messageBus" {
			for _, op := range contract["interface"].(map[string]any)["operations"].([]any) {
				o := op.(map[string]any)
				delete(o, "blocking")
				switch o["name"] {
				case "GetSequence":
					o["blocking"] = true
				case "Subscribe":
					// Named for a long poll, so it must say (CONTRACT-BLOCKING-DECLARED): here, that it answers at once.
					o["blocking"] = false
				}
			}
		}
		if err := recordContract(t, s, birth, key, contract); err != nil {
			t.Fatalf("recordServiceContract(%s): %v", key, err)
		}
	}
	proj, _, err := s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]projectstate.ContractOperation{}
	for _, op := range proj.ServiceContracts["messageBus"].Interface.Operations {
		got[op.Name] = op
	}
	if op, ok := got["GetSequence"]; !ok || !op.IsBlocking() {
		t.Errorf("the declared blocking:true of GetSequence did not survive the record: %+v", op)
	}
	if op, ok := got["Subscribe"]; !ok || op.IsBlocking() || !op.ReadOnly {
		t.Errorf("Subscribe, declared non-blocking, must stay a non-blocking read (never name-forced): %+v", op)
	}
}

// The own project loads under the whole-document gate: the design ∃ families run over it (non-vacuity:
// they find something) and every Error they raise is held as a Warning by the project's own waivers.
func TestOwnProject_LoadsUnderValidate(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".aiarch", "state", "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	proj, _, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	findings, err := validate.ProjectJSON(raw, validate.Options{Method: methodcheckOptions()})
	if err != nil {
		t.Fatal(err)
	}
	if errs := filterErrorFindings(applyGateSeverityPolicies(proj, 0, false, findings)); len(errs) > 0 {
		t.Fatalf("the own project carries %d Error(s) under validate.ProjectJSON:\n%s", len(errs), formatFindings(errs))
	}
	design := 0
	for _, f := range findings {
		switch f.RuleID {
		case "OBS-E", "PRE-E", "RUNAS-E", "DISC-E", "VALUE":
			design++
		}
	}
	if design == 0 {
		t.Fatal("no design ∃ finding on the own project: the gate did not run the testplan families")
	}
}

// A refused contract's sidecar names the owner the typed finding carries: OBS-E on the bus contract is
// the bus's detailed design (no design slot owns it, so the agent may cure it), and its message names
// that owner and the typed remedy. Each Owner variant maps to the one design slot it names, if any.
func TestRefusal_OwnerFromFinding(t *testing.T) {
	s, c := blockingBus(t)
	// RUN-013's migrated System observes its member-identity-access writes by the reads the migration
	// drew into it; those are drawn away again so the System carries an architecture-owned OBS-E beside
	// the bus's.
	undrawRead(t, s, "capture-a-todo", "id", "todo-list-manager", "member-identity-access", "ReadTeamIdentityProvider")
	undrawRead(t, s, "curate-the-list", "zb", "todo-list-manager", "member-identity-access", "ReadTeamIdentityProvider")
	s.RefusalsFile = filepath.Join(t.TempDir(), "refusals.jsonl")
	if err := s.recordServiceContract(c); err == nil {
		t.Fatal("the blocking bus was recorded")
	}
	got := readRefusals(t, s.RefusalsFile)
	if len(got) != 1 {
		t.Fatalf("sidecar = %+v, want one refusal", got)
	}
	// RUN-013's System also carries an OBS-E of its own (a drawn write into member-identity-access no
	// drawn read observes): one rule id, two owners, each named from its typed finding.
	var bus, view int
	for _, f := range got[0].Findings {
		if f.RuleID != "OBS-E" {
			continue
		}
		switch {
		case strings.Contains(f.Message, "effect of Publish"):
			bus++
			if f.OwnerSlot != "" {
				t.Errorf("OBS-E on the bus contract is owned by its detailed design, not the %q slot", f.OwnerSlot)
			}
			for _, want := range []string{"detailed design of messageBus", "AddReadOp"} {
				if !strings.Contains(f.Message, want) {
					t.Errorf("the refused OBS-E does not name %q: %s", want, f.Message)
				}
			}
		case strings.Contains(f.Message, "member-identity-access"):
			view++
			if f.OwnerSlot != projectstate.KindSystem.WireName() || !strings.Contains(f.Message, "DrawRead") {
				t.Errorf("OBS-E on a drawn write is the architecture's, cured by DrawRead: slot %q, %s", f.OwnerSlot, f.Message)
			}
		}
	}
	if bus != 1 || view == 0 {
		t.Fatalf("want the bus's OBS-E once and the view's, got %d and %d: %+v", bus, view, got[0].Findings)
	}
	assertOwnerSlots(t)
}

// assertOwnerSlots pins the one design slot each Owner variant names, if any.
func assertOwnerSlots(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		owner testplan.Owner
		want  string
	}{
		{testplan.Architecture{}, projectstate.KindSystem.WireName()},
		{testplan.UseCases{}, projectstate.KindCoreUseCases.WireName()},
		{testplan.DetailedDesign{Component: "messageBus"}, ""},
		{testplan.ThisPlan{}, ""},
		{testplan.Platform{Capability: "principal"}, ""},
	} {
		if got := ownerSlot(tc.owner); got != tc.want {
			t.Errorf("ownerSlot(%#v) = %q, want %q", tc.owner, got, tc.want)
		}
	}
}

// One payload records one artifact: a plan beside another artifact would carry that artifact past the
// whole-document gate on the plan's own gate, so the verb refuses any payload setting two fields.
func TestRecordPhaseArtifact_RefusesTwoFields(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	for name, other := range map[string]map[string]any{
		"testPlan+SRS":            {"SRS": map[string]any{"component": planKey, "content": "requirements"}},
		"testPlan+acceptancePlan": {"acceptancePlan": map[string]any{"principals": map[string]any{}, "bindings": []any{}}},
	} {
		t.Run(name, func(t *testing.T) {
			payload := map[string]any{"testPlan": r.plan(t)}
			maps.Copy(payload, other)
			err := r.s.recordPhaseArtifact(planKey, payload)
			if err == nil || !strings.Contains(err.Error(), "set exactly one payload field") {
				t.Fatalf("a two-field payload must be refused, got %v", err)
			}
		})
	}
}

// A declared blocking on an operation that is not a read is refused at the verb, naming the op.
func TestRecordServiceContract_RefusesBlockingWrite(t *testing.T) {
	fx, birth := admissionFixture(t)
	spyAdmission(t, func(string) []review.AdmissionProblem { return nil })
	s, _ := seedProject(t, birth, jobModeConstruct, 0)
	contract := deepCopy(t, fx.ServiceContracts["messageBus"])
	for _, op := range contract["interface"].(map[string]any)["operations"].([]any) {
		if o := op.(map[string]any); o["name"] == "Publish" {
			o["blocking"] = true
		}
	}
	err := recordContract(t, s, birth, "messageBus", contract)
	if err == nil || !strings.Contains(err.Error(), "blocking on Publish") || !strings.Contains(err.Error(), "not a read") {
		t.Fatalf("blocking on the bus's write must be refused naming it, got %v", err)
	}
	if s.wroteState {
		t.Error("a refused contract latched wroteState")
	}
}

// A refusal on another component's contract (DetailedDesign{c'} with c' not the writer's) names that
// contract as its owner, so the venue ends the activity instead of retrying an uncurable write; the
// writer's own contract names no owner, the agent may cure it.
func TestRefusal_AnotherContractsDesignIsNotRetryable(t *testing.T) {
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
	r.s.RefusalsFile = filepath.Join(t.TempDir(), "refusals.jsonl")
	if err := recordContract(t, r.s, r.birth, planKey, r.fx.ServiceContracts[planKey]); err == nil {
		t.Fatal("the whole-document gate admitted a write over the bus's OBS-E")
	}
	got := readRefusals(t, r.s.RefusalsFile)
	if len(got) != 1 {
		t.Fatalf("sidecar = %+v, want one refusal", got)
	}
	found := false
	for _, f := range got[0].Findings {
		if f.RuleID == "OBS-E" && strings.Contains(f.Message, "detailed design of messageBus") {
			found = true
			if f.OwnerSlot != "serviceContracts.messageBus" {
				t.Errorf("the bus's OBS-E refusing %s's write names owner %q, want serviceContracts.messageBus", planKey, f.OwnerSlot)
			}
			if !strings.Contains(f.Message, "AddReadOp") && !strings.Contains(f.Message, "MarkNonBlocking") {
				t.Errorf("the refusal does not name the remedies: %s", f.Message)
			}
		}
	}
	if !found {
		t.Fatalf("no OBS-E on the bus in the refusal: %+v", got[0].Findings)
	}
	assertRefusalOwners(t)
}

// assertRefusalOwners pins refusalOwner over the writer's own contract and a design slot.
func assertRefusalOwners(t *testing.T) {
	t.Helper()
	own := map[string]bool{"messageBus": true}
	if o := refusalOwner(testplan.DetailedDesign{Component: "messageBus"}, own, nil); o != "" {
		t.Errorf("the writer's own contract names owner %q, want none", o)
	}
	if o := refusalOwner(testplan.Architecture{}, own, nil); o != projectstate.KindSystem.WireName() {
		t.Errorf("an architecture finding names owner %q, want the System slot", o)
	}
}
