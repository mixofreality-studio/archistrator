package internal_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// The plan-blocker workflow tests put REAL design findings on the reporting activity's branch: the
// Manager re-admits every report over the branch document (projectstate.AdmitPlanBlocker), so a report
// naming a finding the gates do not raise is refused. Each mutation below raises one owner's finding
// in the todomvc conformance fixture.

// contractOps is the operations of a fixture contract.
func contractOps(top map[string]any, contract string) []any {
	return top["serviceContracts"].(map[string]any)[contract].(map[string]any)["interface"].(map[string]any)["operations"].([]any)
}

// pbBlockingRecall declares todoListAccess's one read blocking, so its writes have no non-blocking
// reader: an OBS-E its own detailed design owns.
func pbBlockingRecall(top map[string]any) {
	for _, op := range contractOps(top, "todoListAccess") {
		if o := op.(map[string]any); o["readOnly"] == true {
			o["blocking"] = true
		}
	}
}

// pbBlockingBus declares the bus's reads blocking: an OBS-E the bus's detailed design owns, which
// list-manager (it calls the bus) may report.
func pbBlockingBus(top map[string]any) {
	for _, op := range contractOps(top, "messageBus") {
		if o := op.(map[string]any); o["readOnly"] == true {
			o["blocking"] = true
		}
	}
}

// pbRecursiveDef gives todoListAccess's RecallList a recursive parameter schema, which no hole schema
// can inline: a VALUE finding the platform owns.
func pbRecursiveDef(top map[string]any) {
	sc := top["serviceContracts"].(map[string]any)["todoListAccess"].(map[string]any)
	sc["$defs"].(map[string]any)["Chain"] = map[string]any{
		"type": "object", "properties": map[string]any{"next": map[string]any{"$ref": "#/$defs/Chain"}},
		"additionalProperties": false,
	}
	for _, op := range contractOps(top, "todoListAccess") {
		if o := op.(map[string]any); o["name"] == "RecallList" {
			o["params"].([]any)[0].(map[string]any)["schema"] = map[string]any{"$ref": "#/$defs/Chain"}
		}
	}
}

// pbDoc is the fixture, with no activity run yet (unexecutedTodomvc), with mutate applied, as bytes.
func pbDoc(t *testing.T, mutate func(map[string]any)) []byte {
	t.Helper()
	raw := unexecutedTodomvc(t)
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	mutate(top)
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// pbRef is the reference of the first in-scope Error finding of componentID's plan the mutated fixture
// raises with owner matching want, failing when there is none (the case would prove nothing).
func pbRef(t *testing.T, mutate func(map[string]any), componentID string, want func(testplan.Owner) bool) string {
	t.Helper()
	doc := pbDoc(t, mutate)
	p, _, err := projectstate.DecodeProjectJSON(doc, "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := validate.Run(doc, validate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, c := range projectstate.BlockerCandidates(&p, componentID, r.Plan) {
		if c.IsError && c.InScope && want(c.Owner) {
			return c.Ref
		}
		refs = append(refs, c.Ref)
	}
	t.Fatalf("the mutated fixture raises no in-scope finding of the wanted owner for %s; it raises %v", componentID, refs)
	return ""
}

// branchRepo is the variance repo with activity's branch holding the fixture mutated by mutate and the
// testingState given (the venue's check runs and the reports the verbs filed).
func branchRepo(t *testing.T, activity string, mutate func(map[string]any), testingState map[string]any) string {
	t.Helper()
	return repoWith(t, activity, noMutation, mutate, testingState)
}

// committedRepo is branchRepo with the mutation committed on main as well: the defect is the
// committed artifact's, not an edit on the reporting branch.
func committedRepo(t *testing.T, activity string, mutate func(map[string]any), testingState map[string]any) string {
	t.Helper()
	return repoWith(t, activity, mutate, mutate, testingState)
}

// repoWith is the variance repo whose main holds the fixture mutated by onMain and whose activity branch
// holds it mutated by onBranch, with testingState.
func repoWith(t *testing.T, activity string, onMain, onBranch func(map[string]any), testingState map[string]any) string {
	t.Helper()
	url := mainRepo(t, onMain)
	dir := strings.TrimPrefix(url, "file://")
	path := filepath.Join(dir, ".aiarch", "state", "project.json")
	var top map[string]any
	if err := json.Unmarshal(pbDoc(t, onBranch), &top); err != nil {
		t.Fatal(err)
	}
	top["testingState"] = testingState
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=seed", "-c", "user.email=seed@aiarch.local"}, args...)...)
		cmd.Dir = dir
		if o, gerr := cmd.CombinedOutput(); gerr != nil {
			t.Fatalf("git %v: %v\n%s", args, gerr, o)
		}
	}
	git("checkout", "-q", "main")
	git("checkout", "-q", "-b", "activity/"+activity)
	if err := os.WriteFile(path, out, 0o644); err != nil { //nolint:gosec // a repo file
		t.Fatal(err)
	}
	git("commit", "-q", "-am", "the venue's runs and the verbs' reports")
	git("checkout", "-q", "checkout")
	return url
}

