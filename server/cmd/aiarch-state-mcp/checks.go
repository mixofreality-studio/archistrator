package main

// checks.go is the check runner behind `run-checks` and the `run_checks` verb: it runs a
// task spec's checks (projectstate.TaskSpec.Checks) against the checkout and returns one
// compact CheckResult per check, writing each check's full output to a log under the
// results directory. Four kinds:
//
//   - rule: the policy-aware Method gate (validateFindings, the same machinery as the
//     `validate` subcommand) filtered to the check's rule prefixes; it fails iff an Error
//     finding survives.
//   - command: one process in the checkout, capped at the check's TimeoutSec.
//   - smoke: the composed app boots through its run contract (devstack.Launch) and answers
//     /readyz, the SPA and the MCP tool table the model generates; its teardown must leave no
//     process, container or volume behind.
//   - scenario: the generated scenario tests of one contract, batched into one process
//     per contract (`go test` for a contract with a Go package, Playwright for a web
//     client), the verdicts read back from the scenario host's results.json index.
//
// Statuses are pass | fail | timeout (and skip, carried through from a scenario index).
// A check the runner cannot even start is a fail whose log says why: the runner always
// returns one result per check, so a red check can still be recorded.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/devstack"
	"github.com/mixofreality-studio/archistrator-platform/framework-go-projectmodel"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// CheckResult is one check's compact verdict.
type CheckResult = projectstate.CheckResult

