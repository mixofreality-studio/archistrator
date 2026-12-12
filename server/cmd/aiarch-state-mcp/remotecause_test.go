package main

// remotecause_test.go pins how the GitHub arm reads the gate job's "no candidate" record (the
// construct workflow's separate gate job, method-assets aiarch-construct.yml.tmpl): when there was
// nothing to judge, that job still records a red CheckRun, every result pointing at one cause log
// (outputRef exactly check-results/<cause>.log, whose first line is "cause: <cause>"). No check ran,
// so such a run is not a red gate: agent-produced-nothing is the agent's (it gave up), and
// candidate-not-published (the candidate failed verification after the agent pushed it) is the
// host's. The single-job workflow the app seats until its pin moves never writes either, and reads
// as before.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
)

const (
	reachedLog   = `[{"type":"assistant","message":{"id":"m1","model":"claude-opus-5-5","content":[],"usage":{"output_tokens":9}}},{"type":"result","subtype":"success","is_error":false}]`
	unreachedLog = `[{"type":"assistant","message":{"id":"m1","model":"<synthetic>","content":[],"usage":{"output_tokens":0}}},{"type":"result","subtype":"success","is_error":true}]`
)

// zipFiles is a zip holding files (name -> body).
func zipFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// noCandidateResults is the gate job's results.json for a run with nothing to judge: every spec
// check failed with outputRef ref.
func noCandidateResults(t *testing.T, ref string, ids ...string) string {
	t.Helper()
	var out []map[string]any
	for _, id := range ids {
		out = append(out, map[string]any{"checkId": id, "kind": "command", "status": "fail", "durationMs": 0, "outputRef": ref})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// noCandidateRun is the two artifacts of a gate job that recorded cause, with the execution log log
// ("" for none uploaded) and results results.
func noCandidateRun(t *testing.T, log, cause, results string) map[string][]byte {
	t.Helper()
	arts := map[string][]byte{
		"check-results-C-x-1-1": zipFiles(t, map[string]string{
			"check-results/results.json":      results,
			"check-results/" + cause + ".log": "cause: " + cause + "\nNo check ran: the agent never ran or published no commit, so there was nothing to judge (run 1, attempt 1).\n",
		}),
	}
	if log != "" {
		arts["execution-log-C-x-1-1"] = zipOf(t, "execution.json", log)
	}
	return arts
}

func TestRemoteCause_AgentProducedNothingIsAgentGaveUp(t *testing.T) {
	const ref = "check-results/agent-produced-nothing.log"
	obs := observeGitHubRun(t, noCandidateRun(t, reachedLog, "agent-produced-nothing", noCandidateResults(t, ref, "command:build", "rule:project")))
	if _, ok := causeOf(obs).(*agenticjob.AgentGaveUp); !ok {
		t.Fatalf("cause %T %+v, want *AgentGaveUp", causeOf(obs), causeOf(obs))
	}
	if obs.FaultClass != agenticjob.FaultAgent || !obs.ReachedModel {
		t.Errorf("fault class %q, reached %v, want agent and true", obs.FaultClass, obs.ReachedModel)
	}
	if len(obs.GateFailures) != 0 {
		t.Errorf("gate failures %v: no check ran, so none failed", obs.GateFailures)
	}
}

// The model was never reached: whatever the gate recorded, the host is at fault, as before.
func TestRemoteCause_AgentProducedNothingUnreachedIsHost(t *testing.T) {
	const ref = "check-results/agent-produced-nothing.log"
	obs := observeGitHubRun(t, noCandidateRun(t, unreachedLog, "agent-produced-nothing", noCandidateResults(t, ref, "command:build")))
	if _, ok := causeOf(obs).(*agenticjob.ModelUnreachable); !ok || obs.FaultClass != agenticjob.FaultHost {
		t.Fatalf("cause %T, class %q, want *ModelUnreachable and host", causeOf(obs), obs.FaultClass)
	}
	// The single-job workflow's timed-out run, unreached, stays an infrastructure timeout.
	obs = observeGitHubRunConcluded(t, "timed_out", noCandidateRun(t, unreachedLog, "agent-produced-nothing", noCandidateResults(t, ref, "command:build")))
	if _, ok := causeOf(obs).(*agenticjob.InfraTimeout); !ok || obs.FaultClass != agenticjob.FaultHost {
		t.Fatalf("timed out: cause %T, class %q, want *InfraTimeout and host", causeOf(obs), obs.FaultClass)
	}
}

func TestRemoteCause_CandidateNotPublishedIsHost(t *testing.T) {
	const ref = "check-results/candidate-not-published.log"
	for _, log := range []string{reachedLog, ""} {
		obs := observeGitHubRun(t, noCandidateRun(t, log, "candidate-not-published", noCandidateResults(t, ref, "command:build", "rule:project")))
		lost, ok := causeOf(obs).(*agenticjob.RunnerLost)
		if !ok || obs.FaultClass != agenticjob.FaultHost {
			t.Fatalf("log %q: cause %T %+v, class %q, want *RunnerLost and host", log, causeOf(obs), causeOf(obs), obs.FaultClass)
		}
		if lost.Detail == "" {
			t.Error("the RunnerLost cause names no detail")
		}
		if len(obs.GateFailures) != 0 {
			t.Errorf("gate failures %v: no check ran, so none failed", obs.GateFailures)
		}
	}
}

// Only the gate job's own record reads as "nothing to judge": the outputRef must be the marker
// exactly, on every result, and its log must say the cause. Anything else is a red gate.
func TestRemoteCause_MarkerNeedsTheExactRecord(t *testing.T) {
	const cause = "agent-produced-nothing"
	const ref = "check-results/" + cause + ".log"
	mixed := `[{"checkId":"command:build","status":"fail","outputRef":"` + ref + `"},` +
		`{"checkId":"rule:project","status":"fail","outputRef":"check-results/checks/rule:project.log"}]`
	cases := map[string]map[string][]byte{
		"a near-miss outputRef":     noCandidateRun(t, reachedLog, cause, noCandidateResults(t, "./"+ref, "command:build")),
		"a substring outputRef":     noCandidateRun(t, reachedLog, cause, noCandidateResults(t, ref+".bak", "command:build")),
		"one result not the marker": noCandidateRun(t, reachedLog, cause, mixed),
		"a log naming another cause": {
			"execution-log-C-x-1-1": zipOf(t, "execution.json", reachedLog),
			"check-results-C-x-1-1": zipFiles(t, map[string]string{
				"check-results/results.json": noCandidateResults(t, ref, "command:build"),
				ref:                          "cause: something-else\n",
			}),
		},
		"no cause log": {
			"execution-log-C-x-1-1": zipOf(t, "execution.json", reachedLog),
			"check-results-C-x-1-1": zipFiles(t, map[string]string{"check-results/results.json": noCandidateResults(t, ref, "command:build")}),
		},
	}
	for name, arts := range cases {
		obs := observeGitHubRun(t, arts)
		red, ok := causeOf(obs).(*agenticjob.GateRed)
		if !ok || obs.FaultClass != agenticjob.FaultGate {
			t.Errorf("%s: cause %T, class %q, want *GateRed and gate", name, causeOf(obs), obs.FaultClass)
			continue
		}
		if !slices.Contains(red.Checks, "command:build") {
			t.Errorf("%s: GateRed checks %v, want command:build among them", name, red.Checks)
		}
	}
}
