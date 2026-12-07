package main

// recordtestplan.go — the plan gate (SPEC §5.8 "How it is admitted"), and the `record-test-plan`
// ONE-SHOT subcommand that writes one plan through it:
//
//	aiarch-state-mcp record-test-plan --project PATH --component C --record FILE
//
// A plan is a fill of its contract's generated plan form. The gate puts the fill, exactly as given,
// into the document under its contract key and holds it to validate.PlanWriteGate: testplan.Check over
// the fill, phase 7 (Tier 1, testgen.Tier1) included, every finding located in that plan. Only those
// findings refuse it, by severity, under the severity policies every write applies (the document's
// rule waivers, which never waive a platform-owned finding); a design finding elsewhere in the document
// is refused at its own record (SPEC §5.1). checkTestPlan, recordPhaseArtifact, reportPlanBlocker and
// this subcommand all call it, so the dry run and the writes cannot disagree.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// runRecordTestPlan parses the flags, gates the record and writes the document.
func runRecordTestPlan(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("record-test-plan", flag.ContinueOnError)
	project := flags.String("project", "", "the project.json to write (e.g. .aiarch/state/project.json)")
	component := flags.String("component", "", "the contract key whose testPlan the record replaces")
	record := flags.String("record", "", "a file holding one TestPlan record (a fill of the contract's plan form, JSON)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	for _, f := range []struct{ name, value string }{
		{"project", *project}, {"component", *component}, {"record", *record},
	} {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("--%s is required", f.name)
		}
	}
	raw, err := os.ReadFile(*project)
	if err != nil {
		return err
	}
	rec, err := os.ReadFile(*record)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(*component)
	out, err := gateTestPlanRecord(raw, key, rec)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*project, out, 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "OK: recorded testPlan[%s]\n", key)
	return err
}

// gateTestPlanRecord is the record-test-plan writer's gate: the plan gate over the record, then the
// record spliced byte-for-byte into the document, whose exact bytes are decoded and gated again. It
// returns the document to write.
func gateTestPlanRecord(raw []byte, key string, rec []byte) ([]byte, error) {
	if err := planKeyRefusal(raw, key); err != nil {
		return nil, err
	}
	if v, err := planGate(raw, key, rec); err != nil {
		return nil, err
	} else if len(v.errors) > 0 {
		return nil, fmt.Errorf("%d finding(s) for %s:\n%s", len(v.errors), key, renderPlanFindings(v.errors, v.typedErrors))
	}
	out, err := spliceTestPlan(raw, key, rec)
	if err != nil {
		return nil, err
	}
	if _, ok, err := projectstate.DecodeProjectJSON(out, ""); err != nil {
		return nil, fmt.Errorf("read-back decode: %w", err)
	} else if !ok {
		return nil, fmt.Errorf("read-back decode found no project document")
	}
	// The bytes written are the spliced ones, so they are judged too, by the same gate.
	written, err := judgePlan(out, key, out)
	if err != nil {
		return nil, err
	}
	if len(written.errors) > 0 {
		return nil, fmt.Errorf("%d finding(s) for %s in the document to be written:\n%s", len(written.errors), key, renderPlanFindings(written.errors, written.typedErrors))
	}
	return out, nil
}

// planVerdict is the plan gate's verdict on one plan: its findings under the write policies, split
// by severity, each aligned with the typed finding it was rendered from, and the candidate document
// (the checkout with the plan in it) the record verb goes on to hold to the generators.
type planVerdict struct {
	errors, warnings           []methodcheck.Finding
	typedErrors, typedWarnings typedIndex
	candidate                  []byte
	// documentErrors are the Errors of errors the whole-document gate raised (the acceptance plan's
	// gate only), which a refusal also appends to the refusals sidecar.
	documentErrors []methodcheck.Finding
	documentTyped  typedIndex
}

// gateFor is the ONE gate the plan of key is held to, which checkTestPlan and recordPhaseArtifact
// both run: planGate for a contract's plan, acceptanceGate for the acceptance plan.
func gateFor(raw []byte, key string, fill json.RawMessage) (planVerdict, error) {
	if key == testplan.AcceptanceKey {
		return acceptanceGate(raw, fill)
	}
	return planGate(raw, key, fill)
}

