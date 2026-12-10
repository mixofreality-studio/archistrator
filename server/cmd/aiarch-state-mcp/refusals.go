package main

// refusals.go is the typed channel a write refusal takes out of this session. The refusal exists
// nowhere else a supervisor can read: applyConstructionMutation returns it to the agent as a tool
// error, so in RUN-028 the eight UC-OUTCOME-AT-ASKING-SURFACE refusals of every N-ATP attempt reached
// supervision only inside the agent's truncated prose. The venue names a sidecar file in
// AIARCH_REFUSALS_FILE; each refusal is appended to it as one agenticjob.WriteRefused JSON line, and
// the venue reads it once the run is over. Each finding names the design slot that owns it: a design
// (∃) finding by the Owner framework-go/validate typed it with (ownerSlot), any other by its rule id
// (projectstate.AttributeRule).

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// refusalSeverity is the severity every recorded finding carries: the write gate keeps only Errors.
const refusalSeverity = "error"

// recordRefusal appends the refusal of the write named what, for the findings errs (typed: the
// design finding each was rendered from, aligned with errs), to the session's sidecar. A session with no sidecar
// records nothing. A sidecar that cannot be written is warned about, never fatal: the agent still
// gets the refusal, and the venue falls back to what it knew before.
func (s *Session) recordRefusal(what string, errs []methodcheck.Finding, typed typedIndex, proj projectstate.Project) {
	if s.RefusalsFile == "" {
		return
	}
	line, err := json.Marshal(writeRefusal(what, errs, typed, ownContractKeys(proj, s.ComponentID), projectstate.MachineClientMirrors(&proj)))
	if err == nil {
		err = appendLine(s.RefusalsFile, append(line, '\n'))
	}
	if err != nil {
		warnf("the write refusal could not be recorded for the venue: %v", err)
	}
}

// writeRefusal is the typed cause of a refused write of the named kind: every Error finding, each with
// the artifact that owns it, or "" when the writing agent may cure it itself. A finding rendered from a
// typed design finding takes its owner from that finding (refusalOwner), and its message names the
// owner and the typed remedies (a contract's detailed design, cured by AddReadOp, ...); any other
// finding is owned by its rule. own is the contract keys the writing component owns, and mirrors the
// Manager each machine client's contract mirrors (projectstate.MachineClientMirrors).
func writeRefusal(what string, errs []methodcheck.Finding, typed typedIndex, own map[string]bool, mirrors map[string]string) agenticjob.WriteRefused {
	out := agenticjob.WriteRefused{Verb: what, Findings: make([]agenticjob.RefusedFinding, 0, len(errs))}
	for i, f := range errs {
		owner, msg := ruleOwner(string(f.RuleID)), f.Message
		if t, ok := typed.at(i); ok {
			owner, msg = refusalOwner(t.Owner(), own, mirrors), msg+" ["+typedText(t)+"]"
		}
		out.Findings = append(out.Findings, agenticjob.RefusedFinding{
			RuleID: string(f.RuleID), Severity: refusalSeverity, Message: msg, OwnerSlot: owner,
		})
	}
	return out
}

// refusalOwner is who a typed finding's refusal names as its owner. A design slot's finding names the
// slot (ownerSlot). A finding on the detailed design of a contract the writing component does not own
// names that contract, "serviceContracts.<c>": the agent cannot cure another component's contract, so
// the refusal is no retry's to clear, and the venue ends the activity naming the contract instead of
// retrying until noProgress (routing it to that contract's design review is Task 5.7's). The writer's
// own contract, its plan and a platform gap name no owner: the agent may act on the first two, and a
// platform gap is no artifact's.
//
// A machine client's design is its Manager's (projectstate.MirroredOwner): a derived contract has no
// design of its own to re-open. So the Manager's own write counts its derived clients' findings as its
// own (cured in the Manager's contract, a retry's to clear), and a client's write names the Manager's
// contract, never its own derived one.
func refusalOwner(o testplan.Owner, own map[string]bool, mirrors map[string]string) string {
	o = projectstate.MirroredOwner(mirrors, o)
	if d, ok := o.(testplan.DetailedDesign); ok && !own[d.Component] {
		return "serviceContracts." + d.Component
	}
	return ownerSlot(o)
}

// ownContractKeys is the contract keys the component componentID files its contracts under: its own
// key and every facet filed as its. A project with no System, or a component it does not name, owns
// none.
func ownContractKeys(p projectstate.Project, componentID string) map[string]bool {
	own := map[string]bool{}
	_, key, err := contractComponent(p, componentID)
	if err != nil {
		return own
	}
	own[key] = true
	for k, sc := range p.ServiceContracts {
		if sc.Component == key || sc.Component == componentID {
			own[k] = true
		}
	}
	return own
}

// ruleOwner is the wire name of the slot that owns the rule, or "" when no slot does.
func ruleOwner(ruleID string) string {
	if kind, class := projectstate.AttributeRule(ruleID); class == projectstate.AttribSlot {
		return kind.WireName()
	}
	return ""
}

// appendLine appends b to the file at path in ONE write, so concurrent sessions never interleave lines.
func appendLine(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // the venue-named sidecar
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}
