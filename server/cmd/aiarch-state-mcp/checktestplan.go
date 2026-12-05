package main

// checktestplan.go — checkTestPlan, the no-write dry run of the test plan record. The test engineer
// calls it until a plan has no findings, then records the plan once with recordPhaseArtifact. It is
// planGate (recordtestplan.go) and nothing else: recordPhaseArtifact calls the same function, so a
// plan this verb passes is a plan the record verb's plan gate admits, and a finding it reports is
// the one the record would refuse with. It never writes: not the document, not the checkout, not a
// refusal sidecar.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/appgen"
	projectmodel "github.com/mixofreality-studio/archistrator-platform/framework-go-projectmodel"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// checkTestPlanInput is the dry run's input: the component the plan is for, and the plan record
// exactly as recordPhaseArtifact's testPlan field takes it.
type checkTestPlanInput struct {
	Component string          `json:"component" jsonschema:"the component the plan is for (its contract key, or its slot-5 id); the same name recordPhaseArtifact takes as mapKey"`
	Plan      json.RawMessage `json:"plan" jsonschema:"the test plan record, the same payload recordPhaseArtifact's testPlan field takes"`
}

// checkTestPlanTool is the verb's name on the aiarch-state MCP server.
const checkTestPlanTool = "checkTestPlan"

// checkTestPlanDescription is the verb's description.
const checkTestPlanDescription = "Check a test plan without writing it. Returns every finding at once, grouped by scenario. " +
	"Call it until it reports nothing, then record the plan once with recordPhaseArtifact."

// registerCheckTestPlan registers the verb. The plan reaches the gate as the exact bytes the caller
// sent (the low-level AddTool leaves the arguments alone), as the record verb's plan does.
func registerCheckTestPlan(srv *mcp.Server, s *Session) {
	tool := &mcp.Tool{
		Name:        checkTestPlanTool,
		Description: checkTestPlanDescription,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"component": map[string]any{"type": "string", "description": "the component the plan is for: its contract key, or its slot-5 id (the name recordPhaseArtifact takes as mapKey)"},
				"plan":      map[string]any{"type": "object", "description": "the test plan record, the same payload recordPhaseArtifact's testPlan field takes; its shape is " + testPlanShape},
			},
			"required":             []string{"component", "plan"},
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
		if p := bytes.TrimSpace(in.Plan); len(p) == 0 || p[0] != '{' {
			return fail(fmt.Errorf("validating \"arguments\": \"plan\" must be a JSON object"))
		}
		out, err := s.checkTestPlan(in)
		if err != nil {
			return fail(err)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil
	})
}

// checkTestPlan runs the plan gate over the checkout's document and reports what it finds. It
// writes nothing.
func (s *Session) checkTestPlan(in checkTestPlanInput) (string, error) {
	component := strings.TrimSpace(in.Component)
	if component == "" {
		return "", fmt.Errorf("checkTestPlan needs the component the plan is for")
	}
	if len(strings.TrimSpace(string(in.Plan))) == 0 {
		return "", fmt.Errorf("checkTestPlan needs the plan record")
	}
	_, raw, err := s.readProject()
	if err != nil {
		return "", err
	}
	// gatePlanDoc is planGate's body, which also hands back the candidate document the record verb
	// goes on to hold to the generators.
	_, _, candidate, findings, err := gatePlanDoc(raw, component, in.Plan)
	if err != nil {
		return "", err
	}
	if len(findings) > 0 {
		return fmt.Sprintf("%d finding(s); fix them all, then call checkTestPlan again:\n%s", len(findings), renderPlanFindings(findings)), nil
	}
	// What recordPhaseArtifact also holds the candidate to, in its order, without writing: every
	// generator loads the state through projectmodel.Load, the whole-document write gate, Tier 1.
	if _, err := projectmodel.Load(candidate); err != nil {
		return "", fmt.Errorf("the test plan would leave a state no generator can load; fix every problem below and check again:\n%w", err)
	}
	proj, _, err := projectstate.DecodeProjectJSON(candidate, s.ProjectID)
	if err != nil {
		return "", fmt.Errorf("the test plan change would be rejected by the server on read-back: %w", err)
	}
	existing, err := writeGateErrors(candidate, proj)
	if err != nil {
		return "", err
	}
	if err := s.admitTier1("test plan", candidate, string(appgen.KindTestPlan)); err != nil {
		return "", err
	}
	if len(existing) > 0 {
		return fmt.Sprintf("The plan has no findings of its own, but the record will be refused until these existing findings are cleared:\n%s", formatFindings(existing)), nil
	}
	return "No findings: the plan passes. Record it once with recordPhaseArtifact.", nil
}