// strVal is an optional string's value: "" when absent.
func strVal(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// boolVal is an optional bool's value: false when absent.
func boolVal(b *bool) bool { return b != nil && *b }

// Check statuses.
const (
	checkPass    = "pass"
	checkFail    = "fail"
	checkSkip    = "skip"
	checkTimeout = "timeout"
	// checkError is a verdict the runner could not reach (run_checks' in-session edit-scope
	// gate with a malformed range or a git failure): never a pass.
	checkError = "error"
)

const (
	// defaultScenarioTimeoutSec is a scenario's cap when its check names none (R8).
	defaultScenarioTimeoutSec = 900
	// defaultCheckTimeoutSec caps a rule or command check that names none.
	defaultCheckTimeoutSec = 600
	// goTestSlackSec is added to a Go batch's summed caps for go test's own -timeout,
	// which otherwise defaults to 10m and panics a long multi-scenario run.
	goTestSlackSec = 60
	// batchSlackSec is added to a batch's summed caps for the process context: build,
	// browser start and the index flush happen outside any one scenario.
	batchSlackSec = 120
	// maxFallbackLog caps how much of a batch's output a scenario log falls back to.
	maxFallbackLog = 64 << 10
	// waitDelay bounds how long a cancelled process may keep its output pipes open
	// (a straggler that left the killed process group).
	waitDelay = 10 * time.Second
	// noVerdict is the log of a selected scenario its run recorded nothing for.
	noVerdict = "no verdict recorded: the run left no results.json entry for this scenario"
)

// checkRunner runs checks against one checkout.
type checkRunner struct {
	root string // repo root (the checkout)
	// workspaces are the workspace repos' checkouts by id (workspaceRootsFromEnv): a check dir
	// "@<id>/<dir>" runs in <dir> of that checkout.
	workspaces map[string]string
	outDir     string // results dir; logs at outDir/checks/<sanitized id>.log
	exec       func(ctx context.Context, dir string, env []string, argv ...string) (out []byte, err error)
	now        func() time.Time
	// launch boots a composed app through its run contract and inventory lists the docker
	// objects now present; both default to devstack's, and a test substitutes them.
	launch    func(ctx context.Context, dir string, env []string, log io.Writer) (*devstack.App, error)
	inventory func(ctx context.Context) ([]string, error)
}

// Run runs the given checks; scenario checks are batched per contract into one process.
// Results are in check order.
func (r checkRunner) Run(ctx context.Context, checks []review.SpecCheck) []CheckResult {
	if r.exec == nil {
		r.exec = execCommand
	}
	if r.now == nil {
		r.now = time.Now
	}
	results := make([]CheckResult, len(checks))
	batched := map[string]bool{}
	for i, c := range checks {
		isScenario := c.Kind == projectstate.CheckKindScenario
		if isScenario && batched[strVal(c.Source.Contract)] {
			continue
		}
		idx := sameBatch(checks, i)
		if isScenario {
			batched[strVal(c.Source.Contract)] = true
		}
		var batch []CheckResult
		if ctx.Err() != nil {
			// The run was cancelled: start nothing more. A scenario check stands for its
			// whole contract batch, so every check of that batch is recorded not run.
			for _, j := range idx {
				batch = append(batch, r.notRun(ctx, checks[j]))
			}
		} else {
			batch = r.runOne(ctx, checks, idx)
		}
		for k, j := range idx {
			results[j] = batch[k]
		}
	}
	return results
}

// runOne runs checks[idx[0]] (with the rest of its scenario batch when it is a scenario
// check) and returns the results in idx order.
func (r checkRunner) runOne(ctx context.Context, checks []review.SpecCheck, idx []int) []CheckResult {
	c := checks[idx[0]]
	switch c.Kind {
	case projectstate.CheckKindRule:
		return []CheckResult{r.runRule(ctx, c)}
	case projectstate.CheckKindCommand:
		return []CheckResult{r.runCommand(ctx, c)}
	case projectstate.CheckKindSmoke:
		return []CheckResult{r.runSmoke(ctx, c)}
	case projectstate.CheckKindAdmission:
		return []CheckResult{r.runAdmission(ctx, c)}
	case projectstate.CheckKindScenario:
		batch := make([]review.SpecCheck, len(idx))
		for k, j := range idx {
			batch[k] = checks[j]
		}
		return r.runScenarios(ctx, strVal(c.Source.Contract), batch)
	}
	return []CheckResult{r.finish(c, checkFail, 0, fmt.Appendf(nil, "unknown check kind %q", c.Kind))}
}

// sameBatch is the indexes of the checks run together with checks[i]: every scenario check of
// its contract when it is a scenario check, else just i.
func sameBatch(checks []review.SpecCheck, i int) []int {
	c := checks[i]
	if c.Kind != projectstate.CheckKindScenario {
		return []int{i}
	}
	var idx []int
	for j, o := range checks {
		if o.Kind == projectstate.CheckKindScenario && strVal(o.Source.Contract) == strVal(c.Source.Contract) {
			idx = append(idx, j)
		}
	}
	return idx
}

// runCancelled reports whether the run itself (the context the runner was given, not a
// check's own time bound derived from it) is done. A check that ends this way was cut short,
// not failed.
func runCancelled(parent context.Context) bool { return parent.Err() != nil }

// stoppedLine is the log line of a check the run's cancellation cut short.
func stoppedLine(parent context.Context, elapsedSec int) string {
	return fmt.Sprintf("\n[stopped: the check run was cancelled after %ds (%v)]\n", elapsedSec, parent.Err())
}

// notRun records a check that was never started because the run was already stopped:
// timeout, with the reason in its log.
func (r checkRunner) notRun(parent context.Context, c review.SpecCheck) CheckResult {
	return r.finish(c, checkTimeout, 0, fmt.Appendf(nil, "[not run: the check run was stopped before this check started (%v)]\n", parent.Err()))
}

// failedOnly is the checks of all whose previous result was not a pass (fail, timeout,
// skip, or no result at all), in all's order. A skip is not a pass anywhere (R24), so it
// re-runs like any other red check.
func failedOnly(prev []CheckResult, all []review.SpecCheck) []review.SpecCheck {
	status := make(map[string]string, len(prev))
	for _, p := range prev {
		status[p.CheckId] = p.Status
	}
	var out []review.SpecCheck
	for _, c := range all {
		if status[c.ID] != checkPass {
			out = append(out, c)
		}
	}
	return out
}

// --- rule ---

func (r checkRunner) runRule(ctx context.Context, c review.SpecCheck) CheckResult {
	start := r.now()
	var ambient projectstate.ArtifactKind
	hasAmbient := false
	if s := strings.TrimSpace(strVal(c.Source.RuleSlot)); s != "" {
		k, err := parseArtifactKind(s)
		if err != nil {
			return r.finish(c, checkFail, r.since(start), []byte("rule check: "+err.Error()+"\n"))
		}
		ambient, hasAmbient = k, true
	}
	type outcome struct {
		findings []methodcheck.Finding
		err      error
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeoutOf(c, defaultCheckTimeoutSec))
	defer cancel()
	done := make(chan outcome, 1)
	scope := scopeOf(c)
	go func() {
		f, err := scopeFindings(r.root, scope, ambient, hasAmbient, stalePlanOwnOf(c))
		done <- outcome{f, err}
	}()
	var o outcome
	select {
	case o = <-done:
	case <-ctx.Done():
		log := []byte("rule check: " + ctx.Err().Error() + "\n")
		if runCancelled(parent) {
			log = append(log, stoppedLine(parent, r.since(start)/1000)...)
		}
		return r.finish(c, checkTimeout, r.since(start), log)
	}
	if o.err != nil {
		return r.finish(c, checkFail, r.since(start), []byte("rule check: "+o.err.Error()+"\n"))
	}
	var log bytes.Buffer
	status := checkPass
	if msg, merr := missingPlanLine(r.root, scope); merr != nil {
		return r.finish(c, checkFail, r.since(start), []byte("rule check: "+merr.Error()+"\n"))
	} else if msg != "" {
		status = checkFail
		log.WriteString(msg)
	}
	kept := 0
	for _, f := range o.findings {
		if !findingInScope(f, scope, ambient, hasAmbient, c.Source) {
			continue
		}
		kept++
		log.WriteString(formatGateFinding(f) + "\n")
		if f.Severity == methodcheck.SeverityError {
			status = checkFail
		}
	}
	if kept == 0 {
		log.WriteString("no findings in scope\n")
	}
	if _, whole := scope.(documentScope); whole {
		if gerr := appendWriteGateAgreement(r.root, c, hasAmbient, &log, &status); gerr != nil {
			return r.finish(c, checkFail, r.since(start), []byte("rule check: "+gerr.Error()+"\n"))
		}
	}
	return r.finish(c, status, r.since(start), log.Bytes())
}

// ruleScope is what a rule check judges. Every switch over it is exhaustive (gochecksumtype).
//
//sumtype:decl
type ruleScope interface{ ruleScope() }

// documentScope is the whole document under the policies (validateFindings), kept by the check's
// prefixes or its slot, and held to agree with the whole-document write gate.
type documentScope struct{}

// planScope is one contract's test plan (rule:tp:<contract>): the findings validate.PlanWriteGate
// locates in that plan, the very gate the plan's write is held to (planWriteErrors), so the check
// and the write agree by construction and a finding elsewhere (another contract's design, another
// plan) fails neither (SPEC §5.1, REVIEW §1).
type planScope struct{ contract string }

// contractScope is one contract's own rules (rule:contract:<contract>): the CONTRACT-* findings
// located at serviceContracts.<contract>.
type contractScope struct{ contract string }

func (documentScope) ruleScope() {}
func (planScope) ruleScope()     {}
func (contractScope) ruleScope() {}

// contractRulePrefix leads every contract rule (CONTRACT-*).
const contractRulePrefix = "CONTRACT-"

// scopeOf is the scope a check names: a check with no contract judges the document; a contract-scoped
// check of the contract rules judges that contract, any other contract-scoped check its test plan.
func scopeOf(c review.SpecCheck) ruleScope {
	contract := strings.TrimSpace(strVal(c.Source.Contract))
	switch {
	case contract == "":
		return documentScope{}
	case len(c.Source.RulePrefixes) == 1 && c.Source.RulePrefixes[0] == contractRulePrefix:
		return contractScope{contract: contract}
	default:
		return planScope{contract: contract}
	}
}

// stalePlanOwnOf is the plan a document-scoped check of c spares from the stale-plan policy: the
// acceptance plan for its own check (rule:atp), none for any other.
func stalePlanOwnOf(c review.SpecCheck) string {
	if c.ID == "rule:atp" {
		return testplan.AcceptanceKey
	}
	return ""
}

// scopeFindings is the findings a rule check of scope reads. A document-scoped check applies the
// write gate's stale-plan policy (sparing own), so it agrees with the write; a plan check (rule:tp:<c>)
// judges its plan at full severity.
func scopeFindings(root string, scope ruleScope, ambient projectstate.ArtifactKind, hasAmbient bool, own string) ([]methodcheck.Finding, error) {
	switch v := scope.(type) {
	case documentScope, contractScope:
		return validateFindings(root, ambient, hasAmbient, &own)
	case planScope:
		return planCheckFindings(root, v.contract)
	}
	return nil, fmt.Errorf("rule check: unknown scope %T", scope)
}

// findingInScope reports whether a rule check of scope, reading source's rule ids and prefixes, keeps
// f. A plan check keeps its plan's findings (located there by the plan's write gate, each at its hole)
// whose rule is one it names: the plan families by exact id, never a design twin.
func findingInScope(f methodcheck.Finding, scope ruleScope, ambient projectstate.ArtifactKind, hasAmbient bool, source review.SpecCheckSource) bool {
	switch v := scope.(type) {
	case documentScope:
		return ruleInScope(string(f.RuleID), ambient, hasAmbient, source.RuleIDs, source.RulePrefixes)
	case planScope:
		return ruleInScope(string(f.RuleID), 0, false, source.RuleIDs, source.RulePrefixes)
	case contractScope:
		return strings.HasPrefix(string(f.RuleID), contractRulePrefix) && sectionOf(f) == "serviceContracts."+v.contract
	}
	return false
}

// planCheckFindings is validate.PlanWriteGate's findings for contract's plan in the checkout's state
// document. A document or a plan that does not exist yields none: missingPlanLine fails the check.
func planCheckFindings(root, contract string) ([]methodcheck.Finding, error) {
	has, err := testPlanRecorded(root, contract)
	if err != nil || !has {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(root, statePathPrefix, projectFile)) //nolint:gosec // path is the caller's checkout root joined to a constant
	if err != nil {
		return nil, err
	}
	return planGateFindings(raw, contract)
}

// appendWriteGateAgreement makes a document-scoped prefix check (no RuleSlot, e.g. rule:atp or an
// unscoped rule:tp; a plan or contract check is scoped instead, see ruleScope)
// agree with the state write gate, which refuses on every Error in the whole document: an
// Error outside the prefixes is invisible to the scoped findings yet fatal to the write the
// task is about to make. It logs those Errors and sets status to checkFail when there are any.
func appendWriteGateAgreement(root string, c review.SpecCheck, hasAmbient bool, log *bytes.Buffer, status *string) error {
	if hasAmbient || (len(c.Source.RuleIDs) == 0 && len(c.Source.RulePrefixes) == 0) {
		return nil
	}
	outside, err := writeGateErrorsOutside(root, c.Source.RuleIDs, c.Source.RulePrefixes)
	if err != nil {
		return err
	}
	if len(outside) > 0 {
		*status = checkFail
		fmt.Fprintf(log, "the state write gate also refuses (%d Error(s) outside %s):\n",
			len(outside), strings.Join(append(slices.Clone(c.Source.RuleIDs), c.Source.RulePrefixes...), ", "))
		for _, f := range outside {
			log.WriteString(formatGateFinding(f) + "\n")
		}
	}
	return nil
}

// missingPlanLine is the log line a contract-scoped check (rule:tp:<contractKey>) fails with
// when its contract has no plan record: the plan gate judges only a recorded plan, so a contract
// with none yields no finding and its check would pass vacuously. Empty for an unscoped check or
// a recorded plan.
func missingPlanLine(root string, scope ruleScope) (string, error) {
	ps, ok := scope.(planScope)
	if !ok {
		return "", nil
	}
	contract := ps.contract
	has, err := testPlanRecorded(root, contract)
	if err != nil || has {
		return "", err
	}
	return fmt.Sprintf("no test plan recorded for %s: fill its plan form (getTestPlanForm) and record the fill (recordPhaseArtifact); a Defect in testingState is not a test plan\n", contract), nil
}

// testPlanRecorded reports whether the checkout's committed state document has contract as a
// serviceContracts key AND a phaseArtifacts.testPlan entry under exactly that key. A document
// that does not exist or is empty records none; one that does not decode is the same hard
// failure validateFindings reports.
func testPlanRecorded(root, contract string) (bool, error) {
	path := filepath.Join(root, statePathPrefix, projectFile)
	raw, err := os.ReadFile(path) //nolint:gosec // path is the caller's checkout root joined to a constant
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	proj, ok, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil {
		return false, fmt.Errorf("the committed project state does not decode (the server would reject it on read-back): %w", err)
	}
	if !ok {
		return false, nil
	}
	if _, isContract := proj.ServiceContracts[contract]; !isContract {
		return false, nil
	}
	if proj.PhaseArtifacts == nil {
		return false, nil
	}
	_, has := proj.PhaseArtifacts.TestPlan[contract]
	return has, nil
}

// writeGateErrorsOutside is the checkout's write-gate Errors (writeGateErrors over its
// committed state document) whose rule id is neither one of ids nor under one of prefixes. A
// document that does not exist or is empty has none; one that does not decode is the same hard
// failure validateFindings reports.
func writeGateErrorsOutside(root string, ids, prefixes []string) ([]methodcheck.Finding, error) {
	path := filepath.Join(root, statePathPrefix, projectFile)
	raw, err := os.ReadFile(path) //nolint:gosec // path is the caller's checkout root joined to a constant
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	proj, ok, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil {
		return nil, fmt.Errorf("the committed project state does not decode (the server would reject it on read-back): %w", err)
	}
	if !ok {
		return nil, nil
	}
	errs, err := writeGateErrors(raw, proj)
	if err != nil {
		return nil, err
	}
	var outside []methodcheck.Finding
	for _, f := range errs {
		if !ruleMatches(string(f.RuleID), ids, prefixes) {
			outside = append(outside, f)
		}
	}
	return outside, nil
}

// ruleInScope reports whether a finding's rule belongs to the check. A check with a RuleSlot
// keeps exactly the findings AttributeRule gives that slot, the same attribution the
// slot-scoped severity policy uses, so the draft check and the write agree on what the slot
// owns. A check with no RuleSlot (the plan checks, the contract check) is scoped by its exact rule
// ids and its prefixes (ruleMatches).
func ruleInScope(id string, ambient projectstate.ArtifactKind, hasAmbient bool, ids, prefixes []string) bool {
	if hasAmbient {
		kind, class := projectstate.AttributeRule(id)
		return class == projectstate.AttribSlot && kind == ambient
	}
	return ruleMatches(id, ids, prefixes)
}

// ruleMatches reports whether id is in scope: it equals one of ids or starts with one of prefixes. An id
// is matched exactly because a plan family is the prefix of its design twin ("OBS" of "OBS-E"). No ids
// and no prefixes means every rule.
func ruleMatches(id string, ids, prefixes []string) bool {
	if len(ids) == 0 && len(prefixes) == 0 {
		return true
	}
	if slices.Contains(ids, id) {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

// --- command ---

func (r checkRunner) runCommand(ctx context.Context, c review.SpecCheck) CheckResult {
	start := r.now()
	if len(c.Source.Argv) == 0 {
		return r.finish(c, checkFail, 0, []byte("command check has no argv\n"))
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeoutOf(c, defaultCheckTimeoutSec))
	defer cancel()
	dir, derr := r.dirOf(strVal(c.Source.Dir))
	if derr != nil {
		return r.finish(c, checkFail, 0, []byte(derr.Error()+"\n"))
	}
	argv := c.Source.Argv
	if usesWorkspaceGoWork(argv) {
		expanded, cleanup, werr := r.withWorkspaceGoWork(argv, dir)
		if werr != nil {
			return r.finish(c, checkFail, 0, []byte(werr.Error()+"\n"))
		}
		defer cleanup()
		argv = expanded
	}
	out, err := r.exec(ctx, dir, commandEnv(moduleGraphEnv(argv)...), argv...)
	var disc discriminateRecord
	if c.ID == projectstate.DiscriminateCheckID {
		disc = parseDiscriminateOutput(out)
	}
	status := checkPass
	switch {
	case err == nil && boolVal(c.Source.RequireTests) && !ranATest(out):
		status = checkFail
		out = append(out, []byte("\n[no test ran: this check names the tests it requires, and none of them exists here]\n")...)
	case err != nil && runCancelled(parent):
		status = checkTimeout
		out = append(out, stoppedLine(parent, r.since(start)/1000)...)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status = checkTimeout
		out = append(out, fmt.Appendf(nil, "\n[timed out after %ds]\n", int(timeoutOf(c, defaultCheckTimeoutSec)/time.Second))...)
	case err != nil:
		status = checkFail
		out = append(out, []byte("\n["+err.Error()+"]\n")...)
	}
	status, out = disc.verdict(status, out)
	res := r.finish(c, status, r.since(start), out)
	res.Survivors = disc.survivors
	res.Unjudged = disc.unjudged
	res.Waiting = disc.waiting
	res.Broken = disc.broken
	return res
}

// The line kinds of testgen -discriminate's log (framework-go-app-generator cmd/testgen, whose
// testdata/discriminate.golden is a whole sample log).
const (
	// discriminateSurvivorLine marks an operation no scenario killed (a survivor) or could judge.
	discriminateSurvivorLine = "TP-DISCRIMINATE"
	// discriminateBrokenLine marks a scenario that failed against its real subject.
	discriminateBrokenLine = "TP-BROKEN"
	// discriminateKilledLine marks an operation some scenario killed: evidence, never a finding.
	discriminateKilledLine = "TP-KILLED"
)

// The exact shapes of the null-subject run's lines, per operation (TP-DISCRIMINATE, TP-KILLED) and per
// scenario (TP-BROKEN). A list is ", "-joined.
var (
	discriminateSurvivorRe = regexp.MustCompile(`^TP-DISCRIMINATE (\S+) (\S+): no scenario kills it \(stimulated by ([^)]+)\)(?:; the assertions expected to kill it are (.+?))?(?: \(not judged in broken scenario\(s\): ([^)]+)\))?$`)
	discriminateUnjudgedRe = regexp.MustCompile(`^TP-DISCRIMINATE (\S+) (\S+): unjudged — every scenario stimulating it is broken \(([^)]+)\)$`)
	discriminateWaitingRe  = regexp.MustCompile(`^TP-DISCRIMINATE (\S+) (\S+): unjudged — waits on (.+): every scenario expected to kill it is skipped until it integrates \(([^)]+)\)$`)
	discriminateKilledRe   = regexp.MustCompile(`^TP-KILLED (\S+) (\S+): killed by (.+)$`)
	discriminateBrokenRe   = regexp.MustCompile(`^TP-BROKEN (\S+) (\S+)$`)
)

// discriminateLine is one line of the null-subject run's log the runner reads. Every switch over it is
// exhaustive (gochecksumtype).
//
//sumtype:decl
type discriminateLine interface{ discriminateLine() }

// survivedOp is a TP-DISCRIMINATE survivor line: an operation no scenario stimulating it killed.
type survivedOp struct {
	projectstate.DiscriminateSurvivor
}

// unjudgedOp is a TP-DISCRIMINATE unjudged line: every scenario stimulating the operation is broken.
type unjudgedOp struct {
	projectstate.DiscriminateUnjudged
}

// waitingOp is a TP-DISCRIMINATE unjudged-waiting line (final-review A6): every scenario expected to
// kill the operation waits on an unintegrated component. It is never a survivor nor a broken-unjudged
// op, so never a plan defect, and it fails nothing (testgen exits 0 for it).
type waitingOp struct {
	projectstate.DiscriminateWaiting
}

// brokenScenario is a TP-BROKEN line: a scenario that failed against its real subject.
type brokenScenario struct {
	projectstate.DiscriminateBroken
}

// killedOp is a TP-KILLED line: the scenarios that killed the operation. It is not recorded.
type killedOp struct {
	contract, operation string
	by                  []string
}

func (survivedOp) discriminateLine()     {}
func (unjudgedOp) discriminateLine()     {}
func (waitingOp) discriminateLine()      {}
func (brokenScenario) discriminateLine() {}
func (killedOp) discriminateLine()       {}

// discriminateList splits a ", "-joined list of the log; an absent list is nil.
func discriminateList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ", ")
}

// parseDiscriminateLine reads one line of the log (surrounding space trimmed); ok is false for a line
// that is none of the shapes above.
func parseDiscriminateLine(line string) (discriminateLine, bool) {
	line = strings.TrimSpace(line)
	if m := discriminateSurvivorRe.FindStringSubmatch(line); m != nil {
		return survivedOp{projectstate.DiscriminateSurvivor{Contract: m[1], Operation: m[2],
			Scenarios: discriminateList(m[3]), Holes: discriminateList(m[4]), NotJudgedIn: discriminateList(m[5])}}, true
	}
	if m := discriminateUnjudgedRe.FindStringSubmatch(line); m != nil {
		return unjudgedOp{projectstate.DiscriminateUnjudged{Contract: m[1], Operation: m[2], Broken: discriminateList(m[3])}}, true
	}
	if m := discriminateWaitingRe.FindStringSubmatch(line); m != nil {
		return waitingOp{projectstate.DiscriminateWaiting{Contract: m[1], Operation: m[2],
			WaitsOn: discriminateList(m[3]), Scenarios: discriminateList(m[4])}}, true
	}
	if m := discriminateKilledRe.FindStringSubmatch(line); m != nil {
		return killedOp{contract: m[1], operation: m[2], by: discriminateList(m[3])}, true
	}
	if m := discriminateBrokenRe.FindStringSubmatch(line); m != nil {
		return brokenScenario{projectstate.DiscriminateBroken{Contract: m[1], Scenario: m[2]}}, true
	}
	return nil, false
}

// discriminateRecord is what a discriminate check's log records: the surviving operations, the
// operations no scenario could judge, the operations waiting on an unintegrated component and the broken
// scenarios, each in log order (nil when none), and the lines that carry a TP-DISCRIMINATE, TP-BROKEN or
// TP-KILLED mark in a shape the runner cannot read.
type discriminateRecord struct {
	survivors  []projectstate.DiscriminateSurvivor
	unjudged   []projectstate.DiscriminateUnjudged
	waiting    []projectstate.DiscriminateWaiting
	broken     []projectstate.DiscriminateBroken
	unreadable []string
}

// verdict is the check's status and output once the log is read: the verdict follows the log, not
// only the exit status, so a pass whose log records a survivor, an unjudged operation, a broken
// scenario or an unreadable line is a fail (a wrapper that swallows testgen's exit must not pass a
// plan the run found vacuous), and each unreadable line is named in the output. A waiting operation is
// no failure: it is judged once the component it waits on integrates.
func (d discriminateRecord) verdict(status string, out []byte) (string, []byte) {
	if status == checkPass && (len(d.survivors) > 0 || len(d.unjudged) > 0 || len(d.broken) > 0 || len(d.unreadable) > 0) {
		status = checkFail
		out = append(out, []byte("\n[the null-subject run exited 0 but its log records survivors, unjudged operations, broken scenarios or unreadable lines]\n")...)
	}
	for _, l := range d.unreadable {
		out = append(out, []byte("\n[unreadable null-subject line, not recorded: "+l+"]\n")...)
	}
	return status, out
}

// parseDiscriminateOutput reads the discriminate check's log in one pass. A TP-KILLED line is the
// positive evidence of a kill and records nothing; a marked line of no known shape is unreadable, which
// makes the check red (a format the runner does not know must not pass as a clean run); any other line
// (the skip notices, the summary, go test's output) is not the runner's.
func parseDiscriminateOutput(out []byte) discriminateRecord {
	var d discriminateRecord
	for line := range strings.SplitSeq(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if !slices.ContainsFunc([]string{discriminateSurvivorLine, discriminateBrokenLine, discriminateKilledLine}, func(mark string) bool {
			return strings.HasPrefix(trimmed, mark+" ")
		}) {
			continue
		}
		parsed, ok := parseDiscriminateLine(trimmed)
		if !ok {
			d.unreadable = append(d.unreadable, trimmed)
			continue
		}
		switch l := parsed.(type) {
		case survivedOp:
			d.survivors = append(d.survivors, l.DiscriminateSurvivor)
		case unjudgedOp:
			d.unjudged = append(d.unjudged, l.DiscriminateUnjudged)
		case waitingOp:
			d.waiting = append(d.waiting, l.DiscriminateWaiting)
		case brokenScenario:
			d.broken = append(d.broken, l.DiscriminateBroken)
		case killedOp:
		}
	}
	return d
}

// hasDigest reports whether c is a discriminate result with something for discriminateDigest to show.
func hasDigest(c CheckResult) bool {
	return c.Kind != projectstate.CheckKindScenario && len(c.Survivors)+len(c.Unjudged)+len(c.Waiting)+len(c.Broken) > 0
}

// discriminateDigest renders what a discriminate result records ahead of its log's tail, so the tail
// cap can never cut a survivor off what the agent sees: each surviving operation with the scenarios
// that stimulate it and the holes expected to kill it (what reportPlanDefect names), then each
// operation no scenario could judge, then each operation waiting on an unintegrated component (under its
// own heading: no plan defect to report), then each broken scenario. It is "" for any other result (a
// scenario's own Broken is admission evidence, not a digest).
func discriminateDigest(c CheckResult) string {
	if !hasDigest(c) {
		return ""
	}
	var b strings.Builder
	if len(c.Survivors) > 0 {
		b.WriteString("Surviving operations (the plan's assertions do not kill them; report each with reportPlanDefect, naming the holes listed):\n")
		for _, s := range c.Survivors {
			fmt.Fprintf(&b, "  %s.%s: scenarios %s", s.Contract, s.Operation, strings.Join(s.Scenarios, ", "))
			if len(s.Holes) > 0 {
				fmt.Fprintf(&b, "; holes %s", strings.Join(s.Holes, ", "))
			}
			if len(s.NotJudgedIn) > 0 {
				fmt.Fprintf(&b, "; not judged in broken %s", strings.Join(s.NotJudgedIn, ", "))
			}
			b.WriteByte('\n')
		}
	}
	if len(c.Unjudged) > 0 {
		b.WriteString("Unjudged operations (every scenario stimulating them is broken; make those scenarios pass):\n")
		for _, u := range c.Unjudged {
			fmt.Fprintf(&b, "  %s.%s: broken %s\n", u.Contract, u.Operation, strings.Join(u.Broken, ", "))
		}
	}
	if len(c.Waiting) > 0 {
		b.WriteString("Waiting operations (every scenario expected to kill them is skipped until a component they call integrates; nothing to report, they are judged then):\n")
		for _, w := range c.Waiting {
			fmt.Fprintf(&b, "  %s.%s: waits on %s; scenarios %s\n", w.Contract, w.Operation, strings.Join(w.WaitsOn, ", "), strings.Join(w.Scenarios, ", "))
		}
	}
	if len(c.Broken) > 0 {
		b.WriteString("Broken scenarios (fail against the real component):\n")
		for _, br := range c.Broken {
			fmt.Fprintf(&b, "  %s %s\n", br.Contract, br.Scenario)
		}
	}
	b.WriteString("Log tail:\n")
	return b.String()
}

// workspaceRootsEnv is the env var the venue hands the workspace repos' checkouts in: a JSON
// object, repo id → checkout dir. Absent for a project with no workspace repo.
const workspaceRootsEnv = "AIARCH_WORKSPACE_ROOTS"

// workspaceRootsFromEnv reads workspaceRootsEnv; an absent or unreadable value is no workspace.
func workspaceRootsFromEnv() map[string]string {
	var out map[string]string
	if raw := os.Getenv(workspaceRootsEnv); raw != "" {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			return nil
		}
	}
	return out
}

