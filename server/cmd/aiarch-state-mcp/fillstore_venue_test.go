package main

// fillstore_venue_test.go — RUN-050 F6 at the local venue: attempt 2's worktree starts with the fill
// attempt 1 last offered. The venue stamps AIARCH_FILL_STORE on the rig (one store per activity branch,
// in the shared repo's git dir: outside every worktree and never committed), the state tool keeps the
// latest offered fill there (fillstore_test.go), and the next dispatch on the branch seeds the worktree's
// .aiarch/fill/ from it, kept out of every commit.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/agenticjob"
	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

func TestFillStoreVenue_TheRetryWorktreeStartsWithTheLastFill(t *testing.T) {
	const fill = `{"contract":"listRulingEngine","holes":{"a/s1/expect":{"kind":"succeeds","model":{}}}}`
	repo := bornRepo(t, freshState(t))
	out := filepath.Join(t.TempDir(), "seen.json")
	ag := installAgent(t)
	// Attempt 1: the state tool keeps the offered fill in the store (as a plan verb does), and the
	// agent's sweeping commit of the worktree's own copy stages nothing of it.
	ag.does(t, `test -n "$AIARCH_FILL_STORE" || exit 3
mkdir -p "$AIARCH_FILL_STORE" .aiarch/fill
printf '%s' '`+fill+`' > "$AIARCH_FILL_STORE/listRulingEngine.json"
printf '%s' '`+fill+`' > .aiarch/fill/listRulingEngine.json
git add -A; commit || true`)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	submitSRSAttempt(t, access, repo, 1)
	if tracked := inRepo(t, repo, "git", "ls-tree", "-r", "--name-only", "activity/"+freshActivity); strings.Contains(tracked, ".aiarch/fill/") {
		t.Fatalf("a fill reached the branch:\n%s", tracked)
	}
	// Attempt 2, a fresh worktree: what does it start with?
	ag.does(t, `cp .aiarch/fill/listRulingEngine.json `+out+` || printf 'missing' > `+out)
	submitSRSAttempt(t, access, repo, 2)
	got, err := os.ReadFile(out) //nolint:gosec // G304: a file the test's own agent wrote.
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != fill {
		t.Fatalf("attempt 2's worktree started with %q, want attempt 1's last fill", got)
	}
}

// A branch whose .aiarch/fill is a committed link out of the worktree receives no seeded fill through
// it (review of d02db17c, Important 2): the seeding never follows a link on the way to the fill dir,
// and the run still starts.
func TestFillStoreVenue_ASymlinkedFillDirReceivesNothing(t *testing.T) {
	const fill = `{"contract":"listRulingEngine","holes":{}}`
	repo := bornRepo(t, freshState(t))
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(repo, ".aiarch", "fill")); err != nil {
		t.Fatal(err)
	}
	inRepo(t, repo, "git", "add", "-f", ".aiarch/fill")
	inRepo(t, repo, "git", "commit", "-q", "-m", "a link out")
	ran := filepath.Join(t.TempDir(), "ran")
	ag := installAgent(t)
	ag.does(t, `mkdir -p "$AIARCH_FILL_STORE"
printf '%s' '`+fill+`' > "$AIARCH_FILL_STORE/listRulingEngine.json"`)
	access, err := agenticjob.NewLocalExecAgenticJobAccess(repo, "todomvc", stateBinary(t), projectstate.StateToolVersion(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	submitSRSAttempt(t, access, repo, 1)
	ag.does(t, `touch `+ran)
	submitSRSAttempt(t, access, repo, 2)
	if _, err := os.Stat(ran); err != nil {
		t.Fatalf("attempt 2's agent never ran: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("the seeding wrote %d file(s) through the link out of the worktree", len(entries))
	}
}
