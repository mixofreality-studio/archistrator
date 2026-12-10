package main

// recordtestplan_as_test.go — pins the projectstate codec of a test plan record (a fill of the plan
// form): a setup call's `as` (the principal the call runs as) survives a write and a read, every fill
// kind round-trips byte for byte through the generated types, and a record framework-go's strict codec
// refuses never enters the aggregate. methodcheck admission is deliberately not involved.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

const setupAsRecord = `{"contract":"todoListManager","formDigest":"d1","principals":{"owner":{"subject":"u1","roles":["member"]}},"subjects":{},` +
	`"holes":{"s1/setup":{"kind":"setup","model":{"calls":[{"op":"setup:todoListManager.CreateList","as":"owner",` +
	`"inputs":{},"expect":{"kind":"succeeds","model":{}}}]}}}}`

// setupAs returns the `as` of the first setup call of hole s1/setup.
func setupAs(t *testing.T, plan *projectstate.TestPlanRecord) *string {
	t.Helper()
	if plan == nil {
		t.Fatal("no plan")
	}
	s, ok := plan.Holes["s1/setup"].(*projectstate.Setup)
	if !ok || len(s.Calls) != 1 {
		t.Fatalf("the plan lost its setup call: %+v", plan.Holes)
	}
	return s.Calls[0].As
}

func TestRecordTestPlan_SetupCallKeepsAsAcrossWriteAndRead(t *testing.T) {
	var pl projectstate.PhaseArtifactPayload
	if err := decodeDraftStrict([]byte(`{"testPlan":`+setupAsRecord+`}`), &pl); err != nil {
		t.Fatalf("strict decode refused a setup call carrying as: %v", err)
	}
	if as := setupAs(t, pl.TestPlan); as == nil || *as != "owner" {
		t.Fatalf("decode dropped as: %v", as)
	}
	enc, err := json.Marshal(pl.TestPlan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(enc), `"as":"owner"`) {
		t.Fatalf("re-encode dropped as: %s", enc)
	}
	var back projectstate.TestPlanRecord
	if err := json.Unmarshal(enc, &back); err != nil {
		t.Fatal(err)
	}
	if as := setupAs(t, &back); as == nil || *as != "owner" {
		t.Fatalf("read-back dropped as: %v", as)
	}
}

func TestRecordTestPlan_SetupCallWithoutAsOmitsIt(t *testing.T) {
	rec := strings.Replace(setupAsRecord, `,"as":"owner"`, "", 1)
	var pl projectstate.PhaseArtifactPayload
	if err := decodeDraftStrict([]byte(`{"testPlan":`+rec+`}`), &pl); err != nil {
		t.Fatal(err)
	}
	if as := setupAs(t, pl.TestPlan); as != nil {
		t.Fatalf("absent as decoded to %q", *as)
	}
	enc, err := json.Marshal(pl.TestPlan)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(enc), `"as"`) {
		t.Fatalf("absent as was encoded: %s", enc)
	}
}

// everyFillKind is a record answering one hole with each of the thirteen fill kinds, nested fills
// (a choice's holes, a setup call's inputs and expect, environment steps, UI items) included.
const everyFillKind = `{"contract":"c","formDigest":"d","principals":{"member":{"subject":"alice","roles":["member"]},` +
	`"agent":{"subject":"bot","roles":["agent"],"onBehalfOf":"alice","intents":["read"]}},` +
	`"subjects":{"bob":{"actor":"member","subject":"bob","roles":["member"]}},"holes":{` +
	`"a/s1/in/title":{"kind":"literal","model":{"json":"Buy milk"}},` +
	`"a/s2/in/id":{"kind":"ref","model":{"target":"s1.result.id"}},` +
	`"a/s2/in/note":{"kind":"omit","model":{}},` +
	`"a/s1/expect":{"kind":"returns","model":{"value":{"title":"Buy milk"}}},` +
	`"a/s2/expect":{"kind":"fails","model":{"code":"NotFound"}},` +
	`"a/s3/expect":{"kind":"succeeds","model":{}},` +
	`"a/s1/effect":{"kind":"choose","model":{"option":"probe:c.Get","holes":{"a/s1/effect/in/id":{"kind":"ref","model":{"target":"s1.result.id"}},"a/s1/effect/expect":{"kind":"returns","model":{"value":{"n":1}}}}}},` +
	`"principal/x":{"kind":"principal","model":{"subject":"x","roles":[]}},` +
	`"a/s4/act":{"kind":"uiActions","model":{"items":[{"kind":"click","model":{"target":{"element":"add"}}}]}},` +
	`"a/s4/reply/n9":{"kind":"uiObservations","model":{"items":[{"kind":"visible","model":{"target":{"element":"row"}}}]}},` +
	`"a/setup":{"kind":"setup","model":{"calls":[{"op":"setup:c.Add","inputs":{"setup/in/title":{"kind":"literal","model":{"json":"x"}}},"expect":{"kind":"returns","model":{"value":{"title":"x"}}}}]}},` +
	`"a/env":{"kind":"env","model":{"steps":[{"kind":"advanceClock","model":{"duration":"1h"}},{"kind":"failNext","model":{"component":"d","op":"Put","code":"Unavailable","every":true}}]}},` +
	`"subjects":{"kind":"subjects","model":{"extra":{"bob":{"actor":"member","subject":"bob","roles":["member"]}}}}` +
	`}}`

// Every fill kind decodes into its generated variant and encodes back to the same JSON.
func TestTestPlanRecord_RoundTripsEveryFillKind(t *testing.T) {
	var rec projectstate.TestPlanRecord
	if err := json.Unmarshal([]byte(everyFillKind), &rec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	kinds := map[projectstate.FillKind]bool{}
	for _, f := range rec.Holes {
		kinds[f.Kind()] = true
	}
	if len(kinds) != 13 {
		t.Fatalf("the record answers %d fill kinds, want all 13: %v", len(kinds), kinds)
	}
	out, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(everyFillKind), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip differs:\n got %s\nwant %s", out, everyFillKind)
	}
}

// A record the platform's strict codec refuses is refused here too: an unknown fill kind, an unknown
// field at any depth, a missing required field.
func TestTestPlanRecord_RefusesWhatThePlatformRefuses(t *testing.T) {
	for name, rec := range map[string]string{
		"unknown kind":        strings.Replace(everyFillKind, `"kind":"omit"`, `"kind":"skip"`, 1),
		"unknown nested key":  strings.Replace(everyFillKind, `"duration":"1h"`, `"duration":"1h","seed":true`, 1),
		"old binding shape":   `{"component":"c","principals":{},"bindings":[]}`,
		"missing form digest": strings.Replace(everyFillKind, `"formDigest":"d",`, "", 1),
	} {
		var back projectstate.TestPlanRecord
		if err := json.Unmarshal([]byte(rec), &back); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}