// dirOf is where a check's dir runs: repo-relative in this checkout, or, for "@<id>/<dir>", <dir>
// of workspace repo id's checkout (an id the venue did not hand over is an error, never the
// project's own repo).
func (r checkRunner) dirOf(dir string) (string, error) {
	rest, ok := strings.CutPrefix(dir, "@")
	if !ok {
		return filepath.Join(r.root, dir), nil
	}
	id, sub, _ := strings.Cut(rest, "/")
	root, ok := r.workspaces[id]
	if !ok {
		return "", fmt.Errorf("check dir %q names workspace repo %q, which this run has no checkout of", dir, id)
	}
	return filepath.Join(root, sub), nil
}

// moduleGraphEnv pins the go command for `go mod ...`: tidying must not move the go line or
// add a toolchain line, because the module builds with the job's toolchain.
func moduleGraphEnv(argv []string) []string {
	if len(argv) >= 2 && argv[0] == "go" && argv[1] == "mod" {
		return []string{"GOTOOLCHAIN=local"}
	}
	return nil
}

// ranATest reports whether go test -v output shows a test starting. `go test -run X` exits 0
// on no match and on "no test files", so the exit code alone cannot say so.
func ranATest(out []byte) bool {
	return bytes.Contains(out, []byte("=== RUN "))
}

