package main

// run053_test.go replays RUN-053's Cause B. testdata/fresh/run053.project.json is the run's main
// before list-manager's detailed design (todo-list-access and reconciling-engine recorded), and
// run053.contract.list-manager.json is list-manager's contract exactly as its detailed-design agent
// passed it (trace e3ef813e, L95), with ListTodos and GetItemsLeft authored readOnly. The
// agent-reviews-a-list view draws its two alternative clients interleaved (actor→todo-api,
// todo-api→list-manager ListTodos, actor→todo-mcp-tools, …): the second actor call closed the ListTodos
// segment with no call, so ListTodos was derived a write and the authored flag silently overwritten.
// The form then offered ListTodos as no probe, and integration halted on 3 vacuous scenarios.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

const (
	run053Component = "list-manager"
	run053Activity  = "C-list-manager"
)

func run053Session(t *testing.T) *Session {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "run053.project.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := run010Session(t, raw, run053Component)
	s.ActivityID = run053Activity
	return s
}

// run053Contract is list-manager's contract as RUN-053's agent passed it.
func run053Contract(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "run053.contract.list-manager.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// storedReadOnly is the readOnly flag of every operation of the stored contract under key.
func storedReadOnly(t *testing.T, s *Session, key string) map[string]bool {
	t.Helper()
	proj, _, err := s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, op := range proj.ServiceContracts[key].Interface.Operations {
		out[op.Name] = op.ReadOnly
	}
	return out
}

// The contract as authored records with the flags the design's call chain derives: ListTodos reads (its
// every segment calls only RetrieveList / RetrieveItemsLeft), however the view interleaves its two
// alternative clients, and so do the two read ops the agent marked; the six changes stay writes.
func TestRun053ListTodosDerivesReadOnlyAcrossInterleavedClients(t *testing.T) {
	s := run053Session(t)
	if err := s.recordServiceContract(run053Contract(t)); err != nil {
		t.Fatalf("the verbatim contract: %v", err)
	}
	got := storedReadOnly(t, s, "listManager")
	want := map[string]bool{"AddTodo": false, "RewordTodo": false, "RemoveTodo": false, "MarkTodo": false,
		"MarkAllTodos": false, "ClearCompleted": false, "ListTodos": true, "GetItemsLeft": true}
	for op, w := range want {
		if got[op] != w {
			t.Errorf("%s stored readOnly=%v, want %v", op, got[op], w)
		}
	}
}

// An authored readOnly the call chain does not bear out is refused, never silently overwritten: the
// finding names the operation, the use case and node whose segment derived the write, and the call
// (or its absence) that did.
func TestRun053AuthoredReadOnlyAWriteContradictsIsRefused(t *testing.T) {
	s := run053Session(t)
	c := run053Contract(t)
	for _, o := range c["interface"].(map[string]any)["operations"].([]any) {
		if m := o.(map[string]any); m["name"] == "AddTodo" {
			m["readOnly"] = true
		}
	}
	err := s.recordServiceContract(c)
	var conflict *projectstate.ManagerReadOnlyConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("an authored readOnly on a write must be refused with the conflict, got %v", err)
	}
	if conflict.Op != "AddTodo" || conflict.UseCase == "" || conflict.Node == "" || conflict.Cause == "" {
		t.Errorf("the conflict does not locate the derivation: %+v", conflict)
	}
	for _, w := range []string{"AddTodo", conflict.UseCase, "readOnly"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the refusal does not name %q: %s", w, err)
		}
	}
	if _, ok := storedReadOnly(t, s, "listManager")["AddTodo"]; ok {
		t.Error("the refused contract was stored")
	}
}
