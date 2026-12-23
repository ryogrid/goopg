package catalog

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSchemaNamesNotFolded: the lexer has folded what SQL folds, so "Sc" and sc
// are two schemas everywhere after it.
func TestSchemaNamesNotFolded(t *testing.T) {
	folded := regexp.MustCompile(`strings\.(EqualFold|ToLower|ToUpper)\([^()]*(\.Schema|[sS]chemaName|\b\w*[sS]chema|\bnsp\w*)\s*[,)]`)
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			if folded.MatchString(line) {
				t.Errorf("%s:%d: %s", path, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
