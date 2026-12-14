package main

// planblocker.go — reportPlanBlocker (SPEC §9), the test engineer's route back upstream. A plan the
// design keeps from being written honestly is reported, never forced: the server admits the report
// only if it is true, and the delivery Manager then routes each finding to its owner instead of the
// task failing. "True" is checked here, over a fresh run, and is the whole defence: an agent cannot
// escape a finding its own plan owns by calling this verb.
//
//   - The plan the agent offers must have no finding of its own: it is held to the record verb's own
//     plan gate (planGate), and no Error it locates in the fill may be the plan's (Owner ThisPlan); a
//     platform gap there (a generator that cannot emit the fill) is a blocker like a design finding.
//   - Every finding the report names, "<code>@<locus>", must be a finding of a fresh validate.Run over
//     the committed state with that plan in it, and an Error.
//   - No finding of that run may be owned by the plan (Owner ThisPlan).
//
//
// A form-gap claim (FORM-GAP/...) is no finding of that run: it is verified against the contract's plan
// form and owned by the platform (projectstate.AdmitPlanBlocker).
//
// The verb stamps the attempt and, per named finding, its message and its route (RouteByOwner), so the
// Manager reads a route it never has to guess and an agent can neither report for another attempt nor
// choose where its report goes. A platform gap also files a platform defect: no artifact of the project
// can clear it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// reportPlanBlockerTool is the verb's name on the aiarch-state MCP server.
const reportPlanBlockerTool = "reportPlanBlocker"

// reportPlanBlockerDescription is the verb's description.
const reportPlanBlockerDescription = "Report that THIS task's test plan is blocked only by design findings it cannot fix: a contract, a dynamic view, a use case or the platform must change first. " +
	"Pass the best plan you have by fillPath, the " + fillDir + "/<contract key>.json file you checked (inline plan is still taken, never both; check it with checkTestPlan first: it must have no finding of its own but a DISC/separate or DISC/kill it claims, below), each blocking finding as <code>@<locus> exactly as the run names it " +
	"(e.g. OBS-E/no-reader@contract messageBus op Publish), and why the plan cannot be written honestly until they clear. " +
	"The server re-runs the gates and admits the report only if every named finding exists and no unclaimed finding is the plan's own; the system then routes each finding to its owner and re-dispatches this task once it is fixed. " +
	"A DISC/separate or DISC/kill of your own plan that you believe no honest fill can meet may be claimed by naming it as <code>@hole <id> (checkTestPlan's \"[DISC] (hole add-a-todo-P2/s1/expect) DISC/separate: ...\" is DISC/separate@hole add-a-todo-P2/s1/expect). " +
	"The platform then hands back a counter-example fill (adopt it if honest, else call again with the same finding and a dispute saying where it contradicts the path's labels or the contract), " +
	"or names design findings (call again naming the claim beside them: they are routed to their owners), or admits it as a platform defect. Never contort a fill to dodge one. " +
	"When the form itself cannot express the truthful answer, claim that instead, never inventing a value: FORM-GAP/<need>@hole <hole id>, where <need> is a fill kind the hole does not accept " +
	"(e.g. FORM-GAP/succeeds@hole add-a-todo-P1/s1/expect for a write whose result carries a token only the running component knows), or FORM-GAP/principal@form when the answers depend on who is acting and the form offers no principal holes. " +
	"Use it only when no option of the hole can state the truthful answer, never as a shortcut; a true claim stops the task as a platform gap, a false one is refused. " +
	"Call publishDraft after it, and finish without recording a plan."

