package main

// run053_alternation_test.go — review I3 of the RUN-053 fixes. One drawn call naming several ops is an
// alternation, not a sequence (PLAT scenario.InputEv.Alternation): the derivation lays it out one
// stimulus per op, so every alternative but the last opens a Manager segment its next sibling closes at
// once, with no call. That segment is no evidence about the op (testplan's closedBySibling owes it no
// effect), so it must not make a read a write: RUN-053's keep-the-list-current call, redrawn as
// "listTodos(view) | addTodo(…) | …", must leave ListTodos read-only and its authored flag accepted.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// run053AlternationSession is run053Session with keep-the-list-current's two calls into list-manager
// drawn with listTodos as the first alternative of their alternation.
func run053AlternationSession(t *testing.T) *Session {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "run053.project.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	views := doc["slots"].(map[string]any)["5"].(map[string]any)["model"].(map[string]any)["dynamicViews"].([]any)
	redrawn := 0
	for _, v := range views {
		vm := v.(map[string]any)
		if vm["useCaseId"] != "keep-the-list-current" {
			continue
		}
		for _, st := range vm["steps"].([]any) {
			for _, c := range st.(map[string]any)["calls"].([]any) {
				cm := c.(map[string]any)
				if cm["to"] == run053Component && strings.HasPrefix(cm["label"].(string), "addTodo(") {
					cm["label"] = "listTodos(view) | " + cm["label"].(string)
					redrawn++
				}
			}
		}
	}
	if redrawn == 0 {
		t.Fatal("keep-the-list-current draws no addTodo alternation into list-manager: the case proves nothing")
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	s := run010Session(t, out, run053Component)
	s.ActivityID = run053Activity
	return s
}

func TestRun053ANonLastAlternativeIsNoEvidenceOfAWrite(t *testing.T) {
	s := run053AlternationSession(t)
	if err := s.recordServiceContract(run053Contract(t)); err != nil {
		t.Fatalf("the authored readOnly of ListTodos, an alternative its sibling closes, was refused: %v", err)
	}
	got := storedReadOnly(t, s, "listManager")
	if !got["ListTodos"] || !got["GetItemsLeft"] {
		t.Errorf("ListTodos readOnly=%v, GetItemsLeft readOnly=%v; want both read-only", got["ListTodos"], got["GetItemsLeft"])
	}
	for _, op := range []string{"AddTodo", "RewordTodo", "RemoveTodo", "MarkTodo", "MarkAllTodos", "ClearCompleted"} {
		if got[op] {
			t.Errorf("%s derived read-only: the alternation's last-reached alternatives still write", op)
		}
	}
}
