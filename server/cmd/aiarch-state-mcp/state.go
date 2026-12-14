package main

// state.go holds the STATE-MUTATING verbs' cores: putDraftModel (the F36/F66 killer:
// validate a drafted model through the FULL projectstate codec + methodcheck for the
// ambient kind, and reject with typed, actionable errors so the agent self-corrects),
// respondToReviewComment, and setCritiqueVerdict. Each operates on the checked-out
// project.json through the strict server codec — a draft that survives putDraftModel is
// byte-for-byte what the server accepts on read-back.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// putDraftModel validates the agent-supplied model for the AMBIENT kind and, only if it
// passes BOTH gates the server applies, writes it into the ambient slot on the checkout:
//
//  1. STRICT CODEC (server read-back parity): the model JSON is unmarshalled into the
//     concrete typed model — the SAME decode the server's decodeSlotsMap runs — so a
//     closed-enum field carrying free prose (F36) or a type mismatch is rejected HERE
//     with the exact same strictness as the server read-back, not accepted-then-stalled.
//  2. METHODCHECK (the required CI gate): the re-encoded whole-project document is run
//     through validate.Run (framework-go/validate) — the identical Method-invariant rules the
//     seated `go test` gate enforces (empty ids, missing activity diagrams, layering /
//     cardinality). Only SeverityError findings fail, matching the CI verdict exactly.
//
// On any failure NOTHING is written and a typed, human-actionable error is returned (the
// MCP SDK surfaces it as an IsError tool result the agent reads and corrects). On success
// the ambient slot is written with the validated model at status Committed (the status the
// CI methodcheck gate requires to validate a slot, and the status the server read-back
// reads the model from), preserving the slot's existing notes / review thread / revisions.
func (s *Session) putDraftModel(modelJSON []byte) error {
	if len(strings.TrimSpace(string(modelJSON))) == 0 {
		return fmt.Errorf("putDraftModel requires a non-empty %q model object", s.Kind.WireName())
	}

	proj, _, err := s.readProject()
	if err != nil {
		return err
	}
	slot, ok := slotFor(&proj, s.Kind)
	if !ok {
		return fmt.Errorf("no slot for artifact kind %s", s.Kind)
	}

	// GATE 0 — REQUIRED-FIELD PRESENCE (F81 zero-value hole). encoding/json never invokes
	// a closed-enum's UnmarshalJSON for an ABSENT field, so an omitted "layer"/"kind" (or
	// "trigger"/"classification"/node "kind") silently decodes to the enum zero value —
	// e.g. a System draft that omits every component's layer decodes to all-client, which
	// passes every layer-interaction rule VACUOUSLY. Catch a missing/defaulted required
	// enum HERE, over the raw draft bytes, with the clearest possible actionable error
	// (this is the SAME check the server read-back codec applies, so write ≡ read-back).
	if err := projectstate.RequireModelFields(s.Kind, modelJSON); err != nil {
		return fmt.Errorf("the %s draft is missing or defaulting a required field (the server would reject this on read-back): %v"+
			" — every closed-enum field (layer, kind, mode, trigger, classification, node kind) must be emitted explicitly; a missing field silently defaults to a zero value; fix it and call putDraftModel again",
			s.Kind.WireName(), err)
	}

	// GATE 1 — strict codec decode of the model into its concrete type (server parity).
	model, ok := projectstate.NewModelForKind(s.Kind)
	if !ok {
		return fmt.Errorf("no model type for artifact kind %s", s.Kind)
	}
	if err := decodeDraftStrict(modelJSON, model); err != nil {
		return fmt.Errorf("the %s model does not conform to its schema (the server would reject this on read-back): %v"+
			" — a common cause is a closed-enum field carrying a free-text sentence instead of an exact wire value,"+
			" or a field spelled other than the schema spells it (an unknown field is refused, never dropped); fix the field and call putDraftModel again",
			s.Kind.WireName(), err)
	}

	// FINALIZE — the server-side NAME→ID pass (name-as-identity): the drafting agent
	// identifies entities by human-readable name and never emits ids; the stable slug
	// identities (UseCase.ID, Actor.ID, VariationOf, actor-referencing node links) and
	// every System component's contractKey (FIX-007) are assigned HERE, before staging,
	// so what the gates below validate is the same normalized document the rest of the
	// rail reads.
	if err := projectstate.FinalizeDraftModel(model); err != nil {
		return fmt.Errorf("the %s draft names an entity that yields no identity: %w — give it a real name and call putDraftModel again", s.Kind.WireName(), err)
	}

	// GATE 1b — IDENTITY INTEGRITY. Schema `required` is presence-only, so `""`
	// passes GATE 1 and then breaks every consumer that resolves the reference.
	// Non-emptiness — and, for a component, a kebab-slug id (its contract key is derived
	// from it, FIX-007) — is enforced in Go by design (see ValidateModelIdentities).
	if err := projectstate.ValidateModelIdentities(model); err != nil {
		return fmt.Errorf("the %s draft has invalid identities: %w\nfix them and call putDraftModel again", s.Kind.WireName(), err)
	}

	// Stage the validated model into the ambient slot at Committed (the status the CI
	// methodcheck gate validates a slot at, and the status the server read-back reads the
	// model from). Existing notes / thread / revisions on the slot are preserved.
	slot.Model = model
	slot.Status = projectstate.ReviewCommitted

	// Re-encode the whole aggregate through the SAME codec the server commits with, so the
	// bytes we validate (and write) are byte-identical to what the server would produce.
	newBytes, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		return fmt.Errorf("encode project state: %w", err)
	}

	// GATE 1 (parity re-decode): confirm the full document round-trips through the strict
	// server codec. This catches any cross-slot decode fault the single-model decode above
	// could miss and is exactly the read-back the server performs.
	if _, _, derr := projectstate.DecodeProjectJSON(newBytes, s.ProjectID); derr != nil {
		return fmt.Errorf("the drafted project state would be rejected by the server on read-back: %w", derr)
	}

	// GATE 2 — methodcheck (the required CI gate) over the whole re-encoded document,
	// under the SAME gate severity policies the CI `validate` subcommand applies
	// (staleness.go): the staleness-aware cross-artifact downgrade (a System amendment
	// whose deployment reconciliation is pending by design is not deadlocked in-loop by
	// the System×OperationalConcepts join rules) plus the SLOT-SCOPED downgrade keyed to
	// the AMBIENT kind (pre-existing errors on slots this session cannot write —
	// grandfathered committed data — do not block; only ambient-slot and structural
	// findings reject the draft).
	s.lastDraftCandidate = newBytes
	findings, typed, ferr := documentFindings(newBytes)
	if ferr != nil {
		return fmt.Errorf("the Method coherence check failed: %w", ferr)
	}
	errs, errTyped := errorsOf(applyGateSeverityPoliciesTyped(proj, s.Kind, true, findings, typed), typed)
	if len(errs) > 0 {
		return fmt.Errorf("the %s draft violates %d Method rule(s) that the required CI check enforces — fix them and call putDraftModel again:\n%s",
			s.Kind.WireName(), len(errs), formatTypedFindings(errs, errTyped))
	}

	// GATE 3 — TIER 1 ADMISSION (FPC Task 6.3). A kind a generator reads (the System, the
	// operational concepts, the core use cases) is emitted in process and typechecked before it is
	// written, so a design the generators cannot build is refused here, with every problem at once.
	if err := s.admitTier1("draft", newBytes, s.Kind.WireName()); err != nil {
		return err
	}

	// All gates passed — write the validated draft to the checkout.
	if err := s.writeProjectBytes(newBytes); err != nil {
		return fmt.Errorf("write project state: %w", err)
	}
	s.wroteState = true
	return nil
}

