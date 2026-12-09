package main

// designgates.go — the whole-document gate every record path is held to is framework-go/validate: the
// methodcheck rules plus the existential design gates (OBS-E, PRE-E, RUNAS-E, DISC-E, VALUE) at every
// scope. Its testplan findings are typed: each carries the Owner who must act and the Remedies they may
// apply. This file keeps that type alongside the flattened methodcheck findings the severity policies
// read, so a refusal names its owner from the finding itself, and a design session's slot scoping
// attributes a design finding to the slot its owner names rather than guessing from the rule id.

import (
	"maps"
	"slices"
	"strings"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/testgen"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// validateOptions is what every enforcement point tells framework-go/validate about the platform
// (projectstate.GateValidateOptions, which the delivery Manager's re-admission takes too): the
// methodcheck options, and phase 7 of every plan's check (tier1, testgen.Tier1: lower, emit and
// typecheck the fill), so a plan the generator cannot emit is refused at its record and reported by
// every whole-document gate.
func validateOptions() validate.Options {
	o := projectstate.GateValidateOptions()
	o.Tier1 = tier1
	return o
}

// tier1 is phase 7 of a plan's check; a test replaces it to stand in for a generator gap.
var tier1 = testgen.Tier1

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

// documentFindings is validate.Run over raw: every finding flattened in validate.ProjectJSON's order
// (the methodcheck findings, then each design finding rendered, then each recorded plan's findings in
// contract key order, located in that plan), and the typed finding each one was rendered from, by
// position.
func documentFindings(raw []byte) ([]methodcheck.Finding, typedIndex, error) {
	r, err := validate.Run(raw, validateOptions())
	if err != nil {
		return nil, nil, err
	}
	out, idx := flattenResult(r)
	return out, idx, nil
}

// flattenResult is documentFindings over a validate.Run result already in hand.
func flattenResult(r validate.Result) ([]methodcheck.Finding, typedIndex) {
	out := slices.Clone(r.Method)
	idx := make(typedIndex, len(r.Method))
	for i := range r.Plan {
		out = append(out, r.Plan[i].ToMethodcheck())
		idx = append(idx, &r.Plan[i])
	}
	for _, c := range slices.Sorted(maps.Keys(r.Plans)) {
		fs := r.Plans[c]
		for i := range fs {
			out = append(out, inPlan(c, fs[i]))
			idx = append(idx, &fs[i])
		}
	}
	return out, idx
}

// inPlan renders a finding of contract c's plan with its location prefixed by the plan's, as
// validate.ProjectJSON renders it: a hole id is unique only within its plan.
func inPlan(c string, f testplan.Finding) methodcheck.Finding {
	m := f.ToMethodcheck()
	loc := *m.Location
	section := "phaseArtifacts.testPlan." + c
	if c == testplan.AcceptanceKey {
		section = "phaseArtifacts.acceptancePlan"
	}
	loc.Section = section + " " + loc.Section
	m.Location = &loc
	return m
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

// remedyText names one typed remedy (projectstate.RemedyText: the plan blocker's admission, in the
// delivery Manager too, renders a finding the same way).
func remedyText(r testplan.Remedy) string { return projectstate.RemedyText(r) }

// typedText is a typed finding's owner and remedies, as a refusal states them.
func typedText(t testplan.Finding) string { return projectstate.TypedFindingText(t) }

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
