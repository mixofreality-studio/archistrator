package main

// guardedit_test.go pins the guard-edit verb the seated PreToolUse hook runs: an edit outside
// the task's edit scope is refused at the tool call (exit 2, the reason on stderr), everything
// the guard cannot judge is allowed (the gate is the boundary), and the exact hook command the
// platform seats behaves so when run through sh against a real binary.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
)

// guardSpec writes a spec admitting internal/engine/foo/** and returns its path.
func guardSpec(t *testing.T) string {
	t.Helper()
	s := review.TaskSpec{EditScope: review.SpecEditScope{
		Components: []review.SpecScopeComponent{{ID: "foo", Paths: []string{"internal/engine/foo/**"}}},
		Extra:      []string{},
	}}
	s.Hash = specHashMust(s)
	return writeJSONFile(t, "spec.json", s)
}

func hookJSON(t *testing.T, tool, key, path, cwd string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"tool_name": tool, "cwd": cwd, "tool_input": map[string]any{key: path}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGuardEdit(t *testing.T) {
	root := t.TempDir()
	spec := guardSpec(t)
	cases := []struct {
		name, input, spec string
		allow             bool
		reasonHas         []string
	}{
		{"in scope", hookJSON(t, "Write", "file_path", "internal/engine/foo/foo.go", root), spec, true, nil},
		{"in scope, cwd empty resolves against root", hookJSON(t, "Write", "file_path", "internal/engine/foo/foo.go", ""), spec, true, nil},
		{"out of scope", hookJSON(t, "Edit", "file_path", "internal/manager/bar/bar.go", root), spec, false,
			[]string{"internal/manager/bar/bar.go", "outside this task's edit scope", "internal/engine/foo/**", "the scope comes from the design, not from you."}},
		{"generated test", hookJSON(t, "Edit", "file_path", "internal/engine/foo/foo_scenarios.gen_test.go", root), spec, false, []string{"outside this task's edit scope"}},
		{"traversal", hookJSON(t, "Write", "file_path", "../../outside.go", root), spec, false, []string{"outside this task's edit scope"}},
		{"traversal back inside is judged by the resolved path", hookJSON(t, "Write", "file_path", "internal/engine/foo/../bar/x.go", root), spec, false, nil},
		{"absolute inside root", hookJSON(t, "Write", "file_path", filepath.Join(root, "internal/engine/foo/x.go"), root), spec, true, nil},
		{"absolute outside root", hookJSON(t, "Write", "file_path", "/etc/passwd", root), spec, false, nil},
		{"dot-slash prefix", hookJSON(t, "Write", "file_path", "./internal/engine/foo/x.go", root), spec, true, nil},
		{"double slashes", hookJSON(t, "Write", "file_path", "internal//engine//foo/x.go", root), spec, true, nil},
		{"dot-slash out of scope", hookJSON(t, "Write", "file_path", "./cmd//x.go", root), spec, false, nil},
		{"state path", hookJSON(t, "Write", "file_path", ".aiarch/state/project.json", root), spec, true, nil},
		{"MultiEdit out of scope", hookJSON(t, "MultiEdit", "file_path", "cmd/x.go", root), spec, false, nil},
		{"NotebookEdit uses notebook_path", hookJSON(t, "NotebookEdit", "notebook_path", "docs/a.ipynb", root), spec, false, nil},
		{"NotebookEdit in scope", hookJSON(t, "NotebookEdit", "notebook_path", "internal/engine/foo/a.ipynb", root), spec, true, nil},
		{"no spec env", hookJSON(t, "Edit", "file_path", "cmd/x.go", root), "", true, []string{"AIARCH_SPEC_PATH"}},
		{"missing spec file", hookJSON(t, "Edit", "file_path", "cmd/x.go", root), filepath.Join(root, "nope.json"), true, []string{"could not be read"}},
		{"malformed stdin fails open", `{not json`, spec, true, []string{"not JSON"}},
		{"Bash not judged", hookJSON(t, "Bash", "command", "rm -rf /", root), spec, true, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			allow, reason, err := guardEdit(strings.NewReader(c.input), c.spec, root)
			if err != nil {
				t.Fatal(err)
			}
			if allow != c.allow {
				t.Fatalf("allow = %v (%q), want %v", allow, reason, c.allow)
			}
			for _, w := range c.reasonHas {
				if !strings.Contains(reason, w) {
					t.Errorf("reason %q lacks %q", reason, w)
				}
			}
		})
	}
}

