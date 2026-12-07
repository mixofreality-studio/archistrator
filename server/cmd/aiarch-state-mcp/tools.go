package main

// tools.go registers the aiarch-state MCP tool surface, SCOPED BY JOB MODE. These tool
// descriptions ARE the new prompt surface — a fresh agent must be able to author a valid
// Method artifact from them alone, so each is written to stand on its own. Draft mode gets
// the full authoring set (incl. putDraftModel); critique mode gets read verbs +
// setCritiqueVerdict and NEVER putDraftModel (a critic must not rewrite the model).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// ---- tool input types (the SDK infers each tool's JSON Schema from these) ----

type emptyInput struct{}

type getResearchSourceInput struct {
	Path string `json:"path" jsonschema:"the repo-relative path of a research source, exactly as listResearchSources reported it"`
}

type getCommittedSlotInput struct {
	Kind string `json:"kind" jsonschema:"the Method artifact kind to read the committed basis model of (e.g. mission, volatilities, coreUseCases, system)"`
}

// putDraftModelArgDoc and recordServiceContractArgDoc describe the one object argument of the two
// tools that take a whole typed model. Both tools are registered through addObjectArgTool, which
// keeps the argument's bytes, so the key order an agent wrote survives into the stored model.
const (
	putDraftModelArgDoc         = "the complete typed model object for THIS design job's artifact kind — validated through the full server codec and the Method CI rules before it is accepted"
	recordServiceContractArgDoc = "the complete typed ServiceContract for THIS activity's component — validated through the full server codec and the Method CI rules before it is accepted"
)

// addObjectArgTool registers a tool whose single argument arg is one JSON object that is handed
// to fn as the exact bytes the caller sent. The typed mcp.AddTool decodes arguments into a Go map
// and re-marshals them to apply schema defaults, which sorts every object's keys; a model that
// carries schemas ($defs property order IS struct field order in the generated code) then changes
// on a re-record that changed nothing. The low-level Server.AddTool leaves the arguments alone.
func addObjectArgTool(srv *mcp.Server, tool *mcp.Tool, arg, argDoc string, fn func(context.Context, []byte) (string, error)) {
	tool.InputSchema = map[string]any{
		"type":                 "object",
		"properties":           map[string]any{arg: map[string]any{"type": "object", "description": argDoc}},
		"required":             []string{arg},
		"additionalProperties": false,
	}
	srv.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fail := func(err error) (*mcp.CallToolResult, error) {
			var res mcp.CallToolResult
			res.SetError(err)
			return &res, nil
		}
		var args map[string]json.RawMessage
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return fail(fmt.Errorf("validating \"arguments\": %w", err))
		}
		for k := range args {
			if k != arg {
				return fail(fmt.Errorf("validating \"arguments\": unexpected property %q; the only argument is %q", k, arg))
			}
		}
		raw := bytes.TrimSpace(args[arg])
		if len(raw) == 0 || raw[0] != '{' {
			return fail(fmt.Errorf("validating \"arguments\": %q must be a JSON object", arg))
		}
		out, err := fn(ctx, raw)
		if err != nil {
			return fail(err)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil
	})
}

type respondToReviewCommentInput struct {
	ID       string `json:"id" jsonschema:"the id of the open review-comment thread you are replying to (see getReviewThread)"`
	Response string `json:"response" jsonschema:"your reply, appended as a new utterance: for a change request, what you changed in the draft; for a question, your direct answer; or a concise reasoned pushback if you disagree"`
}

type setCritiqueVerdictInput struct {
	Verdict string `json:"verdict" jsonschema:"exactly 'approve' or 'revise'"`
	Notes   string `json:"notes" jsonschema:"on 'revise', the concrete revision guidance the architect should apply, at most 4000 characters (REQUIRED change requests first; longer notes are refused, never truncated); empty on 'approve'"`
}

type publishDraftInput struct {
	Message string `json:"message" jsonschema:"a short commit message describing what you drafted or changed"`
}

// composedVerb is one hand-written agent-facing tool — a COMPOSED VERB (doctrine
// rule 3: invariants compile into composed verbs). modes lists the job modes that
// include it; register adds it to the server.
type composedVerb struct {
	name     string
	modes    []string
	register func(*mcp.Server)
}

