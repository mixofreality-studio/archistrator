package main

// fixline_test.go pins that a finding's remediation (Finding.Fix) reaches an agent through every
// surface this module renders findings on, in the platform's own format (framework-go methodcheck
// formatFinding: "\n         → fix: <text>", never on an informational finding).

import (
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
)

func TestFindingFixReachesEverySurface(t *testing.T) {
	f := methodcheck.Finding{
		RuleID: "X-RULE", Severity: methodcheck.SeverityError, Message: "something is wrong",
		Location: &methodcheck.Location{Section: "serviceContracts.a"}, Fix: "do the remedy",
	}
	const want = "\n         → fix: do the remedy"
	if got := fixLine(f); got != want {
		t.Errorf("fixLine = %q, want %q", got, want)
	}
	if got := formatFindings([]methodcheck.Finding{f}); !strings.Contains(got, "something is wrong"+want) {
		t.Errorf("formatFindings (MCP refusals) drops the fix: %q", got)
	}
	if got := formatGateFinding(f); !strings.HasSuffix(got, "(at serviceContracts.a)"+want) {
		t.Errorf("formatGateFinding (the validate verb, gate logs) drops the fix: %q", got)
	}
	f.Fix = ""
	if fixLine(f) != "" || strings.Contains(formatFindings([]methodcheck.Finding{f}), "fix:") {
		t.Error("a finding with no fix printed a fix line")
	}
	f.Fix, f.Severity = "do the remedy", methodcheck.SeverityInfo
	if fixLine(f) != "" || strings.Contains(formatGateFinding(f), "fix:") {
		t.Error("an informational finding printed a fix line, which the platform's formatFinding does not")
	}
}
