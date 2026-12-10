package main

// fillpath.go — a plan's fill by path (final-review A2). A plan form runs to hundreds of holes, and an
// stp agent re-sending its whole fill inline on every checkTestPlan pays for it in output tokens each
// time. So the agent writes the fill once to .aiarch/fill/<planKey>.json in its checkout (untracked),
// edits it there, and names it by fillPath; checkTestPlan and recordPhaseArtifact read the file's bytes
// and gate them exactly as an inline fill's. Only a file under .aiarch/fill/ of the checkout is read.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fillDir is the checkout directory a fill by path lives in.
const fillDir = ".aiarch/fill"

// fillPathDoc is fillPath's argument description.
const fillPathDoc = "the path, relative to your checkout, of a file under " + fillDir + "/ holding the fill (write it once to " +
	fillDir + "/<contract key>.json, then Edit it); exclusive with an inline fill"

// readFillPath is the bytes of the fill file at p, which must name a file under fillDir of the
// session's checkout: relative to the checkout, or absolute inside it, with no ".." element, and not a
// link out of the directory.
func (s *Session) readFillPath(p string) (json.RawMessage, error) {
	refuse := func(why string) (json.RawMessage, error) {
		return nil, fmt.Errorf("fillPath %q %s: a fill by path is a file under %s/ of your checkout (e.g. %s/<contract key>.json)", p, why, fillDir, fillDir)
	}
	p = strings.TrimSpace(p)
	if p == "" {
		return refuse("is empty")
	}
	if slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..") {
		return refuse("climbs out with ..")
	}
	full := p
	if !filepath.IsAbs(full) {
		full = filepath.Join(s.StateRoot, full)
	}
	// Both sides are compared resolved: the checkout itself may be reached through a link (macOS's
	// /var is /private/var), so a lexical check would refuse the checkout's own absolute path, and a
	// link inside it would escape one.
	realDir, err := filepath.EvalSymlinks(filepath.Join(s.StateRoot, fillDir))
	if err != nil {
		return refuse("cannot be read: " + err.Error())
	}
	realFull, err := filepath.EvalSymlinks(full)
	if err != nil {
		return refuse("cannot be read: " + err.Error())
	}
	if !under(realDir, realFull) {
		return refuse("is not under " + fillDir + "/ (resolved: " + realFull + ")")
	}
	if info, err := os.Stat(realFull); err != nil || !info.Mode().IsRegular() {
		return refuse("is not a file")
	}
	b, err := os.ReadFile(realFull)
	if err != nil {
		return refuse("cannot be read: " + err.Error())
	}
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' {
		return refuse("does not hold a JSON object")
	}
	return b, nil
}

// under reports whether path is strictly inside dir.
func under(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// fillArg is the fill a plan verb gates: the inline fill or the file at fillPath, exactly one.
func (s *Session) fillArg(verb string, fill json.RawMessage, fillPath string) (json.RawMessage, error) {
	inline := len(bytes.TrimSpace(fill)) > 0 && !bytes.Equal(bytes.TrimSpace(fill), []byte("null"))
	switch {
	case inline && strings.TrimSpace(fillPath) != "":
		return nil, fmt.Errorf("%s takes the fill inline or by fillPath, not both", verb)
	case inline:
		return fill, nil
	case strings.TrimSpace(fillPath) != "":
		return s.readFillPath(fillPath)
	}
	return nil, fmt.Errorf("%s needs the fill: by fillPath (a file under %s/) or inline", verb, fillDir)
}

// recordPhaseArtifactDescription is recordPhaseArtifact's description.
const recordPhaseArtifactDescription = "Record a non-contract phase artifact (SRS, UI design, integration note, provisioning spec, deploy note, doc outline/note, test plan) into the project state under the given mapKey (the component/surface/resource/doc name). " +
	"A test plan (testPlan) is the complete fill of the contract's plan form (getTestPlanForm), recorded under the contract key exactly (the acceptance plan under acceptance); it is held to the gate checkTestPlan runs, so check it first. " +
	"Record a test plan by fillPath: mapKey the contract key (or acceptance) and fillPath the file under " + fillDir + "/ you checked, with no payload. " +
	"Otherwise set EXACTLY ONE field of the payload. Validated through the server codec + the Method CI rules before it is accepted; on failure it writes nothing and returns the errors. Finish with publishDraft."

// registerRecordPhaseArtifact registers recordPhaseArtifact. The payload reaches the verb as the exact
// bytes the caller sent (the low-level AddTool leaves the arguments alone), so a test plan in it is
// gated as checkTestPlan gates it.
func registerRecordPhaseArtifact(srv *mcp.Server, s *Session) {
	tool := &mcp.Tool{
		Name:        "recordPhaseArtifact",
		Description: recordPhaseArtifactDescription,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"mapKey":   map[string]any{"type": "string", "description": recordPhaseArtifactMapKeyDoc},
				"payload":  map[string]any{"type": "object", "description": recordPhaseArtifactPayloadDoc},
				"fillPath": map[string]any{"type": "string", "description": "a test plan only, in place of the payload: " + fillPathDoc},
			},
			"required":             []string{"mapKey"},
			"additionalProperties": false,
		},
	}
	srv.AddTool(tool, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fail := func(err error) (*mcp.CallToolResult, error) {
			var res mcp.CallToolResult
			res.SetError(err)
			return &res, nil
		}
		var in recordPhaseArtifactInput
		dec := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return fail(fmt.Errorf("validating \"arguments\": %w", err))
		}
		if err := s.recordPhaseArtifactJSON(in.MapKey, in.Payload, in.FillPath); err != nil {
			return fail(err)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s.withAdmissionNotes("The phase artifact passed validation and was written. Call publishDraft to commit it.")}}}, nil
	})
}
