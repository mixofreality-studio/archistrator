package internal_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/scenario"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// A lowered step's expectation reaches the wire as the {"kind","model"} envelope the contract declares
// (returns | fails | succeeds), on the step and on each probe, and decodes back to the same view; a
// step that states no outcome (a browser step) carries no expect at all.
func TestScenarioViewExpectEnvelope(t *testing.T) {
	var returns delivery.ExpectView = &delivery.ReturnsView{Value: `{"n":1}`}
	step := delivery.LoweredStepView{
		Seq: 1, Operation: "Get", Principal: "member", Inputs: []delivery.TestArgView{},
		Expect: &returns,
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
	var back delivery.LoweredStepView
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, step) {
		t.Fatalf("round trip\n got %+v\nwant %+v", back, step)
	}
	browser := delivery.LoweredStepView{Seq: 2, Operation: "Click", Inputs: []delivery.TestArgView{}, Probes: []delivery.ProbeView{}}
	raw, err = json.Marshal(browser)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"expect"`) {
		t.Fatalf("a step with no outcome carries an expect: %s", raw)
	}
	if err := json.Unmarshal(raw, &back); err != nil || back.Expect != nil {
		t.Fatalf("round trip of a step with no outcome: %+v, %v", back, err)
	}
}

// The scenarios view carries each scenario's plan as the generator lowers the committed fill
// (testgen.Lower over the plan form): the step's arguments and its expected outcome, the setup and the
// environment, never the fill's raw holes. The component is named kebab, as an activity names it.
func TestScenarioViewCarriesTheLoweredPlan(t *testing.T) {
	proj := *todomvcProject(t)
	component := "list-ruling-engine"
	pid := "todomvc"
	v, err := viewManager(proj, nil).QueryProjectView(viewCtx(), delivery.ProjectViewQuery{Kind: delivery.ProjectViewScenarios, ProjectID: &pid, ComponentID: &component})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Scenarios) == 0 {
		t.Fatal("the view projects no scenario")
	}
	for _, sv := range v.Scenarios {
		if sv.Lowered == nil {
			t.Fatalf("%s: the committed fill is not lowered onto the view", sv.Id)
		}
		if len(sv.Lowered.Steps) != len(sv.Stimuli) || sv.Lowered.Setup == nil || sv.Lowered.Env == nil {
			t.Fatalf("%s: lowered %d steps for %d stimuli (setup %v, env %v)", sv.Id, len(sv.Lowered.Steps), len(sv.Stimuli), sv.Lowered.Setup, sv.Lowered.Env)
		}
		st := sv.Lowered.Steps[0]
		if st.Expect == nil || len(st.Inputs) == 0 || st.Inputs[0].Value == "" {
			t.Fatalf("%s step 1: no arguments or outcome on the view: %+v", sv.Id, st)
		}
	}
	// A component with no recorded plan carries none.
	proj.PhaseArtifacts.TestPlan = nil
	v, err = viewManager(proj, nil).QueryProjectView(viewCtx(), delivery.ProjectViewQuery{Kind: delivery.ProjectViewScenarios, ProjectID: &pid, ComponentID: &component})
	if err != nil {
		t.Fatal(err)
	}
	for _, sv := range v.Scenarios {
		if sv.Lowered != nil {
			t.Fatalf("%s: a plan was lowered with no plan recorded", sv.Id)
		}
	}
}

// The scenarios view carries each stimulus's replies as the projection derives them — sequencing facts
// (node, addressee, lane, immediate), no payload — and never a nil list on the wire.
func TestScenarioViewCarriesReplies(t *testing.T) {
	proj := *ownProject(t)
	keys := make([]string, 0, len(proj.ServiceContracts))
	for k := range proj.ServiceContracts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var key string
	var projected []scenario.Scenario
	for _, k := range keys {
		sc, err := projectstate.ComponentScenarios(&proj, k)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(sc, func(s scenario.Scenario) bool {
			return slices.ContainsFunc(s.Stimuli, func(st scenario.Stimulus) bool { return len(st.Replies) > 0 })
		}) {
			key, projected = k, sc
			break
		}
	}
	if key == "" {
		t.Fatal("no component of the own project is projected a stimulus with a reply")
	}
	pid := "archistrator"
	v, err := viewManager(proj, nil).QueryProjectView(viewCtx(), delivery.ProjectViewQuery{Kind: delivery.ProjectViewScenarios, ProjectID: &pid, ComponentID: &key})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Scenarios) != len(projected) {
		t.Fatalf("%s: view has %d scenarios, the projection %d", key, len(v.Scenarios), len(projected))
	}
	for i, sv := range v.Scenarios {
		for j, st := range sv.Stimuli {
			if st.Replies == nil {
				t.Fatalf("%s stimulus %d: a nil replies list reaches the wire", sv.Id, j)
			}
			want := make([]delivery.ReplyView, 0)
			for _, r := range projected[i].Stimuli[j].Replies {
				want = append(want, delivery.ReplyView{Node: r.Node, To: r.To, Lane: r.Lane, Immediate: r.Immediate})
			}
			if !reflect.DeepEqual(st.Replies, want) {
				t.Fatalf("%s stimulus %d replies\n got %+v\nwant %+v", sv.Id, j, st.Replies, want)
			}
		}
	}
}
