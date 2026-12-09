package internal_test

// staleforms_memo_test.go — projectstate.StaleForms derives a form per recorded plan, which costs the
// whole derivation (about 9 s on the own project's 33 plans), and the delivery walk asks it again of a
// document that has mostly not changed. Its verdicts are memoized by the document's content (Task 6.12):
// the same document is answered without deriving a form, and a document changed in any byte is judged
// afresh, never served an old verdict. It stops on a cancelled context. And the envelope a plain read
// returns carries no stale plans: a project read through it is refused, not read as current.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-conformance"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

func TestStaleForms_MemoizedByDocumentContent(t *testing.T) {
	raw, err := conformance.Fixture("todomvc")
	if err != nil {
		t.Fatal(err)
	}
	decode := func(t *testing.T, raw []byte) projectstate.Project {
		t.Helper()
		p, _, err := projectstate.DecodeProjectJSON(raw, "")
		if err != nil {
			t.Fatal(err)
		}
		// A version no other test judges, so the first call below is the first of this document.
		p.Version = projectstate.Version(time.Now().UnixNano())
		return p
	}
	// stale is StaleForms over p, and how many forms it derived.
	stale := func(t *testing.T, p projectstate.Project) (map[string]string, int64) {
		t.Helper()
		before := projectstate.StaleFormsDerivations()
		out, err := projectstate.StaleForms(context.Background(), &p, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out, projectstate.StaleFormsDerivations() - before
	}

	p := decode(t, raw)
	plans := recordedPlans(p)
	first, derived := stale(t, p)
	if len(first) != 0 {
		t.Fatalf("the todomvc fixture's plans are current, got stale %v", first)
	}
	if derived != plans {
		t.Fatalf("the first judgment derived %d forms, want one per recorded plan (%d)", derived, plans)
	}
	again, derived := stale(t, p)
	if len(again) != 0 {
		t.Fatalf("asked again, the same document reads stale %v", again)
	}
	if derived != 0 {
		t.Errorf("asked again of the same document, StaleForms derived %d forms: the memo did not answer", derived)
	}

	// The same content with a contract changed under its plan: judged afresh, the plan stale.
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	addParam(t, top, "todoListAccess", "RecordTodo")
	changed, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	q := decode(t, changed)
	q.Version = p.Version
	got, derived := stale(t, q)
	if _, ok := got["todoListAccess"]; !ok || got["todoListAccess"] == "" || derived != plans {
		t.Fatalf("a changed contract must be judged afresh (%d forms derived) and stale its plan, owing the new form's digest; got %v", derived, got)
	}

	// Back to the judged content: current again, from the memo.
	if back, derived := stale(t, p); len(back) != 0 || derived != 0 {
		t.Fatalf("the unchanged document reads stale %v (%d forms derived) after another was judged", back, derived)
	}
}

// recordedPlans is how many plans p records, the acceptance plan among them.
func recordedPlans(p projectstate.Project) int64 {
	n := int64(len(p.PhaseArtifacts.TestPlan))
	if p.PhaseArtifacts.AcceptancePlan != nil {
		n++
	}
	return n
}

// A cancelled context stops a judgment the memo cannot answer.
func TestStaleForms_StopsOnACancelledContext(t *testing.T) {
	raw, err := conformance.Fixture("todomvc")
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	p.Version = projectstate.Version(time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := projectstate.StaleForms(ctx, &p, nil); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("a cancelled judgment must fail, got %v", err)
	}
}

// The plain read's envelope carries no stale plans (they cost every form's derivation); a project read
// through it is refused by StaleForms rather than read as having none stale.
func TestStaleForms_RefusesAProjectReadThroughTheEnvelope(t *testing.T) {
	raw, err := conformance.Fixture("todomvc")
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := projectstate.EncodeProject(p)
	if err != nil {
		t.Fatal(err)
	}
	through, err := env.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projectstate.StaleForms(context.Background(), &through, nil); err == nil || !strings.Contains(err.Error(), "ReadStalePlansOnBranch") {
		t.Fatalf("a project read through the envelope must be refused, got %v", err)
	}
}

// The refusal does not rest on what the envelope happens to carry: a project whose only recorded plan
// is the acceptance plan (whose answers the envelope's plan digests do not hold) is refused too, because
// Decode marks every project it builds as read through the envelope.
func TestStaleForms_RefusesAnAcceptanceOnlyProjectReadThroughTheEnvelope(t *testing.T) {
	raw, err := conformance.Fixture("todomvc")
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.PhaseArtifacts == nil || p.PhaseArtifacts.AcceptancePlan == nil {
		t.Fatal("the todomvc fixture records no acceptance plan")
	}
	p.PhaseArtifacts.TestPlan = nil
	env, err := projectstate.EncodeProject(p)
	if err != nil {
		t.Fatal(err)
	}
	through, err := env.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if !through.ReadThroughEnvelope {
		t.Error("Decode does not mark the project as read through the envelope")
	}
	if _, err := projectstate.StaleForms(context.Background(), &through, nil); err == nil || !strings.Contains(err.Error(), "ReadStalePlansOnBranch") {
		t.Fatalf("an acceptance-only project read through the envelope must be refused, got %v", err)
	}
	// Control: the same document read off the document is judged, not refused.
	if _, err := projectstate.StaleForms(context.Background(), &p, nil); err != nil {
		t.Fatalf("the document itself must be judged: %v", err)
	}
}
