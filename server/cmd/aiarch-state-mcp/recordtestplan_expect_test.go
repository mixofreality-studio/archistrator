package main

// recordtestplan_expect_test.go — a step's expectation is a fill of its expect hole, one of the
// closed outcome kinds ({"kind": returns|fails|succeeds, "model"}): the writer refuses the old
// {result, errorExpected, errorCode} bag at its hole, naming the {"kind","model"} envelope a fill is,
// and a recorded plan carrying every kind reads back byte-identical.

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// firstExpectHole returns the id of the first (in id order) step expect hole the plan answers.
func firstExpectHole(t *testing.T, plan map[string]any) string {
	t.Helper()
	holes, _ := plan["holes"].(map[string]any)
	ids := make([]string, 0, len(holes))
	for id := range holes {
		if strings.HasSuffix(id, "/expect") && strings.Count(id, "/") == 2 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		t.Fatal("the plan answers no step expect hole")
	}
	return ids[0]
}

// TestRecordTestPlan_StringResultRefusedNamingKinds: a plan whose step expects a bare "result" string
// is refused as VALUE/shape at that expect hole, and the refusal names the {"kind","model"} envelope a
// fill must be (the codec's refusal of an undecodable fill: the kinds the hole takes are the form's).
func TestRecordTestPlan_StringResultRefusedNamingKinds(t *testing.T) {
	path, raw := copyCommittedProject(t)
	var plan map[string]any
	if err := json.Unmarshal(committedPlan(t, raw, "autoscalerEngine"), &plan); err != nil {
		t.Fatal(err)
	}
	hole := firstExpectHole(t, plan)
	plan["holes"].(map[string]any)[hole] = map[string]any{"result": `{"a":1}`, "errorExpected": false, "errorCode": ""}
	rec, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	err = runRecordTestPlan([]string{"--project", path, "--component", "autoscalerEngine", "--record", writeRecord(t, rec)}, &bytes.Buffer{})
	if err == nil {
		t.Fatal(`a plan with "result":"{...}" was recorded`)
	}
	if !strings.Contains(err.Error(), "VALUE/shape") {
		t.Fatalf("the record was refused for another reason, not its shape: %.400v", err)
	}
	for _, want := range []string{"hole " + hole, `{"kind", "model"} envelope`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || !bytes.Equal(got, raw) {
		t.Fatal("a refused record changed the document")
	}
}

// TestRecordTestPlan_ExpectSumRoundTrips: plans carrying every expect kind between them are recorded,
// each read back from the document and decoded, and re-encoded to the byte-identical canonical plan.
func TestRecordTestPlan_ExpectSumRoundTrips(t *testing.T) {
	path, raw := copyTodomvcProject(t)
	// Between them, the todomvc fixture's listManager plan (a returns and a fails expect) and its
	// messageBus plan (a succeeds expect) carry every expect kind. The own project's converted plans that
	// carry fails or succeeds leave holes unfilled, which a plan write refuses (no waiver applies to it).
	components := []string{"listManager", "messageBus"}
	for _, kind := range []string{"returns", "fails", "succeeds"} {
		if !slices.ContainsFunc(components, func(c string) bool {
			return strings.Contains(string(committedPlan(t, raw, c)), `"kind": "`+kind+`"`)
		}) {
			t.Fatalf("no committed plan of %v has a %s expect", components, kind)
		}
	}
	for _, component := range components {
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
			t.Fatalf("read back %s: %v", component, err)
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
			t.Fatalf("the %s plan did not round-trip byte-identically:\n got %s\nwant %s", component, again, want.Bytes())
		}
	}
}
