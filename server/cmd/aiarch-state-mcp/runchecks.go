package main

// runchecks.go — the two entries to the check runner (checks.go), which both use it
// unchanged (R8):
//
//   - the `run-checks` ONE-SHOT subcommand, the venue's check gate:
//
//     aiarch-state-mcp run-checks [--gate] --spec FILE --out DIR [--failed-only]
//
//     It runs the spec's checks in the checkout (cwd) and writes DIR/results.json (one
//     CheckResult per spec check, in spec order) beside the per-check logs under
//     DIR/checks/. --gate deletes DIR first and runs every check, so nothing an earlier
//     run left can count. --failed-only re-runs only the checks DIR/results.json did not
//     pass and keeps the others' verdicts (everything runs when there is none). Exit 0
//     when every check passed, 1 when one did not, 2 when the runner itself failed.
//
//   - the `run_checks` MCP verb, the agent's own pre-flight of that gate. It takes no
//     ids: the session's activity and task (AIARCH_ACTIVITY_ID / AIARCH_TASK_ID) resolve
//     the spec from the checkout's project.json, exactly as task-spec does. It keeps the
//     previous call's results in memory for {failedOnly: true}, returns the failures
//     only (each with its log's tail), and RECORDS NOTHING: a CheckRun is the venue's.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

const (
	runChecksTool = "run_checks"
	// resultsFile is the run's index of verdicts under the results dir.
	resultsFile = "results.json"
	// tailLines / tailBytes cap the log tail the verb returns per failure.
	tailLines = 40
	tailBytes = 4 << 10
	// tidyCheckID is the check that holds a task to a tidy module.
	tidyCheckID = projectstate.CheckKindCommand + ":tidy"
)

// checkExecFunc runs one check process (checkRunner.exec's shape).
type checkExecFunc = func(ctx context.Context, dir string, env []string, argv ...string) ([]byte, error)

// runSpecChecks runs checks — only those prev did not pass when onlyFailed and prev is
// non-nil — and returns one result per check in checks' order: a check that did not
// re-run keeps its previous verdict.
func runSpecChecks(ctx context.Context, r checkRunner, checks []review.SpecCheck, prev []CheckResult, onlyFailed bool) []CheckResult {
	run := checks
	if onlyFailed && prev != nil {
		run = failedOnly(prev, checks)
	}
	fresh := map[string]CheckResult{}
	for _, res := range r.Run(ctx, run) {
		fresh[res.CheckId] = res
	}
	old := make(map[string]CheckResult, len(prev))
	for _, res := range prev {
		old[res.CheckId] = res
	}
	out := make([]CheckResult, 0, len(checks))
	for _, c := range checks {
		if res, ok := fresh[c.ID]; ok {
			out = append(out, res)
		} else if res, ok := old[c.ID]; ok {
			out = append(out, res)
		}
	}
	return out
}

// writeCheckResults writes dir/results.json.
func writeCheckResults(dir string, results []CheckResult) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, resultsFile), append(b, '\n'), 0o600)
}

// failureDigestFile holds the digest of a red run's failures, beside results.json. The venue
// folds it with the tree and spec hashes into the run's progress fingerprint.
const failureDigestFile = "failure-digest"

