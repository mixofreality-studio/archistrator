package main

// blockingdeclared_test.go — an operation's blocking is the author's word, so the state keeps whether
// it was said at all (final-review A5). CONTRACT-BLOCKING-DECLARED refuses a read-only operation named
// for a long poll (Subscribe, Await, Wait…) whose contract does not say whether it blocks; the codec
// once wrote "blocking": false on every operation, so every operation read as declared and the rule
// never fired.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// busWithSubscribe is the fixture's bus contract with Subscribe's blocking key set to blocking, or
// removed when blocking is nil.
func busWithSubscribe(t *testing.T, r planRig, blocking any) map[string]any {
	t.Helper()
	bus := deepCopy(t, r.fx.ServiceContracts["messageBus"])
	found := false
	for _, op := range bus["interface"].(map[string]any)["operations"].([]any) {
		o := op.(map[string]any)
		if o["name"] != "Subscribe" {
			continue
		}
		found = true
		if blocking == nil {
			delete(o, "blocking")
		} else {
			o["blocking"] = blocking
		}
	}
	if !found {
		t.Fatal("the fixture's bus has no Subscribe: the case proves nothing")
	}
	return bus
}

// A Subscribe read recorded without blocking is refused with the rule; declared blocking, it is
// admitted, and the state keeps the declaration.
func TestRecordServiceContract_PollingReadDeclaresBlocking(t *testing.T) {
	r := newPlanRig(t)
	err := recordContract(t, r.s, r.birth, "messageBus", busWithSubscribe(t, r, nil))
	if err == nil || !strings.Contains(err.Error(), "CONTRACT-BLOCKING-DECLARED") {
		t.Fatalf("a Subscribe read with no blocking key was not refused by CONTRACT-BLOCKING-DECLARED: %v", err)
	}
	if err := recordContract(t, r.s, r.birth, "messageBus", busWithSubscribe(t, r, true)); err != nil {
		t.Fatalf("a Subscribe read declared blocking was refused: %v", err)
	}
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range proj.ServiceContracts["messageBus"].Interface.Operations {
		if op.Name == "Subscribe" && !op.IsBlocking() {
			t.Errorf("Subscribe was stored blocking=%v, want declared blocking", op.Blocking)
		}
	}
}

// The contract's strict decode reaches every operation and parameter (the RUN-013 class): a key an
// operation or a parameter does not declare is refused, never dropped, so a misspelt "blocks" cannot
// pass as an undeclared blocking.
func TestRecordServiceContract_RefusesAnUnknownOperationOrParamKey(t *testing.T) {
	r := newPlanRig(t)
	for name, mutate := range map[string]func(op map[string]any){
		"operation": func(op map[string]any) { op["blocks"] = true },
		"param": func(op map[string]any) {
			op["params"].([]any)[0].(map[string]any)["pointr"] = true
		},
	} {
		bus := busWithSubscribe(t, r, true)
		for _, op := range bus["interface"].(map[string]any)["operations"].([]any) {
			if o := op.(map[string]any); o["name"] == "Subscribe" {
				mutate(o)
			}
		}
		err := recordContract(t, r.s, r.birth, "messageBus", bus)
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: an undeclared key was not refused: %v", name, err)
		}
	}
}

// The codec keeps presence: an operation that never said blocking is written without the key, one that
// said false keeps it, and one set blocking in Go is written blocking.
func TestContractOperation_BlockingPresenceRoundTrips(t *testing.T) {
	for _, c := range []struct {
		name, in string
		want     string // the blocking member written, "" for none
	}{
		{"undeclared", `{"name":"Get","params":null,"error":false}`, ""},
		{"declared-false", `{"name":"Get","params":null,"error":false,"blocking":false}`, `"blocking":false`},
		{"declared-true", `{"name":"Get","params":null,"error":false,"blocking":true}`, `"blocking":true`},
	} {
		var op projectstate.ContractOperation
		if err := json.Unmarshal([]byte(c.in), &op); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(op)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(out); (c.want == "" && strings.Contains(got, "blocking")) || (c.want != "" && !strings.Contains(got, c.want)) {
			t.Errorf("%s: %s re-encodes as %s", c.name, c.in, got)
		}
	}
	if out, _ := json.Marshal(projectstate.ContractOperation{Name: "Await", Blocking: ptr(true)}); !strings.Contains(string(out), `"blocking":true`) {
		t.Errorf("an operation set blocking in Go is written %s", out)
	}
}
