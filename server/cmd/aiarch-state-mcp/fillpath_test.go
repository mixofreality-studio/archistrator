package main

// fillpath_test.go — a fill reaches the plan gate by path (final-review A2). The test engineer writes
// its fill once to .aiarch/fill/<planKey>.json and edits it, instead of re-sending a 100 KB fill inline
// on every check. checkTestPlan and recordPhaseArtifact read the file and gate its bytes exactly as an
// inline fill's; a path outside .aiarch/fill/ is refused. Both verbs gate the caller's raw bytes, so
// they cannot disagree on a fill a JSON round trip would change (reviewer C M-2).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// writeFill writes b to the rig's checkout at rel and returns rel.
func (r planRig) writeFill(t *testing.T, rel string, b []byte) string {
	t.Helper()
	full := filepath.Join(r.s.StateRoot, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return rel
}

// mustMarshal is v as JSON.
func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// callRaw calls a tool of the rig's server with exactly the argument bytes given.
func callRaw(t *testing.T, cs *mcp.ClientSession, name, args string) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	if err != nil {
		return err.Error(), true
	}
	return contentText(res), res.IsError
}

// A fill sent by path is checked and recorded exactly as the same fill sent inline: the same report,
// clean or not, and the same stored plan.
func TestFillPath_CheckAndRecordReadTheFile(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	failing := r.plan(t)
	blankReturns(t, failing, returnsHoles(t, failing)[0])
	for name, plan := range map[string]map[string]any{"clean": r.plan(t), "failing": failing} {
		b := mustMarshal(t, plan)
		inline, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, Fill: b})
		if err != nil {
			t.Fatal(err)
		}
		rel := r.writeFill(t, ".aiarch/fill/"+planKey+".json", b)
		byPath, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, FillPath: rel})
		if err != nil {
			t.Fatalf("%s: checkTestPlan by path: %v", name, err)
		}
		if byPath != inline {
			t.Errorf("%s: by path the check reports\n%s\ninline\n%s", name, byPath, inline)
		}
		if abs, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, FillPath: filepath.Join(r.s.StateRoot, rel)}); err != nil || abs != inline {
			t.Errorf("%s: an absolute path under .aiarch/fill/ must be read too: %v", name, err)
		}
	}

	rel := r.writeFill(t, ".aiarch/fill/"+planKey+".json", mustMarshal(t, r.plan(t)))
	if err := r.s.recordPhaseArtifactJSON(planKey, nil, rel); err != nil {
		t.Fatalf("recordPhaseArtifact by path: %v", err)
	}
	proj, _, err := r.s.readProject()
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := proj.PhaseArtifacts.TestPlan[planKey]
	if !ok || rec.FormDigest != r.plan(t)["formDigest"] || len(rec.Holes) != len(holesOf(t, r.plan(t))) {
		t.Fatalf("the plan recorded by path is not the file's: ok=%v digest %q holes %d", ok, rec.FormDigest, len(rec.Holes))
	}
}

// Only a file under .aiarch/fill/ of the checkout is read: a path that climbs out, an absolute path
// elsewhere, another file of the checkout and a link out of the directory are refused by both verbs,
// as are a fill given both inline and by path, or neither.
func TestFillPath_RefusesAPathOutsideTheFillDirectory(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	b := mustMarshal(t, r.plan(t))
	r.writeFill(t, ".aiarch/fill/"+planKey+".json", b)
	outside := filepath.Join(t.TempDir(), "fill.json")
	if err := os.WriteFile(outside, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(r.s.StateRoot, ".aiarch/fill/link.json")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"../fill.json",
		".aiarch/fill/../state/project.json",
		".aiarch/state/project.json",
		outside,
		".aiarch/fill/link.json",
		".aiarch/fill",
		".aiarch/fill/missing.json",
	} {
		if _, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, FillPath: p}); err == nil || !strings.Contains(err.Error(), ".aiarch/fill/") {
			t.Errorf("checkTestPlan read fillPath %q: %v", p, err)
		}
		if err := r.s.recordPhaseArtifactJSON(planKey, nil, p); err == nil || !strings.Contains(err.Error(), ".aiarch/fill/") {
			t.Errorf("recordPhaseArtifact read fillPath %q: %v", p, err)
		}
	}
	rel := ".aiarch/fill/" + planKey + ".json"
	if _, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey, Fill: b, FillPath: rel}); err == nil {
		t.Error("checkTestPlan took a fill both inline and by path")
	}
	if _, err := r.s.checkTestPlan(checkTestPlanInput{Contract: planKey}); err == nil {
		t.Error("checkTestPlan took no fill at all")
	}
	if err := r.s.recordPhaseArtifactJSON(planKey, mustMarshal(t, map[string]any{"testPlan": r.plan(t)}), rel); err == nil {
		t.Error("recordPhaseArtifact took a payload and a fillPath")
	}
	if err := r.s.recordPhaseArtifactJSON(planKey, nil, ""); err == nil {
		t.Error("recordPhaseArtifact took neither a payload nor a fillPath")
	}
	if err := r.s.recordPhaseArtifactJSON("list-ruling-engine", nil, rel); err == nil {
		t.Error("recordPhaseArtifact filed a plan by path under a key that is no contract key")
	}
}

