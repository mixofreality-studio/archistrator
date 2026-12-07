package main

// designremedies_test.go brings the recorded run fixtures (testdata/fresh, the fresh-systems corpus)
// to the S5 design doctrine: every OBS-E finding of the whole-document gate (framework-go/validate's
// existential design gates) is cleared by applying its typed remedy with testplan.ApplyRemedy, the
// first remedy of each finding, round by round, until none is left: the fixpoint gate 3 runs
// (framework-go/testplan gate3_test.go), at most designRemedyRounds rounds.
//
// TestFixtureDesignsAreAtTheirFixpoint is both the migration and its drift gate. Run normally, it
// fails if a fixture still has an OBS-E finding a remedy would clear (the fixture is not migrated).
// Run with AIARCH_MIGRATE_FIXTURES=1, it writes each fixture back with the remedies applied:
//
//	AIARCH_MIGRATE_FIXTURES=1 go test ./cmd/aiarch-state-mcp -run TestFixtureDesignsAreAtTheirFixpoint
//
// Re-running it changes nothing (idempotent). The write-back edits the file as text at the parsed
// positions (spliceJSON): only the members and elements the remedies add or change are written,
// so the fixtures keep their own formatting and escapes. testdata/fresh/README.md lists what it
// changed per fixture. The fixtures whose recorded test plans the remedies would leave stale are
// owed to S6 (s6OwedFixtures), held by TestFixtureDesignsOwedToS6FailOnlyOnStalePlans.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// designRemedyRounds is the most rounds of remedy application a fixture may need, as gate 3.
const designRemedyRounds = 5

// fixtureDesign is a recorded run document the fresh-project tests record over, with the contracts
// and the test plans those tests record onto it (contract key -> testdata file): the fixpoint is
// judged on the document as the tests' records see it, since a contract recorded later changes which
// reads exist, and a recorded plan goes stale when a remedy draws on a path it binds. The plans are
// judged, never written: a plan the remedies leave stale is S6's to convert.
type fixtureDesign struct {
	path       string
	companions map[string]string
	plans      map[string]string
	// stale is, for an S6-owed fixture, every plan binding the remedies leave stale, as
	// "<contract> <scenario>": exactly the TP-STEP findings the migration raises.
	stale []string
}

// migratedFixtures are the fixtures that reach their OBS-E fixpoint: migrated, and held there.
var migratedFixtures = []fixtureDesign{
	{"fresh/run013.project.json", map[string]string{"messageBus": "fresh/run013.contract.message-bus.json"}, nil, nil},
}

// s6OwedFixtures cannot be migrated until S6 converts their test plans: each records old-format test
// plans (step bindings), and the remedies their OBS-E findings need draw reads on the paths those
// plans bind, so the remedied design leaves every such plan stale (TP-STEP: fewer steps bound than
// stimuli projected). S6 turns the plans into fills, which are re-derived from the remedied design;
// then move each fixture to migratedFixtures and run the migration. Until then the gate holds that
// TP-STEP is ALL that stops them: a fixture that converges, or that fails for anything else, fails here.
var s6OwedFixtures = []fixtureDesign{
	// run008's own document carries no plan, but its tests record RUN-008's two plans onto it
	// (freshplankey_test.go), and the remedies leave the change-notice-access one stale.
	{"fresh/run008.project.json", map[string]string{"listRecordAccess": "fresh/run008.contract.list-record-access.json"}, map[string]string{
		"changeNoticeAccess": "fresh/run008.plan.change-notice-access.json",
		"listRecordAccess":   "fresh/run008.plan.list-record-access.json",
	}, []string{"changeNoticeAccess add-a-todo-P1", "listRecordAccess add-a-todo-P1"}},
	{"fresh/run010.project.json", nil, nil, []string{"listAccess find-my-list-still-there-when-i-come-back-P1"}},
	{"fresh/run011.project.json", map[string]string{"todoKeepingManager": "fresh/run011.contract.todo-keeping-manager.json"}, nil, []string{
		"actorIdentityAccess add-a-todo-P1", "actorIdentityAccess add-a-todo-P2",
		"messageBus add-a-todo-P1", "messageBus add-a-todo-P2",
		"todoKeepingManager add-a-todo-P1", "todoKeepingManager add-a-todo-P2",
		"todoListAccess add-a-todo-P1",
	}},
	{"fresh/run016.project.json", map[string]string{"messageBus": "fresh/run016.contract.message-bus.json"}, nil, []string{"messageBus assistant-drives-the-list-through-agent-tooling-P1"}},
}

// readFixture is fx's document, its companion contracts and its plans.
func readFixture(t *testing.T, fx fixtureDesign) ([]byte, map[string][]byte, map[string][]byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", fx.path)) //nolint:gosec // a fixed testdata path
	if err != nil {
		t.Fatal(err)
	}
	read := func(files map[string]string) map[string][]byte {
		out := map[string][]byte{}
		for key, rel := range files {
			c, err := os.ReadFile(filepath.Join("testdata", rel)) //nolint:gosec // a fixed testdata path
			if err != nil {
				t.Fatal(err)
			}
			out[key] = c
		}
		return out
	}
	return raw, read(fx.companions), read(fx.plans)
}

