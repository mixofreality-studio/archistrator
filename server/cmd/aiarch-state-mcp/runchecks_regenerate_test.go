package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// regenSession is a session over an empty checkout, running real commands.
func regenSession(t *testing.T) (*Session, string) {
	t.Helper()
	root := t.TempDir()
	return &Session{Mode: jobModeConstruct, StateRoot: root, ActivityID: "C-x", TaskID: "construction"}, root
}

func regenSpec(regen []review.SpecRegeneration, checks ...review.SpecCheck) review.TaskSpec {
	return review.TaskSpec{Activity: "C-x", Task: "construction", Checks: checks, Regenerate: regen}
}

// TestRunChecksRegenerate_RunsInItsDirBeforeTheChecks: a declared regeneration runs in its
// repo-relative dir, before the checks (the check reads what it wrote), and the note says so.
func TestRunChecksRegenerate_RunsInItsDirBeforeTheChecks(t *testing.T) {
	s, root := regenSession(t)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := regenSpec(
		[]review.SpecRegeneration{{Title: "gen-sub", Dir: "sub", Argv: []string{"sh", "-c", "echo x > regen.out"}}},
		shCheck("command:sees-regen", "Sees regen", "test -f sub/regen.out"),
	)
	out, err := s.runChecksOnSpec(context.Background(), spec, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "sub", "regen.out")); err != nil || string(b) != "x\n" {
		t.Fatalf("the regeneration must run in its dir: %q %v", b, err)
	}
	if out.Failed != 0 || out.Passed != 1 {
		t.Fatalf("the check must see the regeneration's output: %+v", out)
	}
	if !strings.Contains(out.Note, "The module regeneration gen-sub ran; commit what it changed with your code") {
		t.Fatalf("note %q", out.Note)
	}
}

// TestRunChecksRegenerate_AFailureIsNotedAndTheChecksStillRun: the failure reaches the note,
// stops the later regenerations, and the verb still runs the checks.
func TestRunChecksRegenerate_AFailureIsNotedAndTheChecksStillRun(t *testing.T) {
	s, root := regenSession(t)
	spec := regenSpec(
		[]review.SpecRegeneration{
			{Title: "bad", Dir: ".", Argv: []string{"sh", "-c", "echo boom-output; exit 3"}},
			{Title: "later", Dir: ".", Argv: []string{"sh", "-c", "echo x > later.out"}},
		},
		shCheck("command:a", "A", "echo a"),
	)
	out, err := s.runChecksOnSpec(context.Background(), spec, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Note, "the module regeneration bad failed: ") || !strings.Contains(out.Note, "boom-output") {
		t.Fatalf("the note must carry the failure and its tail: %q", out.Note)
	}
	if _, err := os.Stat(filepath.Join(root, "later.out")); err == nil || strings.Contains(out.Note, "later ran") {
		t.Fatalf("a failure must stop the later regenerations: %q", out.Note)
	}
	if out.Passed != 1 || out.Failed != 0 {
		t.Fatalf("the checks must still run: %+v", out)
	}
}

// TestRunChecksRegenerate_ResolvesAWorkspaceRepoDir: "@<repo>/<d>" runs in that repo's checkout.
func TestRunChecksRegenerate_ResolvesAWorkspaceRepoDir(t *testing.T) {
	s, _ := regenSession(t)
	plat := t.TempDir()
	if err := os.MkdirAll(filepath.Join(plat, "mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"plat": plat})
	t.Setenv(workspaceRootsEnv, string(b))
	spec := regenSpec(
		[]review.SpecRegeneration{
			{Title: "in-plat", Dir: "@plat/mod", Argv: []string{"sh", "-c", "echo x > regen.out"}},
			{Title: "unknown", Dir: "@nope/mod", Argv: []string{"true"}},
		},
		shCheck("command:a", "A", "echo a"),
	)
	out, err := s.runChecksOnSpec(context.Background(), spec, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(plat, "mod", "regen.out")); err != nil {
		t.Fatalf("the regeneration must run in the workspace repo: %v", err)
	}
	if !strings.Contains(out.Note, "regeneration in-plat ran") || !strings.Contains(out.Note, "regeneration unknown failed") {
		t.Fatalf("note %q", out.Note)
	}
}

// TestRunChecksRegenerate_TheProjectRefusesAMalformedDeclaration: the stored document is refused
// on an empty argv, an empty word, or a dir that is not clean and local, in the project's own list
// and in a workspace repo's; a well-formed one round-trips.
func TestRunChecksRegenerate_TheProjectRefusesAMalformedDeclaration(t *testing.T) {
	for name, c := range map[string]struct{ doc, want string }{
		"empty argv":    {`"regenerate":[{"dir":"server","argv":[]}]`, "argv must not be empty"},
		"empty word":    {`"regenerate":[{"dir":"server","argv":["go",""]}]`, "empty word"},
		"escaping dir":  {`"regenerate":[{"dir":"../x","argv":["go"]}]`, "local"},
		"absolute dir":  {`"regenerate":[{"dir":"/x","argv":["go"]}]`, "local"},
		"unclean dir":   {`"regenerate":[{"dir":"a//b","argv":["go"]}]`, "clean"},
		"empty dir":     {`"regenerate":[{"dir":"","argv":["go"]}]`, "dir must not be empty"},
		"workspace dir": {`"workspaceRepos":[{"id":"p","relPath":"../p","regenerate":[{"dir":"../x","argv":["go"]}]}]`, "workspaceRepos"},
	} {
		_, _, err := projectstate.DecodeProjectJSON([]byte(`{"id":"p",`+c.doc+`}`), "")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a refusal naming %q, got %v", name, c.want, err)
		}
	}
	good := `{"id":"p","regenerate":[{"dir":"server","argv":["go","mod","tidy"]}],"workspaceRepos":[{"id":"p","relPath":"../p","regenerate":[{"dir":"a/b","argv":["go","run","./cmd/gen-scaffold-mod"]}]}]}`
	p, _, err := projectstate.DecodeProjectJSON([]byte(good), "")
	if err != nil || len(p.Regenerate) != 1 || len(p.WorkspaceRepos[0].Regenerate) != 1 {
		t.Fatalf("a well-formed declaration must decode: %+v %v", p, err)
	}
	env, err := projectstate.EncodeProject(p)
	if err != nil {
		t.Fatal(err)
	}
	back, err := env.Decode()
	if err != nil || len(back.Regenerate) != 1 || len(back.WorkspaceRepos[0].Regenerate) != 1 {
		t.Fatalf("the envelope must carry both: %+v %v", back, err)
	}
}