// acceptanceGate is the acceptance plan's gate: the plan gate over the fill, then the whole-document
// write gate over the candidate (the acceptance plan's write keeps it, so its task's rule:atp check
// and its write agree, ISS-028-2), then the vacuous refusal (an empty fill over a non-empty residual).
// Each stage runs only when the one before it refuses nothing.
func acceptanceGate(raw []byte, fill json.RawMessage) (planVerdict, error) {
	v, err := planGate(raw, testplan.AcceptanceKey, fill)
	if err != nil || len(v.errors) > 0 {
		return v, err
	}
	proj, ok, err := projectstate.DecodeProjectJSON(v.candidate, "")
	if err != nil || !ok {
		return v, fmt.Errorf("the acceptance plan change would be rejected by the server on read-back: ok=%v %w", ok, err)
	}
	g, err := writeGateFor(v.candidate, proj, testplan.AcceptanceKey)
	if err != nil {
		return v, err
	}
	if len(g.Errors) > 0 {
		v.errors, v.typedErrors = append(v.errors, g.Errors...), append(v.typedErrors, g.typed...)
		v.documentErrors, v.documentTyped = g.Errors, g.typed
		return v, nil
	}
	if proj.PhaseArtifacts != nil && proj.PhaseArtifacts.AcceptancePlan != nil {
		if err := projectstate.VacuousAcceptancePlanRefusal(&proj, *proj.PhaseArtifacts.AcceptancePlan); err != nil {
			return v, err
		}
	}
	return v, nil
}

// planGate is THE gate a plan is held to: the fill, exactly as the caller sent it, put into raw (the
// checkout's document) under key, and judged by judgePlan under raw's write policies. err is a
// refusal that is no finding: a document that does not hold the plan, or that the methodcheck rules
// cannot load.
func planGate(raw []byte, key string, fill json.RawMessage) (planVerdict, error) {
	candidate, err := withPlan(raw, key, fill)
	if err != nil {
		return planVerdict{}, err
	}
	return judgePlan(candidate, key, raw)
}

// judgePlan is validate.PlanWriteGate over doc for the plan of key, under the write policies of
// policy (the document whose waivers and staleness apply: the checkout the fill is put into, which
// decodes whatever the fill is).
func judgePlan(doc []byte, key string, policy []byte) (planVerdict, error) {
	findings, typed, err := planGateFindingsTyped(doc, key, policy)
	if err != nil {
		return planVerdict{}, err
	}
	return splitVerdict(doc, findings, typed), nil
}

// splitVerdict splits policy-applied findings by severity, each kept with the typed finding it was
// rendered from.
func splitVerdict(candidate []byte, findings []methodcheck.Finding, typed typedIndex) planVerdict {
	v := planVerdict{candidate: candidate}
	for i, f := range findings {
		var t *testplan.Finding
		if i < len(typed) {
			t = typed[i]
		}
		if f.Severity == methodcheck.SeverityError {
			v.errors, v.typedErrors = append(v.errors, f), append(v.typedErrors, t)
		} else {
			v.warnings, v.typedWarnings = append(v.warnings, f), append(v.typedWarnings, t)
		}
	}
	return v
}

// planGateFindings is planGateFindingsTyped's findings: what a rule check of the plan (rule:tp:<c>)
// logs.
func planGateFindings(raw []byte, contract string) ([]methodcheck.Finding, error) {
	f, _, err := planGateFindingsTyped(raw, contract, raw)
	return f, err
}

// planGateFindingsTyped is validate.PlanWriteGate's findings for the plan of contract in raw (Plans:
// each located in that plan by its HoleLocus; phase 7 with Tier 1) under the severity policies every
// state write applies (writeGatePolicies over policy: staleness, and the document's rule waivers,
// which never waive a platform-owned finding), with the typed finding each was rendered from. The
// app-side cross-artifact findings writeGate adds are not added: they are located elsewhere in the
// document, which the plan's write is never refused for.
func planGateFindingsTyped(raw []byte, contract string, policy []byte) ([]methodcheck.Finding, typedIndex, error) {
	r, err := validate.PlanWriteGate(raw, contract, validateOptions())
	if err != nil {
		return nil, nil, fmt.Errorf("the test plan gate: %w", err)
	}
	proj, ok, err := projectstate.DecodeProjectJSON(policy, "")
	if err != nil {
		return nil, nil, fmt.Errorf("the test plan gate: decode the document: %w", err)
	}
	if !ok {
		return nil, nil, fmt.Errorf("the test plan gate: no project document")
	}
	fs := r.Plans[contract]
	findings := make([]methodcheck.Finding, 0, len(fs))
	typed := make(typedIndex, 0, len(fs))
	for i := range fs {
		findings = append(findings, fs[i].ToMethodcheck())
		typed = append(typed, &fs[i])
	}
	return writeGatePolicies(proj, findings, typed), typed, nil
}

