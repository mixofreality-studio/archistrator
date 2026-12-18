package main

// editscope.go — the `edit-scope` ONE-SHOT subcommand, the gate on what a task's agent
// committed:
//
//	aiarch-state-mcp edit-scope --spec FILE --base SHA --head REV (--main SHA | --no-main)
//
// It judges TREE DIFFS, never a commit walk (R23): a walk that skips merge commits
// misses a file added inside a merge commit and one merged in from a side branch. The
// changed set is the paths that differ between base and head AND between
// merge-base(main, head) and head. The first diff is everything the branch tip holds
// that base did not; intersecting it with the second drops what head shares with main,
// i.e. content a merge from main brought in. A path added and then removed nets out of
// both diffs. With --no-main the changed set is the plain base..head diff (strict).
//
// THE BOUNDARY (E3, closing ruling R27's posture): the venue runs this gate where the agent
// never was. The seated construct workflow runs it in a separate gate job on a fresh runner
// that checks out the commit the agent published and re-resolves the spec there; the local
// executor runs it in a fresh worktree of that commit under a temp root of its own, by a spec
// re-resolved there (agenticjob runGates/freshGate). So a spec file, script or checkout the
// agent rewrote is not what this gate reads. On the local rail the agent still shares the
// machine and the shared git dir (its objects and config); the hardening below closes the
// cheap ways round that, and what remains is listed at agenticjob freshGate.
//
// THE AGENT OWNS THE CHECKOUT, so nothing the gate reads may come from it (R26):
//   - --base and --main are full 40-hex commit SHAs the venue captured BEFORE the agent
//     ran, never ref names an agent could move (`git branch -f main HEAD`). --head is
//     resolved once, to a SHA, and only the SHA is used after.
//   - every git call runs isolated (isolatedGit): no replace objects (`git replace`
//     would swap a dirty commit for a clean one), no grafts, no system or global
//     config, no inherited GIT_* environment, no external diff or textconv, every
//     submodule change shown, renames as a delete plus an add.
//   - -z output is parsed raw: a path is exactly its bytes, so " src/x", "go.mod " and
//     a name holding a newline are judged as the paths they are.
//
// A path is in scope when it lies under .aiarch/state/ (written through the state
// tools, always permitted) or, unless the spec is stateOnly, matches a component path
// glob or an extra glob in the edit-scope grammar (projectstate.ValidEditScopeGlob).
// Every path outside the scope is listed and the command exits 1; a bad flag, a git
// failure or a spec error exits 2.
//
// THE ACTIVITY-LEVEL CHECK (FIX-040) runs beside the per-attempt one whenever there is a
// main: the branch's NET diff, merge-base(main, head)..head, must lie inside the spec's
// activityEditScope — the union of every lifecycle task's scope. The per-attempt base is the
// tip before THIS attempt, so an out-of-scope commit a failed attempt left on the branch is
// already in the next attempt's base and rode through (U-SPA-todo-mcp-app's hooks.go edit
// failed integration:1, stayed, passed integration:2, and conflicted at the merge). The net
// diff sees it on every later attempt until it is reverted. Content merged in from main is
// not in it: after the walk's refresh (FIX-038) the merge-base is main's tip.
//
// The scenario tests an integration job generated and committed are in that net diff for the rest
// of the activity, and edit scope refuses all test code. Admission there is a property of the
// ACTIVITY (spec.ActivityRegeneratesTests): every task's gate drops the test-code paths testgen
// writes (admitActivityGeneratedTests), with no byte equality — an stp that amends the plan makes
// them stale until integration's job regenerates them, and holding them fresh is that task's own
// job. The per-attempt check stays strict: only an integration task's own diff is admitted, and
// only byte-equal to regeneration (admitRegeneratedTests).

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// fullSHA is a full commit id: the only form --base and --main accept.
var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// editScopeRange is what the gate diffs, every end a commit SHA. main "" is --no-main.
type editScopeRange struct {
	base, head, main string
}

