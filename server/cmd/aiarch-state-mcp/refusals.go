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
// design findings they were rendered from), to the session's sidecar. A session with no sidecar
// records nothing. A sidecar that cannot be written is warned about, never fatal: the agent still
// gets the refusal, and the venue falls back to what it knew before.
func (s *Session) recordRefusal(what string, errs []methodcheck.Finding, typed []testplan.Finding) {
	if s.RefusalsFile == "" {
		return
	}
	line, err := json.Marshal(writeRefusal(what, errs, typed))
	if err == nil {
		err = appendLine(s.RefusalsFile, append(line, '\n'))
	}
	if err != nil {
		warnf("the write refusal could not be recorded for the venue: %v", err)
	}
}

// writeRefusal is the typed cause of a refused write of the named kind: every Error finding, each with
// the design slot that owns it, or "" when no design slot does. A finding rendered from a typed design
// finding takes its owner from that finding, and its message names the owner and the typed remedies
// (a contract's detailed design, cured by AddReadOp, ...); any other finding is owned by its rule.
func writeRefusal(what string, errs []methodcheck.Finding, typed []testplan.Finding) agenticjob.WriteRefused {
	out := agenticjob.WriteRefused{Verb: what, Findings: make([]agenticjob.RefusedFinding, 0, len(errs))}
	for _, f := range errs {
		owner, msg := ruleOwner(string(f.RuleID)), f.Message
		if t, ok := typedOf(typed, f); ok {
			owner, msg = ownerSlot(t.Owner()), msg+" ["+typedText(t)+"]"
		}
		out.Findings = append(out.Findings, agenticjob.RefusedFinding{
			RuleID: string(f.RuleID), Severity: refusalSeverity, Message: msg, OwnerSlot: owner,
		})
	}
	return out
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
