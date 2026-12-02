package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

func TestRunCommandCheckPassFailTimeout(t *testing.T) {
	r := checkRunner{root: t.TempDir(), outDir: t.TempDir(), now: time.Now,
		exec: func(ctx context.Context, _ string, _ []string, argv ...string) ([]byte, error) {
			switch argv[0] {
			case "ok":
				return []byte("fine"), nil
			case "bad":
				return []byte("boom"), errors.New("exit status 1")
			default:
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}}
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "command:ok", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"ok"}}, TimeoutSec: 5},
		{ID: "command:bad", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"bad"}}, TimeoutSec: 5},
		{ID: "command:hang", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"hang"}}, TimeoutSec: 1},
	})
	got := []string{res[0].Status, res[1].Status, res[2].Status}
	if !slices.Equal(got, []string{"pass", "fail", "timeout"}) {
		t.Fatalf("statuses %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(r.outDir, "checks", "command_bad.log")); !strings.Contains(string(b), "boom") {
		t.Fatal("log not written")
	}
}

// TestRunCommandCheckRealProcess runs real processes through the default exec: a
// nonzero exit fails with its output logged, and a hung process is killed at its cap.
func TestRunCommandCheckRealProcess(t *testing.T) {
	r := checkRunner{root: t.TempDir(), outDir: t.TempDir()}
	began := time.Now()
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "command:red", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"sh", "-c", "echo red-output; exit 3"}}, TimeoutSec: 10},
		{ID: "command:hang", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"sleep", "30"}}, TimeoutSec: 1},
	})
	if res[0].Status != "fail" || res[1].Status != "timeout" {
		t.Fatalf("got %s %s", res[0].Status, res[1].Status)
	}
	if elapsed := time.Since(began); elapsed > 15*time.Second {
		t.Fatalf("a hung command must be stopped at its cap, took %s", elapsed)
	}
	if b, _ := os.ReadFile(filepath.Join(r.outDir, "checks", "command_red.log")); !strings.Contains(string(b), "red-output") || !strings.Contains(string(b), "exit status 3") {
		t.Fatalf("log %q", b)
	}
}

// TestRunCommandCheckDirAndEnv pins where a command runs and what it sees: the check's
// Dir under the repo root, the process env plus GOWORK=off for every command (golangci-lint included).
func TestRunCommandCheckDirAndEnv(t *testing.T) {
	t.Setenv("GOWORK", "") // CI exports GOWORK=off; the assertion is about what the runner adds
	root := t.TempDir()
	type call struct {
		dir string
		env []string
	}
	var calls []call
	r := checkRunner{root: root, outDir: filepath.Join(root, "check-results"), now: time.Now,
		exec: func(_ context.Context, dir string, env []string, _ ...string) ([]byte, error) {
			calls = append(calls, call{dir, env})
			return nil, nil
		}}
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "command:build", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"go", "build"}, Dir: ptr("server")}, TimeoutSec: 5},
		{ID: "command:gen", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"make", "gen-tests-check"}}, TimeoutSec: 5},
		{ID: "command:typecheck", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"npm", "run", "typecheck"}, Dir: ptr("webApp")}, TimeoutSec: 5},
		{ID: "command:lint", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"golangci-lint", "run", "./x/..."}, Dir: ptr("server")}, TimeoutSec: 5},
	})
	if calls[0].dir != filepath.Join(root, "server") || calls[1].dir != root || calls[2].dir != filepath.Join(root, "webApp") {
		t.Fatalf("dirs %q %q %q", calls[0].dir, calls[1].dir, calls[2].dir)
	}
	if !slices.Contains(calls[0].env, "GOWORK=off") || !slices.Contains(calls[1].env, "GOWORK=off") || !slices.Contains(calls[2].env, "GOWORK=off") || !slices.Contains(calls[3].env, "GOWORK=off") {
		t.Fatal("GOWORK=off must be set for every command check, golangci-lint included")
	}
	if res[0].OutputRef == nil || *res[0].OutputRef != "check-results/checks/command_build.log" {
		t.Fatalf("outputRef must be repo-root relative, got %v", res[0].OutputRef)
	}
}