// A companion contract is judged as recordServiceContract stores it: with the layer layerFromSystem
// takes from the System (RUN-011's agent left its Manager contract's layer out).
func TestFixtureCompanionsCarryTheRecordedLayer(t *testing.T) {
	fx := s6OwedFixtures[2]
	raw, companions, _ := readFixture(t, fx)
	if fx.path != "fresh/run011.project.json" {
		t.Fatalf("s6OwedFixtures[2] is %s, not run011", fx.path)
	}
	var agent struct {
		Layer string `json:"layer"`
	}
	if err := json.Unmarshal(companions["todoKeepingManager"], &agent); err != nil {
		t.Fatal(err)
	}
	if agent.Layer != "" {
		t.Fatalf("RUN-011's Manager contract now states layer %q: the test has nothing to stamp", agent.Layer)
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	p, err = withCompanions(p, companions)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.ServiceContracts["todoKeepingManager"].Layer; got != "Manager" {
		t.Fatalf("todoKeepingManager is judged with layer %q, want the recorded Manager", got)
	}
}

// assertNoOBSE fails t unless the construction write gate, over the fixture with its companions and
// plans recorded, refuses nothing for OBS-E: the fixpoint the remedies judge is the one record keeps.
func assertNoOBSE(t *testing.T, raw []byte, companions, plans map[string][]byte) {
	t.Helper()
	p0, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := writeGateKeys(p0, raw, companions, plans)
	if err != nil {
		t.Fatal(err)
	}
	for k := range keys {
		if strings.HasPrefix(k, "[OBS-E]") {
			t.Errorf("the write gate still refuses the migrated fixture: %s", k)
		}
	}
}

// The S6-owed fixtures fail the migration on TP-STEP over their recorded plans, and on nothing else.
func TestFixtureDesignsOwedToS6FailOnlyOnStalePlans(t *testing.T) {
	for _, fx := range s6OwedFixtures {
		t.Run(fx.path, func(t *testing.T) {
			raw, companions, plans := readFixture(t, fx)
			_, _, log, err := migrateDesign(raw, companions, plans)
			for _, l := range log {
				t.Log(l)
			}
			t.Log(err)
			var stale newErrorsError
			if !errors.As(err, &stale) {
				t.Fatalf("%s must fail the migration only on stale plans, got %v (converged? move it to migratedFixtures)", fx.path, err)
			}
			var got []string
			for _, f := range stale.added {
				rest, ok := strings.CutPrefix(f, "[TP-STEP] (")
				if !ok {
					t.Errorf("%s: a remedy raises %s, which is not a stale plan", fx.path, f)
					continue
				}
				_, binding, _ := strings.Cut(rest, ") ")
				binding, _, _ = strings.Cut(binding, ":")
				got = append(got, binding)
			}
			slices.Sort(got)
			if want := slices.Sorted(slices.Values(fx.stale)); !slices.Equal(got, want) {
				t.Errorf("%s: the stale plan bindings are %q, want %q", fx.path, got, want)
			}
		})
	}
}

func TestFixtureDesignsAreAtTheirFixpoint(t *testing.T) {
	write := os.Getenv("AIARCH_MIGRATE_FIXTURES") == "1"
	for _, fx := range migratedFixtures {
		t.Run(fx.path, func(t *testing.T) {
			path := filepath.Join("testdata", fx.path)
			raw, companions, plans := readFixture(t, fx)
			out, outCompanions, log, err := migrateDesign(raw, companions, plans)
			for _, l := range log {
				t.Log(l)
			}
			if err != nil {
				t.Fatalf("%s: %v", fx.path, err)
			}
			if len(log) == 0 {
				assertNoOBSE(t, raw, companions, plans)
				return
			}
			if !write {
				t.Fatalf("%s is not at its design fixpoint: %d remedies would apply; run with AIARCH_MIGRATE_FIXTURES=1", fx.path, len(log))
			}
			if err := os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
			for key, rel := range fx.companions {
				if !bytes.Equal(outCompanions[key], companions[key]) {
					if err := os.WriteFile(filepath.Join("testdata", rel), outCompanions[key], 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

// migrateDesign is raw (and each companion contract) with every OBS-E finding's first remedy applied to
// a fixpoint, and a log of the remedies applied, judged with the companion contracts recorded. It is an
// error when a finding is left after designRemedyRounds rounds, or when the remedied design raises an
// Error the gate did not raise before (a remedy that clears OBS-E by breaking another rule is no
// migration).
func migrateDesign(raw []byte, companions, plans map[string][]byte) ([]byte, map[string][]byte, []string, error) {
	p0, ok, err := methodcheck.DecodeProject(raw)
	if err != nil || !ok {
		return nil, nil, nil, fmt.Errorf("decode: ok=%v %w", ok, err)
	}
	if p0, err = withCompanions(p0, companions); err != nil {
		return nil, nil, nil, err
	}
	if p0, err = withPlans(p0, plans); err != nil {
		return nil, nil, nil, err
	}
	p, log, err := obsFixpoint(p0)
	if err != nil {
		return nil, nil, log, err
	}
	if len(log) == 0 {
		return raw, companions, nil, nil
	}
	target, err := remediedDocument(raw, p0, p, companions)
	if err != nil {
		return nil, nil, log, err
	}
	out, err := spliceJSON(raw, target)
	if err != nil {
		return nil, nil, log, err
	}
	outCompanions := map[string][]byte{}
	for key, c := range companions {
		if reflect.DeepEqual(p.ServiceContracts[key], p0.ServiceContracts[key]) {
			outCompanions[key] = c
			continue
		}
		ct, err := remediedCompanion(c, p0.ServiceContracts[key], p.ServiceContracts[key])
		if err != nil {
			return nil, nil, log, fmt.Errorf("companion %s: %w", key, err)
		}
		if outCompanions[key], err = spliceJSON(c, ct); err != nil {
			return nil, nil, log, fmt.Errorf("companion %s: %w", key, err)
		}
	}
	added, err := newGateErrors(p0, raw, out, companions, outCompanions, plans)
	if err != nil {
		return nil, nil, log, err
	}
	if len(added) > 0 {
		return nil, nil, log, newErrorsError{added: added}
	}
	return out, outCompanions, log, nil
}

// newErrorsError is migrateDesign's refusal of a remedied design that raises Errors the gate did not
// raise before: added holds each one as findingKey renders it ("[RULE] (section) message").
type newErrorsError struct{ added []string }

func (e newErrorsError) Error() string {
	return "the remedied design raises Errors the gate did not raise before:\n  " + strings.Join(e.added, "\n  ")
}

// withPlans is p with each recorded plan filed under its contract key, as the record verb files it.
func withPlans(p methodcheck.Project, plans map[string][]byte) (methodcheck.Project, error) {
	if len(plans) == 0 {
		return p, nil
	}
	pa := methodcheck.PhaseArtifacts{}
	if p.PhaseArtifacts != nil {
		pa = *p.PhaseArtifacts
	}
	pa.TestPlan = maps.Clone(pa.TestPlan)
	if pa.TestPlan == nil {
		pa.TestPlan = map[string]json.RawMessage{}
	}
	for key, raw := range plans {
		rec, err := testplan.DecodePlan(raw)
		if err != nil {
			return p, fmt.Errorf("plan %s: %w", key, err)
		}
		rec.Contract = key
		b, err := json.Marshal(rec)
		if err != nil {
			return p, fmt.Errorf("plan %s: %w", key, err)
		}
		pa.TestPlan[key] = b
	}
	p.PhaseArtifacts = &pa
	return p, nil
}

// withCompanions is p with each companion contract recorded under its key (an agent's interface.ops,
// as RUN-013 wrote it, read as the operations the tests rename it to).
func withCompanions(p methodcheck.Project, companions map[string][]byte) (methodcheck.Project, error) {
	if len(companions) == 0 {
		return p, nil
	}
	p.ServiceContracts = maps.Clone(p.ServiceContracts)
	if p.ServiceContracts == nil {
		p.ServiceContracts = map[string]methodcheck.ServiceContract{}
	}
	for key, raw := range companions {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return p, fmt.Errorf("companion %s: %w", key, err)
		}
		if iface, ok := doc["interface"].(map[string]any); ok {
			if ops, ok := iface["ops"]; ok {
				iface["operations"] = ops
				delete(iface, "ops")
			}
		}
		b, err := json.Marshal(doc)
		if err != nil {
			return p, err
		}
		layer, err := recordedLayer(p, key, b)
		if err != nil {
			return p, fmt.Errorf("companion %s: %w", key, err)
		}
		var sc methodcheck.ServiceContract
		if err := json.Unmarshal(b, &sc); err != nil {
			return p, fmt.Errorf("companion %s: %w", key, err)
		}
		sc.Layer = layer
		p.ServiceContracts[key] = sc
	}
	return p, nil
}

// recordedLayer is the layer recordServiceContract stores on the contract raw filed under key: the
// one layerFromSystem takes from the kind of the System component that owns key.
func recordedLayer(p methodcheck.Project, key string, raw []byte) (string, error) {
	var sys projectstate.System
	if err := json.Unmarshal(p.Slots["5"].Model, &sys); err != nil {
		return "", fmt.Errorf("the System does not decode: %w", err)
	}
	i := slices.IndexFunc(sys.Components, func(c projectstate.Component) bool {
		k, ok := projectstate.ContractKeyFor(c)
		return ok && k == key
	})
	if i < 0 {
		return "", fmt.Errorf("no System component owns contract key %q", key)
	}
	var sc projectstate.ServiceContract
	if err := json.Unmarshal(raw, &sc); err != nil {
		return "", err
	}
	if err := layerFromSystem(sys.Components[i], &sc); err != nil {
		return "", err
	}
	return sc.Layer, nil
}

// newGateErrors is the Errors the construction write gate (writeGate: framework-go/validate, the app's
// cross-artifact rules and the severity policies, over the codec-encoded document) refuses the
// remedied document for and did not refuse the recorded one for, each judged with the companion
// contracts and plans recorded into it as the tests record them.
func newGateErrors(p0 methodcheck.Project, raw, out []byte, companions, outCompanions, plans map[string][]byte) ([]string, error) {
	before, err := writeGateKeys(p0, raw, companions, plans)
	if err != nil {
		return nil, fmt.Errorf("the recorded document: %w", err)
	}
	after, err := writeGateKeys(p0, out, outCompanions, plans)
	if err != nil {
		return nil, fmt.Errorf("the remedied document: %w", err)
	}
	var added []string
	for k := range after {
		if !before[k] {
			added = append(added, k)
		}
	}
	sort.Strings(added)
	return added, nil
}

// writeGateKeys is writeGate's Errors over doc with each companion contract (its layer stamped as
// the record verb stamps it, an agent's interface.ops read as operations) and each plan (filed under
// its contract key) recorded into it, by findingKey.
func writeGateKeys(p0 methodcheck.Project, doc []byte, companions, plans map[string][]byte) (map[string]bool, error) {
	var top map[string]any
	if err := json.Unmarshal(doc, &top); err != nil {
		return nil, err
	}
	if err := recordCompanions(top, p0, companions); err != nil {
		return nil, err
	}
	if err := recordPlans(top, plans); err != nil {
		return nil, err
	}
	mid, err := json.Marshal(top)
	if err != nil {
		return nil, err
	}
	proj, ok, err := projectstate.DecodeProjectJSON(mid, "")
	if err != nil || !ok {
		return nil, fmt.Errorf("the codec does not decode it: ok=%v %w", ok, err)
	}
	enc, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		return nil, err
	}
	errs, err := writeGateErrors(enc, proj)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, f := range errs {
		keys[findingKey(f)] = true
	}
	return keys, nil
}

// recordCompanions files each companion contract into the generic document top as the record verb
// stores it: under its key, its layer stamped (recordedLayer), an agent's interface.ops read as
// operations.
func recordCompanions(top map[string]any, p0 methodcheck.Project, companions map[string][]byte) error {
	contracts, _ := top["serviceContracts"].(map[string]any)
	if contracts == nil {
		contracts = map[string]any{}
		top["serviceContracts"] = contracts
	}
	for key, raw := range companions {
		var c map[string]any
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
		if iface, ok := c["interface"].(map[string]any); ok {
			if ops, ok := iface["ops"]; ok {
				iface["operations"] = ops
				delete(iface, "ops")
			}
		}
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		layer, err := recordedLayer(p0, key, b)
		if err != nil {
			return err
		}
		c["component"], c["layer"] = key, layer
		contracts[key] = c
	}
	return nil
}

// recordPlans files each plan into the generic document top under its contract key.
func recordPlans(top map[string]any, plans map[string][]byte) error {
	if len(plans) == 0 {
		return nil
	}
	pa, _ := top["phaseArtifacts"].(map[string]any)
	if pa == nil {
		pa = map[string]any{}
		top["phaseArtifacts"] = pa
	}
	tp, _ := pa["testPlan"].(map[string]any)
	if tp == nil {
		tp = map[string]any{}
		pa["testPlan"] = tp
	}
	for key, raw := range plans {
		var rec map[string]any
		if err := json.Unmarshal(raw, &rec); err != nil {
			return err
		}
		rec["component"] = key
		tp[key] = rec
	}
	return nil
}

// obsFixpoint applies, round by round, the first remedy of every OBS-E finding (re-judging after each,
// so a finding an earlier remedy cleared gains nothing), until none is left.
func obsFixpoint(p methodcheck.Project) (methodcheck.Project, []string, error) {
	var log []string
	for round := range designRemedyRounds {
		fs := obsFindings(p)
		if len(fs) == 0 {
			return p, log, nil
		}
		for i, f := range fs {
			now := fs
			if i > 0 {
				now = obsFindings(p)
			}
			j := slices.IndexFunc(now, func(g testplan.Finding) bool { return sameFinding(g, f) })
			if j < 0 {
				continue
			}
			r := now[j].Remedies()[0]
			next, err := testplan.ApplyRemedy(p, f.At(), r)
			if err != nil {
				return p, log, fmt.Errorf("round %d: %s %s: remedy %T%+v: %w", round+1, f.Family, f.Code, r, r, err)
			}
			log = append(log, fmt.Sprintf("round %d: %s/%s at %s: %s", round+1, f.Family, f.Code, locusText(f.At()), remedyText(r)))
			p = next
		}
	}
	if left := obsFindings(p); len(left) > 0 {
		var b strings.Builder
		for _, f := range left {
			fmt.Fprintf(&b, "\n  %s/%s at %s: %s", f.Family, f.Code, locusText(f.At()), f.Message())
		}
		return p, log, fmt.Errorf("no fixpoint within %d rounds; left:%s", designRemedyRounds, b.String())
	}
	return p, log, nil
}

// obsFindings is the OBS-E findings of the whole-document gate's design scopes (validate.Run's
// designFindings): the architecture, every contract, and every browser surface's UI design.
func obsFindings(p methodcheck.Project) []testplan.Finding {
	a := testplan.NewAnalysis(p)
	fs := a.Unsatisfiable(testplan.ArchitectureScope{})
	for _, k := range slices.Sorted(maps.Keys(p.ServiceContracts)) {
		fs = append(fs, a.Unsatisfiable(testplan.ContractScope{Contract: k})...)
		if a.BrowserSurface(k) {
			fs = append(fs, a.Unsatisfiable(testplan.UIDesignScope{Surface: k})...)
		}
	}
	var out []testplan.Finding
	for _, f := range testplan.Merge(fs) {
		if f.Family == testplan.OBSE {
			out = append(out, f)
		}
	}
	return out
}

func sameFinding(a, b testplan.Finding) bool {
	return a.Family == b.Family && a.Code == b.Code && reflect.DeepEqual(a.At(), b.At())
}

func locusText(l testplan.Locus) string {
	return strings.TrimPrefix(fmt.Sprintf("%T%+v", l, l), "testplan.")
}

// ---- the remedied document ----

// remediedDocument is raw, decoded generically, with what the remedies changed between p0 and p: each
// slot model they edited (ApplyRemedy edits a slot generically, so its model is the whole slot), and
// each contract operation they added or whose readOnly, blocking, result or params they changed (the
// methodcheck mirror of a contract is partial, so only those are carried over, onto the full contract).
// A change the write-back does not carry (a UI design, a contract's $defs) is an error.
func remediedDocument(raw []byte, p0, p methodcheck.Project, companions map[string][]byte) (any, error) {
	doc, err := decodeGeneric(raw)
	if err != nil {
		return nil, err
	}
	top, _ := doc.(map[string]any)
	if top == nil {
		return nil, fmt.Errorf("the document is not an object")
	}
	if !reflect.DeepEqual(uiDesignsOf(p0), uiDesignsOf(p)) {
		return nil, fmt.Errorf("a remedy changed a UI design, which the write-back does not carry")
	}
	slots, _ := top["slots"].(map[string]any)
	for k, s := range p.Slots {
		if bytes.Equal(s.Model, p0.Slots[k].Model) {
			continue
		}
		m, err := decodeGeneric(s.Model)
		if err != nil {
			return nil, err
		}
		slot, _ := slots[k].(map[string]any)
		if slot == nil {
			return nil, fmt.Errorf("slot %s is not in the document", k)
		}
		slot["model"] = m
	}
	contracts, _ := top["serviceContracts"].(map[string]any)
	for k, c := range p.ServiceContracts {
		c0 := p0.ServiceContracts[k]
		if _, companion := companions[k]; companion || reflect.DeepEqual(c, c0) {
			continue
		}
		full, _ := contracts[k].(map[string]any)
		if err := carryContract(full, c0, c); err != nil {
			return nil, fmt.Errorf("contract %s: %w", k, err)
		}
	}
	return doc, nil
}

// remediedCompanion is a companion contract file, decoded generically, with what the remedies changed
// in its contract carried over (onto interface.ops when the agent wrote that key, as RUN-013 did).
func remediedCompanion(raw []byte, c0, c methodcheck.ServiceContract) (any, error) {
	doc, err := decodeGeneric(raw)
	if err != nil {
		return nil, err
	}
	full, _ := doc.(map[string]any)
	return doc, carryContract(full, c0, c)
}

// carryContract sets on the wire contract full each operation the remedies added to c0 (appended, in
// the wire's member order) and what they changed on an existing one. A change to $defs is not carried.
func carryContract(full map[string]any, c0, c methodcheck.ServiceContract) error {
	if !reflect.DeepEqual(c.Defs, c0.Defs) {
		return fmt.Errorf("a remedy changed the $defs, which the write-back does not carry")
	}
	iface, _ := full["interface"].(map[string]any)
	if iface == nil {
		return fmt.Errorf("no interface")
	}
	opsKey := "operations"
	if _, ok := iface["ops"]; ok {
		opsKey = "ops"
	}
	ops, _ := iface[opsKey].([]any)
	for _, op := range c.Interface.Operations {
		i := slices.IndexFunc(c0.Interface.Operations, func(o methodcheck.ContractOperation) bool { return o.Name == op.Name })
		if i < 0 {
			added, err := wireOperation(op)
			if err != nil {
				return err
			}
			ops = append(ops, added)
			continue
		}
		if reflect.DeepEqual(op, c0.Interface.Operations[i]) {
			continue
		}
		j := slices.IndexFunc(ops, func(o any) bool { m, _ := o.(map[string]any); return m["name"] == op.Name })
		if j < 0 {
			return fmt.Errorf("op %s is not on the wire", op.Name)
		}
		if err := carryOperation(ops[j].(map[string]any), c0.Interface.Operations[i], op); err != nil {
			return fmt.Errorf("op %s: %w", op.Name, err)
		}
	}
	iface[opsKey] = ops
	return nil
}

func uiDesignsOf(p methodcheck.Project) any {
	if p.PhaseArtifacts == nil {
		return nil
	}
	return p.PhaseArtifacts.UIDesign
}

// wireOperation is op as a contract on the wire writes one, in the wire's member order.
func wireOperation(op methodcheck.ContractOperation) (json.RawMessage, error) {
	type param struct {
		Name   string          `json:"name"`
		Schema json.RawMessage `json:"schema"`
	}
	type wire struct {
		Name     string          `json:"name"`
		Params   []param         `json:"params"`
		Result   json.RawMessage `json:"result,omitempty"`
		Error    bool            `json:"error"`
		ReadOnly bool            `json:"readOnly,omitempty"`
		Blocking bool            `json:"blocking,omitempty"`
	}
	w := wire{Name: op.Name, Params: []param{}, Result: op.Result, Error: op.Error, ReadOnly: op.ReadOnly, Blocking: op.Blocking}
	for _, p := range op.Params {
		if p.Pointer {
			return nil, fmt.Errorf("op %s: a pointer param is not carried", op.Name)
		}
		w.Params = append(w.Params, param{Name: p.Name, Schema: p.Schema})
	}
	return json.Marshal(w)
}

// carryOperation sets on the wire op m what changed from was to now.
func carryOperation(m map[string]any, was, now methodcheck.ContractOperation) error {
	if was.Name != now.Name || was.Error != now.Error || len(was.Params) != len(now.Params) {
		return fmt.Errorf("a remedy changed what the write-back does not carry")
	}
	if was.ReadOnly != now.ReadOnly {
		m["readOnly"] = now.ReadOnly
	}
	if was.Blocking != now.Blocking {
		m["blocking"] = now.Blocking
	}
	if !bytes.Equal(was.Result, now.Result) {
		v, err := decodeGeneric(now.Result)
		if err != nil {
			return err
		}
		m["result"] = v
	}
	for i := range now.Params {
		if bytes.Equal(was.Params[i].Schema, now.Params[i].Schema) {
			continue
		}
		v, err := decodeGeneric(now.Params[i].Schema)
		if err != nil {
			return err
		}
		ps, _ := m["params"].([]any)
		pm, _ := ps[i].(map[string]any)
		if pm == nil || pm["name"] != now.Params[i].Name {
			return fmt.Errorf("param %s is not where the mirror has it", now.Params[i].Name)
		}
		pm["schema"] = v
	}
	return nil
}

func decodeGeneric(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// ---- the text-preserving write-back ----

// jsonSpan is one value of a parsed JSON text: its [start, end) offsets, and its members (an object,
// in text order) or elements (an array).
type jsonSpan struct {
	start, end int
	keys       []string
	members    map[string]*jsonSpan
	elems      []*jsonSpan
	isObj      bool
	isArr      bool
}

// parseSpans parses text keeping every value's offsets.
func parseSpans(text []byte) (*jsonSpan, error) {
	p := spanParser{s: text}
	v, err := p.value()
	if err != nil {
		return nil, err
	}
	return v, nil
}

type spanParser struct {
	s []byte
	i int
}

func (p *spanParser) skip() {
	for p.i < len(p.s) && strings.IndexByte(" \t\r\n", p.s[p.i]) >= 0 {
		p.i++
	}
}

func (p *spanParser) value() (*jsonSpan, error) {
	p.skip()
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("unexpected end of JSON")
	}
	switch p.s[p.i] {
	case '{':
		return p.object()
	case '[':
		return p.array()
	}
	start := p.i
	dec := json.NewDecoder(bytes.NewReader(p.s[p.i:]))
	var x json.RawMessage
	if err := dec.Decode(&x); err != nil {
		return nil, err
	}
	p.i += int(dec.InputOffset())
	return &jsonSpan{start: start, end: p.i}, nil
}

// close consumes the separator after a member or element: true at the closing byte, false at a comma.
func (p *spanParser) close(closing byte) (bool, error) {
	p.skip()
	switch p.s[p.i] {
	case closing:
		p.i++
		return true, nil
	case ',':
		p.i++
		return false, nil
	}
	return false, fmt.Errorf("expected ',' or %q at %d", closing, p.i)
}

func (p *spanParser) object() (*jsonSpan, error) {
	v := &jsonSpan{start: p.i, isObj: true, members: map[string]*jsonSpan{}}
	p.i++
	p.skip()
	if p.s[p.i] == '}' {
		p.i++
		v.end = p.i
		return v, nil
	}
	for {
		k, err := p.value()
		if err != nil {
			return nil, err
		}
		var key string
		if err := json.Unmarshal(p.s[k.start:k.end], &key); err != nil {
			return nil, err
		}
		p.skip()
		if p.s[p.i] != ':' {
			return nil, fmt.Errorf("expected ':' at %d", p.i)
		}
		p.i++
		m, err := p.value()
		if err != nil {
			return nil, err
		}
		v.keys = append(v.keys, key)
		v.members[key] = m
		done, err := p.close('}')
		if err != nil {
			return nil, err
		}
		if done {
			v.end = p.i
			return v, nil
		}
	}
}

func (p *spanParser) array() (*jsonSpan, error) {
	v := &jsonSpan{start: p.i, isArr: true}
	p.i++
	p.skip()
	if p.s[p.i] == ']' {
		p.i++
		v.end = p.i
		return v, nil
	}
	for {
		e, err := p.value()
		if err != nil {
			return nil, err
		}
		v.elems = append(v.elems, e)
		done, err := p.close(']')
		if err != nil {
			return nil, err
		}
		if done {
			v.end = p.i
			return v, nil
		}
	}
}

// textEdit replaces text[start:end] with repl.
type textEdit struct {
	start, end int
	repl       string
}

// spliceJSON is text with the differences between it and target written in place: a changed scalar is
// replaced, an added member is appended to its object, an added array element is inserted where it
// falls among the unchanged ones. Nothing else is rewritten. A removal is an error (no remedy removes).
func spliceJSON(text []byte, target any) ([]byte, error) {
	root, err := parseSpans(text)
	if err != nil {
		return nil, err
	}
	orig, err := decodeGeneric(text)
	if err != nil {
		return nil, err
	}
	var edits []textEdit
	if err := diffSpan(text, root, orig, target, &edits); err != nil {
		return nil, err
	}
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	out := slices.Clone(text)
	for _, e := range edits {
		out = append(out[:e.start:e.start], append([]byte(e.repl), out[e.end:]...)...)
	}
	if _, err := decodeGeneric(out); err != nil {
		return nil, fmt.Errorf("the write-back is not JSON: %w", err)
	}
	return out, nil
}

// diffSpan appends to edits what turns the text of sp (whose value is was) into now.
func diffSpan(text []byte, sp *jsonSpan, was, now any, edits *[]textEdit) error {
	if equalValue(was, now) {
		return nil
	}
	wm, wok := was.(map[string]any)
	nm, nok := now.(map[string]any)
	if wok && nok && sp.isObj {
		return diffObject(text, sp, wm, nm, edits)
	}
	wa, wok := was.([]any)
	na, nok := now.([]any)
	if wok && nok && sp.isArr {
		return diffArray(text, sp, wa, na, edits)
	}
	if _, isMap := now.(map[string]any); sp.isObj || sp.isArr || isMap || nok {
		return fmt.Errorf("a value changed shape")
	}
	*edits = append(*edits, textEdit{sp.start, sp.end, render(now, indentOf(text, sp.start), "  ", nil)})
	return nil
}

// equalValue is was == now, now possibly a json.RawMessage.
func equalValue(was, now any) bool {
	if raw, ok := now.(json.RawMessage); ok {
		v, err := decodeGeneric(raw)
		return err == nil && reflect.DeepEqual(was, v)
	}
	return reflect.DeepEqual(was, now)
}

// diffObject recurses into the members both have and appends the members only now has.
func diffObject(text []byte, sp *jsonSpan, was, now map[string]any, edits *[]textEdit) error {
	for _, k := range sp.keys {
		v, ok := now[k]
		if !ok {
			return fmt.Errorf("member %q removed", k)
		}
		if err := diffSpan(text, sp.members[k], was[k], v, edits); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	var added []string
	for k := range now {
		if _, ok := was[k]; !ok {
			added = append(added, k)
		}
	}
	if len(added) == 0 {
		return nil
	}
	sort.Strings(added)
	if len(sp.keys) == 0 {
		return fmt.Errorf("a member added to an empty object is not carried")
	}
	last := sp.members[sp.keys[len(sp.keys)-1]]
	ind := indentOf(text, keyStart(text, last.start))
	var b strings.Builder
	for _, k := range added {
		kj, _ := json.Marshal(k)
		fmt.Fprintf(&b, ",\n%s%s: %s", ind, kj, render(now[k], ind, unitOf(text, sp), nil))
	}
	*edits = append(*edits, textEdit{last.end, last.end, b.String()})
	return nil
}

// diffArray aligns now against was (an element of now that is not the next of was, by equalJSON, is
// inserted there), recursing into the aligned pairs.
func diffArray(text []byte, sp *jsonSpan, was, now []any, edits *[]textEdit) error {
	if len(now) < len(was) {
		return fmt.Errorf("array shrank from %d to %d", len(was), len(now))
	}
	if len(was) == 0 {
		return fmt.Errorf("an element added to an empty array is not carried")
	}
	inserts := len(now) - len(was)
	ind := indentOf(text, sp.elems[0].start)
	order := memberOrder(sp.elems[0])
	i := 0
	for j := range now {
		if i < len(was) && (inserts == 0 || equalJSON(was[i], now[j])) {
			if err := diffSpan(text, sp.elems[i], was[i], now[j], edits); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
			i++
			continue
		}
		if inserts == 0 {
			return fmt.Errorf("array elements do not align")
		}
		inserts--
		el := render(now[j], ind, unitOf(text, sp), order)
		if i < len(was) {
			at := sp.elems[i].start
			*edits = append(*edits, textEdit{at, at, el + ",\n" + ind})
		} else {
			at := sp.elems[len(was)-1].end
			*edits = append(*edits, textEdit{at, at, ",\n" + ind + el})
		}
	}
	return nil
}

// equalJSON reports whether b is the element a became: equal, or an object with a's identity (its
// "id" or "name"), which the remedies edit in place but never add twice.
func equalJSON(a, b any) bool {
	if raw, ok := b.(json.RawMessage); ok {
		v, err := decodeGeneric(raw)
		if err != nil {
			return false
		}
		b = v
	}
	if reflect.DeepEqual(a, b) {
		return true
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok {
		return false
	}
	for _, k := range []string{"id", "name"} {
		if av, ok := am[k].(string); ok && av != "" {
			return av == bm[k]
		}
	}
	return false
}

// memberOrder is the text order of an object element's members, the order a new sibling is written in.
func memberOrder(sp *jsonSpan) []string {
	if sp == nil || !sp.isObj {
		return nil
	}
	return sp.keys
}

// keyStart is the offset of the key a member value at valueStart belongs to (the quote before it).
func keyStart(text []byte, valueStart int) int {
	i := bytes.LastIndexByte(text[:valueStart], ':')
	j := bytes.LastIndexByte(text[:i], '"')
	return bytes.LastIndexByte(text[:j], '"')
}

// indentOf is the whitespace that leads the line holding offset at.
func indentOf(text []byte, at int) string {
	ls := bytes.LastIndexByte(text[:at], '\n') + 1
	n := ls
	for n < at && (text[n] == ' ' || text[n] == '\t') {
		n++
	}
	return string(text[ls:n])
}

// unitOf is one indentation step of the text around the composite sp: its first member's or element's
// indent less its own line's.
func unitOf(text []byte, sp *jsonSpan) string {
	var first int
	switch {
	case sp.isObj && len(sp.keys) > 0:
		first = keyStart(text, sp.members[sp.keys[0]].start)
	case sp.isArr && len(sp.elems) > 0:
		first = sp.elems[0].start
	default:
		return "  "
	}
	inner, outer := indentOf(text, first), indentOf(text, sp.start)
	if u := strings.TrimPrefix(inner, outer); u != "" && u != inner {
		return u
	}
	return "  "
}

// render writes v as the text around it does: indented one unit per level from ind, an object's members
// in order (then the rest sorted), a json.RawMessage in its own member order.
func render(v any, ind, unit string, order []string) string {
	if raw, ok := v.(json.RawMessage); ok {
		var b bytes.Buffer
		if err := json.Indent(&b, raw, ind, unit); err == nil {
			return b.String()
		}
	}
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			return "{}"
		}
		keys := orderedKeys(x, order)
		var b strings.Builder
		b.WriteString("{\n")
		for i, k := range keys {
			kj, _ := json.Marshal(k)
			fmt.Fprintf(&b, "%s%s%s: %s", ind, unit, kj, render(x[k], ind+unit, unit, nil))
			if i < len(keys)-1 {
				b.WriteString(",")
			}
			b.WriteString("\n")
		}
		b.WriteString(ind + "}")
		return b.String()
	case []any:
		if len(x) == 0 {
			return "[]"
		}
		var b strings.Builder
		b.WriteString("[\n")
		for i, e := range x {
			b.WriteString(ind + unit + render(e, ind+unit, unit, nil))
			if i < len(x)-1 {
				b.WriteString(",")
			}
			b.WriteString("\n")
		}
		b.WriteString(ind + "]")
		return b.String()
	}
	out, _ := json.Marshal(v)
	return string(out)
}

func orderedKeys(m map[string]any, order []string) []string {
	var keys []string
	for _, k := range order {
		if _, ok := m[k]; ok {
			keys = append(keys, k)
		}
	}
	var rest []string
	for k := range m {
		if !slices.Contains(keys, k) {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// The write-back touches only what changed: an element inserted among its unchanged siblings in their
// member order, a member appended, an edited object matched by its id; the escapes and layout of the
// rest are kept byte for byte.
func TestSpliceJSON_WritesOnlyTheChange(t *testing.T) {
	text := "{\n  \"label\": \"a \\u003c b\",\n  \"calls\": [\n    {\n      \"to\": \"x\",\n      \"from\": \"m\"\n    },\n    {\n      \"to\": \"y\",\n      \"from\": \"m\"\n    }\n  ],\n  \"ops\": [\n    {\n      \"name\": \"Get\"\n    }\n  ]\n}"
	target, err := decodeGeneric([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	top := target.(map[string]any)
	calls := top["calls"].([]any)
	top["calls"] = []any{calls[0], map[string]any{"from": "m", "to": "r"}, calls[1]}
	top["ops"].([]any)[0].(map[string]any)["readOnly"] = true
	top["ops"] = append(top["ops"].([]any), json.RawMessage(`{"name":"Read","params":[]}`))
	out, err := spliceJSON([]byte(text), target)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"label\": \"a \\u003c b\",\n  \"calls\": [\n    {\n      \"to\": \"x\",\n      \"from\": \"m\"\n    },\n    {\n      \"to\": \"r\",\n      \"from\": \"m\"\n    },\n    {\n      \"to\": \"y\",\n      \"from\": \"m\"\n    }\n  ],\n  \"ops\": [\n    {\n      \"name\": \"Get\",\n      \"readOnly\": true\n    },\n    {\n      \"name\": \"Read\",\n      \"params\": []\n    }\n  ]\n}"
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}