// A symlink inside the checkout is judged by where it leads as well as where it is spelled: one
// into another in-checkout directory is judged there, one out of the checkout is refused.
func TestGuardEditSymlinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	spec := guardSpec(t)
	for _, d := range []string{"internal/engine/foo", "internal/manager/bar"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"internal/engine/foo/link": filepath.Join(root, "internal/manager/bar"),
		"internal/engine/foo/out":  outside,
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"internal/engine/foo/link/x.go", "internal/engine/foo/out/evil.sh"} {
		allow, reason, err := guardEdit(strings.NewReader(hookJSON(t, "Write", "file_path", path, root)), spec, root)
		if err != nil || allow {
			t.Errorf("%s: allow=%v reason=%q err=%v, want a block", path, allow, reason, err)
		}
	}
	allow, reason, _ := guardEdit(strings.NewReader(hookJSON(t, "Write", "file_path", "internal/engine/foo/real/x.go", root)), spec, root)
	if !allow {
		t.Errorf("a plain in-scope path was refused: %q", reason)
	}
}

// The root is the project dir the hook names ($CLAUDE_PROJECT_DIR), not the process cwd, which
// follows the agent's cd.
func TestRunGuardEditRootIsTheProjectDirNotTheProcessCwd(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "internal")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AIARCH_SPEC_PATH", guardSpec(t))
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	t.Chdir(sub)
	var stderr bytes.Buffer
	in := hookJSON(t, "Write", "file_path", filepath.Join(root, "internal/engine/foo/x.go"), sub)
	if runGuardEdit(nil, strings.NewReader(in), &stderr) {
		t.Errorf("an in-scope absolute edit was blocked from a subdirectory cwd: %q", stderr.String())
	}
	stderr.Reset()
	in = hookJSON(t, "Write", "file_path", filepath.Join(root, "internal/manager/bar/x.go"), sub)
	if !runGuardEdit(nil, strings.NewReader(in), &stderr) {
		t.Error("an out-of-scope edit was allowed from a subdirectory cwd")
	}
	// A project dir that does not exist is ignored with a warning, falling back to the cwd.
	t.Setenv("CLAUDE_PROJECT_DIR", filepath.Join(root, "nope"))
	stderr.Reset()
	runGuardEdit(nil, strings.NewReader(hookJSON(t, "Bash", "command", "true", sub)), &stderr)
	if !strings.Contains(stderr.String(), "CLAUDE_PROJECT_DIR") {
		t.Errorf("no warning for a missing CLAUDE_PROJECT_DIR: %q", stderr.String())
	}
}

func TestGuardEditBashNotJudged(t *testing.T) {
	root := t.TempDir()
	allow, reason, err := guardEdit(strings.NewReader(hookJSON(t, "Bash", "command", "echo hi > cmd/x.go", root)), guardSpec(t), root)
	if err != nil || !allow || reason != "" {
		t.Fatalf("Bash: allow=%v reason=%q err=%v, want a silent allow", allow, reason, err)
	}
}

