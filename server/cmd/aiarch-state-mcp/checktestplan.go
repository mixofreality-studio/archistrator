package main

// checktestplan.go — checkTestPlan, the no-write dry run of a plan's record. The test engineer fills
// the contract's plan form (getTestPlanForm), calls this until it reports nothing, then records the
// fill once with recordPhaseArtifact. Without partial it is the plan's gate and nothing else
// (gateFor, recordtestplan.go: the plan gate, and for the acceptance plan also the whole-document
// gate and the vacuous refusal): recordPhaseArtifact calls the same function, so a fill this verb
// passes is one the record admits, and a finding it reports is the one the record refuses with. With
// partial, the holes not filled yet are one summary finding instead of one each, so a large form can be
// filled scenario by scenario; the record never takes a partial fill. It never writes: not the
// document, not the checkout, not a refusal sidecar.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/appgen"
	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/testgen"
	projectmodel "github.com/mixofreality-studio/archistrator-platform/framework-go-projectmodel"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// checkTestPlanInput is the dry run's input: the contract whose form the fill answers, the fill
// exactly as recordPhaseArtifact's testPlan field takes it (inline, or the file at fillPath, exactly
// one: fillpath.go), and whether holes may still be missing.
type checkTestPlanInput struct {
	Contract string          `json:"contract"`
	Fill     json.RawMessage `json:"fill"`
	FillPath string          `json:"fillPath"`
	Partial  bool            `json:"partial"`
}

// checkTestPlanTool is the verb's name on the aiarch-state MCP server.
const checkTestPlanTool = "checkTestPlan"

// checkTestPlanDescription is the verb's description.
const checkTestPlanDescription = "Check a fill of a contract's plan form (getTestPlanForm) without writing it. Returns every finding at once, grouped by hole. " +
	"Pass the fill by fillPath: write it once to " + fillDir + "/<contract key>.json, Edit it between checks, and name that path (an inline fill is still taken, never both). " +
	"With partial: true the holes you have not filled yet are counted in one line, so you can fill the form scenario by scenario. " +
	"Call it until it reports nothing without partial, then record the fill once with recordPhaseArtifact (mapKey the contract key, or acceptance, and the same fillPath)."

// registerCheckTestPlan registers the verb. The fill reaches the gate as the exact bytes the caller
// sent (the low-level AddTool leaves the arguments alone), as the record verb's plan does.
func registerCheckTestPlan(srv *mcp.Server, s *Session) {
	tool := &mcp.Tool{
		Name:        checkTestPlanTool,
		Description: checkTestPlanDescription,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"contract": map[string]any{"type": "string", "description": "the serviceContracts key whose plan form the fill answers (exactly the mapKey recordPhaseArtifact takes), or " + testplan.AcceptanceKey + " for the acceptance plan"},
				"fill":     map[string]any{"type": "object", "description": "the fill inline, the same payload recordPhaseArtifact's testPlan field takes: " + testPlanShape + "; exclusive with fillPath"},
				"fillPath": map[string]any{"type": "string", "description": fillPathDoc},
				"partial":  map[string]any{"type": "boolean", "description": "true while you fill the form part by part: the missing holes are one summary line"},
			},
			"required":             []string{"contract"},
			"additionalProperties": false,
		},
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}
	srv.AddTool(tool, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fail := func(err error) (*mcp.CallToolResult, error) {
			var res mcp.CallToolResult
			res.SetError(err)
			return &res, nil
		}
		var in checkTestPlanInput
		dec := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return fail(fmt.Errorf("validating \"arguments\": %w", err))
		}
		out, err := s.checkTestPlan(in)
		if err != nil {
			return fail(err)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil
	})
}

