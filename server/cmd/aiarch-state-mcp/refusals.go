package main

// refusals.go is the typed channel a write refusal takes out of this session. The refusal exists
// nowhere else a supervisor can read: applyConstructionMutation returns it to the agent as a tool
// error, so in RUN-028 the eight UC-OUTCOME-AT-ASKING-SURFACE refusals of every N-ATP attempt reached
// supervision only inside the agent's truncated prose. The venue names a sidecar file in
// AIARCH_REFUSALS_FILE; each refusal is appended to it as one agenticjob.WriteRefused JSON line, its
// findings attributed to the design slot that owns each rule (projectstate.AttributeRule), and the
// venue reads it once the run is over. TP-OP-OBSERVABLE is the one rule attributed by where the cure
// lies rather than by rule id alone (ISS-037-3, see architectureTwins).

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// refusalSeverity is the severity every recorded finding carries: the write gate keeps only Errors.
const refusalSeverity = "error"

// ruleTPOpObservable is the test-plan rule that refuses an owed op no drawn read observes.
const ruleTPOpObservable = "TP-OP-OBSERVABLE"

// tpSectionPrefix leads the Section of a TP finding located at one service contract.
const tpSectionPrefix = "serviceContracts."

// architectureTwins maps each architecture twin of TP-OP-OBSERVABLE to the kind of System component
// its finding is located at (ISS-037-3). The whole-document gate emits a twin beside the TP finding
// when no drawn read reaches the component: for a pre-gate architecture the only cure is a systemDesign
// amendment, never a contract edit, so the refusal must read as the System slot's defect and end the
// activity on attempt 1 instead of burning every retry on an uncurable contract (RUN-037).
var architectureTwins = map[string]projectstate.ComponentKind{
	"SYS-LEAF-UNOBSERVED": projectstate.CompUtility,
	"SYS-RESOURCE-UNREAD": projectstate.CompResource,
}

// recordRefusal appends the refusal of the write named what, for the findings errs, to the session's
// sidecar. A session with no sidecar records nothing. A sidecar that cannot be written is warned about,
// never fatal: the agent still gets the refusal, and the venue falls back to what it knew before.
func (s *Session) recordRefusal(what string, errs []methodcheck.Finding, proj projectstate.Project) {
	if s.RefusalsFile == "" {
		return
	}
	line, err := json.Marshal(writeRefusal(what, errs, proj))
	if err == nil {
		err = appendLine(s.RefusalsFile, append(line, '\n'))
	}
	if err != nil {
		warnf("the write refusal could not be recorded for the venue: %v", err)
	}
}

// writeRefusal is the typed cause of a refused write of the named kind: every Error finding, each with
// the design slot that owns its rule, or "" for a rule no slot owns. A TP-OP-OBSERVABLE finding takes
// the owner of an architecture twin in the same finding set that covers its component (ISS-037-3).
func writeRefusal(what string, errs []methodcheck.Finding, proj projectstate.Project) agenticjob.WriteRefused {
	out := agenticjob.WriteRefused{Verb: what, Findings: make([]agenticjob.RefusedFinding, 0, len(errs))}
	for _, f := range errs {
		owner := ruleOwner(string(f.RuleID))
		if owner == "" && string(f.RuleID) == ruleTPOpObservable {
			owner = twinOwner(f, errs, proj)
		}
		out.Findings = append(out.Findings, agenticjob.RefusedFinding{
			RuleID: string(f.RuleID), Severity: refusalSeverity, Message: f.Message, OwnerSlot: owner,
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

// twinOwner is the owner of the first architecture twin in errs whose subject covers the component
// the TP finding tp is located at, or "" when none does (the cure then lies in the contract).
func twinOwner(tp methodcheck.Finding, errs []methodcheck.Finding, proj projectstate.Project) string {
	sys, ok := proj.SystemDesign.Model.(*projectstate.System)
	if !ok || sys == nil || tp.Location == nil || !strings.HasPrefix(tp.Location.Section, tpSectionPrefix) {
		return ""
	}
	key := strings.TrimPrefix(tp.Location.Section, tpSectionPrefix)
	for i := range sys.Components {
		x := sys.Components[i]
		if x.ContractKey == nil || *x.ContractKey != key {
			continue
		}
		for _, f := range errs {
			if subject, ok := twinSubject(sys, f); ok && covers(sys, x, subject) {
				return ruleOwner(string(f.RuleID))
			}
		}
		return ""
	}
	return ""
}

// twinSubject is the System component an architecture-twin finding is located at; false when f is no
// twin, its ordinal is out of range, or the component is not of the kind the twin requires.
func twinSubject(sys *projectstate.System, f methodcheck.Finding) (projectstate.Component, bool) {
	kind, twin := architectureTwins[string(f.RuleID)]
	if !twin || f.Location == nil || f.Location.Ordinal < 1 || f.Location.Ordinal > len(sys.Components) {
		return projectstate.Component{}, false
	}
	subject := sys.Components[f.Location.Ordinal-1]
	return subject, subject.Kind == kind
}

// covers reports whether a twin whose subject is subject names x: x itself, or a Resource x relates to.
func covers(sys *projectstate.System, x, subject projectstate.Component) bool {
	return subject.ID == x.ID || (subject.Kind == projectstate.CompResource && related(sys, x.ID, subject.ID))
}

// related reports whether the System draws a relationship between components a and b, either way.
func related(sys *projectstate.System, a, b string) bool {
	for _, r := range sys.Relationships {
		if (r.From == a && r.To == b) || (r.From == b && r.To == a) {
			return true
		}
	}
	return false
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