// A path inside a workspace repo is that repo's, judged against the "@<id>/<glob>" globs, not
// refused as lying outside the checkout.
func TestGuardEditJudgesWorkspaceRepoPaths(t *testing.T) {
	root, plat := t.TempDir(), t.TempDir()
	enc, _ := json.Marshal(map[string]string{"plat": plat})
	t.Setenv(workspaceRootsEnv, string(enc))
	s := review.TaskSpec{EditScope: review.SpecEditScope{Extra: []string{"@plat/lib/**"}}}
	s.Hash = specHashMust(s)
	spec := writeJSONFile(t, "spec.json", s)
	for path, want := range map[string]bool{filepath.Join(plat, "lib/a.go"): true, filepath.Join(plat, "other/a.go"): false} {
		allow, reason, err := guardEdit(strings.NewReader(hookJSON(t, "Write", "file_path", path, root)), spec, root)
		if err != nil || allow != want {
			t.Errorf("%s: allow=%v reason=%q err=%v, want %v", path, allow, reason, err, want)
		}
	}
}

// runGuardEdit: exit semantics (blocked => the caller exits 2) and where the text goes.
func TestRunGuardEditReportsOnStderr(t *testing.T) {
	spec := guardSpec(t)
	t.Setenv("AIARCH_SPEC_PATH", spec)
	wd, _ := os.Getwd()
	t.Setenv("CLAUDE_PROJECT_DIR", wd)
	var stderr bytes.Buffer
	if !runGuardEdit(nil, strings.NewReader(hookJSON(t, "Edit", "file_path", "cmd/x.go", wd)), &stderr) {
		t.Fatal("an out-of-scope edit was not blocked")
	}
	if !strings.Contains(stderr.String(), "edit refused: cmd/x.go is outside this task's edit scope") {
		t.Errorf("stderr = %q", stderr.String())
	}
	stderr.Reset()
	if runGuardEdit(nil, strings.NewReader(`{bad`), &stderr) || !strings.Contains(stderr.String(), "warning") {
		t.Errorf("malformed stdin: stderr = %q, want a warning and an allow", stderr.String())
	}
}

// seatedHookCommand is the command the platform seats in .claude/settings.json (method-assets
// guardhook_test.go pins it there); the test runs it verbatim.
const seatedHookCommand = `command -v aiarch-state-mcp >/dev/null 2>&1 || exit 0; exec aiarch-state-mcp guard-edit`

// The seated hook command, run through sh with a freshly built aiarch-state-mcp on PATH and real
// hook JSON: exit 2 plus the reason for an out-of-scope path, exit 0 for an in-scope one.
func TestGuardHookCommandThroughShell(t *testing.T) {
	bin := stateBinary(t)
	work := t.TempDir()
	spec := guardSpec(t)
	run := func(path string) (int, string) {
		cmd := exec.Command("sh", "-c", seatedHookCommand)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"), "AIARCH_SPEC_PATH="+spec, "CLAUDE_PROJECT_DIR="+work)
		cmd.Stdin = strings.NewReader(hookJSON(t, "Edit", "file_path", path, work))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		var ee *exec.ExitError
		switch {
		case err == nil:
			return 0, stderr.String()
		case errors.As(err, &ee):
			return ee.ExitCode(), stderr.String()
		}
		t.Fatal(err)
		return -1, ""
	}
	code, msg := run("internal/manager/bar/bar.go")
	t.Logf("out of scope: exit %d, stderr %q", code, msg)
	if code != 2 || !strings.Contains(msg, "edit refused: internal/manager/bar/bar.go is outside this task's edit scope (internal/engine/foo/**)") {
		t.Errorf("out of scope: exit %d stderr %q, want exit 2 and the refusal", code, msg)
	}
	code, msg = run("internal/engine/foo/foo.go")
	t.Logf("in scope: exit %d, stderr %q", code, msg)
	if code != 0 || msg != "" {
		t.Errorf("in scope: exit %d stderr %q, want a silent exit 0", code, msg)
	}
}

// stateOnlySpec writes a spec shaped like the one the server dispatches for a test_plan or
// acceptance_plan task: reviewengine.go scopeAndChecksBase returns SpecEditScope{StateOnly: true}.
func stateOnlySpec(t *testing.T) string {
	t.Helper()
	s := review.TaskSpec{EditScope: review.SpecEditScope{StateOnly: true}}
	s.Hash = specHashMust(s)
	return writeJSONFile(t, "spec.json", s)
}