// A checkout reached through a link (macOS: /var is /private/var) reads a fill named by either
// spelling of its absolute path, and still refuses one outside .aiarch/fill/.
func TestFillPath_ReadsThroughASymlinkedCheckout(t *testing.T) {
	target := t.TempDir()
	if err := os.MkdirAll(filepath.Join(target, fillDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, fillDir, "c.json"), []byte(`{"holes":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "outside.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{link, target} {
		s := &Session{StateRoot: root}
		for _, p := range []string{fillDir + "/c.json", filepath.Join(link, fillDir, "c.json"), filepath.Join(target, fillDir, "c.json"), filepath.Join(resolved, fillDir, "c.json")} {
			if _, err := s.readFillPath(p); err != nil {
				t.Errorf("root %s: fillPath %s refused: %v", root, p, err)
			}
		}
		for _, p := range []string{filepath.Join(link, "outside.json"), filepath.Join(resolved, "outside.json")} {
			if _, err := s.readFillPath(p); err == nil {
				t.Errorf("root %s: fillPath %s outside %s/ was read", root, p, fillDir)
			}
		}
	}
}

// The record gates the caller's bytes, not a re-encoding of them: a fill with a top-level key written
// twice, which the check refuses, is refused by the record too, through the MCP server as the agent
// calls both (reviewer C M-2).
func TestRecordPhaseArtifact_GatesTheRawFill(t *testing.T) {
	r := newPlanRig(t)
	r.as(t)
	clean := string(mustMarshal(t, r.plan(t)))
	digest, _ := r.plan(t)["formDigest"].(string)
	dup := strings.Replace(clean, `"formDigest":`, `"formDigest":"`+digest+`","formDigest":`, 1)
	if dup == clean {
		t.Fatal("the fill has no formDigest to duplicate")
	}
	cs := connectInMemory(t, r.s)
	check, _ := callRaw(t, cs, checkTestPlanTool, `{"contract":"`+planKey+`","fill":`+dup+`}`)
	if strings.HasPrefix(check, "No findings") {
		t.Fatalf("the check admits a fill with a key written twice; the case proves nothing: %s", check)
	}
	rec, isErr := callRaw(t, cs, "recordPhaseArtifact", `{"mapKey":"`+planKey+`","payload":{"testPlan":`+dup+`}}`)
	if !isErr {
		t.Fatalf("the check refuses the fill but the record wrote it:\ncheck: %s\nrecord: %s", check, rec)
	}
	if findingsBlock(t, check) != findingsBlock(t, rec) {
		t.Errorf("the record refuses with other findings than the check:\ncheck:\n%s\nrecord:\n%s", check, rec)
	}
	path := r.writeFill(t, ".aiarch/fill/"+planKey+".json", []byte(dup))
	viaPath, isErr := callRaw(t, cs, "recordPhaseArtifact", `{"mapKey":"`+planKey+`","fillPath":"`+path+`"}`)
	if !isErr || findingsBlock(t, check) != findingsBlock(t, viaPath) {
		t.Errorf("by path the record must refuse as the check does: %s", viaPath)
	}
}