// withPlan is raw with fill filed as the plan of key, exactly as given: under
// phaseArtifacts.acceptancePlan for the acceptance plan, else phaseArtifacts.testPlan[key]. The fill is
// not decoded here: a fill that does not decode is the gate's to report, hole by hole (Check's phase 1).
func withPlan(raw []byte, key string, fill json.RawMessage) ([]byte, error) {
	if p := bytes.TrimSpace(fill); len(p) == 0 || p[0] != '{' {
		return nil, fmt.Errorf("the plan must be a JSON object, the fill of the %s plan form", key)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("the committed project state does not decode: %w", err)
	}
	var pa map[string]json.RawMessage
	if r, ok := doc["phaseArtifacts"]; ok && string(r) != "null" {
		if err := json.Unmarshal(r, &pa); err != nil {
			return nil, fmt.Errorf("the committed phaseArtifacts do not decode: %w", err)
		}
	}
	if pa == nil {
		pa = map[string]json.RawMessage{}
	}
	if key == testplan.AcceptanceKey {
		pa["acceptancePlan"] = fill
	} else {
		var plans map[string]json.RawMessage
		if r, ok := pa["testPlan"]; ok && string(r) != "null" {
			if err := json.Unmarshal(r, &plans); err != nil {
				return nil, fmt.Errorf("the committed test plans do not decode: %w", err)
			}
		}
		if plans == nil {
			plans = map[string]json.RawMessage{}
		}
		plans[key] = fill
		b, err := json.Marshal(plans)
		if err != nil {
			return nil, err
		}
		pa["testPlan"] = b
	}
	b, err := json.Marshal(pa)
	if err != nil {
		return nil, err
	}
	doc["phaseArtifacts"] = b
	return json.Marshal(doc)
}

// planKeyRefusal refuses a plan filed under anything but a serviceContracts key or the acceptance
// plan's key: the key names the generated test, its results directory and the checks that read them,
// so no other spelling may reach the document (TP-KEY, unrepresentable since S6).
func planKeyRefusal(raw []byte, key string) error {
	if key == testplan.AcceptanceKey {
		return nil
	}
	var doc struct {
		ServiceContracts map[string]json.RawMessage `json:"serviceContracts"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("read the document's contracts: %w", err)
	}
	if _, ok := doc.ServiceContracts[key]; ok {
		return nil
	}
	return fmt.Errorf("%q is no serviceContracts key: a test plan is filed under its contract's key, exactly (one of %s), or under %s for the acceptance plan",
		key, strings.Join(slices.Sorted(maps.Keys(doc.ServiceContracts)), ", "), testplan.AcceptanceKey)
}

// findingKey identifies a finding by rule, section and message.
func findingKey(f methodcheck.Finding) string {
	loc := ""
	if f.Location != nil {
		loc = f.Location.Section
	}
	return fmt.Sprintf("[%s] (%s) %s", f.RuleID, loc, f.Message)
}

// spliceTestPlan replaces the text of .phaseArtifacts.testPlan[<component>] in place
// with the record exactly as given (re-indented, same escaping as the record), leaving
// every other byte of the committed document untouched. A codec decode/encode
// round-trip is NOT used for the write: it is lossy against the committed document (it
// drops fields and the project id), so only the gate reads through the codec.
func spliceTestPlan(raw []byte, component string, rec []byte) ([]byte, error) {
	doc := string(raw)
	const section = "\n    \"testPlan\": {\n"
	at := strings.Index(doc, section)
	if at < 0 {
		return nil, fmt.Errorf("no .phaseArtifacts.testPlan object in the document")
	}
	var b bytes.Buffer
	if err := json.Indent(&b, bytes.TrimSpace(rec), "      ", "  "); err != nil {
		return nil, err
	}
	entry := "      \"" + component + "\": " + b.String()
	open := "\n      \"" + component + "\": {"
	objEnd := strings.Index(doc[at+len(section)-1:], "\n    }")
	if objEnd < 0 {
		return nil, fmt.Errorf("unterminated .phaseArtifacts.testPlan object")
	}
	start := strings.Index(doc[at:at+len(section)-1+objEnd], open)
	if start < 0 {
		return insertTestPlan(doc, at+len(section)-1, component, entry)
	}
	start += at + 1
	end := strings.Index(doc[start:], "\n      }")
	if end < 0 {
		return nil, fmt.Errorf("unterminated testPlan entry for %s", component)
	}
	end += start + len("\n      }")
	return []byte(doc[:start] + entry + doc[end:]), nil
}

// insertTestPlan adds the entry for a component that has no testPlan key yet, at its
// sorted position among the object's keys (the committed document keeps them sorted).
// body is the index of the newline that opens the object's first key line.
func insertTestPlan(doc string, body int, component, entry string) ([]byte, error) {
	closeAt := strings.Index(doc[body:], "\n    }")
	if closeAt < 0 {
		return nil, fmt.Errorf("unterminated .phaseArtifacts.testPlan object")
	}
	closeAt += body
	const keyLine = "\n      \""
	for pos := body; pos < closeAt; {
		k := strings.Index(doc[pos:closeAt], keyLine)
		if k < 0 {
			break
		}
		k += pos
		name := doc[k+len(keyLine):]
		name = name[:strings.IndexByte(name, '"')]
		if name > component {
			return []byte(doc[:k+1] + entry + ",\n" + doc[k+1:]), nil
		}
		pos = k + len(keyLine)
	}
	return []byte(doc[:closeAt] + ",\n" + entry + doc[closeAt:]), nil
}
