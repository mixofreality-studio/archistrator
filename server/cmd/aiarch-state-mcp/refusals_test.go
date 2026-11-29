package main

// refusals_test.go pins ISS-037-3: a TP-OP-OBSERVABLE refusal whose cure lies in the System (an
// architecture twin names the same component) is attributed to the System slot, so the delivery
// Manager ends the activity on attempt 1 instead of retrying a contract that cannot be fixed.

import (
	"path/filepath"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

func strPtr(s string) *string { return &s }

// refusalProject is the small in-memory project: component ordinals (1-based) are
// 1 message-bus (Utility), 2 surface-registry-access (ResourceAccess), 3 surface-registry (Resource),
// 4 other-utility (Utility).
func refusalProject(withSystem bool) projectstate.Project {
	var p projectstate.Project
	if !withSystem {
		return p
	}
	p.SystemDesign.Model = &projectstate.System{
		Components: []projectstate.Component{
			{ID: "message-bus", Kind: projectstate.CompUtility, ContractKey: strPtr("messageBus")},
			{ID: "surface-registry-access", Kind: projectstate.CompResourceAccess, ContractKey: strPtr("surfaceRegistryAccess")},
			{ID: "surface-registry", Kind: projectstate.CompResource},
			{ID: "other-utility", Kind: projectstate.CompUtility, ContractKey: strPtr("otherUtility")},
		},
		Relationships: []projectstate.Relationship{
			{From: "surface-registry-access", To: "surface-registry", Label: "reads"},
		},
	}
	return p
}

func refusalFinding(rule, section string, ordinal int) methodcheck.Finding {
	return methodcheck.Finding{
		RuleID: methodcheck.RuleID(rule), Severity: methodcheck.SeverityError, Message: rule,
		Location: &methodcheck.Location{Ordinal: ordinal, Section: section},
	}
}

func TestWriteRefusalAttributesTPOpObservableToItsArchitectureTwin(t *testing.T) {
	system := projectstate.KindSystem.WireName()
	tpBus := refusalFinding("TP-OP-OBSERVABLE", "serviceContracts.messageBus", 0)
	tpRA := refusalFinding("TP-OP-OBSERVABLE", "serviceContracts.surfaceRegistryAccess", 0)
	cases := []struct {
		name       string
		withSystem bool
		findings   []methodcheck.Finding
		wantTP     string
	}{
		{"utility twin", true, []methodcheck.Finding{tpBus, refusalFinding("SYS-LEAF-UNOBSERVED", "component message-bus", 1)}, system},
		{"resource twin", true, []methodcheck.Finding{tpRA, refusalFinding("SYS-RESOURCE-UNREAD", "component surface-registry", 3)}, system},
		{"tp alone", true, []methodcheck.Finding{tpBus}, ""},
		{"twin on the other utility", true, []methodcheck.Finding{tpBus, refusalFinding("SYS-LEAF-UNOBSERVED", "component other-utility", 4)}, ""},
		{"twin of the wrong kind", true, []methodcheck.Finding{tpBus, refusalFinding("SYS-LEAF-UNOBSERVED", "component surface-registry", 3)}, ""},
		{"resource not related", true, []methodcheck.Finding{tpBus, refusalFinding("SYS-RESOURCE-UNREAD", "component surface-registry", 3)}, ""},
		{"no system", false, []methodcheck.Finding{tpBus, refusalFinding("SYS-LEAF-UNOBSERVED", "component message-bus", 1)}, ""},
		{"ordinal out of range", true, []methodcheck.Finding{tpBus, refusalFinding("SYS-LEAF-UNOBSERVED", "component message-bus", 99)}, ""},
		{"ordinal zero", true, []methodcheck.Finding{tpBus, refusalFinding("SYS-LEAF-UNOBSERVED", "component message-bus", 0)}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := writeRefusal("recordServiceContract", tc.findings, refusalProject(tc.withSystem))
			if len(got.Findings) != len(tc.findings) {
				t.Fatalf("%d findings, want %d", len(got.Findings), len(tc.findings))
			}
			if got.Findings[0].OwnerSlot != tc.wantTP {
				t.Errorf("TP-OP-OBSERVABLE owner = %q, want %q", got.Findings[0].OwnerSlot, tc.wantTP)
			}
			wantTwin := ""
			if tc.wantTP != "" || len(tc.findings) > 1 {
				wantTwin = system
			}
			if len(got.Findings) > 1 && got.Findings[1].OwnerSlot != wantTwin {
				t.Errorf("twin owner = %q, want %q", got.Findings[1].OwnerSlot, wantTwin)
			}
		})
	}
}

func TestRecordRefusalOwnsEveryFindingOfAnArchitectureTwin(t *testing.T) {
	sidecar := filepath.Join(t.TempDir(), "refusals.jsonl")
	s := &Session{RefusalsFile: sidecar}
	s.recordRefusal("recordServiceContract", []methodcheck.Finding{
		refusalFinding("TP-OP-OBSERVABLE", "serviceContracts.messageBus", 0),
		refusalFinding("SYS-LEAF-UNOBSERVED", "component message-bus", 1),
	}, refusalProject(true))
	got := readRefusals(t, sidecar)
	if len(got) != 1 || len(got[0].Findings) != 2 {
		t.Fatalf("sidecar = %+v, want one refusal of two findings", got)
	}
	for _, f := range got[0].Findings {
		if f.OwnerSlot != projectstate.KindSystem.WireName() {
			t.Errorf("finding %s owner = %q, want the System slot", f.RuleID, f.OwnerSlot)
		}
	}
}
