package internal_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
)

// A lowered scenario reaches the wire with every closed choice as the {"kind","model"} envelope the
// contract declares (Task 6.14): an argument is a literal or a ref, an environment step is advanceClock
// or failNext (its sticky every kept), a derived skip is waitsOn, noHost or incomplete; a probe carries
// its principal and its Differential flag, a browser step its gestures and observations (immediate and
// final-page marked), the scenario its browser entry route. It decodes back to the same view.
func TestLoweredScenarioViewWire(t *testing.T) {
	var succeeds delivery.ExpectView = &delivery.SucceedsView{}
	final := true // a staged observation; the second one carries no stage, so no final at all
	ref := func(name, r string) delivery.LoweredArgView { return &delivery.ArgRefView{Name: name, Ref: r} }
	lit := func(name, v string) delivery.LoweredArgView { return &delivery.ArgLiteralView{Name: name, Value: v} }
	view := delivery.LoweredScenarioView{
		Entry:   "/lists",
		Browser: "member",
		Setup: []delivery.LoweredCallView{{
			Component: "listAccess", Operation: "CreateList", As: "owner",
			Inputs: []delivery.LoweredArgView{lit("title", "Groceries")}, Expect: &delivery.SucceedsView{},
		}},
		Env: []delivery.EnvStepView{
			&delivery.AdvanceClockView{Duration: "25h"},
			&delivery.FailNextView{Component: "listAccess", Operation: "Save", Code: "Unavailable", Every: true},
		},
		Steps: []delivery.LoweredStepView{
			{
				Seq: 1, Operation: "AddItem", Principal: "member",
				Inputs: []delivery.LoweredArgView{ref("listId", "setup1.result.listId"), lit("title", "Milk")},
				Expect: &succeeds,
				Probes: []delivery.ProbeView{{
					Component: "listAccess", Operation: "GetList", As: "member",
					Inputs: []delivery.LoweredArgView{ref("listId", "setup1.result.listId")},
					Expect: &delivery.ReturnsView{Value: `{"items":[{"title":"Milk"}]}`}, Differential: true,
				}},
			},
			{
				Seq: 2, Operation: "Click", Principal: "member", Inputs: []delivery.LoweredArgView{}, Probes: []delivery.ProbeView{},
				Ui: &delivery.LoweredUIView{
					Actions: []delivery.UIGestureView{{Action: delivery.UIActionFill, Target: "new-todo", Value: "Milk"}},
					Observations: []delivery.UIObservationView{
						{Observable: delivery.UIObservableText, Target: "count", Value: "1 item", Immediate: true, Final: &final},
						{Observable: delivery.UIObservableVisible, Target: "list"},
					},
				},
			},
		},
		Skip: skipOf(&delivery.WaitsOnSkipView{Blocking: "S-LIST-ACCESS", Component: "listAccess"}),
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"entry":"/lists"`, `"browser":"member"`,
		`{"kind":"literal","model":{"name":"title","value":"Groceries"}}`,
		`{"kind":"ref","model":{"name":"listId","ref":"setup1.result.listId"}}`,
		`{"kind":"advanceClock","model":{"duration":"25h"}}`,
		`{"kind":"failNext","model":{"component":"listAccess","operation":"Save","code":"Unavailable","every":true}}`,
		`"as":"member"`, `"differential":true`,
		`"ui":{"actions":[{"action":"fill","target":"new-todo","value":"Milk"}],"observations":[{"observable":"text","target":"count","value":"1 item","immediate":true,"final":true},{"observable":"visible","target":"list","value":"","immediate":false}]}`,
		`"skip":{"kind":"waitsOn","model":{"blocking":"S-LIST-ACCESS","component":"listAccess"}}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the wire lacks %s\n%s", want, raw)
		}
	}
	var back delivery.LoweredScenarioView
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, view) {
		t.Fatalf("round trip\n got %+v\nwant %+v", back, view)
	}
	for _, skip := range []delivery.DerivedSkipView{
		&delivery.NoHostSkipView{Capability: "mcpAppHost", Surface: "mcp-app"},
		&delivery.IncompleteSkipView{Holes: []string{"a", "b"}, Reason: "incomplete plan: 2 unanswered hole(s): a, b"},
	} {
		v := delivery.LoweredScenarioView{Setup: []delivery.LoweredCallView{}, Env: []delivery.EnvStepView{}, Steps: []delivery.LoweredStepView{}, Skip: skipOf(skip)}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var back delivery.LoweredScenarioView
		if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back, v) {
			t.Fatalf("round trip of %s: %+v, %v", raw, back, err)
		}
	}
}

// skipOf is a derived skip as the view holds it (an optional sum).
func skipOf(s delivery.DerivedSkipView) *delivery.DerivedSkipView { return &s }