// checkTestPlan runs the plan gate over the checkout's document with the fill in it and reports what
// it finds. It writes nothing to the document; the fill is kept for a retry (keepFill).
func (s *Session) checkTestPlan(in checkTestPlanInput) (string, error) {
	key := strings.TrimSpace(in.Contract)
	if key == "" {
		return "", fmt.Errorf("checkTestPlan needs the contract whose plan form the fill answers")
	}
	_, raw, err := s.readProject()
	if err != nil {
		return "", err
	}
	if err := planKeyRefusal(raw, key); err != nil {
		return "", err
	}
	fill, err := s.fillArg("checkTestPlan", in.Fill, in.FillPath)
	if err != nil {
		return "", err
	}
	s.keepFill(key, fill)
	var v planVerdict
	if in.Partial {
		v, err = partialPlanGate(raw, key, fill)
	} else {
		v, err = gateFor(raw, key, fill)
	}
	if err != nil {
		return "", err
	}
	// What blocks the plan, which its own gate never reports: built only when no Error of the verdict is
	// the plan's own (step 7 acts on it only then; it costs a whole-document run), changing no verdict.
	// The acceptance verdict also carries the document's design Errors, which the section lists too.
	blocked := ""
	if ownErrorFree(v) {
		blocked = s.blockedSection(v.candidate, key)
	}
	if len(v.errors) > 0 {
		return fmt.Sprintf("%d finding(s); fix them all, then call checkTestPlan again:\n%s", len(v.errors), renderPlanFindings(v.errors, v.typedErrors)) + blocked, nil
	}
	if in.Partial {
		return "No findings, and no hole is missing: check once more without partial, then record." + warningsNote(v) + blocked, nil
	}
	// What recordPhaseArtifact also holds the candidate to, in its order, without writing: every
	// generator loads the state through projectmodel.Load, the server reads it back, Tier 1.
	if _, err := projectmodel.Load(v.candidate); err != nil {
		return "", fmt.Errorf("the test plan would leave a state no generator can load; fix every problem below and check again:\n%w", err)
	}
	if _, _, err := projectstate.DecodeProjectJSON(v.candidate, s.ProjectID); err != nil {
		return "", fmt.Errorf("the test plan change would be rejected by the server on read-back: %w", err)
	}
	if err := s.admitTier1("test plan", v.candidate, string(appgen.KindTestPlan)); err != nil {
		return "", err
	}
	return "No findings: the plan passes. Record it once with recordPhaseArtifact." + warningsNote(v) + blocked, nil
}

// warningsNote lists the verdict's warnings, which refuse nothing.
func warningsNote(v planVerdict) string {
	if len(v.warnings) == 0 {
		return ""
	}
	return fmt.Sprintf("\n%d warning(s), which refuse nothing:\n%s", len(v.warnings), renderPlanFindings(v.warnings, v.typedWarnings))
}

// partialPlanGate is planGate with the holes not filled yet summarized (testplan.CheckOptions.Partial):
// testplan.Check over the candidate document with phase 7 and the recorded fills, as
// validate.PlanWriteGate runs it, keeping the findings that gate keeps (the plan's and the platform's,
// never a design artifact's), under the same plan write policies (planWritePolicies: no waivers).
func partialPlanGate(raw []byte, key string, fill json.RawMessage) (planVerdict, error) {
	candidate, err := projectstate.WithPlan(raw, key, fill)
	if err != nil {
		return planVerdict{}, err
	}
	p, ok, err := methodcheck.DecodeProject(candidate)
	if err != nil || !ok {
		return planVerdict{}, fmt.Errorf("the test plan gate: the document does not load: ok=%v %w", ok, err)
	}
	proj, ok, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil || !ok {
		return planVerdict{}, fmt.Errorf("the test plan gate: decode the document: ok=%v %w", ok, err)
	}
	fs := testplan.Check(p, key, fill, testplan.CheckOptions{Partial: true, Tier1: testgen.Tier1(candidate), Plans: testplan.RecordedFills(candidate)})
	var findings []methodcheck.Finding
	var typed typedIndex
	for i := range fs {
		if designOwned(fs[i]) {
			continue
		}
		findings = append(findings, fs[i].ToMethodcheck())
		typed = append(typed, &fs[i])
	}
	return splitVerdict(candidate, planWritePolicies(proj, findings), typed), nil
}

// designOwned: a finding a design artifact owns (the use cases', a detailed design's, the
// architecture's), which the whole-document gate reports and which never refuses a plan.
func designOwned(f testplan.Finding) bool {
	switch f.Owner().(type) {
	case testplan.UseCases, testplan.DetailedDesign, testplan.Architecture:
		return true
	case testplan.ThisPlan, testplan.Platform:
	}
	return false
}

// renderPlanFindings groups the findings by hole (SPEC §5.8), one "hole <id>:" block each, in the order
// the holes first appear; the findings on no hole (the record's own fields, a contract) come under
// "plan:". The typed finding each was rendered from names its hole.
func renderPlanFindings(fs []methodcheck.Finding, typed typedIndex) string {
	var order []string
	groups := map[string][]methodcheck.Finding{}
	for i, f := range fs {
		id := ""
		if t, ok := typed.at(i); ok {
			if h, isHole := t.At().(testplan.HoleLocus); isHole && h.Hole != testplan.RecordHole {
				id = string(h.Hole)
			}
		}
		if _, ok := groups[id]; !ok {
			order = append(order, id)
		}
		groups[id] = append(groups[id], f)
	}
	var b strings.Builder
	for _, id := range order {
		if id == "" {
			b.WriteString("plan:\n")
		} else {
			fmt.Fprintf(&b, "hole %s:\n", id)
		}
		b.WriteString(formatFindings(groups[id]))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
