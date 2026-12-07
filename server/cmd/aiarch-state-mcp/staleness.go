package main

// staleness.go — the GATE SEVERITY POLICY seam: the two founder-ratified downgrades
// (2026-07-06) that keep the single-writer-per-slot design rail from deadlocking on
// whole-document validation. applyGateSeverityPolicies composes them, then applies the project's
// own RULE WAIVERS (ruling 8: a conscious, dated exception to one named rule, Warning until it
// expires):
//
//  1. STALENESS-AWARE severity for the CROSS-ARTIFACT System×OperationalConcepts join
//     rules (applyStaleBasisDowngrades — the first half of the deadlock class; below).
//     The app-side System×ActivityList join this used to mirror (ACT-* rules of
//     crossartifact.go) is retired 2026-08-09 — coverage moved from validation to
//     derivation, so there is no ACT-* Error left to downgrade.
//  2. SLOT-SCOPED severity (applySlotScopeDowngrades — the second half): findings
//     attributable to a specific artifact slot are Errors ONLY when that slot is the
//     one the session is amending (the AMBIENT slot). Findings on OTHER slots are
//     pre-existing committed data this session cannot write — GRANDFATHERED defects
//     (committed under an older gate generation) would otherwise keep every sibling
//     amendment PR red, pairwise-deadlocking amendments on newly-strengthened rules
//     (observed live on gtdapp 5-amend-2: 24 UC-VARIATION-REF errors in the committed
//     CoreUseCases slot blocked the System amendment, which cannot write slot 4 — and
//     a slot-4 session could not fix slot-5 defects either).
//
// Structural failures are NEVER downgraded: decode failures and RequireModelFields
// reject before findings exist, a rule id with no slot attribution keeps full severity
// by construction, and every rule ATTRIBUTED TO THE AMBIENT SLOT keeps full severity —
// including the ambient slot's name-resolution integrity INTO other slots (those rules
// are attributed to the referencing slot, e.g. USECASE-DYNAMIC-MISSING, the DV-*
// family, and the CC-* call-chain family are System-attributed even though they read
// CoreUseCases).
//
// THE ORIGINAL (STALENESS) DEADLOCK: the System slot carries components/relationships/dynamicViews only; the
// deployment topology (containers + environments) is carried by OperationalConcepts. The
// DEP-* deployment-consistency rules JOIN the two artifacts (every environment must
// instance every container-eligible System component). But the design rail amends ONE
// slot per session — a System amendment that ADDS components can never satisfy
// DEP-COVERAGE in the same draft (the deployment update is a LATER OperationalConcepts
// amendment), and that later amendment could not run first either (it would reference
// components that do not exist yet). Observed live on gtdapp 2026-07-06: the amendment
// adding the Webapp/MCP/Agent Clients + Agent Policy Manager hard-failed the Method gate.
//
// THE FIX: make the gate agree with the rail's OWN staleness semantics. Committing an
// upstream amendment flags every already-committed downstream slot StaleBasis=true
// (projectstate commitTransition, F38) — i.e. the cascade fires exactly when downstream
// reconciliation becomes pending. While the joined counterpart slot is flagged stale,
// the cross-artifact rules that READ it are advisory, not blocking: their Error findings
// downgrade to Warning. Sealing the phase with an unreconciled slot stays impossible via
// the STALE-UNACKED AdvancePhase gate (a19a25b) — the downgrade only unblocks the
// amendment TRAFFIC, never the phase seal. Single-artifact and same-artifact rules keep
// full severity: a draft must always be internally coherent.
//
// These policies are applied at EVERY app-side enforcement point of the methodcheck
// rules — putDraftModel's in-loop gate (which knows its ambient slot from the job env),
// applyConstructionMutation's gate (whole-document: a construct session has no design
// ambient slot), and the `validate` one-shot subcommand the seated design workflow runs
// as the REQUIRED PR check (`--slot` threads the job's ambient artifact; absent flag =
// whole-document) — so the in-loop and CI verdicts can never disagree.

