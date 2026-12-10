package main

// testplanform.go — getTestPlanForm, the engineer's generated plan form (SPEC §5.8). The form is a
// pure function of committed state, never stored: testplan.Form over the checkout's document, with
// each scenario's path rendered for reading and the context the values come from (the contract, the
// component's SRS, the glossary, the use cases' names) attached. The engineer fills it and checks
// the fill with checkTestPlan; the gate judges the fill against this very form.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
)

// getTestPlanFormTool is the verb's name on the aiarch-state MCP server.
const getTestPlanFormTool = "getTestPlanForm"

// getTestPlanFormDescription is the verb's description.
const getTestPlanFormDescription = "Return the generated plan form of a contract (or of the acceptance plan): every hole the test plan must answer, " +
	"grouped by scenario, with each scenario's path, guards and steps, each hole's accepted fill kinds, schema, options and ref targets, " +
	"and the context the values come from (the contract, the SRS, the glossary, the use cases). " +
	"Fill every hole (holes keyed by hole id, principals keyed by the form's actors, formDigest copied from the form), check the fill with checkTestPlan, " +
	"then record it with recordPhaseArtifact under the contract key. " +
	"A hole that accepts fails lists the callee's declared error codes (codes): a fails answer names one of them exactly. " +
	"A hole's ref targets are the first refTargetCount ids of its scenario's refTargetLists[<the hole's schema>], then its own refTargets. " +
	"The form is pretty-printed JSON; a large one arrives as a saved file path: Read it in pages with offset/limit. " +
	"A string too long for one line is folded into {\"foldedText\": [pieces]}: join the pieces with nothing between them to read it. " +
	"Pass scenario to get one scenario's form alone (with the form's other fields), to re-read it cheaply."

// getTestPlanFormInput names the contract whose form to return.
type getTestPlanFormInput struct {
	Contract string `json:"contract" jsonschema:"the serviceContracts key whose plan form to return (exactly the mapKey recordPhaseArtifact takes), or acceptance for the acceptance plan"`
	Scenario string `json:"scenario,omitempty" jsonschema:"optional: one scenario id of the form; only that scenario is returned, with the form's other fields (contract, digest, context, principals, subjects, catalog, schemas, teach, blocking)"`
}

// formIndent is the form's indent. The form is pretty-printed, never one line: Claude Code saves a
// result over 50,000 characters to a file verbatim, and the Read tool pages that file by lines and
// truncates a line past 2,000 characters, so a one-line form cannot be read at all (final-review A1).
const formIndent = " "

// getTestPlanForm is testplan.Form of the contract over the checkout's document, as indented JSON:
// the whole form, or with scenario set only that scenario of it.
func (s *Session) getTestPlanForm(in getTestPlanFormInput) (string, error) {
	key := strings.TrimSpace(in.Contract)
	if key == "" {
		return "", fmt.Errorf("getTestPlanForm needs the contract whose plan form to return")
	}
	_, raw, err := s.readProject()
	if err != nil {
		return "", err
	}
	if err := planKeyRefusal(raw, key); err != nil {
		return "", err
	}
	p, ok, err := methodcheck.DecodeProject(raw)
	if err != nil || !ok {
		return "", fmt.Errorf("the committed project state does not load: ok=%v %w", ok, err)
	}
	form, err := testplan.Form(p, key)
	if err != nil {
		return "", fmt.Errorf("the plan form of %s cannot be derived from the committed design: %w", key, err)
	}
	if id := strings.TrimSpace(in.Scenario); id != "" {
		i := slices.IndexFunc(form.Scenarios, func(sf testplan.ScenarioForm) bool { return sf.ID == id })
		if i < 0 {
			ids := make([]string, len(form.Scenarios))
			for j, sf := range form.Scenarios {
				ids[j] = sf.ID
			}
			return "", fmt.Errorf("the plan form of %s has no scenario %q; its scenarios are %s", key, id, strings.Join(ids, ", "))
		}
		form.Scenarios = form.Scenarios[i : i+1]
	}
	b, err := json.MarshalIndent(form, "", formIndent)
	if err != nil {
		return "", fmt.Errorf("encode the plan form of %s: %w", key, err)
	}
	return foldLongStrings(string(b)), nil
}

// foldAbove is the longest line foldLongStrings leaves alone, and foldWidth the most characters of a
// string one folded piece holds: both well under the Read tool's 2,000-character line limit.
const (
	foldAbove = 1500
	foldWidth = 1000
)

// foldedTextKey names the object a folded string becomes.
const foldedTextKey = "foldedText"

// foldLongStrings rewrites every line of indented JSON longer than foldAbove characters whose value is
// one string, such as a long contract title or SRS text, into {"foldedText": [<piece>, …]}: the
// string's consecutive pieces, each on its own line, which joined with nothing between them are the
// string. An indented line is only that long when it holds one long string, so every line of the
// result fits a Read line. A line it cannot fold is left as it is.
func foldLongStrings(indented string) string {
	lines := strings.Split(indented, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if utf8.RuneCountInString(l) <= foldAbove {
			out = append(out, l)
			continue
		}
		out = append(out, foldLine(l)...)
	}
	return strings.Join(out, "\n")
}

// foldLine is l folded (foldLongStrings), or l itself when its value is not one string.
func foldLine(l string) []string {
	body := strings.TrimLeft(l, " ")
	indent := l[:len(l)-len(body)]
	prefix := ""
	if tok, ok := jsonStringToken(body); ok && strings.HasPrefix(body[len(tok):], ": ") {
		prefix, body = tok+": ", body[len(tok)+2:]
	}
	tok, ok := jsonStringToken(body)
	if !ok {
		return []string{l}
	}
	trail := body[len(tok):]
	if trail != "" && trail != "," {
		return []string{l}
	}
	pieces := splitEscaped(tok[1:len(tok)-1], foldWidth)
	res := []string{indent + prefix + "{", indent + formIndent + `"` + foldedTextKey + `": [`}
	for i, p := range pieces {
		sep := ","
		if i == len(pieces)-1 {
			sep = ""
		}
		res = append(res, indent+formIndent+formIndent+`"`+p+`"`+sep)
	}
	return append(res, indent+formIndent+"]", indent+"}"+trail)
}

// jsonStringToken is the JSON string literal s starts with, quotes included.
func jsonStringToken(s string) (string, bool) {
	if !strings.HasPrefix(s, `"`) {
		return "", false
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return s[:i+1], true
		}
	}
	return "", false
}

// splitEscaped splits the escaped content of a JSON string into pieces of at most width characters,
// never inside an escape sequence, breaking after a space where one falls in a piece's second half.
func splitEscaped(content string, width int) []string {
	var units []string
	for i := 0; i < len(content); {
		var n int
		switch {
		case content[i] == '\\' && i+1 < len(content) && content[i+1] == 'u':
			n = 6
		case content[i] == '\\':
			n = 2
		default:
			_, n = utf8.DecodeRuneInString(content[i:])
		}
		n = min(n, len(content)-i)
		units = append(units, content[i:i+n])
		i += n
	}
	var pieces []string
	for len(units) > 0 {
		end := min(width, len(units))
		if end < len(units) {
			for j := end - 1; j >= width/2; j-- {
				if units[j] == " " {
					end = j + 1
					break
				}
			}
		}
		pieces = append(pieces, strings.Join(units[:end], ""))
		units = units[end:]
	}
	return pieces
}