// commandEnv is the process env plus GOWORK=off for every command: a check judges the
// checkout's own module pins, never a developer's workspace. The rule is about the checkout,
// not the binary (golangci-lint loads packages through go/packages and inherits workspace
// mode too), and GOWORK is inert for non-Go tools.
func commandEnv(extra ...string) []string {
	return append(append(os.Environ(), "GOWORK=off"), extra...)
}

// --- smoke ---

// smokeTeardownSec bounds the docker inventory taken after the app stopped: the check's own
// context may be spent by then, and the leftovers are what it exists to find.
const smokeTeardownSec = 60

// runSmoke boots the composed app in c.Source.Dir through its run contract, holds it to
// /readyz, the SPA when the model has a built browser surface and every MCP tool the model
// generates, stops it, and fails when the launch left a container or volume behind (the docker
// inventory taken before and after). The log is the launcher's output tail and the verdict.
func (r checkRunner) runSmoke(ctx context.Context, c review.SpecCheck) CheckResult {
	start := r.now()
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeoutOf(c, defaultCheckTimeoutSec))
	defer cancel()
	var log bytes.Buffer
	err := r.smoke(ctx, filepath.Join(r.root, strVal(c.Source.Dir)), &log)
	status := checkPass
	switch {
	case err != nil && runCancelled(parent):
		status = checkTimeout
		log.WriteString(stoppedLine(parent, r.since(start)/1000))
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status = checkTimeout
		fmt.Fprintf(&log, "\n[timed out after %ds]\n", int(timeoutOf(c, defaultCheckTimeoutSec)/time.Second))
	case err != nil:
		status = checkFail
		fmt.Fprintf(&log, "\nsmoke: %v\n", err)
	}
	return r.finish(c, status, r.since(start), log.Bytes())
}