// respondToReviewComment APPENDS the drafting agent's utterance to an OPEN
// review-ledger comment's reply thread for the ambient kind (review-ledger response
// requirement). This is a THREAD, not a field: a second call on the same id adds a
// second reply rather than overwriting the first. The server's normalizeReviewThread
// stays authoritative on read-back (a thread is answered iff its LAST utterance is
// agent-authored); this binary only PROPOSES that resulting status. Appending an
// agent reply also clears a sticky Reopened bit — otherwise a thread the reviewer
// explicitly reopened could never settle back to answered once the agent replies
// again. The binary never invents, reorders, or deletes entries or prior replies.
func (s *Session) respondToReviewComment(id, response string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("respondToReviewComment requires the comment id to respond to")
	}
	proj, _, err := s.readProject()
	if err != nil {
		return err
	}
	slot, ok := slotFor(&proj, s.Kind)
	if !ok {
		return fmt.Errorf("no slot for artifact kind %s", s.Kind)
	}
	found := false
	for i := range slot.ReviewThread {
		if slot.ReviewThread[i].ID != id {
			continue
		}
		if strings.TrimSpace(response) == "" {
			return fmt.Errorf("respondToReviewComment requires a non-empty response for comment %s", id)
		}
		c := &slot.ReviewThread[i]
		c.Replies = append(c.Replies, projectstate.ReviewCommentReply{
			ID:         fmt.Sprintf("%s-u%d", c.ID, len(c.Replies)+1),
			AuthorRole: s.authorRole(),
			Text:       response,
			At:         time.Now().UTC().Format(time.RFC3339),
		})
		// An agent answer settles an explicit reviewer reopen. The server's
		// normalizeReviewThread stays authoritative on read-back; this only
		// proposes.
		c.Reopened = false
		c.Status = projectstate.ReviewCommentAnswered
		found = true
		break
	}
	if !found {
		return fmt.Errorf("no review comment with id %q on the %s review thread", id, s.Kind.WireName())
	}
	newBytes, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		return fmt.Errorf("encode project state: %w", err)
	}
	if err := s.writeProjectBytes(newBytes); err != nil {
		return fmt.Errorf("write project state: %w", err)
	}
	s.wroteState = true
	return nil
}

