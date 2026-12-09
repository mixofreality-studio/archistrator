package main

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// projectWithComponent is minimalProject with a System naming one component of kind
// (an Engine when none is given) by the architecture id the construct job carries
// (kebab). The System is built the way the server stores a draft — through
// FinalizeDraftModel — so its contract key is the one the server derives, never a key a
// test hand-supplies (FIX-007: every keyed fixture used to be hand-keyed, which hid that
// a fresh project's System carried none).
func projectWithComponent(t *testing.T, id string, kind ...projectstate.ComponentKind) projectstate.Project {
	t.Helper()
	p := minimalProject()
	c := projectstate.Component{ID: id, Name: "Billing Engine", Kind: projectstate.CompEngine, Layer: projectstate.LayerEngine, Encapsulates: "Billing rules volatility"}
	if len(kind) > 0 && kind[0] == projectstate.CompResource {
		c.Kind, c.Layer = projectstate.CompResource, projectstate.LayerResource
	}
	// The live design-health tier holds a System to having a Manager and a ResourceAccess over a
	// Resource, and the contract verb runs that tier on what it records.
	sys := &projectstate.System{Components: []projectstate.Component{c,
		{ID: "fixture-manager", Name: "Fixture Manager", Kind: projectstate.CompManager, Layer: projectstate.LayerManager, Encapsulates: "Fixture workflow volatility"},
		{ID: "fixture-access", Name: "Fixture Access", Kind: projectstate.CompResourceAccess, Layer: projectstate.LayerResourceAccess, Encapsulates: "Fixture store volatility"},
		{ID: "fixture-store", Name: "Fixture Store", Kind: projectstate.CompResource, Layer: projectstate.LayerResource, Encapsulates: "Fixture data"},
	}, Relationships: []projectstate.Relationship{
		{From: "fixture-access", To: "fixture-store", Mode: projectstate.CallSync, Label: "store"},
	}}
	if err := projectstate.FinalizeDraftModel(sys); err != nil {
		t.Fatalf("finalize the fixture System: %v", err)
	}
	p.SystemDesign = projectstate.ArtifactSlot{Status: projectstate.ReviewCommitted, Model: sys}
	return p
}

// freshBus is a construct session over RUN-013's fresh project, ambient on its message bus, and
// the bus's contract as its agent passed it with the operations under their declared key: a
// contract has at least one operation, and CONTRACT-OP-REACHED holds each to a dynamic-view call, which
// this project has.
func freshBus(t *testing.T) (*Session, map[string]any) {
	t.Helper()
	c := run013Contract(t)
	iface := c["interface"].(map[string]any)
	iface["operations"] = iface["ops"]
	delete(iface, "ops")
	return run013Session(t), c
}

// TestRecordServiceContract_WritesAndValidates proves the detailed-design write lands
// in .serviceContracts under the AMBIENT component's contract key (not its architecture
// id) and passes the codec + methodcheck.
func TestRecordServiceContract_WritesAndValidates(t *testing.T) {
	s, contract := freshBus(t)
	contract["component"] = "messageBus"
	if err := s.recordServiceContract(contract); err != nil {
		t.Fatalf("recordServiceContract: %v", err)
	}
	proj, _, err := s.readProject()
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if proj.ServiceContracts["messageBus"].Component != "messageBus" || len(proj.ServiceContracts["messageBus"].Interface.Operations) == 0 {
		t.Fatalf("contract not written under the ambient component's contract key: %+v", proj.ServiceContracts)
	}
	if _, wrong := proj.ServiceContracts["message-bus"]; wrong {
		t.Fatalf("contract written under the architecture id, not the contract key: %+v", proj.ServiceContracts)
	}
	if !s.wroteState {
		t.Fatal("wroteState must latch so publishDraft will not no-op")
	}
}

// The verb is where a contract meets the generator's menu: RUN-007's agent recorded a capitalised
// layer, which silently generated nothing, and an infra name that aborted generation for the
// whole project much later.
func TestRecordServiceContract_CanonicalizesAndRefusesAtTheVerb(t *testing.T) {
	s, base := freshBus(t)
	contract := func(extra map[string]any) map[string]any {
		c := maps.Clone(base)
		c["layer"] = "Utility"
		c["interface"] = maps.Clone(base["interface"].(map[string]any))
		c["interface"].(map[string]any)["layer"] = "Utility"
		maps.Copy(c, extra)
		return c
	}
	err := s.recordServiceContract(contract(map[string]any{"infra": []any{"IdentityProvider"}}))
	if err == nil || !strings.Contains(err.Error(), "ExternalHTTP") {
		t.Fatalf("an unapproved infra must be refused, naming the menu: %v", err)
	}
	if err := s.recordServiceContract(contract(nil)); err != nil {
		t.Fatalf("recordServiceContract: %v", err)
	}
	proj, _, err := s.readProject()
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := proj.ServiceContracts["messageBus"].Interface.Layer; got != "utility" {
		t.Fatalf("interface.layer = %q, want the canonical form", got)
	}
}

