package main

import (
	"encoding/json"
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

func TestListComponentScenariosReturnsProjectedSet(t *testing.T) {
	s := newSessionFromFixture(t, "../../../.aiarch/state/project.json")
	out, err := s.listComponentScenarios("deliveryManager")
	if err != nil {
		t.Fatal(err)
	}
	var got []scenario.Scenario
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("deliveryManager must receive stimuli in execute-a-project-activity")
	}
	for _, sc := range got {
		for _, st := range sc.Stimuli {
			if st.Input.To != "deliverymanager" {
				t.Fatalf("leaked stimulus %+v", st)
			}
		}
	}
}

func TestListComponentScenariosRequiresAComponent(t *testing.T) {
	s := newSessionFromFixture(t, "../../../.aiarch/state/project.json")
	if _, err := s.listComponentScenarios("  "); err == nil {
		t.Fatal("an empty component must be refused, not projected onto nothing")
	}
}

func TestListComponentScenariosIsRegisteredReadOnlyInConstructAndDesignModes(t *testing.T) {
	for _, mode := range []string{jobModeConstruct, jobModeDraft} {
		s := &Session{Mode: mode}
		var found *composedVerb
		for _, v := range composedVerbs(s) {
			if v.name == "listComponentScenarios" {
				v := v
				found = &v
			}
		}
		if found == nil {
			t.Fatalf("listComponentScenarios is not in the composed-verb registry")
		}
		if !containsStr(found.modes, mode) {
			t.Fatalf("listComponentScenarios must be available in mode %q (shared); modes=%v", mode, found.modes)
		}
	}
}

// TestListComponentScenariosIsEmptyWhenCoreUseCasesAreNotCommitted pins the verb to
// the same gate methodcheck applies: on a branch whose slot 4 is rejected (or
// drafting), the TP-* rules and testgen see NO scenarios, so the verb must bind
// none either — one canonical id set, not two.
func TestListComponentScenariosIsEmptyWhenCoreUseCasesAreNotCommitted(t *testing.T) {
	s := newSessionFromEditedFixture(t, "../../../.aiarch/state/project.json", func(p *projectstate.Project) {
		p.CoreUseCases.Status = projectstate.ReviewRejected
	})
	out, err := s.listComponentScenarios("deliveryManager")
	if err != nil {
		t.Fatal(err)
	}
	var got []scenario.Scenario
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("slot 4 rejected: methodcheck derives nothing, the verb returned %d scenarios", len(got))
	}
}

// TestListComponentScenariosPrintsClientReplies: a Client's projection carries the replies its actor
// stimuli are answered with (the projection testgen and the TP-* rules make); a Manager's carries none.
func TestListComponentScenariosPrintsClientReplies(t *testing.T) {
	s := newSessionFromFixture(t, "../../../.aiarch/state/project.json")
	p, _, err := s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	replies := func(component string) int {
		out, err := s.listComponentScenarios(component)
		if err != nil {
			t.Fatal(err)
		}
		var got []scenario.Scenario
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, sc := range got {
			for _, st := range sc.Stimuli {
				n += len(st.Replies)
			}
		}
		return n
	}
	clientReplies := 0
	for key, sc := range p.ServiceContracts {
		if strings.EqualFold(sc.Layer, "client") {
			clientReplies += replies(key)
		}
	}
	if clientReplies == 0 {
		t.Fatal("no Client projection of the own project prints a reply")
	}
	if n := replies("deliveryManager"); n != 0 {
		t.Fatalf("a Manager's projection prints %d replies; only a Client's test observes what an actor is told", n)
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