func (r checkRunner) smoke(ctx context.Context, dir string, log *bytes.Buffer) error {
	spec, err := r.smokeSpec(dir)
	if err != nil {
		return err
	}
	launch, inventory := r.launch, r.inventory
	if launch == nil {
		launch = devstack.Launch
	}
	if inventory == nil {
		inventory = devstack.DockerInventory
	}
	before, err := inventory(ctx)
	if err != nil {
		return fmt.Errorf("docker inventory before the launch: %w", err)
	}
	var smokeErr, stopErr error
	app, launchErr := launch(ctx, dir, nil, nil)
	if launchErr == nil {
		smokeErr = devstack.Smoke(ctx, app, spec)
		stopErr = app.Stop()
		if tail := app.Log(); tail != "" {
			log.WriteString("devstack output (last lines):\n" + tail + "\n")
		}
	}
	teardown, cancel := context.WithTimeout(context.WithoutCancel(ctx), smokeTeardownSec*time.Second)
	defer cancel()
	after, invErr := inventory(teardown)
	var left []string
	if invErr == nil {
		left = devstack.DockerLeftovers(teardown, before, after)
	}
	return errors.Join(
		launchErr, smokeErr,
		wrapErr("stop", stopErr),
		wrapErr("docker inventory after the teardown", invErr),
		leftoverErr(left),
	)
}

