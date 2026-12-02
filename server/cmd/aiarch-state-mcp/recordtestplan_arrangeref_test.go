package main

// recordtestplan_arrangeref_test.go — pins that a step input reading an arrange call's
// result (arrangeRef, ISS-042-1) survives recordTestPlan's strict decode and re-encode.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

const arrangeRefArg = `{"name":"listID","value":{"kind":"arrangeRef","model":{"arrange":0,"path":"id"}},"schemaRef":"ListID"}`

func TestTestArgValueArrangeRefRoundTrips(t *testing.T) {
	var a projectstate.TestArg
	if err := json.Unmarshal([]byte(arrangeRefArg), &a); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ref, ok := a.Value.(*projectstate.ArrangeRef)
	if !ok || ref.Arrange != 0 || ref.Path != "id" {
		t.Fatalf("value %#v, want *ArrangeRef{0, id}", a.Value)
	}
	enc, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if string(enc) != arrangeRefArg {
		t.Fatalf("re-encoded %s, want %s", enc, arrangeRefArg)
	}
}

func TestTestArgValueArrangeRefRefusesAnUnknownModelField(t *testing.T) {
	raw := strings.Replace(arrangeRefArg, `"path":"id"`, `"path":"id","step":1`, 1)
	var a projectstate.TestArg
	err := json.Unmarshal([]byte(raw), &a)
	if err == nil || !strings.Contains(err.Error(), `unknown field "step"`) {
		t.Fatalf("err %v, want the unknown field refused", err)
	}
}

func TestRecordTestPlan_ArrangeRefInputRoundTrips(t *testing.T) {
	rec := strings.Replace(arrangeAsRecord, `"steps":[]`,
		`"steps":[{"seq":1,"operation":"GetList","inputs":[`+arrangeRefArg+`],"expect":{"result":"","errorExpected":false,"errorCode":""},"probes":[]}]`, 1)
	var pl projectstate.PhaseArtifactPayload
	if err := decodeDraftStrict([]byte(`{"testPlan":`+rec+`}`), &pl); err != nil {
		t.Fatalf("strict decode refused an arrangeRef input: %v", err)
	}
	enc, err := json.Marshal(pl.TestPlan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(enc), arrangeRefArg) {
		t.Fatalf("re-encode changed the input: %s", enc)
	}
}