// TestRecordServiceContract_RefusalListsEveryProblem proves the loadability refusal carries
// EVERY projectmodel problem, not the first: a contract with a lowercase operation AND no
// goPackage names both codes in one error, so the agent fixes them in one pass. The verb's own
// pre-checks repair or refuse these shapes before they reach the gate, so the defective
// contract is put through applyConstructionMutation directly — the gate every construction
// verb shares.
func TestRecordServiceContract_RefusalListsEveryProblem(t *testing.T) {
	s, _ := freshBus(t)
	err := s.applyConstructionMutation("service contract", func(p *projectstate.Project) error {
		if p.ServiceContracts == nil {
			p.ServiceContracts = make(map[string]projectstate.ServiceContract)
		}
		p.ServiceContracts["messageBus"] = projectstate.ServiceContract{
			Component: "messageBus",
			Layer:     "Engine",
			Title:     "messageBus contract",
			Interface: projectstate.ContractInterface{
				Name:       "MessageBusEngine",
				Layer:      "Engine",
				Operations: []projectstate.ContractOperation{{Name: "publish", Error: true}},
			},
		}
		return nil
	})
	if err == nil {
		t.Fatal("a contract with a lowercase op and no goPackage must be refused")
	}
	for _, code := range []string{"PM-OP-UNEXPORTED", "PM-GOPACKAGE-MISSING"} {
		if !strings.Contains(err.Error(), code) {
			t.Errorf("the refusal must name %s, got:\n%v", code, err)
		}
	}
	if s.wroteState {
		t.Error("a refused mutation must not latch wroteState")
	}
}

// TestRecordServiceContract_MissingAmbientComponent proves the verb refuses when the
// construct job carries no component (a non-component activity).
func TestRecordServiceContract_MissingAmbientComponent(t *testing.T) {
	s, _ := seedProject(t, minimalProject(), jobModeConstruct, 0)
	err := s.recordServiceContract(map[string]any{"component": "x", "layer": "Engine"})
	if err == nil || !strings.Contains(err.Error(), "AIARCH_COMPONENT_ID") {
		t.Fatalf("expected missing-ambient-component error, got: %v", err)
	}
}

// TestRecordServiceContract_RefusesAResource proves a Resource (provisioned, never
// contracted) and a component the System does not name have nothing recorded for them.
func TestRecordServiceContract_RefusesAResource(t *testing.T) {
	for name, p := range map[string]projectstate.Project{
		"resource":          projectWithComponent(t, "billing-engine", projectstate.CompResource),
		"unknown component": projectWithComponent(t, "other-engine"),
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := seedProject(t, p, jobModeConstruct, 0)
			s.ComponentID = "billing-engine"
			err := s.recordServiceContract(map[string]any{"component": "billingEngine", "layer": "Engine", "title": "Billing Engine"})
			if err == nil || !strings.Contains(err.Error(), "billing-engine") {
				t.Fatalf("expected a refusal naming the component, got: %v", err)
			}
			if s.wroteState {
				t.Fatal("a refused contract must not latch wroteState or write anything")
			}
		})
	}
}

// TestRecordServiceContract_RejectsMalformed proves a type-mismatched contract is
// rejected by the strict codec with nothing written.
func TestRecordServiceContract_RejectsMalformed(t *testing.T) {
	s, _ := seedProject(t, projectWithComponent(t, "billing-engine"), jobModeConstruct, 0)
	s.ComponentID = "billing-engine"
	// component must be a string; a number fails the strict decode.
	err := s.recordServiceContract(map[string]any{"component": 123})
	if err == nil || !strings.Contains(err.Error(), "does not conform") {
		t.Fatalf("expected a schema-conformance rejection, got: %v", err)
	}
	if s.wroteState {
		t.Fatal("a rejected contract must not latch wroteState or write anything")
	}
}

