package internal_test

// staleforms_memo_test.go — projectstate.StaleForms derives a form per recorded plan, which costs the
// whole derivation (about 9 s on the own project's 33 plans), and every EncodeProject asks it again. Its
// verdicts are memoized by the document's content (Task 6.12): the same document is answered without
// re-deriving, and a document changed in any byte is judged afresh, never served an old verdict.

import (
	"encoding/json"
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
	stale := func(t *testing.T, p projectstate.Project) (map[string]string, time.Duration) {
		t.Helper()
		start := time.Now()
		out, err := projectstate.StaleForms(&p, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out, time.Since(start)
	}

	p := decode(t, raw)
	first, judged := stale(t, p)
	if len(first) != 0 {
		t.Fatalf("the todomvc fixture's plans are current, got stale %v", first)
	}
	again, memo := stale(t, p)
	if len(again) != 0 {
		t.Fatalf("asked again, the same document reads stale %v", again)
	}
	if memo*4 > judged {
		t.Errorf("asked again of the same document, StaleForms took %v against %v the first time: it re-derived the forms", memo, judged)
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
	got, _ := stale(t, q)
	if _, ok := got["todoListAccess"]; !ok || got["todoListAccess"] == "" {
		t.Fatalf("a changed contract must stale its plan, owing the new form's digest; got %v", got)
	}

	// Back to the judged content: current again.
	if back, _ := stale(t, p); len(back) != 0 {
		t.Fatalf("the unchanged document reads stale %v after another was judged", back)
	}
}
