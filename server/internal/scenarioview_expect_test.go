package internal_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
)

// A bound step's expectation reaches the wire as the {"kind","model"} envelope the contract declares
// (returns | fails | succeeds), on the step and on each probe, and decodes back to the same view.
func TestScenarioViewExpectEnvelope(t *testing.T) {
	step := delivery.StepBindingView{
		Seq: 1, Operation: "Get", Inputs: []delivery.TestArgView{}, Unobservable: []string{},
		Expect: &delivery.ReturnsView{Value: `{"n":1}`},
		Probes: []delivery.ProbeView{
			{For: "a", Component: "c", Operation: "Read", Inputs: []delivery.TestArgView{}, Expect: &delivery.FailsView{Code: "NotFound"}},
			{For: "b", Component: "c", Operation: "Read", Inputs: []delivery.TestArgView{}, Expect: &delivery.SucceedsView{}},
		},
	}
	raw, err := json.Marshal(step)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Expect json.RawMessage `json:"expect"`
		Probes []struct {
			Expect json.RawMessage `json:"expect"`
		} `json:"probes"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	want := []string{`{"kind":"returns","model":{"value":"{\"n\":1}"}}`, `{"kind":"fails","model":{"code":"NotFound"}}`, `{"kind":"succeeds","model":{}}`}
	got := []string{string(wire.Expect), string(wire.Probes[0].Expect), string(wire.Probes[1].Expect)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expect envelopes\n got %v\nwant %v", got, want)
	}
	var back delivery.StepBindingView
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, step) {
		t.Fatalf("round trip\n got %+v\nwant %+v", back, step)
	}
}