// setCritiqueVerdict records the PM-critique read-back carrier on the ambient slot
// (critique mode only). It writes critiqueVerdict (exactly approve|revise) and, on
// revise, critiqueNotes — the first-class carrier the systemDesignManager reads back. It
// never rewrites the model and never touches the slot's architect notes.
func (s *Session) setCritiqueVerdict(verdict, notes string) error {
	verdict = strings.TrimSpace(verdict)
	switch verdict {
	case projectstate.CritiqueVerdictApprove, projectstate.CritiqueVerdictRevise:
	default:
		return fmt.Errorf("critique verdict must be exactly %q or %q, got %q",
			projectstate.CritiqueVerdictApprove, projectstate.CritiqueVerdictRevise, verdict)
	}
	if verdict == projectstate.CritiqueVerdictRevise && strings.TrimSpace(notes) == "" {
		return fmt.Errorf("a %q verdict requires notes describing the concrete revision the architect should make", projectstate.CritiqueVerdictRevise)
	}
	if n := utf8.RuneCountInString(notes); verdict == projectstate.CritiqueVerdictRevise && n > projectstate.MaxReviewNoteRunes {
		return fmt.Errorf("critique notes are at most %d characters (you sent %d): condense and call setCritiqueVerdict again - keep every REQUIRED change request, drop or shorten NON-BLOCKING items",
			projectstate.MaxReviewNoteRunes, n)
	}
	proj, _, err := s.readProject()
	if err != nil {
		return err
	}
	slot, ok := slotFor(&proj, s.Kind)
	if !ok {
		return fmt.Errorf("no slot for artifact kind %s", s.Kind)
	}
	slot.CritiqueVerdict = verdict
	if verdict == projectstate.CritiqueVerdictApprove {
		slot.CritiqueNotes = ""
	} else {
		slot.CritiqueNotes = notes
	}
	newBytes, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		return fmt.Errorf("encode project state: %w", err)
	}
	if err := s.writeProjectBytes(newBytes); err != nil {
		return fmt.Errorf("write project state: %w", err)
	}
	s.wroteState = true
	return nil
}

