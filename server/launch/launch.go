// Package launch is the one place the server starts a subprocess whose binary or argv is not
// all constants. The binary must be on the caller's allowlist, or the launch is refused: the
// returned command carries ErrNotAllowed, so its Start or Run fails and nothing runs. Callers
// pass the allowlist from what was fixed before the agent ran: git, go and make by name, the
// Claude and state-tool binaries resolved at construction, and the generator binaries the
// committed project declares in its task spec.
package launch

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
)

// ErrNotAllowed is why a launch was refused: its binary is not on the caller's allowlist.
var ErrNotAllowed = errors.New("launch: binary is not on the allowlist")

// Command is exec.CommandContext for name and args, run with no shell, when name is one of
// allowed. Otherwise it returns a command that cannot start, whose error wraps ErrNotAllowed.
func Command(ctx context.Context, allowed []string, name string, args ...string) *exec.Cmd {
	if name == "" || !slices.Contains(allowed, name) {
		return &exec.Cmd{Path: name, Args: append([]string{name}, args...),
			Err: fmt.Errorf("%w: %q", ErrNotAllowed, name)}
	}
	return exec.CommandContext(ctx, name, args...) // #nosec G204 -- name is on the caller's allowlist (binaries fixed before the agent ran); no shell
}

// Git is Command for the git binary.
func Git(ctx context.Context, args ...string) *exec.Cmd {
	return Command(ctx, []string{"git"}, "git", args...)
}

// Go is Command for the go binary.
func Go(ctx context.Context, args ...string) *exec.Cmd {
	return Command(ctx, []string{"go"}, "go", args...)
}

// Make is Command for the make binary.
func Make(ctx context.Context, args ...string) *exec.Cmd {
	return Command(ctx, []string{"make"}, "make", args...)
}