// unboundSummaryMarker is what a TP-BOUND "no binding" finding's message carries.
const unboundSummaryMarker = " has no binding for scenario "

var (
	// stepSection is how a finding on one step is led, in its location or its message: "<component> <scenario> step <n>[ probe ...]".
	stepSection = regexp.MustCompile(`^\S+ (\S+) step \d+`)
	// boundMessage is a finding on one binding named in its message: binds "<id>" twice, binds unknown scenario "<id>".
	boundMessage = regexp.MustCompile(`binds (?:unknown scenario )?"([^"]+)"`)
	// unboundMessage is a TP-BOUND finding on a scenario with no binding.
	unboundMessage = regexp.MustCompile(`has no binding for scenario (\S+)$`)
)

// findingScenario is the scenario a finding is about ("" when it is about the plan as a whole).
func findingScenario(f methodcheck.Finding) string {
	if f.Location != nil {
		if m := stepSection.FindStringSubmatch(f.Location.Section); m != nil {
			return m[1]
		}
	}
	if m := stepSection.FindStringSubmatch(f.Message); m != nil {
		return m[1]
	}
	for _, re := range []*regexp.Regexp{boundMessage, unboundMessage} {
		if m := re.FindStringSubmatch(f.Message); m != nil {
			return m[1]
		}
	}
	return ""
}

// renderPlanFindings groups the findings by scenario, one "scenario <id>:" block each, in the order
// the scenarios first appear; the findings about the plan as a whole come under "plan:". While any
// finding other than a TP-BOUND "no binding" one exists, those collapse to one line: the verdict is
// unchanged, only the text shrinks, and the unbound scenarios are listed once the rest is fixed.
func renderPlanFindings(fs []methodcheck.Finding) string {
	isUnbound := func(f methodcheck.Finding) bool {
		return f.RuleID == "TP-BOUND" && strings.Contains(f.Message, unboundSummaryMarker)
	}
	var unbound int
	for _, f := range fs {
		if isUnbound(f) {
			unbound++
		}
	}
	collapse := unbound > 0 && unbound < len(fs)
	var order []string
	groups := map[string][]methodcheck.Finding{}
	for _, f := range fs {
		if collapse && isUnbound(f) {
			continue
		}
		id := findingScenario(f)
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
			fmt.Fprintf(&b, "scenario %s:\n", id)
		}
		b.WriteString(formatFindings(groups[id]))
		b.WriteString("\n")
	}
	if collapse {
		fmt.Fprintf(&b, "%d scenarios have no binding yet (listed once the findings above are fixed)\n", unbound)
	}
	return strings.TrimRight(b.String(), "\n")
}

// planGateRefusal holds a testPlan payload of recordPhaseArtifact to planGate, the gate
// checkTestPlan runs, over the checkout's document. nil means the plan is admitted.
func (s *Session) planGateRefusal(mapKey string, payload map[string]any) error {
	var rec json.RawMessage
	for k, v := range payload {
		if !strings.EqualFold(k, "testPlan") {
			continue
		}
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("re-encode the test plan: %w", err)
		}
		rec = b
	}
	_, raw, err := s.readProject()
	if err != nil {
		return err
	}
	findings, err := planGate(raw, strings.TrimSpace(mapKey), rec)
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return fmt.Errorf("the test plan violates %d Method rule(s) that the required CI check enforces — fix them and record again:\n%s", len(findings), renderPlanFindings(findings))
	}
	return nil
}