func TestRuleCheckFiltersByPrefixAndFailsOnError(t *testing.T) {
	root := repoWithProject(t, glossaryWithAnErrorFinding(t))
	r := checkRunner{root: root, outDir: t.TempDir(), now: time.Now}
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "rule:glossary", Kind: "rule", Source: review.SpecCheckSource{RuleSlot: ptr("Glossary"), RulePrefixes: []string{"GLOSS-"}}, TimeoutSec: 60},
		{ID: "rule:volatilities", Kind: "rule", Source: review.SpecCheckSource{RuleSlot: ptr("Volatilities"), RulePrefixes: []string{"VOL-"}}, TimeoutSec: 60},
	})
	if res[0].Status != "fail" || res[1].Status != "pass" {
		t.Fatalf("got %s %s", res[0].Status, res[1].Status)
	}
	b, err := os.ReadFile(filepath.Join(r.outDir, "checks", "rule_glossary.log"))
	if err != nil || !strings.Contains(string(b), "GLOSS-FOURQ") || !strings.Contains(string(b), "ERROR") {
		t.Fatalf("the rule log must list the kept Error finding, got %q (%v)", b, err)
	}
}

// A batch that could not be read back recorded no verdict for any scenario it selected, so each
// is marked: the plan-defect route refuses a report on such a failure, because the plumbing is
// what broke and no rewrite of a binding could mend it.
func TestScenarioBatchThatRecordsNothingMarksEveryScenario(t *testing.T) {
	checks := []review.SpecCheck{
		{ID: "scenario:billingStateAccess:bill-P1", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P1")}, TimeoutSec: 30},
		{ID: "scenario:billingStateAccess:bill-P2", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P2")}, TimeoutSec: 30},
	}
	cases := map[string]func(t *testing.T) checkRunner{
		"the project cannot be read": func(t *testing.T) checkRunner {
			root := t.TempDir()
			return checkRunner{root: root, outDir: filepath.Join(root, "check-results"), now: time.Now}
		},
		"the index cannot be decoded": func(t *testing.T) checkRunner {
			root := repoWithProject(t, goContractProject())
			return checkRunner{root: root, outDir: filepath.Join(root, "check-results"), now: time.Now,
				exec: func(_ context.Context, dir string, _ []string, _ ...string) ([]byte, error) {
					indexDir := filepath.Join(dir, "test-results", "billingStateAccess")
					if err := os.MkdirAll(indexDir, 0o750); err != nil {
						t.Fatal(err)
					}
					return nil, os.WriteFile(filepath.Join(indexDir, "results.json"), []byte("not json"), 0o600)
				}}
		},
	}
	for name, runner := range cases {
		t.Run(name, func(t *testing.T) {
			res := runner(t).Run(context.Background(), checks)
			if len(res) != len(checks) {
				t.Fatalf("got %d results for %d checks", len(res), len(checks))
			}
			for _, r := range res {
				if r.Status != "fail" || r.NoVerdict == nil || !*r.NoVerdict {
					t.Errorf("%s: status %s, noVerdict %v; want a failure marked as no verdict", r.CheckId, r.Status, r.NoVerdict)
				}
			}
		})
	}
}

func TestScenarioCheckMissingVerdictFails(t *testing.T) {
	root := repoWithProject(t, goContractProject())
	var argvSeen []string
	var envSeen []string
	r := checkRunner{root: root, outDir: filepath.Join(root, "check-results"), now: time.Now,
		exec: func(_ context.Context, dir string, env []string, argv ...string) ([]byte, error) {
			argvSeen, envSeen = argv, env
			if dir != filepath.Join(root, "server") {
				t.Errorf("go scenarios must run in the module dir, got %s", dir)
			}
			writeIndex(t, filepath.Join(dir, "test-results", "billingStateAccess"), []scenarioVerdict{
				{Scenario: "bill-P1", Status: "pass", DurationMs: 12},
			})
			stream := `{"Action":"output","Test":"TestScenario_bill_P1","Output":"ran A\n"}` + "\n" +
				`{"Action":"output","Test":"TestScenario_bill_P1/bill-P1","Output":"sub A\n"}` + "\n" +
				`{"Action":"output","Test":"TestScenario_bill_P2","Output":"ran B\n"}` + "\n"
			return []byte(stream), errors.New("exit status 1")
		}}
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "scenario:billingStateAccess:bill-P1", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P1")}, TimeoutSec: 30},
		{ID: "scenario:billingStateAccess:bill-P2", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P2")}, TimeoutSec: 30},
	})
	if res[0].Status != "pass" || res[1].Status != "fail" {
		t.Fatalf("got %s %s", res[0].Status, res[1].Status)
	}
	if res[0].NoVerdict != nil || res[1].NoVerdict == nil || !*res[1].NoVerdict {
		t.Errorf("only the scenario with no verdict is marked so: %v %v", res[0].NoVerdict, res[1].NoVerdict)
	}
	if res[0].DurationMs != 12 {
		t.Fatalf("duration must come from the index, got %d", res[0].DurationMs)
	}
	logA, _ := os.ReadFile(filepath.Join(r.outDir, "checks", "scenario_billingStateAccess_bill-P1.log"))
	if string(logA) != "ran A\nsub A\n" {
		t.Fatalf("scenario log must be its slice of the -json stream, got %q", logA)
	}
	logB, _ := os.ReadFile(filepath.Join(r.outDir, "checks", "scenario_billingStateAccess_bill-P2.log"))
	if !strings.Contains(string(logB), "no verdict recorded") {
		t.Fatalf("missing verdict must say so, got %q", logB)
	}
	want := []string{"go", "test", "-p", "1", "-count=1", "-timeout", "120s", "./internal/resourceaccess/billingstate/",
		"-run", "^(TestScenario_(bill_P1|bill_P2)|TestScenario_BillingStateAccess_(bill_P1|bill_P2))$", "-json"}
	if !slices.Equal(argvSeen, want) {
		t.Fatalf("argv\n got %q\nwant %q", argvSeen, want)
	}
	if !slices.Contains(envSeen, "GOWORK=off") || !slices.Contains(envSeen, "AIARCH_SCENARIO_TIMEOUT=30s") {
		t.Fatalf("env must carry GOWORK=off and the per-scenario cap, got %v", envSeen)
	}
}

// TestScenarioCheckTimeoutAndStaleVerdict: a per-scenario timeout in the index maps to
// timeout, and a verdict left in the index by an earlier run of a scenario this run
// selected never counts — the runner prunes it before the run.
func TestScenarioCheckTimeoutAndStaleVerdict(t *testing.T) {
	root := repoWithProject(t, goContractProject())
	idx := filepath.Join(root, "server", "test-results", "billingStateAccess")
	writeIndex(t, idx, []scenarioVerdict{
		{Scenario: "bill-P2", Status: "pass"},  // stale: selected but not re-recorded
		{Scenario: "other-P9", Status: "pass"}, // not selected: survives
	})
	r := checkRunner{root: root, outDir: filepath.Join(root, "check-results"), now: time.Now,
		exec: func(_ context.Context, dir string, _ []string, _ ...string) ([]byte, error) {
			got := readIndex(t, filepath.Join(dir, "test-results", "billingStateAccess"))
			if len(got) != 1 || got[0].Scenario != "other-P9" {
				t.Errorf("the selected scenarios must be pruned before the run, index %v", got)
			}
			writeIndex(t, filepath.Join(dir, "test-results", "billingStateAccess"), append(got, scenarioVerdict{Scenario: "bill-P1", Status: "timeout"}))
			return nil, errors.New("exit status 1")
		}}
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "scenario:billingStateAccess:bill-P1", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P1")}},
		{ID: "scenario:billingStateAccess:bill-P2", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P2")}},
	})
	if res[0].Status != "timeout" || res[1].Status != "fail" {
		t.Fatalf("got %s %s", res[0].Status, res[1].Status)
	}
}

