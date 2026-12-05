package main

// recordtestplan_expect_test.go — a step's expectation is the closed Expect sum
// ({"kind": returns|fails|succeeds, "model"}): the record verb refuses the old
// {result, errorExpected, errorCode} bag by naming the three kinds, and a recorded plan
// carrying every kind reads back byte-identical.

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// firstStepExpect returns the expect object of the first step of the first binding of plan that
// has one, as a pointer into the decoded plan.
func firstStepExpect(t *testing.T, plan map[string]any) map[string]any {
	t.Helper()
	bindings, _ := plan["bindings"].([]any)
	for _, b := range bindings {
		bm, _ := b.(map[string]any)
		steps, _ := bm["steps"].([]any)
		for _, s := range steps {
			sm, _ := s.(map[string]any)
			if _, ok := sm["expect"].(map[string]any); ok {
				return sm
			}
		}
	}
	t.Fatal("the plan has no step")
	return nil
}

// TestRecordTestPlan_StringResultRefusedNamingKinds: a plan whose step expects a bare
// "result" string is refused, and the refusal names the three kinds a step may expect.
func TestRecordTestPlan_StringResultRefusedNamingKinds(t *testing.T) {
	path, raw := copyCommittedProject(t)
	var plan map[string]any
	if err := json.Unmarshal(committedPlan(t, raw, "autoscalerEngine"), &plan); err != nil {
		t.Fatal(err)
	}
	firstStepExpect(t, plan)["expect"] = map[string]any{"result": `{"a":1}`, "errorExpected": false, "errorCode": ""}
	rec, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	err = runRecordTestPlan([]string{"--project", path, "--component", "autoscalerEngine", "--record", writeRecord(t, rec)}, &bytes.Buffer{})
	if err == nil {
		t.Fatal(`a plan with "result":"{...}" was recorded`)
	}
	if !strings.Contains(err.Error(), "record does not conform") {
		t.Fatalf("the record was refused for another reason, not its shape: %.400v", err)
	}
	for _, kind := range []string{"returns", "fails", "succeeds"} {
		if !strings.Contains(err.Error(), kind) {
			t.Errorf("the refusal does not name %q: %v", kind, err)
		}
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || !bytes.Equal(got, raw) {
		t.Fatal("a refused record changed the document")
	}
}

// TestRecordTestPlan_ExpectSumRoundTrips: a plan carrying all three expect kinds is recorded,
// read back from the document and decoded, and re-encodes to the byte-identical canonical plan.
func TestRecordTestPlan_ExpectSumRoundTrips(t *testing.T) {
	path, raw := copyCommittedProject(t)
	// billingManager's committed plan carries a returns, a fails and a succeeds expect.
	const component = "billingManager"
	for _, kind := range []string{"returns", "fails", "succeeds"} {
		if !strings.Contains(string(committedPlan(t, raw, component)), `"kind": "`+kind+`"`) {
			t.Fatalf("the committed %s plan has no %s expect", component, kind)
		}
	}
	rec := writeRecord(t, committedPlan(t, raw, component))
	if err := runRecordTestPlan([]string{"--project", path, "--component", component, "--record", rec}, &bytes.Buffer{}); err != nil {
		t.Fatalf("recording %s: %v", component, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var plan projectstate.TestPlanRecord
	if err := json.Unmarshal(committedPlan(t, after, component), &plan); err != nil {
		t.Fatalf("read back: %v", err)
	}
	again, err := json.Marshal(&plan)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := json.Compact(&want, committedPlan(t, after, component)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, want.Bytes()) {
		t.Fatalf("the plan did not round-trip byte-identically:\n got %s\nwant %s", again, want.Bytes())
	}
}
