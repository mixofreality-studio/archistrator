package internal

// managedsync_archgate_test.go pins the framework-version gate on the managed-scaffold sync: the
// sync converges internal/aiarch_arch_test.go on every dispatch, but the rendered test calls
// arch.CheckAntiGamingLayout (framework-go v0.70.0), so an operated app whose go.mod pins an older
// framework-go must keep the arch test it has, while every other synced file still converges.

import (
	"context"
	"slices"
	"testing"

	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"

	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/sourcecontrol"
)

// syncRail is a rail that serves a go.mod and records what the sync writes.
type syncRail struct {
	sourcecontrol.SourceControlAccess
	gomod    string
	found    bool
	seatedBy []string
}

func (r *syncRail) ReadManagedFile(_ fwra.Context, _ sourcecontrol.RepoRef, p string, _ sourcecontrol.RepoCredential) (sourcecontrol.ManagedFileRead, error) {
	if p != "go.mod" {
		return sourcecontrol.ManagedFileRead{}, nil
	}
	return sourcecontrol.ManagedFileRead{Content: []byte(r.gomod), Found: r.found}, nil
}

func (r *syncRail) SyncManagedFiles(_ context.Context, _ sourcecontrol.RepoRef, files []sourcecontrol.ManagedFile, _ string, _ sourcecontrol.RepoCredential) (sourcecontrol.CommitRef, bool, error) {
	for _, f := range files {
		r.seatedBy = append(r.seatedBy, f.Path)
	}
	return "c", true, nil
}

func TestManagedSyncSeatsTheArchTestOnlyForAFrameworkThatHasItsCheck(t *testing.T) {
	const mod = "github.com/mixofreality-studio/archistrator-platform/framework-go"
	for _, c := range []struct {
		name, gomod string
		found, seat bool
	}{
		{"pinned below", "module x\n\nrequire (\n\t" + mod + " v0.69.0\n)\n", true, false},
		{"pinned at the first version", "module x\n\nrequire (\n\t" + mod + " v0.70.0\n)\n", true, true},
		{"pinned above (single-line require, indirect comment)", "module x\nrequire " + mod + " v0.71.2 // indirect\n", true, true},
		{"minor compared numerically, not as text", "module x\nrequire " + mod + " v0.9.0\n", true, false},
		{"a longer module path is not framework-go", "module x\nrequire " + mod + "-app-generator v0.70.0\n", true, false},
		{"no go.mod", "", false, false},
		{"go.mod without framework-go", "module x\n", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rail := &syncRail{gomod: c.gomod, found: c.found}
			if _, err := sourcecontrol.SyncManagedScaffold(context.Background(), rail, "acct|o/r", sourcecontrol.RepoCredential{}); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(rail.seatedBy, methodassets.ArchGatePath); got != c.seat {
				t.Errorf("arch test synced = %v, want %v (synced: %v)", got, c.seat, rail.seatedBy)
			}
			if !slices.Contains(rail.seatedBy, ".golangci.yml") {
				t.Errorf("the rest of the sync set was held back too: %v", rail.seatedBy)
			}
		})
	}
}