// buildServer constructs the MCP server and registers the effective tool set. It is
// the single wiring point exercised by the rig test over stdio.
//
// SCOPING. Two layers register together, in EVERY job mode:
//  1. the hand-curated per-mode composed verbs whose modes include s.Mode; and
//  2. ON TOP of them, every non-hidden READ-ONLY + Engine raw generated tool from
//     projectstate.InternalToolCatalog — the eligible raw surface (generated tools
//     ARE the eligible surface). Engine ops are pure/read-only, and RA reads are
//     side-effect-free, so they are safe to expose in every mode. Raw WRITES and
//     AgentHidden ops (e.g. raw CommitArtifact — merge authority stays with the
//     server rail) are NEVER registered here; a composed verb is the write surface.
//
// OPERATOR NOTES (B1.4). In construct, draft and critique modes, a session carrying an operator note hands
// it to the client as the server's Instructions — which a Claude client places in the
// agent's system prompt — verbatim, with the instruction to act on it first. Answer
// mode, and any session without a note, builds the server exactly as
// before (nil options).
func buildServer(s *Session) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "aiarch-state",
		Title:   "aiarch project-state",
		Version: "0.1.0",
	}, serverOptions(s))

	granted := grantedTools(s)
	for _, v := range composedVerbs(s) {
		if containsStr(v.modes, s.Mode) && granted.allows(v.name) {
			v.register(srv)
		}
	}
	registerRawReadTools(srv, s, granted)
	return srv
}

// toolGrant is a session's step-manifest tool allowlist. The zero value
// (bound=false) allows everything — the legacy surface for a session that has
// no manifest bound.
type toolGrant struct {
	bound bool
	names map[string]bool
}

func (g toolGrant) allows(name string) bool { return !g.bound || g.names[name] }

// grantedTools resolves this session's step manifest into a tool allowlist.
//
// THE MANIFEST NARROWS; IT NEVER WIDENS. The grant is applied ON TOP of the
// existing job-mode gate, so it can only remove tools a mode already allowed —
// it can never grant a verb the mode cannot serve. That ordering is what makes
// the manifest safe to tighten freely: the mode rules remain the authorization
// boundary, and the manifest is purely a context-budget filter over what is
// already legal.
//
// An absent or unknown command yields an UNBOUND grant (allow-all), preserving
// the pre-manifest surface for hand-run sessions and for any dispatch not yet
// stamping AIARCH_COMMAND.
func grantedTools(s *Session) toolGrant {
	if s == nil || s.Command == "" {
		return toolGrant{}
	}
	m, ok := methodassets.ManifestFor(s.Command)
	if !ok {
		return toolGrant{}
	}
	names := map[string]bool{}
	for _, t := range m.MCPTools() {
		names[t] = true
	}
	if len(names) == 0 {
		return toolGrant{}
	}
	return toolGrant{bound: true, names: names}
}

// registerRawReadTools registers the non-hidden READ-ONLY + Engine raw generated
// tools from the internal catalog — the eligible raw surface every mode carries on
// top of its composed verbs. AgentHidden ops and raw writes are skipped (the composed
// verbs are the only write surface). Names never collide with the composed verbs
// (raw tools are <component><Operation>, composed verbs are the hand-named verbs).
func registerRawReadTools(srv *mcp.Server, s *Session, granted toolGrant) {
	for _, tool := range projectstate.InternalToolCatalog() {
		if !rawToolEligible(tool) || !granted.allows(tool.Name) {
			continue
		}
		registerRawTool(srv, s, tool)
	}
}

// rawToolEligible is the SINGLE eligibility predicate for the raw generated surface:
// non-hidden AND read-only (Engine ops are pure, RA reads are side-effect-free). It is
// shared by registerRawReadTools and the prompt-surface gate (promptsurface_test.go),
// so the gate's view of the registry can never drift from what actually registers.
func rawToolEligible(t projectstate.InternalTool) bool {
	return !t.AgentHidden && t.ReadOnly
}

