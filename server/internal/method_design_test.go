//go:build methoddesign

package internal_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/appgen"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// TestMethodDesignArtifacts runs the platform Method gate over archistrator's
// OWN committed `.aiarch/state/project.json` — archistrator eats its own dog food
// exactly as a downstream consumer repo would via the generated
// aiarch_arch_test.go.tmpl harness. validate.Check is the all-in-one Method
// validator (methodcheck.Check with the whole-document gate, so the existential
// design gates OBS-E/PRE-E/RUNAS-E/DISC-E/VALUE run too, held as Warnings here by
// the project's own waivers): in this configuration it runs the Method-invariant DESIGN rules over
// the committed JSON (including the C4 deployment DEP-* rules), which are GREEN
// against the published framework-go v0.4.0 that decodes the C4 container model.
//
// The layer rules (TestMethodLayering) and the encapsulation gate
// (TestGeneratedOnlyPublic) already run in the DEFAULT `go test ./...` suite via
// arch_test.go, so CI already covers them.
//
// SCOPE — the design↔code ALIGNMENT + conformance passes are NOW WIRED (framework-go
// v0.4.1). Three mechanisms shipped that closed the previously-open buckets:
//
//  1. StereotypeSuffixNormalizer (NameNormalizer) strips ONE trailing Method
//     stereotype suffix so the design's stereotyped names (WebClient, ReviewEngine,
//     ProjectStateAccess) match the bare code leaves (client/web, engine/review,
//     resourceaccess/projectstate).
//  2. Layer-scoped matching (compKey = name+layer) keeps same-named leaves in
//     different layers distinct — manager/settlement vs engine/settlement no longer
//     collide once both normalize to "settlement".
//  3. Component.buildStatus (planned/external) gives the align rule its
//     not-yet-built mechanism: MCPClient/SchedulerClient/WorkItemAccess are
//     buildStatus=planned (skip missing-pkg; ALIGN-STALE-PLANNED only once code
//     lands) and the three Utilities (Security/Logging/Diagnostics) are
//     buildStatus=external (framework-provided; ALIGN-EXTERNAL-* provenance).
//
// The architect's naming reconciliation (usagelog rename, billing removed from the
// System) plus the buildStatus markers make this gate GREEN: zero alignment Errors.
//
// Build-tagged OUT of the default run: CI can invoke it explicitly via
// `go test -tags methoddesign ./internal/ -run TestMethodDesignArtifacts` against
// the PUBLISHED framework-go v0.4.1.
func TestMethodDesignArtifacts(t *testing.T) {
	root := findRepoRoot(t)
	validate.Check(t, methodcheck.ProjectSpec{
		RepoRoot: root,
		// FULL gate: design rules + layer rules + the design↔code ALIGNMENT +
		// conformance passes. Arch + EncapsulationAllowlist are the same helpers
		// arch_test.go passes to arch.Check / arch.CheckGeneratedSurface.
		Arch:                   appArchSpec(),
		SupportedSurfaces:      appgen.SupportedSurfaces(),
		EncapsulationAllowlist: encapAllowlist(t),
		// StereotypeSuffixNormalizer strips one trailing Method stereotype suffix
		// (access|engine|manager|client) so the design's stereotyped component
		// names (ProjectStateAccess, ReviewEngine) match the bare package leaves
		// (projectstate, review); layer-scoped compKey keeps same-named leaves in
		// different layers distinct. framework-go v0.4.1.
		NameNormalizer: methodcheck.StereotypeSuffixNormalizer,
		// Ruling 8: the rules binding model v2 added are Errors for a new project and Warnings
		// here, under the project's own dated ruleWaivers (the same policy every state-tool
		// enforcement point applies). Warnings are logged and the waiver's expiry is the
		// deadline: once it passes, the rule is an Error again.
		FindingPolicy: ownRuleWaivers(t, root),
	})
}

// ownRuleWaivers is the project's ruleWaivers as a methodcheck finding policy. A finding the
// platform owns is never waived (projectstate.ApplyRuleWaivers): the policy sees only the flattened
// findings, so it re-derives the typed finding behind each one from validate.Run under the gate's own
// options, in the flattening's order (methodcheck, design, then each plan's in contract key order).
func ownRuleWaivers(t *testing.T, root string) func([]methodcheck.Finding) []methodcheck.Finding {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, ".aiarch", "state", "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	proj, ok, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil || !ok {
		t.Fatalf("decode the project: ok=%v err=%v", ok, err)
	}
	r, err := validate.Run(raw, validate.Options{Method: methodcheck.ValidateOptions{SupportedSurfaces: appgen.SupportedSurfaces()}})
	if err != nil {
		t.Fatal(err)
	}
	typed := make([]*testplan.Finding, len(r.Method))
	for i := range r.Plan {
		typed = append(typed, &r.Plan[i])
	}
	for _, c := range slices.Sorted(maps.Keys(r.Plans)) {
		for i := range r.Plans[c] {
			typed = append(typed, &r.Plans[c][i])
		}
	}
	return func(findings []methodcheck.Finding) []methodcheck.Finding {
		if len(findings) != len(typed) {
			t.Fatalf("the gate flattened %d findings, the typed run %d: the waiver policy cannot tell the platform's", len(findings), len(typed))
		}
		// Aligned by identity, not only by count: each typed finding is the one rendered at its position.
		for i, f := range findings {
			if typed[i] == nil {
				continue
			}
			if m := typed[i].ToMethodcheck(); m.RuleID != f.RuleID || m.Message != f.Message {
				t.Fatalf("finding %d is [%s] %q, the typed run's [%s] %q: the flattening order changed", i, f.RuleID, f.Message, m.RuleID, m.Message)
			}
		}
		return projectstate.ApplyRuleWaivers(proj.RuleWaivers, time.Now().UTC(), findings, typed)
	}
}

// findRepoRoot ascends from the current working directory until it finds a
// directory containing `.aiarch/state/project.json` — the repo root. It does
// NOT hardcode a relative "../.." (the test binary's working directory is not
// a stable API) and does NOT use runtime.Caller (which would resolve against
// the source tree at build time, not the checkout being validated).
func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for {
		candidate := filepath.Join(dir, ".aiarch", "state", "project.json")
		if _, err := os.Stat(candidate); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repo root (.aiarch/state/project.json) ascending from %s", dir)
		}
		dir = parent
	}
}