// TestScenarioCheckGoTimeoutFlags pins R8: TimeoutSec defaults to 900 and go test's own
// -timeout is sum(TimeoutSec)+60s, so the package default never panics a long batch.
func TestScenarioCheckGoTimeoutFlags(t *testing.T) {
	root := repoWithProject(t, goContractProject())
	var argvSeen, envSeen []string
	r := checkRunner{root: root, outDir: t.TempDir(), now: time.Now,
		exec: func(_ context.Context, _ string, env []string, argv ...string) ([]byte, error) {
			argvSeen, envSeen = argv, env
			return nil, nil
		}}
	r.Run(context.Background(), []review.SpecCheck{
		{ID: "scenario:billingStateAccess:a", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("a")}},
		{ID: "scenario:billingStateAccess:b", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("b")}},
	})
	if i := slices.Index(argvSeen, "-timeout"); i < 0 || argvSeen[i+1] != "1860s" {
		t.Fatalf("go test -timeout must be 2×900+60s, argv %q", argvSeen)
	}
	if !slices.Contains(envSeen, "AIARCH_SCENARIO_TIMEOUT=900s") {
		t.Fatalf("default per-scenario cap must be 900s, env %v", envSeen)
	}
}

// TestScenarioCheckWebContract: a contract with no goPackage runs Playwright under the scenario
// host (go tool webscenarios, from the module directory) with the contract's generated config, and
// its index, which Playwright writes in uitests, is copied to the repo-root test-results/<contract>/
// with refs resolved there.
func TestScenarioCheckWebContract(t *testing.T) {
	root := repoWithProject(t, minimalProject())
	var argvSeen, envSeen []string
	var dirSeen string
	r := checkRunner{root: root, outDir: filepath.Join(root, "check-results"), now: time.Now,
		exec: func(_ context.Context, dir string, env []string, argv ...string) ([]byte, error) {
			argvSeen, envSeen, dirSeen = argv, env, dir
			writeIndex(t, filepath.Join(root, "uitests", "test-results", "webClient"), []scenarioVerdict{
				{Scenario: "s-P1", Status: "fail", Stdout: "clicked\n", Stderr: "expected visible\n", VideoRef: "s-P1/video.webm", TraceRef: "s-P1/trace.zip"},
			})
			return []byte("1 failed"), errors.New("exit status 1")
		}}
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "scenario:webClient:s-P1", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("webClient"), Scenario: ptr("s-P1")}, TimeoutSec: 60},
	})
	want := []string{"go", "tool", "webscenarios", "-C", "uitests", "-config", "generated/webClient/playwright.config.gen.ts", "-grep", `(?:^|\s)(s-P1) — `}
	if !slices.Equal(argvSeen, want) || filepath.Clean(dirSeen) != filepath.Clean(root) {
		t.Fatalf("argv %q in %s, want %q in the module directory %s", argvSeen, dirSeen, want, root)
	}
	if !slices.Contains(envSeen, "AIARCH_SCENARIO_TIMEOUT_MS=60000") || !slices.Contains(envSeen, "GOWORK=off") {
		t.Fatalf("env %v", envSeen)
	}
	if res[0].Status != "fail" || res[0].VideoRef == nil || *res[0].VideoRef != "test-results/webClient/s-P1/video.webm" ||
		res[0].TraceRef == nil || *res[0].TraceRef != "test-results/webClient/s-P1/trace.zip" {
		t.Fatalf("result %+v", res[0])
	}
	if _, err := os.Stat(filepath.Join(root, "test-results", "webClient", "results.json")); err != nil {
		t.Fatalf("the web index must be copied to test-results/<contract>/: %v", err)
	}
	log, _ := os.ReadFile(filepath.Join(r.outDir, "checks", "scenario_webClient_s-P1.log"))
	if string(log) != "clicked\nexpected visible\n" {
		t.Fatalf("web log is the index stdout+stderr, got %q", log)
	}
}