// Volatile parts of a check log. Two runs failing the same way differ in all of these: the
// job's temp worktree, how long the check took, when it ran, and pointers and ports.
var (
	logPathRe = regexp.MustCompile(`(?:/[\w.@+\-]+){2,}`)
	// Bounded at the zone: \S* would swallow the rest of a go test -json line, and the test
	// and package it names with it, so two different failures could read the same.
	logTimestampRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})?`)
	logClockRe     = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}\b`)
	logPortFlagRe  = regexp.MustCompile(`--port[ =]\d+`)
	// A substrate's own log lines come and go between identical runs, and carry the process's
	// identity: the scenario host's Temporal dev server, and the in-process Temporal SDK worker's
	// default-logger lines ("2026/12/02 01:40:07 INFO  Started Worker ... WorkerID <pid>@<host>@").
	// Dropped outright: a line that sometimes exists changes the tail. A stdlib-format line with no
	// level token is not dropped: an app's own log.Printf output can be the failure.
	logInfraLineRe = regexp.MustCompile(`(?m)^.*(?:\blevel=(?:DEBUG|INFO|WARN|ERROR)\b|\bDevServer\b).*\n?|^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} (?:DEBUG|INFO|WARN|ERROR)\s.*\n?`)
	// The SDK's default worker identity, pid@host@, quoted inside a line that is kept.
	logWorkerIDRe = regexp.MustCompile(`\b\d+@[\w.-]+@`)
	// No leading \b: in a go test -json stream a tab is the two characters \t, right before the number.
	logDurationRe = regexp.MustCompile(`\d+(?:\.\d+)?(?:ns|µs|us|ms|s|m|h)\b`)
	logAddressRe  = regexp.MustCompile(`0x[0-9a-fA-F]+|\b\d{1,3}(?:\.\d{1,3}){3}:\d+|\[::1?\]:\d+|\blocalhost:\d+`)
	// A scenario log is a go test -json stream: its elapsed times carry no unit.
	logElapsedRe = regexp.MustCompile(`"Elapsed":[0-9.]+`)
	// Run and workflow ids minted afresh by each run.
	logUUIDRe = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
)

// scrubLog removes what differs between two runs that failed identically.
func scrubLog(log string) string {
	log = logInfraLineRe.ReplaceAllString(log, "")
	for _, re := range []*regexp.Regexp{logTimestampRe, logClockRe, logWorkerIDRe, logPathRe, logAddressRe, logPortFlagRe, logUUIDRe, logElapsedRe, logDurationRe} {
		log = re.ReplaceAllString(log, "_")
	}
	return log
}

