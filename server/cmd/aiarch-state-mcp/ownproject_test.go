package main

// ownproject_test.go — archistrator's own committed state is admitted by the same loaders every
// generator and the write path apply, and holds no Method Error once the project's own rule
// waivers and the gate severity policies are applied. The conformance fixtures prove the
// recorder against the platform's projects; this proves the one project this repository keeps.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	projectmodel "github.com/mixofreality-studio/archistrator-platform/framework-go-projectmodel"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// The unchanged own project is admitted by Tier 1 under the config and module path it is built
// with, and refused under the library defaults: the two documents change the answer. This is what
// lets a contract amendment in this repository go through the recorder at all (under the defaults
// every record is refused for the messageBus constructor whatever it records). A mutant of
// AdmitArtifact that ignores either document fails here.
func TestAdmitTier1_OwnProjectAdmitsUnderItsOwnModuleDocuments(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".aiarch", "state", "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join("..", "..", "appgen.json"))
	if err != nil {
		t.Fatal(err)
	}
	goMod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	local := func(config, mod string) []string {
		t.Helper()
		problems, err := admitArtifact(string(raw), "serviceContract", config, mod)
		if err != nil {
			t.Fatalf("admitArtifact: %v", err)
		}
		var out []string
		for _, p := range problems {
			if p.Severity == review.AdmissionLocal {
				out = append(out, p.Consumer+": "+p.Message)
			}
		}
		return out
	}
	if got := local(string(cfg), string(goMod)); len(got) != 0 {
		t.Errorf("the own project has %d Local Tier 1 problems under its own appgen.json and go.mod:\n%s", len(got), strings.Join(got, "\n"))
	}
	if got := local("", ""); len(got) == 0 {
		t.Error("the own project admits under the library defaults: the module's documents change nothing, so a mutant that drops them passes")
	}
	if got := local("", string(goMod)); len(got) == 0 {
		t.Error("the own project admits without its appgen.json: the config is not what is under test")
	}
	if got := local(string(cfg), ""); len(got) == 0 {
		t.Error("the own project admits without its go.mod: the module path is not what is under test")
	}
}

func TestAdmit_PassesOwnProject(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".aiarch", "state", "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projectmodel.Load(raw); err != nil {
		t.Fatalf("projectmodel.Load refuses the own project:\n%v", err)
	}
	var anyProject projectstate.ProjectID
	proj, _, err := projectstate.DecodeProjectJSON(raw, anyProject)
	if err != nil {
		t.Fatalf("the server codec refuses the own project: %v", err)
	}
	mp, ok, err := methodcheck.DecodeProject(raw)
	if err != nil || !ok {
		t.Fatalf("methodcheck.DecodeProject: ok=%v err=%v", ok, err)
	}
	if _, err := methodcheck.DeriveScenarios(mp); err != nil {
		t.Fatalf("methodcheck.DeriveScenarios: %v", err)
	}
	findings, err := validate.ProjectJSON(raw, validateOptions())
	if err != nil {
		t.Fatal(err)
	}
	if errs := filterErrorFindings(applyGateSeverityPolicies(proj, 0, false, findings)); len(errs) > 0 {
		t.Fatalf("the own project carries %d Method Error(s):\n%s", len(errs), formatFindings(errs))
	}
}

// rederiveOwnReadOnly applies to p every readOnly derivation the recorder applies when a contract is
// recorded: the leaves (Engine, ResourceAccess, Utility) from their names, then each Manager from its
// designed call chain, whose recording also re-derives the machine clients and the browser contracts.
func rederiveOwnReadOnly(p *projectstate.Project) error {
	var managers []string
	for key, sc := range p.ServiceContracts {
		if strings.Contains(sc.Title, "(derived") {
			continue
		}
		markReadOnlyOperations(&sc)
		p.ServiceContracts[key] = sc
	}
	for key, sc := range p.ServiceContracts {
		if strings.EqualFold(sc.Layer, "manager") {
			managers = append(managers, key)
		}
	}
	slices.Sort(managers)
	for _, key := range managers {
		if err := recordManagerContract(p, p.ServiceContracts[key].Component, key, p.ServiceContracts[key]); err != nil {
			return err
		}
	}
	return nil
}

// readOnly is derived, never authored, and stamped only when a contract is recorded, so a contract
// recorded before a derivation changed keeps a stale flag. The own project's recorded flags must
// equal what the recorder derives today; each drifted operation is named.
func TestOwnProject_ReadOnlyFlagsMatchTheRecorderDerivation(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".aiarch", "state", "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	var id projectstate.ProjectID
	recorded, _, err := projectstate.DecodeProjectJSON(raw, id)
	if err != nil {
		t.Fatal(err)
	}
	derived, _, err := projectstate.DecodeProjectJSON(raw, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := rederiveOwnReadOnly(&derived); err != nil {
		t.Fatalf("deriving the readOnly flags: %v", err)
	}
	var drift []string
	for key, want := range derived.ServiceContracts {
		got, ok := recorded.ServiceContracts[key]
		if !ok {
			drift = append(drift, key+": derived but not recorded")
			continue
		}
		recordedOps := map[string]bool{}
		for _, o := range got.Interface.Operations {
			recordedOps[o.Name] = o.ReadOnly
		}
		for _, o := range want.Interface.Operations {
			if r, ok := recordedOps[o.Name]; !ok || r != o.ReadOnly {
				drift = append(drift, fmt.Sprintf("%s.%s: recorded readOnly=%v, derived %v", key, o.Name, r, o.ReadOnly))
			}
		}
	}
	slices.Sort(drift)
	if len(drift) > 0 {
		t.Errorf("%d operation(s) carry a stale readOnly flag; re-record the contract:\n%s", len(drift), strings.Join(drift, "\n"))
	}
}
