package main

// designgates.go — the whole-document gate every record path is held to is framework-go/validate: the
// methodcheck rules plus the existential design gates (OBS-E, PRE-E, RUNAS-E, DISC-E, VALUE) at every
// scope. Its testplan findings are typed: each carries the Owner who must act and the Remedies they may
// apply. This file keeps that type alongside the flattened methodcheck findings the severity policies
// read, so a refusal names its owner from the finding itself, and a design session's slot scoping
// attributes a design finding to the slot its owner names rather than guessing from the rule id.

import (
	"fmt"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// validateOptions is what every enforcement point tells framework-go/validate about the platform.
func validateOptions() validate.Options {
	return validate.Options{Method: methodcheckOptions()}
}

// typedIndex is, for a flattened finding list, the typed finding each one was rendered from, by
// position (nil: a methodcheck finding, or one appended after the gate ran). The severity policies
// keep every finding at its position and only append, so the index stays aligned through them.
type typedIndex []*testplan.Finding

// at is the typed finding at position i, if any.
func (x typedIndex) at(i int) (testplan.Finding, bool) {
	if i < 0 || i >= len(x) || x[i] == nil {
		return testplan.Finding{}, false
	}
	return *x[i], true
}

// documentFindings is validate.Run over raw: every finding flattened (validate.ProjectJSON's order:
// the methodcheck findings, then each typed finding rendered), and the typed finding each one was
// rendered from, by position.
func documentFindings(raw []byte) ([]methodcheck.Finding, typedIndex, error) {
	r, err := validate.Run(raw, validateOptions())
	if err != nil {
		return nil, nil, err
	}
	out := make([]methodcheck.Finding, 0, len(r.Method)+len(r.Plan))
	idx := make(typedIndex, len(r.Method), len(r.Method)+len(r.Plan))
	out = append(out, r.Method...)
	for i := range r.Plan {
		out = append(out, r.Plan[i].ToMethodcheck())
		idx = append(idx, &r.Plan[i])
	}
	return out, idx, nil
}

// errorsOf is the Error findings of a policy-applied list and, aligned with them, the typed finding
// each was rendered from.
func errorsOf(findings []methodcheck.Finding, idx typedIndex) ([]methodcheck.Finding, typedIndex) {
	var errs []methodcheck.Finding
	var typed typedIndex
	for i, f := range findings {
		if f.Severity != methodcheck.SeverityError {
			continue
		}
		errs = append(errs, f)
		if t, ok := idx.at(i); ok {
			typed = append(typed, &t)
		} else {
			typed = append(typed, nil)
		}
	}
	return errs, typed
}

// sectionOf is a finding's location section, "" when it has none.
func sectionOf(f methodcheck.Finding) string {
	if f.Location == nil {
		return ""
	}
	return f.Location.Section
}

// ownerScope is where the owner of a typed finding sits for slot scoping: the design slot it names
// (isSlot), or the name of the non-slot artifact a design session cannot write (elsewhere), or neither
// (a platform gap, which keeps full severity: no amendment of any artifact cures it).
func ownerScope(o testplan.Owner) (slot projectstate.ArtifactKind, isSlot bool, elsewhere string) {
	switch v := o.(type) {
	case testplan.Architecture:
		return projectstate.KindSystem, true, ""
	case testplan.UseCases:
		return projectstate.KindCoreUseCases, true, ""
	case testplan.DetailedDesign:
		return 0, false, "serviceContracts." + v.Component
	case testplan.ThisPlan:
		return 0, false, "phaseArtifacts.testPlan"
	case testplan.Platform:
		return 0, false, ""
	}
	return 0, false, ""
}

// ownerSlot is the wire name of the design slot that owns a typed finding, or "" when no design slot
// does: a contract's or a plan's finding is the construction agent's to cure, and a platform gap is no
// slot's.
func ownerSlot(o testplan.Owner) string {
	if kind, isSlot, _ := ownerScope(o); isSlot {
		return kind.WireName()
	}
	return ""
}

// ownerText names who must act on a finding.
func ownerText(o testplan.Owner) string {
	switch v := o.(type) {
	case testplan.ThisPlan:
		return "this test plan"
	case testplan.DetailedDesign:
		return "the detailed design of " + v.Component
	case testplan.Architecture:
		return "the architecture (the System's dynamic views)"
	case testplan.UseCases:
		return "the core use cases"
	case testplan.Platform:
		return "the platform (it lacks " + v.Capability + ")"
	}
	return fmt.Sprintf("%T", o)
}

// remedyText names one typed remedy, the change by its type name (AddReadOp, DrawRead, ...).
func remedyText(r testplan.Remedy) string {
	switch v := r.(type) {
	case testplan.FillHole:
		return fmt.Sprintf("fill hole %s (%s)", v.Hole, v.Constraint)
	case testplan.PickOption:
		return fmt.Sprintf("pick one of %v for hole %s", v.Options, v.Hole)
	case testplan.AmendContract:
		return fmt.Sprintf("amend contract %s op %s: %s", v.Contract, v.Op, changeText(v.Change))
	case testplan.AmendView:
		return fmt.Sprintf("amend view %s node %s: %s", v.UseCase, v.Node, changeText(v.Change))
	case testplan.AmendUseCase:
		return fmt.Sprintf("amend use case %s node %s: %s", v.UseCase, v.Node, changeText(v.Change))
	case testplan.PlatformGap:
		return "platform gap: " + v.Capability
	}
	return fmt.Sprintf("%T", r)
}

// changeText is a typed change as its type name and fields: AddReadOp{Over:message-bus}.
func changeText(c any) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", c), "testplan.") + fmt.Sprintf("%+v", c)
}

// typedText is a typed finding's owner and remedies, as a refusal states them.
func typedText(t testplan.Finding) string {
	rs := t.Remedies()
	names := make([]string, 0, len(rs))
	for _, r := range rs {
		names = append(names, remedyText(r))
	}
	return "owner: " + ownerText(t.Owner()) + "; remedies: " + strings.Join(names, " | ")
}

// formatTypedFindings is formatFindings with each typed finding's owner and remedies under it.
func formatTypedFindings(findings []methodcheck.Finding, typed typedIndex) string {
	var b strings.Builder
	for i, f := range findings {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(formatFindings([]methodcheck.Finding{f}))
		if t, ok := typed.at(i); ok {
			b.WriteString("\n      " + typedText(t))
		}
	}
	return b.String()
}
