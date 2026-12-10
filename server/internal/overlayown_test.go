package internal_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// OverlayOwn's own set is main's word alone (Task 5.7 fix round 3): the reporting job writes its
// branch, so neither a facet filing nor the System's contractKey on the branch can make a peer's
// contract "own" and smuggle a tampered copy into the document the Manager admits a blocker over. Only a
// contract main holds under no key at all, filed on the branch under this component, is taken.

// overlayPair is main and a branch of the todomvc fixture, both decoded through the codec.
func overlayPair(t *testing.T) (main, branch projectstate.Project) {
	t.Helper()
	decode := func() projectstate.Project {
		p, ok, err := projectstate.DecodeProjectJSON(pbDoc(t, noMutation), "")
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		return p
	}
	return decode(), decode()
}

// tamperBus re-files the bus contract on the branch as todoListAccess's facet and declares its reads
// blocking there: an edit that, overlaid, would raise the bus's OBS-E.
func tamperBus(branch *projectstate.Project) {
	bus := branch.ServiceContracts["messageBus"]
	bus.Component = "todoListAccess"
	ops := append([]projectstate.ContractOperation(nil), bus.Interface.Operations...)
	for i := range ops {
		if ops[i].ReadOnly {
			ops[i].Blocking = ptr(true)
		}
	}
	bus.Interface.Operations = ops
	branch.ServiceContracts = cloneContracts(branch.ServiceContracts)
	branch.ServiceContracts["messageBus"] = bus
}

func cloneContracts(m map[string]projectstate.ServiceContract) map[string]projectstate.ServiceContract {
	out := make(map[string]projectstate.ServiceContract, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// busOverlaid is whether the overlay holds main's bus contract unchanged.
func busIsMains(t *testing.T, main, overlay projectstate.Project) bool {
	t.Helper()
	return reflect.DeepEqual(main.ServiceContracts["messageBus"], overlay.ServiceContracts["messageBus"])
}

// A peer contract the branch re-files as this component's facet (with its reads made blocking) is
// judged over main's copy: the overlay keeps main's bus, and the admission over it holds no finding the
// tampered copy raises.
func TestOverlayOwn_BranchRefiledPeerStaysMains(t *testing.T) {
	main, branch := overlayPair(t)
	tamperBus(&branch)
	// Non-vacuity: the branch's own word does claim the bus, and its copy differs from main's.
	if !slices.Contains(projectstate.ComponentContracts(&branch, "todo-list-access"), "messageBus") || busIsMains(t, main, branch) {
		t.Fatal("the tampered branch neither claims the bus nor changes it: the case proves nothing")
	}
	overlay := projectstate.OverlayOwn(main, branch, "todo-list-access")
	if !busIsMains(t, main, overlay) {
		t.Fatalf("the branch's re-filed bus was overlaid (filed under %q)", overlay.ServiceContracts["messageBus"].Component)
	}
	raw, err := projectstate.EncodeProjectJSON(overlay)
	if err != nil {
		t.Fatal(err)
	}
	res, err := validate.Run(raw, validate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range projectstate.BlockerCandidates(&overlay, "todo-list-access", res.Plan) {
		if strings.Contains(c.Ref, "messageBus") {
			t.Errorf("the overlay raises %s, a finding of the branch's tampered bus", c.Ref)
		}
	}
}

// The component's contractKey changed in the branch's System copy changes nothing: the own set is
// main's, so the bus (the key the branch now claims) stays main's, and todoListAccess stays own.
func TestOverlayOwn_BranchContractKeyChangeIsIgnored(t *testing.T) {
	main, branch := overlayPair(t)
	tamperBus(&branch)
	branch.ServiceContracts["messageBus"] = withComponent(branch.ServiceContracts["messageBus"], "")
	sys, ok := branch.SystemDesign.Model.(*projectstate.System)
	if !ok {
		t.Fatal("the fixture has no System")
	}
	cp := *sys
	cp.Components = append([]projectstate.Component(nil), sys.Components...)
	for i := range cp.Components {
		if cp.Components[i].ID == "todo-list-access" {
			key := "messageBus"
			cp.Components[i].ContractKey = &key
		}
	}
	branch.SystemDesign.Model = &cp
	own := withComponent(branch.ServiceContracts["todoListAccess"], "todoListAccess")
	own.Title = "the branch's own edit"
	branch.ServiceContracts["todoListAccess"] = own
	overlay := projectstate.OverlayOwn(main, branch, "todo-list-access")
	if !busIsMains(t, main, overlay) {
		t.Fatal("the branch's System contractKey made the bus own")
	}
	if overlay.ServiceContracts["todoListAccess"].Title != "the branch's own edit" {
		t.Error("the component's own contract (main's key) was not taken from the branch")
	}
	if !reflect.DeepEqual(overlay.SystemDesign, main.SystemDesign) {
		t.Error("the overlay took the branch's System")
	}
}

// withComponent is sc filed under component.
func withComponent(sc projectstate.ServiceContract, component string) projectstate.ServiceContract {
	sc.Component = component
	return sc
}

// A genuinely new facet — a key main holds no contract under, filed on the branch under this component —
// is the component's own work and is overlaid.
func TestOverlayOwn_NewOwnFacetIsOverlaid(t *testing.T) {
	main, branch := overlayPair(t)
	branch.ServiceContracts = cloneContracts(branch.ServiceContracts)
	facet := withComponent(branch.ServiceContracts["todoListAccess"], "todoListAccess")
	facet.Title = "a new facet"
	branch.ServiceContracts["todoListAccessAdmin"] = facet
	stray := withComponent(branch.ServiceContracts["todoListAccess"], "listManager")
	branch.ServiceContracts["listManagerShadow"] = stray
	overlay := projectstate.OverlayOwn(main, branch, "todo-list-access")
	if got, ok := overlay.ServiceContracts["todoListAccessAdmin"]; !ok || got.Title != "a new facet" {
		t.Errorf("the new own facet was not overlaid: %+v", got)
	}
	if _, ok := overlay.ServiceContracts["listManagerShadow"]; ok {
		t.Error("a new contract filed under another component was overlaid")
	}
	if _, ok := main.ServiceContracts["todoListAccessAdmin"]; ok {
		t.Error("OverlayOwn modified main")
	}
}