// upstreamRuleInput names one core-use-case rule finding the draft's refusal reported. The
// finding text is not an input: the verb stamps it from the refusal.
type upstreamRuleInput struct {
	RuleID   string `json:"ruleId" jsonschema:"the core-use-case rule id the refusal named, e.g. UC-OUTCOME-AT-ASKING-SURFACE"`
	UseCase  string `json:"useCase" jsonschema:"the use case the refusal named, by its name or id"`
	Scenario string `json:"scenario,omitempty" jsonschema:"the scenario the refusal named, when it named one"`
}

// reportUpstreamDefectInput is a design draft's report that committed upstream nodes have no
// call to make, or that a core-use-case rule finding of the refusal is a defect of the use
// cases themselves. The attempt is not an input: the verb stamps it, so an agent cannot report
// for another attempt.
type reportUpstreamDefectInput struct {
	Gate         string                         `json:"gate" jsonschema:"the upstream review gate your task's lifecycle declares (for the architecture draft: coreUseCasesReview)"`
	NodeRefs     []projectstate.UpstreamNodeRef `json:"nodeRefs,omitempty" jsonschema:"the committed nodes no honest call realizes: each {useCase, node} names a use case by its name or id and an action/timeEvent/acceptEvent node by its id"`
	RuleFindings []upstreamRuleInput            `json:"ruleFindings,omitempty" jsonschema:"core-use-case rule findings your draft's refusal named, which no System can discharge: each {ruleId, useCase, scenario?} names only what the refusal reported"`
	Rationale    string                         `json:"rationale" jsonschema:"per node, which earlier node already produced what it shows, and why no component makes a new call there; per rule finding, why the use case's shape, not your draft, is the defect"`
}