func TestFailedOnlySelectsFailuresAndTimeouts(t *testing.T) {
	all := []review.SpecCheck{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}, {ID: "e"}}
	prev := []CheckResult{{CheckId: "a", Status: "pass"}, {CheckId: "b", Status: "fail"}, {CheckId: "c", Status: "timeout"}, {CheckId: "d", Status: "skip"}}
	var ids []string
	for _, c := range failedOnly(prev, all) {
		ids = append(ids, c.ID)
	}
	// R24: a skip is not a pass, so it re-runs; a check with no result runs too.
	if !slices.Equal(ids, []string{"b", "c", "d", "e"}) {
		t.Fatalf("%v", ids)
	}
}

// TestScenarioIdentMatchesTestgen pins the replicated testgen ident against test names
// the generator actually emitted: a single-contract package (plain names) and a
// multi-contract one (interface infix).
func TestScenarioIdentMatchesTestgen(t *testing.T) {
	cases := []struct{ file, iface, id string }{
		{"../../internal/resourceaccess/billingstate/access_scenarios.gen_test.go", "BillingStateAccess", "bill-the-user-for-usage-P1"},
		{"../../internal/resourceaccess/projectstate/access_scenarios.gen_test.go", "ActivityExecutionAccess", "add-a-use-case-to-an-in-flight-project-P1"},
	}
	for _, c := range cases {
		src, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, name := range goScenarioTestNames(c.iface, c.id) {
			if strings.Contains(string(src), "func "+name+"(t *testing.T)") {
				found = true
			}
		}
		if !found {
			t.Fatalf("no generated test in %s is named any of %v", c.file, goScenarioTestNames(c.iface, c.id))
		}
		re := regexp.MustCompile(goScenarioRunRegex(c.iface, []string{c.id}))
		if !re.MatchString(goScenarioTestNames(c.iface, c.id)[0]) || !re.MatchString(goScenarioTestNames(c.iface, c.id)[1]) {
			t.Fatalf("-run regex %s must select both spellings", re)
		}
	}
}