import (
	"slices"
	"strings"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// applyGateSeverityPolicies is the single composition every enforcement point calls.
// It FIRST appends the app-side cross-artifact rules (crossartifact.go — this is the
// one seam every enforcement point already routes through, so appending here is what
// keeps the in-loop and CI verdicts identical for the app-side rules too), then the
// staleness downgrades (their annotation is the more specific), then — when the caller
// has an ambient artifact slot (a design session / a --slot CI run) — the slot-scoped
// downgrade as the general fallback beneath them. hasAmbient=false is the
// whole-document mode: rules + staleness only, exactly the pre-slot-scoping behavior.
func applyGateSeverityPolicies(proj projectstate.Project, ambient projectstate.ArtifactKind, hasAmbient bool, findings []methodcheck.Finding) []methodcheck.Finding {
	return applyGateSeverityPoliciesTyped(proj, ambient, hasAmbient, findings, nil)
}

// applyGateSeverityPoliciesTyped is applyGateSeverityPolicies over a finding set that carries the
// typed design findings it was rendered from (framework-go/validate, designgates.go): the slot-scoped
// downgrade attributes each of those to the slot its Owner names, never by its rule id.
func applyGateSeverityPoliciesTyped(proj projectstate.Project, ambient projectstate.ArtifactKind, hasAmbient bool, findings []methodcheck.Finding, typed typedIndex) []methodcheck.Finding {
	findings = appendAppSideCrossArtifactFindings(proj, findings)
	return applySeverityPolicies(proj, ambient, hasAmbient, findings, typed)
}

// applySeverityPolicies is the severity half of applyGateSeverityPoliciesTyped: the staleness
// downgrades, the slot-scoped downgrade (with an ambient slot only) and the document's rule waivers.
// It adds no finding, so a gate scoped to part of the document (a test plan's write) applies it
// without widening its scope.
func applySeverityPolicies(proj projectstate.Project, ambient projectstate.ArtifactKind, hasAmbient bool, findings []methodcheck.Finding, typed typedIndex) []methodcheck.Finding {
	findings = applyStaleBasisDowngrades(proj, findings)
	if hasAmbient {
		findings = applySlotScopeDowngradesTyped(ambient, findings, typed)
	}
	return projectstate.ApplyRuleWaivers(proj.RuleWaivers, waiverToday(), findings, typed)
}

// writeGatePolicies is the severity policies every state write applies, in whole-document mode (no
// ambient slot): the construction verbs' writeGate and a test plan's write gate (planGateFindings)
// both call it, so a waiver or downgrade that holds for one holds for the other.
func writeGatePolicies(proj projectstate.Project, findings []methodcheck.Finding, typed typedIndex) []methodcheck.Finding {
	return applySeverityPolicies(proj, 0, false, findings, typed)
}

// waiverToday is the clock a rule waiver's expiry is read against; a test replaces it.
var waiverToday = func() time.Time { return time.Now().UTC() }

// systemOpConceptsJoinRules is the closed set of methodcheck rules that JOIN
// System × OperationalConcepts — the deployment-consistency predicates whose subject is
// the System component graph matched against the OperationalConcepts deployment
// topology (framework-go/methodcheck/rules_deployment.go, deploymentConsistency):
//
//   - DEP-COVERAGE        (Error)   every required environment instances every
//     container-eligible System component
//   - DEP-GRAPH-IDENTITY  (Error)   the deployed component set is identical across
//     profiles / test is a superset of the System-internal set
//   - DEP-MEMBER-EXIST    (Error)   every container member names a System component
//     (fires on the rename/removal direction of the same join)
//   - DEP-RESOURCE-PRESENT (already Warning) every System Resource appears as
//     deployment infrastructure per required profile
//   - DEP-PLANNED-SKIPPED (already Info) the planned-component coverage exemption
//
// The last two never carry Error severity today; they are listed so the set documents
// the FULL System×OperationalConcepts join surface and stays correct if their severity
// ever changes upstream.
//
// Deliberately NOT in the set (same-artifact rules, internal to the OperationalConcepts
// topology, which must hold in every draft regardless of staleness): DEP-CONTAINER-REF,
// DEP-CONTAINER-USED, DEP-MEMBER-EXCLUSIVE, DEP-PROFILE-SET, DEP-NODE-WELLFORMED.
var systemOpConceptsJoinRules = map[methodcheck.RuleID]bool{
	"DEP-COVERAGE":         true,
	"DEP-GRAPH-IDENTITY":   true,
	"DEP-MEMBER-EXIST":     true,
	"DEP-RESOURCE-PRESENT": true,
	"DEP-PLANNED-SKIPPED":  true,
}

// staleDowngradeNote is appended to every downgraded finding so the gate log states
// WHY the rule did not block and WHEN it will again.
const staleDowngradeNote = " [downgraded to warning: the operationalConcepts slot is flagged stale-basis, so its reconciliation with the System is pending by design; this System×OperationalConcepts rule regains Error severity once the slot is re-committed or its staleness acknowledged]"

// applyStaleBasisDowngrades applies the staleness-aware severity policy over a
// methodcheck finding set: when the OperationalConcepts slot of proj carries
// StaleBasis=true, every Error finding of a System×OperationalConcepts join rule is
// downgraded to Warning (annotated with the reason). All other findings — every
// single-artifact rule, every same-artifact deployment rule, and everything when the
// slot is NOT stale — pass through untouched.
func applyStaleBasisDowngrades(proj projectstate.Project, findings []methodcheck.Finding) []methodcheck.Finding {
	if !proj.OperationalConcepts.StaleBasis {
		return findings
	}
	out := make([]methodcheck.Finding, len(findings))
	for i, f := range findings {
		if f.Severity == methodcheck.SeverityError && systemOpConceptsJoinRules[f.RuleID] {
			f.Severity = methodcheck.SeverityWarning
			f.Message += staleDowngradeNote
		}
		out[i] = f
	}
	return out
}

// ---------------------------------------------------------------------------------
// The CONTRACTS-PENDING window is NOT here. SCN-UNADDRESSED, SCN-ACTOR-PATH-CLIENT and
// CONTRACT-CLIENT read the whole contract set, so they are advisory until the contracts of
// every component still to be constructed are recorded; that window is a property of methodcheck's
// rule registry (ruleFullSeverity, methodcheck.ContractsStillToCome), applied inside
// ValidateProject. This seam used to carry its own copy, which the generated gate every built app
// runs (methodcheck.Check) did not have: the record verb accepted a contract and the very next
// command:arch check refused the same state (RUN-029).
// ---------------------------------------------------------------------------------

// ---------------------------------------------------------------------------------
// SLOT-SCOPED severity (policy 2) — the general fallback beneath the staleness case.
// ---------------------------------------------------------------------------------

// The rule→slot attribution table (which slot owns fixing a rule family's findings)
// lives in projectstate (RuleAttribution / AttributeRule), where the agent task spec's
// slot rule checks read the same registry.

// applySlotScopeDowngrades applies the slot-scoped severity policy for a session whose
// AMBIENT slot is ambient: an Error finding attributed to a DIFFERENT artifact slot (or
// to the construction-owned testing state) is pre-existing committed data this session
// cannot write — downgraded to Warning with the owning slot named, so the reviewer sees
// exactly which slot's own amendment must fix it. Ambient-slot findings and
// unattributed findings keep full severity.
func applySlotScopeDowngrades(ambient projectstate.ArtifactKind, findings []methodcheck.Finding) []methodcheck.Finding {
	return applySlotScopeDowngradesTyped(ambient, findings, nil)
}

// applySlotScopeDowngradesTyped is applySlotScopeDowngrades where a finding rendered from a typed
// design finding is attributed by its Owner: Architecture and UseCases to their slots, a contract's or
// a plan's to that construction artifact (which no design session writes), a platform gap to none.
func applySlotScopeDowngradesTyped(ambient projectstate.ArtifactKind, findings []methodcheck.Finding, typed typedIndex) []methodcheck.Finding {
	out := make([]methodcheck.Finding, len(findings))
	for i, f := range findings {
		out[i] = f
		if f.Severity != methodcheck.SeverityError {
			continue
		}
		if t, ok := typed.at(i); ok {
			kind, isSlot, elsewhere := ownerScope(t.Owner())
			switch {
			case isSlot && kind != ambient:
				out[i].Severity = methodcheck.SeverityWarning
				out[i].Message += slotScopeDowngradeNote(kind.WireName())
			case !isSlot && elsewhere != "":
				out[i].Severity = methodcheck.SeverityWarning
				out[i].Message += slotScopeDowngradeNote(elsewhere)
			}
			continue
		}
		kind, class := projectstate.AttributeRule(string(f.RuleID))
		switch class {
		case projectstate.AttribSlot:
			if kind != ambient {
				out[i].Severity = methodcheck.SeverityWarning
				out[i].Message += slotScopeDowngradeNote(kind.WireName())
			}
		case projectstate.AttribTesting:
			out[i].Severity = methodcheck.SeverityWarning
			out[i].Message += slotScopeDowngradeNote("testingState")
		case projectstate.AttribActivityExecution:
			out[i].Severity = methodcheck.SeverityWarning
			out[i].Message += slotScopeDowngradeNote("activityExecution")
		case projectstate.AttribNone, projectstate.AttribContract:
			// structural / unknown — full severity. AttributeRule never answers AttribContract: a
			// contract owner is a typed finding's, scoped by ownerScope above.
		}
	}
	return out
}

// slotScopeDowngradeNote names the slot that owns fixing a downgraded finding.
func slotScopeDowngradeNote(owner string) string {
	return " [downgraded to warning: pre-existing on the " + owner + " slot, which this session cannot write — fix via that slot's own amendment]"
}

// ---------------------------------------------------------------------------------
// A STALE PLAN DOES NOT LOCK ITS OWN DESIGN. A recorded plan fills one form of its contract; when a
// design amendment changes that form (a contract op gains a param), the plan's own findings turn
// Error (STALE/missing at every new hole) until the plan is re-filled. Held at full severity by the
// whole-document gate, they would refuse the very amendment that made them, and every other write,
// before the plan can be re-filled: a deadlock. The re-fill is owed by the component's test-plan task
// (stp), which re-opening its design review restages, so until then the stale plan's own findings
// are Warnings for every write but the plan's own record. The plan's own record, its rule:tp check,
// checkTestPlan and CI (validate.Check) never read this policy, so they still hold them as Errors.
// ---------------------------------------------------------------------------------

// stalePlanNote is appended to every finding the stale-plan policy downgrades.
const stalePlanNote = " [downgraded to warning for this write: the plan fills an older form of its contract, which a design amendment changed; its re-fill is owed by the component's restaged test-plan task (stp), and the plan's own record, its rule:tp check and CI still hold it as an Error]"

// applyStalePlanDowngrades downgrades to Warning each Error a recorded plan owns (Owner ThisPlan,
// located in that plan by the whole-document gate) whose plan fills an older form than the committed
// design derives: its formDigest is not the current form's Digest. own names the plan whose own
// record the write is ("" for none); its findings keep their severity.
func applyStalePlanDowngrades(proj projectstate.Project, findings []methodcheck.Finding, typed typedIndex, own string) []methodcheck.Finding {
	planOf := func(i int) (string, bool) {
		f := findings[i]
		if f.Severity != methodcheck.SeverityError {
			return "", false
		}
		t, ok := typed.at(i)
		if !ok {
			return "", false
		}
		if _, mine := t.Owner().(testplan.ThisPlan); !mine {
			return "", false
		}
		c, ok := planOfSection(sectionOf(f))
		return c, ok && c != own
	}
	candidates := map[string]bool{}
	for i := range findings {
		if c, ok := planOf(i); ok {
			candidates[c] = true
		}
	}
	if len(candidates) == 0 {
		return findings
	}
	stale := stalePlans(proj, candidates)
	out := slices.Clone(findings)
	for i := range out {
		if c, ok := planOf(i); ok && stale[c] {
			out[i].Severity = methodcheck.SeverityWarning
			out[i].Message += stalePlanNote
		}
	}
	return out
}

// planOfSection is the plan a finding the whole-document gate located in a plan sits in (inPlan's
// "phaseArtifacts.testPlan.<contract> ..." or "phaseArtifacts.acceptancePlan ...").
func planOfSection(section string) (string, bool) {
	if rest, ok := strings.CutPrefix(section, "phaseArtifacts.testPlan."); ok {
		c, _, _ := strings.Cut(rest, " ")
		return c, c != ""
	}
	if strings.HasPrefix(section, "phaseArtifacts.acceptancePlan ") {
		return testplan.AcceptanceKey, true
	}
	return "", false
}

// stalePlans reports, of the named plans, those whose recorded formDigest is not the Digest of the
// form the committed design derives now (or whose form no longer derives at all).
func stalePlans(proj projectstate.Project, plans map[string]bool) map[string]bool {
	out := map[string]bool{}
	if proj.PhaseArtifacts == nil {
		return out
	}
	raw, err := projectstate.EncodeProjectJSON(proj)
	if err != nil {
		return out
	}
	p, ok, err := methodcheck.DecodeProject(raw)
	if err != nil || !ok {
		return out
	}
	for c := range plans {
		var digest string
		switch rec, has := proj.PhaseArtifacts.TestPlan[c]; {
		case has:
			digest = rec.FormDigest
		case c == testplan.AcceptanceKey && proj.PhaseArtifacts.AcceptancePlan != nil:
			digest = proj.PhaseArtifacts.AcceptancePlan.FormDigest
		default:
			continue
		}
		form, err := testplan.Form(p, c)
		out[c] = err != nil || form.Digest != digest
	}
	return out
}
