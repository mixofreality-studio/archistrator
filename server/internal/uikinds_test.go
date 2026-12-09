package internal_test

// uikinds_test.go — the closed UI enums archistrator's contracts declare (projectStateAccess's, and the
// delivery view's since Task 6.14) are the platform's browser dialect, no more and no less (Task 6.15
// A2.5): a kind the platform adds, or one a contract keeps after the platform drops it, is a red test,
// not a view that cannot name a gesture or an observation testgen emits.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"testing"

	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
)

// enumValues is the values of the string constants of type typ declared in the Go file at path, sorted.
func enumValues(t *testing.T, path, typ string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, s := range gd.Specs {
			vs, ok := s.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != typ {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("%s: a %s constant is not a string literal", path, typ)
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, s)
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestUIKindEnumsAreThePlatformsDialect(t *testing.T) {
	for _, file := range []string{"manager/delivery/contract.gen.go", "resourceaccess/projectstate/contract.gen.go"} {
		for _, c := range []struct {
			typ  string
			want []string
		}{
			{"UIActionKind", methodcheck.UIActionKinds()},
			{"UIObservableKind", methodcheck.UIObservableKinds()},
		} {
			got := enumValues(t, file, c.typ)
			if len(got) == 0 {
				t.Errorf("%s declares no %s constants", file, c.typ)
				continue
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("%s %s = %v, the platform's dialect is %v", file, c.typ, got, c.want)
			}
		}
	}
}
