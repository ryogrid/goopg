package catalog

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The scanner folds identifiers that are not quoted; after it every name is
// exact, and code that folds again takes "N" for n. This finds the usual ways to
// write that for names of columns, aliases and constraints.
func TestNoCaseFoldingOfIdentifiers(t *testing.T) {
	fold := regexp.MustCompile(`strings\.(EqualFold|ToLower)\((` +
		`(\w+\.)*(Column|ColumnName|ColName|Alias|ConstraintName|RefColumn|TargetCol)\b|` +
		`(col|cols\[\w+\]|column|con|constraint|chk|fk|trg|trigger|cte|window|cursor)\.Name\b|` +
		`(\w+\.)*(Columns|ForeignKeys|NamedChecks|Triggers|Aliases)\[[^]]*\]\.Name\b|` +
		`(colName|columnName|alias|cteName|constraintName|cursorName)\b)`)
	allowed := map[string]bool{
		// Names that are not the user's: a type called "col", columns of system catalogs.
		"internal/optimizer/pathbitmapor.go":       true,
		"internal/executor/operators_storage.go":   true,
		"internal/executor/operators_lockrows.go":  true,
	}
	for _, dir := range []string{"catalog", "executor", "optimizer", "parser", "parser/analyzer", "postmaster", "pl/plpgsql"} {
		files, err := filepath.Glob(filepath.Join("..", dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatal(dir, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") || allowed["internal/"+strings.TrimPrefix(file, "../")] {
				continue
			}
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(src), "\n") {
				if found := fold.FindString(line); found != "" {
					t.Errorf("%s:%d folds a name: %s", file, i+1, found)
				}
			}
		}
	}
}