// The fill file a test-plan step writes is gitignored and untracked, so the gate never sees it and
// the guard must allow it under a StateOnly scope; source paths stay refused with an honest
// message. The paths are the ones the prompts name (service-test-plan.md, frontend-test-plan.md,
// acceptance-test-plan.md: ".aiarch/fill/<key>.json").
func TestGuardEditFillDirUnderStateOnly(t *testing.T) {
	root := t.TempDir()
	spec := stateOnlySpec(t)
	for _, p := range []string{
		fillDir + "/todo-api.json", fillDir + "/todo-web-app.json", fillDir + "/N-ATP.json",
		filepath.Join(root, fillDir, "todo-api.json"),
	} {
		for _, tool := range []string{"Write", "Edit"} {
			allow, reason, err := guardEdit(strings.NewReader(hookJSON(t, tool, "file_path", p, root)), spec, root)
			if err != nil || !allow || reason != "" {
				t.Errorf("%s %s: allow=%v reason=%q err=%v, want a silent allow", tool, p, allow, reason, err)
			}
		}
	}
	allow, reason, _ := guardEdit(strings.NewReader(hookJSON(t, "Write", "file_path", "internal/engine/foo/foo.go", root)), spec, root)
	if allow || !strings.Contains(reason, "this step edits no repo files") || strings.Contains(reason, "(none)") {
		t.Errorf("source path under StateOnly: allow=%v reason=%q, want a refusal saying the step edits no repo files", allow, reason)
	}
	// The exemption is the fill dir only: a sibling prefix is still refused, and so is a fill
	// symlink that leads into the source tree.
	for _, p := range []string{".aiarch/fillx/a.json", ".aiarch/other.json", ".aiarch/fill/../../cmd/x.go"} {
		if allow, reason, _ := guardEdit(strings.NewReader(hookJSON(t, "Write", "file_path", p, root)), spec, root); allow {
			t.Errorf("%s was allowed (%q)", p, reason)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, ".aiarch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "cmd"), filepath.Join(root, fillDir)); err != nil {
		t.Fatal(err)
	}
	if allow, reason, _ := guardEdit(strings.NewReader(hookJSON(t, "Write", "file_path", fillDir+"/x.go", root)), spec, root); allow {
		t.Errorf("a fill-dir symlink into the source tree was allowed (%q)", reason)
	}
}

// The dry run the platform never did: for each StateOnly step kind, the spec the server really
// dispatches (deriveTaskSpec over the fresh project), and a Write to that step's fill path piped
// through the exact seated hook command via sh against a freshly built binary exits 0.
func TestGuardHookCommandAllowsFillWriteForEveryStateOnlyStep(t *testing.T) {
	bin := stateBinary(t)
	repo := bornRepo(t, freshState(t))
	for _, c := range []struct{ activity, command string }{
		{freshMachineActivity, "service-test-plan"},
		{freshSurfaceActivity, "frontend-test-plan"},
		{freshAcceptanceActivity, "acceptance-test-plan"},
	} {
		t.Run(c.command, func(t *testing.T) {
			spec := activitySpec(t, repo, c.activity, "stp")
			if spec.Identity.Command != c.command || !spec.EditScope.StateOnly {
				t.Fatalf("spec command %q stateOnly=%v, want %s and a StateOnly scope", spec.Identity.Command, spec.EditScope.StateOnly, c.command)
			}
			specPath := writeJSONFile(t, "spec.json", spec)
			cmd := exec.Command("sh", "-c", seatedHookCommand)
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"), "AIARCH_SPEC_PATH="+specPath, "CLAUDE_PROJECT_DIR="+repo)
			cmd.Stdin = strings.NewReader(hookJSON(t, "Write", "file_path", filepath.Join(repo, fillDir, "some-key.json"), repo))
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil || stderr.Len() != 0 {
				t.Errorf("fill write through the seated hook: err=%v stderr=%q, want a silent exit 0", err, stderr.String())
			}
		})
	}
}