// reportPlanBlockerInput is the stp's report. The attempt and the routes are not inputs: the verb
// stamps them.
type reportPlanBlockerInput struct {
	Contract string          `json:"contract"`
	Plan     json.RawMessage `json:"plan"`
	// FillPath is the plan by path (fillpath.go), exclusive with Plan.
	FillPath string `json:"fillPath"`
	// FindingRefs name findings as "<code>@<locus>": Code already carries the family
	// ("OBS-E/no-reader"), and the locus is the finding's location section (preflight F-14).
	FindingRefs []string `json:"findingRefs"`
	Rationale   string   `json:"rationale"`
	// Dispute rebuts the counter-example a refused no-honest-fill claim came back with (RUN-050 F3).
	Dispute string `json:"dispute"`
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
				"plan":        map[string]any{"type": "object", "description": "the best fill of the plan form you can write inline, the same payload recordPhaseArtifact's testPlan field takes; it must have no finding of its own but a DISC/separate or DISC/kill the report claims; exclusive with fillPath"},
				"fillPath":    map[string]any{"type": "string", "description": "the plan by path, as checkTestPlan takes it: " + fillPathDoc},
				"findingRefs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "each blocking finding as <code>@<locus>, exactly as the gate names it"},
				"rationale":   map[string]any{"type": "string", "description": "why the plan cannot be written honestly until the named findings are cleared"},
				"dispute":     map[string]any{"type": "string", "description": "only after a no-honest-fill claim came back refused with a counter-example in this session: where that counter-example contradicts its path's labels or the contract (cite the label or the contract text), at most 4 KB"},
			},
			"required":             []string{"contract", "findingRefs", "rationale"},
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
	in.Contract, in.Rationale, in.Dispute = strings.TrimSpace(in.Contract), strings.TrimSpace(in.Rationale), strings.TrimSpace(in.Dispute)
	if err := s.refuseReportInput(in); err != nil {
		return "", err
	}
	plan, err := s.fillArg("reportPlanBlocker", in.Plan, in.FillPath)
	if err != nil {
		return "", err
	}
	if p := bytes.TrimSpace(plan); len(p) == 0 || p[0] != '{' {
		return "", fmt.Errorf("reportPlanBlocker needs the plan you would record, as a JSON object")
	}
	in.Plan = plan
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
	s.keepFill(in.Contract, in.Plan)
	named, err := s.admitPlanBlockerOn(raw, in)
	if err != nil {
		return "", s.noteClaimRefusal(err)
	}
	// The offered plan is filed with the report: it was never recorded (it is blocked), so the delivery
	// Manager's re-admission over main overlaid with the branch's own work would otherwise lack it, and
	// refuse a finding located only in the plan (final-review A4).
	offered := json.RawMessage(bytes.Clone(bytes.TrimSpace(in.Plan)))
	report := projectstate.PlanBlockerReport{
		ID: projectstate.PlanBlockerID(revision, in.Contract), Activity: s.ActivityID, Task: s.TaskID, Revision: revision,
		Contract: in.Contract, Rationale: in.Rationale, Findings: named, Plan: &offered, Dispute: disputeOf(in),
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

// maxDisputeBytes bounds a dispute: it cites a label or a sentence of the contract, never a fill.
const maxDisputeBytes = 4096

// maxClaimRefusals is how many times one session is handed a claim's counter-example: after that the
// refusal only says to adopt it or dispute it.
const maxClaimRefusals = 3

// refuseReportInput refuses a report that names no finding or gives no rationale, and a dispute that
// rebuts no counter-example this session was handed (noteClaimRefusal) or runs past maxDisputeBytes.
func (s *Session) refuseReportInput(in reportPlanBlockerInput) error {
	if in.Rationale == "" {
		return fmt.Errorf("reportPlanBlocker needs a rationale: why the plan cannot be written honestly until the named findings clear")
	}
	if len(in.FindingRefs) == 0 {
		return fmt.Errorf("reportPlanBlocker needs the findings that block the plan, each as <code>@<locus>")
	}
	if in.Dispute == "" {
		return nil
	}
	if len(in.Dispute) > maxDisputeBytes {
		return fmt.Errorf("the dispute runs to %d bytes; cite the label or the contract text it rests on in at most %d", len(in.Dispute), maxDisputeBytes)
	}
	claims := 0
	for _, ref := range in.FindingRefs {
		if _, _, ok := projectstate.ClaimOf(ref); !ok {
			continue
		}
		claims++
		if s.claimRefusals[strings.TrimSpace(ref)] == 0 {
			return fmt.Errorf("dispute only after a counter-example: %s has not been refused with one in this session; report it without a dispute first", strings.TrimSpace(ref))
		}
	}
	if claims == 0 {
		return fmt.Errorf("dispute only after a counter-example: a dispute rebuts the counter-example a DISC/separate or DISC/kill claim came back with, and the report names no such claim")
	}
	return nil
}

// noteClaimRefusal counts a claim refused with a counter-example, so a later dispute of it is taken
// (refuseReportInput), and past maxClaimRefusals of one claim it says only to adopt or dispute.
func (s *Session) noteClaimRefusal(err error) error {
	var refusal *projectstate.HonestFillRefusal
	if !errors.As(err, &refusal) || len(refusal.Verdict.DesignFindings) > 0 {
		return err
	}
	if s.claimRefusals == nil {
		s.claimRefusals = map[string]int{}
	}
	s.claimRefusals[refusal.Ref]++
	if s.claimRefusals[refusal.Ref] > maxClaimRefusals {
		return fmt.Errorf("the claim on %s is refused again, as before: adopt the counter-example or dispute it (the same reference with a dispute)", refusal.Ref)
	}
	return err
}

// disputeOf is the report's dispute, filed with it so the Manager re-admits a disputed claim with it;
// nil when there is none.
func disputeOf(in reportPlanBlockerInput) *string {
	if in.Dispute == "" {
		return nil
	}
	d := in.Dispute
	return &d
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
// report offers must have no Error of its own under its plan gate, and the named findings are
// admitted and routed over a fresh whole-document run with that plan in it
// (projectstate.AdmitPlanBlocker, which the delivery Manager runs again over the attempt's branch
// before it acts on the report).
func (s *Session) admitPlanBlockerOn(raw []byte, in reportPlanBlockerInput) ([]projectstate.PlanBlockerFinding, error) {
	if err := planKeyRefusal(raw, in.Contract); err != nil {
		return nil, err
	}
	v, err := planGate(raw, in.Contract, in.Plan)
	if err != nil {
		return nil, err
	}
	// A finding the report claims has no honest fill (DISC/separate or DISC/kill at a hole) is left to the
	// platform's judgement of the claim (projectstate.AdmitPlanBlocker): admitted, it alone of the plan's
	// own no longer refuses the report; refused, the whole report is.
	claims := map[string]bool{}
	for _, ref := range in.FindingRefs {
		if _, _, ok := projectstate.ClaimOf(ref); ok {
			claims[strings.TrimSpace(ref)] = true
		}
	}
	var own []methodcheck.Finding
	var ownTyped typedIndex
	for i, f := range v.errors {
		t, typed := v.typedErrors.at(i)
		if typed && f.Location != nil && claims[strings.TrimSpace(t.Code+"@"+f.Location.Section)] {
			continue
		}
		if _, mine := t.Owner().(testplan.ThisPlan); mine || !typed {
			own, ownTyped = append(own, f), append(ownTyped, v.typedErrors[i])
		}
	}
	if len(own) > 0 {
		return nil, fmt.Errorf("the plan has %d finding(s) of its own, which only the plan can clear: a plan finding is never a blocker. Fix them (checkTestPlan) and report again only if design findings remain:\n%s",
			len(own), renderPlanFindings(own, ownTyped))
	}
	return projectstate.AdmitPlanBlocker(v.candidate, validateOptions(), waiverToday(), s.ComponentID, in.Contract, in.FindingRefs,
		projectstate.PlanBlockerClaim{Judge: s.honestFill, Dispute: in.Dispute, Activity: s.ActivityID})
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
