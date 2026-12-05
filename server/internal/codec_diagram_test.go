package internal_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
)

// Activity diagrams carry sequencing only (test-plan redesign SPEC §4.2, founder ruling): an
// objectNode states an object in a state and inState is that observed value; anchor fed a note's
// prose to the test engineer as a hint. The codec refuses all three on the strict decode, with no
// tolerant path and no shim. These tests live here, not beside the ResourceAccess, because a
// component package holds only its generated test files (TestFileLayout).

// ownProjectWithFirstNode is archistrator's own project.json with edit applied to the first
// activity node of the first core use case that has a diagram.
func ownProjectWithFirstNode(t *testing.T, edit func(node map[string]any)) []byte {
	t.Helper()
	_, raw := ownProjectJSON(t)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	slots, _ := doc["slots"].(map[string]any)
	slot, _ := slots["4"].(map[string]any)
	model, _ := slot["model"].(map[string]any)
	decisions, _ := model["decisions"].([]any)
	for _, d := range decisions {
		uc, _ := d.(map[string]any)["useCase"].(map[string]any)
		act, _ := uc["activity"].(map[string]any)
		nodes, _ := act["nodes"].([]any)
		if len(nodes) == 0 {
			continue
		}
		edit(nodes[0].(map[string]any))
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Fatal("the own project has no core use case with an activity diagram")
	return nil
}

// assertRefused decodes raw through the strict codec and wants a refusal that names want.
func assertRefused(t *testing.T, raw []byte, want string) {
	t.Helper()
	_, _, err := projectstate.DecodeProjectJSON(raw, "")
	if err == nil {
		t.Fatalf("the codec accepted a diagram node carrying %s", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("the refusal does not name %q: %v", want, err)
	}
}

func TestCodec_ObjectNodeRefused(t *testing.T) {
	raw := ownProjectWithFirstNode(t, func(n map[string]any) {
		n["kind"] = "objectNode"
	})
	assertRefused(t, raw, `"objectNode" is not a recognized ActivityNodeKind`)
}

func TestCodec_InStateRefused(t *testing.T) {
	raw := ownProjectWithFirstNode(t, func(n map[string]any) {
		n["inState"] = "[committed]"
	})
	assertRefused(t, raw, `unknown field "inState"`)
}

func TestCodec_AnchorRefused(t *testing.T) {
	raw := ownProjectWithFirstNode(t, func(n map[string]any) {
		n["anchor"] = "decision"
	})
	assertRefused(t, raw, `unknown field "anchor"`)
}

// The baseline the three refusals are measured against: the own project, edited by nothing, decodes.
func TestCodec_OwnDiagramsDecode(t *testing.T) {
	raw := ownProjectWithFirstNode(t, func(map[string]any) {})
	if _, ok, err := projectstate.DecodeProjectJSON(raw, ""); err != nil || !ok {
		t.Fatalf("the own project does not decode: ok=%v err=%v", ok, err)
	}
}
