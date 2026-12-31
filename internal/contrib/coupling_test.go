// Package contrib_test holds the rule between the core and the contrib modules.
package contrib_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The core calls a contrib module only through what the module registers;
// internal/goopgmain links the modules in. A core package that imports one would work
// only as long as that module is there.
func TestCoreDoesNotImportContrib(t *testing.T) {
	fset := token.NewFileSet()
	files := 0
	mainPackage := filepath.Join("..", "goopgmain") // the program; it links contrib in, and nothing here may import it
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if filepath.Base(path) == "contrib" || path == mainPackage || d.Name() == "testdata" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		files++
		for _, imp := range f.Imports {
			name, _ := strconv.Unquote(imp.Path.Value)
			if strings.Contains(name, "/internal/contrib/") || strings.HasSuffix(name, "/internal/goopgmain") {
				t.Errorf("%s imports %s", path, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("only %d files read, the walk is wrong", files)
	}
}
