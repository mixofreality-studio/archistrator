package main

// testplanform.go — getTestPlanForm, the engineer's generated plan form (SPEC §5.8). The form is a
// pure function of committed state, never stored: testplan.Form over the checkout's document, with
// each scenario's path rendered for reading and the context the values come from (the contract, the
// component's SRS, the glossary, the use cases' names) attached. The engineer fills it and checks
// the fill with checkTestPlan; the gate judges the fill against this very form.

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
)

// getTestPlanFormTool is the verb's name on the aiarch-state MCP server.
const getTestPlanFormTool = "getTestPlanForm"

// getTestPlanFormDescription is the verb's description.
const getTestPlanFormDescription = "Return the generated plan form of a contract (or of the acceptance plan): every hole the test plan must answer, " +
	"grouped by scenario, with each scenario's path, guards and steps, each hole's accepted fill kinds, schema, options and ref targets, " +
	"and the context the values come from (the contract, the SRS, the glossary, the use cases). " +
	"Fill every hole (holes keyed by hole id, principals keyed by the form's actors, formDigest copied from the form), check the fill with checkTestPlan, " +
	"then record it with recordPhaseArtifact under the contract key."

// getTestPlanFormInput names the contract whose form to return.
type getTestPlanFormInput struct {
	Contract string `json:"contract" jsonschema:"the serviceContracts key whose plan form to return (exactly the mapKey recordPhaseArtifact takes), or acceptance for the acceptance plan"`
}

// getTestPlanForm is testplan.Form of the contract over the checkout's document, as JSON.
func (s *Session) getTestPlanForm(in getTestPlanFormInput) (string, error) {
	key := strings.TrimSpace(in.Contract)
	if key == "" {
		return "", fmt.Errorf("getTestPlanForm needs the contract whose plan form to return")
	}
	_, raw, err := s.readProject()
	if err != nil {
		return "", err
	}
	if err := planKeyRefusal(raw, key); err != nil {
		return "", err
	}
	p, ok, err := methodcheck.DecodeProject(raw)
	if err != nil || !ok {
		return "", fmt.Errorf("the committed project state does not load: ok=%v %w", ok, err)
	}
	form, err := testplan.Form(p, key)
	if err != nil {
		return "", fmt.Errorf("the plan form of %s cannot be derived from the committed design: %w", key, err)
	}
	b, err := json.Marshal(form)
	if err != nil {
		return "", fmt.Errorf("encode the plan form of %s: %w", key, err)
	}
	return string(b), nil
}