// TestGoScenarioRunRegexExact: an id never selects a test whose id it is a suffix or
// prefix of, under either spelling.
func TestGoScenarioRunRegexExact(t *testing.T) {
	re := regexp.MustCompile(goScenarioRunRegex("BillingStateAccess", []string{"P1"}))
	for _, name := range []string{"TestScenario_P1", "TestScenario_BillingStateAccess_P1"} {
		if !re.MatchString(name) {
			t.Fatalf("%s must select %s", re, name)
		}
	}
	for _, name := range []string{"TestScenario_x_P1", "TestScenario_P10", "TestScenario_Other_P1", "TestScenario_BillingStateAccess_x_P1"} {
		if re.MatchString(name) {
			t.Fatalf("%s must not select %s", re, name)
		}
	}
}

// TestWebScenarioGrepAnchored runs the grep the way Playwright does: against the title
// path joined with spaces (an empty project name, the spec file, the "<id> — <title>"
// title). Go's regexp agrees with JS on this pattern's syntax.
func TestWebScenarioGrepAnchored(t *testing.T) {
	subject := func(id string) string { return "  " + id + ".spec.gen.ts " + id + " — Bill the user" }
	re := regexp.MustCompile("(?i)" + webScenarioGrep([]string{"x-P1"}))
	if !re.MatchString(subject("x-P1")) {
		t.Fatalf("%s must select x-P1", re)
	}
	for _, other := range []string{"y-x-P1", "x-P10"} {
		if re.MatchString(subject(other)) {
			t.Fatalf("%s must not select %s", re, other)
		}
	}
}

// TestScenarioFallbackLogCapped: a scenario log that falls back to the batch output
// keeps only its last 64 KB.
func TestScenarioFallbackLogCapped(t *testing.T) {
	root := repoWithProject(t, goContractProject())
	big := strings.Repeat("x", 200<<10) + "THE-END"
	r := checkRunner{root: root, outDir: t.TempDir(), now: time.Now,
		exec: func(context.Context, string, []string, ...string) ([]byte, error) {
			return []byte(big), errors.New("exit status 2")
		}}
	r.Run(context.Background(), []review.SpecCheck{
		{ID: "scenario:billingStateAccess:a", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("a")}, TimeoutSec: 5},
	})
	b, err := os.ReadFile(filepath.Join(r.outDir, "checks", "scenario_billingStateAccess_a.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 65<<10 || !strings.HasSuffix(string(b), "THE-END") || !strings.Contains(string(b), "no verdict recorded") {
		t.Fatalf("log of %d bytes must be capped near 64 KB, keep the tail and the reason", len(b))
	}
}