// composedVerbs returns the composed-verb registry bound to this session, each with
// its job-mode membership and its register thunk. The tool DESCRIPTIONS are the
// agent's prompt surface, so each stands on its own.
func composedVerbs(s *Session) []composedVerb {
	all := []string{jobModeDraft, jobModeCritique, jobModeAnswer}
	// shared are the reads that are ambient-kind-INDEPENDENT (they take their target
	// explicitly or take none), so they are safe in the construct mode too — where the
	// session carries no artifact Kind. getDraftSlot / getReviewThread are NOT here: they
	// read the ambient Kind slot, which the construct mode does not set.
	shared := append(append([]string{}, all...), jobModeConstruct)
	construct := []string{jobModeConstruct}
	return []composedVerb{
		{name: "listResearchSources", modes: shared, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "listResearchSources",
				Description: "List the committed research corpus for this project (each source's title and repo-relative path). " +
					"Use this to discover the source material for the Mission; read a source's full text with getResearchSource.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(context.Context, emptyInput) (string, error) { return s.listResearchSources() }))
		}},
		{name: "getResearchSource", modes: shared, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "getResearchSource",
				Description: "Return the full text of one research source, addressed by the repo-relative path listResearchSources reports. " +
					"Confined to this project repository.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(_ context.Context, in getResearchSourceInput) (string, error) {
				return s.getResearchSource(in.Path)
			}))
		}},
		{name: "getCommittedSlot", modes: shared, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "getCommittedSlot",
				Description: "Return the committed typed model for ANY Method artifact kind — your read-only basis access to the predecessors this artifact builds on " +
					"(e.g. when drafting the System, read the committed coreUseCases and volatilities). Reports plainly when the kind is not committed yet.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(_ context.Context, in getCommittedSlotInput) (string, error) { return s.getCommittedSlot(in.Kind) }))
		}},
		{name: "listComponentScenarios", modes: shared, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "listComponentScenarios",
				Description: "Deterministic scenarios projected onto one component (inputs into it, expected outputs/states, hints). " +
					"Bind each one in the test plan; never invent scenarios.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(_ context.Context, in listComponentScenariosInput) (string, error) {
				return s.listComponentScenarios(in.Component)
			}))
		}},
		{name: "getUseCaseCoverage", modes: []string{jobModeCritique, jobModeAnswer}, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "getUseCaseCoverage",
				Description: "The coverage table for the core use cases you are critiquing: one row per derived path with its guards, its door (the Client the actor's first " +
					"stimulus enters through, and that Client's surface), its replies (each sendSignal label verbatim, with the actor it is addressed to) and the derivation's defect codes (SCN-*). " +
					"A path with door NONE or replies NONE is a path the customer's raw use case promises that no surface reaches or ends in nothing the actor sees: " +
					"that is a revise. Derived on read from the draft; nothing is stored.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(context.Context, emptyInput) (string, error) { return s.getUseCaseCoverage() }))
		}},
		{name: "listAcceptanceScenarios", modes: shared, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "listAcceptanceScenarios",
				Description: "The residual acceptance variants (<scenario>@<client>) no single client plan covers, with why each is residual. " +
					"Bind each one in the acceptance plan, and only those; never invent variants.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(context.Context, emptyInput) (string, error) { return s.listAcceptanceScenarios() }))
		}},
		{name: "getDraftSlot", modes: all, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "getDraftSlot",
				Description: "Return the current draft of THIS design job's artifact (whatever its status) on this branch, or a note that none exists. " +
					"On an amendment or redraft, start from this draft rather than from scratch.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(context.Context, emptyInput) (string, error) { return s.getDraftSlot() }))
		}},
		{name: "getCritique", modes: all, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "getCritique",
				Description: "Read the PM critique verdict + notes on the ambient artifact slot. On a redraft after a revise verdict, " +
					"you MUST address these notes.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(context.Context, emptyInput) (string, error) { return s.getCritique() }))
		}},
		{name: "getReviewThread", modes: all, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "getReviewThread",
				Description: "Return this artifact's durable review ledger (each reviewer comment's id, anchor, text, status, and its full reply history). " +
					"You MUST respond to every OPEN comment before publishing — use respondToReviewComment. On a change request, your response must say what you changed.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(context.Context, emptyInput) (string, error) { return s.getReviewThread() }))
		}},
		{name: "setCritiqueVerdict", modes: []string{jobModeCritique}, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "setCritiqueVerdict",
				Description: "Record your Product-Manager critique verdict for this artifact: exactly 'approve' or 'revise'. On 'revise', give concrete revision notes " +
					"naming the change the architect should make, " + fmt.Sprintf("at most %d characters (REQUIRED change requests first; longer notes are refused, not truncated). ", projectstate.MaxReviewNoteRunes) +
					"This does NOT rewrite the model. A verdict is required; finish by calling publishDraft.",
			}, textHandler(func(_ context.Context, in setCritiqueVerdictInput) (string, error) {
				if err := s.setCritiqueVerdict(in.Verdict, in.Notes); err != nil {
					return "", err
				}
				return "Recorded the critique verdict. Call publishDraft to commit it.", nil
			}))
		}},
		{name: "putDraftModel", modes: []string{jobModeDraft}, register: func(srv *mcp.Server) {
			addObjectArgTool(srv, &mcp.Tool{
				Name: "putDraftModel",
				Description: "Submit the complete typed model for THIS design job's artifact. It is validated through the FULL server codec AND the Method CI rules " +
					"before it is accepted: if it fails, this returns the exact, actionable errors and writes NOTHING — fix them and call putDraftModel again. " +
					"You never choose a slot or a kind; the ambient design job fixes them. When it succeeds, finish with publishDraft.",
			}, "model", putDraftModelArgDoc, func(_ context.Context, modelJSON []byte) (string, error) {
				if err := s.putDraftModel(modelJSON); err != nil {
					return "", err
				}
				return s.withAdmissionNotes("The draft passed the server codec and the Method CI rules and was written. Respond to any open review comments, then call publishDraft."), nil
			})
		}},
		// Construct mode too (SPEC §9): a construction task whose lifecycle declares an upstream route
		// reports through this verb. An stp declares none: it reaches the architecture and the use
		// cases through reportPlanBlocker, whose admitted findings the Manager routes with this verb's
		// semantics (the same upstream round).
		{name: "reportUpstreamDefect", modes: []string{jobModeDraft, jobModeConstruct}, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "reportUpstreamDefect",
				Description: "Report that nodes of a COMMITTED upstream artifact cannot be honestly realized: an action/timeEvent/acceptEvent node at which no component makes a new call, " +
					"because it only returns or renders a result an earlier node produced, or refuses on a verdict an earlier check already returned. You may not change the upstream artifact: " +
					"the system sends it back through its own review with your rationale, and re-dispatches this draft once the amendment is committed. Only the gates your task declares are accepted. " +
					"A second class: a core-use-case rule finding (ruleFindings: {ruleId, useCase, scenario?}) that your draft's putDraftModel refusal named, which no System can discharge because the use case's own shape is the defect; " +
					"name only what the refusal reported. " +
					"A missing component or edge is not an upstream defect: fix the decomposition in your own draft. Call publishDraft after it, and finish without a draft.",
			}, textHandler(func(_ context.Context, in reportUpstreamDefectInput) (string, error) {
				return s.reportUpstreamDefect(in)
			}))
		}},
		{name: "respondToReviewComment", modes: []string{jobModeDraft, jobModeAnswer}, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "respondToReviewComment",
				Description: "Append your reply to one open review-comment thread. For a CHANGE REQUEST, state in one line WHAT YOU CHANGED in the draft — not that you read " +
					"the comment, and not what you intend to do. For a QUESTION, answer it directly. Your reply is appended to the thread the reviewer reads; it never " +
					"replaces an earlier utterance.",
			}, textHandler(func(_ context.Context, in respondToReviewCommentInput) (string, error) {
				if err := s.respondToReviewComment(in.ID, in.Response); err != nil {
					return "", err
				}
				return "Recorded your response on the review thread.", nil
			}))
		}},
		{name: "publishDraft", modes: shared, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "publishDraft",
				Description: "Stage, commit, and push your changes to the project state onto this job's session/activity branch — the LAST thing you do. " +
					"It is exactly-once (a second call is a no-op) and it refuses to publish when you have recorded nothing this session.",
			}, textHandler(func(_ context.Context, in publishDraftInput) (string, error) { return s.publishDraft(in.Message) }))
		}},

		// --- CONSTRUCTION composed verbs (job mode "construct"). The Phase-3 write
		// surface: record the phase's typed artifact into its flat construction target,
		// validated in-loop through the codec + methodcheck. The ambient component/activity
		// fix the target, so the agent never chooses a slot. ---
		{name: "recordServiceContract", modes: construct, register: func(srv *mcp.Server) {
			addObjectArgTool(srv, &mcp.Tool{
				Name: "recordServiceContract",
				Description: "Record the frozen, typed service contract for THIS activity's component into the project state (the detailed-design phase artifact). " +
					"It is validated through the FULL server codec AND the Method CI rules before it is accepted: if it fails, this returns the exact, actionable errors and writes NOTHING — fix them and call it again. " +
					"You never choose the component; the ambient construction job fixes it. " +
					"The contract's shape is " + contractShape + ": every field is one the contract declares (an unknown key is refused, never dropped), and interface.operations holds at least one operation, each one a dynamic-view call into the component makes. " +
					"An operation's blocking is true only for a read that waits for something to happen (a long poll); it defaults to false and is never derived from the name. " +
					"The goPackage (internal/<layer>/<leaf>), the layer, and a Manager's deps are derived from the System, so leave them out. When it succeeds, finish with publishDraft.",
			}, "contract", recordServiceContractArgDoc, func(_ context.Context, contractJSON []byte) (string, error) {
				if err := s.recordServiceContractJSON(contractJSON); err != nil {
					return "", err
				}
				return s.withAdmissionNotes("The service contract passed the server codec, the Method CI rules and Tier 1 admission and was written. Call publishDraft to commit it."), nil
			})
		}},
		{name: "recordPhaseArtifact", modes: construct, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "recordPhaseArtifact",
				Description: "Record a non-contract phase artifact (SRS, UI design, integration note, provisioning spec, deploy note, doc outline/note, test plan) into the project state under the given mapKey (the component/surface/resource/doc name). " +
					"A test plan (testPlan) is the complete fill of the contract's plan form (getTestPlanForm), recorded under the contract key exactly; it is held to the gate checkTestPlan runs, so check it first. " +
					"Set EXACTLY ONE field of the payload. Validated through the server codec + the Method CI rules before it is accepted; on failure it writes nothing and returns the errors. Finish with publishDraft.",
			}, textHandler(func(_ context.Context, in recordPhaseArtifactInput) (string, error) {
				if err := s.recordPhaseArtifact(in.MapKey, in.Payload); err != nil {
					return "", err
				}
				return s.withAdmissionNotes("The phase artifact passed validation and was written. Call publishDraft to commit it."), nil
			}))
		}},
		{name: getTestPlanFormTool, modes: construct, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name:        getTestPlanFormTool,
				Description: getTestPlanFormDescription,
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(_ context.Context, in getTestPlanFormInput) (string, error) {
				return s.getTestPlanForm(in)
			}))
		}},
		{name: checkTestPlanTool, modes: construct, register: func(srv *mcp.Server) { registerCheckTestPlan(srv, s) }},
		{name: "recordTestingState", modes: construct, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "recordTestingState",
				Description: "Record a project-level testing artifact (harness module, perf harness, quality gate, defect, or quality-audit report) into the project state's testing state. Check runs are not recorded here: the job's gate records them. " +
					"Set EXACTLY ONE field of the payload. Validated through the server codec + the Method CI rules before it is accepted; on failure it writes nothing and returns the errors. Finish with publishDraft.",
			}, textHandler(func(_ context.Context, in recordTestingStateInput) (string, error) {
				if err := s.recordTestingState(in.Payload); err != nil {
					return "", err
				}
				return "The testing artifact passed validation and was written. Call publishDraft to commit it.", nil
			}))
		}},
		{name: "reportPlanDefect", modes: construct, register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: "reportPlanDefect",
				Description: "Allege that named holes of this activity's committed test plan (its fill of the plan form) are answered wrongly, by their hole ids, citing the contract or use-case clause each answer contradicts. You may not change the plan: the system re-opens it for a blind test-engineer and the review rules on fault. " +
					"It takes effect only if this attempt's run fails exactly the scenarios those holes belong to, with every other check green. Call publishDraft after it.",
			}, textHandler(func(_ context.Context, in reportPlanDefectInput) (string, error) {
				if err := s.reportPlanDefect(in); err != nil {
					return "", err
				}
				return "The report was recorded. Call publishDraft, then finish: the gate will stay red, and the system decides whether the plan re-opens.", nil
			}))
		}},
		{name: reportPlanBlockerTool, modes: construct, register: func(srv *mcp.Server) { registerReportPlanBlocker(srv, s) }},
		{name: getOperatorNotesTool, modes: operatorNoteModes(), register: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{
				Name: getOperatorNotesTool,
				Description: "Return the operator's notes for THIS attempt of the task, verbatim — the steer an operator gave when they sent a phase or a draft back, retried an escalated activity, re-queued a failed one, or dispatched a design task with notes. " +
					"Call it FIRST. When it returns notes, act on them before anything else: they outrank the command's defaults (and, in a draft or critique, any critic verdict item that contradicts them). When there are none it says so.",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, textHandler(func(context.Context, emptyInput) (string, error) { return s.operatorNotesText(), nil }))
		}},
		// --- the step's own gate, in every mode: run this task's checks (runchecks.go). ---
		{name: runChecksTool, modes: shared, register: func(srv *mcp.Server) { registerRunChecks(srv, s) }},
	}
}

