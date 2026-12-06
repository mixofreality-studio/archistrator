package main

// planblocker.go — reportPlanBlocker (SPEC §9), the test engineer's route back upstream. A plan the
// design keeps from being written honestly is reported, never forced: the server admits the report
// only if it is true, and the delivery Manager then routes each finding to its owner instead of the
// task failing. "True" is checked here, over a fresh run, and is the whole defence: an agent cannot
// escape a finding its own plan owns by calling this verb.
//
//   - The plan the agent offers must have no finding of its own: it is held to the record verb's own
//     plan gate (gatePlanDoc), and in S5 every methodcheck TP-*/ATP-* finding located in it is the
//     plan's (Owner ThisPlan, preflight F-14).
//   - Every finding the report names, "<code>@<locus>", must be a finding of a fresh validate.Run over
//     the committed state with that plan in it, and an Error.
//   - No finding of that run may be owned by the plan (Owner ThisPlan).
//
// The verb stamps the attempt and, per named finding, its message and its route (RouteByOwner), so the
// Manager reads a route it never has to guess and an agent can neither report for another attempt nor
// choose where its report goes. A platform gap also files a platform defect: no artifact of the project
// can clear it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// reportPlanBlockerTool is the verb's name on the aiarch-state MCP server.
const reportPlanBlockerTool = "reportPlanBlocker"

// reportPlanBlockerDescription is the verb's description.
const reportPlanBlockerDescription = "Report that THIS task's test plan is blocked only by design findings it cannot fix: a contract, a dynamic view, a use case or the platform must change first. " +
	"Pass the best plan you have (it must have no finding of its own: check it with checkTestPlan first), each blocking finding as <code>@<locus> exactly as the run names it " +
	"(e.g. OBS-E/no-reader@contract messageBus op Publish), and why the plan cannot be written honestly until they clear. " +
	"The server re-runs the gates and admits the report only if every named finding exists and no finding is the plan's own; the system then routes each finding to its owner and re-dispatches this task once it is fixed. " +
	"Call publishDraft after it, and finish without recording a plan."

// maxRefsListed caps the run's finding references a refusal lists.
const maxRefsListed = 20

// reportPlanBlockerInput is the stp's report. The attempt and the routes are not inputs: the verb
// stamps them.
type reportPlanBlockerInput struct {
	Contract string          `json:"contract"`
	Plan     json.RawMessage `json:"plan"`
	// FindingRefs name findings as "<code>@<locus>": Code already carries the family
	// ("OBS-E/no-reader"), and the locus is the finding's location section (preflight F-14).
	FindingRefs []string `json:"findingRefs"`
	Rationale   string   `json:"rationale"`
}

// registerReportPlanBlocker registers the verb with an explicit schema, so the plan reaches the gate
// as the exact bytes the caller sent (as checkTestPlan's does).
func registerReportPlanBlocker(srv *mcp.Server, s *Session) {
	tool := &mcp.Tool{
		Name:        reportPlanBlockerTool,
		Description: reportPlanBlockerDescription,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"contract":    map[string]any{"type": "string", "description": "the contract key whose test plan is blocked (one of this activity's contracts)"},
				"plan":        map[string]any{"type": "object", "description": "the best plan you can write, the same payload recordPhaseArtifact's testPlan field takes; it must have no finding of its own"},
				"findingRefs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "each blocking finding as <code>@<locus>, exactly as the gate names it"},
				"rationale":   map[string]any{"type": "string", "description": "why the plan cannot be written honestly until the named findings are cleared"},
			},
			"required":             []string{"contract", "plan", "findingRefs", "rationale"},
			"additionalProperties": false,
		},
	}
	srv.AddTool(tool, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fail := func(err error) (*mcp.CallToolResult, error) {
			var res mcp.CallToolResult
			res.SetError(err)
			return &res, nil
		}
		var in reportPlanBlockerInput
		dec := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return fail(fmt.Errorf("validating \"arguments\": %w", err))
		}
		out, err := s.reportPlanBlocker(in)
		if err != nil {
			return fail(err)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil
	})
}

