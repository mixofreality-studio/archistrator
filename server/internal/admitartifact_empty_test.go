package internal_test

import (
	"context"
	"encoding/json"
	"testing"

	fweng "github.com/mixofreality-studio/archistrator-platform/framework-go/engine"

	"github.com/mixofreality-studio/archistrator/server/internal/engine/review"
)

// AdmitArtifact's result is an array: an artifact kind no generator consumes has no problems, and
// that answer is [] on the wire, never null.
func TestAdmitArtifactNoProblemsMarshalsToEmptyArray(t *testing.T) {
	out, err := review.NewReviewEngine().AdmitArtifact(fweng.Context{Context: context.Background()}, "{}", "no-such-kind", "", "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "[]" {
		t.Fatalf("no problems marshals to %s, want []", raw)
	}
}