// pbProseLabel relabels the calls into list-manager in the add-a-todo view as prose, which names no
// operation: a DISC-E the architecture owns, in a use case todo-list-access takes part in.
func pbProseLabel(top map[string]any) {
	sys := top["slots"].(map[string]any)["5"].(map[string]any)["model"].(map[string]any)
	for _, v := range sys["dynamicViews"].([]any) {
		view := v.(map[string]any)
		if view["useCaseId"] != "add-a-todo" {
			continue
		}
		for _, st := range view["steps"].([]any) {
			for _, c := range st.(map[string]any)["calls"].([]any) {
				if call := c.(map[string]any); call["to"] == "list-manager" {
					call["label"] = "hands the new todo over to be kept"
				}
			}
		}
	}
}

// noMutation leaves the fixture as it is.
func noMutation(map[string]any) {}

// isOwner is a predicate on an owner's variant.
func isOwnDesign(o testplan.Owner) bool {
	d, ok := o.(testplan.DetailedDesign)
	return ok && d.Component == "todoListAccess"
}

func isBusDesign(o testplan.Owner) bool {
	d, ok := o.(testplan.DetailedDesign)
	return ok && d.Component == "messageBus"
}

func isPlatform(o testplan.Owner) bool {
	_, ok := o.(testplan.Platform)
	return ok
}

func isArchitecture(o testplan.Owner) bool {
	_, ok := o.(testplan.Architecture)
	return ok
}

// currentPlans is mutate followed by every recorded plan's formDigest set to the form the mutated
// document derives: the plans stand for the ones the stp would file for the mutated design, so the
// walk does not restage them as stale (its stale-plan restage reads the digest).
//
// THE DIGEST IS FORGED: only formDigest is re-stamped, and the fills are left as they were. A plan
// that fills an older form is stale by its holes too, so testplan.Check over the result would report
// VALUE/shape findings (a missing or mistyped fill) at every hole the mutated form adds. The fixture
// is fit only for a walk that reads staleness through the digest, never for a plan gate.
func currentPlans(t *testing.T, mutate func(map[string]any)) func(map[string]any) {
	return func(top map[string]any) {
		mutate(top)
		raw, err := json.Marshal(top)
		if err != nil {
			t.Fatal(err)
		}
		p, _, err := methodcheck.DecodeProject(raw)
		if err != nil {
			t.Fatal(err)
		}
		pa, _ := top["phaseArtifacts"].(map[string]any)
		plans, _ := pa["testPlan"].(map[string]any)
		for key, plan := range plans {
			if form, err := testplan.Form(p, key); err == nil {
				plan.(map[string]any)["formDigest"] = form.Digest
			}
		}
	}
}
