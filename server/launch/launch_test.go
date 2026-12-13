package launch_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/launch"
)

func TestCommand_RefusesABinaryOutsideTheAllowlist(t *testing.T) {
	cmd := launch.Command(context.Background(), []string{"git", "go"}, "sh", "-c", "echo pwned")
	err := cmd.Run()
	if !errors.Is(err, launch.ErrNotAllowed) {
		t.Fatalf("want ErrNotAllowed, got %v", err)
	}
	if cmd.Process != nil {
		t.Fatal("a refused launch must not start a process")
	}
}

func TestCommand_RefusesAnEmptyName(t *testing.T) {
	if err := launch.Command(context.Background(), []string{""}, "").Run(); !errors.Is(err, launch.ErrNotAllowed) {
		t.Fatalf("want ErrNotAllowed, got %v", err)
	}
}

func TestCommand_RunsAnAllowedBinary(t *testing.T) {
	out, err := launch.Command(context.Background(), []string{"git"}, "git", "--version").Output()
	if err != nil || !strings.HasPrefix(string(out), "git version") {
		t.Fatalf("allowed launch: %q, %v", out, err)
	}
}

func TestGitGoMake_RunTheirBinary(t *testing.T) {
	for name, cmd := range map[string]interface{ Output() ([]byte, error) }{
		"git":  launch.Git(context.Background(), "--version"),
		"go":   launch.Go(context.Background(), "version"),
		"make": launch.Make(context.Background(), "--version"),
	} {
		if _, err := cmd.Output(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
