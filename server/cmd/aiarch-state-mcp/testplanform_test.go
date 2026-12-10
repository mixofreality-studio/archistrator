package main

// testplanform_test.go — the stp agent reads its plan form with the Read tool alone (final-review A1).
// Claude Code saves any MCP text result over 50,000 characters to a file verbatim and hands the model
// only the path; Read pages that file by lines and truncates a line past 2,000 characters. So every
// stp-facing result is many short lines: the form pretty-printed, the check's findings one per line.

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
)

// readLineLimit is the longest line the Read tool returns whole.
const readLineLimit = 2000

// pageable fails the test when out is one line, or has a line Read would truncate, and returns its
// size and longest line.
func pageable(t *testing.T, what, out string) (int, int) {
	t.Helper()
	lines := strings.Split(out, "\n")
	longest := 0
	for i, l := range lines {
		n := utf8.RuneCountInString(l)
		longest = max(longest, n)
		if n > readLineLimit {
			t.Errorf("%s: line %d is %d characters; Read truncates past %d: %.200s", what, i+1, n, readLineLimit, l)
		}
	}
	if len(out) > 2*readLineLimit && len(lines) < 2 {
		t.Errorf("%s: %d characters on one line cannot be paged by lines", what, len(out))
	}
	return len(out), longest
}

// formKeys is every todomvc plan key the document files a plan under: the fixture's test plans and
// the acceptance plan.
func (r planRig) formKeys(t *testing.T) []string {
	t.Helper()
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, k := range slices.Sorted(maps.Keys(r.fx.PhaseArtifacts.TestPlan)) {
		if planKeyRefusal(raw, k) == nil {
			keys = append(keys, k)
		}
	}
	if len(keys) < 8 {
		t.Fatalf("only %d todomvc plan keys have a contract: %v", len(keys), keys)
	}
	return append(keys, testplan.AcceptanceKey)
}

// unfolded is the verb's result decoded, with every folded string ({"foldedText": [pieces]}) joined
// back into the string it was.
func unfolded(t *testing.T, out string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("the result is not JSON: %v", err)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			if pieces, ok := x[foldedTextKey].([]any); ok && len(x) == 1 {
				var b strings.Builder
				for _, p := range pieces {
					b.WriteString(p.(string))
				}
				return b.String()
			}
			for k, e := range x {
				x[k] = walk(e)
			}
		case []any:
			for i, e := range x {
				x[i] = walk(e)
			}
		}
		return v
	}
	return walk(v)
}

// wireForm is testplan.Form of key over the rig's document, as its wire JSON decodes.
func wireForm(t *testing.T, r planRig, key string) any {
	t.Helper()
	_, raw, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := methodcheck.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	form, err := testplan.Form(p, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// A folded string joins back to itself, escapes and multi-byte characters intact, and no piece
// splits an escape.
func TestFoldLongStrings_Lossless(t *testing.T) {
	long := strings.Repeat(`a "quoted" é → \ word `, 200)
	b, err := json.MarshalIndent(map[string]any{"title": long, "list": []string{long, "short"}}, "", formIndent)
	if err != nil {
		t.Fatal(err)
	}
	out := foldLongStrings(string(b))
	pageable(t, "folded", out)
	if !strings.Contains(out, foldedTextKey) {
		t.Fatal("nothing was folded: the case proves nothing")
	}
	got := unfolded(t, out).(map[string]any)
	if got["title"] != long || got["list"].([]any)[0] != long || got["list"].([]any)[1] != "short" {
		t.Fatalf("the folded strings do not join back to themselves")
	}
}

// Every todomvc form the verb emits, and the check's report over an empty fill of it, can be read
// in pages: many lines, none past Read's line limit.
func TestGetTestPlanForm_EveryTodomvcFormReadsInPages(t *testing.T) {
	r := newPlanRig(t)
	for _, key := range r.formKeys(t) {
		r.s.ComponentID, r.s.ActivityID = "", ""
		if key != testplan.AcceptanceKey {
			c := conformanceComponentOf(t, r.birth, key)
			r.s.ComponentID, r.s.ActivityID = c.ID, "C-"+c.ID
		}
		out, err := r.s.getTestPlanForm(getTestPlanFormInput{Contract: key})
		if err != nil {
			t.Fatalf("getTestPlanForm(%s): %v", key, err)
		}
		size, longest := pageable(t, "form "+key, out)
		t.Logf("form %-22s %7d bytes, %6d lines, longest line %4d", key, size, strings.Count(out, "\n")+1, longest)
		if got, want := unfolded(t, out), wireForm(t, r, key); !reflect.DeepEqual(got, want) {
			t.Errorf("form %s: unfolded, the result is not testplan.Form's wire JSON", key)
		}
		for _, partial := range []bool{false, true} {
			chk, err := r.s.checkTestPlan(checkTestPlanInput{Contract: key, Fill: json.RawMessage(`{"formDigest":"x","holes":{}}`), Partial: partial})
			if err != nil {
				chk = err.Error()
			}
			size, longest := pageable(t, "checkTestPlan "+key, chk)
			t.Logf("check %-21s partial=%-5v %7d bytes, longest line %4d", key, partial, size, longest)
		}
	}
}

// With scenario, the verb returns that scenario's form alone with every other field of the form, so
// the engineer re-reads one scenario cheaply; an id the form lacks is refused with the ids it has.
func TestGetTestPlanForm_OneScenario(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	whole, full := formFields(t, r, "")
	var scenarios []json.RawMessage
	if err := json.Unmarshal(full["scenarios"], &scenarios); err != nil || len(scenarios) < 2 {
		t.Fatalf("the form has %d scenarios (%v); the case needs two", len(scenarios), err)
	}
	var second struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(scenarios[1], &second); err != nil || second.ID == "" {
		t.Fatalf("the second scenario has no id: %v", err)
	}
	one, got := formFields(t, r, second.ID)
	pageable(t, "scenario "+second.ID, one)
	for field, v := range full {
		if field == "scenarios" {
			continue
		}
		if !jsonEqual(got[field], v) {
			t.Errorf("field %s differs from the whole form's", field)
		}
	}
	var only []json.RawMessage
	if err := json.Unmarshal(got["scenarios"], &only); err != nil || len(only) != 1 || !jsonEqual(only[0], scenarios[1]) {
		t.Fatalf("scenario %s: want exactly the whole form's scenario, got %d scenarios", second.ID, len(only))
	}
	if len(one) >= len(whole) {
		t.Errorf("one scenario (%d bytes) is not smaller than the whole form (%d bytes)", len(one), len(whole))
	}
	_, err := r.s.getTestPlanForm(getTestPlanFormInput{Contract: planKey, Scenario: "no-such-scenario"})
	if err == nil || !strings.Contains(err.Error(), second.ID) {
		t.Errorf("an unknown scenario must be refused naming the form's scenarios; got %v", err)
	}
}

// formFields is planKey's form as the verb returns it (one scenario of it when scenario is set) and its
// top-level fields.
func formFields(t *testing.T, r planRig, scenario string) (string, map[string]json.RawMessage) {
	t.Helper()
	out, err := r.s.getTestPlanForm(getTestPlanFormInput{Contract: planKey, Scenario: scenario})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &fields); err != nil {
		t.Fatal(err)
	}
	return out, fields
}