// runEditScope gates the change from --base to --head; see the file comment.
func runEditScope(args []string) error {
	flags := flag.NewFlagSet("edit-scope", flag.ContinueOnError)
	spec := flags.String("spec", "", "the task spec file task-spec wrote")
	base := flags.String("base", "", "the full SHA of the branch tip before the agent ran")
	head := flags.String("head", "", "the branch tip the agent published (resolved once to a SHA)")
	mainSHA := flags.String("main", "", "the full SHA of main captured before the agent ran: content merged in from it is not the agent's")
	noMain := flags.Bool("no-main", false, "judge the plain base..head diff (no main to net merged-in content against)")
	var workspaces []workspaceRange
	flags.Func("workspace", "a workspace repo's range, as JSON {id,dir,base,head,main}: its changes are judged as @<id>/<path> (repeatable)", func(v string) error {
		var w workspaceRange
		if err := json.Unmarshal([]byte(v), &w); err != nil {
			return fmt.Errorf("--workspace: %w", err)
		}
		workspaces = append(workspaces, w)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return exitError{2, err}
	}
	if strings.TrimSpace(*spec) == "" {
		return exitError{2, errors.New("--spec is required")}
	}
	wd, err := os.Getwd()
	if err != nil {
		return exitError{2, err}
	}
	rng, err := resolveEditScopeRange(wd, *base, *head, *mainSHA, *noMain)
	if err != nil {
		return exitError{2, err}
	}
	msg, err := editScopeVerdict(wd, *spec, rng, workspaces...)
	if err != nil {
		return exitError{2, err}
	}
	if msg != "" {
		return exitError{1, errors.New(msg)}
	}
	return nil
}

// editScopeVerdict is the gate's whole judgment of rng in root against the spec at specPath:
// the generated-file drift, the per-attempt scope and the activity-level scope, with the
// admissions for regenerated tests. It returns the refusal message ("" when the change is
// in scope) and an error when the gate could not judge at all. The edit-scope subcommand
// and the run_checks verb both call it, so a green in session is the job's green.
func editScopeVerdict(root, specPath string, rng editScopeRange, workspaces ...workspaceRange) (string, error) {
	bad, err := editScopeViolations(root, specPath, rng, workspaces...)
	if err != nil {
		return "", err
	}
	stray, err := activityScopeViolations(root, specPath, rng, workspaces...)
	if err != nil {
		return "", err
	}
	if bad, err = admitRegeneratedTests(root, specPath, rng, bad); err != nil {
		return "", err
	}
	if stray, err = admitActivityGeneratedTests(root, specPath, rng, stray); err != nil {
		return "", err
	}
	drift, err := generatedDriftViolations(root, specPath, rng)
	if err != nil {
		return "", err
	}
	var msgs []string
	if len(drift) > 0 {
		msgs = append(msgs, fmt.Sprintf("%d generated file(s) differ from what their generator writes — regenerate them, never edit them by hand:\n  %s",
			len(drift), strings.Join(drift, "\n  ")))
	}
	if len(bad) > 0 {
		msgs = append(msgs, fmt.Sprintf("%d changed path(s) lie outside the task's edit scope:\n  %s", len(bad), shownPaths(bad)))
	}
	if len(stray) > 0 {
		msgs = append(msgs, fmt.Sprintf("%d path(s) the branch changes against main lie outside the edit scope of every task of this activity — revert each of them on the branch (an earlier attempt may have left it):\n  %s",
			len(stray), shownPaths(stray)))
	}
	return strings.Join(msgs, "\n"), nil
}

// shownPaths is the paths as the gate prints them, one per line.
func shownPaths(paths []string) string {
	shown := make([]string, len(paths))
	for i, p := range paths {
		shown[i] = displayPath(p)
	}
	return strings.Join(shown, "\n  ")
}

// resolveEditScopeRange holds the flags to the strict forms: base and main full SHAs
// naming commits, exactly one of --main and --no-main, and head resolved to its SHA.
func resolveEditScopeRange(root, base, head, mainSHA string, noMain bool) (editScopeRange, error) {
	switch {
	case !fullSHA.MatchString(base):
		return editScopeRange{}, fmt.Errorf("--base must be a full 40-hex commit SHA captured before the agent ran, got %q", base)
	case noMain && mainSHA != "":
		return editScopeRange{}, errors.New("--main and --no-main are mutually exclusive")
	case !noMain && !fullSHA.MatchString(mainSHA):
		return editScopeRange{}, fmt.Errorf("--main must be a full 40-hex commit SHA captured before the agent ran (or pass --no-main), got %q", mainSHA)
	case head == "" || strings.HasPrefix(head, "-"):
		return editScopeRange{}, fmt.Errorf("--head must name a commit, got %q", head)
	}
	rng := editScopeRange{base: base, main: mainSHA}
	for _, c := range []string{base, mainSHA} {
		if c == "" {
			continue
		}
		if _, err := commitSHA(root, c); err != nil {
			return editScopeRange{}, err
		}
	}
	h, err := commitSHA(root, head)
	if err != nil {
		return editScopeRange{}, err
	}
	rng.head = h
	return rng, nil
}

// commitSHA resolves rev to the full SHA of the commit it names, isolated.
func commitSHA(root, rev string) (string, error) {
	out, err := isolatedGit(root, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%q does not name a commit: %w", rev, err)
	}
	sha := strings.TrimSuffix(out, "\n")
	if !fullSHA.MatchString(sha) {
		return "", fmt.Errorf("%q resolved to %q, not a commit SHA", rev, sha)
	}
	return sha, nil
}

// editScopeViolations returns the sorted paths changed over rng (net of main's
// merged-in content, see the file comment) outside specPath's edit scope, in repo root.
func editScopeViolations(root, specPath string, rng editScopeRange, workspaces ...workspaceRange) ([]string, error) {
	spec, err := readSpecFile(specPath)
	if err != nil {
		return nil, err
	}
	own, err := branchChangedPaths(root, rng)
	if err != nil {
		return nil, err
	}
	changed := ownPaths(own)
	for _, w := range workspaces {
		wr, err := w.resolve()
		if err != nil {
			return nil, err
		}
		paths, err := branchChangedPaths(w.Dir, wr)
		if err != nil {
			return nil, err
		}
		changed = append(changed, w.qualify(paths)...)
	}
	bad, err := outsideScope(spec.EditScope, changed)
	if err != nil {
		return nil, err
	}
	bad = append(bad, handWrittenGenerated(spec, changed)...)
	slices.Sort(bad)
	return slices.Compact(bad), nil
}

// isGeneratedName is a file name the anti-gaming and file-layout gates exempt as generated.
func isGeneratedName(p string) bool {
	base := p[strings.LastIndex(p, "/")+1:]
	return strings.HasSuffix(base, ".gen.go") || strings.HasSuffix(base, ".gen_test.go")
}

// handWrittenGenerated is the changed paths of the project's own repo that wear a generated
// name (*.gen.go, *.gen_test.go) without being a path the job's generators write (spec.Generated,
// from their manifests, which the agent cannot write): the name exempts a file from the
// anti-gaming and layout gates, so a hand-written file wearing it would walk past both. A path
// the generators do write is not judged here; the drift check holds it byte-equal to
// regeneration. The generated tests an integration task writes are admitted (or not) by the
// regenerated-tests admission, which runs on what this reports.
func handWrittenGenerated(spec review.TaskSpec, changed []scopedPath) []string {
	var bad []string
	for _, p := range changed {
		if p.repo == "" && isGeneratedName(p.path) && !slices.Contains(spec.Generated, p.path) {
			bad = append(bad, p.String())
		}
	}
	return bad
}

// workspaceRange is one workspace repo's checkout and what the gate diffs in it: the same
// base, head and main the project's own range holds, captured by the venue before the agent
// ran, in the workspace repo's own history. Its paths are judged as "@<ID>/<path>".
type workspaceRange struct {
	ID   string `json:"id"`
	Dir  string `json:"dir"`
	Base string `json:"base"`
	Head string `json:"head"`
	Main string `json:"main"`
}

// resolve holds the range to the strict forms (full SHAs, one commit) in the workspace repo.
func (w workspaceRange) resolve() (editScopeRange, error) {
	if w.ID == "" || w.Dir == "" {
		return editScopeRange{}, errors.New("a --workspace range names a repo id and its checkout dir")
	}
	return resolveEditScopeRange(w.Dir, w.Base, w.Head, w.Main, w.Main == "")
}

// qualify types the workspace repo's changed paths as paths of that repo.
func (w workspaceRange) qualify(paths []string) []scopedPath {
	out := make([]scopedPath, len(paths))
	for i, p := range paths {
		out[i] = scopedPath{repo: w.ID, path: p}
	}
	return out
}

// scopedPath is one changed path and the repo it was changed in: repo "" is the project's own
// repo, otherwise the id of a workspace repo. The repo is a field and never a prefix of the
// path, so a project-repo file whose name happens to begin "@plat/..." is still a path of the
// project's own repo, and a workspace glob (which names its repo) cannot admit it.
type scopedPath struct{ repo, path string }

// String is the path as the gate reports it: "@<repo>/<path>" for a workspace repo's.
func (p scopedPath) String() string {
	if p.repo == "" {
		return p.path
	}
	return workspaceGlobPrefix + p.repo + "/" + p.path
}

func ownPaths(paths []string) []scopedPath {
	out := make([]scopedPath, len(paths))
	for i, p := range paths {
		out[i] = scopedPath{path: p}
	}
	return out
}

// workspaceGlobPrefix opens an edit-scope glob that names a workspace repo ("@<repo>/<glob>").
const workspaceGlobPrefix = "@"

// splitScopeGlob reads which repo a glob is of: "@<repo>/<glob>" is that workspace repo's,
// anything else the project's own.
func splitScopeGlob(g string) (repo, glob string) {
	rest, ok := strings.CutPrefix(g, workspaceGlobPrefix)
	if !ok {
		return "", g
	}
	repo, glob, _ = strings.Cut(rest, "/")
	return repo, glob
}

// activityScopeViolations returns the sorted paths of the branch's net diff against main,
// merge-base(main, head)..head, outside specPath's activityEditScope (FIX-040). With no
// main (--no-main) there is nothing to net against, and the per-attempt check is already
// the strict whole diff, so it reports nothing.
func activityScopeViolations(root, specPath string, rng editScopeRange, workspaces ...workspaceRange) ([]string, error) {
	if rng.main == "" {
		return nil, nil
	}
	spec, err := readSpecFile(specPath)
	if err != nil {
		return nil, err
	}
	mb, err := mergeBaseOf(root, rng.main, rng.head)
	if err != nil {
		return nil, err
	}
	net, err := treeDiffNames(root, mb, rng.head)
	if err != nil {
		return nil, err
	}
	changed := ownPaths(sortedKeys(net))
	for _, w := range workspaces {
		wr, err := w.resolve()
		if err != nil {
			return nil, err
		}
		if wr.main == "" {
			continue
		}
		wmb, err := mergeBaseOf(w.Dir, wr.main, wr.head)
		if err != nil {
			return nil, err
		}
		wnet, err := treeDiffNames(w.Dir, wmb, wr.head)
		if err != nil {
			return nil, err
		}
		changed = append(changed, w.qualify(sortedKeys(wnet))...)
	}
	return outsideScope(spec.ActivityEditScope, changed)
}

// outsideScope returns the paths of changed that scope does not admit, sorted as the gate
// reports them; the state directory of the project's own repo is always admitted. A glob
// admits a path only of its own repo: "@<repo>/<glob>" the workspace repo's, any other glob
// the project's.
func outsideScope(scope review.SpecEditScope, changed []scopedPath) ([]string, error) {
	var globs []string
	if !scope.StateOnly {
		for _, c := range scope.Components {
			globs = append(globs, c.Paths...)
		}
		globs = append(globs, scope.Extra...)
	}
	for _, g := range globs {
		repo, glob := splitScopeGlob(g)
		if strings.HasPrefix(g, workspaceGlobPrefix) && (repo == "" || glob == "") {
			return nil, fmt.Errorf("the spec's edit-scope glob %q names no workspace repo and glob (\"@<repo>/<glob>\")", g)
		}
		if !projectstate.ValidEditScopeGlob(glob) {
			return nil, fmt.Errorf("the spec's edit-scope glob %q is not \"**\", \"<dir>/**\" or a literal path", g)
		}
	}
	var bad []string
	for _, p := range changed {
		if p.repo == "" && strings.HasPrefix(p.path, statePathPrefix+"/") {
			continue
		}
		if !slices.ContainsFunc(globs, func(g string) bool {
			repo, glob := splitScopeGlob(g)
			return repo == p.repo && scopeGlobMatch(glob, p.path)
		}) {
			bad = append(bad, p.String())
		}
	}
	slices.Sort(bad)
	return bad, nil
}

// branchChangedPaths is the sorted set of paths that differ base..head and, unless
// main is "", also merge-base(main, head)..head.
func branchChangedPaths(root string, rng editScopeRange) ([]string, error) {
	changed, err := treeDiffNames(root, rng.base, rng.head)
	if err != nil {
		return nil, err
	}
	if rng.main == "" {
		return sortedKeys(changed), nil
	}
	mb, err := mergeBaseOf(root, rng.main, rng.head)
	if err != nil {
		return nil, err
	}
	ownOfMain, err := treeDiffNames(root, mb, rng.head)
	if err != nil {
		return nil, err
	}
	for p := range changed {
		if !ownOfMain[p] {
			delete(changed, p)
		}
	}
	return sortedKeys(changed), nil
}

// mergeBaseOf is merge-base(main, head) as one full commit SHA, isolated.
func mergeBaseOf(root, mainSHA, head string) (string, error) {
	mbOut, err := isolatedGit(root, "merge-base", "--end-of-options", mainSHA, head)
	if err != nil {
		return "", err
	}
	mb := strings.TrimSuffix(mbOut, "\n")
	if !fullSHA.MatchString(mb) {
		return "", fmt.Errorf("merge-base of main and head is %q, not one commit SHA", mb)
	}
	return mb, nil
}

// treeDiffNames is the set of paths whose entry differs between the trees of the
// commits from and to, parsed raw from -z output: each NUL-terminated field is a path,
// byte for byte, and only the trailing empty field is dropped.
func treeDiffNames(root, from, to string) (map[string]bool, error) {
	out, err := isolatedGit(root, "diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv",
		"--no-relative", "--ignore-submodules=none", "--end-of-options", from, to, "--")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(out, "\x00")
	if fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	names := make(map[string]bool, len(fields))
	for _, p := range fields {
		names[p] = true
	}
	return names, nil
}

// isolatedGit runs git in root with nothing the agent could have planted steering it:
// the environment is the process's minus every GIT_* variable, plus no replace
// objects, no grafts and no system/global config or attributes; the repo-local config
// that matters to a diff is overridden on the command line. It returns stdout RAW
// (never trimmed; stderr is kept apart so a warning cannot become a path).
func isolatedGit(root string, args ...string) (string, error) {
	full := append([]string{"-c", "core.quotepath=off", "-c", "diff.relative=false", "-c", "diff.ignoreSubmodules=none",
		"-c", "core.fsmonitor=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = root
	cmd.Env = isolatedGitEnv(os.Environ())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// isolatedGitEnv is environ without any GIT_* variable, plus the isolation switches.
func isolatedGitEnv(environ []string) []string {
	env := make([]string, 0, len(environ)+5)
	for _, kv := range environ {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env,
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_GRAFT_FILE=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
	)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// displayPath is p as the violation list shows it: quoted when it holds a space or a
// non-printing character, so " src/x" and "go.mod\n" are visible for what they are.
func displayPath(p string) string {
	if strings.IndexFunc(p, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) >= 0 {
		return strconv.Quote(p)
	}
	return p
}

// scopeGlobMatch reports whether the repo-relative path p matches an edit-scope glob in
// the grammar projectstate.ValidEditScopeGlob admits: "**" is every path, "<dir>/**"
// every path under dir, "<dir>/**/*.gen.*" every generated file under dir, and a literal path
// only itself. Any other glob matches nothing.
func scopeGlobMatch(glob, p string) bool {
	return projectstate.EditScopeGlobMatch(glob, p)
}

// runTaskScope judges a LIST of repo-relative paths against a task's edit scope, with the edit-scope
// gate's own matcher (outsideScope over spec.EditScope, plus a hand-written file wearing a generated
// name):
//
//	aiarch-state-mcp task-scope --spec FILE --paths FILE [--expect-hash HASH]
//
// --paths is a file of NUL-separated paths of the project's own repo. The venue runs it over a run's
// net work since the task base (agenticjob workFacts), which spans every attempt of the task, where
// the per-attempt gate judged only its own attempt's diff: the venue already holds the net-work paths
// (venue and main commits excluded), so this gate takes them as given rather than re-diffing a range
// whose job-generated commits are not the task's. --expect-hash, when given, refuses a spec that does
// not carry that hash (exit 2), as record-check-run's does.
//
// In scope, it prints exactly taskScopeAck and a newline on stdout and exits 0. The ack is the only
// in-scope answer the venue accepts: a binary that predates this subcommand does not fail on it, it
// falls through to the MCP server, which reads EOF on a nil stdin and exits 0 printing nothing. Every
// path outside the scope is listed and the command exits 1; a bad flag, a spec off the expected hash
// or an unreadable spec or path list exits 2. Neither prints the ack.
func runTaskScope(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("task-scope", flag.ContinueOnError)
	spec := flags.String("spec", "", "the task spec file task-spec wrote")
	list := flags.String("paths", "", "a file of NUL-separated repo-relative paths to judge")
	expect := flags.String("expect-hash", "", "the spec hash the caller holds: the spec read must carry it (exit 2 otherwise)")
	if err := flags.Parse(args); err != nil {
		return exitError{2, err}
	}
	if strings.TrimSpace(*spec) == "" || strings.TrimSpace(*list) == "" {
		return exitError{2, errors.New("--spec and --paths are required")}
	}
	ts, err := readSpecFile(*spec)
	if err != nil {
		return exitError{2, err}
	}
	if want := strings.TrimSpace(*expect); want != "" && ts.Hash != want {
		return exitError{2, fmt.Errorf("the spec read carries hash %q, not the expected %q (--expect-hash): refusing to judge under a spec the caller does not hold", ts.Hash, want)}
	}
	raw, err := os.ReadFile(*list)
	if err != nil {
		return exitError{2, fmt.Errorf("read the path list: %w", err)}
	}
	var paths []string
	for p := range strings.SplitSeq(string(raw), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	changed := ownPaths(paths)
	bad, err := outsideScope(ts.EditScope, changed)
	if err != nil {
		return exitError{2, err}
	}
	bad = append(bad, handWrittenGenerated(ts, changed)...)
	slices.Sort(bad)
	if bad = slices.Compact(bad); len(bad) > 0 {
		return exitError{1, fmt.Errorf("%d path(s) lie outside the task's edit scope:\n  %s", len(bad), shownPaths(bad))}
	}
	if _, err := fmt.Fprintln(stdout, taskScopeAck); err != nil {
		return exitError{2, fmt.Errorf("write the ack: %w", err)}
	}
	return nil
}

// taskScopeAck is the one line task-scope prints when every path is in the task's edit scope. The
// venue (agenticjob taskScopeOf) holds its own copy of the token and requires exactly this line with
// exit 0: anything else, a silent exit 0 included, is out of scope.
const taskScopeAck = "task-scope: in scope"