// TestRecordPhaseArtifact_Writes proves a phase-artifact payload routes into
// .phaseArtifacts under the mapKey via the shared server routing.
func TestRecordPhaseArtifact_Writes(t *testing.T) {
	s, _ := seedProject(t, minimalProject(), jobModeConstruct, 0)
	s.ActivityID = "C-BE"
	if err := s.recordPhaseArtifact("billing-engine", map[string]any{
		"SRS": map[string]any{"component": "billing-engine", "content": "the requirements"},
	}); err != nil {
		t.Fatalf("recordPhaseArtifact: %v", err)
	}
	proj, _, _ := s.readProject()
	if proj.PhaseArtifacts == nil || proj.PhaseArtifacts.SRS["billing-engine"].Content != "the requirements" {
		t.Fatalf("SRS not written under mapKey: %+v", proj.PhaseArtifacts)
	}
}

// TestRecordTestingState_Writes proves a testing-state payload routes into
// .testingState (project-level; mapKey unused).
func TestRecordTestingState_Writes(t *testing.T) {
	s, _ := seedProject(t, minimalProject(), jobModeConstruct, 0)
	s.ActivityID = "N-QA"
	if err := s.recordTestingState(map[string]any{"QualityAuditReport": "audit passed"}); err != nil {
		t.Fatalf("recordTestingState: %v", err)
	}
	proj, _, _ := s.readProject()
	if proj.TestingState == nil || proj.TestingState.QualityAuditReport != "audit passed" {
		t.Fatalf("testing state not written: %+v", proj.TestingState)
	}
}

// TestRecordTestingState_RefusesTheRunHalf: a CheckRun is the venue's evidence, written
// by record-check-run. The testing gate judges "the venue's evidence, not an agent's
// claim", and an agent-facing verb that accepted a CheckRun payload could record a
// fabricated all-pass run stamped with the judged attempt id and pass the gate with it.
// The refusal names the venue's subcommand, and NOTHING is written.
func TestRecordTestingState_RefusesTheRunHalf(t *testing.T) {
	s, _ := seedProject(t, minimalProject(), jobModeConstruct, 0)
	s.ActivityID = "C-BE"
	err := s.recordTestingState(map[string]any{"CheckRun": map[string]any{
		"id": "fab-1", "activity": "C-BE", "task": "integration", "revision": "C-BE:integration:1", "specHash": "",
		"artifact": "check-results-C-BE-fab-1", "results": []any{map[string]any{"checkId": "scenario:billingEngine:s1", "kind": "scenario", "status": "pass", "durationMs": 1}},
	}})
	if err == nil || !strings.Contains(err.Error(), "record-check-run") {
		t.Fatalf("the run half must be refused naming the venue's record-check-run, got: %v", err)
	}
	proj, _, _ := s.readProject()
	if proj.TestingState != nil && len(proj.TestingState.CheckRuns) != 0 {
		t.Fatalf("a refused run must not be written: %+v", proj.TestingState)
	}
	if s.wroteState {
		t.Fatal("a refused run must leave the checkout untouched")
	}
}

// TestRecordTestingState_RefusesEveryPhaseArtifact: recordTestingState records testing state only. Its
// routing (ApplyPhaseArtifactPayload) also files plans and every phase artifact, and its write gate admits
// under the project's waivers, so a plan recorded through it would skip the plan's own gate (Check, which no
// waiver covers) and commit an incomplete fill (Task 6.12b fix I-1). Each is refused naming
// recordPhaseArtifact, and nothing is written.
func TestRecordTestingState_RefusesEveryPhaseArtifact(t *testing.T) {
	plan := map[string]any{"contract": "billingEngine", "formDigest": "d", "principals": map[string]any{}, "subjects": map[string]any{}, "holes": map[string]any{}}
	acceptance := map[string]any{"contract": "acceptance", "formDigest": "d", "principals": map[string]any{}, "subjects": map[string]any{}, "holes": map[string]any{}}
	for field, record := range map[string]any{
		"TestPlan":        plan,
		"AcceptancePlan":  acceptance,
		"SRS":             map[string]any{"content": "the requirements"},
		"IntegrationNote": map[string]any{"content": "a note"},
		"DocNote":         map[string]any{"content": "a note"},
	} {
		s, _ := seedProject(t, minimalProject(), jobModeConstruct, 0)
		s.ActivityID = "C-BE"
		err := s.recordTestingState(map[string]any{field: record})
		if err == nil || !strings.Contains(err.Error(), "recordPhaseArtifact") || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: recordTestingState must refuse it naming recordPhaseArtifact, got %v", field, err)
		}
		if s.wroteState {
			t.Errorf("%s: a refused record must leave the checkout untouched", field)
		}
	}
}

