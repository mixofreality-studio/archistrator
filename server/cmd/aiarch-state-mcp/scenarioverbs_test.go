package main

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/scenario"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// newSessionFromFixture decodes a real, committed project.json (archistrator's own,
// by default) through the strict server codec and seeds a construct-mode Session
// over a copy of it in a temp state root — so the scenario verbs are exercised
// against the dog-food project, not a hand-built diagram.
func newSessionFromFixture(t *testing.T, path string) *Session {
	t.Helper()
	return newSessionFromEditedFixture(t, path, func(*projectstate.Project) {})
}

// newSessionFromEditedFixture is newSessionFromFixture with one typed edit applied
// to the decoded project before it is seeded — how a test stands up "the dog-food
// project, except slot N is not committed".
func newSessionFromEditedFixture(t *testing.T, path string, edit func(*projectstate.Project)) *Session {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	p, ok, err := projectstate.DecodeProjectJSON(raw, projectstate.ProjectID("archistrator"))
	if err != nil || !ok {
		t.Fatalf("decode fixture %s: ok=%v err=%v", path, ok, err)
	}
	edit(&p)
	s, _ := seedProject(t, p, jobModeConstruct, projectstate.KindCoreUseCases)
	return s
}

// TestToolSurface_NoListComponentScenarios: the test engineer reads the generated plan form
// (getTestPlanForm), never a scenario list to bind (test-plan redesign SPEC §10.1), so no job mode
// registers listComponentScenarios and the server serves no such tool.
func TestToolSurface_NoListComponentScenarios(t *testing.T) {
	if registryToolNames()["listComponentScenarios"] {
		t.Fatal("listComponentScenarios is still in the tool registry")
	}
	for _, mode := range []string{jobModeDraft, jobModeCritique, jobModeAnswer, jobModeConstruct} {
		for _, v := range composedVerbs(&Session{Mode: mode}) {
			if v.name == "listComponentScenarios" {
				t.Fatalf("listComponentScenarios is registered (modes %v)", v.modes)
			}
		}
	}
	s := newSessionFromFixture(t, "../../../.aiarch/state/project.json")
	res, err := connectInMemory(t, s).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	served := false
	for _, tool := range res.Tools {
		served = served || tool.Name == getTestPlanFormTool
		if tool.Name == "listComponentScenarios" {
			t.Fatal("the construct-mode server serves listComponentScenarios")
		}
	}
	if !served {
		t.Fatal("the construct-mode server does not serve getTestPlanForm")
	}
}

// TestUseCaseCoverage_RepliesColumn pins the coverage table after the diagram cut (test-plan redesign
// SPEC §4.2/§4.3): a diagram carries sequencing only, so the column the PM reads is the path's
// replies — what the system tells which actor, as the diagram labels it — and never an object in a
// state. A cell reads "<reply label> → <actor>" with no state suffix.
func TestUseCaseCoverage_RepliesColumn(t *testing.T) {
	node := func(id, kind, label, lane, actor string) scenario.Node {
		return scenario.Node{ID: id, Kind: kind, Label: label, RoleName: lane, LinkedActorID: actor}
	}
	in := scenario.Input{
		Actors: map[string]bool{"customer": true},
		Diagrams: []scenario.Diagram{{
			UseCaseID: "assign-a-courier", Title: "Assign a courier",
			Nodes: []scenario.Node{
				node("n1", "start", "Customer wants a delivery", "Customer", "customer"),
				node("n2", "action", "Ask for a courier", "Customer", "customer"),
				node("n3", "sendSignal", "tell the customer the assignment", "Customer", "customer"),
				node("n4", "end", "", "Customer", ""),
			},
			Edges: []scenario.Edge{{From: "n1", To: "n2"}, {From: "n2", To: "n3"}, {From: "n3", To: "n4"}},
		}},
		Views: []scenario.View{{UseCaseID: "assign-a-courier", Steps: []scenario.Step{{NodeID: "n2", Calls: []scenario.Call{
			{From: "customer", To: "courier-app", Mode: "sync", Label: "AskForCourier()"},
			{From: "courier-app", To: "dispatch-manager", Mode: "sync", Label: "assignCourier()"},
		}}}}},
		Contracts: map[string]scenario.Contract{
			"courier-app":      {Component: "courier-app", Client: true, Ops: []scenario.Op{{Name: "AskForCourier"}}},
			"dispatch-manager": {Component: "dispatch-manager", Ops: []scenario.Op{{Name: "assignCourier"}}},
		},
	}
	clients := map[string]projectstate.CoverageClient{"courierapp": {ID: "courier-app", Surface: "web"}}
	cov, err := projectstate.UseCaseCoverageFor(in, clients, func(methodcheck.Prerequisite) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	out := projectstate.RenderCoverageTable(cov)
	t.Logf("coverage table:\n%s", out)
	header := strings.SplitN(out, "\n", 2)[0]
	if want := "| Use case | Path | Guards | Door | Replies | Problems |"; header != want {
		t.Fatalf("header %q, want %q", header, want)
	}
	if !strings.Contains(out, "| tell the customer the assignment → customer |") {
		t.Fatalf("no reply cell \"tell the customer the assignment → customer\" (label → actor, no state suffix):\n%s", out)
	}
}