// failureDigest hashes the failing check ids and their scrubbed log tails, sorted, so a
// reordered run reads the same. "" when every check passed.
func failureDigest(results []CheckResult, logOf func(CheckResult) string) string {
	var lines []string
	for _, r := range results {
		if r.Status != checkPass && r.Status != checkSkip {
			lines = append(lines, r.CheckId+"\x00"+r.Status+"\x00"+checkLogTail(scrubLog(logOf(r))))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\x01")))
	return hex.EncodeToString(sum[:])
}

// writeFailureDigest writes the digest of a red run, and nothing for a green one.
func writeFailureDigest(dir string, results []CheckResult) error {
	digest := failureDigest(results, func(r CheckResult) string {
		if r.OutputRef == nil {
			return ""
		}
		b, err := os.ReadFile(filepath.Join(dir, checksLogDir, sanitizeCheckID(r.CheckId)+".log")) // #nosec G304 -- our own results dir
		if err != nil {
			return ""
		}
		return string(b)
	})
	if digest == "" {
		return nil
	}
	return os.WriteFile(filepath.Join(dir, failureDigestFile), []byte(digest+"\n"), 0o600)
}

// checksLogDir is where a run's per-check logs sit under the results dir.
const checksLogDir = "checks"

// readPrevResults reads dir/results.json; no file is nil.
func readPrevResults(dir string) ([]CheckResult, error) {
	raw, err := os.ReadFile(filepath.Join(dir, resultsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []CheckResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode %s: %w", filepath.Join(dir, resultsFile), err)
	}
	return out, nil
}

// ---- run-checks (the venue's gate) ----

// runChecksArgs are run-checks' flags, checked, with --out made absolute.
type runChecksArgs struct {
	gate, onlyFailed bool
	spec             review.TaskSpec
	out              string
}

func parseRunChecksArgs(args []string) (runChecksArgs, error) {
	flags := flag.NewFlagSet("run-checks", flag.ContinueOnError)
	gate := flags.Bool("gate", false, "the venue's gate: start from an empty --out and run every check")
	specPath := flags.String("spec", "", "the task spec file task-spec wrote")
	outDir := flags.String("out", "", "the results dir (results.json + checks/<id>.log)")
	onlyFailed := flags.Bool("failed-only", false, "re-run only the checks --out's results.json did not pass")
	if err := flags.Parse(args); err != nil {
		return runChecksArgs{}, err
	}
	if strings.TrimSpace(*specPath) == "" || strings.TrimSpace(*outDir) == "" {
		return runChecksArgs{}, errors.New("--spec and --out are required")
	}
	spec, err := readSpecFile(*specPath)
	if err != nil {
		return runChecksArgs{}, err
	}
	out, err := filepath.Abs(*outDir)
	if err != nil {
		return runChecksArgs{}, err
	}
	return runChecksArgs{gate: *gate, onlyFailed: *onlyFailed && !*gate, spec: spec, out: out}, nil
}

// runRunChecks is the run-checks subcommand; see the file comment.
func runRunChecks(args []string, stdout io.Writer) error {
	a, err := parseRunChecksArgs(args)
	if err != nil {
		return exitError{2, err}
	}
	root, err := os.Getwd()
	if err != nil {
		return exitError{2, err}
	}
	var prev []CheckResult
	switch {
	case a.gate:
		if err := os.RemoveAll(a.out); err != nil {
			return exitError{2, fmt.Errorf("clear %s: %w", a.out, err)}
		}
	case a.onlyFailed:
		if prev, err = readPrevResults(a.out); err != nil {
			return exitError{2, err}
		}
	}
	// A termination signal or the death of the parent cancels the run: execCommand then kills
	// each check's process group and the results are still written. A check cut short is
	// recorded as timeout (never fail), the checks not yet started are not started and are
	// recorded as timeout too, and nothing cancelled passes.
	ctx, stop := lifelineContext(context.Background())
	defer stop()
	results := runSpecChecks(ctx, checkRunner{root: root, outDir: a.out, workspaces: workspaceRootsFromEnv()}, a.spec.Checks, prev, a.onlyFailed)
	if err := writeCheckResults(a.out, results); err != nil {
		return exitError{2, fmt.Errorf("write the results: %w", err)}
	}
	if err := writeFailureDigest(a.out, results); err != nil {
		return exitError{2, fmt.Errorf("write the failure digest: %w", err)}
	}
	return reportCheckResults(stdout, results, a.out)
}

// reportCheckResults prints one status line per check and fails with exit 1 when any
// check did not pass.
func reportCheckResults(stdout io.Writer, results []CheckResult, out string) error {
	red := 0
	for _, r := range results {
		if _, err := fmt.Fprintf(stdout, "%-7s %s\n", r.Status, r.CheckId); err != nil {
			return exitError{2, err}
		}
		if r.Status != checkPass {
			red++
		}
	}
	if red > 0 {
		return exitError{1, fmt.Errorf("%d of %d checks did not pass (logs under %s)", red, len(results), filepath.Join(out, "checks"))}
	}
	return nil
}

// ---- run_checks (the agent's verb) ----

// checkSessionState is run_checks' memory across calls in one session.
type checkSessionState struct {
	mu   sync.Mutex
	last []CheckResult
}

type runChecksInput struct {
	FailedOnly bool `json:"failedOnly,omitempty" jsonschema:"re-run only the checks that did not pass on this session's previous run_checks call (every check when there was none)"`
}

// runChecksFailure is one check that did not pass, with the tail of its log.
type runChecksFailure struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Tail   string `json:"tail"`
}

// runChecksOutput is the verb's structured result: the counts over the whole spec and
// the failures alone.
type runChecksOutput struct {
	Passed  int                `json:"passed"`
	Failed  int                `json:"failed"`
	Results []runChecksFailure `json:"results"`
	LogRef  string             `json:"logRef"`
	// Note leads a result when the spec this checkout resolves is not the one dispatched
	// (R63): the checks still ran, against the current spec. It also names the paths not yet
	// committed, which the venue's gate on the committed head will not see.
	Note string `json:"note,omitempty"`
}

// checksOutDir is where the verb's runs write, repo-relative: self-ignoring scratch
// (ignoreScratchDir) the state tools never stage.
var checksOutDir = filepath.Join(".aiarch", "tmp", "checks")

// runChecks resolves this session's task spec and runs its checks.
func (s *Session) runChecks(ctx context.Context, onlyFailed bool) (runChecksOutput, error) {
	switch {
	case s.ActivityID == "":
		return runChecksOutput{}, fmt.Errorf("run_checks needs the ambient activity (%s); this session has none, so it has no task spec", envActivityID)
	case s.TaskID == "":
		return runChecksOutput{}, fmt.Errorf("run_checks needs the ambient task (%s); this session has none, so it has no task spec", envTaskID)
	}
	proj, _, err := s.readProject()
	if err != nil {
		return runChecksOutput{}, err
	}
	spec, err := deriveTaskSpec(&proj, s.ActivityID, s.TaskID)
	if err != nil {
		return runChecksOutput{}, err
	}
	// The venue's gates hold the job to the dispatched spec; this verb never refuses on
	// drift (a legitimate design refresh merge or a contract amendment can move the
	// resolved spec mid-session), it runs and says so (R63).
	var note string
	if s.SpecHash != "" && spec.Hash != s.SpecHash {
		note = fmt.Sprintf("spec changed since dispatch (%s→%s): the checks ran against the current spec; the job's gate still applies the dispatched one", shortHash(s.SpecHash), shortHash(spec.Hash))
	}
	return s.runChecksOnSpec(ctx, spec, note, onlyFailed)
}

// runChecksOnSpec runs the module graph steps (tidy, the project's declared regenerations, web
// installs) and then spec's checks; note leads the result's note.
func (s *Session) runChecksOnSpec(ctx context.Context, spec review.TaskSpec, note string, onlyFailed bool) (runChecksOutput, error) {
	s.checks.mu.Lock()
	defer s.checks.mu.Unlock()
	if err := ignoreScratchDir(filepath.Join(s.StateRoot, filepath.Dir(checksOutDir))); err != nil {
		return runChecksOutput{}, err
	}
	note = joinNotes(note, s.tidyModuleGraph(ctx, spec), s.regenerateModules(ctx, spec), s.installWebProjects(ctx, spec))
	out := filepath.Join(s.StateRoot, checksOutDir)
	r := checkRunner{root: s.StateRoot, outDir: out, exec: s.checkExec, workspaces: workspaceRootsFromEnv()}
	results := runSpecChecks(ctx, r, spec.Checks, s.checks.last, onlyFailed)
	s.checks.last = results
	if err := writeCheckResults(out, results); err != nil {
		return runChecksOutput{}, fmt.Errorf("write the results: %w", err)
	}
	note = joinNotes(note, uncommittedNote(s.StateRoot))
	titles := make(map[string]string, len(spec.Checks))
	for _, c := range spec.Checks {
		titles[c.ID] = c.Title
	}
	res := runChecksOutput{Results: []runChecksFailure{}, LogRef: filepath.Join(checksOutDir, "checks"), Note: note}
	for _, c := range results {
		if c.Status == checkPass {
			res.Passed++
			continue
		}
		res.Failed++
		res.Results = append(res.Results, runChecksFailure{ID: c.CheckId, Title: titles[c.CheckId], Status: c.Status, Tail: s.checkLog(c)})
	}
	// The edit-scope pseudo-check is recomputed on every call, failedOnly included, and is
	// never part of s.checks.last or the results file.
	if gate := s.editScopeCheck(spec); gate != nil {
		if gate.Status == checkPass {
			res.Passed++
		} else {
			res.Failed++
			res.Results = append(res.Results, *gate)
		}
	}
	return res, nil
}

// editScopeCheckID / editScopeCheckTitle name the in-session edit-scope pseudo-check.
const (
	editScopeCheckID    = "edit-scope"
	editScopeCheckTitle = "edit scope gate (the job's gate, run in session)"
)

// editScopeSessionRange is envEditScopeRange's value: the gate's --base/--main/--workspace
// captured before the agent ran. An empty main is no-main.
type editScopeSessionRange struct {
	Base       string `json:"base"`
	Main       string `json:"main"`
	Workspaces []struct {
		ID   string `json:"id"`
		Dir  string `json:"dir"`
		Base string `json:"base"`
		Main string `json:"main"`
	} `json:"workspaces"`
}

// editScopeCheck runs the job's edit-scope judgment (editScopeVerdict, the one function the
// edit-scope subcommand calls) over the committed work: head is the state root's HEAD, each
// workspace's its dir's HEAD. nil when the session is ungated (envEditScopeRange unset); a
// malformed range or a git failure is an "error" result, never a pass.
func (s *Session) editScopeCheck(spec review.TaskSpec) *runChecksFailure {
	if s.EditScopeRange == "" {
		return nil
	}
	result := func(status, tail string) *runChecksFailure {
		return &runChecksFailure{ID: editScopeCheckID, Title: editScopeCheckTitle, Status: status, Tail: tail}
	}
	fail := func(err error) *runChecksFailure {
		return result(checkError, fmt.Sprintf("the in-session edit-scope gate could not judge: %v", err))
	}
	var in editScopeSessionRange
	dec := json.NewDecoder(strings.NewReader(s.EditScopeRange))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return fail(fmt.Errorf("%s is malformed: %w", envEditScopeRange, err))
	}
	head, err := commitSHA(s.StateRoot, "HEAD")
	if err != nil {
		return fail(err)
	}
	rng, err := resolveEditScopeRange(s.StateRoot, in.Base, head, in.Main, in.Main == "")
	if err != nil {
		return fail(err)
	}
	var workspaces []workspaceRange
	for _, w := range in.Workspaces {
		wh, err := commitSHA(w.Dir, "HEAD")
		if err != nil {
			return fail(fmt.Errorf("workspace %q: %w", w.ID, err))
		}
		workspaces = append(workspaces, workspaceRange{ID: w.ID, Dir: w.Dir, Base: w.Base, Head: wh, Main: w.Main})
	}
	scratch := filepath.Join(s.StateRoot, checksOutDir)
	if err := ignoreScratchDir(filepath.Dir(scratch)); err != nil {
		return fail(err)
	}
	if err := os.MkdirAll(scratch, 0o750); err != nil {
		return fail(err)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return fail(err)
	}
	specPath := filepath.Join(scratch, "edit-scope-spec.json")
	if err := os.WriteFile(specPath, raw, 0o600); err != nil {
		return fail(err)
	}
	msg, err := editScopeVerdict(s.StateRoot, specPath, rng, workspaces...)
	if err != nil {
		return fail(err)
	}
	if msg != "" {
		return result(checkFail, msg)
	}
	return result(checkPass, "")
}

// tidyModuleGraph runs `go mod tidy` for a task the spec holds to a tidy module, and says
// what the agent must do about the result. The job owns the module graph: the agent's sandbox
// cannot reach a module proxy or write the module cache, while this process runs outside
// it. Only the verb tidies. The venue's gate never does: it checks `go mod tidy -diff` on the
// committed tree, which would prove nothing if the gate could repair it first. A tidy failure
// is reported rather than fatal: the checks still run, and the tidy check goes red with it.
func (s *Session) tidyModuleGraph(ctx context.Context, spec review.TaskSpec) string {
	for _, c := range spec.Checks {
		if c.ID != tidyCheckID {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, timeoutOf(c, defaultCheckTimeoutSec))
		defer cancel()
		exec := s.checkExec
		if exec == nil {
			exec = execCommand
		}
		dir := filepath.Join(s.StateRoot, strVal(c.Source.Dir))
		argv := []string{"go", "mod", "tidy"}
		out, err := exec(ctx, dir, commandEnv(moduleGraphEnv(argv)...), argv...)
		if err != nil {
			return "go mod tidy failed; fix the import it names and call run_checks again: " + err.Error() + "\n" + checkLogTail(string(out))
		}
		return "The module graph was tidied. If go.mod or go.sum changed, commit them with your code."
	}
	return ""
}

// regenerateModules runs the spec's module regenerations (ruling C) in order and says what the
// agent must do about each. The project declares them per repo/module; the agent is offline, while
// this process runs outside its sandbox, and the job's gate runs them again outside the sandbox
// and commits their output. Like tidyModuleGraph it never aborts the verb: a failure is reported,
// stops the later regenerations, and the checks still run.
func (s *Session) regenerateModules(ctx context.Context, spec review.TaskSpec) string {
	exec := s.checkExec
	if exec == nil {
		exec = execCommand
	}
	r := checkRunner{root: s.StateRoot, workspaces: workspaceRootsFromEnv()}
	var notes []string
	for _, g := range spec.Regenerate {
		dir, err := r.dirOf(g.Dir)
		var out []byte
		if err == nil {
			err = func() error {
				ctx, cancel := context.WithTimeout(ctx, defaultCheckTimeoutSec*time.Second)
				defer cancel()
				var execErr error
				out, execErr = exec(ctx, dir, commandEnv(moduleGraphEnv(g.Argv)...), g.Argv...)
				return execErr
			}()
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("the module regeneration %s failed: %v\n%s", g.Title, err, checkLogTail(string(out))))
			break
		}
		notes = append(notes, fmt.Sprintf("The module regeneration %s ran; commit what it changed with your code (the job's gate runs it again outside the sandbox and commits its output).", g.Title))
	}
	return joinNotes(notes...)
}

