package main

// ownermirror_test.go — a machine client's design finding is its Manager's (final-review A3, ledger
// 433, reviewer C I-2). A machine client's contract is derived from the Manager it fronts: no activity
// drafts it and no review judges it. The platform owns a finding at DetailedDesign{<Manager>} when it
// redirected every remedy to the fronted Manager and splits it into the client's and the Manager's
// otherwise; both halves are the Manager's design to cure. So the Manager's own write treats a finding
// on its derived client as its own (a retry's to clear, never an UpstreamDesignDefect), and a client
// stp's blocker re-opens the Manager's design review, not a client design gate that does not exist.

import (
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// The todomvc machine clients mirror listManager: the derivation files each client's view of it under
// the client's own key.
func mirrorsOf(t *testing.T, r planRig) (projectstate.Project, map[string]string) {
	t.Helper()
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	mirrors := projectstate.MachineClientMirrors(&proj)
	for _, client := range []string{"todoApi", "todoMcpServer"} {
		if mirrors[client] != "listManager" {
			t.Fatalf("MachineClientMirrors = %v, want %s mirroring listManager", mirrors, client)
		}
	}
	for _, browser := range []string{"todoWebApp", "todoMcpApp"} {
		if _, ok := mirrors[browser]; ok {
			t.Errorf("the browser surface %s mirrors no Manager: its contract is designed, not derived", browser)
		}
	}
	return proj, mirrors
}

// listManager's write refused by a finding on its derived todoApi names no owner: the cure is in
// listManager's own contract, so the venue lets the agent retry instead of ending the activity
// UpstreamDesignDefect over a contract no activity designs. A todoApi write refused by the same
// finding names listManager's contract.
func TestRefusal_MachineClientFindingIsItsManagers(t *testing.T) {
	r := newPlanRig(t)
	proj, mirrors := mirrorsOf(t, r)
	onClient := testplan.DetailedDesign{Component: "todoApi"}

	manager := conformanceComponentOf(t, r.birth, "listManager").ID
	if o := refusalOwner(onClient, ownContractKeys(proj, manager), mirrors); o != "" {
		t.Errorf("listManager's write refused on its derived todoApi names owner %q, want none (its own to cure)", o)
	}
	client := conformanceComponentOf(t, r.birth, "todoApi").ID
	if o := refusalOwner(onClient, ownContractKeys(proj, client), mirrors); o != "serviceContracts.listManager" {
		t.Errorf("todoApi's write refused on its derived contract names owner %q, want serviceContracts.listManager", o)
	}
	if o := refusalOwner(testplan.DetailedDesign{Component: "messageBus"}, ownContractKeys(proj, manager), mirrors); o != "serviceContracts.messageBus" {
		t.Errorf("a peer that is no machine client keeps its own owner; got %q", o)
	}
}

// A client stp's blocker on its derived contract re-opens listManager's design review, and the two
// halves of a finding the platform split between todoApi and listManager (one code@locus, two owners)
// are one blocker with one route.
func TestPlanBlocker_ClientBlockerRoutesToTheManagersDesign(t *testing.T) {
	r := newPlanRig(t)
	proj, _ := mirrorsOf(t, r)
	const ref = "PRE-E/no-writer@contract todoApi op ListOpenList"
	own := projectstate.ComponentContracts(&proj, conformanceComponentOf(t, r.birth, "todoApi").ID)
	half := func(owner string) projectstate.BlockerCandidate {
		return projectstate.BlockerCandidate{Ref: ref, Owner: testplan.DetailedDesign{Component: owner}, IsError: true, InScope: true, Text: ref}
	}
	for name, run := range map[string][]projectstate.BlockerCandidate{
		"client-owned": {half("todoApi")},
		"split":        {half("todoApi"), half("listManager")},
	} {
		got, err := projectstate.AdmitBlockerRefs(projectstate.MirrorBlockerOwners(&proj, run), []string{ref}, own, "todoApi")
		if err != nil {
			t.Fatalf("%s: the blocker is refused: %v", name, err)
		}
		if len(got) != 1 {
			t.Fatalf("%s: %d findings admitted, want one", name, len(got))
		}
		peer, ok := got[0].Route.(*projectstate.ReopenPeerDesign)
		if !ok || peer.Component != "listManager" || peer.Park == "" {
			t.Errorf("%s: route = %#v, want listManager's design review re-opened", name, got[0].Route)
		}
	}
	if run := []projectstate.BlockerCandidate{half("todoApi")}; len(projectstate.MirrorBlockerOwners(&proj, run)) != 1 || run[0].Owner != (testplan.DetailedDesign{Component: "todoApi"}) {
		t.Error("MirrorBlockerOwners modified its input")
	}
}