// TestRecordPhaseArtifact_MissingAmbientActivity proves the phase/testing verbs refuse
// without the ambient activity.
func TestRecordPhaseArtifact_MissingAmbientActivity(t *testing.T) {
	s, _ := seedProject(t, minimalProject(), jobModeConstruct, 0)
	if err := s.recordPhaseArtifact("k", map[string]any{"SRS": map[string]any{"component": "c", "content": "x"}}); err == nil ||
		!strings.Contains(err.Error(), "AIARCH_ACTIVITY_ID") {
		t.Fatalf("expected missing-ambient-activity error, got: %v", err)
	}
	if err := s.recordTestingState(map[string]any{"QualityAuditReport": "x"}); err == nil ||
		!strings.Contains(err.Error(), "AIARCH_ACTIVITY_ID") {
		t.Fatalf("expected missing-ambient-activity error, got: %v", err)
	}
}

// TestConstructModeToolSet proves the construct fallback set: the three record verbs +
// the ambient-independent reads + publishDraft, and NOT the design verbs (putDraftModel,
// setCritiqueVerdict) nor the ambient-Kind reads (getDraftSlot, getReviewThread, getCritique).
func TestConstructModeToolSet(t *testing.T) {
	s := &Session{Mode: jobModeConstruct}
	names := map[string]bool{}
	for _, v := range composedVerbs(s) {
		if containsStr(v.modes, jobModeConstruct) {
			names[v.name] = true
		}
	}
	for _, want := range []string{"recordServiceContract", "recordPhaseArtifact", "recordTestingState", "getCommittedSlot", "publishDraft"} {
		if !names[want] {
			t.Errorf("construct mode must expose %q", want)
		}
	}
	for _, absent := range []string{"putDraftModel", "setCritiqueVerdict", "getDraftSlot", "getReviewThread", "getCritique"} {
		if names[absent] {
			t.Errorf("construct mode must NOT expose %q", absent)
		}
	}
	_ = projectstate.Project{}
}

// TestRecordServiceContract_KeepsTheAgentsSchemaKeyOrder pins that the recording tool stores a
// $defs schema's properties in the order the agent sent them. modelgen emits struct fields in
// property order, so a re-record that sorted them (the typed MCP tool decodes into a map)
// reordered Finding in the generated code of an unchanged contract.
func TestRecordServiceContract_KeepsTheAgentsSchemaKeyOrder(t *testing.T) {
	fx, birth := admissionFixture(t)
	s, _ := seedProject(t, birth, jobModeConstruct, 0)
	key := conformanceRecordOrder(t, birth, fx.ServiceContracts)[0]
	c := conformanceComponentOf(t, birth, key)
	s.ComponentID, s.ActivityID = c.ID, "C-"+c.ID
	contract := deepCopy(t, fx.ServiceContracts[key])
	base, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	const zed = `"Zed":{"type":"object","properties":{"ruleId":{"type":"string"},"severity":{"type":"string"},"message":{"type":"string"},"location":{"type":"string"}}},`
	sent := json.RawMessage(strings.Replace(string(base), `"$defs":{`, `"$defs":{`+zed, 1))
	if !strings.Contains(string(sent), zed) {
		t.Fatal("the fixture contract carries no $defs to add to")
	}
	cs := connectInMemory(t, s)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "recordServiceContract", Arguments: map[string]json.RawMessage{"contract": sent}})
	if err != nil || res.IsError {
		t.Fatalf("recordServiceContract: %v %+v", err, res.Content[0].(*mcp.TextContent).Text)
	}
	proj, _, err := s.readProject()
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	got := string(proj.ServiceContracts[key].Defs["Zed"])
	last := -1
	for _, k := range []string{"ruleId", "severity", "message", "location"} {
		i := strings.Index(got, `"`+k+`"`)
		if i < 0 || i < last {
			t.Fatalf("the agent's property order was not kept: %s", got)
		}
		last = i
	}
	bad, _ := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "recordServiceContract", Arguments: map[string]any{"contract": "x"}})
	if bad == nil || !bad.IsError {
		t.Fatalf("a non-object contract must be refused: %+v", bad)
	}
}
