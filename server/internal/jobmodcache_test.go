package internal_test

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// BLK-0351-AGENT-NO-MODULE-RESOLUTION: the sandboxed agent's env had no GO* variables, so its go
// command used the host's read-only GOMODCACHE and could resolve only versions already extracted
// there; a version bump or a tidy that adds a version failed (the sandbox reaches only the API host
// and the git remote). Every job now gets its own writable GOMODCACHE (modCacheDir(parentDir)) that
// resolves offline from the operator's cache (GOPROXY=file://...,off), in the agent's env and in
// the sandbox write allowlist.
//
// THIS IS A SOURCE PRESENCE GATE, NOT A BEHAVIORAL PIN, for the same reason TestJobLintCacheSeams
// is one: the agenticJobAccess package admits only generated scenario tests and every scenario
// bound to it is skipped under ruling 8. It fails only when a seam is removed outright. The
// behavior was checked by hand: with the proxy and cache set as goModuleEnv sets them, `go get` of
// a cached platform version fills an empty job cache; the checksum database is unreachable offline,
// which is why GOSUMDB is off there.
func TestJobModCacheSeams(t *testing.T) {
	agentic := filepath.Join("resourceaccess", "agenticjob")

	dispatch := findMethod(t, agentic, "localExecAccess", "dispatch")
	if !envAssignmentCalls(dispatch, "goModuleEnv") {
		t.Error("agenticjob dispatch must put goModuleEnv(parentDir) into cmd.Env, or the agent resolves modules from the host's read-only cache")
	}
	if !allowWritePathsCalls(dispatch, "modCacheDir") {
		t.Error("agenticjob dispatch must list modCacheDir(parentDir) in claudeSettings.allowWritePaths, or the sandboxed agent cannot write its module cache")
	}

	env := findFunc(t, agentic, "goModuleEnv")
	for _, key := range []string{"GOMODCACHE=", "GOPROXY=", "GOSUMDB=", "GOFLAGS="} {
		if !hasStringPrefixLit(env, key) {
			t.Errorf("agenticjob.goModuleEnv must set %s", key)
		}
	}
	if !callsFunc(env, "modCacheDir") {
		t.Error("agenticjob.goModuleEnv must point GOMODCACHE at modCacheDir(parentDir)")
	}
	if !hasStringPrefixLit(env, ",off") {
		t.Error(`agenticjob.goModuleEnv must end GOPROXY with ",off", so a missing version fails instead of dialling out of the sandbox`)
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

// allowWritePathsCalls: a composite-literal field allowWritePaths whose value calls callee.
func allowWritePathsCalls(fn *ast.FuncDecl, callee string) bool {
	hit := false
	ast.Inspect(fn, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "allowWritePaths" && callsFunc(kv.Value, callee) {
			hit = true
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

// hasStringPrefixLit: n holds a string literal that is, or (for a "=" key) begins with, want.
func hasStringPrefixLit(n ast.Node, want string) bool {
	hit := false
	ast.Inspect(n, func(x ast.Node) bool {
		l, ok := x.(*ast.BasicLit)
		if !ok || l.Kind != token.STRING {
			return true
		}
		if s, err := strconv.Unquote(l.Value); err == nil && strings.HasPrefix(s, want) {
			hit = true
		}
		return true
	})
	return hit
}
