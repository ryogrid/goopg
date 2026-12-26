package parsefunc

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The planner imports this package, so it must not import the planner or
// anything above it.
func TestImports(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 5 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			name, _ := strconv.Unquote(imp.Path.Value)
			switch pkg, own := strings.CutPrefix(name, "github.com/goopg/goopg/internal/"); {
			case !own, pkg == "catalog", pkg == "parser", pkg == "parser/sqlkeywords", pkg == "utils/adt/datetime":
			default:
				t.Errorf("%s imports %s", file, name)
			}
		}
	}
}
