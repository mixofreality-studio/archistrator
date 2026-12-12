package main

// guardedit.go — the `guard-edit` ONE-SHOT subcommand a PreToolUse hook runs before every
// Edit, Write, MultiEdit and NotebookEdit the construction agent attempts:
//
//	aiarch-state-mcp guard-edit        (the hook JSON on stdin, the spec at $AIARCH_SPEC_PATH)
//
// It is IN-LOOP FEEDBACK, not the boundary: an edit outside the task's edit scope is refused at
// the tool call (exit 2, the reason on stderr, which Claude Code shows the agent) so the agent
// learns it at once instead of at the gate. The gate (edit-scope over the committed diff, judged
// from a spec the job re-resolved) stays the boundary, so every uncertainty here FAILS OPEN: no
// spec, an unreadable spec, malformed hook JSON and a tool this guard does not judge all allow.
// Bash is not judged either; only the gate sees what a command wrote.
//
// It judges by the same code the gate does (outsideScope), so a path the guard allows is one the
// gate's scope admits and the reverse, including the built-in exclusion of test code.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
)

// guardedTools are the hook tools whose target path is judged.
var guardedTools = []string{"Edit", "Write", "MultiEdit", "NotebookEdit"}

// guardEditInput is the slice of the PreToolUse hook payload the guard reads.
type guardEditInput struct {
	ToolName  string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	} `json:"tool_input"`
}

// runGuardEdit is the verb: it reports blocked=true (the caller exits 2, the code Claude Code
// treats as a block) after writing the reason to stderr, and otherwise allows (exit 0), a
// warning when there is one on stderr.
func runGuardEdit(args []string, stdin io.Reader, stderr io.Writer) (blocked bool) {
	if len(args) != 0 {
		_, _ = fmt.Fprintf(stderr, "aiarch-state-mcp guard-edit: warning: takes no arguments, got %q; allowing the edit\n", args)
		return false
	}
	root, err := os.Getwd()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "aiarch-state-mcp guard-edit: warning: the working directory is unknown (%v); allowing the edit\n", err)
		return false
	}
	allow, reason, err := guardEdit(stdin, os.Getenv("AIARCH_SPEC_PATH"), root)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "aiarch-state-mcp guard-edit: warning: %v; allowing the edit\n", err)
	case !allow:
		_, _ = fmt.Fprintln(stderr, reason)
		return true
	case reason != "":
		_, _ = fmt.Fprintln(stderr, "aiarch-state-mcp guard-edit: warning: "+reason)
	}
	return false
}

// guardEdit judges one hook payload read from stdin against the spec at specPath, for a
// checkout at root. allow is true unless the payload names an edit tool and a path the spec's
// edit scope does not admit; then reason is the refusal the agent is shown. On an allow, a
// non-empty reason is a warning (the guard could not judge and failed open).
func guardEdit(stdin io.Reader, specPath, root string) (allow bool, reason string, err error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, 8<<20))
	if err != nil {
		return true, "", fmt.Errorf("the hook payload could not be read: %w", err)
	}
	var in guardEditInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return true, "the hook payload is not JSON (" + err.Error() + "); the edit was not judged", nil
	}
	if !slices.Contains(guardedTools, in.ToolName) {
		return true, "", nil
	}
	target := in.ToolInput.FilePath
	if target == "" {
		target = in.ToolInput.NotebookPath
	}
	if target == "" {
		return true, "", nil
	}
	if strings.TrimSpace(specPath) == "" {
		return true, "AIARCH_SPEC_PATH is not set; the edit was not judged", nil
	}
	spec, err := readSpecFile(specPath)
	if err != nil {
		return true, "the task spec could not be read (" + err.Error() + "); the edit was not judged", nil
	}
	sp := guardScopedPath(root, in.Cwd, target)
	if sp == nil {
		return false, guardRefusal(target, spec.EditScope), nil
	}
	bad, err := outsideScope(spec.EditScope, []scopedPath{*sp})
	if err != nil {
		return true, "the task spec's edit scope could not be applied (" + err.Error() + "); the edit was not judged", nil
	}
	if len(bad) > 0 {
		return false, guardRefusal(target, spec.EditScope), nil
	}
	return true, "", nil
}

// guardRefusal is the message the agent reads on a blocked edit.
func guardRefusal(target string, scope review.SpecEditScope) string {
	var globs []string
	if !scope.StateOnly {
		for _, c := range scope.Components {
			globs = append(globs, c.Paths...)
		}
		globs = append(globs, scope.Extra...)
	}
	list := "none"
	if len(globs) > 0 {
		list = strings.Join(globs, ", ")
	}
	return "edit refused: " + target + " is outside this task's edit scope (" + list + "). Edit only paths inside the scope; if the task truly needs this path, stop and report it — the scope comes from the design, not from you."
}

// guardScopedPath resolves target (absolute, or relative to cwd, or to root when cwd is empty)
// to the repo-relative, slash-separated path the scope judges. A path inside a workspace repo
// (AIARCH_WORKSPACE_ROOTS, id to dir) is that repo's. nil means the path lies outside the
// checkout and every workspace repo.
func guardScopedPath(root, cwd, target string) *scopedPath {
	abs := target
	if !filepath.IsAbs(abs) {
		base := cwd
		if base == "" {
			base = root
		}
		abs = filepath.Join(base, abs)
	}
	abs = filepath.Clean(abs)
	candidates := []string{abs}
	if r := evalExistingPrefix(abs); r != abs {
		candidates = append(candidates, r)
	}
	for _, c := range candidates {
		if rel, ok := relWithin(root, c); ok {
			return &scopedPath{path: rel}
		}
	}
	var roots map[string]string
	if enc := os.Getenv(workspaceRootsEnv); enc != "" && json.Unmarshal([]byte(enc), &roots) == nil {
		for id, dir := range roots {
			for _, c := range candidates {
				if rel, ok := relWithin(dir, c); ok {
					return &scopedPath{repo: id, path: rel}
				}
			}
		}
	}
	return nil
}

// relWithin is p relative to dir (also under dir's symlink-resolved name), slash-separated, and
// whether p lies at or under it. dir itself is "." and is not a file path an edit can name.
func relWithin(dir, p string) (string, bool) {
	for _, d := range []string{dir, evalExistingPrefix(dir)} {
		rel, err := filepath.Rel(d, p)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return filepath.ToSlash(rel), true
	}
	return "", false
}

// evalExistingPrefix resolves symlinks in the deepest existing ancestor of p and re-appends the
// rest, so a path that does not exist yet (a Write's target) compares in the same spelling as
// the checkout's root.
func evalExistingPrefix(p string) string {
	rest := ""
	for cur := p; ; cur = filepath.Dir(cur) {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}
