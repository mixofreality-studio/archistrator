package delivery_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/manager/delivery"
)

// TestPathCoverageDoorWireEnvelope pins the wire contract: a path's door is the sealed sum's
// {"kind","model"} envelope, not the bare variant a sum held in an interface field encodes as.
func TestPathCoverageDoorWireEnvelope(t *testing.T) {
	cases := []struct {
		name string
		door delivery.CoverageDoor
		want string
	}{
		{"client", &delivery.CoverageDoorClient{Client: "webApp", Surface: "Screen"},
			`{"kind":"client","model":{"client":"webApp","surface":"Screen"}}`},
		{"none", &delivery.CoverageNoDoor{}, `{"kind":"none","model":{}}`},
		{"pending", &delivery.CoverageDoorPending{}, `{"kind":"pendingArchitecture","model":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := delivery.PathCoverage{Scenario: "s", Guards: []string{}, Door: tc.door, Replies: []string{}, Problems: []string{}}
			raw, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			var gotDoor, wantDoor any
			if err := json.Unmarshal(got["door"], &gotDoor); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.want), &wantDoor); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotDoor, wantDoor) {
				t.Fatalf("door on the wire = %s, want %s", got["door"], tc.want)
			}

			var back delivery.PathCoverage
			if err := json.Unmarshal(raw, &back); err != nil {
				t.Fatalf("round trip: %v", err)
			}
			if !reflect.DeepEqual(in, back) {
				t.Fatalf("round trip: got %#v, want %#v", back, in)
			}
		})
	}
}