func wrapErr(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

func leftoverErr(left []string) error {
	if len(left) == 0 {
		return nil
	}
	return fmt.Errorf("the launch left %d docker object(s) behind: %s", len(left), strings.Join(left, ", "))
}

// smokeSpec is what the booted app must answer, derived from the project's model: the SPA iff it
// has a built browser surface whose web project is seated (an unseated one is not yet built; the
// web client's own integration seats it), and every tool its MCP clients front (devstack.ToolNames,
// narrowed by the module's appgen.json exposed operations as the generators narrow them).
func (r checkRunner) smokeSpec(dir string) (devstack.SmokeSpec, error) {
	m, err := projectmodel.LoadFile(filepath.Join(r.root, statePathPrefix, projectFile))
	if err != nil {
		return devstack.SmokeSpec{}, fmt.Errorf("load the project model: %w", err)
	}
	var cfg struct {
		Clients struct {
			Exposed map[string][]string `json:"exposed"`
		} `json:"clients"`
	}
	switch raw, err := os.ReadFile(filepath.Join(dir, "appgen.json")); {
	case err == nil:
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return devstack.SmokeSpec{}, fmt.Errorf("parse appgen.json: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return devstack.SmokeSpec{}, fmt.Errorf("read appgen.json: %w", err)
	}
	return devstack.SmokeSpecFor(m, dir, cfg.Clients.Exposed), nil
}

// --- scenario ---

// scenarioVerdict is one entry of a scenario index (results.json), the shape the Go
// scenario host and the generated Playwright reporter both write.
type scenarioVerdict struct {
	Scenario   string `json:"scenario"`
	Status     string `json:"status"`
	DurationMs int    `json:"durationMs"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	VideoRef   string `json:"videoRef,omitempty"`
	TraceRef   string `json:"traceRef,omitempty"`
}

// scenarioBatch is how one contract's selected scenarios run and where their verdicts
// land.
type scenarioBatch struct {
	goTest   bool     // a Go contract (go test); otherwise a web client (Playwright under the scenario host)
	dir      string   // the process's working directory
	indexDir string   // where the run's results.json lands
	refBase  string   // repo-relative directory the index's video/trace refs resolve against
	iface    string   // the contract's interface name (the Go test name infix)
	argv     []string // the process
	env      []string
	ctxSec   int // the process context's cap
	// checks is the selected scenarios this batch runs; each batch reads its own index for them.
	checks []review.SpecCheck
}

// acceptanceGoPackage is the module-relative package testgen writes the machine-only acceptance
// variants' Go tests into (testgen's acceptanceGoPackage).
const acceptanceGoPackage = "internal/acceptance"

// scenarioBatches is the batches one contract's selected scenarios run in. A contract is one batch
// (newScenarioBatch). The acceptance pseudo-contract is up to two, because its variants run in two
// places and the generated file that holds a variant says which: the Go batch over the variants with
// no generated Playwright spec (the machine-only ones, internal/acceptance), then the web batch over
// the rest (under the scenario host). Each keeps its own index and its own ids.
func scenarioBatches(r checkRunner, proj projectstate.Project, contract string, checks []review.SpecCheck) []scenarioBatch {
	if contract != projectstate.AcceptanceContract {
		b := newScenarioBatch(r, proj, contract, checks)
		b.checks = checks
		return []scenarioBatch{b}
	}
	var machine, browser []review.SpecCheck
	for _, c := range checks {
		spec := filepath.Join(r.root, "uitests", "generated", contract, strVal(c.Source.Scenario)+".spec.gen.ts")
		if _, err := os.Stat(spec); err == nil {
			browser = append(browser, c)
			continue
		}
		machine = append(machine, c)
	}
	var out []scenarioBatch
	if len(machine) > 0 {
		b := goScenarioBatch(r, proj, contract, acceptanceGoPackage, "", machine)
		b.checks = machine
		out = append(out, b)
	}
	if len(browser) > 0 {
		b := webScenarioBatch(r, proj, contract, browser)
		b.checks = browser
		out = append(out, b)
	}
	return out
}

// batchTimes is the ids of checks' scenarios and their summed and largest timeouts. TimeoutSec
// defaults to 900 (R8): each scenario gets the largest cap as its own, go test's -timeout is the
// summed caps plus slack, and the process context a little more.
func batchTimes(checks []review.SpecCheck) (ids []string, sumSec, maxSec int) {
	ids = make([]string, len(checks))
	for i, c := range checks {
		ids[i] = strVal(c.Source.Scenario)
		sec := int(timeoutOf(c, defaultScenarioTimeoutSec) / time.Second)
		sumSec += sec
		maxSec = max(maxSec, sec)
	}
	return ids, sumSec, maxSec
}

// goScenarioBatch is the Go batch of a contract's scenarios: go test over the package, selecting
// them by name, the verdicts under test-results/<contract> of the module.
func goScenarioBatch(r checkRunner, proj projectstate.Project, contract, pkg, iface string, checks []review.SpecCheck) scenarioBatch {
	ids, sumSec, maxSec := batchTimes(checks)
	if iface == "" && contract != "" {
		iface = strings.ToUpper(contract[:1]) + contract[1:]
	}
	b := scenarioBatch{goTest: true, iface: iface, ctxSec: sumSec + batchSlackSec}
	b.dir = filepath.Join(r.root, proj.ModuleDir)
	b.indexDir = filepath.Join(b.dir, "test-results", contract)
	b.refBase = filepath.ToSlash(filepath.Join(proj.ModuleDir, "test-results", contract))
	b.argv = []string{"go", "test", "-p", "1", "-count=1", "-timeout", strconv.Itoa(sumSec+goTestSlackSec) + "s",
		"./" + pkg + "/", "-run", goScenarioRunRegex(b.iface, ids), "-json"}
	b.env = commandEnv("AIARCH_SCENARIO_TIMEOUT=" + strconv.Itoa(maxSec) + "s")
	return b
}

// newScenarioBatch derives the batch for contract's scenarios ids.
func newScenarioBatch(r checkRunner, proj projectstate.Project, contract string, checks []review.SpecCheck) scenarioBatch {
	sc := proj.ServiceContracts[contract]
	if sc.GoPackage != "" {
		return goScenarioBatch(r, proj, contract, sc.GoPackage, sc.Interface.Name, checks)
	}
	return webScenarioBatch(r, proj, contract, checks)
}

// webScenarioBatch is the batch of a web client's scenarios (or the acceptance variants that need a
// browser), run by Playwright under the scenario host.
func webScenarioBatch(r checkRunner, proj projectstate.Project, contract string, checks []review.SpecCheck) scenarioBatch {
	ids, sumSec, maxSec := batchTimes(checks)
	sc := proj.ServiceContracts[contract]
	b := scenarioBatch{iface: sc.Interface.Name, ctxSec: sumSec + batchSlackSec}
	if b.iface == "" && contract != "" {
		b.iface = strings.ToUpper(contract[:1]) + contract[1:]
	}
	// The web batch runs under the scenario host (go tool webscenarios): it boots the composed app
	// into the host's substrates, serves the arrange endpoint the browser calls, runs Playwright
	// and gives back everything it launched. Playwright's own webServer would SIGKILL the app and
	// leak its Postgres container. The process runs in the module (where the tool directive lives);
	// Playwright, and so the verdict index, lives in the repo-root uitests project.
	b.dir = filepath.Join(r.root, proj.ModuleDir)
	b.indexDir = filepath.Join(r.root, "uitests", "test-results", contract)
	b.refBase = "test-results/" + contract
	b.argv = projectstate.WebScenariosArgv(proj.ModuleDir, contract, "-grep", webScenarioGrep(ids))
	b.env = commandEnv("AIARCH_SCENARIO_TIMEOUT_MS=" + strconv.Itoa(maxSec*1000))
	return b
}

// runScenarios runs one contract's selected scenarios in one process and maps each to
// its verdict in the contract's index.
func (r checkRunner) runScenarios(ctx context.Context, contract string, checks []review.SpecCheck) []CheckResult {
	start := r.now()
	failAll := func(msg string) []CheckResult {
		out := make([]CheckResult, len(checks))
		for i, c := range checks {
			out[i] = r.finish(c, checkFail, r.since(start), []byte(msg+"\n"))
			out[i].NoVerdict = ptr(true)
		}
		return out
	}
	proj, err := r.project()
	if err != nil {
		return failAll("scenario checks: " + err.Error())
	}
	results := make([]CheckResult, len(checks))
	for _, b := range scenarioBatches(r, proj, contract, checks) {
		batchResults := make([]CheckResult, len(b.checks))
		if ctx.Err() != nil {
			for i, c := range b.checks {
				batchResults[i] = r.notRun(ctx, c)
			}
		} else {
			batchResults = r.runBatch(ctx, b)
		}
		for _, res := range batchResults {
			for i, c := range checks {
				if c.ID == res.CheckId {
					results[i] = res
				}
			}
		}
	}
	return results
}

// runBatch runs one batch's selected scenarios in one process and maps each to its verdict in the
// batch's own index.
func (r checkRunner) runBatch(ctx context.Context, b scenarioBatch) []CheckResult {
	start := r.now()
	checks := b.checks
	failAll := func(msg string) []CheckResult {
		out := make([]CheckResult, len(checks))
		for i, c := range checks {
			out[i] = r.finish(c, checkFail, r.since(start), []byte(msg+"\n"))
			out[i].NoVerdict = ptr(true)
		}
		return out
	}
	contract := ""
	if len(checks) > 0 {
		contract = strVal(checks[0].Source.Contract)
	}
	ids := make([]string, len(checks))
	for i, c := range checks {
		ids[i] = strVal(c.Source.Scenario)
	}

	// A verdict an earlier run left for a scenario selected now must never count for
	// this run: prune the selected ids so only what this run records is read back.
	if err := pruneIndex(b.indexDir, ids); err != nil {
		return failAll("scenario checks: " + err.Error())
	}
	bctx, cancel := context.WithTimeout(ctx, time.Duration(b.ctxSec)*time.Second)
	defer cancel()
	out, runErr := r.exec(bctx, b.dir, b.env, b.argv...)
	cut := runCancelled(ctx)
	switch {
	case cut:
		runErr = errors.New(strings.TrimSpace(stoppedLine(ctx, r.since(start)/1000)))
	case errors.Is(bctx.Err(), context.DeadlineExceeded):
		runErr = fmt.Errorf("the batch was stopped after %ds", b.ctxSec)
	}

	if !b.goTest {
		// The frontend-integration copy: the web index and its media move to the
		// repo-root test-results/<contract>/, where the gate artifact carries them.
		if err := copyTree(b.indexDir, filepath.Join(r.root, "test-results", contract)); err != nil {
			return failAll("scenario checks: copy the Playwright results: " + err.Error())
		}
	}
	index, err := readScenarioIndex(b.indexDir)
	if err != nil {
		return failAll("scenario checks: " + err.Error() + "\n" + string(out))
	}
	results := make([]CheckResult, len(checks))
	for i, c := range checks {
		results[i] = r.scenarioResult(b, c, index, out, runErr, cut)
	}
	return results
}

// scenarioResult is one selected scenario's result out of its contract's index. A
// scenario the run recorded nothing for fails (times out when the run was cancelled): no
// verdict is never a pass.
func (r checkRunner) scenarioResult(b scenarioBatch, c review.SpecCheck, index map[string]scenarioVerdict, out []byte, runErr error, cut bool) CheckResult {
	v, ok := index[strVal(c.Source.Scenario)]
	if !ok {
		msg := noVerdict + "\n"
		if runErr != nil {
			msg += "[" + runErr.Error() + "]\n"
		}
		status := checkFail
		if cut {
			status = checkTimeout // the run's cancellation, not the code, left no verdict
		}
		res := r.finish(c, status, 0, append([]byte(msg+"\n"), logTail(out)...))
		res.NoVerdict = ptr(true)
		return res
	}
	var log string
	if b.goTest {
		log = goTestOutputFor(out, goScenarioTestNames(b.iface, strVal(c.Source.Scenario)))
	}
	if log == "" {
		log = v.Stdout + v.Stderr
	}
	if log == "" {
		log = string(logTail(out))
	}
	res := r.finish(c, scenarioStatus(v.Status), v.DurationMs, []byte(log))
	// A scenario that failed only because its component answered otherwise than the plan expects names
	// itself Broken: the evidence AdmitPlanDefects wants when every scenario of a contract is red.
	if id := strVal(c.Source.Scenario); b.goTest && res.Status == checkFail && assertionMismatch(log, id) {
		res.Broken = []projectstate.DiscriminateBroken{{Contract: strVal(c.Source.Contract), Scenario: id}}
	}
	if v.VideoRef != "" {
		res.VideoRef = ptr(b.refBase + "/" + v.VideoRef)
	}
	if v.TraceRef != "" {
		res.TraceRef = ptr(b.refBase + "/" + v.TraceRef)
	}
	return res
}

// testLogLine is a line a test writes through t.Log, t.Error or t.Fatal: indented,
// "<file>.go:<line>: <message>".
var testLogLine = regexp.MustCompile(`^\s+\S+\.go:\d+: (.*)$`)

// assertionMismatch reports whether a failed scenario's go test output is a clean assertion mismatch:
// every line the test logged is the generated check's saying the component's answer contradicts the
// expect (a result that is not what was stated, or no error where one was), and nothing panicked. It is
// an allow-list: an unexpected error, a setup or dial failure, a harness error, a probe timeout or a log
// line it does not know is not one.
func assertionMismatch(log, scenarioID string) bool {
	if strings.Contains(log, "panic:") {
		return false
	}
	mismatch := regexp.MustCompile(`^` + regexp.QuoteMeta(scenarioID) +
		`(?: probe \d+\.\d+)? step \d+: (?:result .+ is not a subset of .+|expected error "[^"]*", got nil)$`)
	found := false
	for line := range strings.SplitSeq(log, "\n") {
		m := testLogLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if !mismatch.MatchString(m[1]) {
			return false
		}
		found = true
	}
	return found
}

// scenarioStatus folds an index status onto the check statuses; anything unknown fails.
func scenarioStatus(s string) string {
	switch s {
	case checkPass, checkFail, checkSkip, checkTimeout:
		return s
	}
	return checkFail
}

// project reads the checkout's committed project state.
func (r checkRunner) project() (projectstate.Project, error) {
	path := filepath.Join(r.root, statePathPrefix, projectFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return projectstate.Project{}, fmt.Errorf("read %s: %w", path, err)
	}
	p, ok, err := projectstate.DecodeProjectJSON(raw, "")
	if err != nil {
		return projectstate.Project{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if !ok {
		return projectstate.Project{}, fmt.Errorf("%s is empty", path)
	}
	return p, nil
}

// testIdent folds a scenario id (or any label) to a Go identifier fragment the way
// app-generator testgen's unexported ident does: non-alphanumerics become "_".
// TestScenarioIdentMatchesTestgen pins it against generated test names.
func testIdent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// goScenarioTestNames is the two spellings testgen gives a scenario's Go test: the plain
// TestScenario_<id> of a single-contract package and the TestScenario_<Iface>_<id> of a
// package several contracts share.
func goScenarioTestNames(iface, id string) []string {
	return []string{"TestScenario_" + testIdent(id), "TestScenario_" + testIdent(iface) + "_" + testIdent(id)}
}

// goScenarioRunRegex selects exactly the scenarios' tests under either spelling of
// their names (plain, or with the contract's interface infix), so an id never selects
// another id it is a suffix of.
func goScenarioRunRegex(iface string, ids []string) string {
	idents := make([]string, len(ids))
	for i, id := range ids {
		idents[i] = testIdent(id)
	}
	alts := strings.Join(idents, "|")
	return "^(TestScenario_(" + alts + ")|TestScenario_" + testIdent(iface) + "_(" + alts + "))$"
}

// webScenarioGrep selects the scenarios' Playwright tests. Playwright matches --grep
// against the test's title path joined with spaces ("<project> <file> <title> <tags>",
// an empty project leaving a bare separator), and a generated title is
// "<id> — <title>": the id is anchored on the left by the space before the title (or
// the subject's start) and on the right by the " — " separator, so x-P1 selects neither
// y-x-P1 nor x-P10.
func webScenarioGrep(ids []string) string {
	q := make([]string, len(ids))
	for i, id := range ids {
		q[i] = regexp.QuoteMeta(id)
	}
	return "(?:^|\\s)(" + strings.Join(q, "|") + ") — "
}

// goTestOutputFor is the output of the named tests and their subtests out of a
// `go test -json` stream (the scenario host runs a scenario body under t.Run).
func goTestOutputFor(stream []byte, names []string) string {
	var out strings.Builder
	for line := range bytes.SplitSeq(stream, []byte("\n")) {
		var ev struct {
			Action, Test, Output string
		}
		if json.Unmarshal(line, &ev) != nil || ev.Action != "output" {
			continue
		}
		for _, n := range names {
			if ev.Test == n || strings.HasPrefix(ev.Test, n+"/") {
				out.WriteString(ev.Output)
				break
			}
		}
	}
	return out.String()
}

// readScenarioIndex reads dir/results.json keyed by scenario id; no index is empty.
func readScenarioIndex(dir string) (map[string]scenarioVerdict, error) {
	entries, err := readIndexEntries(dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]scenarioVerdict, len(entries))
	for _, e := range entries {
		out[e.Scenario] = e
	}
	return out, nil
}

func readIndexEntries(dir string) ([]scenarioVerdict, error) {
	path := filepath.Join(dir, "results.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var entries []scenarioVerdict
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return entries, nil
}

// pruneIndex drops ids' entries from dir/results.json, keeping every other verdict.
func pruneIndex(dir string, ids []string) error {
	entries, err := readIndexEntries(dir)
	if err != nil || entries == nil {
		return err
	}
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		drop[id] = true
	}
	kept := make([]scenarioVerdict, 0, len(entries))
	for _, e := range entries {
		if !drop[e.Scenario] {
			kept = append(kept, e)
		}
	}
	b, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "results.json"), b, 0o600)
}

// copyTree copies src into dst (cp -R src/. dst/); a missing src copies nothing.
func copyTree(src, dst string) error {
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		outF, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(outF, in); err != nil {
			_ = outF.Close()
			return err
		}
		return outF.Close()
	})
}