// rawToolInput is the permissive input type for a registered raw internal tool: the
// explicit generated InputSchema is authoritative, so the handler takes the args map.
type rawToolInput map[string]any

// registerRawTool registers a raw generated internal RA/Engine tool from its catalog
// descriptor (the generated self-contained InputSchema + readOnlyHint) and binds it to
// the EXECUTION rail (rawexec.go): an in-substrate operation (an Engine, or a
// projectStateAccess read) runs for real inside the job; an external-RA operation
// returns a typed unavailable-in-substrate error. Only the non-hidden read-only +
// Engine raw tools are registered (registerRawReadTools), so the executing handler
// only ever runs a side-effect-free read/compute.
func registerRawTool(srv *mcp.Server, s *Session, t projectstate.InternalTool) {
	tool := &mcp.Tool{
		Name:        t.Name,
		Description: t.Description,
	}
	if in := parseSchema(t.InputSchema); in != nil {
		tool.InputSchema = in
	}
	// OutputSchema is intentionally left unset: the SDK requires an object-typed output
	// schema, but a raw result is frequently a bare $ref/scalar/array. The executing
	// handler returns the result as JSON TEXT content instead of structured output, so
	// no object-typed OutputSchema is needed (the P1a object-typed-output constraint).
	if t.ReadOnly {
		tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(srv, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in rawToolInput) (*mcp.CallToolResult, any, error) {
		result, err := executeRawTool(ctx, s, t, in)
		if err != nil {
			return nil, nil, err
		}
		text, merr := json.MarshalIndent(result, "", "  ")
		if merr != nil {
			return nil, nil, fmt.Errorf("encode result of %s: %w", t.Name, merr)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, nil, nil
	})
}

// parseSchema decodes a raw JSON Schema node into the MCP SDK's schema type, or nil
// on an unparseable/empty node (the SDK then infers from the Go input type).
func parseSchema(raw json.RawMessage) *jsonschema.Schema {
	if len(raw) == 0 {
		return nil
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil
	}
	return &s
}

func containsStr(xs []string, x string) bool {
	return slices.Contains(xs, x)
}

// textHandler adapts a plain (input)->(text, error) function into the SDK's typed tool
// handler. A returned error surfaces to the agent as an IsError tool result whose text is
// the error message (so validation failures are self-correctable), and a success returns
// the text as tool content.
func textHandler[In any](fn func(context.Context, In) (string, error)) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		out, err := fn(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil, nil
	}
}
