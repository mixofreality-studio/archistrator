package internal_test

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// RULING-C-MODULE-RESOLUTION (founder ruling C, 2026-11-29; supersedes BLK-0351's job-owned module
// cache): construction agents stay offline. The agent's go gets exactly the module settings the
// gate gets (the moduleEnvKeys of gateEnvAllowlist, as this process holds them), reading the
// operator's module cache read-only with no module network; a pin bump is resolved by the gate,
// which runs the module regenerations the project declares (task spec "regenerate") outside the
// sandbox and commits their output onto the activity branch before the edit scope and the checks.
//
// THIS IS A SOURCE PRESENCE GATE, NOT A BEHAVIORAL PIN, for the same reason TestJobLintCacheSeams
// is one: the agenticJobAccess package admits only generated scenario tests and every scenario
// bound to it is skipped under ruling 8. It fails only when a seam is removed outright. The
// behavior was exercised end to end by a self-hosted construction run.
func TestJobModuleRegenerationSeams(t *testing.T) {
	agentic := filepath.Join("resourceaccess", "agenticjob")

	dispatch := findMethod(t, agentic, "localExecAccess", "dispatch")
	if !envAssignmentCalls(dispatch, "allowlistedEnvFor") {
		t.Error("agenticjob dispatch must put allowlistedEnvFor(moduleEnvKeys) into cmd.Env, so the agent resolves modules exactly as the gate does")
	}
	if callsFunc(dispatch, "goModuleEnv") || callsFunc(dispatch, "modCacheDir") {
		t.Error("agenticjob dispatch must not give the agent a job-owned module cache or proxy (ruling C: the agent's module settings are the gate's)")
	}

	domains := findFunc(t, agentic, "sandboxAllowedDomains")
	for _, host := range []string{"proxy.golang.org", "sum.golang.org"} {
		if hasStringContainingLit(domains, host) {
			t.Errorf("agenticjob.sandboxAllowedDomains must not allow %s: the agent stays offline (ruling C)", host)
		}
	}

	gates := findMethod(t, agentic, "localExecAccess", "runGates")
	regen := firstCallPos(gates, "runRegenerations")
	scope := firstCallPos(gates, "runEditScope")
	if regen == token.NoPos {
		t.Fatal("agenticjob runGates must run the spec's module regenerations (runRegenerations)")
	}
	if scope != token.NoPos && regen > scope {
		t.Error("agenticjob runGates must run the module regenerations before the edit-scope gate, so the scope and the checks judge the branch with their output")
	}

	run := findMethod(t, agentic, "localGate", "runRegeneration")
	if !envAssignmentCalls(run, "allowlistedEnv") {
		t.Error("agenticjob runRegeneration must run with allowlistedEnv(): the operator's module settings, outside the sandbox, never the rig")
	}
}

// envAssignmentCalls: an assignment to a selector named Env whose right side calls callee.
func envAssignmentCalls(fn *ast.FuncDecl, callee string) bool {
	hit := false
	ast.Inspect(fn, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range as.Lhs {
			if s, ok := lhs.(*ast.SelectorExpr); ok && s.Sel.Name == "Env" && i < len(as.Rhs) && callsFunc(as.Rhs[i], callee) {
				hit = true
			}
		}
		return true
	})
	return hit
}

// callsFunc: n contains a call of callee.
func callsFunc(n ast.Node, callee string) bool {
	hit := false
	ast.Inspect(n, func(x ast.Node) bool {
		if c, ok := x.(*ast.CallExpr); ok && calleeName(c) == callee {
			hit = true
		}
		return true
	})
	return hit
}

// hasStringContainingLit: n holds a string literal containing want.
func hasStringContainingLit(n ast.Node, want string) bool {
	return hasStringLit(n, func(s string) bool { return strings.Contains(s, want) })
}

// hasStringLit: n holds a string literal match accepts.
func hasStringLit(n ast.Node, match func(string) bool) bool {
	hit := false
	ast.Inspect(n, func(x ast.Node) bool {
		l, ok := x.(*ast.BasicLit)
		if !ok || l.Kind != token.STRING {
			return true
		}
		if s, err := strconv.Unquote(l.Value); err == nil && match(s) {
			hit = true
		}
		return true
	})
	return hit
}