// --- shared ---

// finish writes c's log and builds its result. A log that cannot be written leaves the
// result without an outputRef and says so in its place on stderr; the verdict stands.
func (r checkRunner) finish(c review.SpecCheck, status string, durationMs int, log []byte) CheckResult {
	res := CheckResult{CheckId: c.ID, Kind: c.Kind, Status: status, DurationMs: durationMs, Contract: c.Source.Contract}
	path := filepath.Join(r.outDir, "checks", sanitizeCheckID(c.ID)+".log")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "run-checks: %s: %v\n", c.ID, err)
		return res
	}
	if err := os.WriteFile(path, log, 0o600); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "run-checks: %s: %v\n", c.ID, err)
		return res
	}
	res.OutputRef = ptr(r.repoRelative(path))
	return res
}

// repoRelative is path relative to the repo root when it lies under it, so a ref
// resolves inside the uploaded artifact; otherwise the path as given.
func (r checkRunner) repoRelative(path string) string {
	absRoot, err1 := filepath.Abs(r.root)
	absPath, err2 := filepath.Abs(path)
	if err1 == nil && err2 == nil {
		if rel, err := filepath.Rel(absRoot, absPath); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(path)
}

func (r checkRunner) since(start time.Time) int {
	return int(r.now().Sub(start) / time.Millisecond)
}

var unsafeIDRune = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// sanitizeCheckID is a check id as a file name: "command:build" → "command_build".
func sanitizeCheckID(id string) string {
	return unsafeIDRune.ReplaceAllString(id, "_")
}

// timeoutOf is c's cap, def seconds when it names none.
func timeoutOf(c review.SpecCheck, def int) time.Duration {
	sec := c.TimeoutSec
	if sec <= 0 {
		sec = def
	}
	return time.Duration(sec) * time.Second
}

func ptr[T any](v T) *T { return &v }

// logTail is at most the last maxFallbackLog bytes of out.
func logTail(out []byte) []byte {
	if len(out) <= maxFallbackLog {
		return out
	}
	return append([]byte("[… output truncated to its last 64 KB]\n"), out[len(out)-maxFallbackLog:]...)
}

// execCommand runs argv in dir with env and returns its combined output. The process
// leads its own process group and a cancelled context kills the whole group, so the
// test binary under `go test`, make's children and Playwright's workers and browsers
// die with it; WaitDelay still bounds how long a straggler can hold the output pipes.
func execCommand(ctx context.Context, dir string, env []string, argv ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	return cmd.CombinedOutput()
}