// Web install checks: the verb installs what the gate's checks hold to a lockfile.
const (
	webInstallCheckID     = projectstate.CheckKindCommand + ":install"
	uitestsInstallCheckID = projectstate.CheckKindCommand + ":install-uitests"
)

// installWebProjects is the web counterpart of tidyModuleGraph. The agent's sandbox cannot reach
// the npm registry, so this process installs and regenerates the OpenAPI types, and the agent
// commits the lockfile and the types. Only the verb installs: the gate runs `npm ci` on the
// committed lockfile, which would prove nothing if the gate could rewrite it. A failure is
// reported rather than fatal, and the install check then goes red with it.
func (s *Session) installWebProjects(ctx context.Context, spec review.TaskSpec) string {
	exec := s.checkExec
	if exec == nil {
		exec = execCommand
	}
	var note string
	for _, c := range spec.Checks {
		if c.ID != webInstallCheckID && c.ID != uitestsInstallCheckID {
			continue
		}
		steps := [][]string{{"npm", "install", "--ignore-scripts"}}
		if c.ID == webInstallCheckID {
			steps = append(steps, []string{"npm", "run", "gen:api"})
		}
		dir := filepath.Join(s.StateRoot, strVal(c.Source.Dir))
		for _, argv := range steps {
			stepCtx, cancel := context.WithTimeout(ctx, timeoutOf(c, defaultCheckTimeoutSec))
			out, err := exec(stepCtx, dir, commandEnv(), argv...)
			cancel()
			if err != nil {
				return joinNotes(note, strings.Join(argv, " ")+" failed in "+strVal(c.Source.Dir)+": "+err.Error()+"\n"+checkLogTail(string(out)))
			}
		}
		note = "The web project was installed. Commit its package.json, package-lock.json and src/contracts/schema.ts with your code."
	}
	return note
}