// reportUpstreamDefect records the allegation on this attempt (design draft mode). It writes
// no upstream slot: the Manager admits the report and sends the upstream artifact back through
// its own review. It holds the report to everything the Manager's admission holds it to that
// this document can answer (the route the task declares, nodes of the committed artifact of a
// kind that must be realized, rule findings the draft's last refusal reported, a rationale), so
// a report the Manager would refuse is refused here, while the agent can still act on why. It
// writes through the evidence path: the draft it stands in for does not exist, so the Method
// rules have nothing to pass.
func (s *Session) reportUpstreamDefect(in reportUpstreamDefectInput) (string, error) {
	revision := strings.TrimSpace(os.Getenv(envRevision))
	if s.ActivityID == "" || s.TaskID == "" || revision == "" {
		return "", fmt.Errorf("reportUpstreamDefect needs the ambient activity, task and attempt; this job has none")
	}
	in.Gate, in.Rationale = strings.TrimSpace(in.Gate), strings.TrimSpace(in.Rationale)
	if in.Rationale == "" {
		return "", fmt.Errorf("reportUpstreamDefect needs a rationale: per defect, why no call realizes the node or why the use case's shape is the defect")
	}
	var defects []projectstate.UpstreamDefect
	err := s.applyEvidenceMutation("upstream defect report", func(p *projectstate.Project) error {
		route, err := projectstate.UpstreamRouteOf(p, s.ActivityID, s.TaskID, in.Gate)
		if err != nil {
			return err
		}
		rules := make([]projectstate.UpstreamRuleRef, 0, len(in.RuleFindings))
		for _, r := range in.RuleFindings {
			rules = append(rules, projectstate.UpstreamRuleRef{RuleID: r.RuleID, UseCase: r.UseCase, Scenario: r.Scenario})
		}
		if len(rules) > 0 {
			errs, err := s.refusalErrorFindings()
			if err != nil {
				return err
			}
			if rules, err = projectstate.StampUpstreamRuleRefs(p, rules, errs); err != nil {
				return err
			}
		}
		if defects, err = projectstate.AdmitUpstreamDefects(p, route, in.NodeRefs, rules); err != nil {
			return err
		}
		var nodeRefs []projectstate.UpstreamNodeRef
		var ruleRefs []projectstate.UpstreamRuleRef
		for _, d := range defects {
			switch d := d.(type) {
			case projectstate.UnrealizableNode:
				nodeRefs = append(nodeRefs, projectstate.UpstreamNodeRef{UseCase: d.UseCaseID, Node: d.NodeID})
			case projectstate.UseCaseRuleFinding:
				ruleRefs = append(ruleRefs, projectstate.UpstreamRuleRef{RuleID: d.RuleID, UseCase: d.UseCaseID, Scenario: d.Scenario, Finding: d.Finding})
			}
		}
		projectstate.UpsertUpstreamDefect(p, projectstate.UpstreamDefectReport{
			ID: projectstate.UpstreamDefectID(revision, route), Activity: s.ActivityID, Task: s.TaskID, Revision: revision,
			ActivityType: route.ActivityType, Gate: route.Gate, NodeRefs: nodeRefs, RuleFindings: ruleRefs, Rationale: in.Rationale,
		})
		return nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("The report naming %d defect(s) was recorded. Call publishDraft, then finish without a draft: "+
		"the system decides whether %s re-opens, and re-dispatches this draft once the amendment is committed.", len(defects), in.Gate), nil
}

// refusalErrorFindings is the Error findings the draft's last refusal reported: those of the
// document putDraftModel last validated, else of the current project. They are raw, WITHOUT
// applyGateSeverityPolicies, whose slot-scoped downgrade hides exactly the coreUseCases
// findings a draft of another slot is refused on.
func (s *Session) refusalErrorFindings() ([]methodcheck.Finding, error) {
	raw := s.lastDraftCandidate
	if raw == nil {
		var err error
		if _, raw, err = s.readProject(); err != nil {
			return nil, err
		}
	}
	findings, err := validate.ProjectJSON(raw, validateOptions())
	if err != nil {
		return nil, fmt.Errorf("the Method coherence check failed: %w", err)
	}
	return filterErrorFindings(findings), nil
}

// filterErrorFindings keeps only SeverityError findings — the ones that fail the CI
// verdict (methodcheck: "Only SeverityError fails the verdict"). Info/Warning findings
// are advisory and must NOT block a draft, exactly as the CI gate treats them.
func filterErrorFindings(findings []methodcheck.Finding) []methodcheck.Finding {
	var out []methodcheck.Finding
	for _, f := range findings {
		if f.Severity == methodcheck.SeverityError {
			out = append(out, f)
		}
	}
	return out
}

// formatFindings renders methodcheck findings as a readable, actionable bullet list the
// agent can act on directly (rule id + locus + message).
func formatFindings(findings []methodcheck.Finding) string {
	var b strings.Builder
	for _, f := range findings {
		loc := ""
		if f.Location != nil && strings.TrimSpace(f.Location.Section) != "" {
			loc = " (" + f.Location.Section + ")"
		}
		fmt.Fprintf(&b, "  - [%s]%s %s%s\n", f.RuleID, loc, f.Message, fixLine(f))
	}
	return strings.TrimRight(b.String(), "\n")
}

// fixLine is the finding's remediation as the platform's own formatFinding (framework-go
// methodcheck) prints it: a new line, nine spaces, an arrow, "fix: " and the text, for a finding
// that is not informational; "" when it has none. Every surface that renders a finding to an agent
// appends it, so the remedy a rule carries reaches the agent that must act on it.
func fixLine(f methodcheck.Finding) string {
	if f.Fix == "" || f.Severity == methodcheck.SeverityInfo {
		return ""
	}
	return "\n         → fix: " + f.Fix
}

// decodeDraftStrict decodes a drafted model refusing any field its type does not declare. A
// lenient decode drops a misspelled field and commits its zero value: RUN-011's mission agent
// sent each objective as {"text": ...}, and seven objectives with empty statements were
// committed as passing. The model types carry no struct-level UnmarshalJSON (only enum scalars
// and ArtifactSlot do), so the refusal reaches every nested field. Trailing data is refused, as
// json.Unmarshal refuses it.
func decodeDraftStrict(modelJSON []byte, model any) error {
	dec := json.NewDecoder(bytes.NewReader(modelJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(model); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected data after the model object")
	}
	return nil
}