// TestRunCommandCheckKillsProcessGroup: a timed-out command's grandchildren die with it.
func TestRunCommandCheckKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	r := checkRunner{root: dir, outDir: t.TempDir()}
	res := r.Run(context.Background(), []review.SpecCheck{
		{ID: "command:tree", Kind: "command", Source: review.SpecCheckSource{Argv: []string{"sh", "-c", "sleep 30 & echo $! > " + pidfile + "; wait"}}, TimeoutSec: 1},
	})
	if res[0].Status != "timeout" {
		t.Fatalf("status %s", res[0].Status)
	}
	raw, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("grandchild %d survived the timeout (kill -0: %v)", pid, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// --- fixtures ---

func repoWithProject(t *testing.T, p projectstate.Project) string {
	t.Helper()
	return seedValidateRoot(t, p)
}

// glossaryWithAnErrorFinding is a project whose committed glossary carries a
// non-canonical category, which GLOSS-FOURQ reports as an Error.
func glossaryWithAnErrorFinding(t *testing.T) projectstate.Project {
	t.Helper()
	return withGlossaryDefect(minimalProject())
}

func goContractProject() projectstate.Project {
	p := minimalProject()
	p.ModuleDir = "server"
	p.ServiceContracts = map[string]projectstate.ServiceContract{
		"billingStateAccess": {
			Component: "billingStateAccess", Layer: "ResourceAccess",
			GoPackage: "internal/resourceaccess/billingstate",
			Interface: projectstate.ContractInterface{Name: "BillingStateAccess"},
		},
	}
	return p
}

func writeIndex(t *testing.T, dir string, v []scenarioVerdict) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "results.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readIndex(t *testing.T, dir string) []scenarioVerdict {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "results.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v []scenarioVerdict
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// An acceptance run is one pseudo-contract whose variants run in two places: the machine-only ones
// as Go tests in internal/acceptance, the browser-bearing ones as Playwright specs under the scenario
// host. The generated file that holds a variant says which, so the batches split on the files the
// generator wrote; each batch keeps its own index and its own ids. A plain contract is one batch.
func TestScenarioBatches_SplitAcceptanceByGeneratedFile(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"internal/acceptance/acceptance_scenarios.gen_test.go", "uitests/generated/acceptance/a@web.spec.gen.ts"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), []byte("// generated\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := checkRunner{root: root}
	proj := projectstate.Project{ServiceContracts: map[string]projectstate.ServiceContract{"orders": {GoPackage: "internal/manager/orders"}}}

	batches := scenarioBatches(r, proj, projectstate.AcceptanceContract,
		[]review.SpecCheck{scenarioCheck("acceptance", "a@web"), scenarioCheck("acceptance", "b@api")})
	if len(batches) != 2 {
		t.Fatalf("batches = %d, want the Go batch and the web batch", len(batches))
	}
	requireAcceptanceGoBatch(t, root, batches[0])
	requireAcceptanceWebBatch(t, root, batches[1])

	// A plain contract is one batch, exactly the one newScenarioBatch derives.
	plain := scenarioBatches(r, proj, "orders", []review.SpecCheck{scenarioCheck("orders", "s1")})
	want := newScenarioBatch(r, proj, "orders", []review.SpecCheck{scenarioCheck("orders", "s1")})
	if len(plain) != 1 || !plain[0].goTest || !slices.Equal(plain[0].argv, want.argv) {
		t.Errorf("a plain contract must stay one batch: %+v", plain)
	}
}

func scenarioCheck(contract, id string) review.SpecCheck {
	return review.SpecCheck{ID: "scenario:" + contract + ":" + id, Kind: projectstate.CheckKindScenario,
		Source: review.SpecCheckSource{Scenario: ptr(id), Contract: ptr(contract)}}
}

// requireAcceptanceGoBatch holds the machine-only variants' batch: go test over internal/acceptance,
// selecting b@api alone, its index under the module's test-results.
func requireAcceptanceGoBatch(t *testing.T, root string, b scenarioBatch) {
	t.Helper()
	if !b.goTest || b.indexDir != filepath.Join(root, "test-results", "acceptance") || b.iface != "Acceptance" {
		t.Errorf("Go batch = %+v", b)
	}
	if !slices.Contains(b.argv, "./internal/acceptance/") || !slices.Contains(b.argv, goScenarioRunRegex("Acceptance", []string{"b@api"})) ||
		strings.Contains(strings.Join(b.argv, " "), "TestScenario_a_web") {
		t.Errorf("the Go batch runs ./internal/acceptance/ over b@api alone: %v", b.argv)
	}
}

// requireAcceptanceWebBatch holds the browser-bearing variants' batch: the scenario host over the
// acceptance Playwright project, selecting a@web alone, its index under uitests/test-results.
func requireAcceptanceWebBatch(t *testing.T, root string, b scenarioBatch) {
	t.Helper()
	want := projectstate.WebScenariosArgv("", "acceptance", "-grep", webScenarioGrep([]string{"a@web"}))
	if b.goTest || !slices.Equal(b.argv, want) || b.indexDir != filepath.Join(root, "uitests", "test-results", "acceptance") {
		t.Errorf("web batch = %+v, want argv %v", b, want)
	}
}

// --- a run cut short by its own cancellation ---

func cmdCheck(id, argv string) review.SpecCheck {
	return review.SpecCheck{ID: id, Kind: "command", Source: review.SpecCheckSource{Argv: []string{argv}}, TimeoutSec: 30}
}

func readCheckLog(t *testing.T, r checkRunner, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.outDir, "checks", name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRunCancelledMidCheckIsTimeoutNotFail: a check in flight when the run's context is
// cancelled is cut short, not failed; the next check is never started and says so.
func TestRunCancelledMidCheckIsTimeoutNotFail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var called []string
	r := checkRunner{root: t.TempDir(), outDir: t.TempDir(), now: time.Now,
		exec: func(c context.Context, _ string, _ []string, argv ...string) ([]byte, error) {
			called = append(called, argv[0])
			if argv[0] == "block" {
				cancel()
				<-c.Done()
				return nil, c.Err()
			}
			return []byte("ran"), nil
		}}
	res := r.Run(ctx, []review.SpecCheck{cmdCheck("command:block", "block"), cmdCheck("command:next", "next")})
	if res[0].Status != "timeout" || res[1].Status != "timeout" {
		t.Fatalf("statuses %s %s, want timeout timeout", res[0].Status, res[1].Status)
	}
	if !strings.Contains(readCheckLog(t, r, "command_block"), "[stopped: the check run was cancelled after ") {
		t.Errorf("in-flight log lacks the stopped line: %q", readCheckLog(t, r, "command_block"))
	}
	if !strings.Contains(readCheckLog(t, r, "command_next"), "[not run: the check run was stopped before this check started (context canceled)]") {
		t.Errorf("later log lacks the not-run line: %q", readCheckLog(t, r, "command_next"))
	}
	if !slices.Equal(called, []string{"block"}) {
		t.Errorf("exec calls %v: the check after the cancel must never start", called)
	}
}

// TestRunFailureBeforeCancelStaysFail: a check that fails on its own is still a fail.
func TestRunFailureBeforeCancelStaysFail(t *testing.T) {
	r := checkRunner{root: t.TempDir(), outDir: t.TempDir(), now: time.Now,
		exec: func(context.Context, string, []string, ...string) ([]byte, error) {
			return []byte("boom"), errors.New("exit status 1")
		}}
	res := r.Run(context.Background(), []review.SpecCheck{cmdCheck("command:bad", "bad")})
	if res[0].Status != "fail" {
		t.Fatalf("status %s, want fail", res[0].Status)
	}
}

// TestRunCancelledScenarioBatchIsTimeout: a batch cut short by the run's cancellation maps
// its scenarios without a verdict to timeout (still marked NoVerdict); one the index holds
// a verdict for keeps it; a batch never started is timeout too.
func TestRunCancelledScenarioBatchIsTimeout(t *testing.T) {
	root := repoWithProject(t, goContractProject())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := checkRunner{root: root, outDir: filepath.Join(root, "check-results"), now: time.Now,
		exec: func(c context.Context, dir string, _ []string, _ ...string) ([]byte, error) {
			writeIndex(t, filepath.Join(dir, "test-results", "billingStateAccess"), []scenarioVerdict{{Scenario: "bill-P1", Status: "pass"}})
			cancel()
			<-c.Done()
			return nil, c.Err()
		}}
	res := r.Run(ctx, []review.SpecCheck{
		{ID: "scenario:billingStateAccess:bill-P1", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P1")}, TimeoutSec: 30},
		{ID: "scenario:billingStateAccess:bill-P2", Kind: "scenario", Source: review.SpecCheckSource{Contract: ptr("billingStateAccess"), Scenario: ptr("bill-P2")}, TimeoutSec: 30},
		cmdCheck("command:after", "after"),
	})
	if res[0].Status != "pass" {
		t.Errorf("a recorded verdict is kept, got %s", res[0].Status)
	}
	if res[1].Status != "timeout" || res[1].NoVerdict == nil || !*res[1].NoVerdict {
		t.Errorf("unverdicted scenario: status %s noVerdict %v, want timeout, no verdict", res[1].Status, res[1].NoVerdict)
	}
	if res[2].Status != "timeout" {
		t.Errorf("the check after the cancel: %s, want timeout", res[2].Status)
	}
}