// uncommittedNoteMax caps how many uncommitted paths the note names.
const uncommittedNoteMax = 20

// uncommittedNote names the paths that differ from HEAD, untracked included, outside the job's
// own machinery (jobMachineryPath).
// The verb runs the checks on the working tree, but the venue's gate judges the committed
// head, so a generator output left uncommitted makes a check green here and red there (RUN-018:
// cmd/devstack/main.gen.go regenerated untracked, "all 40 checks pass", the gate failed on
// drift). It only reports: "" when the tree is clean or git cannot say.
func uncommittedNote(root string) string {
	out, err := isolatedGit(root, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=none")
	if err != nil {
		return ""
	}
	var paths []string
	for entry := range strings.SplitSeq(out, "\x00") {
		if len(entry) < 4 {
			continue
		}
		path := entry[3:]
		if jobMachineryPath(path) {
			continue
		}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return ""
	}
	sort.Strings(paths)
	named := paths
	more := ""
	if len(named) > uncommittedNoteMax {
		named = named[:uncommittedNoteMax]
		more = fmt.Sprintf(" (and %d more)", len(paths)-uncommittedNoteMax)
	}
	return fmt.Sprintf("%d path(s) are not committed; the gate judges the committed tree, so these checks may pass here and fail there: %s%s. Commit them (generated files are in your scope) or remove them.",
		len(paths), strings.Join(named, ", "), more)
}

// jobMachineryPath is a path the job itself puts in the checkout and no task commits: the
// state tree, and the .claude prompt surface the job seats before the agent starts (seat-assets,
// never repo-committed in an operated repo and admitted by no edit scope). Naming them would tell
// the agent to commit what its edit scope refuses, on every call.
func jobMachineryPath(path string) bool {
	for _, dir := range []string{".aiarch", ".claude"} {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

// joinNotes joins the non-empty notes into one paragraph-separated note.
func joinNotes(notes ...string) string {
	kept := make([]string, 0, len(notes))
	for _, n := range notes {
		if n != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, "\n\n")
}

// ignoreScratchDir creates dir with a self-ignoring .gitignore ("*"), the way the
// episode store keeps .aiarch/traces out of git: an operated repo's own .gitignore need
// not know the dir, so an agent's `git add -A` can never commit the verb's scratch.
func ignoreScratchDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	path := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	return os.WriteFile(path, []byte("*\n"), 0o600)
}

// checkLog is the tail of c's log, or a note when it has none.
func (s *Session) checkLog(c CheckResult) string {
	if c.OutputRef == nil {
		return "(no log was written)"
	}
	p := *c.OutputRef
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.StateRoot, p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "(log unreadable: " + err.Error() + ")"
	}
	return checkLogTail(string(b))
}

// checkLogTail is at most the last tailLines lines and tailBytes bytes of log.
func checkLogTail(log string) string {
	if len(log) > tailBytes {
		log = log[len(log)-tailBytes:]
		if i := strings.IndexByte(log, '\n'); i >= 0 {
			log = log[i+1:]
		}
	}
	lines := strings.SplitAfter(log, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	return strings.Join(lines, "")
}

// runChecksText is the verb's text: the counts, each failure with its tail, and where
// the full logs are. Passing checks are never listed.
func runChecksText(o runChecksOutput) string {
	var b strings.Builder
	if o.Note != "" {
		b.WriteString(o.Note + "\n\n")
	}
	fmt.Fprintf(&b, "%d passed, %d failed.\n", o.Passed, o.Failed)
	for _, f := range o.Results {
		fmt.Fprintf(&b, "\n✗ %s [%s]\n%s", f.Title, f.Status, f.Tail)
		if !strings.HasSuffix(f.Tail, "\n") {
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, "\nFull logs: %s\n", o.LogRef)
	return b.String()
}

// registerRunChecks adds the run_checks verb to srv.
func registerRunChecks(srv *mcp.Server, s *Session) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: runChecksTool,
		Description: "Run THIS task's checks — the same checks, by the same runner, that the job's gate runs after you finish — and report the ones that do not pass, each with the tail of its log. " +
			"You pass no ids: the task is fixed by the job. Run it before you publish, fix what fails, then call it again with failedOnly: true to re-run only what failed. " +
			"It records nothing; the gate's run is what counts.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in runChecksInput) (*mcp.CallToolResult, runChecksOutput, error) {
		out, err := s.runChecks(ctx, in.FailedOnly)
		if err != nil {
			return nil, runChecksOutput{}, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: runChecksText(out)}}}, out, nil
	})
}

// shortHash is the first 12 characters of a spec hash, enough to tell two apart.
func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}