// reportPlanBlocker admits and files the stp's report (see the file comment for what it is held to).
func (s *Session) reportPlanBlocker(in reportPlanBlockerInput) (string, error) {
	revision := strings.TrimSpace(os.Getenv(envRevision))
	if s.ActivityID == "" || s.TaskID == "" || revision == "" {
		return "", fmt.Errorf("reportPlanBlocker needs the ambient activity, task and attempt; this job has none")
	}
	in.Contract, in.Rationale = strings.TrimSpace(in.Contract), strings.TrimSpace(in.Rationale)
	if in.Rationale == "" {
		return "", fmt.Errorf("reportPlanBlocker needs a rationale: why the plan cannot be written honestly until the named findings clear")
	}
	if len(in.FindingRefs) == 0 {
		return "", fmt.Errorf("reportPlanBlocker needs the findings that block the plan, each as <code>@<locus>")
	}
	if p := bytes.TrimSpace(in.Plan); len(p) == 0 || p[0] != '{' {
		return "", fmt.Errorf("reportPlanBlocker needs the plan you would record, as a JSON object")
	}
	proj, raw, err := s.readProject()
	if err != nil {
		return "", err
	}
	if err := s.refuseNonPlanTask(&proj); err != nil {
		return "", err
	}
	own, err := componentContracts(&proj, s.ComponentID)
	if err != nil {
		return "", err
	}
	if !slices.Contains(own, in.Contract) {
		return "", fmt.Errorf("contract %q is not one of this activity's contracts: %s", in.Contract, strings.Join(own, ", "))
	}
	named, err := admitPlanBlockerOn(raw, in)
	if err != nil {
		return "", err
	}
	report := projectstate.PlanBlockerReport{
		ID: projectstate.PlanBlockerID(revision, in.Contract), Activity: s.ActivityID, Task: s.TaskID, Revision: revision,
		Contract: in.Contract, Rationale: in.Rationale,
	}
	for _, f := range named {
		report.Findings = append(report.Findings, projectstate.PlanBlockerFinding{
			Ref: f.ref, Message: f.text, Route: projectstate.RouteByOwner(routeSelf(f.owner, own, in.Contract), f.owner),
		})
	}
	if err := s.applyEvidenceMutation("plan blocker report", func(p *projectstate.Project) error {
		projectstate.UpsertPlanBlocker(p, report)
		filePlatformDefects(p, report)
		return nil
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("The report naming %d finding(s) was admitted and recorded. Call publishDraft, then finish without recording a plan: "+
		"the system routes each finding to its owner and re-dispatches this task once it is fixed.", len(named)), nil
}

// refuseNonPlanTask refuses the verb outside a lifecycle task that drafts a test plan.
func (s *Session) refuseNonPlanTask(p *projectstate.Project) error {
	lc, err := projectstate.ActivityLifecycle(p, s.ActivityID)
	if err != nil {
		return err
	}
	for _, t := range lc.Tasks {
		if t.ID == s.TaskID && projectstate.IsTestPlanTask(t) {
			return nil
		}
	}
	return fmt.Errorf("reportPlanBlocker is a test-plan task's verb, and task %q of activity %s drafts no test plan", s.TaskID, s.ActivityID)
}

// admitPlanBlockerOn holds the report to the gates over raw, the committed document: the plan the
// report offers must pass its own plan gate, and the named findings are admitted over a fresh
// whole-document run with that plan in it.
func admitPlanBlockerOn(raw []byte, in reportPlanBlockerInput) ([]blockerFinding, error) {
	_, _, candidate, planErrs, err := gatePlanDoc(raw, in.Contract, in.Plan)
	if err != nil {
		return nil, err
	}
	if len(planErrs) > 0 {
		return nil, fmt.Errorf("the plan has %d finding(s) of its own, which only the plan can clear: a plan finding is never a blocker. Fix them (checkTestPlan) and report again only if design findings remain:\n%s",
			len(planErrs), renderPlanFindings(planErrs))
	}
	r, err := validate.Run(candidate, validateOptions())
	if err != nil {
		return nil, fmt.Errorf("the Method coherence check failed: %w", err)
	}
	return admitPlanBlocker(blockerFindings(r.Plan), in.FindingRefs)
}

// blockerFinding is a typed finding as the admission reads it.
type blockerFinding struct {
	// ref is "<code>@<locus>".
	ref   string
	owner testplan.Owner
	// isError is whether the finding fails the gate (every testplan finding but STALE-EXTRA).
	isError bool
	// text is the finding's message with its owner and typed remedies: the change request.
	text string
}

// blockerFindings is each typed finding of a run as the admission reads it.
func blockerFindings(fs []testplan.Finding) []blockerFinding {
	out := make([]blockerFinding, 0, len(fs))
	for _, f := range fs {
		m := f.ToMethodcheck()
		out = append(out, blockerFinding{
			ref: findingRef(f.Code, m), owner: f.Owner(), isError: m.Severity == methodcheck.SeverityError,
			text: f.Code + " at " + sectionOf(m) + ": " + f.Message() + " (" + typedText(f) + ")",
		})
	}
	return out
}

// findingRef is the reference a report names a finding by: its code, then its location section.
func findingRef(code string, m methodcheck.Finding) string {
	return code + "@" + sectionOf(m)
}

// admitPlanBlocker admits a report iff no Error finding of the run is the plan's own and every named
// reference is an Error finding of the run; it returns the named findings, once each, in the order
// they were named.
func admitPlanBlocker(run []blockerFinding, refs []string) ([]blockerFinding, error) {
	var planOwned []string
	byRef := make(map[string]blockerFinding, len(run))
	for _, f := range run {
		if _, mine := f.owner.(testplan.ThisPlan); mine && f.isError {
			planOwned = append(planOwned, f.ref)
		}
		if _, seen := byRef[f.ref]; !seen {
			byRef[f.ref] = f
		}
	}
	if len(planOwned) > 0 {
		return nil, fmt.Errorf("the plan owns %d finding(s), which only the plan can clear, so it is not blocked: %s",
			len(planOwned), strings.Join(planOwned, "; "))
	}
	var named []blockerFinding
	seen := map[string]bool{}
	for _, raw := range refs {
		ref := strings.TrimSpace(raw)
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		f, ok := byRef[ref]
		if !ok {
			return nil, fmt.Errorf("no finding of the current run is %q; the run's findings are: %s", ref, refList(run))
		}
		if !f.isError {
			return nil, fmt.Errorf("%q is a warning, which blocks nothing", ref)
		}
		named = append(named, f)
	}
	if len(named) == 0 {
		return nil, fmt.Errorf("the report names no finding; name each blocking finding as <code>@<locus>")
	}
	return named, nil
}

// refList is the run's Error finding references, capped at maxRefsListed, or "none".
func refList(run []blockerFinding) string {
	var refs []string
	for _, f := range run {
		if f.isError && !slices.Contains(refs, f.ref) {
			refs = append(refs, f.ref)
		}
	}
	if len(refs) == 0 {
		return "none"
	}
	if n := len(refs); n > maxRefsListed {
		return strings.Join(refs[:maxRefsListed], "; ") + fmt.Sprintf("; and %d more", n-maxRefsListed)
	}
	return strings.Join(refs, "; ")
}

// routeSelf is the contract RouteByOwner compares a detailed-design owner with: the owner's own
// contract when it is one of the reporting component's facets (its own design), else the reported
// contract.
func routeSelf(o testplan.Owner, own []string, reported string) string {
	if d, ok := o.(testplan.DetailedDesign); ok && slices.Contains(own, d.Component) {
		return d.Component
	}
	return reported
}

// filePlatformDefects files a platform defect for every platform gap the report routes: no artifact of
// the project can clear one, so the platform must. One defect per attempt and capability.
func filePlatformDefects(p *projectstate.Project, r projectstate.PlanBlockerReport) {
	for _, f := range r.Findings {
		stop, ok := f.Route.(*projectstate.PlatformStop)
		if !ok {
			continue
		}
		if p.TestingState == nil {
			p.TestingState = &projectstate.TestingState{}
		}
		id := "platform-gap:" + r.Revision + ":" + stop.Capability
		if slices.ContainsFunc(p.TestingState.Defects, func(d projectstate.DefectRecord) bool { return d.ID == id }) {
			continue
		}
		now := time.Now().UTC()
		p.TestingState.Defects = append(p.TestingState.Defects, projectstate.DefectRecord{
			ID: id, Title: "Platform gap: the harness lacks " + stop.Capability, Severity: "high", FiledAt: &now,
			Note: "reported by " + r.Activity + "/" + r.Task + " (" + r.Revision + ") on the " + r.Contract + " test plan: " + f.Message,
		})
	}
}
