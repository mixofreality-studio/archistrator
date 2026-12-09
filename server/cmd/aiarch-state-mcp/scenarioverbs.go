package main

// scenarioverbs.go holds the SCENARIO read verbs: the PM's use-case coverage table and the
// residual acceptance variants, each derived on read from the checked-out project.json. The
// test engineer reads no scenario list: it fills the contract's generated plan form
// (getTestPlanForm, testplanform.go), which lays the projected scenarios out as holes.

import (
	"encoding/json"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/scenario"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// acceptanceResidualEntry is one residual acceptance variant and why it is residual, as the verb
// reports it: the reason is the {kind, model} envelope every sum type travels in.
type acceptanceResidualEntry struct {
	Scenario string           `json:"scenario"`
	Reason   acceptanceReason `json:"reason"`
}

type acceptanceReason struct {
	Kind  string `json:"kind"`
	Model any    `json:"model"`
}

// reasonOf is a residual reason as its envelope. The switch is exhaustive over the sealed
// scenario.ResidualReason (gochecksumtype), so a new reason cannot reach an agent unnamed.
func reasonOf(r scenario.ResidualReason) acceptanceReason {
	switch v := r.(type) {
	case scenario.CrossClient:
		return acceptanceReason{Kind: "crossClient", Model: struct {
			Clients []string `json:"clients"`
		}{v.Clients}}
	case scenario.EventEntered:
		return acceptanceReason{Kind: "eventEntered", Model: struct {
			Node string `json:"node"`
		}{v.Node}}
	case scenario.LaterOutcome:
		return acceptanceReason{Kind: "laterOutcome", Model: struct {
			OutcomeNode   string `json:"outcomeNode"`
			AfterStimulus string `json:"afterStimulus"`
		}{v.OutcomeNode, v.AfterStimulus}}
	}
	return acceptanceReason{}
}

// getUseCaseCoverage is the PM's coverage read (FPC Task 2.14): for the core use cases the critique is
// judging, one table row per derived path — the door the actor enters through, the replies the actor
// is told (each sendSignal label verbatim, with its addressee) and the derivation's defect codes. It is derived on read from the DRAFT
// slot (the critique judges a draft that is not committed yet) over the committed System, through the
// same projectstate derivation the delivery Manager's useCaseCoverage view serves the webApp, so the PM
// and the reviewer read one table. Nothing is stored.
func (s *Session) getUseCaseCoverage() (string, error) {
	p, _, err := s.readProject()
	if err != nil {
		return "", err
	}
	cov, err := projectstate.UseCaseCoverageOf(&p, true)
	if err != nil {
		return "", err
	}
	if len(cov) == 0 {
		return "No use case on this branch derives a path yet: the core use cases carry no activity diagram, so there is no coverage to judge.", nil
	}
	return projectstate.RenderCoverageTable(cov), nil
}

// listAcceptanceScenarios returns the acceptance variants no single client plan covers (the
// residual the acceptance test plan binds, and nothing else), as canonical scenarios, with each
// variant's reason. An empty residual is an empty list, not an error: a project whose paths every
// client plan covers has nothing to accept beyond them.
func (s *Session) listAcceptanceScenarios() (string, error) {
	p, _, err := s.readProject()
	if err != nil {
		return "", err
	}
	scenarios, err := projectstate.AcceptanceScenarios(&p)
	if err != nil {
		return "", err
	}
	residual, err := projectstate.AcceptanceResidual(&p)
	if err != nil {
		return "", err
	}
	canonical, err := scenario.CanonicalJSON(scenarios)
	if err != nil {
		return "", err
	}
	entries := make([]acceptanceResidualEntry, 0, len(residual))
	for _, r := range residual {
		entries = append(entries, acceptanceResidualEntry{Scenario: r.Scenario, Reason: reasonOf(r.Reason)})
	}
	out, err := json.Marshal(struct {
		Scenarios json.RawMessage           `json:"scenarios"`
		Residual  []acceptanceResidualEntry `json:"residual"`
	}{canonical, entries})
	if err != nil {
		return "", err
	}
	return string(out), nil
}
